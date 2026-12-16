package exec

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

// maxTriggerDepth mirrors SQLite's trigger recursion cap.
const maxTriggerDepth = 1000

// errTriggerIgnore is returned by RAISE(IGNORE) inside a trigger program.
// The DML row loop catches it and skips the current row (BEFORE) or stops
// the trigger program (AFTER), mirroring SQLite.
var errTriggerIgnore = errors.New("RAISE(IGNORE)")

// triggerRowRefs carries the OLD and NEW row images for trigger firing.
// INSERT provides NEW only, DELETE provides OLD only, UPDATE provides both.
type triggerRowRefs struct {
	oldVals     []format.Value
	newVals     []format.Value
	oldRowID    int64
	newRowID    int64
	hasOldRowID bool
	hasNewRowID bool
}

// selectTriggers returns the triggers whose timing and event match the DML,
// in creation order. UPDATE triggers with an OF column list fire only when
// at least one listed column is assigned by the statement.
func selectTriggers(triggers []*analyzer.TriggerInfo, timing ast.TriggerTiming, event ast.TriggerEvent, updateCols []string) []*analyzer.TriggerInfo {
	var out []*analyzer.TriggerInfo
	for _, trigger := range triggers {
		stmt := trigger.Stmt
		if stmt == nil {
			continue
		}
		if stmt.Timing != timing || stmt.Event != event {
			continue
		}
		if event == ast.TriggerUpdate && len(stmt.UpdateCols) > 0 {
			matched := false
			for _, col := range stmt.UpdateCols {
				for _, set := range updateCols {
					if strings.EqualFold(col, set) {
						matched = true
						break
					}
				}
				if matched {
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, trigger)
	}
	return out
}

// fireTriggers runs the trigger program for one row: the WHEN clause is
// evaluated with OLD/NEW substituted, then each body statement executes in
// order. RAISE(IGNORE) aborts the program with errTriggerIgnore. The
// returned count is the number of rows changed indirectly by the program.
func fireTriggers(ctx context.Context, tx *pager.Tx, catalog Catalog, tbl *analyzer.Table,
	triggers []*analyzer.TriggerInfo, refs triggerRowRefs, rowID int64,
	params *EvalContext, pageSize, reserved uint32, fk FKOptions, ancestorTables []string, depth int, recursive bool) (int64, error) {

	if depth >= maxTriggerDepth {
		return 0, errors.New("too many levels of trigger recursion")
	}
	chain := append(append([]string(nil), ancestorTables...), tbl.Name)
	var indirect int64
	for _, trigger := range triggers {
		stmt := trigger.Stmt
		if stmt == nil {
			continue
		}
		if stmt.When != nil {
			ok, err := evaluateTriggerWhen(stmt.When, tbl, refs, params)
			if err != nil {
				return indirect, err
			}
			if !ok {
				continue
			}
		}
		for _, body := range stmt.Bodies {
			changes, err := execTriggerBody(ctx, tx, catalog, tbl, body, refs, rowID, params, pageSize, reserved, fk, chain, depth+1, recursive)
			if err != nil {
				return indirect, err
			}
			indirect += changes
		}
	}
	return indirect, nil
}

// evaluateTriggerWhen substitutes OLD/NEW references and evaluates the WHEN
// expression; a NULL or false result suppresses the trigger.
func evaluateTriggerWhen(when ast.Expr, tbl *analyzer.Table, refs triggerRowRefs, params *EvalContext) (bool, error) {
	substituted := substRowRefsExpr(when, tbl, refs)
	if substituted == nil {
		return false, nil
	}
	if err := resolveConstraintColumns(substituted, tbl); err != nil {
		return false, err
	}
	evaluator, err := Compile(substituted)
	if err != nil {
		return false, err
	}
	result, err := evaluator(nil, params)
	if err != nil {
		return false, err
	}
	return result.Kind != format.ValueNull && isTruthy(result), nil
}

// execTriggerBody compiles and executes one trigger body statement with
// OLD.col / NEW.col references substituted by the row images. Supported
// body statements: INSERT, UPDATE, DELETE and SELECT (evaluated for side
// effects such as RAISE). fireNested controls whether the body's own DML
// fires further triggers (recursive_triggers pragma).
func execTriggerBody(ctx context.Context, tx *pager.Tx, catalog Catalog, tbl *analyzer.Table, body ast.Stmt,
	refs triggerRowRefs, rowID int64, params *EvalContext, pageSize, reserved uint32, fk FKOptions, chain []string, depth int, recursive bool) (int64, error) {

	substituted := substRowRefsStmt(body, tbl, refs)
	if substituted == nil {
		return 0, nil
	}
	switch s := substituted.(type) {
	case *ast.InsertStmt:
		return runTriggerInsert(ctx, tx, catalog, s, params, pageSize, reserved, fk, chain, depth, recursive)
	case *ast.UpdateStmt:
		return runTriggerUpdate(ctx, tx, catalog, tbl, s, params, pageSize, reserved, fk, chain, depth, recursive)
	case *ast.DeleteStmt:
		return runTriggerDelete(ctx, tx, catalog, tbl, s, params, pageSize, reserved, fk, chain, depth, recursive)
	case *ast.SelectStmt:
		// Evaluate the projection for side effects (RAISE etc.).
		changes, err := runTriggerSelect(ctx, tx, catalog, s, params, pageSize, reserved)
		return changes, err
	}
	return 0, nil
}

func runTriggerInsert(ctx context.Context, tx *pager.Tx, catalog Catalog, s *ast.InsertStmt, params *EvalContext, pageSize, reserved uint32, fk FKOptions, chain []string, depth int, recursive bool) (int64, error) {
	target := catalog.Lookup(s.Table.Name)
	if target == nil {
		if catalog.LookupView(s.Table.Name) != nil {
			return 0, fmt.Errorf("exec: cannot INSERT into view %q from trigger", s.Table.Name)
		}
		return 0, fmt.Errorf("exec: trigger target table %q not found", s.Table.Name)
	}
	colIdxs := make([]int, 0, len(target.Columns))
	if len(s.Cols) == 0 {
		for i, c := range target.Columns {
			if c.Generated != nil {
				continue
			}
			colIdxs = append(colIdxs, i)
		}
	} else {
		for _, name := range s.Cols {
			found := false
			for i, c := range target.Columns {
				if strings.EqualFold(c.Name, name) {
					colIdxs = append(colIdxs, i)
					found = true
					break
				}
			}
			if !found {
				return 0, fmt.Errorf("exec: trigger target column %q not found", name)
			}
		}
	}
	explicitCount := len(colIdxs)
	// Mirror the driver's resolveInsertColumns: append columns carrying a
	// DEFAULT so trigger-body INSERTs apply them (SQLite semantics).
	for i, column := range target.Columns {
		if column.Default == nil {
			continue
		}
		found := false
		for _, ci := range colIdxs {
			if ci == i {
				found = true
				break
			}
		}
		if !found {
			colIdxs = append(colIdxs, i)
		}
	}
	// INSERT ... SELECT bodies: evaluate the select through the catalog
	// adapter and treat each returned row as one VALUES row.
	var rowExprs [][]Eval
	if s.Select != nil {
		if evaluator, ok := catalog.(TriggerSelectEvaluator); ok {
			selectRows, err := evaluator.EvalTriggerSelect(ctx, tx, s.Select, params)
			if err != nil {
				return 0, err
			}
			rowExprs = make([][]Eval, len(selectRows))
			for i, r := range selectRows {
				rowExprs[i] = make([]Eval, len(r.Values))
				for j, v := range r.Values {
					value := v
					rowExprs[i][j] = func(*Row, *EvalContext) (format.Value, error) { return value, nil }
				}
			}
		} else {
			return 0, fmt.Errorf("exec: INSERT...SELECT trigger bodies require a select evaluator")
		}
	} else {
		rowExprs = make([][]Eval, len(s.Rows))
		for i, row := range s.Rows {
			rowExprs[i] = make([]Eval, len(row))
			for j, expression := range row {
				evaluator, err := Compile(expression)
				if err != nil {
					return 0, err
				}
				rowExprs[i][j] = evaluator
			}
		}
	}
	rows := make([][]Eval, len(rowExprs))
	for i, row := range rowExprs {
		if len(row) != explicitCount {
			return 0, fmt.Errorf("exec: trigger INSERT has %d values for %d columns", len(row), explicitCount)
		}
		rows[i] = make([]Eval, len(colIdxs))
		for j, expression := range row {
			rows[i][j] = expression
		}
		for j := len(row); j < len(colIdxs); j++ {
			column := target.Columns[colIdxs[j]]
			if column.Default != nil {
				evaluator, err := Compile(column.Default)
				if err != nil {
					return 0, err
				}
				rows[i][j] = evaluator
			} else {
				rows[i][j] = func(*Row, *EvalContext) (format.Value, error) { return format.Value{Kind: format.ValueNull}, nil }
			}
		}
	}
	inserter := &InsertExec{
		Tx: tx, Table: target, Catalog: catalog, Cols: colIdxs, Rows: rows,
		Params: params, PageSize: pageSize, Reserved: reserved,
		ConflictAction:    s.ConflictAction,
		FK:                fk,
		Triggers:          catalog.TriggersFor(target.Name),
		TriggerTables:     chain,
		RecursiveTriggers: recursive,
		TriggerDepth:      depth,
	}
	result, err := inserter.Run(ctx)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected + result.IndirectChanges, nil
}

func runTriggerUpdate(ctx context.Context, tx *pager.Tx, catalog Catalog, tbl *analyzer.Table, s *ast.UpdateStmt, params *EvalContext, pageSize, reserved uint32, fk FKOptions, chain []string, depth int, recursive bool) (int64, error) {
	target := catalog.Lookup(s.Table.Name)
	if target == nil {
		return 0, fmt.Errorf("exec: trigger target table %q not found", s.Table.Name)
	}
	sets := make([]UpdateSet, len(s.Sets))
	for i, us := range s.Sets {
		idx := -1
		for j, c := range target.Columns {
			if strings.EqualFold(c.Name, us.Column) {
				idx = j
				break
			}
		}
		if idx < 0 {
			return 0, fmt.Errorf("exec: trigger SET column %q not found in %q", us.Column, target.Name)
		}
		expr := us.Value
		if err := resolveConstraintColumns(expr, target); err != nil {
			return 0, err
		}
		evaluator, err := Compile(expr)
		if err != nil {
			return 0, err
		}
		sets[i] = UpdateSet{ColIdx: idx, Eval: evaluator}
	}
	where := Eval(nil)
	if s.Where != nil {
		if err := resolveConstraintColumns(s.Where, target); err != nil {
			return 0, err
		}
		evaluator, err := Compile(s.Where)
		if err != nil {
			return 0, err
		}
		where = evaluator
	}
	updater := &UpdateExec{
		Tx: tx, Table: target, Catalog: catalog, Sets: sets, Where: where,
		Params: params, PageSize: pageSize, Reserved: reserved,
		ConflictAction:    s.ConflictAction,
		FK:                fk,
		Triggers:          catalog.TriggersFor(target.Name),
		TriggerTables:     chain,
		RecursiveTriggers: recursive,
		TriggerDepth:      depth,
	}
	result, err := updater.Run(ctx)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected + result.IndirectChanges, nil
}

func runTriggerDelete(ctx context.Context, tx *pager.Tx, catalog Catalog, tbl *analyzer.Table, s *ast.DeleteStmt, params *EvalContext, pageSize, reserved uint32, fk FKOptions, chain []string, depth int, recursive bool) (int64, error) {
	target := catalog.Lookup(s.Table.Name)
	if target == nil {
		return 0, fmt.Errorf("exec: trigger target table %q not found", s.Table.Name)
	}
	where := Eval(nil)
	if s.Where != nil {
		if err := resolveConstraintColumns(s.Where, target); err != nil {
			return 0, err
		}
		evaluator, err := Compile(s.Where)
		if err != nil {
			return 0, err
		}
		where = evaluator
	}
	deleter := &DeleteExec{
		Tx: tx, Table: target, Catalog: catalog, Where: where,
		Params: params, PageSize: pageSize, Reserved: reserved,
		FK:                fk,
		Triggers:          catalog.TriggersFor(target.Name),
		TriggerTables:     chain,
		RecursiveTriggers: recursive,
		TriggerDepth:      depth,
	}
	result, err := deleter.Run(ctx)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected + result.IndirectChanges, nil
}

// TriggerSelectEvaluator is implemented by catalog adapters that can
// evaluate a trigger-body SELECT against the current transaction. The
// returned rows feed INSERT...SELECT trigger bodies; side-effect SELECTs
// (RAISE) discard them.
type TriggerSelectEvaluator interface {
	EvalTriggerSelect(ctx context.Context, tx *pager.Tx, stmt *ast.SelectStmt, params *EvalContext) ([]Row, error)
}

// runTriggerSelect evaluates a SELECT body statement for its side effects.
// Catalog adapters implementing TriggerSelectEvaluator run the full select
// (including FROM sources); otherwise the projection expressions of a
// FROM-less SELECT are evaluated directly — RAISE() is the common use.
func runTriggerSelect(ctx context.Context, tx *pager.Tx, catalog Catalog, s *ast.SelectStmt, params *EvalContext, pageSize, reserved uint32) (int64, error) {
	if evaluator, ok := catalog.(TriggerSelectEvaluator); ok {
		if _, err := evaluator.EvalTriggerSelect(ctx, tx, s, params); err != nil {
			return 0, err
		}
		return 0, nil
	}
	if s.From != nil {
		return 0, fmt.Errorf("exec: SELECT trigger bodies with FROM are not supported")
	}
	analyzed, err := analyzeSelectForTrigger(s, catalog)
	if err != nil {
		return 0, err
	}
	row := &Row{Values: make([]format.Value, len(analyzed.OutputCols))}
	for _, rcol := range analyzed.OutputCols {
		evaluator, err := Compile(rcol.Expr)
		if err != nil {
			return 0, err
		}
		if _, err := evaluator(row, params); err != nil {
			return 0, err
		}
	}
	return 0, nil
}

// substRowRefsExpr clones an expression replacing OLD.col / NEW.col column
// references with literal row values. Returns nil when no substitution was
// possible for a referenced column.
func substRowRefsExpr(expression ast.Expr, tbl *analyzer.Table, refs triggerRowRefs) ast.Expr {
	return substExpr(expression, tbl, refs)
}

// substRowRefsStmt clones a statement with OLD/NEW references substituted.
func substRowRefsStmt(stmt ast.Stmt, tbl *analyzer.Table, refs triggerRowRefs) ast.Stmt {
	return substStmt(stmt, tbl, refs)
}

func rowValue(refs triggerRowRefs, qualifier, column string, tbl *analyzer.Table) (*ast.Literal, bool) {
	upper := strings.ToUpper(qualifier)
	var values []format.Value
	switch upper {
	case "OLD":
		values = refs.oldVals
	case "NEW":
		values = refs.newVals
	default:
		return nil, false
	}
	for i, col := range tbl.Columns {
		if strings.EqualFold(col.Name, column) {
			if i < len(values) {
				return literalFromValue(values[i]), true
			}
			return &ast.Literal{Kind: ast.LitNull}, true
		}
	}
	if !tbl.WithoutRowID && (strings.EqualFold(column, "rowid") || strings.EqualFold(column, "_rowid_") || strings.EqualFold(column, "oid")) {
		if upper == "OLD" && refs.hasOldRowID {
			return &ast.Literal{Kind: ast.LitInt, Int: refs.oldRowID}, true
		}
		if upper == "NEW" && refs.hasNewRowID {
			return &ast.Literal{Kind: ast.LitInt, Int: refs.newRowID}, true
		}
	}
	return nil, false
}

func substOrderTerms(terms []ast.OrderTerm, tbl *analyzer.Table, refs triggerRowRefs) []ast.OrderTerm {
	if len(terms) == 0 {
		return nil
	}
	out := make([]ast.OrderTerm, len(terms))
	for i, t := range terms {
		t.Expr = substExpr(t.Expr, tbl, refs)
		out[i] = t
	}
	return out
}

func substOverClause(over *ast.OverClause, tbl *analyzer.Table, refs triggerRowRefs) *ast.OverClause {
	if over == nil {
		return nil
	}
	clone := *over
	if len(over.PartitionBy) > 0 {
		clone.PartitionBy = make([]ast.Expr, len(over.PartitionBy))
		for i, e := range over.PartitionBy {
			clone.PartitionBy[i] = substExpr(e, tbl, refs)
		}
	}
	clone.OrderBy = substOrderTerms(over.OrderBy, tbl, refs)
	if over.Frame != nil {
		fr := *over.Frame
		fr.Start.N = substExpr(fr.Start.N, tbl, refs)
		fr.End.N = substExpr(fr.End.N, tbl, refs)
		clone.Frame = &fr
	}
	return &clone
}

func substQuery(q ast.Query, tbl *analyzer.Table, refs triggerRowRefs) ast.Query {
	if q == nil {
		return nil
	}
	return substStmt(q, tbl, refs).(ast.Query)
}

func substWithClause(w *ast.WithClause, tbl *analyzer.Table, refs triggerRowRefs) *ast.WithClause {
	if w == nil {
		return nil
	}
	clone := *w
	clone.CTEs = make([]ast.CTE, len(w.CTEs))
	for i, cte := range w.CTEs {
		cte.Query = substQuery(cte.Query, tbl, refs)
		cte.RecursiveQuery = substQuery(cte.RecursiveQuery, tbl, refs)
		clone.CTEs[i] = cte
	}
	return &clone
}

func substFromItem(fi ast.FromItem, tbl *analyzer.Table, refs triggerRowRefs) ast.FromItem {
	if fi == nil {
		return nil
	}
	switch v := fi.(type) {
	case *ast.TableRef:
		clone := *v
		if len(v.Args) > 0 {
			clone.Args = make([]ast.Expr, len(v.Args))
			for i, arg := range v.Args {
				clone.Args[i] = substExpr(arg, tbl, refs)
			}
		}
		return &clone
	case *ast.JoinExpr:
		clone := *v
		clone.Left = substFromItem(v.Left, tbl, refs)
		clone.Right = substFromItem(v.Right, tbl, refs)
		clone.On = substExpr(v.On, tbl, refs)
		return &clone
	case *ast.SubqueryRef:
		clone := *v
		clone.Query = substQuery(v.Query, tbl, refs)
		return &clone
	case *ast.ParenJoinRef:
		clone := *v
		clone.Inner = substFromItem(v.Inner, tbl, refs)
		return &clone
	default:
		vr := fi.(*ast.ValuesRef)
		clone := *vr
		clone.Rows = make([][]ast.Expr, len(vr.Rows))
		for i, row := range vr.Rows {
			clone.Rows[i] = make([]ast.Expr, len(row))
			for j, expr := range row {
				clone.Rows[i][j] = substExpr(expr, tbl, refs)
			}
		}
		return &clone
	}
}

func substExpr(e ast.Expr, tbl *analyzer.Table, refs triggerRowRefs) ast.Expr {
	if e == nil {
		return nil
	}
	switch v := e.(type) {
	case *ast.ColumnRef:
		if strings.EqualFold(v.Table, "OLD") || strings.EqualFold(v.Table, "NEW") {
			lit, ok := rowValue(refs, v.Table, v.Column, tbl)
			if ok {
				return lit
			}
			return &ast.Literal{Kind: ast.LitNull}
		}
		clone := *v
		return &clone
	case *ast.BinaryOp:
		clone := *v
		clone.Left = substExpr(v.Left, tbl, refs)
		clone.Right = substExpr(v.Right, tbl, refs)
		return &clone
	case *ast.UnaryOp:
		clone := *v
		clone.Expr = substExpr(v.Expr, tbl, refs)
		return &clone
	case *ast.ParenExpr:
		clone := *v
		clone.Expr = substExpr(v.Expr, tbl, refs)
		return &clone
	case *ast.CollateExpr:
		clone := *v
		clone.Expr = substExpr(v.Expr, tbl, refs)
		return &clone
	case *ast.RowExpr:
		clone := *v
		clone.Values = make([]ast.Expr, len(v.Values))
		for i, item := range v.Values {
			clone.Values[i] = substExpr(item, tbl, refs)
		}
		return &clone
	case *ast.FuncCall:
		clone := *v
		clone.Args = make([]ast.Expr, len(v.Args))
		for i, arg := range v.Args {
			clone.Args[i] = substExpr(arg, tbl, refs)
		}
		clone.OrderBy = substOrderTerms(v.OrderBy, tbl, refs)
		clone.Over = substOverClause(v.Over, tbl, refs)
		clone.Filter = substExpr(v.Filter, tbl, refs)
		return &clone
	case *ast.CaseExpr:
		clone := *v
		clone.CaseExpr = substExpr(v.CaseExpr, tbl, refs)
		clone.Whens = make([]ast.CaseWhen, len(v.Whens))
		for i, branch := range v.Whens {
			clone.Whens[i] = ast.CaseWhen{When: substExpr(branch.When, tbl, refs), Then: substExpr(branch.Then, tbl, refs)}
		}
		clone.Else = substExpr(v.Else, tbl, refs)
		return &clone
	case *ast.InListExpr:
		clone := *v
		clone.Expr = substExpr(v.Expr, tbl, refs)
		clone.Values = make([]ast.Expr, len(v.Values))
		for i, item := range v.Values {
			clone.Values[i] = substExpr(item, tbl, refs)
		}
		return &clone
	case *ast.InSubqueryExpr:
		clone := *v
		clone.Expr = substExpr(v.Expr, tbl, refs)
		clone.Query = substQuery(v.Query, tbl, refs)
		return &clone
	case *ast.SubqueryExpr:
		clone := *v
		clone.Query = substQuery(v.Query, tbl, refs)
		return &clone
	case *ast.ExistsExpr:
		clone := *v
		clone.Query = substQuery(v.Query, tbl, refs)
		return &clone
	case *ast.IsNullExpr:
		clone := *v
		clone.Expr = substExpr(v.Expr, tbl, refs)
		return &clone
	case *ast.IsDistinctFromExpr:
		clone := *v
		clone.Left = substExpr(v.Left, tbl, refs)
		clone.Right = substExpr(v.Right, tbl, refs)
		return &clone
	case *ast.BetweenExpr:
		clone := *v
		clone.Expr = substExpr(v.Expr, tbl, refs)
		clone.Lower = substExpr(v.Lower, tbl, refs)
		clone.Upper = substExpr(v.Upper, tbl, refs)
		return &clone
	case *ast.LikeExpr:
		clone := *v
		clone.Expr = substExpr(v.Expr, tbl, refs)
		clone.Pattern = substExpr(v.Pattern, tbl, refs)
		clone.Escape = substExpr(v.Escape, tbl, refs)
		return &clone
	case *ast.MatchExpr:
		clone := *v
		clone.Expr = substExpr(v.Expr, tbl, refs)
		clone.Pattern = substExpr(v.Pattern, tbl, refs)
		return &clone
	}
	return e
}

func substStmt(stmt ast.Stmt, tbl *analyzer.Table, refs triggerRowRefs) ast.Stmt {
	switch s := stmt.(type) {
	case *ast.InsertStmt:
		clone := *s
		clone.With = substWithClause(s.With, tbl, refs)
		clone.Rows = make([][]ast.Expr, len(s.Rows))
		for ri, row := range s.Rows {
			clone.Rows[ri] = make([]ast.Expr, len(row))
			for ci, expr := range row {
				clone.Rows[ri][ci] = substExpr(expr, tbl, refs)
			}
		}
		if s.Select != nil {
			if substituted := substStmt(s.Select, tbl, refs); substituted != nil {
				if sel, ok := substituted.(*ast.SelectStmt); ok {
					clone.Select = sel
				}
			}
		}
		if s.Upsert != nil {
			up := *s.Upsert
			up.Sets = make([]ast.UpsertSet, len(s.Upsert.Sets))
			for i, us := range s.Upsert.Sets {
				up.Sets[i] = ast.UpsertSet{Column: us.Column, Expr: substExpr(us.Expr, tbl, refs)}
			}
			up.Where = substExpr(s.Upsert.Where, tbl, refs)
			clone.Upsert = &up
		}
		return &clone
	case *ast.UpdateStmt:
		clone := *s
		clone.With = substWithClause(s.With, tbl, refs)
		clone.From = substFromItem(s.From, tbl, refs)
		clone.Sets = make([]ast.UpdateSet, len(s.Sets))
		for i, us := range s.Sets {
			clone.Sets[i] = ast.UpdateSet{Column: us.Column, Value: substExpr(us.Value, tbl, refs)}
		}
		clone.Where = substExpr(s.Where, tbl, refs)
		return &clone
	case *ast.DeleteStmt:
		clone := *s
		clone.With = substWithClause(s.With, tbl, refs)
		clone.Where = substExpr(s.Where, tbl, refs)
		return &clone
	case *ast.SelectStmt:
		clone := *s
		clone.With = substWithClause(s.With, tbl, refs)
		clone.Cols = make([]ast.ResultCol, len(s.Cols))
		for i, rcol := range s.Cols {
			rcol.Expr = substExpr(rcol.Expr, tbl, refs)
			clone.Cols[i] = rcol
		}
		clone.From = substFromItem(s.From, tbl, refs)
		clone.Where = substExpr(s.Where, tbl, refs)
		if len(s.GroupBy) > 0 {
			clone.GroupBy = make([]ast.Expr, len(s.GroupBy))
			for i, g := range s.GroupBy {
				clone.GroupBy[i] = substExpr(g, tbl, refs)
			}
		}
		clone.Having = substExpr(s.Having, tbl, refs)
		clone.OrderBy = substOrderTerms(s.OrderBy, tbl, refs)
		clone.Limit = substExpr(s.Limit, tbl, refs)
		clone.Offset = substExpr(s.Offset, tbl, refs)
		return &clone
	case *ast.UnionStmt:
		clone := *s
		clone.With = substWithClause(s.With, tbl, refs)
		if s.Left != nil {
			if sub, ok := substStmt(s.Left, tbl, refs).(*ast.UnionStmt); ok {
				clone.Left = sub
			}
		}
		if s.Right != nil {
			if sub, ok := substStmt(s.Right, tbl, refs).(*ast.SelectStmt); ok {
				clone.Right = sub
			}
		}
		clone.OrderBy = substOrderTerms(s.OrderBy, tbl, refs)
		clone.Limit = substExpr(s.Limit, tbl, refs)
		clone.Offset = substExpr(s.Offset, tbl, refs)
		return &clone
	}
	return nil
}

// analyzeSelectForTrigger analyzes a trigger-body SELECT so its projection
// can be compiled and evaluated.
func analyzeSelectForTrigger(s *ast.SelectStmt, catalog Catalog) (*analyzer.Analyzed, error) {
	cat, ok := catalog.(catalogShim)
	if !ok {
		return nil, fmt.Errorf("exec: cannot analyze trigger body without analyzer catalog")
	}
	return analyzer.Analyze(s, cat.Catalog)
}

// compileRaise compiles RAISE(action[, message]) used inside triggers.
// ABORT/FAIL/ROLLBACK raise the corresponding conflict error with the
// user-supplied message; IGNORE returns the errTriggerIgnore sentinel that
// the DML row loop converts into "skip this row".
func compileRaise(call *ast.FuncCall) (Eval, error) {
	if len(call.Args) < 1 || len(call.Args) > 2 {
		return nil, fmt.Errorf("RAISE requires 1 or 2 arguments")
	}
	// The action is a keyword (ABORT/FAIL/IGNORE/ROLLBACK) that parses as a
	// column reference, or a string literal.
	action := ""
	switch first := call.Args[0].(type) {
	case *ast.ColumnRef:
		action = strings.ToUpper(first.Column)
	case *ast.Literal:
		if first.Kind != ast.LitString {
			return nil, fmt.Errorf("RAISE action must be a keyword or string literal")
		}
		action = strings.ToUpper(first.Str)
	default:
		return nil, fmt.Errorf("RAISE action must be a keyword or string literal")
	}
	var message string
	if len(call.Args) == 2 {
		msgLit, ok := call.Args[1].(*ast.Literal)
		if !ok || msgLit.Kind != ast.LitString {
			return nil, fmt.Errorf("RAISE message must be a string literal")
		}
		message = msgLit.Str
	}
	return func(*Row, *EvalContext) (format.Value, error) {
		switch action {
		case "IGNORE":
			return format.Value{}, errTriggerIgnore
		case "ABORT":
			return format.Value{}, newConflictError(ConflictAbort, errs.ConstraintTrigger, message)
		case "FAIL":
			return format.Value{}, newConflictError(ConflictFail, errs.ConstraintTrigger, message)
		case "ROLLBACK":
			return format.Value{}, newConflictError(ConflictRollback, errs.ConstraintTrigger, message)
		}
		return format.Value{}, fmt.Errorf("RAISE action must be one of: IGNORE, ABORT, FAIL, ROLLBACK")
	}, nil
}

// literalFromValue converts a runtime value into an AST literal for OLD/NEW
// substitution.
func literalFromValue(v format.Value) *ast.Literal {
	switch v.Kind {
	case format.ValueNull:
		return &ast.Literal{Kind: ast.LitNull}
	case format.ValueInt:
		return &ast.Literal{Kind: ast.LitInt, Int: v.Int}
	case format.ValueFloat:
		return &ast.Literal{Kind: ast.LitFloat, Float: v.Float}
	case format.ValueText:
		return &ast.Literal{Kind: ast.LitString, Str: string(v.Bytes)}
	case format.ValueBlob:
		return &ast.Literal{Kind: ast.LitBlob, Str: string(v.Bytes)}
	}
	return &ast.Literal{Kind: ast.LitNull}
}

// FireInsteadOf executes an INSTEAD OF trigger program in place of view
// DML, with the OLD and/or NEW row images. Returns the rows changed
// indirectly.
func FireInsteadOf(ctx context.Context, tx *pager.Tx, catalog Catalog, view *analyzer.Table,
	triggers []*analyzer.TriggerInfo, oldVals, newVals []format.Value, params *EvalContext,
	pageSize, reserved uint32, fk FKOptions, chain []string, depth int, recursive bool) (int64, error) {
	return fireTriggers(ctx, tx, catalog, view, triggers, triggerRowRefs{oldVals: oldVals, newVals: newVals}, 0, params, pageSize, reserved, fk, chain, depth, recursive)
}
