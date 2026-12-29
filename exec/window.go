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
	"github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/sql/ast"
)

// WindowFuncSpec describes one window function that shares the same OVER
// clause with other functions in the same WindowSort.
type WindowFuncSpec struct {
	Name string
	Args []ast.Expr // LAG/LEAD/NTILE/etc arguments
	Spec *ast.FuncCall
}

// compiledWindowFunc holds pre-compiled expressions for one WindowFuncSpec
// so per-row evaluation performs zero AST compilation.
type compiledWindowFunc struct {
	spec       WindowFuncSpec
	args       []Eval
	aggArg1    Eval
	aggArg2    Eval
	filterEval Eval
	star       bool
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

	// Collation per PARTITION BY / ORDER BY term. Empty string means BINARY.
	partCollations  []string
	orderCollations []string

	// Pre-compiled Evals for partition/order keys, function args, and frame
	// offset bounds (set once in Open).
	partKeys        []Eval
	orderKeys       []SortKey
	compiledFuncs   []compiledWindowFunc
	frameStartNEval Eval
	frameEndNEval   Eval

	// Cached per-row partition start and size populated by assignAll.
	partStart []int
	partSize  []int64

	// frame is the resolved window frame (nil means whole partition).
	frame *ast.WindowFrame

	rows    []*Row
	idx     int
	loaded  bool
	loadErr error // set if key compilation fails during Open
	schema  *Schema
}

// SetPartitionCollations stores the collation per PARTITION BY term.
func (w *WindowSort) SetPartitionCollations(colls []string) { w.partCollations = colls }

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
	w.partStart = nil
	w.partSize = nil
	w.frame = w.Over.Frame
	w.frameStartNEval = nil
	w.frameEndNEval = nil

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

	// Pre-compile frame offset bounds (N PRECEDING / N FOLLOWING).
	if w.frame != nil {
		if w.frame.Start.N != nil {
			if ev, err := Compile(w.frame.Start.N); err == nil {
				w.frameStartNEval = ev
			}
		}
		if w.frame.End.N != nil {
			if ev, err := Compile(w.frame.End.N); err == nil {
				w.frameEndNEval = ev
			}
		}
	}

	// Pre-compile window function argument and filter expressions.
	w.compiledFuncs = make([]compiledWindowFunc, len(w.funcSpecs))
	for i, fs := range w.funcSpecs {
		cf, err := compileWindowFunc(fs)
		if err != nil && w.loadErr == nil {
			w.loadErr = err
		}
		w.compiledFuncs[i] = cf
	}
	return w.Child.Open(ctx)
}

func compileWindowFunc(fs WindowFuncSpec) (compiledWindowFunc, error) {
	cf := compiledWindowFunc{spec: fs}
	if len(fs.Args) > 0 {
		cf.args = make([]Eval, len(fs.Args))
		for i, a := range fs.Args {
			ev, err := Compile(a)
			if err != nil {
				return cf, fmt.Errorf("window: compile %s arg %d: %w", strings.ToLower(fs.Name), i, err)
			}
			cf.args[i] = ev
		}
	}
	if fs.Spec != nil {
		if len(fs.Spec.Args) > 0 {
			ev, err := Compile(fs.Spec.Args[0])
			if err != nil {
				return cf, err
			}
			cf.aggArg1 = ev
		} else if fs.Spec.Star {
			cf.star = true
		} else {
			cf.aggArg1 = func(*Row, *EvalContext) (format.Value, error) {
				return format.Value{Kind: format.ValueInt, Int: 1}, nil
			}
		}
		if len(fs.Spec.Args) >= 2 {
			ev2, err := Compile(fs.Spec.Args[1])
			if err != nil {
				return cf, err
			}
			cf.aggArg2 = ev2
		}
		if fs.Spec.Filter != nil {
			fe, err := Compile(fs.Spec.Filter)
			if err != nil {
				return cf, err
			}
			cf.filterEval = fe
		}
	}
	return cf, nil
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
		key := encodeValuesCollated(w.partKeys, w.partCollations, r, w.Params)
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
	hasPartition := false
	var rn, rank, denseRank int64
	var prevVals []format.Value
	hasPrev := false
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
	// PERCENT_RANK / CUME_DIST / NTILE / LAG / LEAD / partitionBounds).
	partStart := make([]int, len(w.rows))
	partSize := make([]int64, len(w.rows))
	{
		prevPart := ""
		segStart := 0
		for i, r := range w.rows {
			part := ""
			if len(w.partKeys) > 0 {
				part = encodeValuesCollated(w.partKeys, w.partCollations, r, w.Params)
			}
			if i > 0 && part != prevPart {
				for j := segStart; j < i; j++ {
					partStart[j] = segStart
					partSize[j] = int64(i - segStart)
				}
				segStart = i
			}
			prevPart = part
		}
		for j := segStart; j < len(w.rows); j++ {
			partStart[j] = segStart
			partSize[j] = int64(len(w.rows) - segStart)
		}
	}
	w.partStart = partStart
	w.partSize = partSize

	for i, r := range w.rows {
		// Update partition state.
		part := ""
		if len(w.partKeys) > 0 {
			part = encodeValuesCollated(w.partKeys, w.partCollations, r, w.Params)
		}
		if !hasPartition || part != currentPartition {
			currentPartition = part
			hasPartition = true
			rn, rank, denseRank = 0, 0, 0
			prevVals = nil
			hasPrev = false
			sameRank = 0
		}
		rn++

		// Update ranking counters if any ranking function is present.
		if hasRank || hasDenseRank {
			currVals := w.orderValues(r)
			if !hasPrev {
				rank = 1
				denseRank = 1
				sameRank = 1
				prevVals = currVals
				hasPrev = true
			} else if w.orderValuesEqual(prevVals, currVals) {
				sameRank++
			} else {
				rank += sameRank
				denseRank++
				sameRank = 1
				prevVals = currVals
			}
		}

		// Compute each window function for this row.
		baseValues := r.Values
		for fi := range w.compiledFuncs {
			v, err := w.computeFunc(&w.compiledFuncs[fi], i, baseValues, rn, rank, denseRank, hasRowNumber, partStart[i], partSize[i])
			if err != nil {
				return err
			}
			w.rows[i].Values = append(w.rows[i].Values, v)
		}
	}
	return nil
}

