package driver

import (
	"context"
	"database/sql/driver"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	value "github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/vtab"
)

// valueToGo converts an internal format.Value to a database/sql.Value.
func valueToGo(v format.Value) driver.Value {
	switch v.Kind {
	case format.ValueNull:
		return nil
	case format.ValueInt:
		return v.Int
	case format.ValueFloat:
		return v.Float
	case format.ValueText:
		return string(v.Bytes)
	case format.ValueBlob:
		return append([]byte(nil), v.Bytes...)
	}
	return nil
}

// sqliteTimestampFormats mirrors mattn/go-sqlite3's SQLiteTimestampFormats:
// the first layout is used when binding time.Time values, and all layouts
// are tried (in order) when parsing text from timestamp/datetime/date
// columns.
var sqliteTimestampFormats = []string{
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02T15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04",
	"2006-01-02T15:04",
	"2006-01-02",
}

// datetimeToGo converts a value from a SQLite timestamp/datetime/date
// column the same way mattn/go-sqlite3 does: TEXT is parsed with the
// SQLite timestamp formats (zero time on parse failure, trailing "Z"
// stripped first), INTEGER is a unix seconds timestamp (milliseconds
// when the magnitude exceeds 1e12). Other storage classes pass through
// valueToGo unchanged.
func datetimeToGo(v format.Value) driver.Value {
	switch v.Kind {
	case format.ValueText:
		s := strings.TrimSuffix(string(v.Bytes), "Z")
		for _, layout := range sqliteTimestampFormats {
			if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
				return t
			}
		}
		return time.Time{}
	case format.ValueInt:
		val := v.Int
		if val > 1e12 || val < -1e12 {
			return time.Unix(0, val*int64(time.Millisecond)).UTC()
		}
		return time.Unix(val, 0).UTC()
	}
	return valueToGo(v)
}

// queryTimeCols reports, per SELECT output column, whether the column
// carries a SQLite timestamp/datetime/date declared type. Only plain
// column references convert (like SQLite's sqlite3_column_decltype);
// expressions yield no conversion.
func queryTimeCols(a *analyzer.Analyzed) []bool {
	timeCols := make([]bool, len(a.OutputCols))
	for i, out := range a.OutputCols {
		ref, ok := out.Expr.(*ast.ColumnRef)
		if !ok || ref.Resolved == nil || ref.Resolved.Outer {
			continue
		}
		// The hidden rowid of a table without an INTEGER PRIMARY KEY
		// resolves to a synthetic column with ColIndex -1 and no declared
		// type; the analyzer guarantees TableIndex is in range.
		tbl := a.Sources[ref.Resolved.TableIndex]
		if ref.Resolved.ColIndex < 0 || ref.Resolved.ColIndex >= len(tbl.Columns) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(tbl.Columns[ref.Resolved.ColIndex].DeclType)) {
		case "timestamp", "datetime", "date":
			timeCols[i] = true
		}
	}
	return timeCols
}

// pagerForTable returns the correct pager for a table, routing to the
// appropriate attached database pager when the table belongs to an
// ATTACHed database.
func pagerForTable(tbl *analyzer.Table, mainPgr pager.Pager, attached map[string]*attachedDB) pager.Pager {
	if tbl == nil || tbl.SourceDB == "" || attached == nil {
		return mainPgr
	}
	if adb, ok := attached[tbl.SourceDB]; ok {
		return adb.pager
	}
	return mainPgr
}

// buildPlan turns an analyzed SELECT into an Iterator pipeline. The
// core path emits TableScan → Filter → Distinct → Sort → Project →
// Limit, with optional HashAggregate (GROUP BY / aggregate), WindowSort
// (window functions), IndexLookup (secondary-index equality lookups),
// NestedLoopJoin (multi-table FROM / JOIN), and CteScan stages inserted
// as needed.
func buildPlan(mainPgr pager.Pager, attached map[string]*attachedDB, a *analyzer.Analyzed, params *exec.EvalContext, exclude *analyzer.Table) (exec.Iterator, error) {
	if a.Union != nil {
		return buildCompoundPlan(mainPgr, attached, a, params, exclude)
	}
	if len(a.Sources) == 0 {
		if a.HasAggregate || len(a.GroupBy) > 0 {
			// Aggregate over the implicit single row (e.g.
			// SELECT count(*), json_group_array(NULL)).
			var src exec.Iterator = &singleRowIter{}
			if a.Stmt.Where != nil {
				pred, err := exec.Compile(a.Stmt.Where)
				if err != nil {
					return nil, err
				}
				src = &exec.Filter{Child: src, Pred: pred, Params: params}
			}
			built, err := buildAggPipeline(src, a, params)
			if err != nil {
				return nil, err
			}
			return applyLimit(built, a, params)
		}
		return applyLimit(&constRowIter{a: a, params: params}, a, params)
	}

	// Multi-source: JOIN pipeline with optional index lookups and CTE scans.
	var (
		it            exec.Iterator
		residualWhere ast.Expr
	)
	if len(a.Sources) > 1 {
		// Build CTE scans before building the join tree.
		cteScans, err := buildCteScans(mainPgr, attached, a.Sources, params, exclude)
		if err != nil {
			return nil, err
		}
		idx := 0
		joined, err := buildFromItem(mainPgr, attached, a.JoinTree, a.Sources, a.ColumnOffsets, &idx, params, cteScans, limitIsSmall(a.Stmt.Limit), a.Stmt.Where)
		if err != nil {
			return nil, err
		}
		it = joined
		residualWhere = a.Stmt.Where
	} else if len(a.Sources) == 1 && a.Sources[0].CTEQuery != nil {
		// Single-source CTE (e.g. WITH c AS (SELECT 1) SELECT * FROM c).
		cteScans, err := buildCteScans(mainPgr, attached, a.Sources, params, exclude)
		if err != nil {
			return nil, err
		}
		it = cteScans[0]
		if it == nil {
			return nil, fmt.Errorf("driver: source %s has no analyzed query", a.Sources[0].Name)
		}
		residualWhere = a.Stmt.Where
	} else {
		tbl := a.Sources[0]

		// FROM (VALUES ...) with a single source: evaluate the rows
		// directly instead of scanning a B-Tree.
		if len(tbl.Values) > 0 {
			vs, err := buildValuesScan(tbl, params)
			if err != nil {
				return nil, err
			}
			it = vs
			residualWhere = a.Stmt.Where
			goto vtabDone
		}
		colNames := make([]string, len(tbl.Columns))
		for i, c := range tbl.Columns {
			colNames[i] = c.Name
		}

		// Virtual table: scan through the module cursor, offering WHERE
		// constraints and ORDER BY to BestIndex when implemented. The
		// full WHERE is still applied as a residual filter, so
		// correctness does not depend on the module's acceptance.
		if tbl.Virtual {
			scan, err := buildVtabIterator(tbl, params, 0, a.Stmt.Where)
			if err != nil {
				return nil, err
			}
			it = scan
			residualWhere = a.Stmt.Where
			goto vtabDone
		}

		// Route to correct pager for attached tables.
		pgr := pagerForTable(tbl, mainPgr, attached)

		// Try to satisfy WHERE with an index lookup. If we find a matching
		// equality-prefix on some index, replace TableScan with IndexLookup
		// and keep any remaining WHERE conditions as a Filter on top.
		whereExpr := simplifyWhereExpr(a.Stmt.Where)
		if whereExpr != nil {
			idx, prefixEvals, residual, err := chooseIndexLookup(tbl, whereExpr, params)
			if err != nil {
				return nil, err
			}
			if idx != nil {
				il := exec.NewIndexLookup(pgr,
					pager.PageNo(idx.RootPage), pager.PageNo(tbl.RootPage),
					colNames, prefixEvals)
				il.Table = tbl
				il.Index = idx
				if analyzer.HasRowID(tbl) {
					il.ConfigureRowID(analyzer.RowIDAlias(tbl))
				}
				il.Params = params
				it = il
				residualWhere = residual
			}
		}
		if it == nil {
			scan := exec.NewTableScan(pgr, pager.PageNo(tbl.RootPage), colNames)
			scan.Table = tbl
			if analyzer.HasRowID(tbl) {
				scan.ConfigureRowID(analyzer.RowIDAlias(tbl))
			}
			it = scan
			residualWhere = whereExpr
		}
	}

vtabDone:
	residualWhere = simplifyWhereExpr(residualWhere)
	if residualWhere != nil {
		if b, ok := constWhereBool(residualWhere); ok && b {
			residualWhere = nil
		}
	}
	if residualWhere != nil {
		predEval, err := exec.Compile(residualWhere)
		if err != nil {
			return nil, err
		}
		it = &exec.Filter{Child: it, Pred: predEval, Params: params}
	}

	// Aggregation replaces the row schema with [group keys..., agg results]
	// and Project happens before Sort/Limit in that pipeline. In the
	// non-agg case ORDER BY should be able to reference SOURCE columns
	// even when the projection transforms them (e.g. SELECT abs(n) ...
	// ORDER BY n), so Sort runs BEFORE Project on the raw source row.
	// DISTINCT operates on the result columns, not source rows. In particular,
	// rowid is retained internally by scans for expression evaluation and must
	// not turn otherwise identical projected rows into distinct values.

	if a.HasWindow && !a.HasAggregate && len(a.GroupBy) == 0 {
		// non-agg window. Insert WindowSort before Project.
		// Window functions: group by OVER clause and chain one
		// WindowSort per distinct OVER.
		var winSlot map[*ast.FuncCall]int
		if hasWindowCalls(a) {
			var err error
			it, winSlot, err = buildWindowChains(it, a, params)
			if err != nil {
				return nil, err
			}
		} else {
			winSlot = map[*ast.FuncCall]int{}
		}
		// Compile projection. Window function columns are read from the
		// slots produced by the WindowSort chain above.
		exprs := make([]exec.Eval, len(a.OutputCols))
		for i, rc := range a.OutputCols {
			ev, err := exec.Compile(rewriteWindowExpr(rc.Expr, winSlot))
			if err != nil {
				return nil, err
			}
			exprs[i] = ev
		}
		// The outer ORDER BY applies AFTER the window computation (the
		// window may reorder rows). The full row — source columns plus
		// window results — is still available here, so the ORDER BY
		// expressions compile against their original source slots.
		if len(a.Stmt.OrderBy) > 0 {
			keys := make([]exec.SortKey, len(a.Stmt.OrderBy))
			for i, ot := range a.Stmt.OrderBy {
				ev, err := exec.Compile(rewriteWindowExpr(ot.Expr, winSlot))
				if err != nil {
					return nil, err
				}
				keys[i] = exec.SortKey{Eval: ev, Desc: ot.Desc, NullsFirst: ot.NullsFirst, NullsSet: ot.NullsSet, Collation: resolveCollation(ot.Expr, a.Sources)}
			}
			it = &exec.Sort{Child: it, Keys: keys, Params: params}
		}
		it = &exec.Project{
			Child:   it,
			Exprs:   exprs,
			Params:  params,
			Outputs: &exec.Schema{Names: a.OutputNames},
		}
	} else if a.HasAggregate || len(a.GroupBy) > 0 {
		built, err := buildAggPipeline(it, a, params)
		if err != nil {
			return nil, err
		}
		it = built
	} else {
		if len(a.Stmt.OrderBy) > 0 {
			keys := make([]exec.SortKey, len(a.Stmt.OrderBy))
			for i, ot := range a.Stmt.OrderBy {
				ev, err := exec.Compile(ot.Expr)
				if err != nil {
					return nil, err
				}
				keys[i] = exec.SortKey{Eval: ev, Desc: ot.Desc, NullsFirst: ot.NullsFirst, NullsSet: ot.NullsSet, Collation: resolveCollation(ot.Expr, a.Sources)}
			}
			it = &exec.Sort{Child: it, Keys: keys, Params: params}
		}
		exprs := make([]exec.Eval, len(a.OutputCols))
		for i, rc := range a.OutputCols {
			ev, err := exec.Compile(rc.Expr)
			if err != nil {
				return nil, err
			}
			exprs[i] = ev
		}
		it = &exec.Project{
			Child:   it,
			Exprs:   exprs,
			Params:  params,
			Outputs: &exec.Schema{Names: a.OutputNames},
		}
	}

	if a.Stmt.Distinct {
		d := exec.NewDistinct(it)
		d.SetCollations(analyzer.OutputCollations(a))
		it = d
	}

	if len(a.Stmt.OrderBy) == 0 && params != nil && params.Runtime != nil {
		if value, ok := params.Runtime.Pragma("reverse_unordered_selects"); ok && value.Int != 0 {
			it = &exec.Reverse{Child: it}
		}
	}

	if a.Stmt.Limit != nil {
		var err error
		it, err = applyLimit(it, a, params)
		if err != nil {
			return nil, err
		}
	}

	return it, nil
}

// singleRowIter emits exactly one empty row — the implicit row that
// aggregate queries without FROM aggregate over.
type singleRowIter struct{ emitted bool }

func (s *singleRowIter) Schema() *exec.Schema { return &exec.Schema{} }
func (s *singleRowIter) DescribePlan() *exec.PlanNode {
	return &exec.PlanNode{Op: "SCAN", Detail: "CONSTANT ROW"}
}
func (s *singleRowIter) Open(context.Context) error {
	s.emitted = false
	return nil
}
func (s *singleRowIter) Close(context.Context) error { return nil }
func (s *singleRowIter) Next(context.Context) (*exec.Row, error) {
	if s.emitted {
		return nil, nil
	}
	s.emitted = true
	return &exec.Row{}, nil
}

// applyLimit wraps it in a Limit operator when the statement has one.
func applyLimit(it exec.Iterator, a *analyzer.Analyzed, params *exec.EvalContext) (exec.Iterator, error) {
	if a.Stmt.Limit == nil {
		return it, nil
	}
	limEval, err := exec.Compile(a.Stmt.Limit)
	if err != nil {
		return nil, err
	}
	limV, err := limEval(nil, params)
	if err != nil {
		return nil, err
	}
	var off int64
	if a.Stmt.Offset != nil {
		offEval, err := exec.Compile(a.Stmt.Offset)
		if err != nil {
			return nil, err
		}
		oV, err := offEval(nil, params)
		if err != nil {
			return nil, err
		}
		off = intOrZero(oV)
	}
	return &exec.Limit{Child: it, N: intOrZero(limV), Offset: off}, nil
}

