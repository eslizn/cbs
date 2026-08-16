package exec

import (
	"context"
	"encoding/binary"
	"errors"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// collectTreePages returns every page reachable from root: b-tree interior
// children and leaf-cell overflow chains. The root itself is included.
func collectTreePages(ctx context.Context, tx *pager.Tx, root pager.PageNo) ([]pager.PageNo, error) {
	if root == 0 {
		return nil, nil
	}
	seen := make(map[pager.PageNo]struct{})
	var out []pager.PageNo
	var visit func(pgno pager.PageNo) error
	visit = func(pgno pager.PageNo) error {
		if pgno == 0 {
			return nil
		}
		if _, ok := seen[pgno]; ok {
			return nil
		}
		seen[pgno] = struct{}{}
		out = append(out, pgno)
		raw, err := tx.Page(ctx, pgno)
		if err != nil {
			return err
		}
		var hdrOff uint16
		if pgno == 1 {
			hdrOff = format.HeaderSize
		}
		bt, err := format.DecodeBTreePage(raw, uint32(pgno), hdrOff)
		if err != nil {
			return err
		}
		switch bt.Type {
		case format.InteriorTable, format.InteriorIndex:
			for i := 0; i < int(bt.CellCount); i++ {
				cellBuf, err := bt.CellSlice(i)
				if err != nil {
					return err
				}
				if bt.Type == format.InteriorTable {
					cell, _, err := format.DecodeTableInteriorCell(cellBuf)
					if err != nil {
						return err
					}
					if err := visit(pager.PageNo(cell.LeftChild)); err != nil {
						return err
					}
				} else {
					cell, _, err := format.DecodeIndexInteriorCell(cellBuf, tx.PagerPageSize(), uint32(tx.PagerReserved()))
					if err != nil {
						return err
					}
					if err := visit(pager.PageNo(cell.LeftChild)); err != nil {
						return err
					}
				}
			}
			if err := visit(pager.PageNo(bt.RightMost)); err != nil {
				return err
			}
		case format.LeafTable, format.LeafIndex:
			for i := 0; i < int(bt.CellCount); i++ {
				cellBuf, err := bt.CellSlice(i)
				if err != nil {
					return err
				}
				var overflow uint32
				if bt.Type == format.LeafTable {
					cell, _, err := format.DecodeTableLeafCell(cellBuf, tx.PagerPageSize(), uint32(tx.PagerReserved()))
					if err != nil {
						return err
					}
					overflow = cell.OverflowFirstPage
				} else {
					cell, _, err := format.DecodeIndexLeafCell(cellBuf, tx.PagerPageSize(), uint32(tx.PagerReserved()))
					if err != nil {
						return err
					}
					overflow = cell.OverflowFirstPage
				}
				for overflow != 0 {
					if err := visit(pager.PageNo(overflow)); err != nil {
						return err
					}
					next, err := tx.Page(ctx, pager.PageNo(overflow))
					if err != nil {
						return err
					}
					overflow = binary.BigEndian.Uint32(next[0:4])
				}
			}
		}
		return nil
	}
	if err := visit(root); err != nil {
		return nil, err
	}
	return out, nil
}

// freeTreePages adds every page of the tree (including the root) to the
// freelist, skipping page 1.
func freeTreePages(ctx context.Context, tx *pager.Tx, root pager.PageNo) error {
	pages, err := collectTreePages(ctx, tx, root)
	if err != nil {
		return err
	}
	var firstErr error
	for _, pgno := range pages {
		if pgno == 1 {
			continue
		}
		if err := tx.Free(ctx, pgno); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

var _ = errors.New // keep errors import if unused later
