// Package btree write paths — leaf-only Insert / Delete in this file;
// split + parent maintenance in the split file.
package btree

import (
	"context"
	"errors"
	"fmt"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// Sentinel errors for write paths.
var (
	ErrUniqueViolation = errors.New("btree: rowid already exists")
	ErrPageFull        = errors.New("btree: leaf page full (use SplittingInserter for split-capable writes)")
)

// Inserter inserts (rowID, payload) records into a table B-Tree.
// Single leaf page only — NO split. Used by tests and as the
// foundation that split-aware inserters build on top of.
type Inserter struct {
	Tx       *pager.Tx
	RootPage pager.PageNo
	PageSize uint32
	Reserved uint32
}

// Insert places one row into the table B-Tree. Returns ErrUniqueViolation
// if rowID already exists, or ErrPageFull if the leaf cannot accommodate
// the cell. Caller upgrades to the split-aware path when this returns
// ErrPageFull.
func (in *Inserter) Insert(ctx context.Context, rowID int64, payload []byte) error {
	if in.Tx == nil {
		return errors.New("btree: nil tx")
	}

	leafPgno, err := in.findLeafForRowID(ctx, rowID)
	if err != nil {
		return err
	}
	return in.insertIntoLeaf(ctx, leafPgno, rowID, payload)
}

// findLeafForRowID descends from root following InteriorTable cells whose
// rowID >= candidate, ending on the leaf where the row should land.
func (in *Inserter) findLeafForRowID(ctx context.Context, rowID int64) (pager.PageNo, error) {
	pgno := in.RootPage
	for depth := 0; depth < maxBTreeDepth; depth++ {
		raw, err := in.Tx.Page(ctx, pgno)
		if err != nil {
			return 0, err
		}
		var hdrOff uint16
		if pgno == 1 {
			hdrOff = format.HeaderSize
		}
		bt, err := format.DecodeBTreePage(raw, uint32(pgno), hdrOff)
		if err != nil {
			return 0, err
		}
		if bt.Type == format.LeafTable {
			return pgno, nil
		}
		if !bt.Type.IsTable() {
			return 0, ErrNotTableBTree
		}
		// InteriorTable: pick first cell whose rowID >= insert rowID; else
		// rightmost.
		nextChild := bt.RightMost
		for i := 0; i < int(bt.CellCount); i++ {
			cellBuf, err := bt.CellSlice(i)
			if err != nil {
				return 0, err
			}
			cell, _, err := format.DecodeTableInteriorCell(cellBuf)
			if err != nil {
				return 0, err
			}
			if rowID <= cell.RowID {
				nextChild = cell.LeftChild
				break
			}
		}
		pgno = pager.PageNo(nextChild)
	}
	return 0, ErrInvalidRoot
}

// insertIntoLeaf encodes the cell and inserts it at the right position in
// the leaf at leafPgno. Returns ErrUniqueViolation / ErrPageFull as
// described on Insert.
//
// Side-effect: rewrites the leaf page in the supplied Tx (DirtyPage).
func (in *Inserter) insertIntoLeaf(ctx context.Context, leafPgno pager.PageNo, rowID int64, payload []byte) error {
	dirty, err := in.Tx.DirtyPage(ctx, leafPgno)
	if err != nil {
		return err
	}
	var hdrOff uint16
	if leafPgno == 1 {
		hdrOff = format.HeaderSize
	}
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
	totalPayload := uint64(len(payload))
	cellSize, overflow := format.TableLeafCellSize(rowID, uint32(totalPayload), in.PageSize, in.Reserved)
	if pb.FreeSpace() < int(cellSize)+2 {
		// Try defragmenting first; if still no room, page is genuinely full.
		// Check BEFORE allocating overflow pages so ErrPageFull does not leak them.
		if err := pb.Defragment(in.PageSize, in.Reserved); err != nil {
			return err
		}
		if pb.FreeSpace() < int(cellSize)+2 {
			return ErrPageFull
		}
	}

	// Decide inline payload + optional overflow chain.
	var (
		inlineBytes       []byte
		firstOverflowPgno uint32
	)
	if overflow == 0 {
		inlineBytes = payload
	} else {
		// Split payload: first `inline` bytes stay on the leaf cell, the
		// rest is chained across overflow pages. Each overflow page begins
		// with a u32 BE next-page link followed by usable-4 bytes of
		// payload data.
		inlineLen, _ := format.PayloadSplit(format.LeafTable, in.PageSize, in.Reserved, uint32(totalPayload))
		inlineBytes = payload[:inlineLen]
		tail := payload[inlineLen:]

		var err error
		firstOverflowPgno, err = in.writeOverflowChain(ctx, tail, uint32(leafPgno))
		if err != nil {
			return err
		}
	}

	cw := format.EncodeTableLeafCell(rowID, totalPayload, inlineBytes, firstOverflowPgno)
	if int(cellSize) != len(cw.Bytes) {
		return errors.New("btree: cell size estimate mismatch")
	}
	if err := pb.InsertLeafCell(idx, cw.Bytes); err != nil {
		return err
	}
	return nil
}

// writeOverflowChain is the shared helper: it allocates pages and chains
// them together to hold `tail` bytes. Returns the first overflow page
// number; subsequent pages are reachable via the leading u32 BE link in
// each page. The overflow-page layout is agnostic to which cell type
// spawned it (LeafTable / LeafIndex / InteriorIndex all share it).
//
// Each page layout (overflow):
//
//	[0..4)   u32 BE  next-page pgno (0 if last)
//	[4..U)   payload bytes
//
// where U = pageSize - reservedPerPage.
func writeOverflowChain(ctx context.Context, tx *pager.Tx, tail []byte, pageSize, reserved uint32, ptrParent uint32) (uint32, error) {
	usable := int(pageSize) - int(reserved)
	dataPerPage := usable - 4
	if dataPerPage <= 0 {
		return 0, errors.New("btree: usable size too small for overflow")
	}

	// Allocate all needed pages first to know the next-page links.
	type alloc struct {
		pgno pager.PageNo
		raw  []byte
	}
	var pages []alloc
	for off := 0; off < len(tail); off += dataPerPage {
		pgno, raw, err := tx.Allocate(ctx)
		if err != nil {
			return 0, err
		}
		pages = append(pages, alloc{pgno: pgno, raw: raw})
	}

	for i, p := range pages {
		// Zero the page (Allocate already does so but be explicit).
		for j := range p.raw {
			p.raw[j] = 0
		}
		// next link
		next := uint32(0)
		if i+1 < len(pages) {
			next = uint32(pages[i+1].pgno)
		}
		p.raw[0] = byte(next >> 24)
		p.raw[1] = byte(next >> 16)
		p.raw[2] = byte(next >> 8)
		p.raw[3] = byte(next)
		// Pointer-map entries: the first overflow page names the btree
		// page holding the cell, later pages name their predecessor.
		if ptrParent != 0 {
			etype := uint8(pager.PtrmapOverflow1)
			parent := ptrParent
			if i > 0 {
				etype = pager.PtrmapOverflow2
				parent = uint32(pages[i-1].pgno)
			}
			if err := tx.PtrmapSet(ctx, p.pgno, etype, parent); err != nil {
				return 0, err
			}
		}
		// payload bytes
		offSrc := i * dataPerPage
		end := offSrc + dataPerPage
		if end > len(tail) {
			end = len(tail)
		}
		copy(p.raw[4:4+(end-offSrc)], tail[offSrc:end])
	}
	return uint32(pages[0].pgno), nil
}

// writeOverflowChain on Inserter is a thin wrapper around the package
// helper, kept so existing callers don't need to change.
func (in *Inserter) writeOverflowChain(ctx context.Context, tail []byte, ptrParent uint32) (uint32, error) {
	return writeOverflowChain(ctx, in.Tx, tail, in.PageSize, in.Reserved, ptrParent)
}

// Deleter removes (rowID, ...) records from a table B-Tree.
type Deleter struct {
	Tx       *pager.Tx
	RootPage pager.PageNo
	PageSize uint32
	Reserved uint32
}

// Delete removes the row identified by rowID from the table B-Tree.
// Returns nil if no such row exists (idempotent).
// After deletion, checks if the leaf is underfilled and
// attempts lazy merge with siblings.
func (de *Deleter) Delete(ctx context.Context, rowID int64) error {
	if de.Tx == nil {
		return errors.New("btree: nil tx")
	}
	leafPgno, ancestors, err := de.descend(ctx, rowID)
	if err != nil {
		return err
	}
	dirty, err := de.Tx.DirtyPage(ctx, leafPgno)
	if err != nil {
		return err
	}
	var hdrOff uint16
	if leafPgno == 1 {
		hdrOff = format.HeaderSize
	}
	bt, err := format.DecodeBTreePage(dirty, uint32(leafPgno), hdrOff)
	if err != nil {
		return err
	}
	pb := format.LoadPageBuilder(bt, dirty)
	idx, exact, err := pb.FindLeafTablePosition(rowID, de.PageSize, de.Reserved)
	if err != nil {
		return err
	}
	if !exact {
		return nil
	}
	// Free the deleted cell's overflow chain before the cell bytes are
	// overwritten (SQLite's freeOverflow()).
	if err := freeOverflowChain(ctx, de.Tx, de.PageSize, de.Reserved, pb, idx); err != nil {
		return err
	}
	if err := pb.DeleteCell(idx); err != nil {
		return err
	}

	// If page is now underfilled, try lazy merge with siblings.
	if err := de.tryMergeLeaf(ctx, leafPgno, ancestors); err != nil {
		return fmt.Errorf("btree: delete succeeded but lazy merge failed: %w", err)
	}
	return nil
}

// freeOverflowChain returns the deleted cell's overflow pages to the
// freelist, walking the chain through its next-page links. The cell must
// still be live on pb (call before DeleteCell).
func freeOverflowChain(ctx context.Context, tx *pager.Tx, pageSize, reserved uint32, pb *format.PageBuilder, cellIdx int) error {
	cellBytes := pb.CellBytes(cellIdx)
	if cellBytes == nil {
		return nil
	}
	cell, _, err := format.DecodeTableLeafCell(cellBytes, pageSize, reserved)
	if err != nil {
		return nil // not a leaf cell (interior or malformed): nothing to free
	}
	return freeOverflowPages(ctx, tx, cell.OverflowFirstPage)
}

// descend walks from root, returning (leafPgno, ancestors). ancestors
// are the interior pgnos on the path excluding the leaf.
func (de *Deleter) descend(ctx context.Context, rowID int64) (pager.PageNo, []pager.PageNo, error) {
	pgno := de.RootPage
	var ancestors []pager.PageNo
	for depth := 0; depth < maxBTreeDepth; depth++ {
		raw, err := de.Tx.Page(ctx, pgno)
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
			return pgno, ancestors, nil
		}
		if bt.Type != format.InteriorTable {
			return 0, nil, ErrNotTableBTree
		}
		ancestors = append(ancestors, pgno)
		nextChild := bt.RightMost
		for i := 0; i < int(bt.CellCount); i++ {
			cellBuf, err := bt.CellSlice(i)
			if err != nil {
				return 0, nil, err
			}
			cell, _, err := format.DecodeTableInteriorCell(cellBuf)
			if err != nil {
				return 0, nil, err
			}
			if rowID <= cell.RowID {
				nextChild = cell.LeftChild
				break
			}
		}
		pgno = pager.PageNo(nextChild)
	}
	return 0, nil, ErrInvalidRoot
}

