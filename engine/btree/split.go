package btree

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// SplittingInserter is a write path with leaf split + multi-level parent
// propagation.,
//
//   - Empty / partial leaf: hand off to Inserter (no split).
//   - Leaf full: split into two leaves; if root was a leaf, grow root into
//     an interior page pointing at both halves.
//   - Parent also full: split the interior page recursively upward using
//     splitInteriorTable; if ancestors are exhausted and still full, growRoot.
//
// The (oldRoot, newRoot) page-number relationship is tricky: SQLite keeps
// the root pgno stable across grow events to avoid invalidating
// sqlite_schema.rootpage references. To do that, on grow we:
//
//  1. Allocate a new pgno X.
//  2. Copy oldRoot's bytes (now treated as a leaf) into X.
//  3. Rewrite oldRoot's bytes as an InteriorTable header pointing at X
//     (left child) and a sibling leaf Y (right-most).
type SplittingInserter struct {
	Tx       *pager.Tx
	RootPage pager.PageNo
	PageSize uint32
	Reserved uint32

	// Descent cache for sequential inserts.
	cachedLeaf      pager.PageNo
	cachedLeafMax   int64
	cachedAncestors []pager.PageNo

	// Cached PageBuilder: reusing across rows in the same batch avoids
	// re-parsing the page (LoadPageBuilder) and re-defragmenting on
	// every insert. Invalidated on split/root grow or dirty-buffer replacement.
	cachedPB     *format.PageBuilder
	cachedPBLeaf pager.PageNo
	cachedPBRaw  []byte
	cachedPBVer  uint64
}

// ErrParentFull is returned when an interior page cannot accommodate a new
// divider cell. The caller (SplittingInserter.Insert) handles this by splitting
// the interior page and propagating upward.
var ErrParentFull = errors.New("btree: parent interior page full")

// Insert places one row into the table B-Tree, splitting leaves as needed.
// when the parent is also full, the split propagates upward
// (multi-level split). ancestors is consumed from leaf-side inward;
// exhausted ancestors + still-full → growRoot.
func (in *SplittingInserter) Insert(ctx context.Context, rowID int64, payload []byte) error {
	if in.Tx == nil {
		return errors.New("btree: nil tx")
	}

	leafPgno, ancestors, err := in.descend(ctx, rowID)
	if err != nil {
		return err
	}

	if err := in.insertIntoLeafFast(ctx, leafPgno, rowID, payload); err == nil {
		return nil
	} else if !errors.Is(err, ErrPageFull) {
		return err
	}

	siblings, err := in.splitLeafMulti(ctx, leafPgno, rowID, payload)
	if err != nil {
		return err
	}
	// Split invalidates caches.
	in.cachedLeaf = 0
	in.cachedPB = nil
	in.cachedPBRaw = nil

	prevChild := leafPgno
	for i, sib := range siblings {
		curAnc := ancestors
		if i > 0 {
			// Clear caches so descend performs a full root-to-leaf walk in case
			// the previous divider caused growRoot or splitInteriorTable.
			in.cachedLeaf = 0
			in.cachedPB = nil
			in.cachedPBRaw = nil
			foundLeaf, freshAnc, err := in.descend(ctx, sib.dividerRowID)
			if err != nil {
				return err
			}
			if foundLeaf != prevChild {
				return fmt.Errorf("btree: multi-way split re-descent mismatch: expected leaf %d for divider %d, got %d",
					prevChild, sib.dividerRowID, foundLeaf)
			}
			curAnc = freshAnc
		}
		if err := in.propagateDivider(ctx, prevChild, sib.dividerRowID, sib.rightPgno, curAnc); err != nil {
			return err
		}
		prevChild = sib.rightPgno
	}
	in.cachedLeaf = 0
	in.cachedPB = nil
	in.cachedPBRaw = nil
	return nil
}

// propagateDivider places (leftChild, dividerRowID, rightChild) into ancestors,
// splitting full interior pages upward and growing the root if needed.
func (in *SplittingInserter) propagateDivider(ctx context.Context, leftChild pager.PageNo, dividerRowID int64, rightChild pager.PageNo, ancestors []pager.PageNo) error {
	for len(ancestors) > 0 {
		parentPgno := ancestors[len(ancestors)-1]
		ancestors = ancestors[:len(ancestors)-1]

		err := in.placeDividerOnParent(ctx, parentPgno, leftChild, dividerRowID, rightChild)
		if err == nil {
			// The new right sibling is now referenced from parentPgno.
			if err := in.Tx.PtrmapSet(ctx, rightChild, pager.PtrmapBTree, uint32(parentPgno)); err != nil {
				return err
			}
			return nil
		}
		if !errors.Is(err, ErrParentFull) {
			return err
		}

		// Parent full — split it and continue upward.
		dividerRowID, rightChild, err = in.splitInteriorTable(ctx, parentPgno,
			leftChild, dividerRowID, rightChild)
		if err != nil {
			return err
		}
		leftChild = parentPgno
	}

	in.cachedLeaf = 0 // root split invalidates descent cache
	in.cachedPB = nil
	in.cachedPBRaw = nil
	return in.growRoot(ctx, leftChild, dividerRowID, rightChild)
}

