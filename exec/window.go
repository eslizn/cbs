// Package exec — window function operator.
//
// WindowSort implements ROW_NUMBER(), RANK(), DENSE_RANK() over
// (PARTITION BY ... ORDER BY ...). It buffers all child rows, groups
// them by PARTITION BY, sorts each group by ORDER BY, and assigns
// sequential/ranked numbers.
package exec

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/sql/ast"
)

// WindowFuncSpec describes one window function that shares the same OVER
// clause with other functions in the same WindowSort.
type WindowFuncSpec struct {
	Name string
	Args []ast.Expr // LAG/LEAD/NTILE/etc arguments
	Spec *ast.FuncCall
}

// WindowSort buffers all child rows, groups by PARTITION BY, sorts each
// group by ORDER BY, and assigns window function results as trailing
// columns. Multiple window functions that share the same OVER clause are
// computed together; each contributes one trailing column.
type WindowSort struct {
	Child     Iterator
	Over      *ast.OverClause
	Params    *EvalContext
	funcSpecs []WindowFuncSpec // all window functions sharing this OVER

	// Collation per ORDER BY term (parallel to Over.OrderBy).
	// Empty string means BINARY.
	orderCollations []string

	// Pre-compiled Evals for partition and order keys (set once in Open).
	partKeys  []Eval
	orderKeys []SortKey

	// frame is the resolved window frame (nil means whole partition).
	frame *ast.WindowFrame

	rows    []*Row
	idx     int
	loaded  bool
	loadErr error // set if key compilation fails during Open
	schema  *Schema
}

// SetOrderCollations stores the collation per ORDER BY term.
func (w *WindowSort) SetOrderCollations(colls []string) { w.orderCollations = colls }

// NewWindowSort creates a WindowSort operator for one or more window
// functions that share the same OVER clause.
func NewWindowSort(child Iterator, over *ast.OverClause, funcs []WindowFuncSpec, params *EvalContext) *WindowSort {
	baseN := len(child.Schema().Names)
	names := make([]string, baseN+len(funcs))
	copy(names, child.Schema().Names)
	for i := range funcs {
		names[baseN+i] = wfColName(funcs[i].Name)
	}
	return &WindowSort{
		Child:     child,
		Over:      over,
		Params:    params,
		funcSpecs: funcs,
		schema:    &Schema{Names: names},
	}
}

func wfColName(fnName string) string {
	switch fnName {
	case "RANK":
		return "rank"
	case "DENSE_RANK":
		return "dense_rank"
	case "PERCENT_RANK":
		return "percent_rank"
	case "CUME_DIST":
		return "cume_dist"
	case "NTILE":
		return "ntile"
	case "FIRST_VALUE":
		return "first_value"
	case "LAST_VALUE":
		return "last_value"
	case "NTH_VALUE":
		return "nth_value"
	case "LAG", "LEAD":
		return fnName
	default:
		return "rn"
	}
}

func (w *WindowSort) Schema() *Schema { return w.schema }

func (w *WindowSort) Open(ctx context.Context) error {
	w.rows = nil
	w.idx = 0
	w.loaded = false
	w.loadErr = nil
	w.frame = w.Over.Frame

	// Pre-compile partition keys.
	w.partKeys = make([]Eval, len(w.Over.PartitionBy))
	for i, e := range w.Over.PartitionBy {
		ev, err := Compile(e)
		if err != nil {
			w.loadErr = fmt.Errorf("window: compile partition key %d: %w", i, err)
			return w.Child.Open(ctx) // still open child so Close works
		}
		w.partKeys[i] = ev
	}

	// Pre-compile order keys.
	w.orderKeys = w.buildOrderKeys()
	return w.Child.Open(ctx)
}

func (w *WindowSort) Next(ctx context.Context) (*Row, error) {
	if w.loadErr != nil {
		return nil, w.loadErr
	}
	if !w.loaded {
		for {
			r, err := w.Child.Next(ctx)
			if err != nil {
				return nil, err
			}
			if r == nil {
				break
			}
			// Copy values: upstream may reuse buffer on next Next() call.
			w.rows = append(w.rows, CloneRow(r))
		}
		if len(w.Over.PartitionBy) > 0 {
			w.partitionAndSort()
		} else if len(w.Over.OrderBy) > 0 {
			w.sortAll()
		}
		if err := w.assignAll(); err != nil {
			w.loadErr = err
			return nil, err
		}
		w.loaded = true
	}
	if w.idx >= len(w.rows) {
		return nil, nil
	}
	r := w.rows[w.idx]
	out := &Row{Values: r.Values}
	w.idx++
	return out, nil
}

