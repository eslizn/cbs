// Package btree — index-b-tree read cursor.
//
// SQLite stores secondary indexes as separate b-trees keyed by the index's
// column tuple followed by the table rowID. Both leaf and interior cells
// hold a record containing those key fields; interior cells additionally
// carry a leftChild pointer.
//
// IndexCursor exposes:
//
//	First(ctx)         -- position at the leftmost leaf cell.
//	Next(ctx)          -- advance to the next leaf cell.
//	SeekGE(ctx, key)   -- position at the first cell with record >= key
//	                      under SQLite's record comparison.
//	Valid()            -- whether the cursor currently points at a cell.
//	Key()              -- the parsed Record (key columns + rowid suffix).
//
// The cursor is read-only. supports lookup; index writes (CREATE INDEX
// + INSERT-into-indexed-table)

package btree

import (
	"context"
	"errors"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// ErrNotIndexBTree marks pages whose type is not LeafIndex or InteriorIndex.
var ErrNotIndexBTree = errors.New("btree: not an index b-tree page")

// IndexCursor walks an index B-Tree.
type IndexCursor struct {
	pager pager.Pager
	root  pager.PageNo

	// KeySpecs carries DESC / COLLATE for leading user-key columns.
	KeySpecs []KeySpec

	stack      []frame
	curRecord  format.Record
	curPayload []byte
	valid      bool
	eof        bool
}

// NewIndexCursor returns a cursor over the index b-tree rooted at root.
func NewIndexCursor(p pager.Pager, root pager.PageNo) *IndexCursor {
	return &IndexCursor{pager: p, root: root}
}

// Close discards traversal state. The underlying pager is not closed.
func (c *IndexCursor) Close() error {
	c.stack = nil
	c.valid = false
	c.eof = true
	return nil
}

// Reset clears the cursor state for reuse (preserves stack capacity).
func (c *IndexCursor) Reset() {
	c.stack = c.stack[:0]
	c.valid = false
	c.eof = false
}

// Valid reports whether the cursor currently points at an index entry.
func (c *IndexCursor) Valid() bool { return c.valid }

// Eof reports whether traversal has gone past the last entry.
func (c *IndexCursor) Eof() bool { return c.eof }

// Key returns the decoded record at the cursor: key columns followed by
// the table rowID as the trailing column.
func (c *IndexCursor) Key() format.Record { return c.curRecord }

// RowID extracts the trailing rowID from the current record. Convenience
// for callers that only want the table-row pointer.
//
// SQLite indexes always end the record with the rowID; if the record is
// shorter than expected, returns 0.
func (c *IndexCursor) RowID() int64 {
	if !c.valid || len(c.curRecord.Values) == 0 {
		return 0
	}
	last := c.curRecord.Values[len(c.curRecord.Values)-1]
	if last.Kind == format.ValueInt {
		return last.Int
	}
	return 0
}

// First positions the cursor on the leftmost leaf cell of the index.
func (c *IndexCursor) First(ctx context.Context) error {
	if c.root == 0 {
		return ErrInvalidRoot
	}
	c.stack = c.stack[:0]
	c.valid = false
	c.eof = false

	pgno := c.root
	for {
		if len(c.stack) >= maxBTreeDepth {
			return ErrInvalidRoot
		}
		page, err := readBTreePage(ctx, c.pager, pgno)
		if err != nil {
			return err
		}
		if !page.Type.IsIndex() {
			return ErrNotIndexBTree
		}
		if page.Type == format.LeafIndex {
			c.stack = append(c.stack, frame{page: page, cellIdx: 0})
			break
		}
		// InteriorIndex: descend to cell[0].LeftChild (or rightmost if
		// cellCount==0). Record on the frame that cell 0's subtree has
		// been descended, so Next knows to emit cell 0's key when we pop
		// back — and doesn't try to re-descend cell 0.
		if page.CellCount == 0 {
			c.stack = append(c.stack, frame{page: page, cellIdx: 0, descendedRight: true})
			pgno = pager.PageNo(page.RightMost)
		} else {
			c.stack = append(c.stack, frame{page: page, cellIdx: 0, descendedForCell: true})
			cellBuf, err := page.CellSlice(0)
			if err != nil {
				return err
			}
			cell, _, err := format.DecodeIndexInteriorCell(cellBuf,
				uint32(c.pager.PageSize()),
				uint32(c.pager.PageSize()-c.pager.UsableSize()))
			if err != nil {
				return err
			}
			pgno = pager.PageNo(cell.LeftChild)
		}
		if pgno == 0 {
			return ErrInvalidRoot
		}
	}
	if c.stack[len(c.stack)-1].page.CellCount == 0 {
		return c.advancePastLeaf(ctx)
	}
	return c.populateLeafIndex(ctx)
}

// Next advances to the next entry. Sets Eof when past the last cell.
//
// Interior pages have CellCount+1 child pointers (cell[i].LeftChild for
// i in 0..CellCount-1, plus RightMost). Each interior cell ALSO holds a
// payload that needs to be visited between its left subtree and its
// right neighbour. For an in-order walk we alternate:
//   - descend cell[i].LeftChild → walk it fully
//   - emit cell[i].payload
//   - move to cell[i+1] (or RightMost after the last cell)
//
// State per interior frame: (cellIdx, emittedKey, descendedRight). The
// invariant is:
//
//   - When the walk-up loop encounters an interior frame with cellIdx=X
//     and emittedKey=false, it must FIRST descend cell[X].LeftChild (which
//     will eventually pop back with the same X and emittedKey=false).
//   - Only after popping back from cell[X].LeftChild's subtree do we emit
//     cell[X].payload; that flips emittedKey=true.
//   - On the next call we advance cellIdx=X+1, reset emittedKey=false,
//     and iterate.
//
// To distinguish "haven't descended yet" from "just returned from descent",
// we need a per-cell flag. We use `descendedForCell` which is reset to
// false whenever cellIdx advances and set to true right before descending.
func (c *IndexCursor) Next(ctx context.Context) error {
	if c.eof {
		return ErrCursorEOF
	}
	if !c.valid {
		return ErrCursorEOF
	}
	top := &c.stack[len(c.stack)-1]
	if top.page.Type == format.InteriorIndex {
		// We just emitted cell[cellIdx].payload; move on to cellIdx+1.
		top.emittedKey = false
		top.descendedForCell = false
		top.cellIdx++
		// Fall into the walk-up loop.
	} else {
		top.cellIdx++
		if top.cellIdx < int(top.page.CellCount) {
			return c.populateLeafIndex(ctx)
		}
		// Leaf exhausted; pop it and walk up.
		c.stack = c.stack[:len(c.stack)-1]
	}
	for len(c.stack) > 0 {
		top := &c.stack[len(c.stack)-1]
		if top.cellIdx < int(top.page.CellCount) {
			// If we haven't yet descended cell[cellIdx].LeftChild, do so now.
			if !top.descendedForCell {
				top.descendedForCell = true
				cellBuf, err := top.page.CellSlice(top.cellIdx)
				if err != nil {
					return err
				}
				cell, _, err := format.DecodeIndexInteriorCell(cellBuf,
					uint32(c.pager.PageSize()),
					uint32(c.pager.PageSize()-c.pager.UsableSize()))
				if err != nil {
					return err
				}
				return c.descendIndex(ctx, pager.PageNo(cell.LeftChild))
			}
			// Subtree just walked; emit the divider key.
			if !top.emittedKey {
				top.emittedKey = true
				if err := c.populateInteriorIndexKey(ctx, top); err != nil {
					return err
				}
				return nil
			}
			// Both descended and emitted for this cellIdx: fall through to
			// treat as if cellIdx == CellCount to move on. Shouldn't be
			// reached given the entry-point flip above, but preserve.
		}
		if top.cellIdx >= int(top.page.CellCount) {
			if top.descendedRight {
				c.stack = c.stack[:len(c.stack)-1]
				continue
			}
			top.descendedRight = true
			pgno := pager.PageNo(top.page.RightMost)
			if pgno == 0 {
				c.stack = c.stack[:len(c.stack)-1]
				continue
			}
			return c.descendIndex(ctx, pgno)
		}
	}
	c.valid = false
	c.eof = true
	c.curPayload = nil
	return nil
}

// SeekGE positions the cursor on the first index entry whose key is >=
// keyValues using SQLite's record comparison. keyValues must contain the
// indexed columns in declaration order; any prefix is allowed (a shorter
// search key means "match all records sharing this prefix"). Returns
// without error if no such entry exists -- Valid() will be false.
func (c *IndexCursor) SeekGE(ctx context.Context, keyValues []format.Value) error {
	if c.root == 0 {
		return ErrInvalidRoot
	}
	c.stack = c.stack[:0]
	c.valid = false
	c.eof = false

	pgno := c.root
	for {
		if len(c.stack) >= maxBTreeDepth {
			return ErrInvalidRoot
		}
		page, err := readBTreePage(ctx, c.pager, pgno)
		if err != nil {
			return err
		}
		if !page.Type.IsIndex() {
			return ErrNotIndexBTree
		}

		// Find first cell whose key >= keyValues.
		idx, err := c.lowerBound(ctx, page, keyValues)
		if err != nil {
			return err
		}
		if page.Type == format.LeafIndex {
			c.stack = append(c.stack, frame{page: page, cellIdx: idx})
			if idx >= int(page.CellCount) {
				return c.advancePastLeaf(ctx)
			}
			return c.populateLeafIndex(ctx)
		}

		// InteriorIndex: SQLite stores in cell[i] a key K[i] that is the
		// largest key in the subtree rooted at cell[i].LeftChild (so the
		// LeftChild subtree contains keys <= K[i]). RightMost holds the
		// remainder. To SeekGE we descend the leftmost subtree whose
		// upper bound >= search prefix:
		//
		//   - if idx == CellCount, every cell key is < prefix → descend
		//     RightMost.
		//   - otherwise descend cell[idx].LeftChild.
		//
		// In both cases the cellIdx we record is `idx` so that, after the
		// in-order Next walks the descended subtree, it knows which
		// interior cell to emit next.
		if idx == int(page.CellCount) {
			c.stack = append(c.stack, frame{
				page: page, cellIdx: idx, descendedRight: true,
			})
			pgno = pager.PageNo(page.RightMost)
		} else {
			c.stack = append(c.stack, frame{
				page: page, cellIdx: idx, descendedForCell: true,
			})
			cellBuf, err := page.CellSlice(idx)
			if err != nil {
				return err
			}
			cell, _, err := format.DecodeIndexInteriorCell(cellBuf,
				uint32(c.pager.PageSize()),
				uint32(c.pager.PageSize()-c.pager.UsableSize()))
			if err != nil {
				return err
			}
			pgno = pager.PageNo(cell.LeftChild)
		}
		if pgno == 0 {
			c.valid = false
			c.eof = true
			return nil
		}
	}
}

// advancePastLeaf is called when SeekGE arrived at a leaf with cellIdx
// past the last cell; the cursor must move to the next entry up.
func (c *IndexCursor) advancePastLeaf(ctx context.Context) error {
	c.valid = true // pretend we were on the last cell, then Next advances
	return c.Next(ctx)
}

// descendIndex pushes the page rooted at pgno onto the stack and descends
// to its leftmost leaf, populating the current leaf cell.
func (c *IndexCursor) descendIndex(ctx context.Context, pgno pager.PageNo) error {
	for {
		if len(c.stack) >= maxBTreeDepth {
			return ErrInvalidRoot
		}
		page, err := readBTreePage(ctx, c.pager, pgno)
		if err != nil {
			return err
		}
		if !page.Type.IsIndex() {
			return ErrNotIndexBTree
		}
		if page.Type == format.LeafIndex {
			c.stack = append(c.stack, frame{page: page, cellIdx: 0})
			if page.CellCount == 0 {
				return c.advancePastLeaf(ctx)
			}
			return c.populateLeafIndex(ctx)
		}
		if page.CellCount == 0 {
			c.stack = append(c.stack, frame{page: page, cellIdx: 0, descendedRight: true})
			pgno = pager.PageNo(page.RightMost)
			if pgno == 0 {
				c.valid = false
				c.eof = true
				return nil
			}
			continue
		}
		// Descending cell 0's LeftChild — record so Next won't try to
		// re-descend cell 0.
		c.stack = append(c.stack, frame{page: page, cellIdx: 0, descendedForCell: true})
		cellBuf, err := page.CellSlice(0)
		if err != nil {
			return err
		}
		cell, _, err := format.DecodeIndexInteriorCell(cellBuf,
			uint32(c.pager.PageSize()),
			uint32(c.pager.PageSize()-c.pager.UsableSize()))
		if err != nil {
			return err
		}
		pgno = pager.PageNo(cell.LeftChild)
	}
}

// populateLeafIndex assembles + decodes the current leaf cell.
func (c *IndexCursor) populateLeafIndex(ctx context.Context) error {
	top := &c.stack[len(c.stack)-1]
	page := top.page
	if top.cellIdx >= int(page.CellCount) {
		c.valid = false
		c.eof = true
		c.curPayload = nil
		return nil
	}
	cellBuf, err := page.CellSlice(top.cellIdx)
	if err != nil {
		return err
	}
	pageSize := uint32(c.pager.PageSize())
	reserved := uint32(c.pager.PageSize() - c.pager.UsableSize())
	cell, _, err := format.DecodeIndexLeafCell(cellBuf, pageSize, reserved)
	if err != nil {
		return err
	}
	full, err := format.AssemblePayload(
		func(pgno uint32) ([]byte, error) {
			return c.pager.ReadPage(ctx, pager.PageNo(pgno))
		},
		cell.InlinePayload, cell.OverflowFirstPage,
		int(cell.PayloadSize), c.pager.UsableSize())
	if err != nil {
		return err
	}
	rec, _, err := format.DecodeRecord(full)
	if err != nil {
		return err
	}
	c.curPayload = full
	c.curRecord = rec
	c.valid = true
	c.eof = false
	return nil
}

// populateInteriorIndexKey emits the record stored on the interior cell
// at top.cellIdx. Used by Next during the in-order walk.
func (c *IndexCursor) populateInteriorIndexKey(ctx context.Context, top *frame) error {
	cellBuf, err := top.page.CellSlice(top.cellIdx)
	if err != nil {
		return err
	}
	pageSize := uint32(c.pager.PageSize())
	reserved := uint32(c.pager.PageSize() - c.pager.UsableSize())
	cell, _, err := format.DecodeIndexInteriorCell(cellBuf, pageSize, reserved)
	if err != nil {
		return err
	}
	full, err := format.AssemblePayload(
		func(pgno uint32) ([]byte, error) {
			return c.pager.ReadPage(ctx, pager.PageNo(pgno))
		},
		cell.InlinePayload, cell.OverflowFirstPage,
		int(cell.PayloadSize), c.pager.UsableSize())
	if err != nil {
		return err
	}
	rec, _, err := format.DecodeRecord(full)
	if err != nil {
		return err
	}
	c.curPayload = full
	c.curRecord = rec
	c.valid = true
	c.eof = false
	return nil
}

// FindLE returns the greatest index entry whose key is <= keyValues
// under SQLite's record comparison (matching any leading keyValues
// prefix). Returns (rec, true, nil) when found or (zero, false, nil)
// when every entry in the index is > keyValues.
func (c *IndexCursor) FindLE(ctx context.Context, keyValues []format.Value) (format.Record, bool, error) {
	if c.root == 0 {
		return format.Record{}, false, ErrInvalidRoot
	}
	var best format.Record
	hasBest := false
	pgno := c.root
	for depth := 0; depth < maxBTreeDepth; depth++ {
		page, err := readBTreePage(ctx, c.pager, pgno)
		if err != nil {
			return format.Record{}, false, err
		}
		if !page.Type.IsIndex() {
			return format.Record{}, false, ErrNotIndexBTree
		}
		idx, prevRec, hasPrev, leftChild, err := c.searchBound(ctx, page, keyValues, true)
		if err != nil {
			return format.Record{}, false, err
		}
		if hasPrev {
			best = prevRec
			hasBest = true
		}
		if page.Type == format.LeafIndex {
			return best, hasBest, nil
		}
		if idx == int(page.CellCount) {
			pgno = pager.PageNo(page.RightMost)
		} else {
			pgno = pager.PageNo(leftChild)
		}
		if pgno == 0 {
			return best, hasBest, nil
		}
	}
	return format.Record{}, false, ErrInvalidRoot
}

// decodeCellRecord decodes the full key record (and LeftChild on interior
// pages) of cellIdx on an index page.
func (c *IndexCursor) decodeCellRecord(ctx context.Context, page *format.BTreePage, cellIdx int) (format.Record, uint32, error) {
	pageSize := uint32(c.pager.PageSize())
	reserved := uint32(c.pager.PageSize() - c.pager.UsableSize())
	cellBuf, err := page.CellSlice(cellIdx)
	if err != nil {
		return format.Record{}, 0, err
	}
	var inline []byte
	var overflowFirst, leftChild uint32
	var pSize uint64
	if page.Type == format.LeafIndex {
		cell, _, err := format.DecodeIndexLeafCell(cellBuf, pageSize, reserved)
		if err != nil {
			return format.Record{}, 0, err
		}
		inline, overflowFirst, pSize = cell.InlinePayload, cell.OverflowFirstPage, cell.PayloadSize
	} else {
		cell, _, err := format.DecodeIndexInteriorCell(cellBuf, pageSize, reserved)
		if err != nil {
			return format.Record{}, 0, err
		}
		leftChild = cell.LeftChild
		inline, overflowFirst, pSize = cell.InlinePayload, cell.OverflowFirstPage, cell.PayloadSize
	}
	full, err := format.AssemblePayload(
		func(pgno uint32) ([]byte, error) {
			return c.pager.ReadPage(ctx, pager.PageNo(pgno))
		},
		inline, overflowFirst, int(pSize), c.pager.UsableSize())
	if err != nil {
		return format.Record{}, 0, err
	}
	rec, _, err := format.DecodeRecord(full)
	if err != nil {
		return format.Record{}, 0, err
	}
	return rec, leftChild, nil
}

// lowerBound returns the index of the first cell whose key is >=
// keyValues using binary search. Used by SeekGE to navigate interior pages.
// For interior pages the result in [0, CellCount]; CellCount means "descend
// the rightmost subtree".
func (c *IndexCursor) lowerBound(ctx context.Context, page *format.BTreePage, keyValues []format.Value) (int, error) {
	idx, _, _, _, err := c.searchBound(ctx, page, keyValues, false)
	return idx, err
}

// searchBound binary-searches page for the first cell whose key is >= keyValues
// (when upper is false) or > keyValues (when upper is true). It also returns
// the decoded record at idx-1 (when idx > 0) and the LeftChild of cell idx on
// interior pages (when idx < CellCount) so FindLE avoids re-decoding cells.
func (c *IndexCursor) searchBound(ctx context.Context, page *format.BTreePage, keyValues []format.Value, upper bool) (idx int, prevRec format.Record, hasPrev bool, leftChild uint32, err error) {
	lo, hi := 0, int(page.CellCount)
	for lo < hi {
		mid := (lo + hi) / 2
		rec, child, derr := c.decodeCellRecord(ctx, page, mid)
		if derr != nil {
			return 0, format.Record{}, false, 0, derr
		}
		cmp := CompareRecordPrefix(rec, keyValues, c.KeySpecs)
		if cmp < 0 || (upper && cmp == 0) {
			lo = mid + 1
			prevRec = rec
			hasPrev = true
		} else {
			hi = mid
			leftChild = child
		}
	}
	return lo, prevRec, hasPrev, leftChild, nil
}
