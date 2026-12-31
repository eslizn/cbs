package driver

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/vtab"
)

// ExecResult satisfies driver.Result for DML/DDL.
type ExecResult struct {
	rowsAffected    int64
	lastInsertID    int64
	lastInsertValid bool
	indirectChanges int64
	insertedRowIDs  []int64
}

func (r *ExecResult) RowsAffected() (int64, error) { return r.rowsAffected, nil }

func (r *ExecResult) LastInsertId() (int64, error) { return r.lastInsertID, nil }

// ExecContext on the connection short-circuits prepare/exec/close.
func (c *Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (result driver.Result, err error) {
	defer func() { err = resultError("exec", err) }()
	st, err := c.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	res, err := st.(*Stmt).ExecContext(ctx, args)
	_ = st.Close()
	return res, err
}

// Exec is the legacy driver.Stmt path.
func (s *Stmt) Exec(args []driver.Value) (driver.Result, error) {
	named := make([]driver.NamedValue, len(args))
	for i, v := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return s.ExecContext(context.Background(), named)
}

// ExecContext runs DML, DDL, TCL, and utility statements (non-query SQL).
func (s *Stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (result driver.Result, err error) {
	defer func() { err = resultError("step exec", err) }()
	if s.conn.isClosed() {
		return nil, ErrConnClosed
	}
	if s.conn.cbs != nil && s.conn.clientName != "" && bcvClientFromContext(ctx) == "" {
		ctx = withBCVClient(ctx, s.conn.clientName)
	}
	if err := s.conn.maybeReloadIfStale(ctx); err != nil {
		return nil, err
	}
	if err := s.ensureCurrent(); err != nil {
		return nil, err
	}
	params, err := bindParams(args)
	if err != nil {
		return nil, err
	}
	eval := exec.NewEvalContext(ctx, params, s.conn.runtime)
	result, err = s.execAny(ctx, eval)
	if err != nil {
		if isMutationStatement(s.raw) {
			if partial, ok := result.(*ExecResult); ok && partial != nil {
				changes := int64(0)
				totalDelta := partial.indirectChanges
				if conflict, matched := exec.ConflictDetails(err); matched && conflict.Action == exec.ConflictFail {
					changes = partial.rowsAffected
					totalDelta += partial.rowsAffected
				}
				var lastInsert *int64
				if _, insert := s.raw.(*ast.InsertStmt); insert && partial.lastInsertValid {
					lastInsert = &partial.lastInsertID
				}
				s.conn.runtime.RecordStatementOutcome(changes, totalDelta, lastInsert)
			} else {
				s.conn.runtime.RecordStatementFailure()
			}
		}
		return result, err
	}
	if isMutationStatement(s.raw) {
		changes, _ := result.RowsAffected()
		var lastInsert *int64
		if _, insert := s.raw.(*ast.InsertStmt); insert && result.(*ExecResult).lastInsertValid {
			insertResult := result.(*ExecResult)
			lastInsert = &insertResult.lastInsertID
		}
		totalDelta := changes
		if detailed, ok := result.(*ExecResult); ok {
			totalDelta += detailed.indirectChanges
		}
		s.conn.runtime.RecordStatementOutcome(changes, totalDelta, lastInsert)
	}
	return result, nil
}

func isMutationStatement(statement ast.Stmt) bool {
	switch statement.(type) {
	case *ast.InsertStmt, *ast.UpdateStmt, *ast.DeleteStmt:
		return true
	default:
		return false
	}
}

func (s *Stmt) execAny(ctx context.Context, params *exec.EvalContext) (driver.Result, error) {
	switch raw := s.raw.(type) {
	case *ast.SelectStmt:
		return nil, fmt.Errorf("%w: cannot Exec a SELECT", ErrUnsupported)
	case *ast.InsertStmt:
		return s.execInsert(ctx, raw, params)
	case *ast.UpdateStmt:
		return s.execUpdate(ctx, raw, params)
	case *ast.DeleteStmt:
		return s.execDelete(ctx, raw, params)
	case *ast.CreateTableStmt:
		return s.execCreateTable(ctx, raw, params)
	case *ast.DropTableStmt:
		return s.execDropTable(ctx, raw)
	case *ast.DropIndexStmt:
		return s.execDropIndex(ctx, raw)
	case *ast.DropViewStmt:
		return s.execDropSchemaObject(ctx, "view", raw.Name, raw.IfExists)
	case *ast.DropTriggerStmt:
		return s.execDropSchemaObject(ctx, "trigger", raw.Name, raw.IfExists)
	case *ast.CreateIndexStmt:
		return s.execCreateIndex(ctx, raw)
	case *ast.AlterTableStmt:
		return s.execAlterTable(ctx, raw)
	case *ast.CreateViewStmt:
		return s.execCreateView(ctx, raw)
	case *ast.CreateTriggerStmt:
		return s.execCreateTrigger(ctx, raw)
	case *ast.BeginStmt:
		return s.execBegin(ctx)
	case *ast.CommitStmt:
		return s.execCommit(ctx)
	case *ast.RollbackStmt:
		return s.execRollback(ctx)
	case *ast.SavepointStmt:
		return s.execSavepoint(ctx, raw)
	case *ast.PragmaStmt:
		return s.execPragma(ctx, raw)
	case *ast.VacuumStmt:
		return s.execVacuum(ctx, raw)
	case *ast.AnalyzeStmt:
		return s.execAnalyze(ctx, raw)
	case *ast.ReindexStmt:
		return s.execReindex(ctx, raw)
	case *ast.CreateVirtualTableStmt:
		return s.execCreateVirtualTable(ctx, raw)
	case *ast.AttachStmt:
		return s.execAttach(ctx, raw)
	case *ast.DetachStmt:
		return s.execDetach(ctx, raw)
	}
	return nil, fmt.Errorf("%w: %T", ErrUnsupported, s.raw)
}

// triggerCatalog wraps the exec catalog with trigger-body SELECT
// evaluation, so SELECT statements inside trigger programs run through the
// driver's planner against the current transaction.
type triggerCatalog struct {
	exec.Catalog
	s *Stmt
}

func (tc triggerCatalog) EvalTriggerSelect(ctx context.Context, tx *pager.Tx, stmt ast.Query, params *exec.EvalContext) ([]exec.Row, error) {
	analyzed, err := analyzer.AnalyzeQuery(stmt, tc.s.catalog)
	if err != nil {
		return nil, err
	}
	reader := tx.AsReader()
	if err := prepareExistsSubqueries(tc.s.catalog, reader, tc.s.attached, analyzed, params); err != nil {
		return nil, err
	}
	it, err := buildPlan(reader, tc.s.attached, analyzed, params, nil)
	if err != nil {
		return nil, err
	}
	if err := it.Open(ctx); err != nil {
		_ = it.Close(context.Background())
		return nil, err
	}
	defer it.Close(context.Background())
	var rows []exec.Row
	for {
		row, err := it.Next(ctx)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return rows, nil // iterator EOF
		}
		rows = append(rows, exec.Row{Values: exec.CloneValues(row.Values)})
	}
}

// recursiveTriggersEnabled mirrors the connection-local recursive_triggers
// pragma (SQLite default: off).
func (s *Stmt) recursiveTriggersEnabled() bool {
	v, _ := s.conn.runtime.Pragma("recursive_triggers")
	return v.Int != 0
}

func (s *Stmt) foreignKeyOptions() exec.FKOptions {
	enabled, _ := s.conn.runtime.Pragma("foreign_keys")
	deferred, _ := s.conn.runtime.Pragma("defer_foreign_keys")
	return exec.FKOptions{Enabled: enabled.Int != 0, Deferred: deferred.Int != 0}
}

// withTx ensures a write tx is available: reuses an explicit transaction if
// one is already open, otherwise begins a new one. Calls fn, then commits
// (or rolls back on error), except for explicit txs which are left open.
// Returns the result of fn.
func (s *Stmt) withTx(ctx context.Context, fn func(tx *pager.Tx) (*ExecResult, bool, error)) (*ExecResult, error) {
	if s.conn.wpager == nil {
		return nil, errors.New("cbs: connection is read-only (mode=ro); reopen with mode=rw")
	}
	if queryOnly, _ := s.conn.runtime.Pragma("query_only"); queryOnly.Int != 0 {
		return nil, errs.New(errs.ReadOnly, "attempt to write a readonly database")
	}
	// Explicit transaction: reuse open tx; COMMIT closes it.
	if s.conn.openTx != nil {
		statement, err := s.conn.openTx.BeginStatement()
		if err != nil {
			return nil, err
		}
		s.notifyVtabSavepoint("savepoint", statement)
		s.conn.stmtTx = s.conn.openTx
		r, schemaChanged, err := fn(s.conn.openTx)
		s.conn.stmtTx = nil
		if err != nil {
			if conflict, ok := exec.ConflictDetails(err); ok {
				switch conflict.Action {
				case exec.ConflictFail:
					_ = s.conn.openTx.Release(statement)
					s.notifyVtabSavepoint("release", statement)
					return r, err
				case exec.ConflictRollback:
					_ = s.conn.openTx.Rollback()
					s.conn.openTx = nil
					s.conn.clearTransactionRuntime()
					_ = s.conn.notifyVtabTransaction("rollback")
					s.restoreCatalogAfterStatement(ctx, s.conn.pager)
					return r, err
				}
			}
			_ = s.conn.openTx.RollbackStatement(statement)
			s.notifyVtabSavepoint("rollbackto", statement)
			s.restoreCatalogAfterStatement(ctx, s.conn.openTx.AsReader())
			return r, err
		}
		if schemaChanged {
			if err := bumpSchemaCookieInTx(ctx, s.conn.openTx); err != nil {
				_ = s.conn.openTx.RollbackStatement(statement)
				s.notifyVtabSavepoint("rollbackto", statement)
				s.restoreCatalogAfterStatement(ctx, s.conn.openTx.AsReader())
				return nil, err
			}
		}
		if err := s.conn.openTx.Release(statement); err != nil {
			return nil, err
		}
		s.notifyVtabSavepoint("release", statement)
		if schemaChanged {
			s.restoreCatalogAfterStatement(ctx, s.conn.openTx.AsReader())
		}
		return r, nil
	}
	tx, err := s.conn.wpager.Begin(ctx, pager.TxWrite)
	if err != nil {
		return nil, err
	}
	statement, err := tx.BeginStatement()
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	s.notifyVtabSavepoint("savepoint", statement)
	s.conn.stmtTx = tx
	res, schemaChanged, err := fn(tx)
	s.conn.stmtTx = nil
	if err != nil {
		if conflict, ok := exec.ConflictDetails(err); ok && conflict.Action == exec.ConflictFail {
			if releaseErr := tx.Release(statement); releaseErr != nil {
				_ = tx.Rollback()
				return nil, releaseErr
			}
			s.notifyVtabSavepoint("release", statement)
			before, _ := s.conn.pager.DataVersion(ctx)
			if commitErr := tx.Commit(ctx); commitErr != nil {
				_ = s.conn.notifyVtabTransaction("rollback")
				s.restoreCatalogAfterStatement(ctx, s.conn.pager)
				return nil, commitErr
			}
			s.conn.recordOwnCommit(ctx, before)
			s.conn.pristine = false
			if s.conn.cbs != nil && s.conn.cbs.autoUpload {
				if drainErr := s.conn.drainWALToCBS(ctx); drainErr != nil {
					return res, drainErr
				}
			} else if s.conn.cbs == nil {
				s.conn.maybeAutoCheckpointLocalWAL(ctx)
			}
			return res, err
		}
		_ = tx.RollbackStatement(statement)
		s.notifyVtabSavepoint("rollbackto", statement)
		_ = tx.Rollback()
		_ = s.conn.notifyVtabTransaction("rollback")
		s.restoreCatalogAfterStatement(ctx, s.conn.pager)
		return res, err
	}
	if err := tx.Release(statement); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	s.notifyVtabSavepoint("release", statement)
	before, _ := s.conn.pager.DataVersion(ctx)
	if err := tx.Commit(ctx); err != nil {
		_ = s.conn.notifyVtabTransaction("rollback")
		s.restoreCatalogAfterStatement(ctx, s.conn.pager)
		return nil, err
	}
	if s.conn.cbs != nil && s.conn.cbs.kvStore != nil {
		if err := s.commitVtabTransactions(); err != nil {
			return nil, err
		}
	}
	s.conn.recordOwnCommit(ctx, before)
	s.conn.pristine = false
	if schemaChanged {
		// SQLite bumps the header's schema cookie on every schema
		// change; keep the on-disk value in sync.
		if err := s.bumpSchemaCookie(ctx); err != nil {
			return nil, err
		}
	}
	// Auto-vacuum may have relocated root pages; rewrite the affected
	// sqlite_schema.rootpage values in a follow-up transaction and force
	// a catalog reload so the in-memory roots stay in sync.
	if moved := tx.MovedRoots(); len(moved) > 0 {
		if err := exec.FixRootPageMoves(ctx, s.conn.wpager, pager.PageNo(1), s.conn.hdr.PageSize, uint32(s.conn.hdr.ReservedPerPage), moved); err != nil {
			return nil, err
		}
		schemaChanged = true
	}
	// CBS container connections drain the just-committed WAL frames to the
	// CBS file when autoupload is enabled (default). When autoupload=0, frames
	// stay in local WAL until PRAGMA bcv_upload / Upload().
	if s.conn.cbs != nil && s.conn.cbs.autoUpload {
		if err := s.conn.drainWALToCBS(ctx); err != nil {
			return nil, err
		}
	} else if s.conn.cbs == nil {
		s.conn.maybeAutoCheckpointLocalWAL(ctx)
	}
	if schemaChanged {
		// Reload the catalog from sqlite_schema so subsequent statements
		// see the new schema. The in-memory exec.Catalog already has the
		// new entry, but reloading via the pager is the canonical path
		// after a commit.
		_ = s.conn.reloadCatalog(ctx, s.conn.pager, true)
	}
	return res, nil
}

func (s *Stmt) commitVtabTransactions() error {
	for _, tbl := range s.conn.catalog.Tables() {
		if !tbl.Virtual || tbl.VirtualTbl == nil {
			continue
		}
		if tr, ok := tbl.VirtualTbl.(vtab.Transactioner); ok {
			if err := tr.Commit(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Stmt) restoreCatalogAfterStatement(ctx context.Context, source pager.Pager) {
	if err := s.conn.reloadCatalog(ctx, source, true); err == nil {
		s.catalog = s.conn.catalog
	}
}

// quoteIdent double-quotes an identifier for embedding in generated SQL.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// equalFold is a tiny ASCII-only case-insensitive compare.
func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func countInsertParams(s *ast.InsertStmt) int {
	max := 0
	walker := newParamWalker(&max)
	countWalkWith(walker, s.With, &max)
	for _, row := range s.Rows {
		for _, e := range row {
			walker(e)
		}
	}
	if s.Select != nil {
		countWalkQuery(walker, s.Select, &max)
	}
	if s.Upsert != nil {
		for _, set := range s.Upsert.Sets {
			walker(set.Expr)
		}
		walker(s.Upsert.Where)
	}
	for _, rc := range s.Returning {
		walker(rc.Expr)
	}
	return max
}

func countUpdateParams(s *ast.UpdateStmt) int {
	max := 0
	walker := newParamWalker(&max)
	countWalkWith(walker, s.With, &max)
	countWalkFromItem(walker, s.From, &max)
	for _, set := range s.Sets {
		walker(set.Value)
	}
	walker(s.Where)
	for _, rc := range s.Returning {
		walker(rc.Expr)
	}
	return max
}

func countDeleteParams(s *ast.DeleteStmt) int {
	max := 0
	walker := newParamWalker(&max)
	countWalkWith(walker, s.With, &max)
	walker(s.Where)
	for _, rc := range s.Returning {
		walker(rc.Expr)
	}
	return max
}

// countExplainParams counts placeholders inside the statement wrapped by
// EXPLAIN / EXPLAIN QUERY PLAN.
func countExplainParams(s *ast.ExplainStmt) int {
	switch inner := s.Statement.(type) {
	case *ast.SelectStmt:
		return countParams(inner)
	case *ast.UnionStmt:
		return countUnionParams(inner)
	case *ast.InsertStmt:
		return countInsertParams(inner)
	case *ast.UpdateStmt:
		return countUpdateParams(inner)
	case *ast.DeleteStmt:
		return countDeleteParams(inner)
	}
	return 0
}

func countUnionParams(u *ast.UnionStmt) int {
	return countParamsQuery(u)
}

func countExprParams(e ast.Expr) int {
	max := 0
	newParamWalker(&max)(e)
	return max
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// execStmt executes a prepared statement via the context-aware driver
// interfaces when available, falling back to the deprecated Exec.
func execStmt(ctx context.Context, stmt driver.Stmt, args []driver.NamedValue) (driver.Result, error) {
	if ex, ok := stmt.(driver.StmtExecContext); ok {
		return ex.ExecContext(ctx, args)
	}
	values := make([]driver.Value, len(args))
	for i, a := range args {
		values[i] = a.Value
	}
	return stmt.Exec(values)
}

// queryStmt runs a prepared query via the context-aware interface when
// available.
func queryStmt(ctx context.Context, stmt driver.Stmt, args []driver.NamedValue) (driver.Rows, error) {
	if q, ok := stmt.(driver.StmtQueryContext); ok {
		return q.QueryContext(ctx, args)
	}
	values := make([]driver.Value, len(args))
	for i, a := range args {
		values[i] = a.Value
	}
	return stmt.Query(values)
}
