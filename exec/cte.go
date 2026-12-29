// Package exec — CTE materialised scan.
//
// CteScan is the runtime for WITH ... AS (SELECT ...).  On the first Open
// call the CTE subquery plan is executed to completion and all rows are
// buffered; subsequent Opens just reset the read cursor.  This is the
// simplest possible semantics (materialise-once) and works for any
// non-recursive CTE that is referenced one or multiple times.
package exec

import (
	"context"
	"errors"

	"github.com/eslizn/cbs/engine/format"
	value "github.com/eslizn/cbs/engine/value"
)

// CteScan wraps a pre-resolved Iterator (the CTE subquery plan) and
// materialises it on first Open.
type CteScan struct {
	Plan Iterator // built by driver's buildPlan for the CTE's *ast.SelectStmt

	rows     []*Row
	pos      int
	primed   bool
	injected bool // rows were injected by a recursive CTE driver
	schema   *Schema
}

// NewCteScan constructs the materialised-scan wrapper.  The Plan must
// already be the compiled plan for the CTE body; the caller is responsible
// for building it via driver.buildPlan().
func NewCteScan(plan Iterator, names []string) *CteScan {
	s := &Schema{Names: append([]string(nil), names...)}
	return &CteScan{Plan: plan, schema: s}
}

func (c *CteScan) Schema() *Schema { return c.schema }

func (c *CteScan) Open(ctx context.Context) error {
	if !c.primed {
		c.rows = nil
		if err := c.Plan.Open(ctx); err != nil {
			return err
		}
		for {
			r, err := c.Plan.Next(ctx)
			if err != nil {
				_ = c.Plan.Close(ctx)
				c.rows = nil
				return err
			}
			if r == nil {
				break
			}
			c.rows = append(c.rows, CloneRow(r))
		}
		if err := c.Plan.Close(ctx); err != nil {
			c.rows = nil
			return err
		}
		c.primed = true
	}
	c.pos = 0
	return nil
}

func (c *CteScan) Next(_ context.Context) (*Row, error) {
	if c.pos >= len(c.rows) {
		return nil, nil
	}
	r := c.rows[c.pos]
	c.pos++
	return r, nil
}

func (c *CteScan) Close(_ context.Context) error {
	if !c.primed {
		return errors.New("exec: CteScan not open")
	}
	if c.injected {
		// Rows are owned by the recursive CTE driver and re-injected
		// every iteration; just rewind so re-Open keeps serving them.
		c.pos = 0
		return nil
	}
	c.rows = nil
	c.primed = false
	return nil
}

// ResetWithRows replaces the buffered rows for recursive CTE iteration.
func (c *CteScan) ResetWithRows(rows []*Row) {
	c.rows = rows
	c.pos = 0
	c.primed = true
	c.injected = true
}

// RecursiveCteScan implements WITH RECURSIVE. Anchor runs once; the
// recursive step repeats until the queue empties (no new rows).
//
// SQLite queue semantics: the previous iteration's rows (the queue) are
// injected into the self-reference inside the recursive term, which runs
// once per iteration. UNION (distinct) recursion additionally skips rows
// already produced anywhere before; UNION ALL recursion keeps duplicates.
// A LIMIT on the recursive term caps the total number of emitted rows.
type RecursiveCteScan struct {
	Anchor    Iterator
	Recursive Iterator // re-opened each iteration

	rows       []*Row
	pos        int
	seq        []*Row // new rows from last iteration
	primed     bool
	anchorOpen bool
	schema     *Schema

	dedup      bool              // UNION (distinct) recursion
	limit      int64             // total row cap when hasLimit is true
	hasLimit   bool              // true when a non-negative LIMIT caps output
	affinities []value.Affinity  // per-column affinities for dedup keys
	collations []value.Collation // per-column collations for dedup keys
	seen       map[string]struct{}
}