// chooseIndexLookup inspects a WHERE expression for col=const equalities
// and tries to match the longest leftmost prefix of one of tbl's indexes.
// On success returns:
//   - the chosen index
//   - prefix-key Eval list (one Eval per matched column, in index order)
//   - the residual WHERE expression after stripping the consumed equalities
//
// On no match returns (nil, nil, where, nil) so the caller falls back to
// TableScan + Filter.
//
// Only handles top-level AND-chained `col = const-expr` predicates.
// Anything more elaborate (range, OR, function calls, comparisons against
// comparisons against expressions rather than constants) skips index selection.
type eqPred struct {
	conjIdx int // position in conjuncts
	colIdx  int // table column index
	rhs     ast.Expr
	coll    string // effective comparison collation (uppercase, default BINARY)
}

// buildFromItem builds the plan for a FROM tree. Recursion is
// left-associative — the leaves are TableScans; each JoinExpr becomes a
// NestedLoopJoin with left = build(je.Left), right = TableScan(je.Right).
//
// tables[i] is the analyzer.Table that flatten resolved for the i-th
// TableRef leaf (walked left-to-right). *idx is a running counter shared
// across the recursive calls. offsets[i] is the absolute slot at which
// source i's columns begin in the joined row (== analyzer.ColumnOffsets).
//
// when the JOIN's ON clause has one or more equalities pinning the
// inner table's leftmost index columns to expressions that only reference
// the outer row, we replace the inner TableScan with a param-bound
// IndexLookup. NestedLoopJoin swaps SetOuterRow before each Right.Open.
// buildCteScans pre-builds CteScan iterators for any CTE sources in the
// sources list. Non-CTE entries are nil in the returned slice.

func buildCteScans(mainPgr pager.Pager, attached map[string]*attachedDB, sources []*analyzer.Table, params *exec.EvalContext, exclude *analyzer.Table) ([]exec.Iterator, error) {
	out := make([]exec.Iterator, len(sources))
	for i, tbl := range sources {
		if tbl == exclude {
			// Self-reference inside a recursive term: a placeholder CteScan
			// whose rows are injected each iteration by RecursiveCteScan
			// (its placeholder plan is never run).
			out[i] = exec.NewCteScan(&exec.EmptyIterator{}, columnNames(tbl))
			continue
		}
		if tbl.CTEQuery == nil || tbl.CTEAnalyzed == nil {
			continue
		}
		// recursive CTE — split into anchor + recursive plans.
		if tbl.CTERecursiveAnalyzed != nil {
			anchorPlan, err := buildPlan(mainPgr, attached, tbl.CTEAnalyzed, params, nil)
			if err != nil {
				return nil, fmt.Errorf("driver: building recursive CTE anchor %s: %w", tbl.Name, err)
			}
			recA := *tbl.CTERecursiveAnalyzed
			termUnion := recA.Union
			if termUnion != nil {
				uCopy := *termUnion
				uCopy.OrderBy = nil
				uCopy.Limit = nil
				uCopy.Offset = nil
				recA.Union = &uCopy
				recA.UnionOrderSlots = nil
			}
			recPlan, err := buildPlan(mainPgr, attached, &recA, params, tbl)
			if err != nil {
				return nil, fmt.Errorf("driver: building recursive CTE %s: %w", tbl.Name, err)
			}
			// UNION (distinct) recursion vs UNION ALL queue recursion.
			dedup := !tbl.CTERecursiveAll
			rcs := exec.NewRecursiveCteScan(anchorPlan, recPlan, columnNames(tbl), dedup, 0, tblAffinities(tbl))
			rcs.SetCollations(tblCollations(tbl))
			if termUnion != nil && len(termUnion.OrderBy) == 0 && termUnion.Limit != nil && termUnion.Offset == nil {
				lim, err := evalIntExpr(termUnion.Limit, params)
				if err != nil {
					return nil, err
				}
				rcs.SetLimit(lim, true)
				out[i] = rcs
				continue
			}
			var iter exec.Iterator = rcs
			if termUnion != nil && len(termUnion.OrderBy) > 0 {
				anchorMembers := tbl.CTEAnalyzed.UnionMembers
				if len(anchorMembers) == 0 {
					anchorMembers = []*analyzer.Analyzed{tbl.CTEAnalyzed}
				}
				keys := make([]exec.SortKey, len(termUnion.OrderBy))
				for oi, ot := range termUnion.OrderBy {
					slot := tbl.CTERecursiveAnalyzed.UnionOrderSlots[oi]
					keys[oi] = exec.SortKey{
						Eval:       columnValueEval(slot),
						Desc:       ot.Desc,
						NullsFirst: ot.NullsFirst,
						NullsSet:   ot.NullsSet,
						Collation:  resolveCompoundOrderCollation(ot.Expr, slot, anchorMembers),
					}
				}
				iter = &exec.Sort{Child: iter, Keys: keys, Params: params}
			}
			if termUnion != nil && termUnion.Limit != nil {
				lim, err := evalIntExpr(termUnion.Limit, params)
				if err != nil {
					return nil, err
				}
				var off int64
				if termUnion.Offset != nil {
					off, err = evalIntExpr(termUnion.Offset, params)
					if err != nil {
						return nil, err
					}
				}
				iter = &exec.Limit{Child: iter, N: lim, Offset: off}
			}
			out[i] = iter
			continue
		}
		plan, err := buildPlan(mainPgr, attached, tbl.CTEAnalyzed, params, nil)
		if err != nil {
			return nil, fmt.Errorf("driver: building %s: %w", tbl.Name, err)
		}
		out[i] = exec.NewCteScan(plan, columnNames(tbl))
	}
	return out, nil
}

func evalIntExpr(e ast.Expr, params *exec.EvalContext) (int64, error) {
	ev, err := exec.Compile(e)
	if err != nil {
		return 0, err
	}
	v, err := ev(nil, params)
	if err != nil {
		return 0, err
	}
	return intOrZero(v), nil
}

// tblAffinities returns the CTE table's column affinities (typed from the
// anchor by the analyzer).
func tblAffinities(tbl *analyzer.Table) []value.Affinity {
	affs := make([]value.Affinity, len(tbl.Columns))
	for i, c := range tbl.Columns {
		affs[i] = value.Affinity(c.Affinity)
	}
	return affs
}

func tblCollations(tbl *analyzer.Table) []string {
	colls := make([]string, len(tbl.Columns))
	for i, c := range tbl.Columns {
		colls[i] = c.Collation
	}
	return colls
}

func columnNames(tbl *analyzer.Table) []string {
	names := make([]string, len(tbl.Columns))
	for i, c := range tbl.Columns {
		names[i] = c.Name
	}
	return names
}

func evalContextOrBackground(params *exec.EvalContext) context.Context {
	if params != nil && params.Context != nil {
		return params.Context
	}
	return context.Background()
}

// buildVtabIterator builds a VtabScan for a virtual-table source: either a
// CREATE VIRTUAL TABLE instance (vtab.Table) or a table-valued function
// reference (vtab.FuncTable). Table-function arguments are evaluated once
// per statement execution here — outside the cursor factory, which is
// invoked on every Open — and the evaluated values are captured by the
// closure. sourceIndex is the analyzer source index of tbl (used to
// register FTS5 MATCH state and scope BestIndex constraints).
func buildVtabIterator(tbl *analyzer.Table, params *exec.EvalContext, sourceIndex int, where ast.Expr) (*exec.VtabScan, error) {
	scan := &exec.VtabScan{Table: tbl, Params: params}
	if sourceIndex >= 0 && len(tbl.HiddenColumns) > 0 {
		scan.MatchIndex = sourceIndex
	}
	if len(tbl.FuncArgs) > 0 {
		ft, ok := tbl.VirtualTbl.(vtab.FuncTable)
		if !ok || ft == nil {
			return nil, fmt.Errorf("driver: table function %s has no module", tbl.Name)
		}
		args := make([]format.Value, len(tbl.FuncArgs))
		for i, e := range tbl.FuncArgs {
			ev, err := exec.Compile(e)
			if err != nil {
				return nil, err
			}
			v, err := ev(nil, params)
			if err != nil {
				return nil, err
			}
			args[i] = v
		}
		if pft, ok := ft.(pragmaFuncTable); ok {
			// Pragma table functions resolve their argument against the
			// statement's catalog, captured at analysis time.
			scan.OpenCursor = func() (vtab.Cursor, error) {
				return pft.OpenFuncIn(evalContextOrBackground(params), args, tbl.FuncCatalog)
			}
		} else {
			scan.OpenCursor = func() (vtab.Cursor, error) {
				return ft.OpenFunc(evalContextOrBackground(params), args)
			}
		}
	} else {
		vt, ok := tbl.VirtualTbl.(vtab.Table)
		if !ok || vt == nil {
			return nil, fmt.Errorf("driver: virtual table %s has no module", tbl.Name)
		}
		var vtabInfo vtab.IndexInfo
		useConstraints := false
		if bi, ok := vt.(vtab.BestIndexer); ok && where != nil {
			vtabInfo = collectVtabConstraints(tbl, sourceIndex, where)
			matches, err := evalVtabMatches(tbl, sourceIndex, where, params)
			if err != nil {
				return nil, err
			}
			vtabInfo.Matches = matches
			if err := bi.BestIndex(&vtabInfo); err != nil {
				return nil, fmt.Errorf("driver: vtab best-index: %w", err)
			}
			for _, u := range vtabInfo.Used {
				if u {
					useConstraints = true
					break
				}
			}
			if vtabInfo.MatchUsed {
				useConstraints = true
			}
		}
		if co, ok := vt.(vtab.ConstrainedOpener); ok && useConstraints {
			info := vtabInfo
			scan.OpenCursor = func() (vtab.Cursor, error) {
				return co.OpenWithConstraints(evalContextOrBackground(params), &info)
			}
		} else {
			scan.OpenCursor = func() (vtab.Cursor, error) {
				return vt.Open(evalContextOrBackground(params))
			}
		}
	}
	if analyzer.HasRowID(tbl) {
		scan.ConfigureRowID(analyzer.RowIDAlias(tbl))
	}
	return scan, nil
}

func collectWindowCalls(e ast.Expr, seen map[*ast.FuncCall]bool, dst *[]*ast.FuncCall) {
	switch v := e.(type) {
	case nil:
		return
	case *ast.FuncCall:
		if v.Over != nil {
			if !seen[v] {
				seen[v] = true
				*dst = append(*dst, v)
			}
			return
		}
		for _, a := range v.Args {
			collectWindowCalls(a, seen, dst)
		}
		collectWindowCalls(v.Filter, seen, dst)
		for _, ot := range v.OrderBy {
			collectWindowCalls(ot.Expr, seen, dst)
		}
	case *ast.UnaryOp:
		collectWindowCalls(v.Expr, seen, dst)
	case *ast.BinaryOp:
		collectWindowCalls(v.Left, seen, dst)
		collectWindowCalls(v.Right, seen, dst)
	case *ast.IsNullExpr:
		collectWindowCalls(v.Expr, seen, dst)
	case *ast.IsDistinctFromExpr:
		collectWindowCalls(v.Left, seen, dst)
		collectWindowCalls(v.Right, seen, dst)
	case *ast.InListExpr:
		collectWindowCalls(v.Expr, seen, dst)
		for _, x := range v.Values {
			collectWindowCalls(x, seen, dst)
		}
	case *ast.BetweenExpr:
		collectWindowCalls(v.Expr, seen, dst)
		collectWindowCalls(v.Lower, seen, dst)
		collectWindowCalls(v.Upper, seen, dst)
	case *ast.LikeExpr:
		collectWindowCalls(v.Expr, seen, dst)
		collectWindowCalls(v.Pattern, seen, dst)
		collectWindowCalls(v.Escape, seen, dst)
	case *ast.MatchExpr:
		collectWindowCalls(v.Expr, seen, dst)
		collectWindowCalls(v.Pattern, seen, dst)
	case *ast.CaseExpr:
		collectWindowCalls(v.CaseExpr, seen, dst)
		for i := range v.Whens {
			collectWindowCalls(v.Whens[i].When, seen, dst)
			collectWindowCalls(v.Whens[i].Then, seen, dst)
		}
		collectWindowCalls(v.Else, seen, dst)
	case *ast.CollateExpr:
		collectWindowCalls(v.Expr, seen, dst)
	case *ast.RowExpr:
		for _, x := range v.Values {
			collectWindowCalls(x, seen, dst)
		}
	case *ast.ParenExpr:
		collectWindowCalls(v.Expr, seen, dst)
	}
}

func collectAllWindowCalls(a *analyzer.Analyzed) []*ast.FuncCall {
	seen := make(map[*ast.FuncCall]bool)
	var out []*ast.FuncCall
	for _, rc := range a.OutputCols {
		collectWindowCalls(rc.Expr, seen, &out)
	}
	if a.Stmt != nil {
		for _, ot := range a.Stmt.OrderBy {
			collectWindowCalls(ot.Expr, seen, &out)
		}
	}
	return out
}

