package vtab

import (
	"context"
	"fmt"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// Open returns a full-scan cursor. Normal mode scans the content table;
// contentless/external mode scans the docsize table (rowids).
func (t *FTS5Table) Open(ctx context.Context) (Cursor, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.store == nil {
		return nil, fmt.Errorf("vtab: fts5 %q: no store", t.name)
	}
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return nil, err
	}
	c := &FTS5Cursor{table: t, cols: len(t.cols), cursorID: fts5CursorSeq.Add(1)}
	// Plain scans still expose an (empty) MATCH state so the auxiliary
	// functions behave like the reference without a MATCH predicate.
	if st, err := t.newFTSMatchStateEmpty(ctx); err != nil {
		return nil, err
	} else {
		c.state = st
	}
	if t.content == fts5ContentNormal || t.content == fts5ContentUnindexed {
		root, ok := t.store.ShadowRoot(t.name + "_content")
		if !ok {
			return nil, fmt.Errorf("vtab: fts5 %q: %s_content shadow table not found", t.name, t.name)
		}
		c.contentRoot = root
	} else if t.content == fts5ContentExternal {
		extRoot, colIdxs, rowidIdx, err := t.resolveExternalLayout()
		if err != nil {
			return nil, err
		}
		c.extRoot = extRoot
		c.extColIdxs = colIdxs
		c.extRowidIdx = rowidIdx
	} else if t.columnsize {
		root, ok := t.store.ShadowRoot(t.name + "_docsize")
		if !ok {
			return nil, fmt.Errorf("vtab: fts5 %q: %s_docsize shadow table not found", t.name, t.name)
		}
		c.docsizeRoot = root
	}
	c.pgr = t.store.ReadHandle()
	return c, nil
}

// FTS5Cursor iterates the rows of an FTS5 table.
type FTS5Cursor struct {
	table       *FTS5Table
	pgr         pager.Pager
	cols        int
	contentRoot int64
	extRoot     int64
	extColIdxs  []int
	extRowidIdx int
	docsizeRoot int64
	cur         *btree.TableCursor
	rowID       int64
	values      []format.Value
	started     bool
	nextErr     error
	cursorID    int64
	state       *FTSMatchState
}

// Next returns the next row.
func (c *FTS5Cursor) Next(ctx context.Context) (*Row, error) {
	if !c.started {
		c.started = true
		scanRoot := c.contentRoot
		if scanRoot == 0 {
			scanRoot = c.extRoot
		}
		if scanRoot == 0 {
			scanRoot = c.docsizeRoot
		}
		if scanRoot != 0 {
			c.cur = btree.NewTableCursor(c.pgr, pager.PageNo(scanRoot))
			if err := c.cur.First(ctx); err != nil {
				c.cur.Close()
				c.cur = nil
				return nil, err
			}
		}
	}
	if c.nextErr != nil {
		err := c.nextErr
		c.nextErr = nil
		return nil, err
	}
	if c.cur == nil || !c.cur.Valid() {
		return nil, nil
	}
	c.rowID = c.cur.RowID()
	if c.contentRoot != 0 {
		rec, _, err := format.DecodeRecord(c.cur.Payload())
		if err != nil {
			return nil, err
		}
		c.values = make([]format.Value, c.cols)
		for i := 0; i < c.cols; i++ {
			if 1+i < len(rec.Values) {
				c.values[i] = rec.Values[1+i]
			} else {
				c.values[i] = format.Value{Kind: format.ValueNull}
			}
		}
	} else if c.extRoot != 0 {
		rec, _, err := format.DecodeRecord(c.cur.Payload())
		if err != nil {
			return nil, err
		}
		c.rowID, c.values = extractExternalRow(c.cur.RowID(), &rec, c.extColIdxs, c.extRowidIdx)
	} else {
		vals := make([]format.Value, c.cols)
		for i := range vals {
			vals[i] = format.Value{Kind: format.ValueNull}
		}
		c.values = vals
	}
	if c.state != nil {
		c.state.RowID = c.rowID
	}
	row := &Row{RowID: c.rowID, Values: c.values}
	if err := c.cur.Next(ctx); err != nil {
		// Mark the cursor exhausted so the next call does not
		// re-emit this row, and surface the read error then.
		c.cur.Close()
		c.cur = nil
		c.nextErr = err
	}
	return row, nil
}

// Close releases the cursor.
func (c *FTS5Cursor) Close(ctx context.Context) error {
	if c.cur != nil {
		err := c.cur.Close()
		c.cur = nil
		return err
	}
	return nil
}
