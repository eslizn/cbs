package exec

import (
	"context"
	"sort"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/sorter"
	valuecmp "github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/sql/analyzer"
)

// TableScan reads every row of a table B-Tree, decoding each cell's record
// into a Row. The leading column of every Row is the rowID (so a SELECT *
// over a table with N declared columns yields rows with N values; rowID
// is left out of Row.Values to match SQLite's user-visible model).
type TableScan struct {
	Pager        pager.Pager
	RootPage     pager.PageNo
	NumCols      int
	RowIDAlias   int
	IncludeRowID bool
	// Table, when set, drives VIRTUAL/STORED record layout and virtual
	// generated-column materialization to match SQLite's on-disk format.
	Table *analyzer.Table

	cur    *btree.TableCursor
	idxCur *btree.IndexCursor
	schema *Schema

	// Reusable buffers to avoid per-row allocation.
	padBuf    []format.Value
	rowBuf    []format.Value      // reused for DecodeRecordInto
	mappedBuf []format.Value      // reused for schema-aware table rows
	typeBuf   []format.SerialType // reused for DecodeRecordInto
	row       Row
}

// NewTableScan builds a scan over the table at root. names is the list of
// declared column names (driving the output schema); numCols ≥ len(names)
// allows callers to over-allocate slots if they want.
func NewTableScan(p pager.Pager, root pager.PageNo, names []string) *TableScan {
	return &TableScan{
		Pager:      p,
		RootPage:   root,
		NumCols:    len(names),
		RowIDAlias: -1,
		schema:     &Schema{Names: append([]string(nil), names...)},
	}
}

// ConfigureRowID enables the hidden rowid execution slot and materializes an
// INTEGER PRIMARY KEY alias into its declared column slot.
func (s *TableScan) ConfigureRowID(alias int) {
	s.IncludeRowID = true
	s.RowIDAlias = alias
	s.schema.Names = append(s.schema.Names, "__cbs_rowid")
}

func (s *TableScan) Schema() *Schema { return s.schema }

func (s *TableScan) Open(ctx context.Context) error {
	if s.Table != nil && s.Table.WithoutRowID {
		s.idxCur = btree.NewIndexCursor(s.Pager, s.RootPage)
		s.idxCur.KeySpecs = withoutRowIDKeySpecs(s.Table)
		return s.idxCur.First(ctx)
	}
	s.cur = btree.NewTableCursor(s.Pager, s.RootPage)
	return s.cur.First(ctx)
}

func (s *TableScan) Next(ctx context.Context) (*Row, error) {
	if s.Table != nil && s.Table.WithoutRowID {
		return s.nextWithoutRowID(ctx)
	}
	if s.cur == nil || !s.cur.Valid() {
		return nil, nil
	}
	rowID := s.cur.RowID()
	var values []format.Value
	if s.Table != nil {
		decoded, err := decodeTableRowInto(s.cur.Payload(), s.Table, rowID, &s.rowBuf, &s.typeBuf, &s.mappedBuf, &s.row)
		if err != nil {
			return nil, err
		}
		values = decoded.Values
	} else {
		rec, _, err := format.DecodeRecordInto(s.cur.Payload(), &s.rowBuf, &s.typeBuf)
		if err != nil {
			return nil, err
		}
		values = rec.Values
	}
	// Pad / truncate to NumCols so projection can index by column ordinal.
	if len(values) < s.NumCols {
		if cap(s.padBuf) < s.NumCols {
			s.padBuf = make([]format.Value, s.NumCols)
		}
		padded := s.padBuf[:s.NumCols]
		copy(padded, values)
		for i := len(values); i < s.NumCols; i++ {
			padded[i] = format.Value{Kind: format.ValueNull}
		}
		values = padded
	} else if len(values) > s.NumCols {
		values = values[:s.NumCols]
	}
	if s.IncludeRowID {
		needed := s.NumCols + 1
		if cap(s.padBuf) < needed {
			s.padBuf = make([]format.Value, needed)
		}
		materialized := s.padBuf[:needed]
		copy(materialized, values)
		for i := len(values); i < s.NumCols; i++ {
			materialized[i] = format.Value{Kind: format.ValueNull}
		}
		// decodeTableRow already fills the INTEGER PRIMARY KEY alias.
		if s.Table == nil && s.RowIDAlias >= 0 && s.RowIDAlias < s.NumCols {
			materialized[s.RowIDAlias] = format.Value{Kind: format.ValueInt, Int: rowID}
		}
		materialized[s.NumCols] = format.Value{Kind: format.ValueInt, Int: rowID}
		values = materialized
	}
	s.row.Values = values
	s.row.RowID = rowID
	if err := s.cur.Next(ctx); err != nil {
		return nil, err
	}
	return &s.row, nil
}