// tryMergeLeaf checks if leafPgno is underfilled (< 1/3 of usable space)
// and if so, attempts to merge its cells into a sibling. The merge is
// "lazy": if the sibling doesn't have enough space, we just leave the
// leaf underfilled (it will be reused for future inserts).
func (de *Deleter) tryMergeLeaf(ctx context.Context, leafPgno pager.PageNo, ancestors []pager.PageNo) error {
	// Read the leaf to check fill ratio.
	leafPage, err := de.Tx.DirtyPage(ctx, leafPgno)
	if err != nil {
		return err
	}
	var hdrOff uint16
	if leafPgno == 1 {
		hdrOff = format.HeaderSize
	}
	leafBT, err := format.DecodeBTreePage(leafPage, uint32(leafPgno), hdrOff)
	if err != nil {
		return err
	}

	leafUsed := leafUsedSpace(leafBT, hdrOff, de.PageSize, de.Reserved)
	usable := de.PageSize - de.Reserved
	// Only trigger merge below 1/4 fill.
	if leafUsed*4 >= usable {
		return nil
	}

	// Root leaf: nothing to merge or free.
	if len(ancestors) == 0 {
		return nil
	}

	parentPgno := ancestors[len(ancestors)-1]
	parentPage, err := de.Tx.DirtyPage(ctx, parentPgno)
	if err != nil {
		return err
	}
	var parentHdrOff uint16
	if parentPgno == 1 {
		parentHdrOff = format.HeaderSize
	}
	parentBT, err := format.DecodeBTreePage(parentPage, uint32(parentPgno), parentHdrOff)
	if err != nil {
		return err
	}

	// Find a sibling for this leaf in the parent.
	leafIdx, siblingPgno, mode := findSiblingInParent(parentBT, leafPgno)
	if leafBT.CellCount == 0 {
		if siblingPgno == 0 || siblingPgno == leafPgno {
			if len(ancestors) == 1 && parentBT.CellCount == 0 && pager.PageNo(parentBT.RightMost) == leafPgno {
				clear(parentPage[parentHdrOff:usable])
				_, _ = format.NewLeafPageWithReserved(format.LeafTable, parentPage, uint32(parentPgno), de.Reserved)
				return de.Tx.Free(ctx, leafPgno)
			}
			return nil
		}
		return de.detachAndBalance(ctx, leafPgno, siblingPgno, leafIdx, mode, parentPage, parentBT, ancestors)
	}
	if siblingPgno == 0 || siblingPgno == leafPgno {
		return nil
	}

	// Check sibling's fill ratio.
	sibPage, err := de.Tx.DirtyPage(ctx, siblingPgno)
	if err != nil {
		return err
	}
	var sibHdrOff uint16
	if siblingPgno == 1 {
		sibHdrOff = format.HeaderSize
	}
	sibBT, err := format.DecodeBTreePage(sibPage, uint32(siblingPgno), sibHdrOff)
	if err != nil {
		return err
	}
	sibUsed := leafUsedSpace(sibBT, sibHdrOff, de.PageSize, de.Reserved)

	// Lazy: if sibling + leaf cells wouldn't fit, skip merge.
	if sibUsed+leafUsed > usable*3/4 {
		return nil
	}

	// Merge: read cells from both pages, redistribute. Cell bytes are
	// copied because the source slices alias the page buffers, which are
	// overwritten while the sibling is rebuilt below.
	var cells []leafCell
	var movedOverflows []uint32
	collect := func(bt *format.BTreePage, trackOverflow bool) error {
		for i := 0; i < int(bt.CellCount); i++ {
			cb, err := bt.CellSlice(i)
			if err != nil {
				return err
			}
			tc, n, err := format.DecodeTableLeafCell(cb, de.PageSize, de.Reserved)
			if err != nil {
				return err
			}
			if trackOverflow && tc.OverflowFirstPage != 0 {
				movedOverflows = append(movedOverflows, tc.OverflowFirstPage)
			}
			data := make([]byte, n)
			copy(data, cb[:n])
			cells = append(cells, leafCell{rowID: tc.RowID, data: data})
		}
		return nil
	}
	if err := collect(leafBT, true); err != nil {
		return err
	}
	if err := collect(sibBT, false); err != nil {
		return err
	}

	// Sort by rowID.
	sortLeafCells(cells)

	// Clear leaf page and rebuild sibling with all cells. The sibling
	// builder must reflect the cleared page state, so clearLeafPage
	// returns it (a fresh snapshot of the current page would also work).
	// Defragment after clearing: DeleteCell leaves dead bytes behind and
	// cellContentStart does not move, so without defragmentation the
	// rebuild would run out of contiguous space long before the page is
	// actually full.
	clearLeafPage(de, leafPage, leafBT, hdrOff)
	sibPB := clearLeafPage(de, sibPage, sibBT, sibHdrOff)
	if err := sibPB.Defragment(de.PageSize, de.Reserved); err != nil {
		return err
	}
	for ci := range cells {
		if err := sibPB.InsertLeafCell(int(sibPB.CellCount()), cells[ci].data); err != nil {
			return err
		}
	}
	for _, ovfl := range movedOverflows {
		if err := de.Tx.PtrmapSet(ctx, pager.PageNo(ovfl), pager.PtrmapOverflow1, uint32(siblingPgno)); err != nil {
			return err
		}
	}

	// Update the parent: the merged cells live in the sibling.
	return de.detachAndBalance(ctx, leafPgno, siblingPgno, leafIdx, mode, parentPage, parentBT, ancestors)
}

