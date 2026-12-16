// Package btree provides cursor-style read and write access to SQLite
// table and index B-Trees.
//
// Includes read-only TableCursor (rowid-keyed table b-trees), IndexCursor
// (index b-trees), write paths (Insert/Delete/Split), and freelist
// maintenance.
//
// Cursor traversal is depth-first descent through interior pages onto the
// next leaf cell. Per-node state is kept in a stack[]frame; advancing
// (Next) walks back up while needed, advances the parent's slot, then
// descends to the leftmost leaf of the next subtree.
//
// Reference: docs/design/02-btree-pager.md §3
package btree

import (
	"context"
	"errors"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// Sentinel errors.
var (
	ErrCursorEOF     = errors.New("btree: cursor at EOF")
	ErrNotTableBTree = errors.New("btree: not a table b-tree page")
	ErrInvalidRoot   = errors.New("btree: invalid root page")
)

// TableCursor walks a table B-Tree (LeafTable / InteriorTable pages),
// yielding (rowID, payload) cells in ascending rowID order.
//
// Zero value is unusable; create with NewTableCursor.
type TableCursor struct {
	pager pager.Pager
	root  pager.PageNo

	// stack records the descent path from root. The top frame's btree page
	// is the current leaf when valid == true.
	stack []frame

	valid bool
	eof   bool

	// cached current-cell decoded values; populated when descending or
	// advancing onto a valid LeafTable cell.
	curRowID    int64
	curPayload  []byte // assembled inline + overflow
	curConsumed int    // bytes from cellBuf consumed (debug aid)
}

// frame is one level of the cursor's descent stack.
//
// page is the parsed B-Tree header for this level. cellIdx is:
//   - the cell pointer index we're currently on (leaf), OR
//   - the cell pointer index whose left-child we last descended into
//     (interior); after exhausting that subtree, advancing increments
//     cellIdx so the next descent goes to cell[cellIdx].LeftChild OR
//     to RightMost when cellIdx == CellCount.
type frame struct {
	page    *format.BTreePage
	cellIdx int // for interior: 0..CellCount inclusive; for leaf: 0..CellCount-1
	// The rest are used only by IndexCursor (table b-trees don't carry
	// keys on interior cells). Kept on the shared frame so the type
	// matches across cursor kinds.
	//
	//   descendedForCell — set true after we descend cell[cellIdx].LeftChild;
	//     reset to false when cellIdx advances so a fresh descent happens
	//     for the new cell.
	//   emittedKey — set true after we emit cell[cellIdx].payload
	//     (post-subtree walk). Reset to false when cellIdx advances.
	//   descendedRight — set true after RightMost subtree has been walked.
	descendedForCell bool
	emittedKey       bool
	descendedRight   bool
}

// NewTableCursor returns a cursor over the table B-Tree rooted at root.
// The cursor starts in an "unpositioned" state (Valid() == false); call
// First to land on the first row.
func NewTableCursor(p pager.Pager, root pager.PageNo) *TableCursor {
	return &TableCursor{pager: p, root: root}
}

// Close releases internal state. The pager is *not* closed (the caller owns
// it and may have other cursors).
func (c *TableCursor) Close() error {
	c.stack = nil
	c.valid = false
	c.eof = true
	return nil
}

// Reset clears the cursor state for reuse without freeing the stack
// backing array. Equivalent to Close() but preserves stack capacity
// for the next descent. Used by IndexLookup on re-open for join loops.
func (c *TableCursor) Reset() {
	c.stack = c.stack[:0]
	c.valid = false
	c.eof = false
}

// Valid reports whether the cursor is currently on a valid leaf cell.
func (c *TableCursor) Valid() bool { return c.valid }

// Eof reports whether traversal has gone past the last row.
func (c *TableCursor) Eof() bool { return c.eof }

// RowID returns the rowID of the current cell. Caller must check Valid first.
func (c *TableCursor) RowID() int64 { return c.curRowID }

// Payload returns the current cell's full record bytes (inline + overflow).
// The returned slice may alias the inline page buffer; copy if you need to
// retain past the next cursor move.
func (c *TableCursor) Payload() []byte { return c.curPayload }

// First positions the cursor on the leftmost leaf cell of the tree.
func (c *TableCursor) First(ctx context.Context) error {
	if c.root == 0 {
		return ErrInvalidRoot
	}
	c.stack = c.stack[:0]
	c.valid = false
	c.eof = false

	// Descend from root, taking the leftmost child at each interior level
	// (i.e. cell[0].LeftChild), until we land on a leaf.
	pgno := c.root
	for {
		if len(c.stack) >= maxBTreeDepth {
			return ErrInvalidRoot
		}
		page, err := readBTreePage(ctx, c.pager, pgno)
		if err != nil {
			return err
		}
		if !page.Type.IsTable() {
			return ErrNotTableBTree
		}
		c.stack = append(c.stack, frame{page: page, cellIdx: 0})

		if page.Type == format.LeafTable {
			break
		}
		// Interior: descend into cell[0].LeftChild (or RightMost if cellCount==0).
		if page.CellCount == 0 {
			pgno = pager.PageNo(page.RightMost)
		} else {
			cellBuf, err := page.CellSlice(0)
			if err != nil {
				return err
			}
			cell, _, err := format.DecodeTableInteriorCell(cellBuf)
			if err != nil {
				return err
			}
			pgno = pager.PageNo(cell.LeftChild)
		}
		if pgno == 0 {
			return ErrInvalidRoot
		}
	}

	// Now top of stack is a leaf with cellIdx=0. If the leftmost leaf is
	// empty (e.g. after deletes), advance to the next non-empty leaf.
	if c.stack[len(c.stack)-1].page.CellCount == 0 {
		c.valid = true
		return c.Next(ctx)
	}
	return c.populateLeafCell(ctx)
}

// maxBTreeDepth guards cursor descents against cyclic/corrupt B-Tree page links.
const maxBTreeDepth = 64

// SeekRowID positions the cursor on the cell whose RowID == target. If
// no such row exists Valid() returns false. Use after a Reset / fresh
// cursor; SeekRowID does its own descent from root.
func (c *TableCursor) SeekRowID(ctx context.Context, target int64) error {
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
		if !page.Type.IsTable() {
			return ErrNotTableBTree
		}

		if page.Type == format.LeafTable {
			c.stack = append(c.stack, frame{page: page, cellIdx: 0})
			break
		}

		// Interior: binary-search for the first cell whose RowID >= target.
		// Descend that cell's LeftChild (or RightMost if all cells have
		// RowID < target).
		lo, hi := 0, int(page.CellCount)
		for lo < hi {
			mid := (lo + hi) / 2
			cellBuf, err := page.CellSlice(mid)
			if err != nil {
				return err
			}
			cell, _, err := format.DecodeTableInteriorCell(cellBuf)
			if err != nil {
				return err
			}
			if int64(cell.RowID) < target {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		c.stack = append(c.stack, frame{page: page, cellIdx: lo})
		if lo == int(page.CellCount) {
			pgno = pager.PageNo(page.RightMost)
		} else {
			cellBuf, err := page.CellSlice(lo)
			if err != nil {
				return err
			}
			cell, _, err := format.DecodeTableInteriorCell(cellBuf)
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

	// Leaf: linear scan for matching rowid (cells are sorted ascending).
	top := &c.stack[len(c.stack)-1]
	for i := 0; i < int(top.page.CellCount); i++ {
		cellBuf, err := top.page.CellSlice(i)
		if err != nil {
			return err
		}
		cell, _, err := format.DecodeTableLeafCell(cellBuf, top.page.PageSize,
			uint32(c.pager.PageSize()-c.pager.UsableSize()))
		if err != nil {
			return err
		}
		if cell.RowID == target {
			top.cellIdx = i
			return c.populateLeafCell(ctx)
		}
		if cell.RowID > target {
			break
		}
	}
	c.valid = false
	c.eof = true
	return nil
}

// Last positions the cursor on the cell with the highest RowID by
// descending the rightmost path. O(log N) vs full scan. Returns valid=false
// for an empty table.
func (c *TableCursor) Last(ctx context.Context) error {
	if c.root == 0 {
		return ErrInvalidRoot
	}
	c.stack = c.stack[:0]
	c.valid = false
	c.eof = false

	// Descend from root, always following RightMost pointers to reach the
	// rightmost leaf — the leaf that holds the highest RowIDs.
	pgno := c.root
	for {
		if len(c.stack) >= maxBTreeDepth {
			return ErrInvalidRoot
		}
		page, err := readBTreePage(ctx, c.pager, pgno)
		if err != nil {
			return err
		}
		if !page.Type.IsTable() {
			return ErrNotTableBTree
		}
		if page.Type == format.LeafTable {
			c.stack = append(c.stack, frame{page: page, cellIdx: 0})
			break
		}
		// Interior: descend via RightMost (cellIdx = CellCount represents RightMost).
		c.stack = append(c.stack, frame{page: page, cellIdx: int(page.CellCount)})
		pgno = pager.PageNo(page.RightMost)
		if pgno == 0 {
			c.valid = false
			c.eof = true
			return nil
		}
	}

	// If the rightmost leaf is non-empty, pick its last cell. Otherwise walk
	// backward across interior siblings to find the last non-empty leaf.
	for {
		top := &c.stack[len(c.stack)-1]
		if top.page.CellCount > 0 {
			top.cellIdx = int(top.page.CellCount) - 1
			return c.populateLeafCell(ctx)
		}
		c.stack = c.stack[:len(c.stack)-1]
		found := false
		for len(c.stack) > 0 {
			f := &c.stack[len(c.stack)-1]
			f.cellIdx--
			if f.cellIdx >= 0 {
				cellBuf, _ := f.page.CellSlice(f.cellIdx)
				cell, _, err := format.DecodeTableInteriorCell(cellBuf)
				if err != nil {
					return err
				}
				if cell.LeftChild == 0 {
					continue
				}
				pg := pager.PageNo(cell.LeftChild)
				for {
					if len(c.stack) >= maxBTreeDepth {
						return ErrInvalidRoot
					}
					p, err := readBTreePage(ctx, c.pager, pg)
					if err != nil {
						return err
					}
					if !p.Type.IsTable() {
						return ErrNotTableBTree
					}
					if p.Type == format.LeafTable {
						c.stack = append(c.stack, frame{page: p, cellIdx: 0})
						found = true
						break
					}
					c.stack = append(c.stack, frame{page: p, cellIdx: int(p.CellCount)})
					pg = pager.PageNo(p.RightMost)
					if pg == 0 {
						break
					}
				}
				if found {
					break
				}
				continue
			}
			c.stack = c.stack[:len(c.stack)-1]
		}
		if !found {
			c.valid = false
			c.eof = true
			return nil
		}
	}
}

// Next advances the cursor to the next leaf cell. Sets Eof when past the
// last row.
func (c *TableCursor) Next(ctx context.Context) error {
	if c.eof {
		return ErrCursorEOF
	}
	if !c.valid {
		return ErrCursorEOF
	}
	// Advance within the current leaf if possible.
	top := &c.stack[len(c.stack)-1]
	top.cellIdx++
	if top.cellIdx < int(top.page.CellCount) {
		return c.populateLeafCell(ctx)
	}

	// Pop leaf and ascend until we find an interior frame with another
	// child to descend into.
	c.stack = c.stack[:len(c.stack)-1]
	for len(c.stack) > 0 {
		f := &c.stack[len(c.stack)-1]
		// f.cellIdx was the last child index we descended into. For an
		// interior page, we follow cell[0].LeftChild, cell[1].LeftChild,
		// ..., cell[N-1].LeftChild, then RightMost. So the descent index
		// progresses 0 → 1 → ... → CellCount, and every step descends.
		f.cellIdx++
		if f.cellIdx <= int(f.page.CellCount) {
			// Determine the next child page number.
			var childPgno pager.PageNo
			if f.cellIdx == int(f.page.CellCount) {
				childPgno = pager.PageNo(f.page.RightMost)
			} else {
				cellBuf, err := f.page.CellSlice(f.cellIdx)
				if err != nil {
					return err
				}
				cell, _, err := format.DecodeTableInteriorCell(cellBuf)
				if err != nil {
					return err
				}
				childPgno = pager.PageNo(cell.LeftChild)
			}
			if childPgno == 0 {
				continue
			}
			// Descend leftmost from childPgno.
			pgno := childPgno
			for {
				if len(c.stack) >= maxBTreeDepth {
					return ErrInvalidRoot
				}
				page, err := readBTreePage(ctx, c.pager, pgno)
				if err != nil {
					return err
				}
				if !page.Type.IsTable() {
					return ErrNotTableBTree
				}
				c.stack = append(c.stack, frame{page: page, cellIdx: 0})
				if page.Type == format.LeafTable {
					break
				}
				if page.CellCount == 0 {
					pgno = pager.PageNo(page.RightMost)
				} else {
					cellBuf, err := page.CellSlice(0)
					if err != nil {
						return err
					}
					cell, _, err := format.DecodeTableInteriorCell(cellBuf)
					if err != nil {
						return err
					}
					pgno = pager.PageNo(cell.LeftChild)
				}
				if pgno == 0 {
					return ErrInvalidRoot
				}
			}
			// Top of stack is a leaf; if it has cells, populate. Else loop
			// up and try the next sibling.
			top := c.stack[len(c.stack)-1].page
			if top.CellCount > 0 {
				return c.populateLeafCell(ctx)
			}
			c.stack = c.stack[:len(c.stack)-1]
			continue
		}
		// Exhausted this interior frame; pop and continue ascending.
		c.stack = c.stack[:len(c.stack)-1]
	}

	// Stack empty: end of tree.
	c.valid = false
	c.eof = true
	c.curPayload = nil
	return nil
}

// populateLeafCell decodes the cell at the top frame's current cellIdx and
// fills curRowID + curPayload. The top frame's page must be LeafTable.
func (c *TableCursor) populateLeafCell(ctx context.Context) error {
	top := c.stack[len(c.stack)-1]
	page := top.page
	idx := top.cellIdx
	if idx >= int(page.CellCount) {
		c.valid = false
		c.eof = true
		c.curPayload = nil
		return nil
	}
	cellBuf, err := page.CellSlice(idx)
	if err != nil {
		return err
	}
	cell, n, err := format.DecodeTableLeafCell(cellBuf, page.PageSize, uint32(c.pager.PageSize()-c.pager.UsableSize()))
	if err != nil {
		return err
	}
	c.curConsumed = n
	c.curRowID = cell.RowID

	// Assemble payload: inline + overflow chain.
	usable := c.pager.UsableSize()
	fetch := func(pgno uint32) ([]byte, error) {
		return c.pager.ReadPage(ctx, pager.PageNo(pgno))
	}
	full, err := format.AssemblePayload(fetch, cell.InlinePayload,
		cell.OverflowFirstPage, int(cell.PayloadSize), usable)
	if err != nil {
		return err
	}
	c.curPayload = full
	c.valid = true
	c.eof = false
	return nil
}

// readBTreePage fetches a single page and parses its b-tree header.
// Page 1 has its header at offset 100; all other pages at offset 0.
//
// When the pager implements pager.BTreePageCacher (e.g. WriteablePager in
// direct-write mode), parsed pages are cached so repeated traversals of
// interior pages (especially the root) avoid allocation of CellPointer
// arrays on every access.
func readBTreePage(ctx context.Context, p pager.Pager, pgno pager.PageNo) (*format.BTreePage, error) {
	if bpc, ok := p.(pager.BTreePageCacher); ok {
		return bpc.ReadBTreePage(ctx, pgno)
	}
	raw, err := p.ReadPage(ctx, pgno)
	if err != nil {
		return nil, err
	}
	var hdrOff uint16
	if pgno == 1 {
		hdrOff = format.HeaderSize
	}
	return format.DecodeBTreePage(raw, uint32(pgno), hdrOff)
}
