package exec

import (
	"context"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/vtab"
)

// VtabScan iterates the rows of a virtual table through the module
// cursor. The row layout matches the declared columns, then the hidden
// columns (FTS5: table-name cursor id, rank), then the hidden rowid slot
// when the query references rowid (ConfigureRowID).
type VtabScan struct {
	Table *analyzer.Table
	// Cursor factory: the driver sets OpenCursor before Open.
	OpenCursor func() (vtab.Cursor, error)
	// MatchIndex is the analyzer source index of this scan when the
	// table provides FTS5 MATCH state (-1 otherwise); Params is the
	// statement's EvalContext used to register the state.
	MatchIndex int
	Params     *EvalContext

	cur          vtab.Cursor
	schema       *Schema
	IncludeRowID bool
	RowIDAlias   int
}

func (s *VtabScan) Schema() *Schema { return s.schema }

func (s *VtabScan) ConfigureRowID(alias int) {
	s.IncludeRowID = true
	s.RowIDAlias = alias
	s.schema = &Schema{Names: append(vtabRowNames(s.Table), "__cbs_rowid")}
}

func vtabRowNames(t *analyzer.Table) []string {
	out := make([]string, 0, len(t.Columns)+len(t.HiddenColumns))
	for _, c := range t.Columns {
		out = append(out, c.Name)
	}
	for _, c := range t.HiddenColumns {
		out = append(out, c.Name)
	}
	return out
}

func (s *VtabScan) Open(ctx context.Context) error {
	if s.schema == nil {
		s.schema = &Schema{Names: vtabRowNames(s.Table)}
	}
	if s.OpenCursor == nil {
		return nil
	}
	cur, err := s.OpenCursor()
	if err != nil {
		return err
	}
	s.cur = cur
	// Register the FTS5 MATCH state so residual MATCH predicates and the
	// auxiliary functions can find it by source index.
	if s.MatchIndex >= 0 && s.Params != nil {
		if mp, ok := cur.(vtab.MatchStateProvider); ok {
			if st := mp.MatchState(); st != nil {
				st.TableIndex = s.MatchIndex
				if s.Params.MatchFTS == nil {
					s.Params.MatchFTS = make([]*vtab.FTSMatchState, s.MatchIndex+1)
				} else if s.MatchIndex >= len(s.Params.MatchFTS) {
					grown := make([]*vtab.FTSMatchState, s.MatchIndex+1)
					copy(grown, s.Params.MatchFTS)
					s.Params.MatchFTS = grown
				}
				s.Params.MatchFTS[s.MatchIndex] = st
			}
		}
	}
	return nil
}

func (s *VtabScan) Next(ctx context.Context) (*Row, error) {
	if s.cur == nil {
		return nil, nil
	}
	r, err := s.cur.Next(ctx)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, nil
	}
	width := len(s.Table.Columns) + len(s.Table.HiddenColumns)
	values := make([]format.Value, width, width+1)
	copy(values, r.Values)
	if len(s.Table.HiddenColumns) > 0 {
		if hv, ok := s.cur.(vtab.HiddenValueGetter); ok {
			hidden, err := hv.HiddenValues(ctx)
			if err != nil {
				return nil, err
			}
			for i := 0; i < len(s.Table.HiddenColumns) && i < len(hidden); i++ {
				values[len(s.Table.Columns)+i] = hidden[i]
			}
		} else {
			for i := range s.Table.HiddenColumns {
				values[len(s.Table.Columns)+i] = format.Value{Kind: format.ValueNull}
			}
		}
	}
	if s.IncludeRowID {
		values = append(values, format.Value{Kind: format.ValueInt, Int: r.RowID})
		if s.RowIDAlias >= 0 && s.RowIDAlias < len(s.Table.Columns) {
			values[s.RowIDAlias] = format.Value{Kind: format.ValueInt, Int: r.RowID}
		}
	}
	return &Row{Values: values, RowID: r.RowID}, nil
}

func (s *VtabScan) Close(ctx context.Context) error {
	if s.cur != nil {
		err := s.cur.Close(ctx)
		s.cur = nil
		return err
	}
	return nil
}