func rewriteWindowExpr(e ast.Expr, winSlot map[*ast.FuncCall]int) ast.Expr {
	if e == nil || len(winSlot) == 0 {
		return e
	}
	switch v := e.(type) {
	case *ast.FuncCall:
		if slot, ok := winSlot[v]; ok {
			return &ast.ColumnRef{Column: v.Name, Resolved: &ast.ResolvedColumn{SlotIndex: slot}}
		}
		clone := *v
		clone.Args = make([]ast.Expr, len(v.Args))
		for i, a := range v.Args {
			clone.Args[i] = rewriteWindowExpr(a, winSlot)
		}
		clone.Filter = rewriteWindowExpr(v.Filter, winSlot)
		return &clone
	case *ast.UnaryOp:
		clone := *v
		clone.Expr = rewriteWindowExpr(v.Expr, winSlot)
		return &clone
	case *ast.BinaryOp:
		clone := *v
		clone.Left = rewriteWindowExpr(v.Left, winSlot)
		clone.Right = rewriteWindowExpr(v.Right, winSlot)
		return &clone
	case *ast.IsNullExpr:
		clone := *v
		clone.Expr = rewriteWindowExpr(v.Expr, winSlot)
		return &clone
	case *ast.IsDistinctFromExpr:
		clone := *v
		clone.Left = rewriteWindowExpr(v.Left, winSlot)
		clone.Right = rewriteWindowExpr(v.Right, winSlot)
		return &clone
	case *ast.InListExpr:
		clone := *v
		clone.Expr = rewriteWindowExpr(v.Expr, winSlot)
		clone.Values = make([]ast.Expr, len(v.Values))
		for i, x := range v.Values {
			clone.Values[i] = rewriteWindowExpr(x, winSlot)
		}
		return &clone
	case *ast.BetweenExpr:
		clone := *v
		clone.Expr = rewriteWindowExpr(v.Expr, winSlot)
		clone.Lower = rewriteWindowExpr(v.Lower, winSlot)
		clone.Upper = rewriteWindowExpr(v.Upper, winSlot)
		return &clone
	case *ast.LikeExpr:
		clone := *v
		clone.Expr = rewriteWindowExpr(v.Expr, winSlot)
		clone.Pattern = rewriteWindowExpr(v.Pattern, winSlot)
		clone.Escape = rewriteWindowExpr(v.Escape, winSlot)
		return &clone
	case *ast.MatchExpr:
		clone := *v
		clone.Expr = rewriteWindowExpr(v.Expr, winSlot)
		clone.Pattern = rewriteWindowExpr(v.Pattern, winSlot)
		return &clone
	case *ast.CaseExpr:
		clone := *v
		clone.CaseExpr = rewriteWindowExpr(v.CaseExpr, winSlot)
		clone.Whens = make([]ast.CaseWhen, len(v.Whens))
		for i := range v.Whens {
			clone.Whens[i] = ast.CaseWhen{
				When: rewriteWindowExpr(v.Whens[i].When, winSlot),
				Then: rewriteWindowExpr(v.Whens[i].Then, winSlot),
			}
		}
		clone.Else = rewriteWindowExpr(v.Else, winSlot)
		return &clone
	case *ast.CollateExpr:
		clone := *v
		clone.Expr = rewriteWindowExpr(v.Expr, winSlot)
		return &clone
	case *ast.RowExpr:
		clone := *v
		clone.Values = make([]ast.Expr, len(v.Values))
		for i, x := range v.Values {
			clone.Values[i] = rewriteWindowExpr(x, winSlot)
		}
		return &clone
	case *ast.ParenExpr:
		clone := *v
		clone.Expr = rewriteWindowExpr(v.Expr, winSlot)
		return &clone
	}
	return e
}

func resolveExprCollations(exprs []ast.Expr, sources []*analyzer.Table) []string {
	colls := make([]string, len(exprs))
	for i, e := range exprs {
		colls[i] = resolveCollation(e, sources)
	}
	return colls
}

// hasWindowCalls reports whether any projection or ORDER BY expression
// contains a window function call.
func hasWindowCalls(a *analyzer.Analyzed) bool {
	return len(collectAllWindowCalls(a)) > 0
}

// buildWindowChains appends one WindowSort per distinct OVER clause over
// the child iterator and returns the new iterator plus the column slot
// of each window FuncCall in the resulting row layout.
func buildWindowChains(child exec.Iterator, a *analyzer.Analyzed, params *exec.EvalContext) (exec.Iterator, map[*ast.FuncCall]int, error) {
	winCalls := collectAllWindowCalls(a)
	winSlot := make(map[*ast.FuncCall]int)
	it := child
	if len(winCalls) == 0 {
		return it, winSlot, nil
	}
	type winGroup struct {
		over  *ast.OverClause
		calls []*ast.FuncCall
	}
	var groups []winGroup
	for _, fc := range winCalls {
		found := false
		for gi := range groups {
			if overClausesEqual(groups[gi].over, fc.Over) {
				groups[gi].calls = append(groups[gi].calls, fc)
				found = true
				break
			}
		}
		if !found {
			groups = append(groups, winGroup{over: fc.Over, calls: []*ast.FuncCall{fc}})
		}
	}
	slot := len(it.Schema().Names) // start after child cols
	for _, g := range groups {
		funcs := make([]exec.WindowFuncSpec, len(g.calls))
		for i, fc := range g.calls {
			funcs[i] = exec.WindowFuncSpec{Name: fc.Name, Args: fc.Args, Spec: fc}
			winSlot[fc] = slot + i
		}
		ws := exec.NewWindowSort(it, g.over, funcs, params)
		ws.SetPartitionCollations(resolveExprCollations(g.over.PartitionBy, a.Sources))
		ws.SetOrderCollations(resolveOrderCollations(g.over.OrderBy, a.Sources))
		it = ws
		slot += len(g.calls)
	}
	return it, winSlot, nil
}

// buildCompoundPlan builds the plan for an analyzed compound SELECT:
// each member is planned independently and combined left-to-right with
// the compound operators, then compound ORDER BY / LIMIT / OFFSET are
// applied to the whole result.
func buildCompoundPlan(mainPgr pager.Pager, attached map[string]*attachedDB, a *analyzer.Analyzed, params *exec.EvalContext, exclude *analyzer.Table) (exec.Iterator, error) {
	u := a.Union
	hasLimit := u.Limit != nil
	var limV format.Value
	if hasLimit {
		limEval, err := exec.Compile(u.Limit)
		if err != nil {
			return nil, err
		}
		limV, err = limEval(nil, params)
		if err != nil {
			return nil, err
		}
	}
	// SQLite 3.54.0+: a UNION chain with LIMIT 1 (and no ORDER BY / OFFSET)
	// can stream as UNION ALL because at most one row is returned.
	unionLimitOne := false
	if len(u.OrderBy) == 0 && hasLimit && u.Offset == nil && limV.Kind == format.ValueInt && limV.Int == 1 {
		allUnion := len(a.UnionOps) > 0
		for _, op := range a.UnionOps {
			if op != "UNION" && op != "UNION ALL" {
				allUnion = false
				break
			}
		}
		unionLimitOne = allUnion
	}

	var it exec.Iterator
	for i, ma := range a.UnionMembers {
		mplan, err := buildPlan(mainPgr, attached, ma, params, exclude)
		if err != nil {
			return nil, err
		}
		if it == nil {
			it = mplan
			continue
		}
		op := a.UnionOps[i-1]
		switch op {
		case "UNION":
			if unionLimitOne {
				it = exec.NewUnionAll(it, mplan, false)
			} else {
				uOp := exec.NewUnionAll(it, mplan, true)
				uOp.SetAffinities(a.UnionAffinities)
				uOp.SetCollations(a.UnionCollations)
				it = uOp
			}
		case "UNION ALL":
			it = exec.NewUnionAll(it, mplan, false)
		case "INTERSECT":
			so := exec.NewSetOp(it, mplan, exec.SetOpIntersect)
			so.SetAffinities(a.UnionAffinities)
			so.SetCollations(a.UnionCollations)
			it = so
		case "EXCEPT":
			so := exec.NewSetOp(it, mplan, exec.SetOpExcept)
			so.SetAffinities(a.UnionAffinities)
			so.SetCollations(a.UnionCollations)
			it = so
		default:
			return nil, fmt.Errorf("driver: unknown compound operator %q", op)
		}
	}

	if len(u.OrderBy) > 0 {
		keys := make([]exec.SortKey, len(u.OrderBy))
		for i, ot := range u.OrderBy {
			// UnionOrderSlots holds the resolved output slot per term
			// (set during analysis).
			slot := a.UnionOrderSlots[i]
			cr := &ast.ColumnRef{
				Column: "order",
				Resolved: &ast.ResolvedColumn{
					SlotIndex: slot,
					Affinity:  uint8(analyzer.AffinityNone),
				},
			}
			ev, err := exec.Compile(cr)
			if err != nil {
				return nil, err
			}
			keys[i] = exec.SortKey{
				Eval:       ev,
				Desc:       ot.Desc,
				NullsFirst: ot.NullsFirst,
				NullsSet:   ot.NullsSet,
				Collation:  resolveCompoundOrderCollation(ot.Expr, slot, a.UnionMembers),
			}
		}
		it = &exec.Sort{Child: it, Keys: keys, Params: params}
	}
	if hasLimit {
		var off int64
		if u.Offset != nil {
			offEval, err := exec.Compile(u.Offset)
			if err != nil {
				return nil, err
			}
			oV, err := offEval(nil, params)
			if err != nil {
				return nil, err
			}
			off = intOrZero(oV)
		}
		it = &exec.Limit{Child: it, N: intOrZero(limV), Offset: off}
	}
	return it, nil
}

// buildValuesScan evaluates the rows of a FROM (VALUES ...) operand at
// plan time and returns a materialised scan. Subqueries inside the value
// expressions are prepared by prepareExistsSubqueries beforehand.
func buildValuesScan(tbl *analyzer.Table, params *exec.EvalContext) (exec.Iterator, error) {
	colNames := make([]string, len(tbl.Columns))
	for i, c := range tbl.Columns {
		colNames[i] = c.Name
	}
	if len(tbl.Values) == 0 {
		return exec.NewValuesScan(nil, colNames), nil
	}
	rows := make([]*exec.Row, 0, len(tbl.Values))
	for _, row := range tbl.Values {
		vals := make([]format.Value, len(row))
		for i, e := range row {
			ev, err := exec.Compile(e)
			if err != nil {
				return nil, err
			}
			v, err := ev(nil, params)
			if err != nil {
				return nil, err
			}
			vals[i] = v
		}
		rows = append(rows, &exec.Row{Values: vals})
	}
	return exec.NewValuesScan(rows, colNames), nil
}