func prepareChildForPage1(childRaw []byte, pageSize, reserved uint32) (src []byte, metaLen int, contentStart uint32, fits bool, err error) {
	bt, err := format.DecodeBTreePage(childRaw, 2, 0)
	if err != nil {
		return nil, 0, 0, false, err
	}
	hdrSize := 8
	if bt.Type.IsInterior() {
		hdrSize = 12
	}
	metaLen = hdrSize + int(bt.CellCount)*2
	if int(bt.CellContentStart) >= int(format.HeaderSize)+metaLen {
		return childRaw, metaLen, bt.CellContentStart, true, nil
	}
	cp := append([]byte(nil), childRaw...)
	pb := format.LoadPageBuilder(bt, cp)
	if err := pb.Defragment(pageSize, reserved); err != nil {
		return nil, 0, 0, false, err
	}
	if pb.FreeSpace() < int(format.HeaderSize) {
		return nil, 0, 0, false, nil
	}
	return cp, metaLen, uint32(metaLen + pb.FreeSpace()), true, nil
}

func (de *Deleter) detachAndBalance(ctx context.Context, leafPgno, siblingPgno pager.PageNo, leafIdx int, mode siblingMode, parentPage []byte, parentBT *format.BTreePage, ancestors []pager.PageNo) error {
	parentPgno := ancestors[len(ancestors)-1]
	if len(ancestors) == 1 && parentPgno == 1 && parentBT.CellCount == 1 {
		sibRaw, err := de.Tx.Page(ctx, siblingPgno)
		if err != nil {
			return err
		}
		_, _, _, fits, err := prepareChildForPage1(sibRaw, de.PageSize, de.Reserved)
		if err != nil {
			return err
		}
		if !fits {
			return nil
		}
	}
	parentPB := format.LoadPageBuilder(parentBT, parentPage)
	_ = parentPB.DeleteCell(leafIdx)
	if mode == siblingIsRightMost {
		_ = parentPB.SetRightMost(uint32(siblingPgno))
	}
	if err := de.Tx.Free(ctx, leafPgno); err != nil {
		return err
	}
	if parentPB.CellCount() == 0 {
		return de.fixEmptyInterior(ctx, ancestors, siblingPgno)
	}
	return nil
}