func (s *TableScan) nextWithoutRowID(ctx context.Context) (*Row, error) {
	if s.idxCur == nil || !s.idxCur.Valid() {
		return nil, nil
	}
	values, err := decodeWithoutRowIDRecord(s.Table, s.idxCur.Key())
	if err != nil {
		return nil, err
	}
	if len(values) < s.NumCols {
		if cap(s.padBuf) < s.NumCols {
			s.padBuf = make([]format.Value, s.NumCols)
		}
		padded := s.padBuf[:s.NumCols]
		copy(padded, values)
		for i := len(values); i < s.NumCols; i++ {
			padded[i] = format.Value{Kind: format.ValueNull}
		}
		values = padded
	} else if len(values) > s.NumCols {
		values = values[:s.NumCols]
	}
	s.row.Values = values
	s.row.RowID = 0
	if err := s.idxCur.Next(ctx); err != nil {
		return nil, err
	}
	return &s.row, nil
}

func (s *TableScan) Close(_ context.Context) error {
	var err error
	if s.cur != nil {
		err = s.cur.Close()
		s.cur = nil
	}
	if s.idxCur != nil {
		if closeErr := s.idxCur.Close(); err == nil {
			err = closeErr
		}
		s.idxCur = nil
	}
	return err
}

// IndexLookup probes a secondary index for entries matching a key prefix
// and yields the corresponding table rows.
//
// supports equality on the leftmost N columns of the index. The
// caller (planner) builds the prefix-key Eval list; IndexLookup walks
// the index from SeekGE(prefix) and stops at the first record whose key
// no longer starts with the prefix. For each match it follows the index
// entry's trailing rowID into the table b-tree.
//
// OuterRow lets the join layer bind PrefixKeys against the current
// outer (left) row, so the same IndexLookup can serve as the inner side
// of a NestedLoopJoin. When OuterRow is nil the Evals see an empty row
// single-source behaviour. SetOuterRow / RowBinder is the
// interface NestedLoopJoin uses to swap the row per outer tuple.
type IndexLookup struct {
	Pager        pager.Pager
	IndexRoot    pager.PageNo
	TableRoot    pager.PageNo
	NumCols      int
	RowIDAlias   int
	IncludeRowID bool
	// Index, when set, supplies DESC/COLLATE key specs for SeekGE.
	Index *analyzer.Index
	// Table, when set, drives VIRTUAL/STORED record layout like TableScan.
	Table *analyzer.Table
	// PrefixKeys are evaluated at Open against OuterRow (or nil). Callers
	// providing outer-row-dependent Evals must pair with SetOuterRow before
	// each Open, e.g. from NestedLoopJoin.Next.
	PrefixKeys []Eval
	// MatchPrefixLen is the number of leading index columns that must
	// equal the corresponding prefix-key value. Equal to len(PrefixKeys).
	MatchPrefixLen int
	Params         *EvalContext
	OuterRow       *Row

	idxCur   *btree.IndexCursor
	tabCur   *btree.TableCursor
	mainCur  *btree.IndexCursor // WITHOUT ROWID primary storage
	prefix   []format.Value
	nullSeen bool // any prefix value is NULL → yield no rows (SQL semantics)
	schema   *Schema
	names    []string

	// Reusable buffers to avoid per-row allocation.
	padBuf    []format.Value
	rowBuf    []format.Value      // reused for DecodeRecordInto
	mappedBuf []format.Value      // reused for schema-aware table rows
	typeBuf   []format.SerialType // reused for DecodeRecordInto
	row       Row
}

