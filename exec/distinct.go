// Package exec — SELECT DISTINCT operator.
//
// Distinct wraps a child iterator and suppresses duplicate rows using a
// hash set of encodeKey(Values). It buffers nothing; dedup is streaming
// via the seen map.
package exec

import (
	"context"
)

// Distinct filters out duplicate child rows.
type Distinct struct {
	Child Iterator

	schema *Schema
	seen   map[string]struct{}
}

// NewDistinct creates a streaming dedup wrapper.
func NewDistinct(child Iterator) *Distinct {
	return &Distinct{
		Child:  child,
		schema: child.Schema(),
	}
}

func (d *Distinct) Schema() *Schema { return d.schema }

func (d *Distinct) Open(ctx context.Context) error {
	d.seen = make(map[string]struct{})
	return d.Child.Open(ctx)
}

func (d *Distinct) Next(ctx context.Context) (*Row, error) {
	for {
		r, err := d.Child.Next(ctx)
		if err != nil {
			return nil, err
		}
		if r == nil {
			return nil, nil
		}
		k := encodeKey(r.Values)
		if _, dup := d.seen[k]; dup {
			continue
		}
		d.seen[k] = struct{}{}
		return r, nil
	}
}

func (d *Distinct) Close(ctx context.Context) error {
	d.seen = nil
	return d.Child.Close(ctx)
}
