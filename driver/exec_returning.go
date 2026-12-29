package driver

import (
	"context"
	"database/sql/driver"
	"fmt"
	"io"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

func (s *Stmt) upsertConflictHandler(st *ast.InsertStmt, table *analyzer.Table, tx *pager.Tx, params *exec.EvalContext, onReturning func(int64, []format.Value)) exec.ConflictHandler {
	if st.Upsert == nil {
		return nil
	}
	return func(ctx context.Context, excluded []format.Value, conflict exec.MutationConflict) (int64, bool, error) {
		if !upsertTargetMatches(table, st.Upsert.Columns, conflict.Index) {
			return 0, false, nil
		}
		if st.Upsert.DoNothing {
			return 0, true, nil
		}
		sets := make([]exec.UpdateSet, len(st.Upsert.Sets))
		for i, assignment := range st.Upsert.Sets {
			ordinal := -1
			for j, column := range table.Columns {
				if strings.EqualFold(column.Name, assignment.Column) {
					ordinal = j
					break
				}
			}
			if ordinal < 0 {
				return 0, true, fmt.Errorf("upsert: column %s not found", assignment.Column)
			}
			if table.Columns[ordinal].Generated != nil {
				return 0, true, fmt.Errorf("cannot UPDATE generated column %s", assignment.Column)
			}
			expression := substExcludedValues(assignment.Expr, table, excluded)
			if err := bindExprColumns(expression, table); err != nil {
				return 0, true, err
			}
			evaluator, err := exec.Compile(expression)
			if err != nil {
				return 0, true, err
			}
			sets[i] = exec.UpdateSet{ColIdx: ordinal, Eval: evaluator}
		}
		var where exec.Eval
		if st.Upsert.Where != nil {
			expression := substExcludedValues(st.Upsert.Where, table, excluded)
			if err := bindExprColumns(expression, table); err != nil {
				return 0, true, err
			}
			var err error
			where, err = exec.Compile(expression)
			if err != nil {
				return 0, true, err
			}
		}
		rowIDs := make(map[int64]struct{}, len(conflict.RowIDs))
		for _, rowID := range conflict.RowIDs {
			rowIDs[rowID] = struct{}{}
		}
		updater := &exec.UpdateExec{
			Tx: tx, Table: table, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s}, Sets: sets,
			Where: where, Params: params, RowIDs: rowIDs, PKs: conflict.PKs, ConflictAction: "ABORT",
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			FK:                s.foreignKeyOptions(),
			Triggers:          s.conn.triggersFor(table.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
			OnReturning:       onReturning,
		}
		result, err := updater.Run(ctx)
		return result.RowsAffected, true, err
	}
}

func upsertTargetMatches(table *analyzer.Table, target []string, index *analyzer.Index) bool {
	if index == nil {
		alias := analyzer.RowIDAlias(table)
		if alias < 0 {
			return false
		}
		return len(target) == 0 || (len(target) == 1 && strings.EqualFold(target[0], table.Columns[alias].Name))
	}
	if len(target) == 0 {
		return true
	}
	if index.Where != nil || len(target) != len(index.Columns) {
		return false
	}
	seen := make(map[int]struct{}, len(index.Columns))
	for _, name := range target {
		matched := -1
		for _, ordinal := range index.Columns {
			if ordinal >= 0 && ordinal < len(table.Columns) && strings.EqualFold(name, table.Columns[ordinal].Name) {
				matched = ordinal
				break
			}
		}
		if matched < 0 {
			return false
		}
		if _, dup := seen[matched]; dup {
			return false
		}
		seen[matched] = struct{}{}
	}
	return len(seen) == len(index.Columns)
}

// substExcludedValues clones the expression while replacing excluded.col.
// Cloning is essential for multi-row UPSERT: each row has different excluded
// values and must not mutate the prepared statement's AST.
func substExcludedValues(expression ast.Expr, table *analyzer.Table, excluded []format.Value) ast.Expr {
	if expression == nil {
		return nil
	}
	switch node := expression.(type) {
	case *ast.ColumnRef:
		if strings.EqualFold(node.Table, "excluded") {
			for i, column := range table.Columns {
				if strings.EqualFold(column.Name, node.Column) && i < len(excluded) {
					return literalFromFormatValue(excluded[i])
				}
			}
			return &ast.Literal{Kind: ast.LitNull}
		}
		clone := *node
		clone.Resolved = nil
		return &clone
	case *ast.BinaryOp:
		clone := *node
		clone.Left = substExcludedValues(node.Left, table, excluded)
		clone.Right = substExcludedValues(node.Right, table, excluded)
		return &clone
	case *ast.UnaryOp:
		clone := *node
		clone.Expr = substExcludedValues(node.Expr, table, excluded)
		return &clone
	case *ast.ParenExpr:
		clone := *node
		clone.Expr = substExcludedValues(node.Expr, table, excluded)
		return &clone
	case *ast.FuncCall:
		clone := *node
		clone.Args = make([]ast.Expr, len(node.Args))
		for i, arg := range node.Args {
			clone.Args[i] = substExcludedValues(arg, table, excluded)
		}
		return &clone
	case *ast.CaseExpr:
		clone := *node
		clone.CaseExpr = substExcludedValues(node.CaseExpr, table, excluded)
		clone.Whens = make([]ast.CaseWhen, len(node.Whens))
		for i, branch := range node.Whens {
			clone.Whens[i] = ast.CaseWhen{
				When: substExcludedValues(branch.When, table, excluded),
				Then: substExcludedValues(branch.Then, table, excluded),
			}
		}
		clone.Else = substExcludedValues(node.Else, table, excluded)
		return &clone
	case *ast.CollateExpr:
		clone := *node
		clone.Expr = substExcludedValues(node.Expr, table, excluded)
		return &clone
	case *ast.RowExpr:
		clone := *node
		clone.Values = make([]ast.Expr, len(node.Values))
		for i, x := range node.Values {
			clone.Values[i] = substExcludedValues(x, table, excluded)
		}
		return &clone
	case *ast.IsNullExpr:
		clone := *node
		clone.Expr = substExcludedValues(node.Expr, table, excluded)
		return &clone
	case *ast.IsDistinctFromExpr:
		clone := *node
		clone.Left = substExcludedValues(node.Left, table, excluded)
		clone.Right = substExcludedValues(node.Right, table, excluded)
		return &clone
	case *ast.InListExpr:
		clone := *node
		clone.Expr = substExcludedValues(node.Expr, table, excluded)
		clone.Values = make([]ast.Expr, len(node.Values))
		for i, x := range node.Values {
			clone.Values[i] = substExcludedValues(x, table, excluded)
		}
		return &clone
	case *ast.BetweenExpr:
		clone := *node
		clone.Expr = substExcludedValues(node.Expr, table, excluded)
		clone.Lower = substExcludedValues(node.Lower, table, excluded)
		clone.Upper = substExcludedValues(node.Upper, table, excluded)
		return &clone
	case *ast.LikeExpr:
		clone := *node
		clone.Expr = substExcludedValues(node.Expr, table, excluded)
		clone.Pattern = substExcludedValues(node.Pattern, table, excluded)
		clone.Escape = substExcludedValues(node.Escape, table, excluded)
		return &clone
	case *ast.MatchExpr:
		clone := *node
		clone.Expr = substExcludedValues(node.Expr, table, excluded)
		clone.Pattern = substExcludedValues(node.Pattern, table, excluded)
		return &clone
	default:
		return expression
	}
}

func literalFromFormatValue(v format.Value) *ast.Literal {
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

type returningRow struct {
	rowID  int64
	values []format.Value
}

func isRowIDAliasName(name string) bool {
	switch strings.ToLower(name) {
	case "rowid", "oid", "_rowid_":
		return true
	}
	return false
}

func evalReturningRows(tbl *analyzer.Table, colNames []string, colIdxs []int, retExprs []exec.Eval, captured []returningRow, params *exec.EvalContext) (driver.Rows, error) {
	hasRowID := analyzer.HasRowID(tbl)
	width := len(tbl.Columns)
	if hasRowID {
		width++
	}
	rows := make([][]driver.Value, 0, len(captured))
	for _, cr := range captured {
		evalVals := make([]format.Value, width)
		n := copy(evalVals[:len(tbl.Columns)], cr.values)
		for i := n; i < len(tbl.Columns); i++ {
			evalVals[i] = format.Value{Kind: format.ValueNull}
		}
		fillRowIDAlias(tbl, evalVals[:len(tbl.Columns)], cr.rowID)
		if hasRowID {
			evalVals[len(tbl.Columns)] = format.Value{Kind: format.ValueInt, Int: cr.rowID}
		}
		vals := make([]driver.Value, len(colIdxs))
		for i := range colIdxs {
			if i < len(retExprs) && retExprs[i] != nil {
				v, err := retExprs[i](&exec.Row{Values: evalVals}, params)
				if err != nil {
					return nil, err
				}
				vals[i] = valueToGo(v)
			} else if colIdxs[i] >= 0 && colIdxs[i] < len(evalVals) {
				vals[i] = valueToGo(evalVals[colIdxs[i]])
			}
		}
		rows = append(rows, vals)
	}
	return &multiRowRows{cols: colNames, rows: rows}, nil
}

func (s *Stmt) execReturningInsert(ctx context.Context, st *ast.InsertStmt, params *exec.EvalContext) (driver.Rows, error) {
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	if err := validateReturningCols(tbl, st.Returning); err != nil {
		return nil, err
	}
	colNames, colIdxs := resolveReturningCols(tbl, st.Returning)
	retExprs, err := compileReturningExprs(tbl, st.Returning)
	if err != nil {
		return nil, err
	}
	var captured []returningRow
	onReturning := func(rowID int64, values []format.Value) {
		captured = append(captured, returningRow{rowID: rowID, values: values})
	}
	res, err := s.execInsertCollect(ctx, st, params, onReturning)
	if err != nil {
		s.conn.runtime.RecordStatementFailure()
		return nil, err
	}
	er := res.(*ExecResult)
	var lastInsert *int64
	if er.lastInsertValid {
		lastInsert = &er.lastInsertID
	}
	s.conn.runtime.RecordStatementOutcome(er.rowsAffected, er.rowsAffected+er.indirectChanges, lastInsert)
	return evalReturningRows(tbl, colNames, colIdxs, retExprs, captured, params)
}

// resolveReturningCols maps the RETURNING result-column list to column names
// and 0-based table-column indexes (shared by all RETURNING execution paths).
func resolveReturningCols(tbl *analyzer.Table, returning []ast.ResultCol) (colNames []string, colIdxs []int) {
	// A star expands to every table column; the returned lists stay
	// parallel with the RETURNING clause.
	colNames = make([]string, 0, len(returning))
	colIdxs = make([]int, 0, len(returning))
	for _, rc := range returning {
		if rc.Star {
			for j, c := range tbl.Columns {
				colNames = append(colNames, c.Name)
				colIdxs = append(colIdxs, j)
			}
			continue
		}
		colIdxs = append(colIdxs, -1)
		if rc.Alias != "" {
			colNames = append(colNames, rc.Alias)
		} else if cr, ok := rc.Expr.(*ast.ColumnRef); ok {
			colNames = append(colNames, cr.Column)
			found := false
			for j, c := range tbl.Columns {
				if strings.EqualFold(c.Name, cr.Column) {
					colIdxs[len(colIdxs)-1] = j
					found = true
					break
				}
			}
			if !found && analyzer.HasRowID(tbl) && isRowIDAliasName(cr.Column) {
				colIdxs[len(colIdxs)-1] = len(tbl.Columns)
			}
		} else {
			colNames = append(colNames, fmt.Sprintf("c%d", len(colNames)))
		}
	}
	return
}

// fillRowIDAlias writes the rowid into the INTEGER PRIMARY KEY slot of a
// decoded row (the payload does not store it).
func fillRowIDAlias(tbl *analyzer.Table, row []format.Value, rid int64) {
	if pk := analyzer.RowIDAlias(tbl); pk >= 0 && pk < len(row) {
		row[pk] = format.Value{Kind: format.ValueInt, Int: rid}
	}
}

// validateReturningCols rejects RETURNING expressions referencing
// unknown columns (SQLite: "no such column").
func validateReturningCols(tbl *analyzer.Table, returning []ast.ResultCol) error {
	for _, rc := range returning {
		if rc.Star {
			continue
		}
		if cr, ok := rc.Expr.(*ast.ColumnRef); ok {
			found := false
			for _, c := range tbl.Columns {
				if strings.EqualFold(c.Name, cr.Column) {
					found = true
					break
				}
			}
			if !found && !(analyzer.HasRowID(tbl) && isRowIDAliasName(cr.Column)) {
				return fmt.Errorf("%w: %s", analyzer.ErrColumnNotFound, cr.Column)
			}
		}
	}
	return nil
}

// validateAndCompileReturning runs before mutation so an invalid RETURNING
// expression cannot be reported after INSERT/UPDATE/DELETE has committed.
func validateAndCompileReturning(tbl *analyzer.Table, returning []ast.ResultCol) error {
	if err := validateReturningCols(tbl, returning); err != nil {
		return err
	}
	_, err := compileReturningExprs(tbl, returning)
	return err
}

// compileReturningExprs compiles every non-column RETURNING result
// expression against the table row layout (column refs are left nil —
// they read the decoded slot directly). The returned slice is parallel
// to the expanded returning columns.
func compileReturningExprs(tbl *analyzer.Table, returning []ast.ResultCol) ([]exec.Eval, error) {
	var exprs []exec.Eval
	for _, rc := range returning {
		if rc.Star {
			for range tbl.Columns {
				exprs = append(exprs, nil)
			}
			continue
		}
		if _, ok := rc.Expr.(*ast.ColumnRef); ok && rc.Alias == "" {
			exprs = append(exprs, nil)
			continue
		}
		if err := bindExprColumns(rc.Expr, tbl); err != nil {
			return nil, err
		}
		ev, err := exec.Compile(rc.Expr)
		if err != nil {
			return nil, err
		}
		exprs = append(exprs, ev)
	}
	return exprs, nil
}

type multiRowRows struct {
	cols []string
	rows [][]driver.Value
	pos  int
}

func (r *multiRowRows) Columns() []string { return r.cols }

func (r *multiRowRows) Close() error { return nil }

func (r *multiRowRows) Next(dest []driver.Value) error {
	if r.pos >= len(r.rows) {
		return io.EOF
	}
	row := r.rows[r.pos]
	r.pos++
	for i := range dest {
		if i < len(row) {
			dest[i] = row[i]
		} else {
			dest[i] = nil
		}
	}
	return nil
}

func decodeRowForReturning(payload []byte, numCols int) ([]format.Value, error) {
	rec, _, err := format.DecodeRecord(payload)
	if err != nil {
		return nil, err
	}
	vals := rec.Values
	if len(vals) < numCols {
		padded := make([]format.Value, numCols)
		copy(padded, vals)
		for i := len(vals); i < numCols; i++ {
			padded[i] = format.Value{Kind: format.ValueNull}
		}
		vals = padded
	} else if len(vals) > numCols {
		vals = vals[:numCols]
	}
	return vals, nil
}

func (s *Stmt) prepareDMLWhere(with *ast.WithClause, where ast.Expr, tbl *analyzer.Table, readPgr pager.Pager, params *exec.EvalContext) (exec.Eval, error) {
	if where != nil {
		dmlCat, err := s.dmlCatalog(with)
		if err != nil {
			return nil, err
		}
		if err := prepareExistsInExpr(where, dmlCat, readPgr, s.attached, params); err != nil {
			return nil, err
		}
	}
	return s.compileWhereForTable(where, tbl)
}

func (s *Stmt) execReturningUpdate(ctx context.Context, st *ast.UpdateStmt, params *exec.EvalContext) (driver.Rows, error) {
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	if err := validateReturningCols(tbl, st.Returning); err != nil {
		return nil, err
	}
	colNames, colIdxs := resolveReturningCols(tbl, st.Returning)
	retExprs, err := compileReturningExprs(tbl, st.Returning)
	if err != nil {
		return nil, err
	}
	var captured []returningRow
	onReturning := func(rowID int64, values []format.Value) {
		captured = append(captured, returningRow{rowID: rowID, values: values})
	}
	res, err := s.execUpdateCollect(ctx, st, params, onReturning)
	if err != nil {
		s.conn.runtime.RecordStatementFailure()
		return nil, err
	}
	er := res.(*ExecResult)
	s.conn.runtime.RecordStatementOutcome(er.rowsAffected, er.rowsAffected+er.indirectChanges, nil)
	return evalReturningRows(tbl, colNames, colIdxs, retExprs, captured, params)
}

func (s *Stmt) execReturningDelete(ctx context.Context, st *ast.DeleteStmt, params *exec.EvalContext) (driver.Rows, error) {
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	if err := validateReturningCols(tbl, st.Returning); err != nil {
		return nil, err
	}
	colNames, colIdxs := resolveReturningCols(tbl, st.Returning)
	retExprs, err := compileReturningExprs(tbl, st.Returning)
	if err != nil {
		return nil, err
	}
	var captured []returningRow
	onReturning := func(rowID int64, values []format.Value) {
		captured = append(captured, returningRow{rowID: rowID, values: values})
	}
	res, err := s.execDeleteCollect(ctx, st, params, onReturning)
	if err != nil {
		s.conn.runtime.RecordStatementFailure()
		return nil, err
	}
	er := res.(*ExecResult)
	s.conn.runtime.RecordStatementOutcome(er.rowsAffected, er.rowsAffected+er.indirectChanges, nil)
	return evalReturningRows(tbl, colNames, colIdxs, retExprs, captured, params)
}