func (de *Deleter) fixEmptyInterior(ctx context.Context, ancestors []pager.PageNo, onlyChild pager.PageNo) error {
	usable := de.PageSize - de.Reserved
	for level := len(ancestors) - 1; ; level-- {
		curPgno := ancestors[level]
		if level == 0 {
			rootPage, err := de.Tx.DirtyPage(ctx, curPgno)
			if err != nil {
				return err
			}
			childRaw, err := de.Tx.Page(ctx, onlyChild)
			if err != nil {
				return err
			}
			if curPgno == 1 {
				src, metaLen, contentStart, fits, err := prepareChildForPage1(childRaw, de.PageSize, de.Reserved)
				if err != nil {
					return err
				}
				if !fits {
					return nil
				}
				clear(rootPage[format.HeaderSize:usable])
				copy(rootPage[format.HeaderSize:int(format.HeaderSize)+metaLen], src[:metaLen])
				copy(rootPage[contentStart:usable], src[contentStart:usable])
			} else {
				copy(rootPage[:usable], childRaw[:usable])
			}
			if err := updateMovedPageChildPtrmaps(ctx, de.Tx, curPgno, rootPage, de.PageSize, de.Reserved); err != nil {
				return err
			}
			return de.Tx.Free(ctx, onlyChild)
		}

		gpPgno := ancestors[level-1]
		gpPage, err := de.Tx.DirtyPage(ctx, gpPgno)
		if err != nil {
			return err
		}
		var gpHdrOff uint16
		if gpPgno == 1 {
			gpHdrOff = format.HeaderSize
		}
		gpBT, err := format.DecodeBTreePage(gpPage, uint32(gpPgno), gpHdrOff)
		if err != nil {
			return err
		}
		gpIdx, unclePgno, gpMode := findSiblingInParent(gpBT, curPgno)
		if unclePgno == 0 || unclePgno == curPgno {
			return nil
		}
		gpCell, _ := decodeInteriorCell(gpBT, gpIdx)
		dividerRowID := gpCell.RowID

		unclePage, err := de.Tx.DirtyPage(ctx, unclePgno)
		if err != nil {
			return err
		}
		uncleBT, err := format.DecodeBTreePage(unclePage, uint32(unclePgno), 0)
		if err != nil {
			return err
		}
		unclePB := format.LoadPageBuilder(uncleBT, unclePage)
		var absorbCell []byte
		if gpMode == siblingViaCell {
			absorbCell = format.EncodeTableInteriorCell(uint32(onlyChild), dividerRowID).Bytes
		} else {
			absorbCell = format.EncodeTableInteriorCell(uncleBT.RightMost, dividerRowID).Bytes
		}
		minFree := len(absorbCell) + 2
		if level == 1 && gpPgno == 1 && gpBT.CellCount == 1 {
			minFree += int(format.HeaderSize)
		}
		if unclePB.FreeSpace() < minFree {
			if err := unclePB.Defragment(de.PageSize, de.Reserved); err != nil {
				return err
			}
		}
		if unclePB.FreeSpace() >= minFree {
			if gpMode == siblingViaCell {
				_ = unclePB.InsertLeafCell(0, absorbCell)
			} else {
				_ = unclePB.InsertLeafCell(int(unclePB.CellCount()), absorbCell)
				_ = unclePB.SetRightMost(uint32(onlyChild))
			}
			if err := de.Tx.PtrmapSet(ctx, onlyChild, pager.PtrmapBTree, uint32(unclePgno)); err != nil {
				return err
			}
			gpPB := format.LoadPageBuilder(gpBT, gpPage)
			_ = gpPB.DeleteCell(gpIdx)
			if gpMode == siblingIsRightMost {
				_ = gpPB.SetRightMost(uint32(unclePgno))
			}
			if err := de.Tx.Free(ctx, curPgno); err != nil {
				return err
			}
			if gpPB.CellCount() == 0 {
				onlyChild = unclePgno
				continue
			}
			return nil
		}

		curPage, err := de.Tx.DirtyPage(ctx, curPgno)
		if err != nil {
			return err
		}
		curBT, err := format.DecodeBTreePage(curPage, uint32(curPgno), 0)
		if err != nil {
			return err
		}
		curPB := format.LoadPageBuilder(curBT, curPage)
		_ = curPB.Defragment(de.PageSize, de.Reserved)
		gpPB := format.LoadPageBuilder(gpBT, gpPage)

		var (
			movedChild      uint32
			newDividerRowID int64
			newGPLeftChild  uint32
		)
		if gpMode == siblingViaCell {
			u0, _, _ := format.DecodeTableInteriorCell(unclePB.CellBytes(0))
			movedChild = u0.LeftChild
			newDividerRowID = u0.RowID
			newGPLeftChild = uint32(curPgno)
			_ = curPB.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(onlyChild), dividerRowID).Bytes)
			_ = curPB.SetRightMost(movedChild)
			_ = unclePB.DeleteCell(0)
		} else {
			lastIdx := int(unclePB.CellCount()) - 1
			uLast, _, _ := format.DecodeTableInteriorCell(unclePB.CellBytes(lastIdx))
			movedChild = unclePB.RightMost()
			newDividerRowID = uLast.RowID
			newGPLeftChild = uint32(unclePgno)
			_ = curPB.InsertLeafCell(0, format.EncodeTableInteriorCell(movedChild, dividerRowID).Bytes)
			_ = curPB.SetRightMost(uint32(onlyChild))
			_ = unclePB.DeleteCell(lastIdx)
			_ = unclePB.SetRightMost(uLast.LeftChild)
		}

		newGPCell := format.EncodeTableInteriorCell(newGPLeftChild, newDividerRowID).Bytes
		_ = gpPB.DeleteCell(gpIdx)
		if gpPB.FreeSpace() < len(newGPCell)+2 {
			if err := gpPB.Defragment(de.PageSize, de.Reserved); err != nil {
				return err
			}
		}
		if err := gpPB.InsertLeafCell(gpIdx, newGPCell); err != nil {
			return err
		}
		if err := de.Tx.PtrmapSet(ctx, pager.PageNo(movedChild), pager.PtrmapBTree, uint32(curPgno)); err != nil {
			return err
		}
		return nil
	}
}