func (l *IndexLookup) ConfigureRowID(alias int) {
	l.IncludeRowID = true
	l.RowIDAlias = alias
	l.schema.Names = append(l.schema.Names, "__cbs_rowid")
}

// RowBinder is implemented by iterators whose Open depends on an outer
// row (currently only IndexLookup). NestedLoopJoin type-asserts on it to
// bind the current left row before re-opening the inner iterator.
type RowBinder interface {
	SetOuterRow(*Row)
}

// SetOuterRow lets NestedLoopJoin plumb the current outer row into the
// PrefixKeys Evals.
func (l *IndexLookup) SetOuterRow(r *Row) { l.OuterRow = r }

// NewIndexLookup constructs an IndexLookup. names is the table's
// column list (drives output schema).
func NewIndexLookup(p pager.Pager, indexRoot, tableRoot pager.PageNo,
	names []string, prefixKeys []Eval) *IndexLookup {
	return &IndexLookup{
		Pager:          p,
		IndexRoot:      indexRoot,
		TableRoot:      tableRoot,
		NumCols:        len(names),
		PrefixKeys:     prefixKeys,
		MatchPrefixLen: len(prefixKeys),
		schema:         &Schema{Names: append([]string(nil), names...)},
		names:          append([]string(nil), names...),
	}
}

func (l *IndexLookup) Schema() *Schema { return l.schema }

func (l *IndexLookup) Open(ctx context.Context) error {
	// Materialise prefix using the current outer row (nil in the
	// single-source case; an actual left row when driven by
	// NestedLoopJoin).
	l.prefix = make([]format.Value, len(l.PrefixKeys))
	l.nullSeen = false
	for i, ev := range l.PrefixKeys {
		v, err := ev(l.OuterRow, l.Params)
		if err != nil {
			return err
		}
		if v.Kind == format.ValueNull {
			// SQL "col = NULL" is UNKNOWN → produce no rows.
			l.nullSeen = true
		}
		l.prefix[i] = v
	}
	// Reuse cursors across re-opens (driven by NestedLoopJoin per left row).
	if l.idxCur == nil {
		l.idxCur = btree.NewIndexCursor(l.Pager, l.IndexRoot)
		if l.Index != nil {
			l.idxCur.KeySpecs = indexKeySpecs(l.Table, l.Index)
		}
	} else {
		l.idxCur.Reset()
	}
	if l.Table != nil && l.Table.WithoutRowID {
		if l.mainCur == nil {
			l.mainCur = btree.NewIndexCursor(l.Pager, l.TableRoot)
			l.mainCur.KeySpecs = withoutRowIDKeySpecs(l.Table)
		} else {
			l.mainCur.Reset()
		}
	} else {
		if l.tabCur == nil {
			l.tabCur = btree.NewTableCursor(l.Pager, l.TableRoot)
		} else {
			l.tabCur.Reset()
		}
	}
	if l.nullSeen {
		return nil
	}
	return l.idxCur.SeekGE(ctx, l.prefix)
}