// computeFunc evaluates one window function for a given row.
func (w *WindowSort) computeFunc(cf *compiledWindowFunc, rowIdx int, baseValues []format.Value, rn, rank, denseRank int64, hasRN bool, partStart int, partSize int64) (format.Value, error) {
	switch cf.spec.Name {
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
		partEnd := partStart + int(partSize)
		end := rowIdx
		for end+1 < partEnd {
			if !w.orderValuesEqual(w.orderValues(w.rows[end]), w.orderValues(w.rows[end+1])) {
				break
			}
			end++
		}
		return format.Value{Kind: format.ValueFloat, Float: float64(end-partStart+1) / float64(partSize)}, nil
	case "LAG":
		return w.computeLagLead(rowIdx, cf.args, 1, partStart, partStart+int(partSize))
	case "LEAD":
		return w.computeLagLead(rowIdx, cf.args, -1, partStart, partStart+int(partSize))
	case "FIRST_VALUE":
		return w.computeFirstLastNth(rowIdx, cf.args, "first")
	case "LAST_VALUE":
		return w.computeFirstLastNth(rowIdx, cf.args, "last")
	case "NTH_VALUE":
		return w.computeFirstLastNth(rowIdx, cf.args, "nth")
	case "NTILE":
		return w.computeNtile(rowIdx, cf.args, partStart, partSize)
	case "SUM", "AVG", "COUNT", "MIN", "MAX", "TOTAL", "GROUP_CONCAT", "STRING_AGG",
		"JSON_GROUP_ARRAY", "JSON_GROUP_OBJECT", "JSONB_GROUP_ARRAY", "JSONB_GROUP_OBJECT":
		return w.computeAggOverFrame(cf, rowIdx)
	default:
		return format.Value{Kind: format.ValueInt, Int: rn}, nil
	}
}