// freeOverflowPages returns an overflow page chain starting at firstPgno to
// the freelist.
func freeOverflowPages(ctx context.Context, tx *pager.Tx, firstPgno uint32) error {
	pgno := firstPgno
	var visited map[uint32]struct{}
	for pgno != 0 {
		if visited == nil {
			visited = make(map[uint32]struct{})
		}
		if _, seen := visited[pgno]; seen {
			return format.ErrCellOverflow
		}
		visited[pgno] = struct{}{}
		page, err := tx.Page(ctx, pager.PageNo(pgno))
		if err != nil {
			return err
		}
		next := uint32(0)
		if len(page) >= 4 {
			next = uint32(page[0])<<24 | uint32(page[1])<<16 | uint32(page[2])<<8 | uint32(page[3])
		}
		if err := tx.Free(ctx, pager.PageNo(pgno)); err != nil {
			return err
		}
		pgno = next
	}
	return nil
}

// updateMovedPageChildPtrmaps re-parents all child B-tree pages and overflow1
// chains referenced by a page whose bytes were copied into dstPgno (e.g.
// growRoot / growRootIndex).
func updateMovedPageChildPtrmaps(ctx context.Context, tx *pager.Tx, dstPgno pager.PageNo, raw []byte, pageSize, reserved uint32) error {
	var hdrOff uint16
	if dstPgno == 1 {
		hdrOff = format.HeaderSize
	}
	bt, err := format.DecodeBTreePage(raw, uint32(dstPgno), hdrOff)
	if err != nil {
		return err
	}
	for i := 0; i < int(bt.CellCount); i++ {
		cb, _ := bt.CellSlice(i)
		switch bt.Type {
		case format.LeafTable:
			c, _, err := format.DecodeTableLeafCell(cb, pageSize, reserved)
			if err != nil {
				return err
			}
			if c.OverflowFirstPage != 0 {
				if err := tx.PtrmapSet(ctx, pager.PageNo(c.OverflowFirstPage), pager.PtrmapOverflow1, uint32(dstPgno)); err != nil {
					return err
				}
			}
		case format.InteriorTable:
			c, _, err := format.DecodeTableInteriorCell(cb)
			if err != nil {
				return err
			}
			if err := tx.PtrmapSet(ctx, pager.PageNo(c.LeftChild), pager.PtrmapBTree, uint32(dstPgno)); err != nil {
				return err
			}
		case format.LeafIndex:
			c, _, err := format.DecodeIndexLeafCell(cb, pageSize, reserved)
			if err != nil {
				return err
			}
			if c.OverflowFirstPage != 0 {
				if err := tx.PtrmapSet(ctx, pager.PageNo(c.OverflowFirstPage), pager.PtrmapOverflow1, uint32(dstPgno)); err != nil {
					return err
				}
			}
		case format.InteriorIndex:
			c, _, err := format.DecodeIndexInteriorCell(cb, pageSize, reserved)
			if err != nil {
				return err
			}
			if err := tx.PtrmapSet(ctx, pager.PageNo(c.LeftChild), pager.PtrmapBTree, uint32(dstPgno)); err != nil {
				return err
			}
			if c.OverflowFirstPage != 0 {
				if err := tx.PtrmapSet(ctx, pager.PageNo(c.OverflowFirstPage), pager.PtrmapOverflow1, uint32(dstPgno)); err != nil {
					return err
				}
			}
		}
	}
	if bt.Type.IsInterior() && bt.RightMost != 0 {
		if err := tx.PtrmapSet(ctx, pager.PageNo(bt.RightMost), pager.PtrmapBTree, uint32(dstPgno)); err != nil {
			return err
		}
	}
	return nil
}