func (l *IndexLookup) Next(ctx context.Context) (*Row, error) {
	if l.nullSeen {
		return nil, nil
	}
	for l.idxCur != nil && l.idxCur.Valid() {
		key := l.idxCur.Key()
		if !indexKeyMatchesPrefix(key, l.prefix, l.idxCur.KeySpecs) {
			return nil, nil
		}
		// Advance the index BEFORE returning so the next call lands on
		// the next candidate.
		if err := l.idxCur.Next(ctx); err != nil {
			return nil, err
		}

		var values []format.Value
		if l.Table != nil && l.Table.WithoutRowID {
			pkLen := 0
			if pk, err := withoutRowIDPrimaryKeyOrdinals(l.Table); err == nil {
				pkLen = len(pk)
			}
			if pkLen == 0 || len(key.Values) < pkLen {
				continue
			}
			pkVals := key.Values[len(key.Values)-pkLen:]
			if err := l.mainCur.SeekGE(ctx, pkVals); err != nil {
				return nil, err
			}
			if !l.mainCur.Valid() || btree.CompareRecordPrefix(l.mainCur.Key(), pkVals, l.mainCur.KeySpecs) != 0 {
				continue
			}
			decoded, err := decodeWithoutRowIDRecord(l.Table, l.mainCur.Key())
			if err != nil {
				return nil, err
			}
			values = decoded
		} else {
			if len(key.Values) == 0 || key.Values[len(key.Values)-1].Kind != format.ValueInt {
				continue
			}
			rowID := key.Values[len(key.Values)-1].Int
			if err := l.tabCur.SeekRowID(ctx, rowID); err != nil {
				return nil, err
			}
			if !l.tabCur.Valid() {
				continue
			}
			if l.Table != nil {
				decoded, err := decodeTableRowInto(l.tabCur.Payload(), l.Table, rowID, &l.rowBuf, &l.typeBuf, &l.mappedBuf, &l.row)
				if err != nil {
					return nil, err
				}
				values = decoded.Values
			} else {
				rec, _, err := format.DecodeRecordInto(l.tabCur.Payload(), &l.rowBuf, &l.typeBuf)
				if err != nil {
					return nil, err
				}
				values = rec.Values
			}
			if len(values) < l.NumCols {
				if cap(l.padBuf) < l.NumCols {
					l.padBuf = make([]format.Value, l.NumCols)
				}
				padded := l.padBuf[:l.NumCols]
				copy(padded, values)
				for i := len(values); i < l.NumCols; i++ {
					padded[i] = format.Value{Kind: format.ValueNull}
				}
				values = padded
			} else if len(values) > l.NumCols {
				values = values[:l.NumCols]
			}
			if l.IncludeRowID {
				needed := l.NumCols + 1
				if cap(l.padBuf) < needed {
					l.padBuf = make([]format.Value, needed)
				}
				materialized := l.padBuf[:needed]
				copy(materialized, values)
				for i := len(values); i < l.NumCols; i++ {
					materialized[i] = format.Value{Kind: format.ValueNull}
				}
				if l.Table == nil && l.RowIDAlias >= 0 && l.RowIDAlias < l.NumCols {
					materialized[l.RowIDAlias] = format.Value{Kind: format.ValueInt, Int: rowID}
				}
				materialized[l.NumCols] = format.Value{Kind: format.ValueInt, Int: rowID}
				values = materialized
			}
			l.row.Values = values
			l.row.RowID = rowID
			return &l.row, nil
		}
		if len(values) < l.NumCols {
			if cap(l.padBuf) < l.NumCols {
				l.padBuf = make([]format.Value, l.NumCols)
			}
			padded := l.padBuf[:l.NumCols]
			copy(padded, values)
			for i := len(values); i < l.NumCols; i++ {
				padded[i] = format.Value{Kind: format.ValueNull}
			}
			values = padded
		} else if len(values) > l.NumCols {
			values = values[:l.NumCols]
		}
		l.row.Values = values
		l.row.RowID = 0
		return &l.row, nil
	}
	return nil, nil
}

func (l *IndexLookup) Close(_ context.Context) error {
	// Only reset cursors (preserve backing array for reuse in join loops).
	// The pager/page cache is owned by the caller.
	if l.idxCur != nil {
		l.idxCur.Reset()
	}
	if l.tabCur != nil {
		l.tabCur.Reset()
	}
	if l.mainCur != nil {
		l.mainCur.Reset()
	}
	return nil
}