// partitionAndSort groups rows by PARTITION BY, sorts each group by ORDER BY.
func (w *WindowSort) partitionAndSort() {
	// Group by pre-compiled partition key.
	groups := make(map[string][]*Row)
	var groupOrder []string
	for _, r := range w.rows {
		key := encodeValues(w.partKeys, r, w.Params)
		if _, ok := groups[key]; !ok {
			groupOrder = append(groupOrder, key)
		}
		groups[key] = append(groups[key], r)
	}
	// Sort each group individually using pre-compiled order keys.
	var sorted []*Row
	for _, key := range groupOrder {
		sub := groups[key]
		sort.SliceStable(sub, w.bySlice(sub, w.orderKeys))
		sorted = append(sorted, sub...)
	}
	w.rows = sorted
}

// sortAll sorts all rows by OVER(ORDER BY ...) without partitioning.
func (w *WindowSort) sortAll() {
	sort.SliceStable(w.rows, w.bySlice(w.rows, w.orderKeys))
}

// assignAll computes all window function columns (one per funcSpec) and
// appends them to each row.
func (w *WindowSort) assignAll() error {
	// Compute stateful per-partition counters for ROW_NUMBER/RANK/DENSE_RANK
	// functions. These are shared when multiple ranking functions appear in
	// the same WindowSort (they use the same sort order).
	var currentPartition string
	var rn, rank, denseRank int64
	var prevVals []format.Value
	var sameRank int64

	// Pre-determine which ranking functions are present so we compute
	// counters only when needed.
	hasRank := false
	hasDenseRank := false
	hasRowNumber := false
	for _, fs := range w.funcSpecs {
		switch fs.Name {
		case "RANK", "PERCENT_RANK":
			hasRank = true
		case "DENSE_RANK":
			hasDenseRank = true
		case "ROW_NUMBER":
			hasRowNumber = true
		}
	}

	// Precompute per-row partition start and size (needed by
	// PERCENT_RANK / CUME_DIST).
	partStart := make([]int, len(w.rows))
	partSize := make([]int64, len(w.rows))
	{
		prevPart := ""
		segStart := 0
		for i, r := range w.rows {
			part := ""
			if len(w.partKeys) > 0 {
				part = encodeValues(w.partKeys, r, w.Params)
			}
			if part != prevPart {
				for j := segStart; j < i; j++ {
					partStart[j] = segStart
					partSize[j] = int64(i - segStart)
				}
				segStart = i
				prevPart = part
			}
		}
		for j := segStart; j < len(w.rows); j++ {
			partStart[j] = segStart
			partSize[j] = int64(len(w.rows) - segStart)
		}
	}

	for i, r := range w.rows {
		// Update partition state.
		part := ""
		if len(w.partKeys) > 0 {
			part = encodeValues(w.partKeys, r, w.Params)
		}
		if part != currentPartition {
			currentPartition = part
			rn, rank, denseRank = 0, 0, 0
			prevVals = nil
			sameRank = 0
		}
		rn++

		// Update ranking counters if any ranking function is present.
		if hasRank || hasDenseRank {
			currVals := w.orderValues(r)
			tie := valuesEqual(prevVals, currVals)
			sameRank++
			if !tie {
				rank += sameRank
				denseRank++
				sameRank = 0
				prevVals = currVals
			}
		}

		// Compute each window function for this row.
		baseValues := r.Values
		for _, fs := range w.funcSpecs {
			v, err := w.computeFunc(fs, i, baseValues, rn, rank, denseRank, hasRowNumber, partStart[i], partSize[i])
			if err != nil {
				return err
			}
			w.rows[i].Values = append(w.rows[i].Values, v)
		}
	}
	return nil
}