// NewRecursiveCteScan creates a recursive CTE scanner. anchor runs once;
// recursive repeats until fixpoint (no new rows). dedup selects UNION
// (distinct) recursion vs UNION ALL queue recursion; limit caps the total
// number of emitted rows when > 0 (use SetLimit to distinguish LIMIT 0
// from unlimited / negative LIMIT).
func NewRecursiveCteScan(anchor, recursive Iterator, names []string, dedup bool, limit int64, affinities []value.Affinity) *RecursiveCteScan {
	return &RecursiveCteScan{
		Anchor:     anchor,
		Recursive:  recursive,
		schema:     &Schema{Names: append([]string(nil), names...)},
		dedup:      dedup,
		limit:      limit,
		hasLimit:   limit > 0,
		affinities: affinities,
	}
}

// SetLimit configures an explicit row cap. A negative limit disables the cap
// (SQLite treats negative LIMIT as unbounded); limit == 0 with hasLimit == true
// produces zero rows.
func (r *RecursiveCteScan) SetLimit(limit int64, hasLimit bool) {
	if !hasLimit || limit < 0 {
		r.hasLimit = false
		r.limit = 0
		return
	}
	r.hasLimit = true
	r.limit = limit
}

// SetCollations configures per-column collations for UNION (distinct) recursion.
func (r *RecursiveCteScan) SetCollations(collations []string) {
	if len(collations) == 0 {
		r.collations = nil
		return
	}
	r.collations = make([]value.Collation, len(collations))
	for i, c := range collations {
		r.collations[i] = value.Collation(c)
	}
}

func (r *RecursiveCteScan) Schema() *Schema { return r.schema }

func (r *RecursiveCteScan) Open(ctx context.Context) error {
	if r.anchorOpen {
		_ = r.Anchor.Close(ctx)
		r.anchorOpen = false
	}
	r.rows = nil
	r.seq = nil
	r.pos = 0
	r.primed = false
	r.seen = nil
	if err := r.Anchor.Open(ctx); err != nil {
		return err
	}
	r.anchorOpen = true
	return nil
}

func (r *RecursiveCteScan) Next(ctx context.Context) (*Row, error) {
	if !r.primed {
		if r.hasLimit && r.limit == 0 {
			err := r.Anchor.Close(ctx)
			r.anchorOpen = false
			r.primed = true
			return nil, err
		}
		if r.dedup {
			r.seen = make(map[string]struct{})
		}
		// Phase 1: collect all anchor rows.
		for {
			row, err := r.Anchor.Next(ctx)
			if err != nil {
				_ = r.Anchor.Close(ctx)
				r.anchorOpen = false
				return nil, err
			}
			if row == nil {
				break
			}
			row = CloneRow(row)
			if r.dedup && !r.recordSeen(row) {
				continue
			}
			r.rows = append(r.rows, row)
			r.seq = append(r.seq, row)
			if r.hasLimit && int64(len(r.rows)) >= r.limit {
				break
			}
		}
		if err := r.Anchor.Close(ctx); err != nil {
			r.anchorOpen = false
			return nil, err
		}
		r.anchorOpen = false

		// Phase 2: iterate the queue to fixpoint.
		for len(r.seq) > 0 && (!r.hasLimit || int64(len(r.rows)) < r.limit) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// Inject the current queue into the self-reference inside the
			// recursive term, then run it once.
			r.injectSeq()
			if err := r.Recursive.Open(ctx); err != nil {
				return nil, err
			}
			var next []*Row
			for {
				row, err := r.Recursive.Next(ctx)
				if err != nil {
					_ = r.Recursive.Close(ctx)
					return nil, err
				}
				if row == nil {
					break
				}
				row = CloneRow(row)
				if r.dedup && !r.recordSeen(row) {
					continue
				}
				next = append(next, row)
				r.rows = append(r.rows, row)
				if r.hasLimit && int64(len(r.rows)) >= r.limit {
					break
				}
			}
			if err := r.Recursive.Close(ctx); err != nil {
				return nil, err
			}
			r.seq = next
		}
		r.primed = true
	}
	if r.pos >= len(r.rows) {
		return nil, nil
	}
	row := r.rows[r.pos]
	r.pos++
	return row, nil
}