// indexKeyMatchesPrefix reports whether key's first len(prefix) values
// equal prefix under the index key program (DESC/COLLATE aware).
func indexKeyMatchesPrefix(key format.Record, prefix []format.Value, specs []btree.KeySpec) bool {
	return btree.CompareRecordPrefix(key, prefix, specs) == 0
}

// ---- Filter -------------------------------------------------------------

// Filter evaluates Pred for each row and yields only those that are truthy.
type Filter struct {
	Child  Iterator
	Pred   Eval
	Params *EvalContext
}

func (f *Filter) Schema() *Schema { return f.Child.Schema() }

func (f *Filter) Open(ctx context.Context) error { return f.Child.Open(ctx) }

func (f *Filter) Next(ctx context.Context) (*Row, error) {
	for {
		r, err := f.Child.Next(ctx)
		if err != nil {
			return nil, err
		}
		if r == nil {
			return nil, nil
		}
		v, err := f.Pred(r, f.Params)
		if err != nil {
			return nil, err
		}
		if v.Kind == format.ValueNull {
			continue
		}
		if isTruthy(v) {
			return r, nil
		}
	}
}

func (f *Filter) Close(ctx context.Context) error { return f.Child.Close(ctx) }

// ---- Project ------------------------------------------------------------

// Project evaluates one Eval per output column for each input row.
type Project struct {
	Child   Iterator
	Exprs   []Eval
	Params  *EvalContext
	Outputs *Schema
	row     Row
}

func (p *Project) Schema() *Schema                { return p.Outputs }
func (p *Project) Open(ctx context.Context) error { return p.Child.Open(ctx) }

func (p *Project) Next(ctx context.Context) (*Row, error) {
	in, err := p.Child.Next(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, nil
	}
	if cap(p.row.Values) < len(p.Exprs) {
		p.row.Values = make([]format.Value, len(p.Exprs))
	} else {
		p.row.Values = p.row.Values[:len(p.Exprs)]
	}
	for i, fn := range p.Exprs {
		v, err := fn(in, p.Params)
		if err != nil {
			return nil, err
		}
		p.row.Values[i] = v
	}
	p.row.RowID = 0
	return &p.row, nil
}

func (p *Project) Close(ctx context.Context) error { return p.Child.Close(ctx) }

// ---- Sort ---------------------------------------------------------------

// SortKey is one (eval, desc) pair. NullsFirst overrides the
// default SQLite NULL ordering (NULLs first in ASC, last in DESC).
// Collation is the collation sequence name (e.g. "NOCASE", "RTRIM").
// Empty string means BINARY (default).
type SortKey struct {
	Eval       Eval
	Desc       bool
	NullsFirst bool
	NullsSet   bool
	Collation  string // collation sequence for value comparison
}

// Sort buffers child rows and emits them in sorted order. For datasets
// that fit in memory (default: ~2 MiB), an in-memory stable sort is used.
// Larger datasets automatically spill sorted runs directly to a temporary OS
// file on disk using an N-way external merge sort.
type Sort struct {
	Child  Iterator
	Keys   []SortKey
	Params *EvalContext

	// Internal state.
	rows    []*Row
	idx     int
	loaded  bool
	spilled bool
	sorter  *sorter.Sorter
}

func (s *Sort) Schema() *Schema { return s.Child.Schema() }

const sortMemLimit = sorter.DefaultMemLimit

func (s *Sort) Open(ctx context.Context) error {
	s.cleanupTemp(ctx)
	s.rows = nil
	s.idx = 0
	s.loaded = false
	s.spilled = false
	return s.Child.Open(ctx)
}