// chooseByteSplit chooses a split index in [1, len(sizes)-1] that minimizes the
// larger half's on-page byte footprint (cell bytes + 2-byte pointer each).
// When liftDivider is true, sizes[mid] is lifted out of both halves (index
// B-Tree split); otherwise sizes[:mid] goes left and sizes[mid:] goes right.
func chooseByteSplit(sizes []int, liftDivider bool, maxHalf int) int {
	n := len(sizes)
	if n <= 2 {
		return n / 2
	}
	prefix := make([]int, n+1)
	for i, sz := range sizes {
		prefix[i+1] = prefix[i] + sz + 2
	}
	total := prefix[n]
	bestMid := n / 2
	bestMax := total + 1
	end := n - 1
	if liftDivider && n >= 3 {
		// Prefer leaving at least one entry on both sides when it fits.
		for mid := 1; mid < n-1; mid++ {
			left := prefix[mid]
			right := total - prefix[mid+1]
			hi := left
			if right > hi {
				hi = right
			}
			if hi < bestMax {
				bestMax = hi
				bestMid = mid
			}
		}
		if bestMax <= maxHalf {
			return bestMid
		}
	}
	for mid := 1; mid <= end; mid++ {
		left := prefix[mid]
		var right int
		if liftDivider {
			right = total - prefix[mid+1]
		} else {
			right = total - prefix[mid]
		}
		hi := left
		if right > hi {
			hi = right
		}
		if hi < bestMax {
			bestMax = hi
			bestMid = mid
		}
	}
	return bestMid
}