// Upsert inserts the row, replacing an existing row with the same rowID
// (INSERT OR REPLACE semantics, which SQLite's rtree shadow-table writes
// rely on). Caches are invalidated around the delete so a later insert
// never reuses a stale PageBuilder or descent path.
func (in *SplittingInserter) Upsert(ctx context.Context, rowID int64, payload []byte) error {
	err := in.Insert(ctx, rowID, payload)
	if err == nil || !errors.Is(err, ErrUniqueViolation) {
		return err
	}
	in.cachedLeaf = 0
	in.cachedPB = nil
	de := &Deleter{Tx: in.Tx, RootPage: in.RootPage, PageSize: in.PageSize, Reserved: in.Reserved}
	if err := de.Delete(ctx, rowID); err != nil {
		return err
	}
	in.cachedLeaf = 0
	in.cachedPB = nil
	return in.Insert(ctx, rowID, payload)
}

// descend walks from root, returning (leafPgno, ancestors). ancestors is
// the list of pgnos on the path *excluding* the leaf itself; len(ancestors)
// == 0 means the leaf IS the root.
//
// Fast path: caches the last leaf and descent path. For sequential
// ascending inserts (the common batch case), subsequent inserts target
// the same leaf until it splits. We verify the leaf is still a leaf
// (one page read) and skip the full descent.
func (in *SplittingInserter) descend(ctx context.Context, rowID int64) (pager.PageNo, []pager.PageNo, error) {
	reader := in.Tx.AsReader()
	// Fast path: cached leaf + sequential ascending rowID.
	if in.cachedLeaf != 0 && rowID > in.cachedLeafMax {
		raw, err := reader.ReadPage(ctx, in.cachedLeaf)
		if err == nil {
			// Quick check: read page type byte without full DecodeBTreePage.
			off := 0
			if in.cachedLeaf == 1 {
				off = int(format.HeaderSize)
			}
			if off < len(raw) && format.PageType(raw[off]).IsTable() && format.PageType(raw[off]) == format.LeafTable {
				// The fast path is only valid while the cached leaf is the
				// tree's rightmost child: sequential ascending inserts then
				// provably land in it. A middle leaf can be followed by
				// siblings owning higher rowIDs (an UPDATE re-inserts rows
				// through the same inserter after deleting them), so the
				// cached leaf must be re-derived in that case.
				if in.cachedIsRightmostLeaf(ctx) {
					return in.cachedLeaf, in.cachedAncestors, nil
				}
			}
		}
		in.cachedLeaf = 0 // invalidated
	}

	pgno := in.RootPage
	var ancestors []pager.PageNo
	for depth := 0; depth < maxBTreeDepth; depth++ {
		raw, err := reader.ReadPage(ctx, pgno)
		if err != nil {
			return 0, nil, err
		}
		var hdrOff uint16
		if pgno == 1 {
			hdrOff = format.HeaderSize
		}
		bt, err := format.DecodeBTreePage(raw, uint32(pgno), hdrOff)
		if err != nil {
			return 0, nil, err
		}
		if bt.Type == format.LeafTable {
			in.cachedLeaf = pgno
			in.cachedLeafMax = rowID
			in.cachedAncestors = append(in.cachedAncestors[:0], ancestors...)
			return pgno, ancestors, nil
		}
		if bt.Type != format.InteriorTable {
			return 0, nil, ErrNotTableBTree
		}
		ancestors = append(ancestors, pgno)
		nextChild, err := findTableInteriorChild(bt, rowID)
		if err != nil {
			return 0, nil, err
		}
		pgno = pager.PageNo(nextChild)
	}
	return 0, nil, ErrInvalidRoot
}

func decodeInteriorCell(bt *format.BTreePage, idx int) (format.TableInteriorCell, error) {
	cellBuf, err := bt.CellSlice(idx)
	if err != nil {
		return format.TableInteriorCell{}, err
	}
	cell, _, err := format.DecodeTableInteriorCell(cellBuf)
	return cell, err
}