func (s *Sort) Next(ctx context.Context) (*Row, error) {
	if !s.loaded {
		if err := s.collect(ctx); err != nil {
			return nil, err
		}
		s.loaded = true
	}
	if s.spilled {
		return s.nextFromSorter(ctx)
	}
	if s.idx >= len(s.rows) {
		return nil, nil
	}
	r := s.rows[s.idx]
	s.idx++
	return r, nil
}

// collect reads all child rows, evaluating sort keys once and either buffering
// in memory or feeding the external disk-spilling sorter.
func (s *Sort) collect(ctx context.Context) error {
	type sortEntry struct {
		row  *Row
		vals []format.Value
	}
	var entries []sortEntry
	memUsed := 0
	for {
		r, err := s.Child.Next(ctx)
		if err != nil {
			return err
		}
		if r == nil {
			break
		}
		// Copy values: the upstream iterator may reuse its buffer on the
		// next Next() call (see NestedLoopJoin.buf, TableScan.padBuf).
		r = CloneRow(r)
		keys := make([]format.Value, len(s.Keys))
		for ki, k := range s.Keys {
			v, err := k.Eval(r, s.Params)
			if err != nil {
				return err
			}
			keys[ki] = CloneValue(v)
		}
		if s.spilled {
			// Feed into external sorter.
			payload := encodeRowForSort(r)
			if err := s.sorter.Insert(ctx, sorter.Entry{
				Key:     s.adjustKeysForSort(keys),
				Payload: payload,
			}); err != nil {
				return err
			}
			continue
		}
		// In-memory path: check cumulative row+key byte threshold before appending.
		memUsed += 256 + keySizeEst(keys) + keySizeEst(r.Values)
		if memUsed > sortMemLimit && len(entries) >= 2 {
			// Threshold exceeded — spill to external disk sorter.
			s.initSorter()
			// Re-insert already buffered rows using their already-evaluated keys.
			for _, e := range entries {
				payload := encodeRowForSort(e.row)
				if err := s.sorter.Insert(ctx, sorter.Entry{
					Key:     s.adjustKeysForSort(e.vals),
					Payload: payload,
				}); err != nil {
					return err
				}
			}
			entries = nil
			s.spilled = true
			// Insert the current row too.
			payload := encodeRowForSort(r)
			if err := s.sorter.Insert(ctx, sorter.Entry{
				Key:     s.adjustKeysForSort(keys),
				Payload: payload,
			}); err != nil {
				return err
			}
			continue
		}
		entries = append(entries, sortEntry{row: r, vals: keys})
	}
	// Sort and finalise.
	if s.spilled {
		return s.sorter.Sort(ctx)
	}
	// In-memory sort using the single-pass pre-evaluated keys.
	orders := s.sortOrders()
	sort.SliceStable(entries, func(i, j int) bool {
		return sorter.CompareKeysOrdered(entries[i].vals, entries[j].vals, orders) < 0
	})
	s.rows = make([]*Row, len(entries))
	for i, e := range entries {
		s.rows[i] = e.row
	}
	return nil
}

// adjustKeysForSort transforms sort keys so that the external sorter's
// natural ascending byte-wise comparison produces the correct order for
// DESC, collation (NOCASE/RTRIM), and NULLS FIRST/LAST.
//
// The sorter always compares NULL < numeric < text < blob in ascending
// order. We transform keys here to match the caller's desired order.
func (s *Sort) adjustKeysForSort(keys []format.Value) []format.Value {
	return append([]format.Value(nil), keys...)
}

func (s *Sort) sortOrders() []sorter.KeyOrder {
	orders := make([]sorter.KeyOrder, len(s.Keys))
	for i, key := range s.Keys {
		orders[i] = sorter.KeyOrder{
			Desc: key.Desc, NullsFirst: key.NullsFirst, NullsSet: key.NullsSet,
			Collation: valuecmp.Collation(key.Collation),
		}
	}
	return orders
}