// leafCell holds a single table leaf cell with its rowID for sorting.
type leafCell struct {
	rowID int64
	data  []byte
}

// sortLeafCells sorts cells by rowID ascending (insertion sort, small N).
func sortLeafCells(cells []leafCell) {
	for i := 1; i < len(cells); i++ {
		for j := i; j > 0 && cells[j].rowID < cells[j-1].rowID; j-- {
			cells[j], cells[j-1] = cells[j-1], cells[j]
		}
	}
}

// clearLeafPage removes all cells from a leaf page, resetting it to empty,
// and returns the PageBuilder for the cleared page (callers reuse it to
// rebuild the page).
func clearLeafPage(_ *Deleter, page []byte, bt *format.BTreePage, _ uint16) *format.PageBuilder {
	pb := format.LoadPageBuilder(bt, page)
	for i := int(pb.CellCount()) - 1; i >= 0; i-- {
		_ = pb.DeleteCell(i)
	}
	return pb
}

// leafUsedSpace returns the bytes occupied by a leaf page: b-tree header,
// cell pointer array and the actual encoded size of every cell. Cell
// content is counted directly because PageBuilder.DeleteCell leaves dead
// bytes in place (cellContentStart does not shrink on delete).
func leafUsedSpace(bt *format.BTreePage, hdrOff uint16, pageSize, reserved uint32) uint32 {
	used := uint32(8) + uint32(bt.CellCount)*2
	for i := 0; i < int(bt.CellCount); i++ {
		cb, err := bt.CellSlice(i)
		if err != nil {
			continue
		}
		_, n, err := format.DecodeTableLeafCell(cb, pageSize, reserved)
		if err != nil {
			continue
		}
		used += uint32(n)
	}
	return used
}