// computeFunc evaluates one window function for a given row.
func (w *WindowSort) computeFunc(fs WindowFuncSpec, rowIdx int, baseValues []format.Value, rn, rank, denseRank int64, hasRN bool, partStart int, partSize int64) (format.Value, error) {
	switch fs.Name {
	case "ROW_NUMBER":
		return format.Value{Kind: format.ValueInt, Int: rn}, nil
	case "RANK":
		return format.Value{Kind: format.ValueInt, Int: rank}, nil
	case "DENSE_RANK":
		return format.Value{Kind: format.ValueInt, Int: denseRank}, nil
	case "PERCENT_RANK":
		// (rank - 1) / (n - 1); SQLite defines 0 for single-row partitions.
		if partSize <= 1 {
			return format.Value{Kind: format.ValueFloat, Float: 0.0}, nil
		}
		return format.Value{Kind: format.ValueFloat, Float: float64(rank-1) / float64(partSize-1)}, nil
	case "CUME_DIST":
		// Rows with a value <= the current row's value, over the
		// partition size. Rows are ordered, so the tie group end is the
		// last row sharing the current order values.
		end := rowIdx
		for end+1 < len(w.rows) {
			nextPart := ""
			if len(w.partKeys) > 0 {
				nextPart = encodeValues(w.partKeys, w.rows[end+1], w.Params)
			}
			curPart := ""
			if len(w.partKeys) > 0 {
				curPart = encodeValues(w.partKeys, w.rows[end], w.Params)
			}
			if nextPart != curPart {
				break
			}
			if !valuesEqual(w.orderValues(w.rows[end]), w.orderValues(w.rows[end+1])) {
				break
			}
			end++
		}
		return format.Value{Kind: format.ValueFloat, Float: float64(end-partStart+1) / float64(partSize)}, nil
	case "LAG":
		return w.computeLagLead(rowIdx, fs.Args, 1, baseValues), nil
	case "LEAD":
		return w.computeLagLead(rowIdx, fs.Args, -1, baseValues), nil
	case "FIRST_VALUE":
		return w.computeFirstLastNth(rowIdx, fs.Args, "first", baseValues), nil
	case "LAST_VALUE":
		return w.computeFirstLastNth(rowIdx, fs.Args, "last", baseValues), nil
	case "NTH_VALUE":
		return w.computeFirstLastNth(rowIdx, fs.Args, "nth", baseValues), nil
	case "NTILE":
		return w.computeNtile(rowIdx, fs.Args, baseValues)
	case "SUM", "AVG", "COUNT", "MIN", "MAX", "TOTAL", "GROUP_CONCAT",
		"JSON_GROUP_ARRAY", "JSON_GROUP_OBJECT", "JSONB_GROUP_ARRAY", "JSONB_GROUP_OBJECT":
		return w.computeAggOverFrame(fs, rowIdx), nil
	default:
		return format.Value{Kind: format.ValueInt, Int: rn}, nil
	}
}

// computeLagLead evaluates LAG/LEAD for a single row.
func (w *WindowSort) computeLagLead(rowIdx int, args []ast.Expr, direction int64, baseValues []format.Value) format.Value {
	if len(args) < 1 {
		return format.Value{Kind: format.ValueNull}
	}
	argEval, err := Compile(args[0])
	if err != nil {
		w.loadErr = fmt.Errorf("window: compile lag/lead arg: %w", err)
		return format.Value{Kind: format.ValueNull}
	}
	// The offset (default 1) and default value are ordinary expressions
	// evaluated against the current row.
	offset := int64(1)
	if len(args) >= 2 {
		offEval, err := Compile(args[1])
		if err != nil {
			w.loadErr = fmt.Errorf("window: compile lag/lead offset: %w", err)
			return format.Value{Kind: format.ValueNull}
		}
		v, err := offEval(w.rows[rowIdx], w.Params)
		if err == nil && v.Kind != format.ValueNull {
			switch v.Kind {
			case format.ValueInt:
				offset = v.Int
			case format.ValueFloat:
				offset = int64(v.Float)
			default:
				offset = 0
			}
		}
	}
	srcIdx := rowIdx - int(offset)*int(direction)
	if srcIdx >= 0 && srcIdx < len(w.rows) {
		v, _ := argEval(w.rows[srcIdx], w.Params)
		return v
	}
	if len(args) >= 3 {
		defEval, err := Compile(args[2])
		if err != nil {
			w.loadErr = fmt.Errorf("window: compile lag/lead default: %w", err)
			return format.Value{Kind: format.ValueNull}
		}
		v, err := defEval(w.rows[rowIdx], w.Params)
		if err == nil {
			return v
		}
	}
	return format.Value{Kind: format.ValueNull}
}

