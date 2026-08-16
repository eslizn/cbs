package exec

import "context"

// Reverse buffers a child and emits its rows in reverse order. It is used for
// SQLite's reverse_unordered_selects connection option, which deliberately
// exposes the opposite scan order for queries without ORDER BY.
type Reverse struct {
	Child Iterator
	rows  []*Row
	pos   int
}

func (r *Reverse) Schema() *Schema { return r.Child.Schema() }

func (r *Reverse) Open(ctx context.Context) error {
	if err := r.Child.Open(ctx); err != nil {
		return err
	}
	r.rows = r.rows[:0]
	for {
		row, err := r.Child.Next(ctx)
		if err != nil {
			return err
		}
		if row == nil {
			break
		}
		r.rows = append(r.rows, CloneRow(row))
	}
	r.pos = len(r.rows) - 1
	return nil
}

func (r *Reverse) Next(context.Context) (*Row, error) {
	if r.pos < 0 {
		return nil, nil
	}
	row := r.rows[r.pos]
	r.pos--
	return row, nil
}

func (r *Reverse) Close(ctx context.Context) error {
	r.rows = nil
	return r.Child.Close(ctx)
}