func buildFromItem(mainPgr pager.Pager, attached map[string]*attachedDB, fi ast.FromItem, tables []*analyzer.Table, offsets []int, idx *int, params *exec.EvalContext, cteScans []exec.Iterator, preferIndexJoin bool, where ast.Expr) (exec.Iterator, error) {
	switch v := fi.(type) {
	case *ast.SubqueryRef:
		tbl := tables[*idx]
		*idx++
		if tbl.CTEQuery == nil || tbl.CTEAnalyzed == nil {
			return nil, fmt.Errorf("driver: subquery %s not analyzed", v.Alias)
		}
		plan, err := buildPlan(mainPgr, attached, tbl.CTEAnalyzed, params, nil)
		if err != nil {
			return nil, err
		}
		colNames := make([]string, len(tbl.Columns))
		for i, c := range tbl.Columns {
			colNames[i] = c.Name
		}
		return exec.NewCteScan(plan, colNames), nil
	case *ast.ValuesRef:
		tbl := tables[*idx]
		*idx++
		return buildValuesScan(tbl, params)

	case *ast.TableRef:
		if *idx >= len(tables) {
			return nil, fmt.Errorf("driver: FROM tree / analyzer.Sources length mismatch")
		}
		pos := *idx
		*idx++
		if pos < len(cteScans) && cteScans[pos] != nil {
			return cteScans[pos], nil
		}
		tbl := tables[pos]
		// Virtual-table sources (CREATE VIRTUAL TABLE instances and
		// table-valued functions) scan through the module cursor instead
		// of a disk-backed B-Tree.
		if tbl.Virtual {
			return buildVtabIterator(tbl, params, pos, where)
		}
		colNames := make([]string, len(tbl.Columns))
		for i, c := range tbl.Columns {
			colNames[i] = c.Name
		}
		// Route to correct pager for attached tables.
		pgr := pagerForTable(tbl, mainPgr, attached)
		scan := exec.NewTableScan(pgr, pager.PageNo(tbl.RootPage), colNames)
		scan.Table = tbl
		if analyzer.HasRowID(tbl) {
			scan.ConfigureRowID(analyzer.RowIDAlias(tbl))
		}
		return scan, nil
	case *ast.JoinExpr:
		// Physical children: for INNER/LEFT, left = preserved (je.Left),
		// right = optional (je.Right). For RIGHT, the analyzer swapped
		// source order so sources/offsets/SlotIndex expect [je.Right
		// cols, je.Left cols]. We build children in that same physical
		// order, and NestedLoopJoin with LEFT semantics puts nulls on
		// the optional (physical-right) side — which is the original
		// left subtree — producing the correct RIGHT JOIN result.
		physLeft, physRight := v.Left, ast.FromItem(v.Right)
		if v.Type == ast.JoinRight {
			physLeft, physRight = v.Right, v.Left
		}
		leftWhere, rightWhere := where, where
		if v.Type == ast.JoinLeft || v.Type == ast.JoinRight {
			rightWhere = nil
		} else if v.Type == ast.JoinFull {
			leftWhere, rightWhere = nil, nil
		}

		leftStart := *idx
		leftIt, err := buildFromItem(mainPgr, attached, physLeft, tables, offsets, idx, params, cteScans, preferIndexJoin, leftWhere)
		if err != nil {
			return nil, err
		}
		rightStart := *idx
		var rightIt exec.Iterator
		if preferIndexJoin && v.Type != ast.JoinFull {
			if _, ok := physRight.(*ast.TableRef); ok {
				innerTbl := tables[*idx]
				il, lookupErr := chooseInnerIndexJoin(mainPgr, attached, innerTbl, *idx, offsets, v.On, params)
				if lookupErr != nil {
					return nil, lookupErr
				}
				if il != nil {
					*idx++
					rightIt = il
				}
			}
		}

		// 1. Try HashJoin for a bounded regular-table equi-join.  File-backed
		// statements now hold a stable WAL snapshot, so repeated build-side
		// reads are no longer subject to a live WAL refresh.  Keep the
		// file-backed case bounded because HashJoin has no spill path yet.
		isInnerJoin := v.Type == ast.JoinInner
		if rightIt == nil && isInnerJoin && v.On != nil && rightStart < len(offsets) && leftStart < len(tables) && rightStart < len(tables) {
			lBase := offsets[leftStart]
			rBase := offsets[rightStart]
			if lKeys, rKeys, can := exec.CanHashJoin(v.On, lBase, rBase); can {
				_, leftIsTable := physLeft.(*ast.TableRef)
				_, rightIsTable := physRight.(*ast.TableRef)
				if leftIsTable && rightIsTable && isRegularTable(tables[leftStart]) && isRegularTable(tables[rightStart]) && hashJoinFitsMemory(pagerForTable(tables[rightStart], mainPgr, attached)) {
					rightIt, err := buildFromItem(mainPgr, attached, physRight, tables, offsets, idx, params, cteScans, preferIndexJoin, rightWhere)
					if err != nil {
						return nil, err
					}
					hj := exec.NewHashJoin(leftIt, rightIt, lKeys, rKeys)
					hj.SetKeyAffinities(exec.HashJoinKeyAffinities(v.On))
					return hj, nil
				}
			}
		}

		// Large regular-table equi-joins without a usable index take the
		// external sort/merge path below.  It bounds build memory by using the
		// existing spilling Sort operator instead of retaining all right rows.
		mergeLeftKey, mergeRightKey := -1, -1
		if v.Type == ast.JoinInner && v.On != nil && rightStart < len(offsets) && leftStart < len(tables) && rightStart < len(tables) {
			if lKeys, rKeys, can := exec.CanHashJoin(v.On, offsets[leftStart], offsets[rightStart]); can && len(lKeys) == 1 {
				_, leftIsTable := physLeft.(*ast.TableRef)
				_, rightIsTable := physRight.(*ast.TableRef)
				if leftIsTable && rightIsTable && isRegularTable(tables[leftStart]) && isRegularTable(tables[rightStart]) && !hashJoinFitsMemory(pagerForTable(tables[rightStart], mainPgr, attached)) {
					mergeLeftKey, mergeRightKey = lKeys[0], rKeys[0]
				}
			}
		}
		// 2. Try IndexLookup for the inner table (FULL JOIN excluded: it
		// needs all right rows, not just matching ones).
		if rightIt == nil && v.Type != ast.JoinFull {
			if tr, ok := physRight.(*ast.TableRef); ok {
				innerTbl := tables[*idx]
				il, err := chooseInnerIndexJoin(mainPgr, attached, innerTbl, *idx, offsets, v.On, params)
				if err != nil {
					return nil, err
				}
				if il != nil {
					*idx++
					rightIt = il
					_ = tr
				}
			}
		}
		if rightIt == nil && mergeLeftKey >= 0 {
			rightIt, err = buildFromItem(mainPgr, attached, physRight, tables, offsets, idx, params, cteScans, preferIndexJoin, rightWhere)
			if err != nil {
				return nil, err
			}
			aff := value.AffinityNone
			if affs := exec.HashJoinKeyAffinities(v.On); len(affs) > 0 {
				aff = affs[0]
			}
			leftSort := &exec.Sort{Child: leftIt, Keys: []exec.SortKey{{Eval: columnValueEvalWithAffinity(mergeLeftKey, aff)}}, Params: params}
			rightSort := &exec.Sort{Child: rightIt, Keys: []exec.SortKey{{Eval: columnValueEvalWithAffinity(mergeRightKey, aff)}}, Params: params}
			mj := exec.NewMergeJoin(leftSort, rightSort, mergeLeftKey, mergeRightKey)
			mj.SetKeyAffinity(aff)
			return mj, nil
		}
		// 3. Fall back to full table scan on right side.
		if rightIt == nil {
			rightIt, err = buildFromItem(mainPgr, attached, physRight, tables, offsets, idx, params, cteScans, preferIndexJoin, rightWhere)
			if err != nil {
				return nil, err
			}
		}

		pred, err := exec.Compile(v.On)
		if err != nil {
			return nil, err
		}
		fullOuter := v.Type == ast.JoinFull
		leftOuter := v.Type == ast.JoinLeft || v.Type == ast.JoinRight || fullOuter
		return exec.NewNestedLoopJoin(leftIt, rightIt, pred, leftOuter, fullOuter, params), nil
	case *ast.ParenJoinRef:
		return buildFromItem(mainPgr, attached, v.Inner, tables, offsets, idx, params, cteScans, preferIndexJoin, where)
	}
	return nil, fmt.Errorf("driver: unsupported FromItem %T", fi)
}

// limitIsSmall identifies a conservative case where probing an indexed inner
// side is preferable to building a full hash table. Parameterized or complex
// LIMIT expressions remain on the existing cost-neutral plan path.
func limitIsSmall(e ast.Expr) bool {
	lit, ok := e.(*ast.Literal)
	return ok && lit.Kind == ast.LitInt && lit.Int >= 0 && lit.Int <= 64
}

func columnValueEval(index int) exec.Eval {
	return columnValueEvalWithAffinity(index, value.AffinityNone)
}

func columnValueEvalWithAffinity(index int, aff value.Affinity) exec.Eval {
	return func(row *exec.Row, _ *exec.EvalContext) (format.Value, error) {
		if index < 0 || index >= len(row.Values) {
			return format.Value{Kind: format.ValueNull}, nil
		}
		v := row.Values[index]
		if aff != value.AffinityNone && aff != value.AffinityBlob {
			v = value.ApplyAffinity(v, aff)
		}
		return v, nil
	}
}

// hashJoinFitsMemory keeps the disk-backed HashJoin path within a small,
// deterministic working-set cap until it has an external/spilling build
// implementation.  Direct-write databases preserve their existing behavior.
func hashJoinFitsMemory(pgr pager.Pager) bool {
	if dw, ok := pgr.(pager.DirectWriter); ok && dw.IsDirectWrite() {
		return true
	}
	const maxFileHashJoinBytes = 8 << 20
	pages, err := pgr.PageCount(context.Background())
	if err != nil {
		return false
	}
	return uint64(pages)*uint64(pgr.PageSize()) <= maxFileHashJoinBytes
}

func isRegularTable(tbl *analyzer.Table) bool {
	return tbl != nil && !tbl.Virtual && tbl.CTEQuery == nil && len(tbl.Values) == 0 && tbl.RootPage != 0
}

// chooseInnerIndexJoin looks for an equality-prefix on the inner table's
// indexes where each RHS is an expression that references only OUTER
// columns (SlotIndex < offsets[innerIdx]) — i.e. it can be evaluated
// against the outer row alone. Returns a param-bound IndexLookup on
// success (with OuterRow to be set per outer tuple by NestedLoopJoin), or
// nil to fall back to TableScan.
//
// The full ON expression is still evaluated as the join predicate over
// the concatenated row, so any residual (non-equality) part of ON keeps
// working; there's no correctness hazard from a partial-prefix hit.
type innerEq struct {
	rhs  ast.Expr
	coll string
}

func effectiveCollation(c string) string {
	if c == "" {
		return "BINARY"
	}
	return strings.ToUpper(c)
}

func indexKeyCollation(tbl *analyzer.Table, idx *analyzer.Index, pos int) string {
	if pos < len(idx.Keys) && idx.Keys[pos].Collate != "" {
		return effectiveCollation(idx.Keys[pos].Collate)
	}
	if pos < len(idx.Columns) {
		if col := idx.Columns[pos]; col >= 0 && col < len(tbl.Columns) {
			return effectiveCollation(tbl.Columns[col].Collation)
		}
	}
	return "BINARY"
}

func exprAffinityAndCollation(e ast.Expr) (analyzer.Affinity, string) {
	for {
		if p, ok := e.(*ast.ParenExpr); ok {
			e = p.Expr
			continue
		}
		if c, ok := e.(*ast.CollateExpr); ok {
			aff, _ := exprAffinityAndCollation(c.Expr)
			return aff, c.Name
		}
		break
	}
	if cr, ok := e.(*ast.ColumnRef); ok && cr.Resolved != nil {
		return analyzer.Affinity(cr.Resolved.Affinity), cr.Resolved.Collation
	}
	return analyzer.AffinityNone, ""
}

func comparisonCollation(l, r ast.Expr) string {
	_, lc := exprAffinityAndCollation(l)
	_, rc := exprAffinityAndCollation(r)
	if lc != "" {
		return effectiveCollation(lc)
	}
	return effectiveCollation(rc)
}

func isNumericAff(a analyzer.Affinity) bool {
	return a == analyzer.AffinityInteger || a == analyzer.AffinityReal || a == analyzer.AffinityNumeric
}

func indexJoinAffinityCompatible(innerAff, outerAff analyzer.Affinity) bool {
	if isNumericAff(outerAff) && !isNumericAff(innerAff) {
		return false
	}
	if outerAff == analyzer.AffinityText && innerAff != analyzer.AffinityText && !isNumericAff(innerAff) {
		return false
	}
	return true
}

func applyColumnAffinityEval(ev exec.Eval, aff analyzer.Affinity) exec.Eval {
	if aff == analyzer.AffinityNone || aff == analyzer.AffinityBlob {
		return ev
	}
	return func(row *exec.Row, params *exec.EvalContext) (format.Value, error) {
		v, err := ev(row, params)
		if err != nil {
			return format.Value{}, err
		}
		return value.ApplyAffinity(v, aff), nil
	}
}

func chooseInnerIndexJoin(mainPgr pager.Pager, attached map[string]*attachedDB, innerTbl *analyzer.Table, innerIdx int, offsets []int, on ast.Expr, params *exec.EvalContext) (*exec.IndexLookup, error) {
	if len(innerTbl.Indexes) == 0 || on == nil {
		return nil, nil
	}
	innerBase := offsets[innerIdx]
	innerEnd := innerBase + len(innerTbl.Columns)

	// Extract equalities from ON where one side is a bare inner column
	// and the other side has no references INTO the inner slot range.
	// eqByCol maps innerColIdx → innerEq{rhs, coll}.
	eqByCol := map[int]innerEq{}
	for _, conj := range splitAnd(on) {
		bo, ok := conj.(*ast.BinaryOp)
		if !ok || bo.Op != "=" {
			continue
		}
		if col, rhs, ok := matchInnerOuterEq(bo, innerBase, innerEnd); ok {
			outerAff, _ := exprAffinityAndCollation(rhs)
			if !indexJoinAffinityCompatible(innerTbl.Columns[col].Affinity, outerAff) {
				continue
			}
			// If multiple equalities pin the same column, the earlier one
			// wins (both must hold anyway; picking one is fine).
			if _, seen := eqByCol[col]; !seen {
				eqByCol[col] = innerEq{rhs: rhs, coll: comparisonCollation(bo.Left, bo.Right)}
			}
		}
	}
	if len(eqByCol) == 0 {
		return nil, nil
	}

	// Pick the index with the longest matching leftmost prefix.
	var bestIdx *analyzer.Index
	var bestPrefix int
	for _, idx := range innerTbl.Indexes {
		if idx.RootPage == 0 || !indexSupportsRawEqualityLookup(idx, innerTbl) {
			continue
		}
		n := 0
		for pos, col := range idx.Columns {
			eq, ok := eqByCol[col]
			if !ok || indexKeyCollation(innerTbl, idx, pos) != eq.coll {
				break
			}
			n++
		}
		if n > bestPrefix {
			bestPrefix = n
			bestIdx = idx
		}
	}
	if bestIdx == nil {
		return nil, nil
	}

	// Compile the RHS Evals for the chosen prefix. Compile against the
	// OUTER-row layout: the joined-row layout at Open time, but only
	// slots < innerBase will be read. NestedLoopJoin injects the current
	// left row via SetOuterRow before each Open.
	prefixEvals := make([]exec.Eval, bestPrefix)
	for i := 0; i < bestPrefix; i++ {
		col := bestIdx.Columns[i]
		ev, err := exec.Compile(eqByCol[col].rhs)
		if err != nil {
			return nil, err
		}
		prefixEvals[i] = applyColumnAffinityEval(ev, innerTbl.Columns[col].Affinity)
	}

	colNames := make([]string, len(innerTbl.Columns))
	for i, c := range innerTbl.Columns {
		colNames[i] = c.Name
	}
	// Route to correct pager for attached tables.
	pgr := pagerForTable(innerTbl, mainPgr, attached)
	il := exec.NewIndexLookup(pgr,
		pager.PageNo(bestIdx.RootPage), pager.PageNo(innerTbl.RootPage),
		colNames, prefixEvals)
	il.Table = innerTbl
	il.Index = bestIdx
	if analyzer.HasRowID(innerTbl) {
		il.ConfigureRowID(analyzer.RowIDAlias(innerTbl))
	}
	il.Params = params
	return il, nil
}

// matchInnerOuterEq examines a `=` BinaryOp for the shape
// `<inner column> = <outer expr>` (either side ordering allowed) and
// returns (innerColIdx, outerExpr, true) on match. innerBase / innerEnd
// bracket the inner table's SlotIndex range.
func matchInnerOuterEq(bo *ast.BinaryOp, innerBase, innerEnd int) (int, ast.Expr, bool) {
	tryPair := func(l, r ast.Expr) (int, ast.Expr, bool) {
		cr, ok := l.(*ast.ColumnRef)
		if !ok || cr.Resolved == nil || cr.Resolved.Outer || cr.Resolved.ColIndex < 0 {
			return 0, nil, false
		}
		slot := cr.Resolved.SlotIndex
		if slot < innerBase || slot >= innerEnd {
			return 0, nil, false // l is not an inner-side column
		}
		if !exprSlotBelow(r, innerBase) {
			return 0, nil, false // r references inner or later slots
		}
		return cr.Resolved.ColIndex, r, true
	}
	if col, rhs, ok := tryPair(bo.Left, bo.Right); ok {
		return col, rhs, true
	}
	if col, rhs, ok := tryPair(bo.Right, bo.Left); ok {
		return col, rhs, true
	}
	return 0, nil, false
}

