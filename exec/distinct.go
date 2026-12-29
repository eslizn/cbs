// Package exec — SELECT DISTINCT operator.
//
// Distinct wraps a child iterator and suppresses duplicate rows using a
// hash set of encodeKey(Values). It buffers nothing; dedup is streaming
// via the seen map.
package exec

import (
	"context"

	"github.com/eslizn/cbs/engine/format"
	value "github.com/eslizn/cbs/engine/value"
)

// Distinct filters out duplicate child rows.
type Distinct struct {
	Child Iterator

	schema     *Schema
	collations []value.Collation
	seen       map[string]struct{}
}

// NewDistinct creates a streaming dedup wrapper.
func NewDistinct(child Iterator) *Distinct {
	return &Distinct{
		Child:  child,
		schema: child.Schema(),
	}
}

// SetCollations configures per-column collations used when deduplicating rows.
func (d *Distinct) SetCollations(collations []string) {
	if len(collations) == 0 {
		d.collations = nil
		return
	}
	d.collations = make([]value.Collation, len(collations))
	for i, c := range collations {
		d.collations[i] = value.Collation(c)
	}
}

func (d *Distinct) Schema() *Schema { return d.schema }

func (d *Distinct) Open(ctx context.Context) error {
	d.seen = make(map[string]struct{})
	return d.Child.Open(ctx)
}

func (d *Distinct) Next(ctx context.Context) (*Row, error) {
	var keyBuf []format.Value
	for {
		r, err := d.Child.Next(ctx)
		if err != nil {
			return nil, err
		}
		if r == nil {
			return nil, nil
		}
		var k string
		if len(d.collations) == 0 {
			k = encodeKey(r.Values)
		} else {
			if cap(keyBuf) < len(r.Values) {
				keyBuf = make([]format.Value, len(r.Values))
			} else {
				keyBuf = keyBuf[:len(r.Values)]
			}
			for i, v := range r.Values {
				if i < len(d.collations) {
					v = normalizeForCollation(v, d.collations[i])
				}
				keyBuf[i] = v
			}
			k = encodeKey(keyBuf)
		}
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
