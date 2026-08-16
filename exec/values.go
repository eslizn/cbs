// Package exec — materialised VALUES scan.
//
// ValuesScan serves the rows of a FROM (VALUES ...) clause. The planner
// evaluates the value expressions once at plan time; the scan just replays
// the materialised rows, mirroring CteScan's buffered semantics.
package exec

import "context"

// ValuesScan yields pre-materialised rows from a FROM (VALUES ...) clause.
type ValuesScan struct {
	rows   []*Row
	pos    int
	schema *Schema
}

// NewValuesScan constructs a materialised VALUES scan with the given
// column names (SQLite: column1, column2, ...).
func NewValuesScan(rows []*Row, names []string) *ValuesScan {
	return &ValuesScan{rows: rows, schema: &Schema{Names: append([]string(nil), names...)}}
}

func (v *ValuesScan) Schema() *Schema { return v.schema }

func (v *ValuesScan) Open(context.Context) error {
	v.pos = 0
	return nil
}

func (v *ValuesScan) Next(context.Context) (*Row, error) {
	if v.pos >= len(v.rows) {
		return nil, nil
	}
	r := v.rows[v.pos]
	v.pos++
	return r, nil
}

func (v *ValuesScan) Close(context.Context) error {
	v.pos = 0
	return nil
}