// exprSlotBelow reports whether every ColumnRef in e has SlotIndex < base.
// Non-column exprs (literals / params / deterministic function calls with only
// such leaves) trivially satisfy the predicate.
func exprSlotBelow(e ast.Expr, base int) bool {
	switch v := e.(type) {
	case nil, *ast.Literal, *ast.Param:
		return true
	case *ast.ColumnRef:
		return v.Resolved != nil && !v.Resolved.Outer && v.Resolved.SlotIndex >= 0 && v.Resolved.SlotIndex < base
	case *ast.UnaryOp:
		return exprSlotBelow(v.Expr, base)
	case *ast.BinaryOp:
		return exprSlotBelow(v.Left, base) && exprSlotBelow(v.Right, base)
	case *ast.IsNullExpr:
		return exprSlotBelow(v.Expr, base)
	case *ast.InListExpr:
		if !exprSlotBelow(v.Expr, base) {
			return false
		}
		for _, x := range v.Values {
			if !exprSlotBelow(x, base) {
				return false
			}
		}
		return true
	case *ast.LikeExpr:
		return exprSlotBelow(v.Expr, base) && exprSlotBelow(v.Pattern, base) && exprSlotBelow(v.Escape, base)
	case *ast.ParenExpr:
		return exprSlotBelow(v.Expr, base)
	case *ast.FuncCall:
		if v.Star || v.Over != nil || v.Filter != nil || (v.Name != "" && !exec.IsDeterministicScalar(v.Name)) {
			return false
		}
		for _, a := range v.Args {
			if !exprSlotBelow(a, base) {
				return false
			}
		}
		return true
	}
	return false
}

func chooseIndexLookup(tbl *analyzer.Table, where ast.Expr, params *exec.EvalContext) (
	*analyzer.Index, []exec.Eval, ast.Expr, error) {
	if len(tbl.Indexes) == 0 || where == nil {
		return nil, nil, where, nil
	}
	conjuncts := splitAnd(where)
	var eqs []eqPred
	for i, c := range conjuncts {
		colIdx, rhs, coll, ok := matchColumnEquality(c)
		if !ok {
			continue
		}
		eqs = append(eqs, eqPred{conjIdx: i, colIdx: colIdx, rhs: rhs, coll: coll})
	}
	if len(eqs) == 0 {
		return nil, nil, where, nil
	}

	// Pick the index whose leftmost N columns are all covered by an
	// equality predicate with matching collation. Maximise N; ties broken
	// by index order.
	var bestIdx *analyzer.Index
	var bestPrefix []eqPred
	for _, idx := range tbl.Indexes {
		if !indexSupportsEqualityLookup(idx, tbl, where) {
			continue
		}
		var prefix []eqPred
		for pos, idxCol := range idx.Columns {
			keyColl := indexKeyCollation(tbl, idx, pos)
			match := -1
			for k, eq := range eqs {
				if usedConjunct(prefix, eq.conjIdx) {
					continue
				}
				if eq.colIdx == idxCol && eq.coll == keyColl {
					match = k
					break
				}
			}
			if match < 0 {
				break
			}
			prefix = append(prefix, eqs[match])
		}
		if len(prefix) > len(bestPrefix) {
			bestIdx = idx
			bestPrefix = prefix
		}
	}
	if bestIdx == nil || len(bestPrefix) == 0 {
		return nil, nil, where, nil
	}

	prefixEvals := make([]exec.Eval, len(bestPrefix))
	for i, p := range bestPrefix {
		ev, err := exec.Compile(p.rhs)
		if err != nil {
			return nil, nil, nil, err
		}
		if p.colIdx >= 0 && p.colIdx < len(tbl.Columns) {
			ev = applyColumnAffinityEval(ev, tbl.Columns[p.colIdx].Affinity)
		}
		prefixEvals[i] = ev
	}

	consumed := map[int]bool{}
	for _, p := range bestPrefix {
		consumed[p.conjIdx] = true
	}
	var residual ast.Expr
	for i, c := range conjuncts {
		if consumed[i] {
			continue
		}
		residual = andCombine(residual, c)
	}
	return bestIdx, prefixEvals, residual, nil
}

func indexSupportsRawEqualityLookup(index *analyzer.Index, table *analyzer.Table) bool {
	return indexSupportsEqualityLookup(index, table, nil)
}

func indexSupportsEqualityLookup(index *analyzer.Index, table *analyzer.Table, where ast.Expr) bool {
	for _, key := range index.Keys {
		if key.Column == "" && key.Expr != nil {
			return false
		}
	}
	if index.Where == nil {
		return true
	}
	// Partial indexes are usable only when the query WHERE implies the
	// index predicate. We accept a conservative structural subset: every
	// top-level AND conjunct of the index WHERE also appears in the query.
	if where == nil {
		return false
	}
	return whereImplies(where, index.Where)
}

