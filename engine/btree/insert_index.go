// Package btree write path for secondary indexes.
//
// IndexInserter mirrors SplittingInserter for index B-Trees. The main
// differences vs the table variant:
//
//   - Cell payload is a full SQLite record whose trailing column is the
//     table's rowID; the cell has no separate rowID varint (LeafIndex /
//     InteriorIndex byte layout, fileformat2 §1.5.2 / §1.5.3).
//   - Interior cells carry key records too (not just left-child pointers),
//     matching how IndexCursor's in-order walk is written.
//   - Descent + leaf position use SQLite record comparison (via the same
//     compareRecordPrefix helper the read cursor uses) rather than int64
//     rowID comparison.
//
// The multi-level split scheme is inherited from SplittingInserter: a leaf
// split promotes a divider payload into the parent (or grows the root when
// the leaf IS the root); if the parent is also full it is split recursively
// up to the root, which is grown if needed.
package btree

import (
	"context"
	"errors"
	"fmt"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// IndexInserter inserts index-b-tree records with leaf split + one-level
// parent maintenance.
//
// The user-facing key is the record itself: since every index record ends
// with the table rowID, records are always distinct as records. UNIQUE
// enforcement checks the leading key columns (excluding rowid): if
// Unique is true and none of the leading columns are NULL, Insert probes
// for an existing entry with the same leading columns and returns
// ErrIndexUniqueViolation on a match. NULL columns skip the check
// (SQLite's "NULL is distinct" rule).
type IndexInserter struct {
	Tx       *pager.Tx
	RootPage pager.PageNo
	PageSize uint32
	Reserved uint32
	Unique   bool
	// UniqueCols is the number of leading columns that participate in a
	// UNIQUE check. Zero means "all but the trailing rowid column", which
	// matches ordinary rowid-table secondary indexes. WITHOUT ROWID primary
	// storage and secondary indexes with a multi-column PK suffix set this
	// explicitly.
	UniqueCols int
	// KeySpecs carries DESC / COLLATE for leading user-key columns. Trailing
	// rowid or WITHOUT ROWID PK-suffix columns omit specs and sort BINARY ASC.
	KeySpecs []KeySpec
}

// ErrIndexUniqueViolation signals a UNIQUE index conflict.
var ErrIndexUniqueViolation = errors.New("btree: UNIQUE constraint failed")

// Insert places one record into the index B-Tree.
func (in *IndexInserter) Insert(ctx context.Context, payload []byte) error {
	if in.Tx == nil {
		return errors.New("btree: nil tx")
	}

	keyRec, _, err := format.DecodeRecord(payload)
	if err != nil {
		return err
	}

	if in.Unique && len(keyRec.Values) >= 1 {
		uniqueCols := in.UniqueCols
		if uniqueCols <= 0 {
			if len(keyRec.Values) < 2 {
				uniqueCols = len(keyRec.Values)
			} else {
				uniqueCols = len(keyRec.Values) - 1
			}
		}
		if uniqueCols > len(keyRec.Values) {
			uniqueCols = len(keyRec.Values)
		}
		leading := keyRec.Values[:uniqueCols]
		hasNull := false
		for _, v := range leading {
			if v.Kind == format.ValueNull {
				hasNull = true
				break
			}
		}
		if !hasNull {
			cur := NewIndexCursor(in.Tx.AsReader(), in.RootPage)
			cur.KeySpecs = in.KeySpecs
			if err := cur.SeekGE(ctx, leading); err != nil {
				cur.Close()
				return err
			}
			if cur.Valid() && CompareRecordPrefix(cur.Key(), leading, in.KeySpecs) == 0 {
				cur.Close()
				return ErrIndexUniqueViolation
			}
			cur.Close()
		}
	}

	leafPgno, ancestors, err := in.descend(ctx, keyRec)
	if err != nil {
		return err
	}

	if err := in.insertIntoLeafIndexNoSplit(ctx, leafPgno, payload); err == nil {
		return nil
	} else if !errors.Is(err, ErrPageFull) {
		return fmt.Errorf("insertIntoLeafIndexNoSplit: %w", err)
	}

	dividerPayload, newPgno, err := in.splitLeafIndex(ctx, leafPgno, payload, keyRec)
	if err != nil {
		return fmt.Errorf("splitLeafIndex: %w", err)
	}

	leftChild := leafPgno
	rightChild := newPgno

	for len(ancestors) > 0 {
		parentPgno := ancestors[len(ancestors)-1]
		ancestors = ancestors[:len(ancestors)-1]

		err := in.placeDividerOnParentIndex(ctx, parentPgno, leftChild, dividerPayload, rightChild)
		if err == nil {
			// The new right sibling is now referenced from parentPgno.
			if err := in.Tx.PtrmapSet(ctx, rightChild, pager.PtrmapBTree, uint32(parentPgno)); err != nil {
				return err
			}
			return nil
		}
		if !errors.Is(err, ErrParentFull) {
			return fmt.Errorf("placeDividerOnParentIndex parent=%d: %w", parentPgno, err)
		}

		dividerPayload, rightChild, err = in.splitInteriorIndex(ctx, parentPgno,
			dividerPayload, rightChild)
		if err != nil {
			return fmt.Errorf("splitInteriorIndex parent=%d: %w", parentPgno, err)
		}
		leftChild = parentPgno
	}

	return in.growRootIndex(ctx, leftChild, dividerPayload, rightChild)
}

// descend walks from root, returning (leafPgno, ancestors excluding leaf).
// Uses SQLite record compare via compareRecordPrefix.
func (in *IndexInserter) descend(ctx context.Context, keyRec format.Record) (pager.PageNo, []pager.PageNo, error) {
	pgno := in.RootPage
	var ancestors []pager.PageNo
	pageSize := in.PageSize
	reserved := in.Reserved
	usable := int(pageSize) - int(reserved)
	fetch := func(p uint32) ([]byte, error) {
		return in.Tx.Page(ctx, pager.PageNo(p))
	}

	for {
		raw, err := in.Tx.Page(ctx, pgno)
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
		if bt.Type == format.LeafIndex {
			return pgno, ancestors, nil
		}
		if bt.Type != format.InteriorIndex {
			return 0, nil, ErrNotIndexBTree
		}
		ancestors = append(ancestors, pgno)

		nextChild := bt.RightMost
		for i := 0; i < int(bt.CellCount); i++ {
			cellBuf, err := bt.CellSlice(i)
			if err != nil {
				return 0, nil, err
			}
			cell, _, err := format.DecodeIndexInteriorCell(cellBuf, pageSize, reserved)
			if err != nil {
				return 0, nil, fmt.Errorf("descend page %d cell %d: %w", pgno, i, err)
			}
			full, err := format.AssemblePayload(fetch, cell.InlinePayload,
				cell.OverflowFirstPage, int(cell.PayloadSize), usable)
			if err != nil {
				return 0, nil, fmt.Errorf("descend assemble page %d cell %d: %w", pgno, i, err)
			}
			cellRec, _, err := format.DecodeRecord(full)
			if err != nil {
				return 0, nil, fmt.Errorf("descend record page %d cell %d: %w", pgno, i, err)
			}
			// keyRec <= cellRec ⇒ descend LeftChild; otherwise keep looking.
			if CompareRecords(keyRec, cellRec, in.KeySpecs) <= 0 {
				nextChild = cell.LeftChild
				break
			}
		}
		pgno = pager.PageNo(nextChild)
	}
}

// insertIntoLeafIndexNoSplit places one record on the given leaf without
// splitting. Returns ErrPageFull if the page cannot accommodate the cell.
func (in *IndexInserter) insertIntoLeafIndexNoSplit(ctx context.Context, leafPgno pager.PageNo, payload []byte) error {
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
	if bt.Type != format.LeafIndex {
		return ErrNotIndexBTree
	}

	pos, err := in.findLeafIndexPosition(ctx, bt, payload)
	if err != nil {
		return err
	}

	totalPayload := uint32(len(payload))
	cellSize, overflowBytes := format.IndexLeafCellSize(totalPayload, in.PageSize, in.Reserved)

	var (
		inlineBytes       []byte
		firstOverflowPgno uint32
	)
	if overflowBytes == 0 {
		inlineBytes = payload
	} else {
		inlineLen, _ := format.PayloadSplit(format.LeafIndex, in.PageSize, in.Reserved, totalPayload)
		inlineBytes = payload[:inlineLen]
		tail := payload[inlineLen:]
		fp, err := writeOverflowChain(ctx, in.Tx, tail, in.PageSize, in.Reserved, uint32(leafPgno))
		if err != nil {
			return err
		}
		firstOverflowPgno = fp
	}

	pb := format.LoadPageBuilder(bt, dirty)
	if pb.FreeSpace() < int(cellSize)+2 {
		if err := pb.Defragment(in.PageSize, in.Reserved); err != nil {
			return err
		}
		if pb.FreeSpace() < int(cellSize)+2 {
			return ErrPageFull
		}
	}
	cw := format.EncodeIndexLeafCell(uint64(totalPayload), inlineBytes, firstOverflowPgno)
	if int(cellSize) != len(cw.Bytes) {
		return errors.New("btree: index leaf cell size estimate mismatch")
	}
	return pb.InsertLeafCell(pos, cw.Bytes)
}

// findLeafIndexPosition returns the insertion position for a new record on
// the given leaf. Uses linear scan; overflow-carrying cells are re-assembled
// via the tx-visible pager. Uses linear scan for simplicity; future versions
// may add a binary search.
func (in *IndexInserter) findLeafIndexPosition(ctx context.Context, page *format.BTreePage, payload []byte) (int, error) {
	newRec, _, err := format.DecodeRecord(payload)
	if err != nil {
		return 0, err
	}
	pageSize := in.PageSize
	reserved := in.Reserved
	usable := int(pageSize) - int(reserved)
	rd := in.Tx.AsReader()
	fetch := func(p uint32) ([]byte, error) {
		return rd.ReadPage(ctx, pager.PageNo(p))
	}

	for i := 0; i < int(page.CellCount); i++ {
		cellBuf, err := page.CellSlice(i)
		if err != nil {
			return 0, err
		}
		cell, _, err := format.DecodeIndexLeafCell(cellBuf, pageSize, reserved)
		if err != nil {
			return 0, err
		}
		full, err := format.AssemblePayload(fetch, cell.InlinePayload,
			cell.OverflowFirstPage, int(cell.PayloadSize), usable)
		if err != nil {
			return 0, err
		}
		cellRec, _, err := format.DecodeRecord(full)
		if err != nil {
			return 0, err
		}
		if CompareRecords(newRec, cellRec, in.KeySpecs) < 0 {
			return i, nil
		}
	}
	return int(page.CellCount), nil
}

// splitLeafIndex splits a full leaf. All existing cells (via inline copy +
// overflow-page reuse) are re-materialised in sorted order alongside the
// new record; the halves are dropped into oldPgno / a fresh leaf. Returns
// (dividerPayload, newLeafPgno).
//
// dividerPayload is the median record (entries[mid]), lifted out of the
// leaves to become the parent's interior cell — matching the InteriorIndex
// invariant that cell[i].record is the largest key in the LeftChild
// subtree (so IndexCursor.SeekGE's lowerBound routes correctly).
func (in *IndexInserter) splitLeafIndex(ctx context.Context, oldPgno pager.PageNo, newPayload []byte, newRec format.Record) ([]byte, pager.PageNo, error) {
	newLeafPgno, newRaw, err := in.Tx.Allocate(ctx)
	if err != nil {
		return nil, 0, err
	}
	if _, err := format.NewLeafPage(format.LeafIndex, newRaw, uint32(newLeafPgno)); err != nil {
		return nil, 0, err
	}

	dirty, err := in.Tx.DirtyPage(ctx, oldPgno)
	if err != nil {
		return nil, 0, err
	}
	var hdrOff uint16
	if oldPgno == 1 {
		hdrOff = format.HeaderSize
	}
	bt, err := format.DecodeBTreePage(dirty, uint32(oldPgno), hdrOff)
	if err != nil {
		return nil, 0, err
	}

	pageSize := in.PageSize
	reserved := in.Reserved
	usable := int(pageSize) - int(reserved)
	rd := in.Tx.AsReader()
	fetch := func(p uint32) ([]byte, error) {
		return rd.ReadPage(ctx, pager.PageNo(p))
	}

	// entries preserves the on-page state we need to re-emit each cell
	// without reallocating overflow pages (the assembled record is only
	// used for sort comparison).
	entries := make([]entry, 0, int(bt.CellCount)+1)
	for i := 0; i < int(bt.CellCount); i++ {
		cellBuf, err := bt.CellSlice(i)
		if err != nil {
			return nil, 0, err
		}
		cell, _, err := format.DecodeIndexLeafCell(cellBuf, pageSize, reserved)
		if err != nil {
			return nil, 0, fmt.Errorf("splitLeafIndex leaf %d cell %d: %w", oldPgno, i, err)
		}
		inlineCopy := make([]byte, len(cell.InlinePayload))
		copy(inlineCopy, cell.InlinePayload)

		full, err := format.AssemblePayload(fetch, inlineCopy,
			cell.OverflowFirstPage, int(cell.PayloadSize), usable)
		if err != nil {
			return nil, 0, err
		}
		rec, _, err := format.DecodeRecord(full)
		if err != nil {
			return nil, 0, err
		}
		entries = append(entries, entry{
			fullRecord:    rec,
			fullPayload:   full,
			payloadSize:   uint32(cell.PayloadSize),
			inlineBytes:   inlineCopy,
			overflowFirst: cell.OverflowFirstPage,
		})
	}

	// Insert new payload maintaining record order.
	idx := 0
	for ; idx < len(entries); idx++ {
		if CompareRecords(newRec, entries[idx].fullRecord, in.KeySpecs) < 0 {
			break
		}
	}

	newEntry := entry{
		fullRecord:    newRec,
		fullPayload:   append([]byte(nil), newPayload...),
		payloadSize:   uint32(len(newPayload)),
		inlineBytes:   nil,
		overflowFirst: 0,
	}
	// The new payload has no pre-existing overflow; we'll allocate one
	// during rewrite if it exceeds inline. Caller-visible newPayload is
	// short-lived; snapshot it.
	entries = append(entries, entry{})
	copy(entries[idx+1:], entries[idx:])
	entries[idx] = newEntry

	mid := len(entries) / 2
	if mid == 0 && len(entries) >= 2 {
		mid = 1
	}
	if mid == 0 || mid >= len(entries) {
		return nil, 0, errors.New("btree: cannot split single-cell index page")
	}

	// SQLite index B-Tree split: the median entry is LIFTED out of the
	// leaves to become the parent's divider cell. Left leaf keeps
	// entries[:mid]; the divider is entries[mid]; right leaf keeps
	// entries[mid+1:]. The interior cell's record IS the divider, and
	// IndexCursor emits it in-order between the two subtrees.
	dividerEntry := entries[mid]
	left := entries[:mid]
	right := entries[mid+1:]

	// Re-init old leaf.
	for j := range dirty {
		dirty[j] = 0
	}
	pbOld, err := format.NewLeafPage(format.LeafIndex, dirty, uint32(oldPgno))
	if err != nil {
		return nil, 0, err
	}
	if err := in.rewriteLeafEntries(ctx, pbOld, left, oldPgno); err != nil {
		return nil, 0, err
	}

	pbNew, err := format.NewLeafPage(format.LeafIndex, newRaw, uint32(newLeafPgno))
	if err != nil {
		return nil, 0, err
	}
	if err := in.rewriteLeafEntries(ctx, pbNew, right, newLeafPgno); err != nil {
		return nil, 0, err
	}

	// Divider payload is the median record. The parent will re-encode it
	// into an InteriorIndex cell (potentially with fresh overflow chain).
	dividerPayload := append([]byte(nil), dividerEntry.fullPayload...)
	return dividerPayload, newLeafPgno, nil
}

// rewriteLeafEntries re-emits entries into pb, reusing existing overflow
// chains where present and allocating fresh chains for new entries.
func (in *IndexInserter) rewriteLeafEntries(ctx context.Context, pb *format.PageBuilder, entries []entry, parentPgno pager.PageNo) error {
	for i, e := range entries {
		var (
			inlineBytes       []byte
			firstOverflowPgno uint32
		)
		if e.overflowFirst != 0 {
			// Existing cell: reuse its overflow chain and inline slice.
			inlineBytes = e.inlineBytes
			firstOverflowPgno = e.overflowFirst
		} else {
			// New (or previously fully-inline) cell: recompute the split.
			cellSize, overflowBytes := format.IndexLeafCellSize(e.payloadSize, in.PageSize, in.Reserved)
			_ = cellSize
			if overflowBytes == 0 {
				inlineBytes = e.fullPayload
			} else {
				inlineLen, _ := format.PayloadSplit(format.LeafIndex, in.PageSize, in.Reserved, e.payloadSize)
				inlineBytes = e.fullPayload[:inlineLen]
				tail := e.fullPayload[inlineLen:]
				fp, err := writeOverflowChain(ctx, in.Tx, tail, in.PageSize, in.Reserved, uint32(parentPgno))
				if err != nil {
					return err
				}
				firstOverflowPgno = fp
			}
		}
		cw := format.EncodeIndexLeafCell(uint64(e.payloadSize), inlineBytes, firstOverflowPgno)
		if err := pb.InsertLeafCell(i, cw.Bytes); err != nil {
			return err
		}
	}
	return nil
}

// entry is the on-page state needed to re-emit a cell during rewrite. It
// mirrors the local type in splitLeafIndex; kept package-private so
// rewriteLeafEntries can be shared.
type entry struct {
	fullRecord    format.Record
	fullPayload   []byte
	payloadSize   uint32
	inlineBytes   []byte
	overflowFirst uint32
}

// growRootIndex is invoked when the leaf at root pgno splits and there is
// no parent yet. Semantics mirror SplittingInserter.growRoot: root pgno
// stays stable (sqlite_schema.rootpage isn't invalidated), the old root's
// bytes migrate to a fresh page X, and root becomes an InteriorIndex with
// one cell (leftChild=X, dividerPayload) and rightMost=newSibling.
func (in *IndexInserter) growRootIndex(ctx context.Context, oldRootPgno pager.PageNo, dividerPayload []byte, newSiblingPgno pager.PageNo) error {
	if oldRootPgno == 1 {
		return errors.New("btree: cannot grow index root when root is page 1")
	}
	xPgno, xRaw, err := in.Tx.Allocate(ctx)
	if err != nil {
		return err
	}
	oldRootDirty, err := in.Tx.DirtyPage(ctx, oldRootPgno)
	if err != nil {
		return err
	}
	copy(xRaw, oldRootDirty)

	for j := range oldRootDirty {
		oldRootDirty[j] = 0
	}
	pbRoot, err := newInteriorPage(format.InteriorIndex, oldRootDirty, uint32(oldRootPgno))
	if err != nil {
		return err
	}
	if err := pbRoot.SetRightMost(uint32(newSiblingPgno)); err != nil {
		return err
	}

	cellSize, overflow := format.IndexInteriorCellSize(uint32(len(dividerPayload)), in.PageSize, in.Reserved)
	var (
		inline    []byte
		firstOvfl uint32
	)
	if overflow == 0 {
		inline = dividerPayload
	} else {
		inlineLen, _ := format.PayloadSplit(format.InteriorIndex, in.PageSize, in.Reserved, uint32(len(dividerPayload)))
		inline = dividerPayload[:inlineLen]
		tail := dividerPayload[inlineLen:]
		fp, err := writeOverflowChain(ctx, in.Tx, tail, in.PageSize, in.Reserved, uint32(oldRootPgno))
		if err != nil {
			return err
		}
		firstOvfl = fp
	}
	if pbRoot.FreeSpace() < int(cellSize)+2 {
		return errors.New("btree: index root grow: divider does not fit fresh page")
	}
	cw := format.EncodeIndexInteriorCell(uint32(xPgno), uint64(len(dividerPayload)), inline, firstOvfl)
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

// splitInteriorIndex splits a full InteriorIndex page at parentPgno that
// needs to accommodate a new divider cell (≤dividerPayload> → newChild).
// Returns the middle entry's payload (which becomes the divider for the
// next level up) and the new sibling's pgno.
func (in *IndexInserter) splitInteriorIndex(ctx context.Context, parentPgno pager.PageNo,
	dividerPayload []byte, newChild pager.PageNo) ([]byte, pager.PageNo, error) {

	dirty, err := in.Tx.DirtyPage(ctx, parentPgno)
	if err != nil {
		return nil, 0, err
	}
	var hdrOff uint16
	if parentPgno == 1 {
		hdrOff = format.HeaderSize
	}
	bt, err := format.DecodeBTreePage(dirty, uint32(parentPgno), hdrOff)
	if err != nil {
		return nil, 0, err
	}

	pageSize := in.PageSize
	reserved := in.Reserved
	usable := int(pageSize) - int(reserved)
	fetch := func(p uint32) ([]byte, error) {
		return in.Tx.AsReader().ReadPage(ctx, pager.PageNo(p))
	}
	_ = usable

	var entries []idxInteriorEntry
	// Collect existing cells.
	for i := 0; i < int(bt.CellCount); i++ {
		cb, err := bt.CellSlice(i)
		if err != nil {
			return nil, 0, fmt.Errorf("splitInteriorIndex cell %d/%d on page %d: %w (parentPgno=%d)", i, bt.CellCount, parentPgno, err, parentPgno)
		}
		cell, n, err := format.DecodeIndexInteriorCell(cb, pageSize, reserved)
		if err != nil {
			return nil, 0, fmt.Errorf("splitInteriorIndex decode cell %d/%d on page %d: %w", i, bt.CellCount, parentPgno, err)
		}
		_ = n
		inlineCopy := make([]byte, len(cell.InlinePayload))
		copy(inlineCopy, cell.InlinePayload)
		full, err := format.AssemblePayload(fetch, inlineCopy,
			cell.OverflowFirstPage, int(cell.PayloadSize), usable)
		if err != nil {
			return nil, 0, err
		}
		entries = append(entries, idxInteriorEntry{
			payloadSize:       cell.PayloadSize,
			fullPayload:       full,
			inlineBytes:       inlineCopy,
			overflowFirstPgno: cell.OverflowFirstPage,
			leftChild:         cell.LeftChild,
		})
	}

	// Add the new divider cell (leftChild = dividerChild from below, payload = dividerPayload).
	newEntry := idxInteriorEntry{
		fullPayload: append([]byte(nil), dividerPayload...),
		payloadSize: uint64(len(dividerPayload)),
		leftChild:   uint32(newChild),
	}
	// The divider may itself overflow the interior inline capacity;
	// allocate its overflow chain up front so writeInteriorIndexPage can
	// encode the cell with a real overflow pointer (matching
	// placeDividerOnParentIndex).
	_, overflow := format.IndexInteriorCellSize(uint32(len(dividerPayload)), in.PageSize, in.Reserved)
	if overflow == 0 {
		newEntry.inlineBytes = append([]byte(nil), dividerPayload...)
	} else {
		inlineLen, _ := format.PayloadSplit(format.InteriorIndex, in.PageSize, in.Reserved, uint32(len(dividerPayload)))
		newEntry.inlineBytes = append([]byte(nil), dividerPayload[:inlineLen]...)
		fp, err := writeOverflowChain(ctx, in.Tx, dividerPayload[inlineLen:], in.PageSize, in.Reserved, uint32(parentPgno))
		if err != nil {
			return nil, 0, err
		}
		newEntry.overflowFirstPgno = fp
	}
	// Insert in record order using CompareRecords.
	rec, _, _ := format.DecodeRecord(dividerPayload)
	insertPos := 0
	for ; insertPos < len(entries); insertPos++ {
		er, _, _ := format.DecodeRecord(entries[insertPos].fullPayload)
		if CompareRecords(rec, er, in.KeySpecs) < 0 {
			break
		}
	}
	entries = append(entries, idxInteriorEntry{})
	copy(entries[insertPos+1:], entries[insertPos:])
	entries[insertPos] = newEntry

	mid := len(entries) / 2
	if mid == 0 && len(entries) >= 2 {
		mid = 1
	}
	divider := entries[mid]
	left := entries[:mid]
	right := entries[mid+1:]

	// Allocate new sibling page.
	newPgno, newRaw, err := in.Tx.Allocate(ctx)
	if err != nil {
		return nil, 0, err
	}

	// Rewrite old page with left half; rightMost = divider.leftChild.
	writeInteriorIndexPage(dirty, uint32(parentPgno), divider.leftChild, left, in.PageSize, in.Reserved)
	// New page with right half; rightMost = old rightMost.
	writeInteriorIndexPage(newRaw, uint32(newPgno), bt.RightMost, right, in.PageSize, in.Reserved)

	// The right half lives on the new page; the next level up must
	// reference it (the divider's left child remains the boundary child).
	return append([]byte(nil), divider.fullPayload...), newPgno, nil
}

// idxInteriorEntry carries state for building an InteriorIndex cell.
type idxInteriorEntry struct {
	payloadSize       uint64
	fullPayload       []byte
	inlineBytes       []byte
	overflowFirstPgno uint32
	leftChild         uint32
}

// writeInteriorIndexPage fills a raw page buffer with an InteriorIndex
// header and the given cell list and rightMost pointer.
func writeInteriorIndexPage(raw []byte, pgno uint32, rightMost uint32,
	cells []idxInteriorEntry, pageSize, reserved uint32) {

	var hdrOff int
	if pgno == 1 {
		hdrOff = int(format.HeaderSize)
	}
	for i := range raw {
		raw[i] = 0
	}
	ps := uint32(len(raw))
	csb := ps
	if csb == 65536 {
		csb = 0
	}
	raw[hdrOff] = byte(format.InteriorIndex)
	cellCount := uint16(len(cells))
	raw[hdrOff+3] = byte(cellCount >> 8)
	raw[hdrOff+4] = byte(cellCount)
	raw[hdrOff+5] = byte(csb >> 8)
	raw[hdrOff+6] = byte(csb)
	raw[hdrOff+8] = byte(rightMost >> 24)
	raw[hdrOff+9] = byte(rightMost >> 16)
	raw[hdrOff+10] = byte(rightMost >> 8)
	raw[hdrOff+11] = byte(rightMost)

	contentStart := int(ps)
	ptrStart := hdrOff + 12
	ptrs := make([]uint16, cellCount)
	for i := len(cells) - 1; i >= 0; i-- {
		cw := format.EncodeIndexInteriorCell(cells[i].leftChild, cells[i].payloadSize,
			cells[i].inlineBytes, cells[i].overflowFirstPgno)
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

// placeDividerOnParentIndex inserts a divider cell into an InteriorIndex
// parent that already exists. Case A: oldLeaf is parent's rightMost — the
// divider becomes a new tail cell and rightMost moves to newSibling. Case
// B: oldLeaf is referenced by an interior cell — that cell is replaced by
// two cells (divider + old-cell rowered onto newSibling).
func (in *IndexInserter) placeDividerOnParentIndex(ctx context.Context, parentPgno, oldLeafPgno pager.PageNo, dividerPayload []byte, newSiblingPgno pager.PageNo) error {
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
	if bt.Type != format.InteriorIndex {
		return ErrNotIndexBTree
	}

	pageSize := in.PageSize
	reserved := in.Reserved

	// Encode helper for a divider cell.
	encodeDivider := func(leftChild uint32) (format.CellWriter, uint32, error) {
		cellSize, overflow := format.IndexInteriorCellSize(uint32(len(dividerPayload)), pageSize, reserved)
		var (
			inline    []byte
			firstOvfl uint32
		)
		if overflow == 0 {
			inline = dividerPayload
		} else {
			inlineLen, _ := format.PayloadSplit(format.InteriorIndex, pageSize, reserved, uint32(len(dividerPayload)))
			inline = dividerPayload[:inlineLen]
			tail := dividerPayload[inlineLen:]
			fp, err := writeOverflowChain(ctx, in.Tx, tail, pageSize, reserved, uint32(parentPgno))
			if err != nil {
				return format.CellWriter{}, 0, err
			}
			firstOvfl = fp
		}
		return format.EncodeIndexInteriorCell(leftChild, uint64(len(dividerPayload)), inline, firstOvfl), cellSize, nil
	}

	pb := format.LoadPageBuilder(bt, dirty)

	if bt.RightMost == uint32(oldLeafPgno) {
		cw, cellSize, err := encodeDivider(uint32(oldLeafPgno))
		if err != nil {
			return err
		}
		if pb.FreeSpace() < int(cellSize)+2 {
			if err := pb.Defragment(pageSize, reserved); err != nil {
				return err
			}
			if pb.FreeSpace() < int(cellSize)+2 {
				return ErrParentFull
			}
		}
		if err := pb.InsertLeafCell(int(pb.CellCount()), cw.Bytes); err != nil {
			return err
		}
		return pb.SetRightMost(uint32(newSiblingPgno))
	}

	// Case B: find the interior cell whose LeftChild == oldLeafPgno.
	for i := 0; i < int(bt.CellCount); i++ {
		cellBuf, err := bt.CellSlice(i)
		if err != nil {
			return err
		}
		cell, _, err := format.DecodeIndexInteriorCell(cellBuf, pageSize, reserved)
		if err != nil {
			return fmt.Errorf("placeDividerOnParentIndex page %d cell %d: %w", parentPgno, i, err)
		}
		if cell.LeftChild != uint32(oldLeafPgno) {
			continue
		}
		// Snapshot the old cell so we can rewrite it against newSibling.
		inlineCopy := make([]byte, len(cell.InlinePayload))
		copy(inlineCopy, cell.InlinePayload)
		oldPayloadSize := uint64(cell.PayloadSize)
		oldInline := inlineCopy
		oldOverflow := cell.OverflowFirstPage
		oldCellSize, _ := format.IndexInteriorCellSize(uint32(oldPayloadSize), pageSize, reserved)

		// New divider cell for oldLeaf.
		cwDivider, dividerCellSize, err := encodeDivider(uint32(oldLeafPgno))
		if err != nil {
			return err
		}
		// Rewrite the old cell to point at newSibling; overflow is reused.
		cwOld := format.EncodeIndexInteriorCell(uint32(newSiblingPgno), oldPayloadSize, oldInline, oldOverflow)

		// DeleteCell leaves the old cell's bytes as a dead gap in the
		// middle of the content area, and InsertLeafCell only appends at
		// the tail, so the freed bytes are unusable until defragmented.
		// Delete first, then defragment, then check the contiguous free
		// space against both new cells.
		if err := pb.DeleteCell(i); err != nil {
			return err
		}
		needBoth := int(dividerCellSize) + int(oldCellSize) + 4
		if pb.FreeSpace() < needBoth {
			if err := pb.Defragment(pageSize, reserved); err != nil {
				return err
			}
			if pb.FreeSpace() < needBoth {
				return ErrParentFull
			}
		}
		if err := pb.InsertLeafCell(i, cwDivider.Bytes); err != nil {
			return err
		}
		if err := pb.InsertLeafCell(i+1, cwOld.Bytes); err != nil {
			return err
		}
		return nil
	}
	return errors.New("btree: parent does not reference old index leaf (state machine bug)")
}
