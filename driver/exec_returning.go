package driver

import (
	"context"
	"database/sql/driver"
	"fmt"
	"io"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

func (s *Stmt) upsertConflictHandler(st *ast.InsertStmt, table *analyzer.Table, tx *pager.Tx, params *exec.EvalContext) exec.ConflictHandler {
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
			Where: where, Params: params, RowIDs: rowIDs, ConflictAction: "ABORT",
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			FK:                s.foreignKeyOptions(),
			Triggers:          s.conn.triggersFor(table.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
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
	if len(target) != len(index.Columns) {
		return false
	}
	for i, name := range target {
		ordinal := index.Columns[i]
		if ordinal < 0 || ordinal >= len(table.Columns) || !strings.EqualFold(name, table.Columns[ordinal].Name) {
			return false
		}
	}
	return true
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

func (s *Stmt) execReturningInsert(ctx context.Context, st *ast.InsertStmt, params *exec.EvalContext) (driver.Rows, error) {
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	if err := validateAndCompileReturning(tbl, st.Returning); err != nil {
		return nil, err
	}
	res, err := s.execInsert(ctx, st, params)
	if err != nil {
		s.conn.runtime.RecordStatementFailure()
		return nil, err
	}
	// Build a single-row result from the RETURNING columns.
	// Use the last inserted rowid to fetch the row.
	lastID := res.(*ExecResult).lastInsertID
	changes := res.(*ExecResult).rowsAffected
	insertedIDs := res.(*ExecResult).insertedRowIDs
	s.conn.runtime.RecordStatement(changes, &lastID)
	_ = lastID

	// Build column names and index mappings.
	colNames, colIdxs := resolveReturningCols(tbl, st.Returning)
	retExprs, err := compileReturningExprs(tbl, st.Returning)
	if err != nil {
		return nil, err
	}

	// Scan the table for rows with rowid >= lastID (multi-row INSERT). Use
	// the current transaction read view so RETURNING also sees rows inserted
	// inside an explicit database/sql transaction (GORM wraps Create this way).
	queryPager, closePager, err := s.queryPager(ctx)
	if err != nil {
		return nil, err
	}
	cur := btree.NewTableCursor(queryPager, pager.PageNo(tbl.RootPage))
	var rows [][]driver.Value
	insertedSet := make(map[int64]struct{}, len(insertedIDs))
	for _, id := range insertedIDs {
		insertedSet[id] = struct{}{}
	}
	if err := cur.First(ctx); err == nil {
		for cur.Valid() {
			_, inserted := insertedSet[cur.RowID()]
			if (len(insertedIDs) > 0 && inserted) || (len(insertedIDs) == 0 && cur.RowID() > (lastID-changes) && cur.RowID() <= lastID) {
				row, err := decodeRowForReturning(cur.Payload(), len(tbl.Columns))
				if err == nil {
					// The INTEGER PRIMARY KEY column is stored as the
					// rowid; fill it in for RETURNING.
					if pk := analyzer.RowIDAlias(tbl); pk >= 0 && pk < len(row) {
						row[pk] = format.Value{Kind: format.ValueInt, Int: cur.RowID()}
					}
					vals := make([]driver.Value, len(colIdxs))
					for i := range colIdxs {
						if retExprs[i] != nil {
							if v, err := retExprs[i](&exec.Row{Values: row}, params); err == nil {
								vals[i] = valueToGo(v)
							}
						} else if colIdxs[i] >= 0 && colIdxs[i] < len(row) {
							vals[i] = valueToGo(row[colIdxs[i]])
						}
					}
					rows = append(rows, vals)
				}
			}
			if err := cur.Next(ctx); err != nil {
				break
			}
		}
	}
	cur.Close()
	closePager()
	return &multiRowRows{cols: colNames, rows: rows}, nil
}

// resolveReturningCols maps the RETURNING result-column list to column names
// and 0-based table-column indexes (shared by all RETURNING execution paths).
func resolveReturningCols(tbl *analyzer.Table, returning []ast.ResultCol) (colNames []string, colIdxs []int) {
	// A star expands to every table column; the returned lists stay
	// parallel with the RETURNING clause by substituting a sentinel
	// (-2) for star entries.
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
			for j, c := range tbl.Columns {
				if strings.EqualFold(c.Name, cr.Column) {
					colIdxs[len(colIdxs)-1] = j
					break
				}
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
			if !found {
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
	if err := validateAndCompileReturning(tbl, st.Returning); err != nil {
		return nil, err
	}
	queryPager, closePager, err := s.queryPager(ctx)
	if err != nil {
		return nil, err
	}
	wVal, err := s.prepareDMLWhere(st.With, st.Where, tbl, queryPager, params)
	if err != nil {
		closePager()
		return nil, err
	}
	// Snapshot matching rowids before UPDATE.
	snap, err := captureReturningRows(ctx, queryPager, tbl, wVal, params)
	if err != nil {
		closePager()
		return nil, err
	}
	result, err := s.execUpdate(ctx, st, params)
	if err != nil {
		closePager()
		s.conn.runtime.RecordStatementFailure()
		return nil, err
	}
	changes, _ := result.RowsAffected()
	s.conn.runtime.RecordStatement(changes, nil)
	// Read back updated rows by rowid.
	closePager()
	queryPager, closePager, err = s.queryPager(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := buildReturningFromSnapshot(ctx, queryPager, tbl, st.Returning, snap, params)
	closePager()
	return rows, err
}

func (s *Stmt) execReturningDelete(ctx context.Context, st *ast.DeleteStmt, params *exec.EvalContext) (driver.Rows, error) {
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	if err := validateAndCompileReturning(tbl, st.Returning); err != nil {
		return nil, err
	}
	queryPager, closePager, err := s.queryPager(ctx)
	if err != nil {
		return nil, err
	}
	wVal, err := s.prepareDMLWhere(st.With, st.Where, tbl, queryPager, params)
	if err != nil {
		closePager()
		return nil, err
	}
	// Capture full row data BEFORE deletion (rows will be gone afterwards).
	colNames, preRows, err := captureReturningRowData(ctx, queryPager, tbl, wVal, st.Returning, params)
	if err != nil {
		closePager()
		return nil, err
	}
	result, err := s.execDelete(ctx, st, params)
	if err != nil {
		closePager()
		s.conn.runtime.RecordStatementFailure()
		return nil, err
	}
	closePager()
	changes, _ := result.RowsAffected()
	s.conn.runtime.RecordStatement(changes, nil)
	return &multiRowRows{cols: colNames, rows: preRows}, nil
}

// captureReturningRowData pre-fetches matching row data for DELETE RETURNING.
// wVal is a pre-compiled WHERE clause evaluator (nil means match all rows).
func captureReturningRowData(ctx context.Context, pg pager.Pager, tbl *analyzer.Table, wVal exec.Eval, returning []ast.ResultCol, params *exec.EvalContext) (colNames []string, rows [][]driver.Value, err error) {
	colNames, colIdxs := resolveReturningCols(tbl, returning)
	_ = validateReturningCols(tbl, returning)
	retExprs, err := compileReturningExprs(tbl, returning)
	if err != nil {
		return colNames, nil, err
	}
	err = scanTableRowsWithFilter(ctx, pg, tbl, wVal, params, func(rid int64, row []format.Value) error {
		fillRowIDAlias(tbl, row, rid)
		vals := make([]driver.Value, len(colIdxs))
		for i := range colIdxs {
			if retExprs[i] != nil {
				if v, err := retExprs[i](&exec.Row{Values: row}, params); err == nil {
					vals[i] = valueToGo(v)
				}
			} else if colIdxs[i] >= 0 && colIdxs[i] < len(row) {
				vals[i] = valueToGo(row[colIdxs[i]])
			}
		}
		rows = append(rows, vals)
		return nil
	})
	return colNames, rows, err
}

type returningSnapshot struct {
	rowIDs []int64
}

// captureReturningRows collects matching rowIDs for UPDATE/DELETE RETURNING
// snapshot-before-write. Uses the shared scanTableRowsWithFilter.
func captureReturningRows(ctx context.Context, pg pager.Pager, tbl *analyzer.Table, wVal exec.Eval, params *exec.EvalContext) (*returningSnapshot, error) {
	snap := &returningSnapshot{}
	err := scanTableRowsWithFilter(ctx, pg, tbl, wVal, params, func(rowID int64, _ []format.Value) error {
		snap.rowIDs = append(snap.rowIDs, rowID)
		return nil
	})
	return snap, err
}

// scanTableRowsWithFilter walks every row of tbl via a full table-scan cursor,
// applies wVal (WHERE clause, nil = match all), and calls onMatch(rowID, decodedRow)
// for each matching row. This is the shared scan backbone for RETURNING pre-fetch
// and snapshot capture.
func scanTableRowsWithFilter(ctx context.Context, pg pager.Pager, tbl *analyzer.Table, wVal exec.Eval, params *exec.EvalContext, onMatch func(rowID int64, row []format.Value) error) error {
	cur := btree.NewTableCursor(pg, pager.PageNo(tbl.RootPage))
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return err
	}
	matchAll := wVal == nil
	for cur.Valid() {
		if matchAll {
			// Fast path: no WHERE clause → skip decode and WHERE evaluation.
			// We still need the row for the callback, so decode it.
			row, err := decodeRowForReturning(cur.Payload(), len(tbl.Columns))
			if err != nil {
				return err
			}
			if err := onMatch(cur.RowID(), row); err != nil {
				return err
			}
		} else {
			row, err := decodeRowForReturning(cur.Payload(), len(tbl.Columns))
			if err != nil {
				return err
			}
			// The INTEGER PRIMARY KEY column is the rowid; restore it so
			// WHERE clauses on the pk evaluate correctly.
			fillRowIDAlias(tbl, row, cur.RowID())
			v, err := wVal(&exec.Row{Values: row}, params)
			if err != nil {
				return err
			}
			if v.Kind != format.ValueNull && whereMatch(v) {
				if err := onMatch(cur.RowID(), row); err != nil {
					return err
				}
			}
		}
		if err := cur.Next(ctx); err != nil {
			return err
		}
	}
	return nil
}

// buildReturningFromSnapshot reads back the post-mutation rows for UPDATE
// RETURNING from a pre-captured rowID snapshot. Uses a map for O(1) rowID
// lookup instead of a nested loop.
func buildReturningFromSnapshot(ctx context.Context, pg pager.Pager, tbl *analyzer.Table, returning []ast.ResultCol, snap *returningSnapshot, params *exec.EvalContext) (driver.Rows, error) {
	colNames, colIdxs := resolveReturningCols(tbl, returning)
	if err := validateReturningCols(tbl, returning); err != nil {
		return nil, err
	}
	retExprs, err := compileReturningExprs(tbl, returning)
	if err != nil {
		return nil, err
	}
	rows := make([][]driver.Value, 0, len(snap.rowIDs))

	// Build a set of rowIDs to rebuild for O(1) lookup.
	need := make(map[int64]struct{}, len(snap.rowIDs))
	for _, rid := range snap.rowIDs {
		need[rid] = struct{}{}
	}

	cur := btree.NewTableCursor(pg, pager.PageNo(tbl.RootPage))
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return nil, err
	}
	for cur.Valid() {
		rid := cur.RowID()
		if _, ok := need[rid]; ok {
			row, err := decodeRowForReturning(cur.Payload(), len(tbl.Columns))
			if err != nil {
				return nil, err
			}
			fillRowIDAlias(tbl, row, rid)
			vals := make([]driver.Value, len(colIdxs))
			for i := range colIdxs {
				if i < len(retExprs) && retExprs[i] != nil {
					v, err := retExprs[i](&exec.Row{Values: row}, params)
					if err != nil {
						return nil, err
					}
					vals[i] = valueToGo(v)
				} else if colIdxs[i] >= 0 && colIdxs[i] < len(row) {
					vals[i] = valueToGo(row[colIdxs[i]])
				}
			}
			rows = append(rows, vals)
			// Stop early once we've rebuilt all requested rows.
			if len(rows) == len(snap.rowIDs) {
				break
			}
		}
		if err := cur.Next(ctx); err != nil {
			return nil, err
		}
	}
	return &multiRowRows{cols: colNames, rows: rows}, nil
}

func whereMatch(v format.Value) bool {
	if v.Kind == format.ValueNull {
		return false
	}
	if v.Kind == format.ValueInt && v.Int == 0 {
		return false
	}
	if v.Kind == format.ValueFloat && v.Float == 0.0 {
		return false
	}
	return true
}