// recordSeen adds a row to the dedup set; returns false if the row was
// already present.
func (r *RecursiveCteScan) recordSeen(row *Row) bool {
	k := r.encodeKey(row.Values)
	if _, dup := r.seen[k]; dup {
		return false
	}
	r.seen[k] = struct{}{}
	return true
}

func (r *RecursiveCteScan) encodeKey(vals []format.Value) string {
	if len(r.affinities) == 0 && len(r.collations) == 0 {
		return value.Key(vals)
	}
	coerced := make([]format.Value, len(vals))
	for i, v := range vals {
		if i < len(r.affinities) {
			v = value.ApplyAffinity(v, r.affinities[i])
		}
		if i < len(r.collations) {
			v = normalizeForCollation(v, r.collations[i])
		}
		coerced[i] = v
	}
	return value.Key(coerced)
}

func (r *RecursiveCteScan) injectSeq() {
	// Walk the recursive plan looking for self-reference CteScan nodes and inject seq.
	injectIntoPlan(r.Recursive, r.seq)
}

func injectIntoPlan(it Iterator, rows []*Row) bool {
	if cs, ok := it.(*CteScan); ok {
		if _, isSelf := cs.Plan.(*EmptyIterator); isSelf {
			cs.ResetWithRows(rows)
			return true
		}
		return injectIntoPlan(cs.Plan, rows)
	}
	if fl, ok := it.(*Filter); ok {
		return injectIntoPlan(fl.Child, rows)
	}
	if pr, ok := it.(*Project); ok {
		return injectIntoPlan(pr.Child, rows)
	}
	if so, ok := it.(*Sort); ok {
		return injectIntoPlan(so.Child, rows)
	}
	if rev, ok := it.(*Reverse); ok {
		return injectIntoPlan(rev.Child, rows)
	}
	if ha, ok := it.(*HashAggregate); ok {
		return injectIntoPlan(ha.Child, rows)
	}
	if _, ok := it.(*TableScan); ok {
		return false
	}
	if nl, ok := it.(*NestedLoopJoin); ok {
		l := injectIntoPlan(nl.Left, rows)
		r := injectIntoPlan(nl.Right, rows)
		return l || r
	}
	if hj, ok := it.(*HashJoin); ok {
		l := injectIntoPlan(hj.Left, rows)
		r := injectIntoPlan(hj.Right, rows)
		return l || r
	}
	if mj, ok := it.(*MergeJoin); ok {
		l := injectIntoPlan(mj.Left, rows)
		r := injectIntoPlan(mj.Right, rows)
		return l || r
	}
	if lim, ok := it.(*Limit); ok {
		return injectIntoPlan(lim.Child, rows)
	}
	if d, ok := it.(*Distinct); ok {
		return injectIntoPlan(d.Child, rows)
	}
	if u, ok := it.(*UnionAll); ok {
		l := injectIntoPlan(u.Left, rows)
		r := injectIntoPlan(u.Right, rows)
		return l || r
	}
	if ws, ok := it.(*WindowSort); ok {
		return injectIntoPlan(ws.Child, rows)
	}
	return false
}

// EmptyIterator is a plan that yields no rows; used as the placeholder
// plan of a recursive CTE self-reference (its rows are injected before
// each recursion iteration, so the placeholder never runs).
type EmptyIterator struct{}

func (e *EmptyIterator) Schema() *Schema                    { return &Schema{} }
func (e *EmptyIterator) Open(context.Context) error         { return nil }
func (e *EmptyIterator) Next(context.Context) (*Row, error) { return nil, nil }
func (e *EmptyIterator) Close(context.Context) error        { return nil }

func (r *RecursiveCteScan) Close(ctx context.Context) error {
	var err error
	if r.anchorOpen {
		err = r.Anchor.Close(ctx)
		r.anchorOpen = false
	}
	r.rows = nil
	r.seq = nil
	r.seen = nil
	r.primed = false
	return err
}