// computeFirstLastNth evaluates FIRST_VALUE, LAST_VALUE, or NTH_VALUE for a
// row using partition boundaries.
func (w *WindowSort) computeFirstLastNth(rowIdx int, args []ast.Expr, mode string, baseValues []format.Value) format.Value {
	if len(args) < 1 {
		return format.Value{Kind: format.ValueNull}
	}
	argEval, err := Compile(args[0])
	if err != nil {
		w.loadErr = fmt.Errorf("window: compile %s_value arg: %w", mode, err)
		return format.Value{Kind: format.ValueNull}
	}
	// Find the frame boundaries (default frame = partition).
	segs := w.frameBounds(rowIdx)
	switch mode {
	case "first":
		if len(segs) == 0 || segs[0].start >= segs[0].end {
			return format.Value{Kind: format.ValueNull}
		}
		v, _ := argEval(w.rows[segs[0].start], w.Params)
		return v
	case "last":
		if len(segs) == 0 || segs[len(segs)-1].start >= segs[len(segs)-1].end {
			return format.Value{Kind: format.ValueNull}
		}
		last := segs[len(segs)-1]
		v, _ := argEval(w.rows[last.end-1], w.Params)
		return v
	case "nth":
		nVal := int64(1)
		if len(args) >= 2 {
			nEval, err := Compile(args[1])
			if err != nil {
				w.loadErr = fmt.Errorf("window: compile nth_value arg: %w", err)
				return format.Value{Kind: format.ValueNull}
			}
			v, err := nEval(w.rows[rowIdx], w.Params)
			if err == nil && v.Kind != format.ValueNull {
				switch v.Kind {
				case format.ValueInt:
					nVal = v.Int
				case format.ValueFloat:
					nVal = int64(v.Float)
				}
			}
		}
		if nVal < 1 {
			w.loadErr = errors.New("second argument to nth_value must be a positive integer")
			return format.Value{Kind: format.ValueNull}
		}
		// The nth row of the frame (after EXCLUDE trimming).
		remaining := nVal
		for _, seg := range segs {
			span := int64(seg.end - seg.start)
			if remaining <= span {
				idx := seg.start + int(remaining) - 1
				v, _ := argEval(w.rows[idx], w.Params)
				return v
			}
			remaining -= span
		}
		return format.Value{Kind: format.ValueNull}
	}
	return format.Value{Kind: format.ValueNull}
}

// computeNtile evaluates NTILE for a single row.
func (w *WindowSort) computeNtile(rowIdx int, args []ast.Expr, baseValues []format.Value) (format.Value, error) {
	if len(args) < 1 {
		return format.Value{Kind: format.ValueNull}, nil
	}
	argEval, err := Compile(args[0])
	if err != nil {
		return format.Value{}, err
	}
	// SQLite reads the parameter from the first row of the partition.
	start, _ := w.partitionBounds(rowIdx)
	nVal, err := argEval(w.rows[start], w.Params)
	if err != nil {
		return format.Value{}, err
	}
	nParam := nVal.Int
	if nVal.Kind == format.ValueFloat {
		nParam = int64(nVal.Float)
	}
	if nParam <= 0 {
		return format.Value{}, errors.New("argument of ntile must be a positive integer")
	}
	count := int64(partSizeOf(w, start))
	pos := int64(rowIdx - start)
	var bucket int64
	nSize := count / nParam
	if nSize == 0 {
		bucket = pos + 1
	} else {
		nLarge := count - nParam*nSize
		iSmall := nLarge * (nSize + 1)
		if pos < iSmall {
			bucket = 1 + pos/(nSize+1)
		} else {
			bucket = 1 + nLarge + (pos-iSmall)/nSize
		}
	}
	return format.Value{Kind: format.ValueInt, Int: bucket}, nil
}

// partSizeOf returns the number of rows in the partition containing row i.
func partSizeOf(w *WindowSort, i int) int {
	start := 0
	for start < i {
		part := ""
		if len(w.partKeys) > 0 {
			part = encodeValues(w.partKeys, w.rows[start], w.Params)
		}
		next := ""
		if len(w.partKeys) > 0 {
			next = encodeValues(w.partKeys, w.rows[start+1], w.Params)
		}
		if part != next {
			break
		}
		start++
	}
	// Find partition end.
	end := i
	for end+1 < len(w.rows) {
		part := ""
		if len(w.partKeys) > 0 {
			part = encodeValues(w.partKeys, w.rows[end], w.Params)
		}
		next := ""
		if len(w.partKeys) > 0 {
			next = encodeValues(w.partKeys, w.rows[end+1], w.Params)
		}
		if part != next {
			break
		}
		end++
	}
	return end - start + 1
}

