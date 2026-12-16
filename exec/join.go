// Package exec — nested-loop JOIN operator.
//
// NestedLoopJoin implements INNER JOIN, LEFT [OUTER] JOIN, and
// FULL [OUTER] JOIN over two child iterators.
//
// INNER / LEFT: Right is re-Opened once per left row. RIGHT JOIN is
// handled at the analyzer/planner layer by swapping the physical source
// order and using LEFT semantics inside this operator.
//
// FULL: Right is materialised once into a buffer (collectedRight), then
// the left side is streamed and every left row is nested over every
// buffered right row.  Unmatched right rows are emitted after the left
// side is exhausted with nullLeft padding.  Because Right is buffered,
// RowBinder (param-bound IndexLookup) is not supported in this mode and
// inner-index optimisation is skipped at plan time.
package exec

import (
	"context"

	"github.com/eslizn/cbs/engine/format"
)

// NestedLoopJoin joins two child iterators.
type NestedLoopJoin struct {
	Left, Right Iterator
	Pred        Eval
	LeftOuter   bool
	FullOuter   bool
	Params      *EvalContext

	schema     *Schema
	curLeft    *Row
	matched    bool
	rightOpen  bool
	rightWidth int
	leftWidth  int
	nullRight  []format.Value
	nullLeft   []format.Value

	// outerPrefix holds the global-row prefix injected by an enclosing
	// NestedLoopJoin via SetOuterRow: the slots [0, len(outerPrefix)) of
	// the full joined row that belong to outer joins. A join whose own
	// row does not start at slot 0 (e.g. the inner join of
	// `a JOIN (b JOIN c ...)`) evaluates its predicate against
	// outerPrefix + left + right so the analyzer's absolute SlotIndexes
	// keep pointing at the right columns.
	outerPrefix []format.Value
	prefixBuf   []format.Value // outerPrefix + current left row

	// FULL OUTER buffered state.
	collectedRight []*Row
	rightMatched   []bool
	leftExhausted  bool
	bufPos         int  // position within collectedRight for current left row
	fullPhase2     bool // emitting unmatched right rows
	nextUnmatched  int  // index into rightMatched during phase-2 scan

	// Reusable row buffer avoids per-row allocation in hot join loops.
	buf []format.Value
}

// emitCopy returns a fresh copy of the join's own output row: j.buf minus
// the leading outerPrefix slots that were injected only so the predicate
// could be evaluated against the global row layout.
func (j *NestedLoopJoin) emitCopy(off int) *Row {
	vals := make([]format.Value, len(j.buf)-off)
	copy(vals, j.buf[off:])
	return &Row{Values: vals}
}

// SetOuterRow implements RowBinder: an enclosing join injects the current
// left-side prefix of the global row so this join can evaluate its
// predicate against the full (global) row layout.
func (j *NestedLoopJoin) SetOuterRow(r *Row) {
	j.outerPrefix = append(j.outerPrefix[:0], r.Values...)
}

// NewNestedLoopJoin composes the two children into a join iterator.
func NewNestedLoopJoin(left, right Iterator, pred Eval, leftOuter, fullOuter bool, params *EvalContext) *NestedLoopJoin {
	lNames := left.Schema().Names
	rNames := right.Schema().Names
	names := make([]string, 0, len(lNames)+len(rNames))
	names = append(names, lNames...)
	names = append(names, rNames...)
	rWidth := len(rNames)
	lWidth := len(lNames)
	nullsR := make([]format.Value, rWidth)
	for i := range nullsR {
		nullsR[i] = format.Value{Kind: format.ValueNull}
	}
	nullsL := make([]format.Value, lWidth)
	for i := range nullsL {
		nullsL[i] = format.Value{Kind: format.ValueNull}
	}
	return &NestedLoopJoin{
		Left: left, Right: right, Pred: pred, LeftOuter: leftOuter, FullOuter: fullOuter, Params: params,
		schema:     &Schema{Names: names},
		rightWidth: rWidth, nullRight: nullsR,
		leftWidth: lWidth, nullLeft: nullsL,
	}
}

func (j *NestedLoopJoin) Schema() *Schema { return j.schema }

// Open opens Left; for FULL also buffers Right once.
func (j *NestedLoopJoin) Open(ctx context.Context) error {
	j.curLeft = nil
	j.matched = false
	j.rightOpen = false
	j.leftExhausted = false
	j.fullPhase2 = false
	j.bufPos = 0
	j.nextUnmatched = 0
	j.collectedRight = nil
	j.rightMatched = nil
	j.buf = j.buf[:0] // reuse last execution's buffer

	if j.FullOuter {
		// Buffer right once so we can track unmatched rows.
		if err := j.Left.Open(ctx); err != nil {
			return err
		}
		if err := j.Right.Open(ctx); err != nil {
			_ = j.Left.Close(ctx)
			return err
		}
		for {
			r, err := j.Right.Next(ctx)
			if err != nil {
				_ = j.Right.Close(ctx)
				_ = j.Left.Close(ctx)
				return err
			}
			if r == nil {
				break
			}
			// Copy values: upstream may reuse buffer on next Next() call.
			j.collectedRight = append(j.collectedRight, CloneRow(r))
		}
		if err := j.Right.Close(ctx); err != nil {
			_ = j.Left.Close(ctx)
			return err
		}
		j.rightMatched = make([]bool, len(j.collectedRight))
		return nil
	}

	return j.Left.Open(ctx)
}

