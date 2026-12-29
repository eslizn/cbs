package vtab

import (
	"context"
	"fmt"
	"sort"
	"sync/atomic"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// fts5CursorSeq is the connection-global FTS5 cursor-id counter
// (SQLite's Fts5Global.iNextId, shared by every FTS5 table). Each
// xOpen increments it; the value is exposed through the hidden
// table-name column.
var fts5CursorSeq atomic.Int64

// MatchConstraint is one WHERE MATCH term offered to BestIndex: the
// column of the MATCH left-hand side (-1 for the table-name column) and
// the evaluated pattern text.
type MatchConstraint struct {
	Column  int
	Pattern string
}

// BestIndex implements vtab.BestIndexer for FTS5: it accepts the first
// MATCH constraint as the scan strategy.
func (t *FTS5Table) BestIndex(info *IndexInfo) error {
	info.Used = make([]bool, len(info.Constraints))
	info.MatchCol = -1
	info.MatchPattern = ""
	info.MatchUsed = false
	if len(info.Matches) > 0 {
		info.MatchCol = info.Matches[0].Column
		info.MatchPattern = info.Matches[0].Pattern
		info.MatchUsed = true
	}
	return nil
}

// OpenWithConstraints implements vtab.ConstrainedOpener: a MATCH scan
// when a MATCH constraint was accepted, otherwise a plain full scan.
func (t *FTS5Table) OpenWithConstraints(ctx context.Context, info *IndexInfo) (Cursor, error) {
	if info.MatchUsed {
		return t.openMatchCursor(ctx, info.MatchPattern, info.MatchCol)
	}
	return t.Open(ctx)
}

// openMatchCursor parses and evaluates the MATCH pattern and returns a
// cursor iterating the matching rowids in ascending order.
func (t *FTS5Table) openMatchCursor(ctx context.Context, pattern string, iCol int) (Cursor, error) {
	state, err := t.ParseMatch(ctx, pattern, iCol)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(state.Docs))
	for rowID := range state.Docs {
		ids = append(ids, rowID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	t.mu.Lock()
	if t.store == nil {
		t.mu.Unlock()
		return nil, fmt.Errorf("vtab: fts5 %q: no store", t.name)
	}
	if err := t.ensureLoadedLocked(ctx); err != nil {
		t.mu.Unlock()
		return nil, err
	}
	c := &FTS5MatchCursor{
		table:    t,
		pgr:      t.store.ReadHandle(),
		cols:     len(t.cols),
		rowIDs:   ids,
		state:    state,
		cursorID: fts5CursorSeq.Add(1),
	}
	if t.content == fts5ContentNormal || t.content == fts5ContentUnindexed {
		root, ok := t.store.ShadowRoot(t.name + "_content")
		if ok {
			c.contentRoot = root
		}
	} else if t.content == fts5ContentExternal {
		c.externalContent = true
	}
	t.mu.Unlock()
	return c, nil
}

// ParseMatch parses and evaluates a MATCH pattern, returning the shared
// match state (used by the driver to register the state and by tests).
// iCol is the implicit column filter (-1 for the table-name column).
func (t *FTS5Table) ParseMatch(ctx context.Context, pattern string, iCol int) (*FTSMatchState, error) {
	if err := checkFTS5TokenizerSpec(t.tokenizer); err != nil {
		return nil, err
	}
	q, _, err := t.evalMatchQuery(ctx, pattern, iCol)
	if err != nil {
		return nil, err
	}
	return t.newFTSMatchState(ctx, q)
}

// FTS5MatchCursor iterates the rowid set of a MATCH query in ascending
// rowid order, producing content values like a full scan.
type FTS5MatchCursor struct {
	table           *FTS5Table
	pgr             pager.Pager
	cols            int
	contentRoot     int64
	externalContent bool
	rowIDs          []int64
	pos             int
	state           *FTSMatchState
	cursorID        int64
}

// Next returns the next matching row.
func (c *FTS5MatchCursor) Next(ctx context.Context) (*Row, error) {
	for c.pos < len(c.rowIDs) {
		rowID := c.rowIDs[c.pos]
		c.pos++
		values := make([]format.Value, c.cols)
		if c.contentRoot != 0 {
			rec, found, err := readFTS5ContentRow(ctx, c.pgr, c.contentRoot, rowID)
			if err != nil {
				return nil, err
			}
			if !found {
				continue
			}
			for i := 0; i < c.cols; i++ {
				if 1+i < len(rec) {
					values[i] = rec[1+i]
				} else {
					values[i] = format.Value{Kind: format.ValueNull}
				}
			}
		} else if c.externalContent {
			extVals, found, err := c.table.readExternalRow(ctx, c.pgr, rowID)
			if err != nil {
				return nil, err
			}
			if found {
				values = extVals
			}
		}
		c.state.RowID = rowID
		return &Row{RowID: rowID, Values: values}, nil
	}
	return nil, nil
}

// Close releases the cursor.
func (c *FTS5MatchCursor) Close(ctx context.Context) error { return nil }

// MatchState returns the shared match state of this cursor.
func (c *FTS5MatchCursor) MatchState() *FTSMatchState { return c.state }

// HiddenValues returns the hidden-column values: the cursor id and the
// rank (BM25 score) of the current row.
func (c *FTS5MatchCursor) HiddenValues(ctx context.Context) ([]format.Value, error) {
	id := format.Value{Kind: format.ValueInt, Int: c.cursorID}
	rank := format.Value{Kind: format.ValueNull}
	if c.state.Query != "" {
		score := c.state.Bm25(c.state.RowID, nil)
		rank = format.Value{Kind: format.ValueFloat, Float: score}
	}
	return []format.Value{id, rank}, nil
}

// ---- plain scan cursor additions ----

// MatchState for plain scans: an empty state (no query) so auxiliary
// functions return the reference values.
func (c *FTS5Cursor) MatchState() *FTSMatchState { return c.state }

// HiddenValues for a plain scan: cursor id, NULL rank.
func (c *FTS5Cursor) HiddenValues(ctx context.Context) ([]format.Value, error) {
	return []format.Value{
		{Kind: format.ValueInt, Int: c.cursorID},
		{Kind: format.ValueNull},
	}, nil
}

// HiddenColumns implements vtab.HiddenColumner: FTS5 exposes the
// table-name column (cursor id) and the rank column after the declared
// columns.
func (t *FTS5Table) HiddenColumns() []string {
	t.mu.Lock()
	name := t.name
	t.mu.Unlock()
	return []string{name, "rank"}
}

var (
	_ BestIndexer        = (*FTS5Table)(nil)
	_ ConstrainedOpener  = (*FTS5Table)(nil)
	_ HiddenColumner     = (*FTS5Table)(nil)
	_ HiddenValueGetter  = (*FTS5Cursor)(nil)
	_ HiddenValueGetter  = (*FTS5MatchCursor)(nil)
	_ MatchStateProvider = (*FTS5MatchCursor)(nil)
)