// siblingMode describes how a merged leaf relates to its sibling in the
// parent's cell array.
type siblingMode int

const (
	// siblingViaCell: the leaf has a divider cell (it is some cell's left
	// child); the merged cells live in the right sibling, so the leaf's
	// divider cell is deleted. The right sibling is either the next cell's
	// left child or (for the last cell) the parent's RightMost pointer.
	siblingViaCell siblingMode = iota
	// siblingIsRightMost: the leaf IS the parent's RightMost child (no
	// divider cell); the merged cells live in the last cell's left child,
	// which becomes the new RightMost pointer.
	siblingIsRightMost
)

// findSiblingInParent locates leafPgno in the parent interior page and
// returns (leafIdx, siblingPgno, mode). Prefers the right sibling.
func findSiblingInParent(parentBT *format.BTreePage, leafPgno pager.PageNo) (int, pager.PageNo, siblingMode) {
	for i := 0; i < int(parentBT.CellCount); i++ {
		cellBuf, err := parentBT.CellSlice(i)
		if err != nil {
			continue
		}
		cell, _, err := format.DecodeTableInteriorCell(cellBuf)
		if err != nil {
			continue
		}
		if pager.PageNo(cell.LeftChild) == leafPgno {
			if i+1 < int(parentBT.CellCount) {
				// Right sibling: next cell's left child.
				cellBuf, err := parentBT.CellSlice(i + 1)
				if err == nil {
					nc, _, err := format.DecodeTableInteriorCell(cellBuf)
					if err == nil {
						return i, pager.PageNo(nc.LeftChild), siblingViaCell
					}
				}
			} else if parentBT.RightMost != 0 && pager.PageNo(parentBT.RightMost) != leafPgno {
				// Last cell's child: its right sibling is the parent's
				// rightmost child.
				return i, pager.PageNo(parentBT.RightMost), siblingViaCell
			}
			// Only a left sibling exists; merging left would need a
			// divider-rowid update, so skip the merge (the leaf stays
			// underfilled and is reused by later inserts).
			return -1, 0, siblingViaCell
		}
	}
	// Leaf is the parent's RightMost child: merge into the last cell's
	// left child (the left sibling). No divider cell is involved.
	if parentBT.RightMost != 0 && pager.PageNo(parentBT.RightMost) == leafPgno && parentBT.CellCount > 0 {
		cellBuf, err := parentBT.CellSlice(int(parentBT.CellCount) - 1)
		if err == nil {
			cell, _, err := format.DecodeTableInteriorCell(cellBuf)
			if err == nil {
				return int(parentBT.CellCount) - 1, pager.PageNo(cell.LeftChild), siblingIsRightMost
			}
		}
	}
	return -1, 0, siblingViaCell
}

// findLeafForRowID is shared with Inserter.
func (de *Deleter) findLeafForRowID(ctx context.Context, rowID int64) (pager.PageNo, error) {
	in := &Inserter{Tx: de.Tx, RootPage: de.RootPage, PageSize: de.PageSize, Reserved: de.Reserved}
	return in.findLeafForRowID(ctx, rowID)
}