// partitionBounds returns [start, end] indices for the partition containing
// rowIdx.
// frameSegment is a contiguous row range belonging to a window frame
// after EXCLUDE filtering.
type frameSegment struct {
	start, end int // [start, end)
}

// frameBounds computes the frame row segments for rowIdx. The frame is
// evaluated on the partition-sorted rows: ROWS uses physical offsets,
// RANGE uses the order-value distance (or peer groups for CURRENT ROW),
// GROUPS uses peer-group offsets. EXCLUDE trims the result.
func (w *WindowSort) frameBounds(rowIdx int) []frameSegment {
	ps, pe := w.partitionBounds(rowIdx) // inclusive partition bounds
	frame := w.frame
	if frame == nil {
		return []frameSegment{{start: ps, end: pe + 1}}
	}
	start, end := w.frameStartEnd(rowIdx, ps, pe+1)
	if start < ps {
		start = ps
	}
	if end > pe+1 {
		end = pe + 1
	}
	if start > end {
		start = end
	}
	seg := frameSegment{start: start, end: end}
	switch frame.Exclude {
	case ast.ExcludeNoOthers:
		return []frameSegment{seg}
	case ast.ExcludeCurrentRow:
		if rowIdx >= seg.start && rowIdx < seg.end {
			var out []frameSegment
			if seg.start < rowIdx {
				out = append(out, frameSegment{start: seg.start, end: rowIdx})
			}
			if rowIdx+1 < seg.end {
				out = append(out, frameSegment{start: rowIdx + 1, end: seg.end})
			}
			return out
		}
		return []frameSegment{seg}
	case ast.ExcludeGroup, ast.ExcludeTies:
		gstart, gend := w.peerBounds(rowIdx)
		var out []frameSegment
		if seg.start < gstart {
			out = append(out, frameSegment{start: seg.start, end: gstart})
		}
		if frame.Exclude == ast.ExcludeTies {
			// Keep only the current row from the peer group.
			if rowIdx >= seg.start && rowIdx < seg.end {
				out = append(out, frameSegment{start: rowIdx, end: rowIdx + 1})
			}
		}
		if gend < seg.end {
			out = append(out, frameSegment{start: gend, end: seg.end})
		}
		return out
	}
	return []frameSegment{seg}
}

// frameStartEnd resolves the frame's start and end row indexes (exclusive
// end) for rowIdx within partition [ps, pe).
func (w *WindowSort) frameStartEnd(rowIdx, ps, pe int) (int, int) {
	frame := w.frame
	start := w.resolveBound(frame.Start, rowIdx, ps, pe, true)
	end := w.resolveBound(frame.End, rowIdx, ps, pe, false)
	return start, end
}

func (w *WindowSort) resolveBound(b ast.FrameBound, rowIdx, ps, pe int, isStart bool) int {
	switch b.Kind {
	case ast.BoundUnboundedPreceding:
		return ps
	case ast.BoundUnboundedFollowing:
		return pe
	case ast.BoundCurrentRow:
		switch w.frame.Mode {
		case ast.FrameRows:
			if isStart {
				return rowIdx
			}
			return rowIdx + 1
		case ast.FrameRange, ast.FrameGroups:
			if isStart {
				gstart, _ := w.peerBounds(rowIdx)
				return gstart
			}
			_, gend := w.peerBounds(rowIdx)
			return gend
		}
	case ast.BoundNPreceding, ast.BoundNFollowing:
		n := int64(1)
		if b.N != nil {
			ev, err := Compile(b.N)
			if err == nil {
				if v, err := ev(nil, w.Params); err == nil && v.Kind == format.ValueInt {
					n = v.Int
				}
			}
		}
		if n < 0 {
			n = 0
		}
		switch w.frame.Mode {
		case ast.FrameRows:
			if b.Kind == ast.BoundNPreceding {
				return rowIdx - int(n)
			}
			return rowIdx + int(n) + 1
		case ast.FrameGroups:
			gstart, gend := w.peerBounds(rowIdx)
			if b.Kind == ast.BoundNPreceding {
				// Walk back n peer groups from the current group.
				target := gstart
				group := gstart
				for i := int64(0); i < n && group > ps; i++ {
					group = w.groupStartBefore(group)
					target = group
				}
				return target
			}
			target := gend
			group := gend
			for i := int64(0); i < n && group < pe; i++ {
				group = w.groupEndAfter(group)
				target = group
			}
			return target
		case ast.FrameRange:
			if len(w.Over.OrderBy) != 1 {
				// SQLite requires exactly one ORDER BY column for RANGE
				// offsets; fall back to the peer group.
				gstart, gend := w.peerBounds(rowIdx)
				if isStart {
					return gstart
				}
				return gend
			}
			return w.rangeOffsetBound(rowIdx, ps, pe, b, isStart, n)
		}
	}
	return ps
}