// findTableInteriorChild locates the child page number for rowID on an
// interior table page using an O(1) rightmost-divider check (fast path for
// sequential appends) followed by binary search.
func findTableInteriorChild(bt *format.BTreePage, rowID int64) (uint32, error) {
	n := int(bt.CellCount)
	if n == 0 {
		return bt.RightMost, nil
	}
	lastCell, err := decodeInteriorCell(bt, n-1)
	if err != nil {
		return 0, err
	}
	if rowID > lastCell.RowID {
		return bt.RightMost, nil
	}
	lo, hi := 0, n-1
	child := lastCell.LeftChild
	for lo < hi {
		mid := (lo + hi) / 2
		cell, err := decodeInteriorCell(bt, mid)
		if err != nil {
			return 0, err
		}
		if rowID <= cell.RowID {
			child = cell.LeftChild
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return child, nil
}

// cachedIsRightmostLeaf reports whether the cached leaf is the tree's
// rightmost child (or the root itself), which is the invariant the
// descent fast path relies on. Every ancestor on the path from RootPage
// down to cachedLeaf must point to the next node via RightMost.
func (in *SplittingInserter) cachedIsRightmostLeaf(ctx context.Context) bool {
	if len(in.cachedAncestors) == 0 {
		return in.cachedLeaf == in.RootPage
	}
	if in.cachedAncestors[0] != in.RootPage {
		return false
	}
	reader := in.Tx.AsReader()
	for i, parentPgno := range in.cachedAncestors {
		childPgno := in.cachedLeaf
		if i+1 < len(in.cachedAncestors) {
			childPgno = in.cachedAncestors[i+1]
		}
		raw, err := reader.ReadPage(ctx, parentPgno)
		if err != nil {
			return false
		}
		var hdrOff uint16
		if parentPgno == 1 {
			hdrOff = format.HeaderSize
		}
		bt, err := format.DecodeBTreePage(raw, uint32(parentPgno), hdrOff)
		if err != nil {
			return false
		}
		if bt.Type != format.InteriorTable || bt.RightMost != uint32(childPgno) {
			return false
		}
	}
	return true
}

// insertIntoLeafFast inserts a cell into leafPgno, reusing a cached
// PageBuilder when the leaf hasn't changed since the last insert.
// This avoids LoadPageBuilder + FindLeafTablePosition + Defragment
// overhead for sequential batch inserts.
func (in *SplittingInserter) insertIntoLeafFast(ctx context.Context, leafPgno pager.PageNo, rowID int64, payload []byte) error {
	prevVer := in.Tx.PageVersion(leafPgno)
	dirty, err := in.Tx.DirtyPage(ctx, leafPgno)
	if err != nil {
		return err
	}
	var hdrOff uint16
	if leafPgno == 1 {
		hdrOff = format.HeaderSize
	}
	totalPayload := uint64(len(payload))
	cellSize, overflow := format.TableLeafCellSize(rowID, uint32(totalPayload), in.PageSize, in.Reserved)
	needSpace := int(cellSize) + 2

	// Fast path: reuse cached PageBuilder for ascending inserts.
	// The descent cache guarantees rowID > cachedLeafMax for sequential
	// inserts, so the new row goes at the end of the same leaf.
	if in.cachedPB == nil || in.cachedPBLeaf != leafPgno || rowID <= in.cachedLeafMax ||
		prevVer == 0 || prevVer != in.cachedPBVer ||
		len(dirty) == 0 || len(in.cachedPBRaw) == 0 || &dirty[0] != &in.cachedPBRaw[0] {
		in.cachedPB = nil // cache miss — fall through to cold path
		in.cachedPBRaw = nil
	} else if int(hdrOff)+5 <= len(dirty) &&
		binary.BigEndian.Uint16(dirty[hdrOff+3:hdrOff+5]) != uint16(in.cachedPB.CellCount()) {
		// The page changed under the cached builder (an UPDATE deletes the
		// row before re-inserting it through this inserter); the builder's
		// cell layout is stale and must be rebuilt.
		in.cachedPB = nil
		in.cachedPBRaw = nil
	}
	if in.cachedPB != nil {
		pb := in.cachedPB

		if pb.FreeSpace() < needSpace {
			if err := pb.Defragment(in.PageSize, in.Reserved); err != nil {
				return err
			}
			if pb.FreeSpace() < needSpace {
				in.cachedPB = nil
				in.cachedPBRaw = nil
				return ErrPageFull
			}
		}

		var inlineBytes []byte
		var firstOverflowPgno uint32
		if overflow == 0 {
			inlineBytes = payload
		} else {
			inlineLen, _ := format.PayloadSplit(format.LeafTable, in.PageSize, in.Reserved, uint32(totalPayload))
			inlineBytes = payload[:inlineLen]
			tail := payload[inlineLen:]
			var err error
			firstOverflowPgno, err = writeOverflowChain(ctx, in.Tx, tail, in.PageSize, in.Reserved, uint32(leafPgno))
			if err != nil {
				return err
			}
		}
		cw := format.EncodeTableLeafCell(rowID, totalPayload, inlineBytes, firstOverflowPgno)
		if err := pb.InsertLeafCell(int(pb.CellCount()), cw.Bytes); err != nil {
			return err
		}
		in.cachedLeafMax = rowID
		in.cachedPBVer = in.Tx.PageVersion(leafPgno)
		return nil
	}

	// Cold path: full parse with LoadPageBuilder.
	in.cachedPB = nil
	in.cachedPBRaw = nil
	bt, err := format.DecodeBTreePage(dirty, uint32(leafPgno), hdrOff)
	if err != nil {
		return err
	}
	if bt.Type != format.LeafTable {
		return ErrNotTableBTree
	}

	pb := format.LoadPageBuilder(bt, dirty)
	idx, exact, err := pb.FindLeafTablePosition(rowID, in.PageSize, in.Reserved)
	if err != nil {
		return err
	}
	if exact {
		return ErrUniqueViolation
	}

	if pb.FreeSpace() < needSpace {
		if err := pb.Defragment(in.PageSize, in.Reserved); err != nil {
			return err
		}
		if pb.FreeSpace() < needSpace {
			return ErrPageFull
		}
	}

	var inlineBytes []byte
	var firstOverflowPgno uint32
	if overflow == 0 {
		inlineBytes = payload
	} else {
		inlineLen, _ := format.PayloadSplit(format.LeafTable, in.PageSize, in.Reserved, uint32(totalPayload))
		inlineBytes = payload[:inlineLen]
		tail := payload[inlineLen:]
		firstOverflowPgno, err = writeOverflowChain(ctx, in.Tx, tail, in.PageSize, in.Reserved, uint32(leafPgno))
		if err != nil {
			return err
		}
	}

	cw := format.EncodeTableLeafCell(rowID, totalPayload, inlineBytes, firstOverflowPgno)
	if err := pb.InsertLeafCell(idx, cw.Bytes); err != nil {
		return err
	}

	// Cache for next insert (only for ascending — position at end).
	if idx == int(pb.CellCount())-1 {
		in.cachedPB = pb
		in.cachedPBLeaf = leafPgno
		in.cachedPBRaw = dirty
		in.cachedLeafMax = rowID
		in.cachedPBVer = in.Tx.PageVersion(leafPgno)
	}
	return nil
}

type leafSplitSibling struct {
	dividerRowID int64
	rightPgno    pager.PageNo
}

// splitLeaf splits the leaf at oldPgno into two pages. Cells with rowID <=
// dividerRowID stay; cells with rowID > dividerRowID move to newPgno. The
// new (rowID, payload) lands in whichever page accepts it.
//
// Returns (dividerRowID, newPgno) so the caller can place the divider in
// the parent.
func (in *SplittingInserter) splitLeaf(ctx context.Context, oldPgno pager.PageNo, newRowID int64, newPayload []byte) (int64, pager.PageNo, error) {
	siblings, err := in.splitLeafMulti(ctx, oldPgno, newRowID, newPayload)
	if err != nil {
		return 0, 0, err
	}
	return siblings[0].dividerRowID, siblings[0].rightPgno, nil
}

// splitLeafMulti splits a full LeafTable page into 2 or more pages (for
// example, a 3-way split when inserting a large inline cell between two
// existing inline cells where neither half can pair with the new cell).
//
// Group 0 stays on oldPgno; groups 1..K-1 are written to newly allocated
// sibling pages. Returns K-1 sibling descriptors in ascending rowID order.
func (in *SplittingInserter) splitLeafMulti(ctx context.Context, oldPgno pager.PageNo, newRowID int64, newPayload []byte) ([]leafSplitSibling, error) {
	// 1. Read all cells (including the new one) sorted by rowID before
	// allocating sibling pages so validation errors do not leak pages.
	type entry struct {
		rowID       int64
		payloadSize uint64
		payload     []byte // full payload (new cells) or inline slice (existing overflow cells)
		overflow    uint32
		cellBytes   int
	}
	dirty, err := in.Tx.DirtyPage(ctx, oldPgno)
	if err != nil {
		return nil, err
	}
	var hdrOff uint16
	if oldPgno == 1 {
		hdrOff = format.HeaderSize
	}
	bt, err := format.DecodeBTreePage(dirty, uint32(oldPgno), hdrOff)
	if err != nil {
		return nil, err
	}

	cells := make([]entry, 0, int(bt.CellCount)+1)
	for i := 0; i < int(bt.CellCount); i++ {
		cellBuf, _ := bt.CellSlice(i)
		cell, n, err := format.DecodeTableLeafCell(cellBuf, in.PageSize, in.Reserved)
		if err != nil {
			return nil, err
		}
		// Make a copy: the source slice is about to be overwritten when
		// we re-init the page below.
		buf := make([]byte, len(cell.InlinePayload))
		copy(buf, cell.InlinePayload)
		cells = append(cells, entry{rowID: cell.RowID, payloadSize: cell.PayloadSize, payload: buf, overflow: cell.OverflowFirstPage, cellBytes: n})
	}
	// Insert new entry maintaining ascending order.
	idx := 0
	for ; idx < len(cells); idx++ {
		if cells[idx].rowID == newRowID {
			return nil, ErrUniqueViolation
		}
		if cells[idx].rowID > newRowID {
			break
		}
	}
	newCellSize, _ := format.TableLeafCellSize(newRowID, uint32(len(newPayload)), in.PageSize, in.Reserved)
	cells = append(cells, entry{})
	copy(cells[idx+1:], cells[idx:])
	cells[idx] = entry{rowID: newRowID, payloadSize: uint64(len(newPayload)), payload: append([]byte(nil), newPayload...), cellBytes: int(newCellSize)}

	// 2. Partition cells into 2 pages when a byte-balanced 2-way split fits,
	// otherwise pack greedily left-to-right into K >= 2 pages.
	if len(cells) < 2 {
		return nil, errors.New("btree: cannot split single-cell page (need overflow chain)")
	}
	capOld := int(in.PageSize-in.Reserved) - int(hdrOff) - 8
	capNew := int(in.PageSize-in.Reserved) - 8
	sizes := make([]int, len(cells))
	for i, c := range cells {
		sizes[i] = c.cellBytes
	}
	mid := chooseByteSplit(sizes, false, capNew)
	leftBytes, rightBytes := 0, 0
	for _, c := range cells[:mid] {
		leftBytes += c.cellBytes + 2
	}
	for _, c := range cells[mid:] {
		rightBytes += c.cellBytes + 2
	}

	var groups [][]entry
	if leftBytes <= capOld && rightBytes <= capNew {
		groups = [][]entry{cells[:mid], cells[mid:]}
	} else {
		start := 0
		used := 0
		limit := capOld
		for i, c := range cells {
			need := c.cellBytes + 2
			if need > limit && i == start {
				return nil, fmt.Errorf("btree: leaf cell (%d bytes) exceeds page capacity (%d)", need, limit)
			}
			if i > start && used+need > limit {
				groups = append(groups, cells[start:i])
				start = i
				used = 0
				limit = capNew
			}
			used += need
		}
		groups = append(groups, cells[start:])
	}

	// 3. Allocate K-1 sibling leaf pages.
	newPgnos := make([]pager.PageNo, len(groups)-1)
	newRaws := make([][]byte, len(groups)-1)
	for g := 1; g < len(groups); g++ {
		pgno, raw, err := in.Tx.Allocate(ctx)
		if err != nil {
			return nil, err
		}
		newPgnos[g-1] = pgno
		newRaws[g-1] = raw
	}

	// Re-init old leaf as empty (preserving page-1 DB header when oldPgno == 1
	// and any reserved trailer bytes at the end of the page).
	clear(dirty[int(hdrOff) : len(dirty)-int(in.Reserved)])
	pbOld, _ := format.NewLeafPageWithReserved(format.LeafTable, dirty, uint32(oldPgno), in.Reserved)
	// encodeCell re-encodes one entry, preserving an existing overflow
	// chain or allocating a fresh one when the payload exceeds the leaf
	// inline capacity.
	encodeCell := func(pgno pager.PageNo, e entry, moved bool) (format.CellWriter, error) {
		if e.overflow != 0 {
			if moved {
				if err := in.Tx.PtrmapSet(ctx, pager.PageNo(e.overflow), pager.PtrmapOverflow1, uint32(pgno)); err != nil {
					return format.CellWriter{}, err
				}
			}
			return format.EncodeTableLeafCell(e.rowID, e.payloadSize, e.payload, e.overflow), nil
		}
		_, overflowBytes := format.TableLeafCellSize(e.rowID, uint32(e.payloadSize), in.PageSize, in.Reserved)
		if overflowBytes == 0 {
			return format.EncodeTableLeafCell(e.rowID, e.payloadSize, e.payload, 0), nil
		}
		inlineLen, _ := format.PayloadSplit(format.LeafTable, in.PageSize, in.Reserved, uint32(e.payloadSize))
		fp, err := writeOverflowChain(ctx, in.Tx, e.payload[inlineLen:], in.PageSize, in.Reserved, uint32(pgno))
		if err != nil {
			return format.CellWriter{}, err
		}
		return format.EncodeTableLeafCell(e.rowID, e.payloadSize, e.payload[:inlineLen], fp), nil
	}
	for i, e := range groups[0] {
		cw, err := encodeCell(oldPgno, e, false)
		if err != nil {
			return nil, err
		}
		if err := pbOld.InsertLeafCell(i, cw.Bytes); err != nil {
			return nil, err
		}
	}

	// Fill sibling leaf pages.
	siblings := make([]leafSplitSibling, len(groups)-1)
	for g := 1; g < len(groups); g++ {
		pgno := newPgnos[g-1]
		pbNew, _ := format.NewLeafPageWithReserved(format.LeafTable, newRaws[g-1], uint32(pgno), in.Reserved)
		for i, e := range groups[g] {
			cw, err := encodeCell(pgno, e, true)
			if err != nil {
				return nil, err
			}
			if err := pbNew.InsertLeafCell(i, cw.Bytes); err != nil {
				return nil, err
			}
		}
		prevGroup := groups[g-1]
		// Divider rowID = last rowID of the preceding page; InteriorTable's
		// "rowID <= cell.RowID" descent rule routes correctly.
		siblings[g-1] = leafSplitSibling{
			dividerRowID: prevGroup[len(prevGroup)-1].rowID,
			rightPgno:    pgno,
		}
	}
	return siblings, nil
}

// ictEntry is an interior-table cell in-flight during multi-level split.
type ictEntry struct{ leftChild, rowID int64 }

// splitInteriorTable splits a full InteriorTable page at parentPgno after
// inserting references for a leaf-split's (leftChild, rowID, newChild).
//
// This mirrors the work placeDividerOnParent would do if the page weren't
// full: the old reference to leftChild (cell or rightMost) is removed, and
// two cells are inserted — (leftChild, rowID) and, when leftChild was in a
// cell, (newChild, oldRowID).  When leftChild was the rightMost, newChild
// becomes the rightMost of whichever half owns the pointer.
//
// Returns the divider rowID and the new sibling's pgno for the next level up.
func (in *SplittingInserter) splitInteriorTable(ctx context.Context, parentPgno pager.PageNo,
	leftChild pager.PageNo, rowID int64, newChild pager.PageNo) (int64, pager.PageNo, error) {

	dirty, err := in.Tx.DirtyPage(ctx, parentPgno)
	if err != nil {
		return 0, 0, err
	}
	var hdrOff uint16
	if parentPgno == 1 {
		hdrOff = format.HeaderSize
	}
	bt, err := format.DecodeBTreePage(dirty, uint32(parentPgno), hdrOff)
	if err != nil {
		return 0, 0, err
	}

	wasRightMost := bt.RightMost == uint32(leftChild)
	var oldRowID int64
	foundCell := false

	var cells []ictEntry
	for i := 0; i < int(bt.CellCount); i++ {
		cb, err := bt.CellSlice(i)
		if err != nil {
			return 0, 0, err
		}
		cell, _, err := format.DecodeTableInteriorCell(cb)
		if err != nil {
			return 0, 0, err
		}
		// Remove the cell that referenced leftChild — it is being replaced
		// by (leftChild, rowID) and (newChild, oldRowID).
		if !wasRightMost && int64(cell.LeftChild) == int64(leftChild) {
			oldRowID = cell.RowID
			foundCell = true
			continue
		}
		cells = append(cells, ictEntry{int64(cell.LeftChild), cell.RowID})
	}
	if !wasRightMost && !foundCell {
		return 0, 0, errors.New("btree: parent does not reference split table child")
	}

	// Insert (leftChild, rowID) in rowID order.
	idx := 0
	for ; idx < len(cells); idx++ {
		if cells[idx].rowID > rowID {
			break
		}
	}
	cells = append(cells, ictEntry{})
	copy(cells[idx+1:], cells[idx:])
	cells[idx] = ictEntry{int64(leftChild), rowID}

	// Case B: leftChild was in the cell array — also insert (newChild, oldRowID).
	if !wasRightMost {
		idx2 := 0
		for ; idx2 < len(cells); idx2++ {
			if cells[idx2].rowID > oldRowID {
				break
			}
		}
		cells = append(cells, ictEntry{})
		copy(cells[idx2+1:], cells[idx2:])
		cells[idx2] = ictEntry{int64(newChild), oldRowID}
	}

	mid := len(cells) / 2
	if mid == 0 && len(cells) >= 2 {
		mid = 1
	}
	divider := cells[mid]
	left := cells[:mid]
	right := cells[mid+1:]

	// Sanity check.
	if len(left)+len(right)+1 != len(cells) {
		return 0, 0, fmt.Errorf("splitInteriorTable: cell count mismatch: %d left + %d right + 1 divider != %d total",
			len(left), len(right), len(cells))
	}

	// Allocate new sibling page.
	newPgno, newRaw, err := in.Tx.Allocate(ctx)
	if err != nil {
		return 0, 0, err
	}

	// Rewrite old page with left half.
	oldRightMost := divider.leftChild
	writeInteriorTablePage(dirty, uint32(parentPgno), uint32(oldRightMost), left, in.Reserved)
	if _, err := format.DecodeBTreePage(dirty, uint32(parentPgno), hdrOff); err != nil {
		return 0, 0, fmt.Errorf("splitInteriorTable: corrupt left page pgno=%d: %w", parentPgno, err)
	}

	// Determine the right-most pointer for the new sibling.
	newRightMost := bt.RightMost

	// Case A: leftChild was the old rightMost.  The old rightMost has been
	// replaced, so whoever ends up with the rightmost pointer should point
	// to newChild instead.
	if wasRightMost {
		// The rightmost cell (if any) now belongs to either left or right.
		// The new sibling (right page) inherits bt.RightMost.  Since we
		// replaced bt.RightMost, we need to set it to newChild on whichever
		// side owns the final rightmost reference.
		//
		// After the split, the *right* half gets the rightmost pointer.
		// Update it to newChild.
		newRightMost = uint32(newChild)
	}

	writeInteriorTablePage(newRaw, uint32(newPgno), newRightMost, right, in.Reserved)
	if _, err := format.DecodeBTreePage(newRaw, uint32(newPgno), 0); err != nil {
		return 0, 0, fmt.Errorf("splitInteriorTable: corrupt right page pgno=%d: %w", newPgno, err)
	}

	// Ensure newChild's pointer-map parent is recorded if it stays on parentPgno;
	// the loop below overrides it to newPgno when newChild moves to the right sibling.
	if err := in.Tx.PtrmapSet(ctx, newChild, pager.PtrmapBTree, uint32(parentPgno)); err != nil {
		return 0, 0, err
	}

	// The children that moved to the new sibling are now referenced from
	// the new page, so their pointer-map parents change.
	for _, c := range right {
		if err := in.Tx.PtrmapSet(ctx, pager.PageNo(c.leftChild), pager.PtrmapBTree, uint32(newPgno)); err != nil {
			return 0, 0, err
		}
	}
	if err := in.Tx.PtrmapSet(ctx, pager.PageNo(newRightMost), pager.PtrmapBTree, uint32(newPgno)); err != nil {
		return 0, 0, err
	}

	return divider.rowID, newPgno, nil
}

// writeInteriorTablePage fills a raw page buffer with an InteriorTable
// header and the given cell list and rightMost pointer.
func writeInteriorTablePage(raw []byte, pgno uint32, rightMost uint32, cells []ictEntry, reserved uint32) {
	var hdrOff int
	if pgno == 1 {
		hdrOff = int(format.HeaderSize)
	}
	usable := uint32(len(raw)) - reserved
	clear(raw[hdrOff:usable])
	csb := usable
	if csb == 65536 {
		csb = 0
	}
	raw[hdrOff] = byte(format.InteriorTable)
	cellCount := uint16(len(cells))
	raw[hdrOff+3] = byte(cellCount >> 8)
	raw[hdrOff+4] = byte(cellCount)
	raw[hdrOff+5] = byte(csb >> 8)
	raw[hdrOff+6] = byte(csb)
	raw[hdrOff+8] = byte(rightMost >> 24)
	raw[hdrOff+9] = byte(rightMost >> 16)
	raw[hdrOff+10] = byte(rightMost >> 8)
	raw[hdrOff+11] = byte(rightMost)

	contentStart := int(usable)
	ptrStart := hdrOff + 12
	ptrs := make([]uint16, cellCount)
	for i := len(cells) - 1; i >= 0; i-- {
		cw := format.EncodeTableInteriorCell(uint32(cells[i].leftChild), cells[i].rowID)
		contentStart -= len(cw.Bytes)
		copy(raw[contentStart:contentStart+len(cw.Bytes)], cw.Bytes)
		ptrs[i] = uint16(contentStart)
	}
	for i := uint16(0); i < cellCount; i++ {
		off := ptrStart + int(i)*2
		raw[off] = byte(ptrs[i] >> 8)
		raw[off+1] = byte(ptrs[i])
	}

	// Update CellContentStart to the actual content area start.
	csb = uint32(contentStart)
	if csb == 65536 {
		csb = 0
	}
	raw[hdrOff+5] = byte(csb >> 8)
	raw[hdrOff+6] = byte(csb)
}

// growRoot is invoked when the leaf at root pgno splits and there is no
// parent yet. We:
//
//   - copy root's current bytes into a freshly allocated page X (X
//     becomes the new "left leaf"),
//   - rewrite root in place as InteriorTable with one cell
//     (leftChild=X, rowID=dividerRowID) and rightMost=newSibling.
//
// This keeps RootPage stable, which the analyzer / catalog rely on.
//
// IMPORTANT: when oldRootPgno == 1, the b-tree header on page 1 starts at
// offset 100 (after the 100-byte SQLite DB header), whereas child page X has
// its b-tree header at offset 0. relocatePage1ToChild shifts only the header
// and cell pointer array down to offset 0 while keeping the cell content area
// at identical offsets so all cell pointers and freeblock links remain valid.
func relocatePage1ToChild(src, dst []byte, reserved uint32) error {
	bt, err := format.DecodeBTreePage(src, 1, format.HeaderSize)
	if err != nil {
		return err
	}
	usable := len(src) - int(reserved)
	hdrSize := 8
	if bt.Type.IsInterior() {
		hdrSize = 12
	}
	metaLen := hdrSize + int(bt.CellCount)*2
	clear(dst[:usable])
	copy(dst[:metaLen], src[int(format.HeaderSize):int(format.HeaderSize)+metaLen])
	contentStart := int(bt.CellContentStart)
	if contentStart < usable {
		copy(dst[contentStart:usable], src[contentStart:usable])
	}
	return nil
}

func (in *SplittingInserter) growRoot(ctx context.Context, oldRootPgno pager.PageNo, dividerRowID int64, newSiblingPgno pager.PageNo) error {
	// 1. Allocate new "X" page; copy oldRoot bytes into it.
	xPgno, xRaw, err := in.Tx.Allocate(ctx)
	if err != nil {
		return err
	}
	oldRootDirty, err := in.Tx.DirtyPage(ctx, oldRootPgno)
	if err != nil {
		return err
	}
	var hdrOff uint16
	if oldRootPgno == 1 {
		hdrOff = format.HeaderSize
		if err := relocatePage1ToChild(oldRootDirty, xRaw, in.Reserved); err != nil {
			return err
		}
	} else {
		copy(xRaw, oldRootDirty)
	}
	if err := updateMovedPageChildPtrmaps(ctx, in.Tx, xPgno, xRaw, in.PageSize, in.Reserved); err != nil {
		return err
	}

	// 2. Re-init oldRoot bytes as an InteriorTable page (preserving page 1's
	// 100-byte DB header and any reserved trailer bytes).
	clear(oldRootDirty[int(hdrOff) : len(oldRootDirty)-int(in.Reserved)])
	pbRoot, err := newInteriorPageWithReserved(format.InteriorTable, oldRootDirty, uint32(oldRootPgno), in.Reserved)
	if err != nil {
		return err
	}
	if err := pbRoot.SetRightMost(uint32(newSiblingPgno)); err != nil {
		return err
	}
	cw := format.EncodeTableInteriorCell(uint32(xPgno), dividerRowID)
	if err := pbRoot.InsertLeafCell(0, cw.Bytes); err != nil {
		return err
	}
	// The copied page X and the new sibling are children of oldRoot.
	if err := in.Tx.PtrmapSet(ctx, xPgno, pager.PtrmapBTree, uint32(oldRootPgno)); err != nil {
		return err
	}
	if err := in.Tx.PtrmapSet(ctx, newSiblingPgno, pager.PtrmapBTree, uint32(oldRootPgno)); err != nil {
		return err
	}
	return nil
}

// placeDividerOnParent inserts (leftChild=oldLeafPgno, rowID=dividerRowID)
// at the right position in the parent and updates rightMost if necessary.
//
// Behaviour:
//
//   - If parent's previous rightMost == oldLeafPgno, the parent's
//     rightMost moves to newSiblingPgno and the divider becomes the new
//     last cell.
//   - Otherwise we find the cell whose leftChild was oldLeafPgno (it must
//     exist in this scheme), and replace it with two cells:
//     (leftChild=oldLeafPgno, rowID=divider) and (leftChild=newSibling,
//     rowID=existingCell.rowID). This keeps the divider invariants intact.
//
// Returns ErrParentFull if parent doesn't have room.
func (in *SplittingInserter) placeDividerOnParent(ctx context.Context, parentPgno, oldLeafPgno pager.PageNo, dividerRowID int64, newSiblingPgno pager.PageNo) error {
	dirty, err := in.Tx.DirtyPage(ctx, parentPgno)
	if err != nil {
		return err
	}
	var hdrOff uint16
	if parentPgno == 1 {
		hdrOff = format.HeaderSize
	}
	bt, err := format.DecodeBTreePage(dirty, uint32(parentPgno), hdrOff)
	if err != nil {
		return err
	}
	if bt.Type != format.InteriorTable {
		return ErrNotTableBTree
	}
	pb := format.LoadPageBuilder(bt, dirty)

	// Case A: oldLeaf is parent's rightMost child.
	if bt.RightMost == uint32(oldLeafPgno) {
		cw := format.EncodeTableInteriorCell(uint32(oldLeafPgno), dividerRowID)
		if pb.FreeSpace() < len(cw.Bytes)+2 {
			if err := pb.Defragment(in.PageSize, in.Reserved); err != nil {
				return err
			}
			if pb.FreeSpace() < len(cw.Bytes)+2 {
				return ErrParentFull
			}
		}
		if err := pb.InsertLeafCell(int(pb.CellCount()), cw.Bytes); err != nil {
			return err
		}
		if err := pb.SetRightMost(uint32(newSiblingPgno)); err != nil {
			return err
		}
		return nil
	}

	// Case B: oldLeaf is referenced by an interior cell.
	for i := 0; i < int(bt.CellCount); i++ {
		cellBuf, err := bt.CellSlice(i)
		if err != nil {
			return err
		}
		cell, oldCellSize, err := format.DecodeTableInteriorCell(cellBuf)
		if err != nil {
			return err
		}
		if cell.LeftChild != uint32(oldLeafPgno) {
			continue
		}
		// Replace cell at i: (oldLeaf, divider) and insert new cell at i+1
		// (newSibling, cell.RowID). Check room BEFORE mutating: deleting
		// the old cell frees oldCellSize content bytes plus its 2-byte
		// pointer slot, and defragmenting makes them contiguous.
		cw1 := format.EncodeTableInteriorCell(uint32(oldLeafPgno), dividerRowID)
		cw2 := format.EncodeTableInteriorCell(uint32(newSiblingPgno), cell.RowID)
		needBoth := len(cw1.Bytes) + len(cw2.Bytes) + 4
		if pb.FreeSpace()+oldCellSize+2 < needBoth {
			if err := pb.Defragment(in.PageSize, in.Reserved); err != nil {
				return err
			}
			if pb.FreeSpace()+oldCellSize+2 < needBoth {
				return ErrParentFull
			}
		}
		if err := pb.DeleteCell(i); err != nil {
			return err
		}
		if pb.FreeSpace() < needBoth {
			if err := pb.Defragment(in.PageSize, in.Reserved); err != nil {
				return err
			}
		}
		if err := pb.InsertLeafCell(i, cw1.Bytes); err != nil {
			return err
		}
		if err := pb.InsertLeafCell(i+1, cw2.Bytes); err != nil {
			return err
		}
		return nil
	}
	return errors.New("btree: parent does not reference old leaf (state machine bug)")
}

// newInteriorPage initialises an interior B-Tree page header on raw.
func newInteriorPage(pt format.PageType, raw []byte, pgno uint32) (*format.PageBuilder, error) {
	return newInteriorPageWithReserved(pt, raw, pgno, 0)
}

func newInteriorPageWithReserved(pt format.PageType, raw []byte, pgno, reserved uint32) (*format.PageBuilder, error) {
	if !pt.IsInterior() {
		return nil, format.ErrUnknownPageType
	}
	hdrOff := uint16(0)
	if pgno == 1 {
		hdrOff = format.HeaderSize
	}
	raw[hdrOff] = byte(pt)
	csb := uint32(len(raw)) - reserved
	if csb == 65536 {
		csb = 0
	}
	raw[hdrOff+5] = byte(csb >> 8)
	raw[hdrOff+6] = byte(csb)
	bt, err := format.DecodeBTreePage(raw, pgno, hdrOff)
	if err != nil {
		return nil, err
	}
	return format.LoadPageBuilder(bt, raw), nil
}