// initSorter creates a disk-spilling external sorter.
func (s *Sort) initSorter() {
	s.sorter = sorter.NewDisk(sortMemLimit)
	s.sorter.SetKeyOrders(s.sortOrders())
}

// nextFromSorter reads the next row from the external sorter.
func (s *Sort) nextFromSorter(ctx context.Context) (*Row, error) {
	entry, err := s.sorter.Next(ctx)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, nil
	}
	return decodeRowFromSort(entry.Payload)
}

func (s *Sort) cleanupTemp(ctx context.Context) {
	if s.sorter != nil {
		_ = s.sorter.Close(ctx)
		s.sorter = nil
	}
}

func (s *Sort) Close(ctx context.Context) error {
	s.rows = nil
	s.cleanupTemp(ctx)
	return s.Child.Close(ctx)
}

// encodeRowForSort serialises a Row for storage in the external sorter.
func encodeRowForSort(r *Row) []byte {
	hasSubtype := false
	for _, v := range r.Values {
		if v.Subtype != 0 {
			hasSubtype = true
			break
		}
	}
	extra := 1
	if hasSubtype {
		extra = 2
	}
	vals := make([]format.Value, len(r.Values)+extra)
	copy(vals, r.Values)
	vals[len(r.Values)] = format.Value{Kind: format.ValueInt, Int: r.RowID}
	if hasSubtype {
		subtypes := make([]byte, len(r.Values))
		for i, v := range r.Values {
			subtypes[i] = v.Subtype
		}
		vals[len(r.Values)+1] = format.Value{Kind: format.ValueBlob, Bytes: subtypes}
	}
	return format.EncodeRecord(vals)
}

// decodeRowFromSort deserialises a Row previously stored by encodeRowForSort.
func decodeRowFromSort(data []byte) (*Row, error) {
	rec, _, err := format.DecodeRecord(data)
	if err != nil {
		return nil, err
	}
	row := &Row{Values: rec.Values}
	if n := len(rec.Values); n >= 2 && rec.Values[n-1].Kind == format.ValueBlob {
		subtypes := rec.Values[n-1].Bytes
		row.RowID = rec.Values[n-2].Int
		row.Values = rec.Values[:n-2]
		for i := 0; i < len(row.Values) && i < len(subtypes); i++ {
			row.Values[i].Subtype = subtypes[i]
		}
	} else if n > 0 {
		row.RowID = rec.Values[n-1].Int
		row.Values = rec.Values[:n-1]
	}
	return row, nil
}

func keySizeEst(keys []format.Value) int {
	n := 0
	for _, k := range keys {
		n += 16
		if k.Kind == format.ValueText || k.Kind == format.ValueBlob {
			n += len(k.Bytes)
		}
	}
	return n
}

// ---- Limit / Offset -----------------------------------------------------

// Limit truncates the row stream after at most N rows; Offset skips an
// initial M rows.
type Limit struct {
	Child  Iterator
	N      int64 // <0 means "unlimited"
	Offset int64

	skipped int64
	emitted int64
	primed  bool
}

func (l *Limit) Schema() *Schema { return l.Child.Schema() }
func (l *Limit) Open(ctx context.Context) error {
	l.skipped = 0
	l.emitted = 0
	l.primed = false
	return l.Child.Open(ctx)
}

func (l *Limit) Next(ctx context.Context) (*Row, error) {
	for !l.primed && l.skipped < l.Offset {
		r, err := l.Child.Next(ctx)
		if err != nil {
			return nil, err
		}
		if r == nil {
			l.primed = true
			return nil, nil
		}
		l.skipped++
	}
	l.primed = true
	if l.N >= 0 && l.emitted >= l.N {
		return nil, nil
	}
	r, err := l.Child.Next(ctx)
	if err != nil || r == nil {
		return r, err
	}
	l.emitted++
	return r, nil
}

func (l *Limit) Close(ctx context.Context) error { return l.Child.Close(ctx) }
