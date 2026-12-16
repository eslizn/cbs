// Package btree write path for secondary index deletion.
//
// IndexDeleter mirrors table Deleter for index B-Trees. Given a full
// keyPayload (the record encoding whose trailing column is the table
// rowID), it descends to the owning leaf and removes the exact-match cell.
//
// Index splits lift the median record out of the leaves into an
// InteriorIndex divider cell (cell[i].record is the largest key of the
// LeftChild subtree, and the leaf does not contain it). Deleting a lifted
// key therefore also removes the divider cell from its interior page and
// pulls the previous entry — the largest surviving key of the left subtree
// — up to replace it, mirroring SQLite's sqlite3BtreeDelete.
//
// Missing keys are a no-op (matches table Deleter).

package btree

import (
	"context"
	"errors"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// IndexDeleter removes an index-b-tree cell whose payload equals keyPayload.
type IndexDeleter struct {
	Tx       *pager.Tx
	RootPage pager.PageNo
	PageSize uint32
	Reserved uint32
	// KeySpecs must match the inserter used for this index.
	KeySpecs []KeySpec
}

// indexAncestor records one InteriorIndex routing step during descent: the
// cell whose LeftChild was taken, or -1 when the RightMost pointer was
// followed.
type indexAncestor struct {
	pageNo  pager.PageNo
	cellIdx int
}

// Delete removes the cell with the given payload from the index B-Tree.
// Returns nil if no such cell exists (idempotent).
func (de *IndexDeleter) Delete(ctx context.Context, keyPayload []byte) error {
	if de.Tx == nil {
		return errors.New("btree: nil tx")
	}
	keyRec, _, err := format.DecodeRecord(keyPayload)
	if err != nil {
		return err
	}

	leafPgno, ancestors, err := de.descendToLeaf(ctx, keyRec)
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
	if bt.Type != format.LeafIndex {
		return ErrNotIndexBTree
	}

	pageSize := de.PageSize
	reserved := de.Reserved
	usable := int(pageSize) - int(reserved)
	rd := de.Tx.AsReader()
	fetch := func(p uint32) ([]byte, error) {
		return rd.ReadPage(ctx, pager.PageNo(p))
	}

	for i := 0; i < int(bt.CellCount); i++ {
		cellBuf, err := bt.CellSlice(i)
		if err != nil {
			return err
		}
		cell, _, err := format.DecodeIndexLeafCell(cellBuf, pageSize, reserved)
		if err != nil {
			return err
		}
		full, err := format.AssemblePayload(fetch, cell.InlinePayload,
			cell.OverflowFirstPage, int(cell.PayloadSize), usable)
		if err != nil {
			return err
		}
		cellRec, _, err := format.DecodeRecord(full)
		if err != nil {
			return err
		}
		cmp := CompareRecords(keyRec, cellRec, de.KeySpecs)
		if cmp == 0 {
			// Free the cell's overflow chain before its bytes are
			// overwritten (SQLite's freeOverflow()).
			if err := freeOverflowChainIndex(ctx, de.Tx, pageSize, reserved, bt, i); err != nil {
				return err
			}
			pb := format.LoadPageBuilder(bt, dirty)
			return pb.DeleteCell(i)
		}
		if cmp < 0 {
			// Records are sorted; further scan would only find larger keys.
			break
		}
	}

	// The key is not in the leaf. It may be a divider record that a split
	// lifted out of the leaves: walk the descent path bottom-up for an
	// exact interior match and pull the previous entry up to replace it.
	for a := len(ancestors) - 1; a >= 0; a-- {
		anc := &ancestors[a]
		if anc.cellIdx < 0 {
			continue
		}
		raw, err := de.Tx.Page(ctx, anc.pageNo)
		if err != nil {
			return err
		}
		var aHdrOff uint16
		if anc.pageNo == 1 {
			aHdrOff = format.HeaderSize
		}
		abt, err := format.DecodeBTreePage(raw, uint32(anc.pageNo), aHdrOff)
		if err != nil {
			return err
		}
		if abt.Type != format.InteriorIndex {
			continue
		}
		cellBuf, err := abt.CellSlice(anc.cellIdx)
		if err != nil {
			return err
		}
		cell, _, err := format.DecodeIndexInteriorCell(cellBuf, pageSize, reserved)
		if err != nil {
			return err
		}
		full, err := format.AssemblePayload(fetch, cell.InlinePayload,
			cell.OverflowFirstPage, int(cell.PayloadSize), usable)
		if err != nil {
			return err
		}
		cellRec, _, err := format.DecodeRecord(full)
		if err != nil {
			return err
		}
		if CompareRecords(keyRec, cellRec, de.KeySpecs) == 0 {
			return de.replaceDividerWithPrevious(ctx, anc.pageNo, anc.cellIdx)
		}
	}
	return nil
}

// replaceDividerWithPrevious deletes the divider cell at (pageNo, cellIdx)
// and pulls the previous entry — the largest surviving key of the
// divider's left subtree — up to take its place. This keeps the
// InteriorIndex invariant that cell[i].record is the largest key of the
// LeftChild subtree, mirroring SQLite's sqlite3BtreeDelete.
func (de *IndexDeleter) replaceDividerWithPrevious(ctx context.Context, pageNo pager.PageNo, cellIdx int) error {
	pageSize := de.PageSize
	reserved := de.Reserved

	dirty, err := de.Tx.DirtyPage(ctx, pageNo)
	if err != nil {
		return err
	}
	var hdrOff uint16
	if pageNo == 1 {
		hdrOff = format.HeaderSize
	}
	bt, err := format.DecodeBTreePage(dirty, uint32(pageNo), hdrOff)
	if err != nil {
		return err
	}
	if bt.Type != format.InteriorIndex {
		return ErrNotIndexBTree
	}
	cellBuf, err := bt.CellSlice(cellIdx)
	if err != nil {
		return err
	}
	cell, oldCellSize, err := format.DecodeIndexInteriorCell(cellBuf, pageSize, reserved)
	if err != nil {
		return err
	}
	leftChild := cell.LeftChild

	// Locate the largest surviving key in the left subtree before mutating
	// pageNo. Descend RightMost while tracking interior ancestors so an empty
	// rightmost leaf never detaches non-empty siblings.
	type pathEntry struct {
		pgno pager.PageNo
		bt   *format.BTreePage
	}
	curPgno := pager.PageNo(leftChild)
	var path []pathEntry
	var (
		srcPgno      pager.PageNo
		srcBt        *format.BTreePage
		srcIsLeaf    bool
		srcNewRight  uint32 // when srcIsLeaf==false, new RightMost after promoting last cell
		emptyToFree  []pager.PageNo
		replCell     format.CellWriter
		replOverflow uint32
		hasRepl      bool
	)
	for {
		if len(path) > maxBTreeDepth {
			return ErrInvalidRoot
		}
		raw, err := de.Tx.Page(ctx, curPgno)
		if err != nil {
			return err
		}
		lbt, err := format.DecodeBTreePage(raw, uint32(curPgno), 0)
		if err != nil {
			return err
		}
		if lbt.Type == format.InteriorIndex {
			path = append(path, pathEntry{pgno: curPgno, bt: lbt})
			curPgno = pager.PageNo(lbt.RightMost)
			continue
		}
		if lbt.Type != format.LeafIndex {
			return ErrNotIndexBTree
		}
		if lbt.CellCount > 0 {
			srcPgno = curPgno
			srcBt = lbt
			srcIsLeaf = true
			last := int(lbt.CellCount) - 1
			leafCellBuf, _ := lbt.CellSlice(last)
			leafCell, _, err := format.DecodeIndexLeafCell(leafCellBuf, pageSize, reserved)
			if err != nil {
				return err
			}
			replPayload := append([]byte(nil), leafCell.InlinePayload...)
			replOverflow = leafCell.OverflowFirstPage
			replCell = format.EncodeIndexInteriorCell(leftChild, leafCell.PayloadSize, replPayload, replOverflow)
			hasRepl = true
			break
		}
		// Rightmost leaf is empty. Walk back up path; any interior node with
		// CellCount > 0 has its last interior cell as the true maximum key in
		// the left subtree (and its empty RightMost chain can be freed).
		emptyToFree = append(emptyToFree, curPgno)
		for len(path) > 0 {
			entry := path[len(path)-1]
			path = path[:len(path)-1]
			if entry.bt.CellCount == 0 {
				emptyToFree = append(emptyToFree, entry.pgno)
				continue
			}
			last := int(entry.bt.CellCount) - 1
			pCellBuf, _ := entry.bt.CellSlice(last)
			pCell, _, err := format.DecodeIndexInteriorCell(pCellBuf, pageSize, reserved)
			if err != nil {
				return err
			}
			replPayload := append([]byte(nil), pCell.InlinePayload...)
			replOverflow = pCell.OverflowFirstPage
			replCell = format.EncodeIndexInteriorCell(leftChild, pCell.PayloadSize, replPayload, replOverflow)
			srcPgno = entry.pgno
			srcBt = entry.bt
			srcNewRight = pCell.LeftChild
			hasRepl = true
			break
		}
		break
	}

	freeEmpty := func() error {
		for _, ep := range emptyToFree {
			if err := de.Tx.Free(ctx, ep); err != nil {
				return err
			}
		}
		return nil
	}

	if !hasRepl {
		// Entire left subtree is genuinely empty: drop the divider and free
		// the empty pages.
		if err := freeOverflowChainIndexInterior(ctx, de.Tx, pageSize, reserved, bt, cellIdx); err != nil {
			return err
		}
		pb := format.LoadPageBuilder(bt, dirty)
		_ = pb.DeleteCell(cellIdx)
		return freeEmpty()
	}

	// Verify room on pageNo BEFORE freeing the old divider's overflow chain or
	// mutating pageNo.
	pb := format.LoadPageBuilder(bt, dirty)
	needSpace := len(replCell.Bytes) + 2
	if pb.FreeSpace()+oldCellSize+2 < needSpace {
		if err := pb.Defragment(pageSize, reserved); err != nil {
			return err
		}
		if pb.FreeSpace()+oldCellSize+2 < needSpace {
			return ErrParentFull
		}
	}

	// Free the divider's overflow chain before its bytes are overwritten,
	// then remove it and insert the replacement in its slot.
	if err := freeOverflowChainIndexInterior(ctx, de.Tx, pageSize, reserved, bt, cellIdx); err != nil {
		return err
	}
	_ = pb.DeleteCell(cellIdx)
	if pb.FreeSpace() < needSpace {
		if err := pb.Defragment(pageSize, reserved); err != nil {
			return err
		}
	}
	if err := pb.InsertLeafCell(cellIdx, replCell.Bytes); err != nil {
		return err
	}
	if replOverflow != 0 {
		if err := de.Tx.PtrmapSet(ctx, pager.PageNo(replOverflow), pager.PtrmapOverflow1, uint32(pageNo)); err != nil {
			return err
		}
	}

	// Remove the moved cell from its source page (already read in this active
	// write tx, so DirtyPage promotes the cached page in memory). Its overflow
	// chain moved with it (do not free).
	srcDirty, _ := de.Tx.DirtyPage(ctx, srcPgno)
	srcPb := format.LoadPageBuilder(srcBt, srcDirty)
	_ = srcPb.DeleteCell(int(srcBt.CellCount) - 1)
	if !srcIsLeaf {
		_ = srcPb.SetRightMost(srcNewRight)
		return freeEmpty()
	}
	return nil
}

// freeOverflowChainIndex returns the overflow pages of the leaf cell at
// cellIdx to the freelist (index-b-tree variant; the cell decodes with the
// index leaf layout).
func freeOverflowChainIndex(ctx context.Context, tx *pager.Tx, pageSize, reserved uint32, bt *format.BTreePage, cellIdx int) error {
	cellBuf, err := bt.CellSlice(cellIdx)
	if err != nil {
		return err
	}
	cell, _, err := format.DecodeIndexLeafCell(cellBuf, pageSize, reserved)
	if err != nil {
		return nil // malformed or interior cell: nothing to free
	}
	pgno := cell.OverflowFirstPage
	for pgno != 0 {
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

// freeOverflowChainIndexInterior returns the overflow pages of the
// InteriorIndex cell at cellIdx to the freelist.
func freeOverflowChainIndexInterior(ctx context.Context, tx *pager.Tx, pageSize, reserved uint32, bt *format.BTreePage, cellIdx int) error {
	cellBuf, err := bt.CellSlice(cellIdx)
	if err != nil {
		return err
	}
	cell, _, err := format.DecodeIndexInteriorCell(cellBuf, pageSize, reserved)
	if err != nil {
		return nil // malformed cell: nothing to free
	}
	pgno := cell.OverflowFirstPage
	for pgno != 0 {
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

// descendToLeaf walks from RootPage down to the leaf that would contain
// keyRec, recording the routing steps. Uses SQLite record compare.
func (de *IndexDeleter) descendToLeaf(ctx context.Context, keyRec format.Record) (pager.PageNo, []indexAncestor, error) {
	pgno := de.RootPage
	var ancestors []indexAncestor
	pageSize := de.PageSize
	reserved := de.Reserved
	usable := int(pageSize) - int(reserved)
	fetch := func(p uint32) ([]byte, error) {
		return de.Tx.Page(ctx, pager.PageNo(p))
	}

	for {
		if len(ancestors) >= maxBTreeDepth {
			return 0, nil, ErrInvalidRoot
		}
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
		if bt.Type == format.LeafIndex {
			return pgno, ancestors, nil
		}
		if bt.Type != format.InteriorIndex {
			return 0, nil, ErrNotIndexBTree
		}

		nextChild := bt.RightMost
		cellIdx := -1
		for i := 0; i < int(bt.CellCount); i++ {
			cellBuf, err := bt.CellSlice(i)
			if err != nil {
				return 0, nil, err
			}
			cell, _, err := format.DecodeIndexInteriorCell(cellBuf, pageSize, reserved)
			if err != nil {
				return 0, nil, err
			}
			full, err := format.AssemblePayload(fetch, cell.InlinePayload,
				cell.OverflowFirstPage, int(cell.PayloadSize), usable)
			if err != nil {
				return 0, nil, err
			}
			cellRec, _, err := format.DecodeRecord(full)
			if err != nil {
				return 0, nil, err
			}
			if CompareRecords(keyRec, cellRec, de.KeySpecs) <= 0 {
				nextChild = cell.LeftChild
				cellIdx = i
				break
			}
		}
		ancestors = append(ancestors, indexAncestor{pageNo: pgno, cellIdx: cellIdx})
		pgno = pager.PageNo(nextChild)
	}
}