// Next advances the join.
func (j *NestedLoopJoin) Next(ctx context.Context) (*Row, error) {
	if j.FullOuter {
		return j.nextFull(ctx)
	}
	return j.nextStandard(ctx)
}

// nextStandard implements INNER / LEFT JOIN.
func (j *NestedLoopJoin) nextStandard(ctx context.Context) (*Row, error) {
	for {
		if j.curLeft == nil {
			l, err := j.Left.Next(ctx)
			if err != nil {
				return nil, err
			}
			if l == nil {
				return nil, nil
			}
			j.curLeft = l
			j.matched = false
			j.prefixBuf = append(j.prefixBuf[:0], j.outerPrefix...)
			j.prefixBuf = append(j.prefixBuf, l.Values...)
			if rb, ok := j.Right.(RowBinder); ok {
				rb.SetOuterRow(&Row{Values: j.prefixBuf})
			}
			if err := j.Right.Open(ctx); err != nil {
				return nil, err
			}
			j.rightOpen = true
		}

		r, err := j.Right.Next(ctx)
		if err != nil {
			return nil, err
		}
		if r == nil {
			if err := j.Right.Close(ctx); err != nil {
				return nil, err
			}
			j.rightOpen = false
			wasMatched := j.matched
			j.curLeft = nil
			j.matched = false

			if !wasMatched && j.LeftOuter {
				need := len(j.prefixBuf) + j.rightWidth
				if cap(j.buf) < need {
					j.buf = make([]format.Value, 0, need)
				}
				j.buf = j.buf[:0]
				j.buf = append(j.buf, j.prefixBuf...)
				j.buf = append(j.buf, j.nullRight...)
				return j.emitCopy(len(j.outerPrefix)), nil
			}
			continue
		}

		need := len(j.prefixBuf) + len(r.Values)
		if cap(j.buf) < need {
			j.buf = make([]format.Value, 0, need*2) // oversize to avoid frequent regrow
		}
		j.buf = j.buf[:0]
		j.buf = append(j.buf, j.prefixBuf...)
		j.buf = append(j.buf, r.Values...)
		v, err := j.Pred(&Row{Values: j.buf}, j.Params)
		if err != nil {
			return nil, err
		}
		if v.Kind == format.ValueNull || !isTruthy(v) {
			continue
		}
		j.matched = true
		return j.emitCopy(len(j.outerPrefix)), nil
	}
}

// nextFull implements FULL OUTER JOIN.
// Phase 1: stream left, nested over buffered right; track matched right rows.
// Phase 2: after left exhausts, emit unmatched right rows with nullLeft.
func (j *NestedLoopJoin) nextFull(ctx context.Context) (*Row, error) {
	for !j.leftExhausted {
		if j.curLeft == nil {
			l, err := j.Left.Next(ctx)
			if err != nil {
				return nil, err
			}
			if l == nil {
				j.leftExhausted = true
				break
			}
			j.curLeft = l
			j.matched = false
			j.bufPos = 0
			j.prefixBuf = append(j.prefixBuf[:0], j.outerPrefix...)
			j.prefixBuf = append(j.prefixBuf, l.Values...)
		}

		for j.bufPos < len(j.collectedRight) {
			rRow := j.collectedRight[j.bufPos]
			j.bufPos++
			need := len(j.prefixBuf) + len(rRow.Values)
			if cap(j.buf) < need {
				j.buf = make([]format.Value, 0, need)
			}
			j.buf = j.buf[:0]
			j.buf = append(j.buf, j.prefixBuf...)
			j.buf = append(j.buf, rRow.Values...)
			v, err := j.Pred(&Row{Values: j.buf}, j.Params)
			if err != nil {
				return nil, err
			}
			if v.Kind == format.ValueNull || !isTruthy(v) {
				continue
			}
			j.matched = true
			j.rightMatched[j.bufPos-1] = true
			return j.emitCopy(len(j.outerPrefix)), nil
		}

		// Right fully scanned for this left row.
		wasMatched := j.matched
		j.curLeft = nil
		j.matched = false

		if !wasMatched {
			need := len(j.prefixBuf) + j.rightWidth
			if cap(j.buf) < need {
				j.buf = make([]format.Value, 0, need)
			}
			j.buf = j.buf[:0]
			j.buf = append(j.buf, j.prefixBuf...)
			j.buf = append(j.buf, j.nullRight...)
			return j.emitCopy(len(j.outerPrefix)), nil
		}
	}

	// Phase 2: emit unmatched right rows.
	for j.nextUnmatched < len(j.rightMatched) {
		idx := j.nextUnmatched
		j.nextUnmatched++
		if !j.rightMatched[idx] {
			rRow := j.collectedRight[idx]
			need := j.leftWidth + len(rRow.Values)
			if cap(j.buf) < need {
				j.buf = make([]format.Value, 0, need)
			}
			j.buf = j.buf[:0]
			j.buf = append(j.buf, j.nullLeft...)
			j.buf = append(j.buf, rRow.Values...)
			return j.emitCopy(0), nil
		}
	}
	return nil, nil
}

func (j *NestedLoopJoin) Close(ctx context.Context) error {
	var firstErr error
	if j.rightOpen {
		if err := j.Right.Close(ctx); err != nil {
			firstErr = err
		}
		j.rightOpen = false
	}
	if err := j.Left.Close(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	j.collectedRight = nil
	j.rightMatched = nil
	return firstErr
}