// groupStartBefore returns the start of the peer group immediately before
// group containing row `from` (which must be a group start).
func (w *WindowSort) groupStartBefore(group int) int {
	if group <= 0 {
		return 0
	}
	prev := group - 1
	gstart, _ := w.peerBounds(prev)
	return gstart
}

// groupEndAfter returns the end of the peer group immediately after the
// group ending at `from` (which must be a group end, exclusive).
func (w *WindowSort) groupEndAfter(gend int) int {
	if gend >= len(w.rows) {
		return gend
	}
	_, ge := w.peerBounds(gend)
	return ge
}

// rangeOffsetBound finds the RANGE offset boundary for rowIdx: the first
// row whose single order value is >= current-N (start) or the first row
// whose value is > current+N (end).
func (w *WindowSort) rangeOffsetBound(rowIdx, ps, pe int, b ast.FrameBound, isStart bool, n int64) int {
	cur := w.orderValues(w.rows[rowIdx])[0]
	if b.Kind == ast.BoundNFollowing {
		cur = w.orderValues(w.rows[rowIdx])[0]
	}
	// Use numeric comparison of the order value against the offset
	// window [cur-N, cur+N].
	curF := numericOf(cur)
	lo := curF - float64(n)
	hi := curF + float64(n)
	if b.Kind == ast.BoundNFollowing {
		lo = curF - float64(n)
		hi = curF + float64(n)
	}
	if isStart {
		// First row with value >= lo.
		for i := ps; i < pe; i++ {
			if numericOf(w.orderValues(w.rows[i])[0]) >= lo {
				return i
			}
		}
		return pe
	}
	// First row with value > hi.
	for i := ps; i < pe; i++ {
		if numericOf(w.orderValues(w.rows[i])[0]) > hi {
			return i
		}
	}
	return pe
}

func numericOf(v format.Value) float64 {
	switch v.Kind {
	case format.ValueInt:
		return float64(v.Int)
	case format.ValueFloat:
		return v.Float
	}
	return 0
}

// peerBounds returns the [start, end) range of rows sharing the current
// row's order values within its partition.
func (w *WindowSort) peerBounds(rowIdx int) (int, int) {
	ps, pe := w.partitionBounds(rowIdx)
	cur := w.orderValues(w.rows[rowIdx])
	start := rowIdx
	for start > ps && valuesEqual(w.orderValues(w.rows[start-1]), cur) {
		start--
	}
	end := rowIdx + 1
	for end <= pe && valuesEqual(w.orderValues(w.rows[end]), cur) {
		end++
	}
	return start, end
}