// computeLagLead evaluates LAG/LEAD for a single row within [partStart, partEnd).
func (w *WindowSort) computeLagLead(rowIdx int, args []Eval, direction int64, partStart, partEnd int) (format.Value, error) {
	if len(args) < 1 {
		return format.Value{Kind: format.ValueNull}, nil
	}
	argEval := args[0]
	// The offset (default 1) and default value are ordinary expressions
	// evaluated against the current row.
	offset := int64(1)
	offsetNull := false
	if len(args) >= 2 {
		v, err := args[1](w.rows[rowIdx], w.Params)
		if err != nil {
			return format.Value{}, err
		}
		if v.Kind == format.ValueNull {
			offsetNull = true
		} else {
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
	if !offsetNull {
		// Guard against int64/int overflow when computing rowIdx - offset*direction.
		maxSpan := int64(partEnd - partStart)
		if offset >= -maxSpan && offset <= maxSpan {
			src := int64(rowIdx) - offset*direction
			if src >= int64(partStart) && src < int64(partEnd) {
				v, err := argEval(w.rows[int(src)], w.Params)
				if err != nil {
					return format.Value{}, err
				}
				return v, nil
			}
		}
	}
	if len(args) >= 3 {
		v, err := args[2](w.rows[rowIdx], w.Params)
		if err != nil {
			return format.Value{}, err
		}
		return v, nil
	}
	return format.Value{Kind: format.ValueNull}, nil
}

// computeFirstLastNth evaluates FIRST_VALUE, LAST_VALUE, or NTH_VALUE for a
// row using frame boundaries.
func (w *WindowSort) computeFirstLastNth(rowIdx int, args []Eval, mode string) (format.Value, error) {
	if len(args) < 1 {
		return format.Value{Kind: format.ValueNull}, nil
	}
	argEval := args[0]
	// Find the frame boundaries (default frame = partition).
	segs := w.frameBounds(rowIdx)
	switch mode {
	case "first":
		if len(segs) == 0 || segs[0].start >= segs[0].end {
			return format.Value{Kind: format.ValueNull}, nil
		}
		v, err := argEval(w.rows[segs[0].start], w.Params)
		if err != nil {
			return format.Value{}, err
		}
		return v, nil
	case "last":
		if len(segs) == 0 || segs[len(segs)-1].start >= segs[len(segs)-1].end {
			return format.Value{Kind: format.ValueNull}, nil
		}
		last := segs[len(segs)-1]
		v, err := argEval(w.rows[last.end-1], w.Params)
		if err != nil {
			return format.Value{}, err
		}
		return v, nil
	default: // "nth"
		nVal := int64(1)
		if len(args) >= 2 {
			v, err := args[1](w.rows[rowIdx], w.Params)
			if err != nil {
				return format.Value{}, err
			}
			if v.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			switch v.Kind {
			case format.ValueInt:
				nVal = v.Int
			case format.ValueFloat:
				nVal = int64(v.Float)
			default:
				nVal = 0
			}
		}
		if nVal < 1 {
			return format.Value{}, errors.New("second argument to nth_value must be a positive integer")
		}
		// The nth row of the frame (after EXCLUDE trimming).
		remaining := nVal
		for _, seg := range segs {
			span := int64(seg.end - seg.start)
			if remaining <= span {
				idx := seg.start + int(remaining) - 1
				v, err := argEval(w.rows[idx], w.Params)
				if err != nil {
					return format.Value{}, err
				}
				return v, nil
			}
			remaining -= span
		}
		return format.Value{Kind: format.ValueNull}, nil
	}
}

// computeNtile evaluates NTILE for a single row.
func (w *WindowSort) computeNtile(rowIdx int, args []Eval, partStart int, partSize int64) (format.Value, error) {
	if len(args) < 1 {
		return format.Value{Kind: format.ValueNull}, nil
	}
	// SQLite reads the parameter from the first row of the partition.
	nVal, err := args[0](w.rows[partStart], w.Params)
	if err != nil {
		return format.Value{}, err
	}
	var nParam int64
	switch nVal.Kind {
	case format.ValueInt:
		nParam = nVal.Int
	case format.ValueFloat:
		nParam = int64(nVal.Float)
	default:
		return format.Value{}, errors.New("argument of ntile must be a positive integer")
	}
	if nParam <= 0 {
		return format.Value{}, errors.New("argument of ntile must be a positive integer")
	}
	count := partSize
	pos := int64(rowIdx - partStart)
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
		nFloat := float64(1)
		nEval := w.frameEndNEval
		if isStart {
			nEval = w.frameStartNEval
		}
		if nEval != nil {
			if v, err := nEval(nil, w.Params); err == nil {
				switch v.Kind {
				case format.ValueInt:
					n = v.Int
					nFloat = float64(v.Int)
				case format.ValueFloat:
					n = int64(v.Float)
					nFloat = v.Float
				}
			}
		}
		if n < 0 {
			n = 0
		}
		if nFloat < 0 {
			nFloat = 0
		}
		switch w.frame.Mode {
		case ast.FrameRows:
			if b.Kind == ast.BoundNPreceding {
				if isStart {
					return rowIdx - int(n)
				}
				return rowIdx - int(n) + 1
			}
			if isStart {
				return rowIdx + int(n)
			}
			return rowIdx + int(n) + 1
		case ast.FrameGroups:
			gstart, gend := w.peerBounds(rowIdx)
			if b.Kind == ast.BoundNPreceding {
				if isStart {
					target := gstart
					for i := int64(0); i < n && target > ps; i++ {
						target = w.groupStartBefore(target)
					}
					return target
				}
				// End of the peer group n groups before current group (exclusive).
				groupStart := gstart
				groupEnd := gend
				for i := int64(0); i < n; i++ {
					if groupStart <= ps {
						return ps
					}
					groupEnd = groupStart
					groupStart = w.groupStartBefore(groupStart)
				}
				return groupEnd
			}
			if isStart {
				// Start of the peer group n groups after current group.
				groupStart := gstart
				groupEnd := gend
				for i := int64(0); i < n; i++ {
					if groupEnd >= pe {
						return pe
					}
					groupStart = groupEnd
					groupEnd = w.groupEndAfter(groupEnd)
				}
				return groupStart
			}
			target := gend
			for i := int64(0); i < n && target < pe; i++ {
				target = w.groupEndAfter(target)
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
			return w.rangeOffsetBound(rowIdx, ps, pe, b, isStart, nFloat)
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

// rangeOffsetBound finds the RANGE offset boundary for rowIdx within [ps, pe)
// respecting both PRECEDING/FOLLOWING and ASC/DESC order.
func (w *WindowSort) rangeOffsetBound(rowIdx, ps, pe int, b ast.FrameBound, isStart bool, offset float64) int {
	cur := w.orderValues(w.rows[rowIdx])[0]
	if cur.Kind != format.ValueInt && cur.Kind != format.ValueFloat {
		// Non-numeric / NULL order value: RANGE offset matches only its peer group.
		gstart, gend := w.peerBounds(rowIdx)
		if isStart {
			return gstart
		}
		return gend
	}
	curF := numericOf(cur)
	desc := len(w.orderKeys) > 0 && w.orderKeys[0].Desc
	var threshold float64
	if !desc {
		if b.Kind == ast.BoundNPreceding {
			threshold = curF - offset
		} else {
			threshold = curF + offset
		}
		for i := ps; i < pe; i++ {
			v := w.orderValues(w.rows[i])[0]
			if v.Kind == format.ValueNull {
				continue // sorts before numbers in ASC
			}
			if v.Kind != format.ValueInt && v.Kind != format.ValueFloat {
				return i // TEXT/BLOB sorts after numbers in ASC
			}
			vf := numericOf(v)
			if isStart {
				if vf >= threshold {
					return i
				}
			} else if vf > threshold {
				return i
			}
		}
		return pe
	}
	// DESC: values decrease left-to-right; PRECEDING is +offset, FOLLOWING is -offset.
	if b.Kind == ast.BoundNPreceding {
		threshold = curF + offset
	} else {
		threshold = curF - offset
	}
	for i := ps; i < pe; i++ {
		v := w.orderValues(w.rows[i])[0]
		if v.Kind == format.ValueNull {
			return i // sorts after numbers in DESC
		}
		if v.Kind != format.ValueInt && v.Kind != format.ValueFloat {
			continue // TEXT/BLOB sorts before numbers in DESC
		}
		vf := numericOf(v)
		if isStart {
			if vf <= threshold {
				return i
			}
		} else if vf < threshold {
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
	for start > ps && w.orderValuesEqual(w.orderValues(w.rows[start-1]), cur) {
		start--
	}
	end := rowIdx + 1
	for end <= pe && w.orderValuesEqual(w.orderValues(w.rows[end]), cur) {
		end++
	}
	return start, end
}

// computeAggOverFrame folds an aggregate window function over the frame.
func (w *WindowSort) computeAggOverFrame(cf *compiledWindowFunc, rowIdx int) (format.Value, error) {
	segments := w.frameBounds(rowIdx)
	argEval := cf.aggArg1
	argEval2 := cf.aggArg2
	filterEval := cf.filterEval
	star := cf.star

	name := cf.spec.Spec.Name
	var st aggState
	st.jsonBlob = name == "JSONB_GROUP_ARRAY" || name == "JSONB_GROUP_OBJECT"

	sep := ","
	if (name == "GROUP_CONCAT" || name == "STRING_AGG") && argEval2 != nil {
		sv, err := argEval2(w.rows[rowIdx], w.Params)
		if err != nil {
			return format.Value{}, err
		}
		if sv.Kind != format.ValueNull {
			sep = valueToText(sv)
		} else {
			sep = ""
		}
	}

	var kind AggKind
	switch name {
	case "COUNT":
		if star {
			kind = AggCountStar
		} else {
			kind = AggCount
		}
	case "SUM":
		kind = AggSum
	case "TOTAL":
		kind = AggTotal
	case "AVG":
		kind = AggAvg
	case "MIN":
		kind = AggMin
	case "MAX":
		kind = AggMax
	case "GROUP_CONCAT", "STRING_AGG":
		kind = AggGroupConcat
	case "JSON_GROUP_ARRAY", "JSONB_GROUP_ARRAY":
		kind = AggJsonGroupArray
	case "JSON_GROUP_OBJECT", "JSONB_GROUP_OBJECT":
		kind = AggJsonGroupObject
	default:
		return format.Value{Kind: format.ValueNull}, nil
	}

	for _, seg := range segments {
		for i := seg.start; i < seg.end; i++ {
			if filterEval != nil {
				fv, err := filterEval(w.rows[i], w.Params)
				if err != nil {
					return format.Value{}, err
				}
				if fv.Kind == format.ValueNull || !isTruthy(fv) {
					continue
				}
			}
			var v format.Value
			if star {
				v = format.Value{Kind: format.ValueInt, Int: 1}
			} else {
				var err error
				v, err = argEval(w.rows[i], w.Params)
				if err != nil {
					return format.Value{}, err
				}
			}
			switch kind {
			case AggCountStar:
				st.count++
			case AggCount:
				if v.Kind != format.ValueNull {
					st.count++
				}
			case AggSum, AggTotal, AggAvg:
				if err := st.updateNumeric(v, kind); err != nil {
					return format.Value{}, err
				}
			case AggMin, AggMax:
				st.updateMinMax(v, kind == AggMin)
			case AggGroupConcat:
				if v.Kind != format.ValueNull {
					if st.firstGC {
						st.sb.WriteString(sep)
					} else {
						st.firstGC = true
					}
					st.sb.WriteString(valueToText(v))
				}
			case AggJsonGroupArray:
				st.jsonStarted = true
				st.jsonItems = append(st.jsonItems, CloneValue(v))
			case AggJsonGroupObject:
				st.jsonStarted = true
				if v.Kind != format.ValueNull {
					val := format.Value{Kind: format.ValueNull}
					if argEval2 != nil {
						var err error
						val, err = argEval2(w.rows[i], w.Params)
						if err != nil {
							return format.Value{}, err
						}
					}
					st.jsonLabels = append(st.jsonLabels, CloneValue(v))
					st.jsonVals = append(st.jsonVals, CloneValue(val))
				}
			}
		}
	}
	return st.finalize(kind)
}

func (w *WindowSort) partitionBounds(rowIdx int) (start, end int) {
	if rowIdx >= 0 && rowIdx < len(w.partStart) {
		ps := w.partStart[rowIdx]
		return ps, ps + int(w.partSize[rowIdx]) - 1
	}
	return 0, len(w.rows) - 1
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

func (w *WindowSort) orderValuesEqual(a, b []format.Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		coll := ""
		if i < len(w.orderKeys) {
			coll = w.orderKeys[i].Collation
		}
		if compareValuesWithCollation(a[i], b[i], coll) != 0 {
			return false
		}
	}
	return true
}

func encodeValuesCollated(keys []Eval, collations []string, r *Row, params *EvalContext) string {
	var parts []string
	for i, k := range keys {
		v, _ := k(r, params)
		if i < len(collations) && collations[i] != "" {
			v = normalizeForCollation(v, value.Collation(collations[i]))
		}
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
			keys[i] = SortKey{Eval: nil, Desc: ot.Desc, NullsFirst: ot.NullsFirst, NullsSet: ot.NullsSet}
			continue
		}
		coll := ""
		if i < len(w.orderCollations) {
			coll = w.orderCollations[i]
		}
		keys[i] = SortKey{Eval: ev, Desc: ot.Desc, NullsFirst: ot.NullsFirst, NullsSet: ot.NullsSet, Collation: coll}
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
			c := compareOrderedKey(lv, rv, k.Desc, k.NullsFirst, k.NullsSet, k.Collation)
			if c != 0 {
				return c < 0
			}
		}
		return false
	}
}

// Close releases buffered rows and closes the child iterator.
func (w *WindowSort) Close(ctx context.Context) error {
	w.rows = nil
	return w.Child.Close(ctx)
}