func whereImplies(query, required ast.Expr) bool {
	queryConjuncts := splitAnd(query)
	for _, need := range splitAnd(required) {
		found := false
		for _, have := range queryConjuncts {
			if exprStructurallyEqual(have, need) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func exprStructurallyEqual(a, b ast.Expr) bool {
	if a == nil || b == nil {
		return a == b
	}
	switch left := a.(type) {
	case *ast.ParenExpr:
		return exprStructurallyEqual(left.Expr, b)
	}
	switch right := b.(type) {
	case *ast.ParenExpr:
		return exprStructurallyEqual(a, right.Expr)
	}
	switch left := a.(type) {
	case *ast.ColumnRef:
		right, ok := b.(*ast.ColumnRef)
		if !ok {
			return false
		}
		if (left.Resolved != nil && (left.Resolved.Outer || left.Resolved.TableIndex != 0)) ||
			(right.Resolved != nil && (right.Resolved.Outer || right.Resolved.TableIndex != 0)) {
			return false
		}
		return strings.EqualFold(left.Column, right.Column)
	case *ast.Literal:
		right, ok := b.(*ast.Literal)
		if !ok || left.Kind != right.Kind {
			return false
		}
		return left.Int == right.Int && left.Float == right.Float && left.Str == right.Str
	case *ast.UnaryOp:
		right, ok := b.(*ast.UnaryOp)
		return ok && left.Op == right.Op && exprStructurallyEqual(left.Expr, right.Expr)
	case *ast.BinaryOp:
		right, ok := b.(*ast.BinaryOp)
		if !ok || left.Op != right.Op {
			return false
		}
		if exprStructurallyEqual(left.Left, right.Left) && exprStructurallyEqual(left.Right, right.Right) {
			return true
		}
		// Commute AND/OR/= comparisons.
		if left.Op == "=" || left.Op == "AND" || left.Op == "OR" {
			return exprStructurallyEqual(left.Left, right.Right) && exprStructurallyEqual(left.Right, right.Left)
		}
		return false
	default:
		return false
	}
}

func usedConjunct(prefix []eqPred, idx int) bool {
	for _, p := range prefix {
		if p.conjIdx == idx {
			return true
		}
	}
	return false
}

// splitAnd flattens nested ast.BinaryOp{Op:"AND"} into a list of
// conjuncts.
func splitAnd(e ast.Expr) []ast.Expr {
	if e == nil {
		return nil
	}
	if p, ok := e.(*ast.ParenExpr); ok {
		return splitAnd(p.Expr)
	}
	if b, ok := e.(*ast.BinaryOp); ok && b.Op == "AND" {
		return append(splitAnd(b.Left), splitAnd(b.Right)...)
	}
	return []ast.Expr{e}
}

func andCombine(a, b ast.Expr) ast.Expr {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &ast.BinaryOp{Op: "AND", Left: a, Right: b}
}

// matchColumnEquality recognises `col = const-like` (or its mirror) and
// returns the column ordinal, RHS expression, and effective comparison
// collation. const-like means "doesn't reference a column and is deterministic"
// (literal / param / deterministic arithmetic over those).
func matchColumnEquality(e ast.Expr) (colIdx int, rhs ast.Expr, coll string, ok bool) {
	if p, ok := e.(*ast.ParenExpr); ok {
		return matchColumnEquality(p.Expr)
	}
	b, isBinary := e.(*ast.BinaryOp)
	if !isBinary || b.Op != "=" {
		return 0, nil, "", false
	}
	coll = comparisonCollation(b.Left, b.Right)
	lc, lOk := bareColumn(b.Left)
	if lOk && noColumnRefs(b.Right) {
		return lc, b.Right, coll, true
	}
	rc, rOk := bareColumn(b.Right)
	if rOk && noColumnRefs(b.Left) {
		return rc, b.Left, coll, true
	}
	return 0, nil, "", false
}

func bareColumn(e ast.Expr) (int, bool) {
	if p, ok := e.(*ast.ParenExpr); ok {
		return bareColumn(p.Expr)
	}
	cr, ok := e.(*ast.ColumnRef)
	if !ok || cr.Resolved == nil || cr.Resolved.Outer || cr.Resolved.ColIndex < 0 {
		return 0, false
	}
	return cr.Resolved.ColIndex, true
}

// noColumnRefs reports whether e references no ColumnRef anywhere and calls
// only deterministic functions; safe to evaluate at index-prefix build time.
func noColumnRefs(e ast.Expr) bool {
	switch v := e.(type) {
	case nil, *ast.Literal, *ast.Param:
		return true
	case *ast.ColumnRef:
		return false
	case *ast.UnaryOp:
		return noColumnRefs(v.Expr)
	case *ast.BinaryOp:
		return noColumnRefs(v.Left) && noColumnRefs(v.Right)
	case *ast.IsNullExpr:
		return noColumnRefs(v.Expr)
	case *ast.InListExpr:
		if !noColumnRefs(v.Expr) {
			return false
		}
		for _, x := range v.Values {
			if !noColumnRefs(x) {
				return false
			}
		}
		return true
	case *ast.LikeExpr:
		return noColumnRefs(v.Expr) && noColumnRefs(v.Pattern) && noColumnRefs(v.Escape)
	case *ast.ParenExpr:
		return noColumnRefs(v.Expr)
	case *ast.FuncCall:
		if v.Star || v.Over != nil || v.Filter != nil || !exec.IsDeterministicScalar(v.Name) {
			return false
		}
		for _, a := range v.Args {
			if !noColumnRefs(a) {
				return false
			}
		}
		return true
	}
	return false
}

// buildAggPipeline assembles HashAggregate + (Having) + Project for an
// aggregating SELECT. The HashAggregate emits rows shaped
// `[group keys..., agg results...]`; HavingFilter / Project read from
// that fixed layout.
func buildAggPipeline(child exec.Iterator, a *analyzer.Analyzed, params *exec.EvalContext) (exec.Iterator, error) {
	// 1. Compile GROUP BY expressions (over the input row layout, which
	// is the table column layout).
	groupKeys := make([]exec.Eval, len(a.GroupBy))
	for i, g := range a.GroupBy {
		ev, err := exec.Compile(g)
		if err != nil {
			return nil, err
		}
		groupKeys[i] = ev
	}

	// 2. Walk the projection + HAVING for aggregate calls; deduplicate
	// by structural identity (pointer) so the same FuncCall referenced
	// twice in the SELECT list shares one accumulator.
	var aggSpecs []exec.AggSpec
	aggIndex := map[ast.Expr]int{}
	collect := func(fc *ast.FuncCall) (int, error) {
		if idx, ok := aggIndex[fc]; ok {
			return idx, nil
		}
		spec, err := makeAggSpec(fc, a.Sources)
		if err != nil {
			return 0, err
		}
		idx := len(aggSpecs)
		aggSpecs = append(aggSpecs, spec)
		aggIndex[fc] = idx
		return idx, nil
	}
	// First pass: walk every project expr + HAVING to gather aggregates.
	var walk func(ast.Expr) error
	walkAll := func(es ...ast.Expr) error {
		for _, item := range es {
			if err := walk(item); err != nil {
				return err
			}
		}
		return nil
	}
	walk = func(e ast.Expr) error {
		switch v := e.(type) {
		case nil:
			return nil
		case *ast.FuncCall:
			if v.Over != nil {
				// Window aggregate: computed by WindowSort, not the
				// HashAggregate.
				return nil
			}
			if analyzer.IsAggregateFunc(v.Name) && !analyzer.IsScalarMinMax(v.Name, len(v.Args)) {
				_, err := collect(v)
				return err
			}
			return walkAll(v.Args...)
		case *ast.UnaryOp:
			return walk(v.Expr)
		case *ast.BinaryOp:
			return walkAll(v.Left, v.Right)
		case *ast.IsNullExpr:
			return walk(v.Expr)
		case *ast.IsDistinctFromExpr:
			return walkAll(v.Left, v.Right)
		case *ast.InListExpr:
			if err := walk(v.Expr); err != nil {
				return err
			}
			return walkAll(v.Values...)
		case *ast.BetweenExpr:
			return walkAll(v.Expr, v.Lower, v.Upper)
		case *ast.LikeExpr:
			return walkAll(v.Expr, v.Pattern, v.Escape)
		case *ast.MatchExpr:
			return walkAll(v.Expr, v.Pattern)
		case *ast.CaseExpr:
			if err := walk(v.CaseExpr); err != nil {
				return err
			}
			for i := range v.Whens {
				if err := walkAll(v.Whens[i].When, v.Whens[i].Then); err != nil {
					return err
				}
			}
			return walk(v.Else)
		case *ast.CollateExpr:
			return walk(v.Expr)
		case *ast.RowExpr:
			return walkAll(v.Values...)
		case *ast.ParenExpr:
			return walk(v.Expr)
		}
		return nil
	}
	for _, rc := range a.OutputCols {
		if err := walk(rc.Expr); err != nil {
			return nil, err
		}
	}
	// ORDER BY may reference aggregate calls directly (e.g. ORDER BY
	// sum(v)); collect them so compileOverAgg can resolve the slot.
	for _, ot := range a.Stmt.OrderBy {
		if err := walk(ot.Expr); err != nil {
			return nil, err
		}
	}
	if a.Having != nil {
		if err := walk(a.Having); err != nil {
			return nil, err
		}
	}

	// Window functions in an aggregate query are computed over the already
	// WHERE-filtered input rows BEFORE aggregation; the aggregate collapse
	// keeps the first row's window values (SQLite semantics).
	winSlot := map[*ast.FuncCall]int{}
	preAgg := child
	if hasWindowCalls(a) {
		var err error
		preAgg, winSlot, err = buildWindowChains(preAgg, a, params)
		if err != nil {
			return nil, err
		}
	}

	groupColls := make([]value.Collation, len(a.GroupBy))
	for i, g := range a.GroupBy {
		groupColls[i] = value.Collation(resolveCollation(g, a.Sources))
	}
	agg := &exec.HashAggregate{
		Child:         preAgg,
		GroupKeys:     groupKeys,
		KeyCollations: groupColls,
		Aggs:          aggSpecs,
		Params:        params,
		NoGroupBy:     len(a.GroupBy) == 0,
	}

	// 3. HAVING: compiled against the post-aggregate row layout
	// `[group keys..., agg results...]`. Use compileOverAgg.
	var post exec.Iterator = agg
	if a.Having != nil {
		havEval, err := compileOverAgg(a.Having, a.GroupBy, aggIndex, len(a.GroupBy), len(a.GroupBy)+len(aggSpecs), winSlot)
		if err != nil {
			return nil, err
		}
		post = &exec.Filter{Child: post, Pred: havEval, Params: params}
	}

	// 4. ORDER BY: compiled against the post-aggregate row layout via
	// compileOverAgg (same as HAVING / SELECT). Runs BEFORE Project so
	// ORDER BY can reference agg slots / group keys directly. Project
	// then produces the final output row in the caller's schema.
	if len(a.Stmt.OrderBy) > 0 {
		keys := make([]exec.SortKey, len(a.Stmt.OrderBy))
		for i, ot := range a.Stmt.OrderBy {
			ev, err := compileOverAgg(ot.Expr, a.GroupBy, aggIndex, len(a.GroupBy), len(a.GroupBy)+len(aggSpecs), winSlot)
			if err != nil {
				return nil, err
			}
			keys[i] = exec.SortKey{
				Eval:       ev,
				Desc:       ot.Desc,
				NullsFirst: ot.NullsFirst,
				NullsSet:   ot.NullsSet,
				Collation:  resolveCollation(ot.Expr, a.Sources),
			}
		}
		post = &exec.Sort{Child: post, Keys: keys, Params: params}
	}

	// 5. Project the SELECT list against the post-agg layout.
	exprs := make([]exec.Eval, len(a.OutputCols))
	for i, rc := range a.OutputCols {
		ev, err := compileOverAgg(rc.Expr, a.GroupBy, aggIndex, len(a.GroupBy), len(a.GroupBy)+len(aggSpecs), winSlot)
		if err != nil {
			return nil, err
		}
		exprs[i] = ev
	}
	return &exec.Project{
		Child:   post,
		Exprs:   exprs,
		Params:  params,
		Outputs: &exec.Schema{Names: a.OutputNames},
	}, nil
}

// makeAggSpec turns an aggregate FuncCall into the exec-layer spec.
func makeAggSpec(fc *ast.FuncCall, sources []*analyzer.Table) (exec.AggSpec, error) {
	var filterEval exec.Eval
	if fc.Filter != nil {
		var err error
		filterEval, err = exec.Compile(fc.Filter)
		if err != nil {
			return exec.AggSpec{}, err
		}
	}
	switch fc.Name {
	case "COUNT":
		if fc.Star {
			return exec.AggSpec{Kind: exec.AggCountStar, FilterEval: filterEval}, nil
		}
		argEval, err := exec.Compile(fc.Args[0])
		if err != nil {
			return exec.AggSpec{}, err
		}
		return exec.AggSpec{Kind: exec.AggCount, ArgEval: argEval, Distinct: fc.Distinct, FilterEval: filterEval}, nil
	case "SUM", "AVG", "MIN", "MAX", "TOTAL", "GROUP_CONCAT", "STRING_AGG",
		"JSON_GROUP_ARRAY", "JSON_GROUP_OBJECT", "JSONB_GROUP_ARRAY", "JSONB_GROUP_OBJECT":
		argEval, err := exec.Compile(fc.Args[0])
		if err != nil {
			return exec.AggSpec{}, err
		}
		var k exec.AggKind
		specJsonBlob := false
		switch fc.Name {
		case "SUM":
			k = exec.AggSum
		case "AVG":
			k = exec.AggAvg
		case "MIN":
			k = exec.AggMin
		case "MAX":
			k = exec.AggMax
		case "TOTAL":
			k = exec.AggTotal
		case "GROUP_CONCAT":
			k = exec.AggGroupConcat
		case "STRING_AGG":
			// string_agg(x, sep) is group_concat with a mandatory
			// separator.
			k = exec.AggGroupConcat
		case "JSON_GROUP_ARRAY", "JSONB_GROUP_ARRAY":
			k = exec.AggJsonGroupArray
			specJsonBlob = fc.Name == "JSONB_GROUP_ARRAY"
		case "JSON_GROUP_OBJECT", "JSONB_GROUP_OBJECT":
			k = exec.AggJsonGroupObject
			specJsonBlob = fc.Name == "JSONB_GROUP_OBJECT"
		}
		distinct := fc.Distinct && (k == exec.AggSum || k == exec.AggAvg || k == exec.AggTotal ||
			k == exec.AggGroupConcat || k == exec.AggJsonGroupArray)
		spec := exec.AggSpec{Kind: k, ArgEval: argEval, Distinct: distinct, FilterEval: filterEval, JsonBlob: specJsonBlob}
		if k == exec.AggGroupConcat && len(fc.Args) == 2 {
			spec.SeparatorEval, err = exec.Compile(fc.Args[1])
			if err != nil {
				return exec.AggSpec{}, err
			}
		}
		if k == exec.AggJsonGroupObject {
			if len(fc.Args) != 2 {
				return exec.AggSpec{}, fmt.Errorf("wrong number of arguments to function %s()", fc.Name)
			}
			spec.ArgEval2, err = exec.Compile(fc.Args[1])
			if err != nil {
				return exec.AggSpec{}, err
			}
		}
		for _, ot := range fc.OrderBy {
			ke, err := exec.Compile(ot.Expr)
			if err != nil {
				return exec.AggSpec{}, err
			}
			spec.OrderBy = append(spec.OrderBy, ke)
			spec.OrderDesc = append(spec.OrderDesc, ot.Desc)
			spec.OrderNullsFirst = append(spec.OrderNullsFirst, ot.NullsFirst)
			spec.OrderNullsSet = append(spec.OrderNullsSet, ot.NullsSet)
			spec.OrderCollations = append(spec.OrderCollations, resolveCollation(ot.Expr, sources))
		}
		return spec, nil
	}
	return exec.AggSpec{}, fmt.Errorf("driver: unsupported aggregate %s", fc.Name)
}

// compileOverAgg turns an expression that references either a GROUP BY
// member or an aggregate result into an Eval against the HashAggregate's
// `[group keys..., agg results..., first-row values...]` row layout.
// nGroup is the GROUP BY length (== offset where aggregates start);
// firstBase is the offset of the hidden first-row values (bare-column
// support for SQLite 3.47+ aggregate semantics).
func compileOverAgg(e ast.Expr, groupBy []ast.Expr, aggIndex map[ast.Expr]int, nGroup, firstBase int, winSlot map[*ast.FuncCall]int) (exec.Eval, error) {
	if e == nil {
		return nil, nil
	}
	rewritten, err := rewriteOverAgg(e, groupBy, aggIndex, nGroup, firstBase, winSlot)
	if err != nil {
		return nil, err
	}
	return exec.Compile(rewritten)
}

// rewriteOverAgg clones an expression tree while remapping GROUP BY matches,
// aggregate calls, window calls, and bare column references to their slots in
// the HashAggregate output row, then delegates full expression compilation to
// exec.Compile.
func rewriteOverAgg(e ast.Expr, groupBy []ast.Expr, aggIndex map[ast.Expr]int, nGroup, firstBase int, winSlot map[*ast.FuncCall]int) (ast.Expr, error) {
	if e == nil {
		return nil, nil
	}
	if ce, ok := e.(*ast.CollateExpr); ok {
		inner, err := rewriteOverAgg(ce.Expr, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		return &ast.CollateExpr{Expr: inner, Name: ce.Name}, nil
	}
	for i, g := range groupBy {
		if exprIdentEq(e, g) {
			rc := &ast.ResolvedColumn{SlotIndex: i}
			cur := e
			for {
				p, ok := cur.(*ast.ParenExpr)
				if !ok {
					break
				}
				cur = p.Expr
			}
			if cr, ok := cur.(*ast.ColumnRef); ok && cr.Resolved != nil {
				rc.Affinity = cr.Resolved.Affinity
				rc.Collation = cr.Resolved.Collation
			}
			return &ast.ColumnRef{Column: "group", Resolved: rc}, nil
		}
	}
	switch v := e.(type) {
	case *ast.Literal, *ast.Param, *ast.ExistsExpr, *ast.InSubqueryExpr, *ast.SubqueryExpr:
		return v, nil
	case *ast.ParenExpr:
		return rewriteOverAgg(v.Expr, groupBy, aggIndex, nGroup, firstBase, winSlot)
	case *ast.FuncCall:
		if v.Over != nil {
			slot, ok := winSlot[v]
			if !ok {
				return nil, fmt.Errorf("driver: window %s missing from window chain", v.Name)
			}
			return &ast.ColumnRef{Column: v.Name, Resolved: &ast.ResolvedColumn{SlotIndex: firstBase + slot}}, nil
		}
		if analyzer.IsAggregateFunc(v.Name) && !analyzer.IsScalarMinMax(v.Name, len(v.Args)) {
			idx, ok := aggIndex[v]
			if !ok {
				return nil, fmt.Errorf("driver: aggregate %s missing from spec list", v.Name)
			}
			return &ast.ColumnRef{Column: v.Name, Resolved: &ast.ResolvedColumn{SlotIndex: nGroup + idx}}, nil
		}
		clone := *v
		clone.Args = make([]ast.Expr, len(v.Args))
		for i, a := range v.Args {
			rw, err := rewriteOverAgg(a, groupBy, aggIndex, nGroup, firstBase, winSlot)
			if err != nil {
				return nil, err
			}
			clone.Args[i] = rw
		}
		return &clone, nil
	case *ast.UnaryOp:
		inner, err := rewriteOverAgg(v.Expr, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		clone := *v
		clone.Expr = inner
		return &clone, nil
	case *ast.BinaryOp:
		left, err := rewriteOverAgg(v.Left, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		right, err := rewriteOverAgg(v.Right, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		clone := *v
		clone.Left = left
		clone.Right = right
		return &clone, nil
	case *ast.IsNullExpr:
		inner, err := rewriteOverAgg(v.Expr, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		clone := *v
		clone.Expr = inner
		return &clone, nil
	case *ast.IsDistinctFromExpr:
		left, err := rewriteOverAgg(v.Left, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		right, err := rewriteOverAgg(v.Right, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		clone := *v
		clone.Left = left
		clone.Right = right
		return &clone, nil
	case *ast.InListExpr:
		expr, err := rewriteOverAgg(v.Expr, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		vals := make([]ast.Expr, len(v.Values))
		for i, x := range v.Values {
			rw, err := rewriteOverAgg(x, groupBy, aggIndex, nGroup, firstBase, winSlot)
			if err != nil {
				return nil, err
			}
			vals[i] = rw
		}
		clone := *v
		clone.Expr = expr
		clone.Values = vals
		return &clone, nil
	case *ast.BetweenExpr:
		expr, err := rewriteOverAgg(v.Expr, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		lower, err := rewriteOverAgg(v.Lower, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		upper, err := rewriteOverAgg(v.Upper, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		clone := *v
		clone.Expr = expr
		clone.Lower = lower
		clone.Upper = upper
		return &clone, nil
	case *ast.LikeExpr:
		expr, err := rewriteOverAgg(v.Expr, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		pat, err := rewriteOverAgg(v.Pattern, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		esc, err := rewriteOverAgg(v.Escape, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		clone := *v
		clone.Expr = expr
		clone.Pattern = pat
		clone.Escape = esc
		return &clone, nil
	case *ast.MatchExpr:
		expr, err := rewriteOverAgg(v.Expr, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		pat, err := rewriteOverAgg(v.Pattern, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		clone := *v
		clone.Expr = expr
		clone.Pattern = pat
		return &clone, nil
	case *ast.CaseExpr:
		ce, err := rewriteOverAgg(v.CaseExpr, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		whens := make([]ast.CaseWhen, len(v.Whens))
		for i, w := range v.Whens {
			we, err := rewriteOverAgg(w.When, groupBy, aggIndex, nGroup, firstBase, winSlot)
			if err != nil {
				return nil, err
			}
			te, err := rewriteOverAgg(w.Then, groupBy, aggIndex, nGroup, firstBase, winSlot)
			if err != nil {
				return nil, err
			}
			whens[i] = ast.CaseWhen{When: we, Then: te}
		}
		el, err := rewriteOverAgg(v.Else, groupBy, aggIndex, nGroup, firstBase, winSlot)
		if err != nil {
			return nil, err
		}
		clone := *v
		clone.CaseExpr = ce
		clone.Whens = whens
		clone.Else = el
		return &clone, nil
	case *ast.RowExpr:
		vals := make([]ast.Expr, len(v.Values))
		for i, x := range v.Values {
			rw, err := rewriteOverAgg(x, groupBy, aggIndex, nGroup, firstBase, winSlot)
			if err != nil {
				return nil, err
			}
			vals[i] = rw
		}
		clone := *v
		clone.Values = vals
		return &clone, nil
	case *ast.ColumnRef:
		if v.Resolved != nil && v.Resolved.Outer {
			return v, nil
		}
		rc := &ast.ResolvedColumn{SlotIndex: firstBase}
		if v.Resolved != nil {
			rc.SlotIndex = firstBase + v.Resolved.SlotIndex
			rc.Affinity = v.Resolved.Affinity
			rc.Collation = v.Resolved.Collation
		}
		return &ast.ColumnRef{Table: v.Table, Column: v.Column, Resolved: rc}, nil
	}
	return nil, fmt.Errorf("driver: unsupported aggregate-context expr %T", e)
}

// exprIdentEq is a tiny structural comparator used to match a SELECT-list
// or HAVING expression against a GROUP BY entry. Currently only handles
// column refs (the common case) + parenthesised wrappers; everything
// else falls back to pointer equality, which is what
// analyzer.checkAggregateContext also assumes.
func exprIdentEq(a, b ast.Expr) bool {
	if a == b {
		return true
	}
	if pa, ok := a.(*ast.ParenExpr); ok {
		return exprIdentEq(pa.Expr, b)
	}
	if pb, ok := b.(*ast.ParenExpr); ok {
		return exprIdentEq(a, pb.Expr)
	}
	if ca, ok := a.(*ast.CollateExpr); ok {
		if cb, ok2 := b.(*ast.CollateExpr); ok2 {
			return ca.Name == cb.Name && exprIdentEq(ca.Expr, cb.Expr)
		}
		return exprIdentEq(ca.Expr, b)
	}
	if cb, ok := b.(*ast.CollateExpr); ok {
		return exprIdentEq(a, cb.Expr)
	}
	ca, oka := a.(*ast.ColumnRef)
	cb, okb := b.(*ast.ColumnRef)
	if oka && okb && ca.Resolved != nil && cb.Resolved != nil {
		return ca.Resolved.TableIndex == cb.Resolved.TableIndex &&
			ca.Resolved.ColIndex == cb.Resolved.ColIndex
	}
	// Fall back to rendered-text comparison so expressions like
	// `k % 2` in the SELECT list match the `k % 2` GROUP BY entry even
	// though the parser produced distinct AST nodes.
	return analyzer.ExprsIdentical(a, b)
}

// resolveOrderCollations looks up the collation for each ORDER BY term from
// source column definitions. If the term is a ColumnRef pointing to a source
// column with a collation, that collation is used. Otherwise empty string
// (BINARY) is returned.
func resolveOrderCollations(orderBy []ast.OrderTerm, sources []*analyzer.Table) []string {
	colls := make([]string, len(orderBy))
	for i, ot := range orderBy {
		colls[i] = resolveCollation(ot.Expr, sources)
	}
	return colls
}

// resolveCompoundOrderCollation resolves the collation for an ORDER BY term on
// a compound SELECT: an explicit COLLATE clause on the ORDER BY term wins,
// otherwise the leftmost compound member's output expression collation applies.
func resolveCompoundOrderCollation(e ast.Expr, slot int, members []*analyzer.Analyzed) string {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			break
		}
		e = p.Expr
	}
	if ce, ok := e.(*ast.CollateExpr); ok {
		return ce.Name
	}
	if len(members) > 0 && slot >= 0 && slot < len(members[0].OutputCols) {
		return resolveCollation(members[0].OutputCols[slot].Expr, members[0].Sources)
	}
	return ""
}

// resolveCollation returns the collation string for an expression from source
// columns. Only ColumnRef expressions resolve to a column's collation.
func resolveCollation(e ast.Expr, sources []*analyzer.Table) string {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			break
		}
		e = p.Expr
	}
	// An explicit COLLATE clause wins over the column's declared collation.
	if ce, ok := e.(*ast.CollateExpr); ok {
		return ce.Name
	}
	cr, ok := e.(*ast.ColumnRef)
	if !ok || cr.Resolved == nil {
		return ""
	}
	ti := cr.Resolved.TableIndex
	ci := cr.Resolved.ColIndex
	if ti < 0 || ti >= len(sources) {
		return ""
	}
	cols := sources[ti].Columns
	if ci < 0 || ci >= len(cols) {
		return ""
	}
	return cols[ci].Collation
}

func intOrZero(v format.Value) int64 {
	switch v.Kind {
	case format.ValueInt:
		return v.Int
	case format.ValueFloat:
		return int64(v.Float)
	}
	return 0
}

// constRowIter emits one row of compiled SELECT-list values for queries
// without a FROM (e.g. "SELECT 1, 'hi'").
type constRowIter struct {
	a       *analyzer.Analyzed
	params  *exec.EvalContext
	emitted bool
}

func (c *constRowIter) Schema() *exec.Schema { return &exec.Schema{Names: c.a.OutputNames} }

// DescribePlan renders the constant-row scan for EXPLAIN output, matching
// SQLite's documented "SCAN CONSTANT ROW" plan text.
func (c *constRowIter) DescribePlan() *exec.PlanNode {
	return &exec.PlanNode{Op: "SCAN", Detail: "CONSTANT ROW"}
}
func (c *constRowIter) Open(context.Context) error {
	// The iterator may be re-opened (e.g. a recursive CTE anchor inside
	// a nested-loop join); reset the emitted flag so the row is served
	// again.
	c.emitted = false
	return nil
}
func (c *constRowIter) Close(context.Context) error { return nil }
func (c *constRowIter) Next(context.Context) (*exec.Row, error) {
	if c.emitted {
		return nil, nil
	}
	c.emitted = true
	if c.a.Stmt.Where != nil {
		pred, err := exec.Compile(c.a.Stmt.Where)
		if err != nil {
			return nil, err
		}
		v, err := pred(nil, c.params)
		if err != nil {
			return nil, err
		}
		if v.Kind == format.ValueNull || !exec.IsTruthy(v) {
			return nil, nil
		}
	}
	out := &exec.Row{Values: make([]format.Value, len(c.a.OutputCols))}
	for i, rc := range c.a.OutputCols {
		ev, err := exec.Compile(rc.Expr)
		if err != nil {
			return nil, err
		}
		v, err := ev(nil, c.params)
		if err != nil {
			return nil, err
		}
		out.Values[i] = v
	}
	return out, nil
}

// prepareExistsSubqueries walks the WHERE, HAVING, SELECT list, GROUP BY,
// and ORDER BY expressions of the analyzed query to find ExistsExpr and
// InSubqueryExpr nodes. For each, it analyzes the subquery against cat,
// builds a sub-plan, wraps it in an exec.Eval, and stores that Eval in the
// node so that exec.Compile can use it.
func subPlanSchemaLen(p exec.Iterator) int {
	if p == nil || p.Schema() == nil {
		return 0
	}
	return len(p.Schema().Names)
}

func prepareExistsSubqueries(cat *analyzer.Catalog, mainPgr pager.Pager, attached map[string]*attachedDB, a *analyzer.Analyzed, params *exec.EvalContext) error {
	return prepareExistsSubqueriesVisited(cat, mainPgr, attached, a, params, map[*analyzer.Analyzed]bool{})
}

// prepareExistsSubqueriesVisited walks a query (and, recursively, any
// FROM-clause subqueries / CTEs) planning EXISTS, scalar and IN
// subqueries. visited guards the CTE table cycle: a recursive CTE
// appears as a source inside its own recursive term.
func prepareExistsSubqueriesVisited(cat *analyzer.Catalog, mainPgr pager.Pager, attached map[string]*attachedDB, a *analyzer.Analyzed, params *exec.EvalContext, visited map[*analyzer.Analyzed]bool) error {
	if a == nil || visited[a] {
		return nil
	}
	visited[a] = true
	// A compound has no single Stmt; each member is prepared separately.
	if a.Union != nil {
		for _, ma := range a.UnionMembers {
			if err := prepareExistsSubqueriesVisited(cat, mainPgr, attached, ma, params, visited); err != nil {
				return err
			}
		}
		for _, ot := range a.Union.OrderBy {
			if err := walkPrepareExists(ot.Expr, cat, mainPgr, attached, params, nil); err != nil {
				return err
			}
		}
		if err := walkPrepareExists(a.Union.Limit, cat, mainPgr, attached, params, nil); err != nil {
			return err
		}
		if err := walkPrepareExists(a.Union.Offset, cat, mainPgr, attached, params, nil); err != nil {
			return err
		}
		return nil
	}
	outer := &analyzer.OuterScope{Sources: a.Sources, Aliases: a.Aliases, Offsets: a.ColumnOffsets}
	if a.Stmt.Where != nil {
		if err := walkPrepareExists(a.Stmt.Where, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
	}
	if a.Stmt.Having != nil {
		if err := walkPrepareExists(a.Stmt.Having, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
	}
	// Also walk SELECT list.
	for _, rc := range a.OutputCols {
		if err := walkPrepareExists(rc.Expr, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
	}
	// Walk GROUP BY.
	for _, g := range a.GroupBy {
		if err := walkPrepareExists(g, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
	}
	// Walk ORDER BY.
	for _, ot := range a.Stmt.OrderBy {
		if err := walkPrepareExists(ot.Expr, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
	}
	if err := walkPrepareExists(a.Stmt.Limit, cat, mainPgr, attached, params, outer); err != nil {
		return err
	}
	if err := walkPrepareExists(a.Stmt.Offset, cat, mainPgr, attached, params, outer); err != nil {
		return err
	}
	// Walk FROM-clause VALUES rows; subqueries inside them get no outer
	// scope (SQLite rejects correlated references there).
	for _, src := range a.Sources {
		for _, row := range src.Values {
			for _, e := range row {
				if err := walkPrepareExists(e, cat, mainPgr, attached, params, nil); err != nil {
					return err
				}
			}
		}
	}
	// Walk FROM-clause subqueries (WITH CTEs, views, derived tables): their
	// EXISTS / scalar / IN subqueries are planned lazily when buildPlan
	// recurses into them, so prepare them here or the inner plan fails with
	// "ExistsExpr must be planned" and buildCteScans would swallow the error.
	for _, src := range a.Sources {
		if src.CTEAnalyzed != nil {
			if err := prepareExistsSubqueriesVisited(cat, mainPgr, attached, src.CTEAnalyzed, params, visited); err != nil {
				return err
			}
		}
		if src.CTERecursiveAnalyzed != nil {
			if err := prepareExistsSubqueriesVisited(cat, mainPgr, attached, src.CTERecursiveAnalyzed, params, visited); err != nil {
				return err
			}
		}
	}
	if a.Stmt.From != nil {
		if err := walkJoinOnExists(a.Stmt.From, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
	}

	return nil
}

func prepareSubqueryPlan(query ast.Query, analyzed *any, kind string, cat *analyzer.Catalog, mainPgr pager.Pager, attached map[string]*attachedDB, params *exec.EvalContext, outer *analyzer.OuterScope) (exec.Iterator, error) {
	if *analyzed == nil || outer != nil {
		subAnalyzed, err := analyzer.AnalyzeQueryOuter(query, cat, outer)
		if err != nil {
			return nil, fmt.Errorf("driver: in %s subquery: %w", kind, err)
		}
		*analyzed = subAnalyzed
	}
	subA := (*analyzed).(*analyzer.Analyzed)
	if err := prepareExistsSubqueries(cat, mainPgr, attached, subA, params); err != nil {
		return nil, err
	}
	subPlan, err := buildPlan(mainPgr, attached, subA, params, nil)
	if err != nil {
		return nil, fmt.Errorf("driver: building %s sub-plan: %w", kind, err)
	}
	return subPlan, nil
}

func walkPrepareExists(e ast.Expr, cat *analyzer.Catalog, mainPgr pager.Pager, attached map[string]*attachedDB, params *exec.EvalContext, outer *analyzer.OuterScope) error {
	switch v := e.(type) {
	case nil, *ast.Literal, *ast.Param, *ast.ColumnRef:
		return nil
	case *ast.ExistsExpr:
		subPlan, err := prepareSubqueryPlan(v.Query, &v.Analyzed, "EXISTS", cat, mainPgr, attached, params, outer)
		if err != nil {
			return err
		}
		v.Eval = exec.CompileExistsEval(subPlan, v.Not)
		return nil
	case *ast.SubqueryExpr:
		// Scalar subquery: plan it and evaluate the first column of the
		// first row at runtime (NULL for empty results).
		subPlan, err := prepareSubqueryPlan(v.Query, &v.Analyzed, "scalar", cat, mainPgr, attached, params, outer)
		if err != nil {
			return err
		}
		if subPlan.Schema() == nil || len(subPlan.Schema().Names) != 1 {
			return fmt.Errorf("sub-select returns %d columns - expected 1", subPlanSchemaLen(subPlan))
		}
		v.Eval = exec.CompileScalarSubqueryEval(subPlan)
		return nil
	case *ast.InSubqueryExpr:
		if err := walkPrepareExists(v.Expr, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		// SQLite 3.54.0+: DISTINCT on the RHS of IN is redundant unless
		// LIMIT/OFFSET changes which values survive.
		q := v.Query
		if sel, ok := q.(*ast.SelectStmt); ok && sel.Distinct && sel.Limit == nil && sel.Offset == nil {
			clone := *sel
			clone.Distinct = false
			q = &clone
		}
		analyzedPtr := &v.Analyzed
		if q != v.Query {
			var localAnalyzed any
			analyzedPtr = &localAnalyzed
		}
		subPlan, err := prepareSubqueryPlan(q, analyzedPtr, "IN", cat, mainPgr, attached, params, outer)
		if err != nil {
			return err
		}
		if subPlan.Schema() == nil || len(subPlan.Schema().Names) != 1 {
			return fmt.Errorf("sub-select returns %d columns - expected 1", subPlanSchemaLen(subPlan))
		}
		subA := (*analyzedPtr).(*analyzer.Analyzed)
		subAff := value.AffinityNone
		if affs := analyzer.ColumnAffinities(subA); len(affs) > 0 {
			subAff = value.Affinity(affs[0])
		}
		subColl := ""
		if colls := analyzer.OutputCollations(subA); len(colls) > 0 {
			subColl = colls[0]
		}
		v.Eval = exec.CompileInSubqueryEvalWithSemantics(v.Expr, subPlan, v.Not, subAff, subColl)
		return nil
	case *ast.UnaryOp:
		return walkPrepareExists(v.Expr, cat, mainPgr, attached, params, outer)
	case *ast.BinaryOp:
		if err := walkPrepareExists(v.Left, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		return walkPrepareExists(v.Right, cat, mainPgr, attached, params, outer)
	case *ast.IsNullExpr:
		return walkPrepareExists(v.Expr, cat, mainPgr, attached, params, outer)
	case *ast.IsDistinctFromExpr:
		if err := walkPrepareExists(v.Left, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		return walkPrepareExists(v.Right, cat, mainPgr, attached, params, outer)
	case *ast.InListExpr:
		if err := walkPrepareExists(v.Expr, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		for _, x := range v.Values {
			if err := walkPrepareExists(x, cat, mainPgr, attached, params, outer); err != nil {
				return err
			}
		}
		return nil
	case *ast.BetweenExpr:
		if err := walkPrepareExists(v.Expr, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		if err := walkPrepareExists(v.Lower, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		return walkPrepareExists(v.Upper, cat, mainPgr, attached, params, outer)
	case *ast.LikeExpr:
		if err := walkPrepareExists(v.Expr, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		if err := walkPrepareExists(v.Pattern, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		return walkPrepareExists(v.Escape, cat, mainPgr, attached, params, outer)
	case *ast.MatchExpr:
		if err := walkPrepareExists(v.Expr, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		return walkPrepareExists(v.Pattern, cat, mainPgr, attached, params, outer)
	case *ast.ParenExpr:
		return walkPrepareExists(v.Expr, cat, mainPgr, attached, params, outer)
	case *ast.CollateExpr:
		return walkPrepareExists(v.Expr, cat, mainPgr, attached, params, outer)
	case *ast.RowExpr:
		for _, x := range v.Values {
			if err := walkPrepareExists(x, cat, mainPgr, attached, params, outer); err != nil {
				return err
			}
		}
		return nil
	case *ast.CaseExpr:
		if err := walkPrepareExists(v.CaseExpr, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		for i := range v.Whens {
			if err := walkPrepareExists(v.Whens[i].When, cat, mainPgr, attached, params, outer); err != nil {
				return err
			}
			if err := walkPrepareExists(v.Whens[i].Then, cat, mainPgr, attached, params, outer); err != nil {
				return err
			}
		}
		return walkPrepareExists(v.Else, cat, mainPgr, attached, params, outer)
	case *ast.FuncCall:
		for _, a := range v.Args {
			if err := walkPrepareExists(a, cat, mainPgr, attached, params, outer); err != nil {
				return err
			}
		}
		if err := walkPrepareExists(v.Filter, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		for _, ot := range v.OrderBy {
			if err := walkPrepareExists(ot.Expr, cat, mainPgr, attached, params, outer); err != nil {
				return err
			}
		}
		if v.Over != nil {
			for _, p := range v.Over.PartitionBy {
				if err := walkPrepareExists(p, cat, mainPgr, attached, params, outer); err != nil {
					return err
				}
			}
			for _, ot := range v.Over.OrderBy {
				if err := walkPrepareExists(ot.Expr, cat, mainPgr, attached, params, outer); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return nil
}

// prepareExistsInExpr walks a standalone expression tree (e.g. DML WHERE)
// and prepares any ExistsExpr nodes by analyzing subqueries and building
// sub-plans. This is the expression-level counterpart of
// prepareExistsSubqueries which works on full Analyzed queries.
func prepareExistsInExpr(e ast.Expr, cat *analyzer.Catalog, mainPgr pager.Pager, attached map[string]*attachedDB, params *exec.EvalContext) error {
	if e == nil {
		return nil
	}
	return walkPrepareExists(e, cat, mainPgr, attached, params, nil)
}

// walkJoinOnExists walks the ON condition of a JOIN tree for ExistsExpr nodes.
func walkJoinOnExists(fi ast.FromItem, cat *analyzer.Catalog, mainPgr pager.Pager, attached map[string]*attachedDB, params *exec.EvalContext, outer *analyzer.OuterScope) error {
	switch v := fi.(type) {
	case *ast.JoinExpr:
		if v.On != nil {
			if err := walkPrepareExists(v.On, cat, mainPgr, attached, params, outer); err != nil {
				return err
			}
		}
		if err := walkJoinOnExists(v.Left, cat, mainPgr, attached, params, outer); err != nil {
			return err
		}
		if v.Right != nil {
			return walkJoinOnExists(v.Right, cat, mainPgr, attached, params, outer)
		}
	case *ast.ParenJoinRef:
		return walkJoinOnExists(v.Inner, cat, mainPgr, attached, params, outer)
	}
	return nil
}

// overClausesEqual reports whether two OVER clauses are equivalent for
// window function grouping purposes. Two OVER clauses are equivalent if
// they have the same PARTITION BY and ORDER BY terms.
func overClausesEqual(a, b *ast.OverClause) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.PartitionBy) != len(b.PartitionBy) {
		return false
	}
	for i := range a.PartitionBy {
		if !exprsEqual(a.PartitionBy[i], b.PartitionBy[i]) {
			return false
		}
	}
	if len(a.OrderBy) != len(b.OrderBy) {
		return false
	}
	for i := range a.OrderBy {
		oa := a.OrderBy[i]
		ob := b.OrderBy[i]
		if oa.Desc != ob.Desc || oa.NullsFirst != ob.NullsFirst || oa.NullsSet != ob.NullsSet {
			return false
		}
		if !exprsEqual(oa.Expr, ob.Expr) {
			return false
		}
	}
	return framesEqual(a.Frame, b.Frame)
}

// framesEqual compares two window frames structurally.
func framesEqual(a, b *ast.WindowFrame) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Mode != b.Mode || a.Exclude != b.Exclude {
		return false
	}
	if !frameBoundsEqual(&a.Start, &b.Start) || !frameBoundsEqual(&a.End, &b.End) {
		return false
	}
	return true
}

func frameBoundsEqual(a, b *ast.FrameBound) bool {
	if a.Kind != b.Kind {
		return false
	}
	if a.N == nil || b.N == nil {
		return a.N == b.N
	}
	return exprsEqual(a.N, b.N)
}

// exprsEqual does a structural equality check on two AST expression trees
// using reflect.DeepEqual, which correctly handles interface-typed children
// (Expr fields) by comparing their dynamic types and values rather than
// pointer addresses.
func exprsEqual(a, b ast.Expr) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.DeepEqual(a, b)
}

// collectVtabConstraints walks a WHERE expression and extracts simple
// `col = const` / `col IS const` / `col <op> const` terms for the
// virtual table's BestIndex hook. Only single-column references to the
// vtab's own columns with constant right sides are offered.
func collectVtabConstraints(tbl *analyzer.Table, sourceIndex int, where ast.Expr) vtab.IndexInfo {
	info := vtab.IndexInfo{}
	colIdx := make(map[string]int, len(tbl.Columns))
	for i, c := range tbl.Columns {
		colIdx[strings.ToLower(c.Name)] = i
	}
	var walk func(e ast.Expr)
	walk = func(e ast.Expr) {
		switch v := e.(type) {
		case *ast.BinaryOp:
			switch v.Op {
			case "=", "==", "IS", "<", "<=", ">", ">=":
				cr, ok := v.Left.(*ast.ColumnRef)
				if !ok || cr.Resolved == nil || cr.Resolved.Outer || cr.Resolved.TableIndex != sourceIndex {
					return
				}
				idx, ok := colIdx[strings.ToLower(cr.Column)]
				if !ok {
					return
				}
				lit, ok := v.Right.(*ast.Literal)
				if !ok {
					return
				}
				op := v.Op
				if op == "==" {
					op = "="
				}
				info.Constraints = append(info.Constraints, vtab.Constraint{
					Column: idx,
					Op:     op,
					Value:  exec.LitToValue(lit),
					Bound:  true,
				})
			case "AND":
				walk(v.Left)
				walk(v.Right)
			}
		}
	}
	if where != nil {
		walk(where)
	}
	info.Used = make([]bool, len(info.Constraints))
	info.OrderUsed = nil
	return info
}

// evalVtabMatches walks a WHERE expression and extracts `col MATCH
// pattern` terms targeting tbl, evaluating each pattern with the bound
// parameters at prepare time (SQLite evaluates FTS MATCH arguments when
// the statement is prepared). Column is -1 for a table-name MATCH (the
// hidden cursor-id column) and the declared column index otherwise.
func evalVtabMatches(tbl *analyzer.Table, sourceIndex int, where ast.Expr, params *exec.EvalContext) ([]vtab.MatchConstraint, error) {
	var matches []vtab.MatchConstraint
	var walk func(e ast.Expr) error
	walk = func(e ast.Expr) error {
		switch v := e.(type) {
		case *ast.MatchExpr:
			expr := v.Expr
			for {
				pe, ok := expr.(*ast.ParenExpr)
				if !ok {
					break
				}
				expr = pe.Expr
			}
			if cr, ok := expr.(*ast.ColumnRef); ok && cr.Resolved != nil && !cr.Resolved.Outer && cr.Resolved.TableIndex == sourceIndex {
				col := -1
				if cr.Resolved.ColIndex >= 0 && cr.Resolved.ColIndex < len(tbl.Columns) {
					col = cr.Resolved.ColIndex
				}
				pat, err := exec.Compile(v.Pattern)
				if err != nil {
					return err
				}
				pv, err := pat(nil, params)
				if err != nil {
					return err
				}
				matches = append(matches, vtab.MatchConstraint{Column: col, Pattern: ftsPatternText(pv)})
			}
			return nil
		case *ast.BinaryOp:
			if v.Op == "AND" {
				if err := walk(v.Left); err != nil {
					return err
				}
				return walk(v.Right)
			}
		}
		return nil
	}
	if where != nil {
		if err := walk(where); err != nil {
			return nil, err
		}
	}
	return matches, nil
}

// ftsPatternText renders a MATCH pattern value as text, mirroring
// sqlite3_value_text coercion.
func ftsPatternText(v format.Value) string {
	switch v.Kind {
	case format.ValueText, format.ValueBlob:
		return string(v.Bytes)
	case format.ValueInt:
		return strconv.FormatInt(v.Int, 10)
	case format.ValueFloat:
		return strconv.FormatFloat(v.Float, 'g', -1, 64)
	}
	return ""
}

// simplifyWhereExpr applies SQLite 3.54.0+ boolean simplifications in WHERE
// filter context (expr OR TRUE, expr OR FALSE, TRUE AND expr, FALSE AND expr).
// It only recurses through ParenExpr, AND, and OR so non-boolean subexpressions
// (e.g. IS NULL, comparisons, CASE) preserve exact SQL 3-valued semantics.
func simplifyWhereExpr(e ast.Expr) ast.Expr {
	if e == nil {
		return nil
	}
	switch v := e.(type) {
	case *ast.ParenExpr:
		inner := simplifyWhereExpr(v.Expr)
		if inner == v.Expr {
			return v
		}
		return &ast.ParenExpr{Expr: inner}
	case *ast.BinaryOp:
		op := strings.ToUpper(v.Op)
		if op != "OR" && op != "AND" {
			return v
		}
		left := simplifyWhereExpr(v.Left)
		right := simplifyWhereExpr(v.Right)
		lb, lok := constWhereBool(left)
		rb, rok := constWhereBool(right)
		if op == "OR" {
			if lok {
				if lb && exprIsPureForFold(right) {
					return &ast.Literal{Kind: ast.LitInt, Int: 1}
				}
				if !lb {
					return right
				}
			}
			if rok {
				if rb && exprIsPureForFold(left) {
					return &ast.Literal{Kind: ast.LitInt, Int: 1}
				}
				if !rb {
					return left
				}
			}
		} else { // AND
			if lok {
				if lb {
					return right
				}
				if !lb && exprIsPureForFold(right) {
					return &ast.Literal{Kind: ast.LitInt, Int: 0}
				}
			}
			if rok {
				if rb {
					return left
				}
				if !rb && exprIsPureForFold(left) {
					return &ast.Literal{Kind: ast.LitInt, Int: 0}
				}
			}
		}
		if left == v.Left && right == v.Right {
			return v
		}
		return &ast.BinaryOp{Op: v.Op, Left: left, Right: right}
	}
	return e
}

// constWhereBool reports whether e is a constant numeric/boolean literal (not NULL).
func constWhereBool(e ast.Expr) (val bool, ok bool) {
	for {
		p, isParen := e.(*ast.ParenExpr)
		if !isParen {
			break
		}
		e = p.Expr
	}
	lit, isLit := e.(*ast.Literal)
	if !isLit {
		return false, false
	}
	switch lit.Kind {
	case ast.LitTrue:
		return true, true
	case ast.LitFalse:
		return false, true
	case ast.LitInt:
		return lit.Int != 0, true
	case ast.LitFloat:
		return !math.IsNaN(lit.Float) && lit.Float != 0, true
	}
	return false, false
}

// exprIsPureForFold reports whether e is guaranteed not to raise runtime errors
// or invoke subqueries/functions, making short-circuit elimination safe.
func exprIsPureForFold(e ast.Expr) bool {
	if e == nil {
		return true
	}
	switch v := e.(type) {
	case *ast.Literal, *ast.ColumnRef, *ast.Param:
		return true
	case *ast.ParenExpr:
		return exprIsPureForFold(v.Expr)
	case *ast.UnaryOp:
		return exprIsPureForFold(v.Expr)
	case *ast.BinaryOp:
		return exprIsPureForFold(v.Left) && exprIsPureForFold(v.Right)
	case *ast.IsNullExpr:
		return exprIsPureForFold(v.Expr)
	case *ast.IsDistinctFromExpr:
		return exprIsPureForFold(v.Left) && exprIsPureForFold(v.Right)
	case *ast.BetweenExpr:
		return exprIsPureForFold(v.Expr) && exprIsPureForFold(v.Lower) && exprIsPureForFold(v.Upper)
	case *ast.CollateExpr:
		return exprIsPureForFold(v.Expr)
	}
	return false
}