// computeAggOverFrame folds an aggregate window function over the frame.
func (w *WindowSort) computeAggOverFrame(fs WindowFuncSpec, rowIdx int) format.Value {
	segments := w.frameBounds(rowIdx)
	argEval := Eval(func(*Row, *EvalContext) (format.Value, error) {
		return format.Value{Kind: format.ValueInt, Int: 1}, nil
	})
	star := false
	if len(fs.Spec.Args) > 0 {
		ev, err := Compile(fs.Spec.Args[0])
		if err == nil {
			argEval = ev
		}
	} else if fs.Spec.Star {
		star = true
	}
	name := fs.Spec.Name
	var count int64
	var sumI int64
	var sumF float64
	var jsonItems []format.Value
	var jsonLabels []format.Value
	var jsonVals []format.Value
	useF := false
	hasNum := false
	first := true
	var minV, maxV format.Value
	var sb strings.Builder
	sep := ","
	if len(fs.Spec.Args) >= 2 {
		if sev, err := Compile(fs.Spec.Args[1]); err == nil {
			if sv, err := sev(w.rows[rowIdx], w.Params); err == nil && (sv.Kind == format.ValueText || sv.Kind == format.ValueBlob) {
				sep = string(sv.Bytes)
			}
		}
	}
	for _, seg := range segments {
		for i := seg.start; i < seg.end; i++ {
			if fs.Spec.Filter != nil {
				fe, err := Compile(fs.Spec.Filter)
				if err != nil {
					continue
				}
				fv, err := fe(w.rows[i], w.Params)
				if err != nil || fv.Kind == format.ValueNull || !isTruthy(fv) {
					continue
				}
			}
			var v format.Value
			var err error
			if star {
				v = format.Value{Kind: format.ValueInt, Int: 1}
			} else {
				v, err = argEval(w.rows[i], w.Params)
				if err != nil {
					continue
				}
			}
			switch name {
			case "COUNT":
				if star || v.Kind != format.ValueNull {
					count++
				}
			case "SUM", "TOTAL", "AVG":
				if v.Kind == format.ValueNull {
					continue
				}
				hasNum = true
				switch v.Kind {
				case format.ValueInt:
					if useF {
						sumF += float64(v.Int)
					} else {
						sumI += v.Int
					}
				case format.ValueFloat:
					if !useF {
						sumF = float64(sumI)
						useF = true
					}
					sumF += v.Float
				default:
					if !useF {
						sumF = float64(sumI)
						useF = true
					}
				}
				if name == "AVG" {
					count++
				}
			case "MIN", "MAX":
				if v.Kind == format.ValueNull {
					continue
				}
				if first {
					minV, maxV = v, v
					first = false
				} else {
					if name == "MIN" {
						if compareValues(v, minV) < 0 {
							minV = v
						}
					} else if compareValues(v, maxV) > 0 {
						maxV = v
					}
				}
			case "GROUP_CONCAT":
				if v.Kind != format.ValueNull {
					if !first {
						sb.WriteString(sep)
					}
					sb.WriteString(valueToText(v))
					first = false
				}
			case "JSON_GROUP_ARRAY", "JSONB_GROUP_ARRAY":
				jsonItems = append(jsonItems, v)
			case "JSON_GROUP_OBJECT", "JSONB_GROUP_OBJECT":
				if v.Kind != format.ValueNull {
					jsonLabels = append(jsonLabels, v)
					if len(fs.Spec.Args) >= 2 {
						if ev2, err := Compile(fs.Spec.Args[1]); err == nil {
							if v2, err := ev2(w.rows[i], w.Params); err == nil {
								jsonVals = append(jsonVals, v2)
							}
						}
					}
				}
			}
		}
	}
	switch name {
	case "JSON_GROUP_ARRAY":
		if jsonItems == nil {
			return format.Value{Kind: format.ValueNull}
		}
		var jb strings.Builder
		jb.WriteByte('[')
		for i, item := range jsonItems {
			if i > 0 {
				jb.WriteByte(',')
			}
			if err := jsonAppendSQLValue(&jb, item); err != nil {
				return format.Value{Kind: format.ValueNull}
			}
		}
		jb.WriteByte(']')
		return jsonGroupResult(jb.String(), name == "JSONB_GROUP_ARRAY")
	case "JSON_GROUP_OBJECT":
		if jsonLabels == nil {
			return format.Value{Kind: format.ValueNull}
		}
		var jb strings.Builder
		jb.WriteByte('{')
		for i, label := range jsonLabels {
			if i > 0 {
				jb.WriteByte(',')
			}
			lt, err := sqliteValueToText(label)
			if err != nil {
				return format.Value{Kind: format.ValueNull}
			}
			jb.WriteString(quoteJSONString([]byte(lt)))
			jb.WriteByte(':')
			if err := jsonAppendSQLValue(&jb, jsonVals[i]); err != nil {
				return format.Value{Kind: format.ValueNull}
			}
		}
		jb.WriteByte('}')
		return jsonGroupResult(jb.String(), name == "JSONB_GROUP_OBJECT")
	case "COUNT":
		return format.Value{Kind: format.ValueInt, Int: count}
	case "SUM":
		if !hasNum {
			return format.Value{Kind: format.ValueNull}
		}
		if useF {
			return format.Value{Kind: format.ValueFloat, Float: sumF}
		}
		return format.Value{Kind: format.ValueInt, Int: sumI}
	case "TOTAL":
		if !hasNum {
			return format.Value{Kind: format.ValueFloat, Float: 0.0}
		}
		if useF {
			return format.Value{Kind: format.ValueFloat, Float: sumF}
		}
		return format.Value{Kind: format.ValueFloat, Float: float64(sumI)}
	case "AVG":
		if !hasNum || count == 0 {
			return format.Value{Kind: format.ValueNull}
		}
		total := sumF
		if !useF {
			total = float64(sumI)
		}
		return format.Value{Kind: format.ValueFloat, Float: total / float64(count)}
	case "MIN":
		if first {
			return format.Value{Kind: format.ValueNull}
		}
		return minV
	case "MAX":
		if first {
			return format.Value{Kind: format.ValueNull}
		}
		return maxV
	case "GROUP_CONCAT":
		if first {
			return format.Value{Kind: format.ValueNull}
		}
		return format.Value{Kind: format.ValueText, Bytes: []byte(sb.String())}
	}
	return format.Value{Kind: format.ValueNull}
}

func (w *WindowSort) partitionBounds(rowIdx int) (start, end int) {
	start = 0
	end = len(w.rows) - 1
	if len(w.partKeys) == 0 {
		return
	}
	targetPart := encodeValues(w.partKeys, w.rows[rowIdx], w.Params)
	// Find start.
	for i := rowIdx; i >= 0; i-- {
		if encodeValues(w.partKeys, w.rows[i], w.Params) != targetPart {
			start = i + 1
			break
		}
		if i == 0 {
			start = 0
		}
	}
	// Find end.
	for i := rowIdx; i < len(w.rows); i++ {
		if encodeValues(w.partKeys, w.rows[i], w.Params) != targetPart {
			end = i - 1
			break
		}
	}
	return
}

func (w *WindowSort) orderValues(r *Row) []format.Value {
	vals := make([]format.Value, len(w.orderKeys))
	for i, k := range w.orderKeys {
		if k.Eval != nil {
			v, _ := k.Eval(r, w.Params)
			vals[i] = v
		}
	}
	return vals
}

func valuesEqual(a, b []format.Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if compareValues(a[i], b[i]) != 0 {
			return false
		}
	}
	return true
}

func encodeValues(keys []Eval, r *Row, params *EvalContext) string {
	var parts []string
	for _, k := range keys {
		v, _ := k(r, params)
		parts = append(parts, encodeKey([]format.Value{v}))
	}
	return strings.Join(parts, "\x1e")
}

func (w *WindowSort) buildOrderKeys() []SortKey {
	keys := make([]SortKey, len(w.Over.OrderBy))
	for i, ot := range w.Over.OrderBy {
		ev, err := Compile(ot.Expr)
		if err != nil {
			if w.loadErr == nil {
				w.loadErr = fmt.Errorf("window: compile order key %d: %w", i, err)
			}
			keys[i] = SortKey{Eval: nil, Desc: ot.Desc}
			continue
		}
		coll := ""
		if i < len(w.orderCollations) {
			coll = w.orderCollations[i]
		}
		keys[i] = SortKey{Eval: ev, Desc: ot.Desc, Collation: coll}
	}
	return keys
}

// bySlice returns a comparator over the given row slice (the slice being
// sorted: sort.SliceStable passes indices into it, so evaluating the keys
// against w.rows would read stale rows after swaps).
func (w *WindowSort) bySlice(rows []*Row, keys []SortKey) func(i, j int) bool {
	return func(i, j int) bool {
		for _, k := range keys {
			if k.Eval == nil {
				continue
			}
			lv, _ := k.Eval(rows[i], w.Params)
			rv, _ := k.Eval(rows[j], w.Params)
			c := compareValuesWithCollation(lv, rv, k.Collation)
			if c == 0 {
				continue
			}
			if k.Desc {
				return c > 0
			}
			return c < 0
		}
		return false
	}
}

// Close releases buffered rows and closes the child iterator.
func (w *WindowSort) Close(ctx context.Context) error {
	w.rows = nil
	return w.Child.Close(ctx)
}
