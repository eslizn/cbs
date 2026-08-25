package driver

import (
	"context"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/lexer"
	sqlparser "github.com/eslizn/cbs/sql/parser"
	"github.com/eslizn/cbs/vfs"
	"github.com/eslizn/cbs/vfs/os"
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
	if s.conn.closed {
		return nil, ErrConnClosed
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

// execPragma implements connection-local constraint and write switches. They
// are intentionally handled here instead of being persisted in the database,
// which is SQLite's connection-local PRAGMA contract.
func (s *Stmt) execPragma(ctx context.Context, statement *ast.PragmaStmt) (driver.Result, error) {
	name := strings.ToLower(statement.Name)
	if name == "bcv_client" {
		value := strings.Trim(statement.Value, "'\"")
		if statement.Value != "" {
			s.conn.clientName = value
			var provider any
			if s.conn.cbs != nil {
				provider = s.conn.cbs.provider
			}
			if setter, ok := provider.(interface {
				SetClient(context.Context, string) error
			}); ok {
				if err := setter.SetClient(ctx, value); err != nil {
					return nil, err
				}
			}
		}
		return &ExecResult{}, nil
	}
	if name == "bcv_blocksize" || name == "bcv_poll" || name == "bcv_upload" {
		if name == "bcv_poll" {
			if err := s.conn.reloadIfStale(ctx); err != nil {
				return nil, err
			}
		} else if name == "bcv_upload" && s.conn.cbs != nil && s.conn.wal != nil {
			if err := s.conn.drainWALToCBS(ctx); err != nil {
				return nil, err
			}
		}
		return &ExecResult{}, nil
	}
	if name == "user_version" || name == "application_id" || name == "schema_version" {
		if statement.Value == "" {
			return &ExecResult{}, nil
		}
		value, err := strconv.ParseInt(statement.Value, 0, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid value for PRAGMA %s: %q", statement.Name, statement.Value)
		}
		_, err = s.withTx(context.Background(), func(tx *pager.Tx) (*ExecResult, bool, error) {
			page, err := tx.DirtyPage(context.Background(), pager.PageNo(1))
			if err != nil {
				return nil, false, err
			}
			header, err := format.DecodeDBHeader(page[:format.HeaderSize])
			if err != nil {
				return nil, false, err
			}
			switch name {
			case "user_version":
				header.UserVersion = uint32(int32(value))
			case "application_id":
				header.ApplicationID = uint32(int32(value))
			case "schema_version":
				header.SchemaCookie = uint32(int32(value))
			}
			if err := header.Encode(page[:format.HeaderSize]); err != nil {
				return nil, false, err
			}
			return &ExecResult{}, false, nil
		})
		return &ExecResult{}, err
	}
	if name == "auto_vacuum" {
		return s.execAutoVacuum(ctx, statement)
	}
	if name == "incremental_vacuum" {
		return s.execIncrementalVacuum(ctx, statement)
	}
	if name != "foreign_keys" && name != "defer_foreign_keys" && name != "query_only" && name != "case_sensitive_like" && name != "recursive_triggers" && name != "secure_delete" && name != "busy_timeout" && name != "ignore_check_constraints" && name != "read_uncommitted" && name != "short_column_names" && name != "full_column_names" && name != "analysis_limit" && name != "automatic_index" && name != "data_version" && name != "journal_size_limit" && name != "legacy_alter_table" && name != "max_page_count" && name != "optimize" && name != "reverse_unordered_selects" && name != "stats" && name != "wal_autocheckpoint" &&
		name != "journal_mode" && name != "synchronous" && name != "locking_mode" && name != "cache_size" && name != "wal_checkpoint" {
		return nil, fmt.Errorf("%w: PRAGMA %s", ErrUnsupported, statement.Name)
	}
	if statement.Value == "" {
		return &ExecResult{}, nil
	}
	if name == "analysis_limit" || name == "automatic_index" || name == "data_version" || name == "journal_size_limit" || name == "legacy_alter_table" || name == "max_page_count" || name == "optimize" || name == "reverse_unordered_selects" || name == "stats" || name == "wal_autocheckpoint" {
		if pragmaCompatibilityValue(s.conn.runtime, name, statement.Value) == nil {
			return nil, fmt.Errorf("%w: PRAGMA %s", ErrUnsupported, statement.Name)
		}
		if name == "max_page_count" && s.conn.wpager != nil {
			if value, ok := s.conn.runtime.Pragma(name); ok && value.Int > 0 && value.Int <= int64(^uint32(0)-1) {
				s.conn.wpager.SetMaxPageCount(pager.PageNo(value.Int))
			}
		}
		return &ExecResult{}, nil
	}
	if name == "journal_mode" || name == "synchronous" || name == "locking_mode" || name == "cache_size" {
		storeStoragePragma(s.conn.runtime, name, statement.Value)
		return &ExecResult{}, nil
	}
	if name == "wal_checkpoint" {
		// No-op for rollback-journal databases.
		return &ExecResult{}, nil
	}
	if name == "busy_timeout" {
		v, err := strconv.ParseInt(statement.Value, 10, 64)
		if err != nil || v < 0 {
			return nil, fmt.Errorf("invalid value for PRAGMA %s: %q", statement.Name, statement.Value)
		}
		s.conn.runtime.SetPragma(name, format.Value{Kind: format.ValueInt, Int: v})
		return &ExecResult{}, nil
	}
	if name == "foreign_keys" && s.conn.openTx != nil {
		// SQLite silently ignores this setting while a transaction is active.
		return &ExecResult{}, nil
	}
	if name == "ignore_check_constraints" || name == "read_uncommitted" {
		v, err := pragmaBool(statement.Value)
		if err != nil {
			return nil, fmt.Errorf("invalid value for PRAGMA %s: %q", statement.Name, statement.Value)
		}
		s.conn.runtime.SetPragma(name, format.Value{Kind: format.ValueInt, Int: v})
		return &ExecResult{}, nil
	}
	if name == "secure_delete" {
		// SQLite parses secure_delete leniently: sqlite3GetBoolean maps
		// digits via atoi and unknown words to false, and "fast" selects
		// fast secure delete (2). We treat FAST as secure-delete-on; the
		// stored value still reports 2 like the reference.
		v, err := pragmaSecureDelete(statement.Value)
		if err != nil {
			return nil, fmt.Errorf("invalid value for PRAGMA %s: %q", statement.Name, statement.Value)
		}
		s.conn.runtime.SetPragma(name, format.Value{Kind: format.ValueInt, Int: v})
		if s.conn.wpager != nil {
			s.conn.wpager.SetSecureDelete(v != 0)
		}
		return &ExecResult{}, nil
	}
	v, err := pragmaBool(statement.Value)
	if err != nil {
		return nil, fmt.Errorf("invalid value for PRAGMA %s: %q", statement.Name, statement.Value)
	}
	s.conn.runtime.SetPragma(name, format.Value{Kind: format.ValueInt, Int: v})
	return &ExecResult{}, nil
}

// writeHeaderVersion writes a user_version / application_id /
// schema_version assignment into the database header inside a
// transaction (used by both the exec and query paths).
func (s *Stmt) writeHeaderVersion(ctx context.Context, name, value string) error {
	parsed, err := strconv.ParseInt(value, 0, 32)
	if err != nil {
		return fmt.Errorf("invalid value for PRAGMA %s: %q", name, value)
	}
	_, err = s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		page, err := tx.DirtyPage(ctx, pager.PageNo(1))
		if err != nil {
			return nil, false, err
		}
		header, err := format.DecodeDBHeader(page[:format.HeaderSize])
		if err != nil {
			return nil, false, err
		}
		switch name {
		case "user_version":
			header.UserVersion = uint32(int32(parsed))
		case "application_id":
			header.ApplicationID = uint32(int32(parsed))
		case "schema_version":
			header.SchemaCookie = uint32(int32(parsed))
		}
		if err := header.Encode(page[:format.HeaderSize]); err != nil {
			return nil, false, err
		}
		return &ExecResult{}, false, nil
	})
	return err
}

// bumpSchemaCookie increments the schema cookie in the database header
// (offset 40), matching SQLite's per-DDL increment.
func (s *Stmt) bumpSchemaCookie(ctx context.Context) error {
	_, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		page, err := tx.DirtyPage(ctx, pager.PageNo(1))
		if err != nil {
			return nil, false, err
		}
		header, err := format.DecodeDBHeader(page[:format.HeaderSize])
		if err != nil {
			return nil, false, err
		}
		header.SchemaCookie++
		if err := header.Encode(page[:format.HeaderSize]); err != nil {
			return nil, false, err
		}
		return &ExecResult{}, false, nil
	})
	return err
}

// pragmaSecureDelete mirrors SQLite's PragTyp_SECURE_DELETE value parsing:
// "fast" (any case) selects 2, otherwise sqlite3GetBoolean semantics apply
// (leading digit parsed as an integer, on/yes/true/no/off/false keywords,
// anything else silently false).
func pragmaSecureDelete(value string) (int64, error) {
	if strings.EqualFold(value, "fast") {
		return 2, nil
	}
	if len(value) > 0 && value[0] >= '0' && value[0] <= '9' {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			// sqlite3Atoi parses a leading integer even with trailing junk.
			n = 0
			for i := 0; i < len(value) && value[i] >= '0' && value[i] <= '9'; i++ {
				n = n*10 + int64(value[i]-'0')
			}
		}
		if n != 0 {
			return 1, nil
		}
		return 0, nil
	}
	switch strings.ToLower(value) {
	case "on", "yes", "true":
		return 1, nil
	case "no", "off", "false":
		return 0, nil
	}
	return 0, nil
}

// execAutoVacuum implements PRAGMA auto_vacuum=N. Like SQLite, the
// setting only takes effect while the database is still pristine (SQLite:
// file not yet created; CBS: nothing committed yet); afterwards the change
// is silently ignored.
func (s *Stmt) execAutoVacuum(ctx context.Context, statement *ast.PragmaStmt) (driver.Result, error) {
	if statement.Value == "" {
		return &ExecResult{}, nil
	}
	mode := getAutoVacuumValue(statement.Value)
	if !s.conn.pristine || s.conn.wpager == nil || s.conn.wpager.IsDirectWrite() {
		return &ExecResult{}, nil
	}
	_, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		page, err := tx.DirtyPage(ctx, pager.PageNo(1))
		if err != nil {
			return nil, false, err
		}
		// Offset 52-55: auto-vacuum flag (0/1/2); offset 64-67:
		// incremental-vacuum flag. Mirrors sqlite3.c newDatabase().
		binary.BigEndian.PutUint32(page[52:56], uint32(mode))
		if mode == 2 {
			binary.BigEndian.PutUint32(page[64:68], 1)
		} else {
			binary.BigEndian.PutUint32(page[64:68], 0)
		}
		return &ExecResult{}, true, nil
	})
	if err == nil {
		// The setting only applies while the database is pristine; the
		// pragma's own commit must not consume that window (SQLite keeps
		// the file header-less until the first real write).
		s.conn.pristine = true
	}
	return &ExecResult{}, err
}

// getAutoVacuumValue mirrors SQLite's getAutoVacuum(): none/full/
// incremental keywords, otherwise a leading integer clamped to 0..2.
func getAutoVacuumValue(value string) int64 {
	switch strings.ToLower(value) {
	case "none":
		return 0
	case "full":
		return 1
	case "incremental":
		return 2
	}
	n := int64(0)
	i := 0
	for ; i < len(value) && value[i] >= '0' && value[i] <= '9'; i++ {
		n = n*10 + int64(value[i]-'0')
	}
	if n < 0 || n > 2 {
		return 0
	}
	return n
}

// execIncrementalVacuum implements PRAGMA incremental_vacuum(N): up to N
// auto-vacuum steps, defaulting to unbounded. On non-auto-vacuum
// databases it is a silent no-op, matching SQLite.
func (s *Stmt) execIncrementalVacuum(ctx context.Context, statement *ast.PragmaStmt) (driver.Result, error) {
	limit := int64(0x7fffffff)
	if statement.Value != "" {
		if n, err := strconv.ParseInt(statement.Value, 10, 64); err == nil && n > 0 {
			limit = n
		}
	}
	_, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		for i := int64(0); i < limit; i++ {
			done, err := tx.IncrementalVacuumStep(ctx)
			if err != nil {
				return nil, false, err
			}
			if done {
				break
			}
		}
		return &ExecResult{}, false, nil
	})
	return &ExecResult{}, err
}

func pragmaBool(value string) (int64, error) {
	switch strings.ToLower(value) {
	case "on", "yes", "true":
		return 1, nil
	case "off", "no", "false":
		return 0, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, err
	}
	if n != 0 {
		return 1, nil
	}
	return 0, nil
}

// triggerCatalog wraps the exec catalog with trigger-body SELECT
// evaluation, so SELECT statements inside trigger programs run through the
// driver's planner against the current transaction.
type triggerCatalog struct {
	exec.Catalog
	s *Stmt
}

func (tc triggerCatalog) EvalTriggerSelect(ctx context.Context, tx *pager.Tx, stmt *ast.SelectStmt, params *exec.EvalContext) ([]exec.Row, error) {
	analyzed, err := analyzer.Analyze(stmt, tc.s.catalog)
	if err != nil {
		return nil, err
	}
	if err := prepareExistsSubqueries(tc.s.catalog, tc.s.conn.pager, tc.s.attached, analyzed, params); err != nil {
		return nil, err
	}
	it, err := buildPlan(tx.AsReader(), tc.s.attached, analyzed, params, nil)
	if err != nil {
		return nil, err
	}
	if err := it.Open(ctx); err != nil {
		return nil, err
	}
	defer it.Close(ctx)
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
		s.conn.stmtTx = s.conn.openTx
		r, _, err := fn(s.conn.openTx)
		s.conn.stmtTx = nil
		if err != nil {
			if conflict, ok := exec.ConflictDetails(err); ok {
				switch conflict.Action {
				case exec.ConflictFail:
					_ = s.conn.openTx.Release(statement)
					return r, err
				case exec.ConflictRollback:
					_ = s.conn.openTx.Rollback()
					s.conn.openTx = nil
					s.conn.clearTransactionRuntime()
					s.restoreCatalogAfterStatement(ctx, s.conn.pager)
					return r, err
				}
			}
			_ = s.conn.openTx.RollbackStatement(statement)
			s.restoreCatalogAfterStatement(ctx, s.conn.openTx.AsReader())
			return r, err
		}
		if err := s.conn.openTx.Release(statement); err != nil {
			return nil, err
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
	s.conn.stmtTx = tx
	res, schemaChanged, err := fn(tx)
	s.conn.stmtTx = nil
	if err != nil {
		if conflict, ok := exec.ConflictDetails(err); ok && conflict.Action == exec.ConflictFail {
			if releaseErr := tx.Release(statement); releaseErr != nil {
				_ = tx.Rollback()
				return nil, releaseErr
			}
			before, _ := s.conn.pager.DataVersion(ctx)
			if commitErr := tx.Commit(ctx); commitErr != nil {
				return nil, commitErr
			}
			s.conn.recordOwnCommit(ctx, before)
			return res, err
		}
		_ = tx.RollbackStatement(statement)
		_ = tx.Rollback()
		s.restoreCatalogAfterStatement(ctx, s.conn.pager)
		return res, err
	}
	if err := tx.Release(statement); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	before, _ := s.conn.pager.DataVersion(ctx)
	if err := tx.Commit(ctx); err != nil {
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
	// CBS file so they are visible to the pager's next upload. Plain
	// local-file connections skip this step entirely.
	if s.conn.cbs != nil {
		if err := s.conn.drainWALToCBS(ctx); err != nil {
			return nil, err
		}
	}
	if schemaChanged {
		// Reload the catalog from sqlite_schema so subsequent statements
		// see the new schema. The in-memory exec.Catalog already has the
		// new entry, but reloading via the pager is the canonical path
		// after a commit.
		if newCat, err := loadCatalog(ctx, s.conn.pager, s.conn.hdr, s.conn.vtabShadowStore()); err == nil {
			// Preserve TEMP tables across catalog reloads — they are
			// connection-scoped and not persisted to sqlite_schema.
			if s.conn.catalog != nil && s.conn.catalog.TempTables != nil {
				for _, v := range s.conn.catalog.TempTables {
					newCat.AddTempTable(v)
				}
			}
			// Preserve TEMP views the same way.
			if s.conn.catalog != nil && s.conn.catalog.TempViews != nil {
				for _, v := range s.conn.catalog.TempViews {
					newCat.AddTempView(v)
				}
			}
			// Preserve AttachedDBs across catalog reloads — they too
			// are connection-scoped and not part of sqlite_schema.
			if s.conn.catalog != nil && s.conn.catalog.AttachedDBs != nil {
				if newCat.AttachedDBs == nil {
					newCat.AttachedDBs = make(map[string]*analyzer.Catalog)
				}
				for k, v := range s.conn.catalog.AttachedDBs {
					newCat.AttachedDBs[k] = v
				}
			}
			// Preserve virtual-table module instances: the modules keep
			// their state in memory, so a fresh module created from the
			// schema row would lose the current data. Matching by name
			// carries the live instance across reloads.
			if s.conn.catalog != nil {
				for _, tbl := range newCat.Tables() {
					if !tbl.Virtual {
						continue
					}
					old := s.conn.catalog.Lookup(tbl.Name)
					if old != nil && old.Virtual && old.VirtualTbl != nil {
						tbl.VirtualTbl = old.VirtualTbl
					}
				}
			}
			s.conn.catalog = newCat
			installManagementTables(s.conn.catalog, s.conn.management)
			if s.conn.cbs != nil {
				installKVTable(s.conn.catalog, s.conn.cbs.kvStore)
			}
			s.conn.schemaVersion++
		}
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
	newCatalog, err := loadCatalog(ctx, source, s.conn.hdr, s.conn.vtabShadowStore())
	if err != nil {
		return
	}
	if s.conn.catalog != nil {
		newCatalog.TempTables = s.conn.catalog.TempTables
		newCatalog.TempViews = s.conn.catalog.TempViews
		newCatalog.AttachedDBs = s.conn.catalog.AttachedDBs
	}
	s.conn.catalog = newCatalog
	installManagementTables(s.conn.catalog, s.conn.management)
	if s.conn.cbs != nil {
		installKVTable(s.conn.catalog, s.conn.cbs.kvStore)
	}
	s.catalog = newCatalog
}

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
	if len(rows) == 0 {
		rows = [][]driver.Value{make([]driver.Value, len(colNames))}
	}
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
func (r *multiRowRows) Close() error      { return nil }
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

func (s *Stmt) execReturningUpdate(ctx context.Context, st *ast.UpdateStmt, params *exec.EvalContext) (driver.Rows, error) {
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	if err := validateAndCompileReturning(tbl, st.Returning); err != nil {
		return nil, err
	}
	// Compile WHERE once (compileWhereForTable handles nil where gracefully).
	wVal, err := s.compileWhereForTable(st.Where, tbl)
	if err != nil {
		return nil, err
	}
	queryPager, closePager, err := s.queryPager(ctx)
	if err != nil {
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
	rows, err := buildReturningFromSnapshot(ctx, queryPager, tbl, st.Returning, snap)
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
	// Compile WHERE once (compileWhereForTable handles nil where gracefully).
	wVal, err := s.compileWhereForTable(st.Where, tbl)
	if err != nil {
		return nil, err
	}
	queryPager, closePager, err := s.queryPager(ctx)
	if err != nil {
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
	if len(preRows) == 0 {
		preRows = [][]driver.Value{make([]driver.Value, len(colNames))}
	}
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
func buildReturningFromSnapshot(ctx context.Context, pg pager.Pager, tbl *analyzer.Table, returning []ast.ResultCol, snap *returningSnapshot) (driver.Rows, error) {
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
					v, err := retExprs[i](&exec.Row{Values: row}, nil)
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
	if len(rows) == 0 {
		rows = [][]driver.Value{make([]driver.Value, len(colNames))}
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

// prepareInsert pre-resolves column mappings and pre-compiles row expressions
// for an INSERT...VALUES statement. The cached data is reused across Exec calls
// to eliminate per-exec column resolution and expression compilation overhead.
func (s *Stmt) prepareInsert(st *ast.InsertStmt) {
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		return
	}
	// INSERT ... SELECT can't be cached (plan depends on runtime).
	if st.Select != nil {
		return
	}
	// UPSERT / OR REPLACE / OR IGNORE need special conflict handling
	// that the cached path doesn't support yet — skip caching.
	if st.Upsert != nil || st.ConflictAction != "" {
		return
	}

	cols, _, err := resolveInsertColumns(tbl, st)
	if err != nil {
		return // column resolution error → skip cache
	}
	rows := make([][]exec.Eval, len(st.Rows))
	for i, row := range st.Rows {
		if len(row) > len(cols) {
			return // too many values → skip cache; runtime path reports it
		}
		evals := make([]exec.Eval, len(cols))
		nExprs := len(row)
		for j, e := range row {
			ev, err := exec.Compile(e)
			if err != nil {
				return // compilation error at prepare time → skip cache
			}
			evals[j] = ev
		}
		for j := nExprs; j < len(cols); j++ {
			// A missing value defaults even when the INSERT omitted its column
			// list (where cols contains every table column).
			if ci := cols[j]; ci >= 0 && ci < len(tbl.Columns) && tbl.Columns[ci].Default != nil {
				de, err := exec.Compile(tbl.Columns[ci].Default)
				if err != nil {
					return
				}
				evals[j] = de
			} else {
				evals[j] = nullEval
			}
		}
		rows[i] = evals
	}
	s.cachedInserts = append(s.cachedInserts, cachedInsert{
		tbl:      tbl,
		cols:     cols,
		rowExprs: rows,
		isValues: true,
	})
}

// resolveInsertColumns resolves the target column list and compiles default
// expressions for columns not specified in the INSERT. Returns an error
// for unknown column names (matching the non-cached execInsert path).
func resolveInsertColumns(tbl *analyzer.Table, st *ast.InsertStmt) (cols []int, defaults map[int]exec.Eval, err error) {
	if len(st.Cols) == 0 {
		cols = make([]int, len(tbl.Columns))
		for i := range tbl.Columns {
			cols[i] = i
		}
	} else {
		cols = make([]int, 0, len(st.Cols))
		for _, name := range st.Cols {
			idx := -1
			for i, c := range tbl.Columns {
				if equalFold(c.Name, name) {
					idx = i
					break
				}
			}
			if idx < 0 && analyzer.HasRowID(tbl) {
				switch strings.ToLower(name) {
				case "rowid", "oid", "_rowid_":
					idx = -2 // converted to the executor's hidden-rowid sentinel below
				}
			}
			if idx < 0 {
				// FTS5 special-command column: the table's own name
				// (INSERT INTO t(t) VALUES('rebuild')).
				if tbl.Virtual && tbl.VirtualTbl != nil {
					if cc, ok := tbl.VirtualTbl.(vtab.CommandColumn); ok && equalFold(cc.CommandColumn(), name) {
						cols = append(cols, cmdColSentinel)
						continue
					}
				}
				if idx == -2 {
					cols = append(cols, -1)
					continue
				}
				// Hidden columns (rank) are read-only, like the reference.
				for _, hc := range tbl.HiddenColumns {
					if equalFold(hc.Name, name) {
						return nil, nil, fmt.Errorf("table %s may not be modified", tbl.Name)
					}
				}
				return nil, nil, fmt.Errorf("%w: column %s.%s", analyzer.ErrColumnNotFound, tbl.Name, name)
			}
			cols = append(cols, idx)
		}
	}
	defaults = make(map[int]exec.Eval)
	for i, col := range tbl.Columns {
		if col.Default == nil {
			continue
		}
		found := false
		for _, ci := range cols {
			if ci == i {
				found = true
				break
			}
		}
		if found {
			continue
		}
		// Add DEFAULT column to the column list so the evals include it.
		ev, compileErr := exec.Compile(col.Default)
		if compileErr == nil {
			cols = append(cols, i)
			defaults[i] = ev
		}
	}
	return cols, defaults, nil
}

// nullEval always returns NULL.
var nullEval = func(*exec.Row, *exec.EvalContext) (format.Value, error) {
	return format.Value{Kind: format.ValueNull}, nil
}

// cmdColSentinel marks the FTS5 special-command column (the table's own
// name) in an INSERT column list.
const cmdColSentinel = -3

// lookupCachedInsert finds a pre-compiled INSERT cache entry for tbl.
// Returns nil if no cache entry matches.
func (s *Stmt) lookupCachedInsert(tbl *analyzer.Table) *cachedInsert {
	for i := range s.cachedInserts {
		if s.cachedInserts[i].tbl == tbl {
			return &s.cachedInserts[i]
		}
	}
	return nil
}

// execCachedInsert executes a pre-compiled INSERT using the cached column
// mapping and expression evaluations. This skips column resolution and
// expression compilation entirely, saving ~2µs per exec.
func (s *Stmt) execCachedInsert(ctx context.Context, ci *cachedInsert, params *exec.EvalContext) (driver.Result, error) {
	if err := rejectGeneratedAssignments(ci.tbl, ci.cols); err != nil {
		return nil, err
	}
	// Reuse pre-compiled evals; they capture param positions and just need
	// the current params for evaluation.
	rows := ci.rowExprs

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ie := &exec.InsertExec{
			Tx: tx, Table: ci.tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s}, Cols: ci.cols, Rows: rows,
			Params:   params,
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Triggers:          s.conn.triggersFor(ci.tbl.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
			ConflictAction:    "",
			FK:                s.foreignKeyOptions(),
		}
		r, err := ie.Run(ctx)
		if err != nil {
			return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges}, false, err
		}
		return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges, insertedRowIDs: append([]int64(nil), r.InsertedRowIDs...)}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// dmlCatalog returns the catalog augmented with the statement's WITH
// CTEs (or the base catalog when there is no WITH prefix).
func (s *Stmt) dmlCatalog(w *ast.WithClause) (*analyzer.Catalog, error) {
	if w == nil {
		return s.catalog, nil
	}
	return analyzer.ProcessWithClause(w, s.catalog)
}

func (s *Stmt) execInsert(ctx context.Context, st *ast.InsertStmt, params *exec.EvalContext) (driver.Result, error) {
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		if view := s.catalog.LookupView(st.Table.Name); view != nil {
			return s.execInsteadOfInsert(ctx, st, view, params)
		}
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	// Virtual table insert: evaluate each row and route through the
	// module.
	if tbl.Virtual {
		if vt, ok := tbl.VirtualTbl.(vtab.Table); ok && vt != nil {
			return s.execVtabInsert(ctx, st, tbl, vt, params)
		}
	}

	// Fast path: reuse pre-compiled INSERT from Prepare cache.
	if ci := s.lookupCachedInsert(tbl); ci != nil && ci.isValues {
		return s.execCachedInsert(ctx, ci, params)
	}

	// Resolve column list (shared with cached prepareInsert path).
	colIdxs, _, err := resolveInsertColumns(tbl, st)
	if err != nil {
		return nil, err
	}
	if err := rejectGeneratedAssignments(tbl, colIdxs); err != nil {
		return nil, err
	}
	// ON CONFLICT target columns must exist (SQLite reports this at
	// prepare time, not as a constraint violation).
	if st.Upsert != nil {
		for _, tc := range st.Upsert.Columns {
			found := false
			for _, c := range tbl.Columns {
				if strings.EqualFold(c.Name, tc) {
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("%w: %s", analyzer.ErrColumnNotFound, tc)
			}
		}
	}

	// INSERT ... SELECT form.
	if st.Select != nil {
		dmlCat, err := s.dmlCatalog(st.With)
		if err != nil {
			return nil, err
		}
		selAnalyzed, err := analyzer.Analyze(st.Select, dmlCat)
		if err != nil {
			return nil, fmt.Errorf("insert-select: %w", err)
		}
		plan, err := buildPlan(s.conn.pager, s.attached, selAnalyzed, params, nil)
		if err != nil {
			return nil, err
		}
		// Collect all SELECT rows as Eval slices.
		var allRowEvals [][]exec.Eval
		if err := plan.Open(ctx); err != nil {
			return nil, err
		}
		for {
			r, err := plan.Next(ctx)
			if err != nil {
				plan.Close(ctx)
				return nil, err
			}
			if r == nil {
				break
			}
			evals := make([]exec.Eval, len(colIdxs))
			n := len(r.Values)
			if n > len(colIdxs) {
				n = len(colIdxs)
			}
			for j := 0; j < n; j++ {
				v := r.Values[j]
				evals[j] = func(*exec.Row, *exec.EvalContext) (format.Value, error) { return v, nil }
			}
			// fill remaining with defaults.
			for j := n; j < len(colIdxs); j++ {
				ci := colIdxs[j]
				if ci < len(tbl.Columns) && tbl.Columns[ci].Default != nil {
					ev, _ := exec.Compile(tbl.Columns[ci].Default)
					evals[j] = ev
				} else {
					evals[j] = func(*exec.Row, *exec.EvalContext) (format.Value, error) {
						return format.Value{Kind: format.ValueNull}, nil
					}
				}
			}
			allRowEvals = append(allRowEvals, evals)
		}
		plan.Close(ctx)

		res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
			ie := &exec.InsertExec{
				Tx: tx, Table: tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s}, Cols: colIdxs, Rows: allRowEvals,
				Params:   params,
				PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
				Triggers:          s.conn.triggersFor(tbl.Name),
				RecursiveTriggers: s.recursiveTriggersEnabled(),
				ConflictAction:    st.ConflictAction,
				ConflictHandler:   s.upsertConflictHandler(st, tbl, tx, params),
				FK:                s.foreignKeyOptions(),
			}
			r, err := ie.Run(ctx)
			if err != nil {
				return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges}, false, err
			}
			return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges}, false, nil
		})
		if err != nil {
			return res, err
		}
		return res, nil
	}

	rowEvals := make([][]exec.Eval, len(st.Rows))
	for i, row := range st.Rows {
		if len(row) > len(colIdxs) {
			return nil, fmt.Errorf("%d values for %d columns", len(row), len(colIdxs))
		}
		evals := make([]exec.Eval, len(colIdxs))
		nExprs := len(row)
		for j, e := range row {
			ev, err := exec.Compile(e)
			if err != nil {
				return nil, err
			}
			evals[j] = ev
		}
		// fill remaining positions with default values.
		for j := nExprs; j < len(colIdxs); j++ {
			ci := colIdxs[j]
			if ci < len(tbl.Columns) && tbl.Columns[ci].Default != nil {
				ev, err := exec.Compile(tbl.Columns[ci].Default)
				if err != nil {
					evals[j] = func(*exec.Row, *exec.EvalContext) (format.Value, error) {
						return format.Value{Kind: format.ValueNull}, nil
					}
				} else {
					evals[j] = ev
				}
			} else {
				evals[j] = nullEval
			}
		}
		rowEvals[i] = evals
	}

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ie := &exec.InsertExec{
			Tx: tx, Table: tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s}, Cols: colIdxs, Rows: rowEvals,
			Params:   params,
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Triggers:          s.conn.triggersFor(tbl.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
			ConflictAction:    st.ConflictAction,
			ConflictHandler:   s.upsertConflictHandler(st, tbl, tx, params),
			FK:                s.foreignKeyOptions(),
		}
		r, err := ie.Run(ctx)
		if err != nil {
			return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges}, false, err
		}
		return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges, insertedRowIDs: append([]int64(nil), r.InsertedRowIDs...)}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// insteadOfTriggers returns the INSTEAD OF triggers for the given view and
// event.
func insteadOfTriggers(catalog *analyzer.Catalog, viewName string, event ast.TriggerEvent) []*analyzer.TriggerInfo {
	var out []*analyzer.TriggerInfo
	for _, t := range catalog.TriggersFor(viewName) {
		if t.Stmt != nil && t.Stmt.Timing == ast.TriggerInsteadOf && t.Stmt.Event == event {
			out = append(out, t)
		}
	}
	return out
}

// viewOutputColumns returns the synthetic output columns of a view, honoring
// a declared column list (CREATE VIEW v(a, b)) over the inferred names.
func viewOutputColumns(view *analyzer.View, viewAnalyzed *analyzer.Analyzed) []analyzer.Column {
	cols := make([]analyzer.Column, len(viewAnalyzed.OutputNames))
	for i, name := range viewAnalyzed.OutputNames {
		if i < len(view.Columns) && view.Columns[i] != "" {
			name = view.Columns[i]
		}
		cols[i] = analyzer.Column{Name: name, Affinity: analyzer.AffinityNone}
	}
	return cols
}

// viewTable analyzes a view definition and builds the synthetic table and
// analyzed select used to materialize view rows for INSTEAD OF triggers.
func (s *Stmt) viewTable(view *analyzer.View) (*analyzer.Table, *analyzer.Analyzed, error) {
	viewAnalyzed, err := analyzer.AnalyzeQuery(view.Stmt, s.catalog)
	if err != nil {
		return nil, nil, err
	}
	cols := viewOutputColumns(view, viewAnalyzed)
	return &analyzer.Table{Name: view.Name, Columns: cols}, viewAnalyzed, nil
}

// execInsteadOfViewUpdate handles UPDATE on a view carrying an INSTEAD OF
// UPDATE trigger: the affected view rows are materialized through the view
// query with the DML WHERE applied, and the trigger program runs per row
// with OLD and NEW images.
func (s *Stmt) execInsteadOfViewUpdate(ctx context.Context, st *ast.UpdateStmt, view *analyzer.View, params *exec.EvalContext) (driver.Result, error) {
	triggers := insteadOfTriggers(s.catalog, view.Name, ast.TriggerUpdate)
	if len(triggers) == 0 {
		return nil, fmt.Errorf("cannot modify %s because it is a view", view.Name)
	}
	viewTable, _, err := s.viewTable(view)
	if err != nil {
		return nil, err
	}
	// Compile the SET assignments against the view's output columns.
	type setEval struct {
		col int
		ev  exec.Eval
	}
	var sets []setEval
	for _, us := range st.Sets {
		idx := -1
		for i, c := range viewTable.Columns {
			if equalFold(c.Name, us.Column) {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("table %s has no column named %s", view.Name, us.Column)
		}
		if err := bindExprColumns(us.Value, viewTable); err != nil {
			return nil, err
		}
		ev, err := exec.Compile(us.Value)
		if err != nil {
			return nil, err
		}
		sets = append(sets, setEval{col: idx, ev: ev})
	}

	// Materialize all view rows and apply the DML WHERE in the driver loop
	// (evaluated against the view's output columns).
	viewAnalyzed, err := analyzer.AnalyzeQuery(view.Stmt, s.catalog)
	if err != nil {
		return nil, err
	}
	where, err := s.compileWhereForTable(st.Where, viewTable)
	if err != nil {
		return nil, err
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		it, err := buildPlan(s.conn.pager, s.attached, viewAnalyzed, params, nil)
		if err != nil {
			return nil, false, err
		}
		if err := it.Open(ctx); err != nil {
			return nil, false, err
		}
		defer it.Close(ctx)
		var affected, indirect int64
		for {
			row, err := it.Next(ctx)
			if err != nil {
				return nil, false, err
			}
			if row == nil {
				break // iterator EOF
			}
			if where != nil {
				v, err := where(row, params)
				if err != nil {
					return nil, false, err
				}
				if v.Kind == format.ValueNull || (v.Kind == format.ValueInt && v.Int == 0) || (v.Kind == format.ValueFloat && v.Float == 0) {
					continue
				}
			}
			oldVals := exec.CloneValues(row.Values)
			newVals := exec.CloneValues(oldVals)
			for _, se := range sets {
				v, err := se.ev(&exec.Row{Values: oldVals}, params)
				if err != nil {
					return nil, false, err
				}
				newVals[se.col] = v
			}
			changes, err := exec.FireInsteadOf(ctx, tx, exec.WrapCatalog(s.catalog), viewTable,
				triggers, oldVals, newVals, params,
				s.conn.hdr.PageSize, uint32(s.conn.hdr.ReservedPerPage), nil, 0, s.recursiveTriggersEnabled())
			if err != nil {
				return nil, false, err
			}
			affected++
			indirect += changes
		}
		return &ExecResult{rowsAffected: affected, indirectChanges: indirect}, false, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// execInsteadOfViewDelete handles DELETE on a view carrying an INSTEAD OF
// DELETE trigger.
func (s *Stmt) execInsteadOfViewDelete(ctx context.Context, st *ast.DeleteStmt, view *analyzer.View, params *exec.EvalContext) (driver.Result, error) {
	triggers := insteadOfTriggers(s.catalog, view.Name, ast.TriggerDelete)
	if len(triggers) == 0 {
		return nil, fmt.Errorf("cannot modify %s because it is a view", view.Name)
	}
	viewTable, _, err := s.viewTable(view)
	if err != nil {
		return nil, err
	}
	viewAnalyzed, err := analyzer.AnalyzeQuery(view.Stmt, s.catalog)
	if err != nil {
		return nil, err
	}
	where, err := s.compileWhereForTable(st.Where, viewTable)
	if err != nil {
		return nil, err
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		it, err := buildPlan(s.conn.pager, s.attached, viewAnalyzed, params, nil)
		if err != nil {
			return nil, false, err
		}
		if err := it.Open(ctx); err != nil {
			return nil, false, err
		}
		defer it.Close(ctx)
		var affected, indirect int64
		for {
			row, err := it.Next(ctx)
			if err != nil {
				return nil, false, err
			}
			if row == nil {
				break // iterator EOF
			}
			if where != nil {
				v, err := where(row, params)
				if err != nil {
					return nil, false, err
				}
				if v.Kind == format.ValueNull || (v.Kind == format.ValueInt && v.Int == 0) || (v.Kind == format.ValueFloat && v.Float == 0) {
					continue
				}
			}
			oldVals := exec.CloneValues(row.Values)
			changes, err := exec.FireInsteadOf(ctx, tx, exec.WrapCatalog(s.catalog), viewTable,
				triggers, oldVals, nil, params,
				s.conn.hdr.PageSize, uint32(s.conn.hdr.ReservedPerPage), nil, 0, s.recursiveTriggersEnabled())
			if err != nil {
				return nil, false, err
			}
			affected++
			indirect += changes
		}
		return &ExecResult{rowsAffected: affected, indirectChanges: indirect}, false, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// execInsteadOfInsert handles INSERT INTO view when the view carries an
// INSTEAD OF INSERT trigger: the trigger program runs with the NEW row and
// performs the real DML itself (SQLite view semantics).
func (s *Stmt) execInsteadOfInsert(ctx context.Context, st *ast.InsertStmt, view *analyzer.View, params *exec.EvalContext) (driver.Result, error) {
	if st.Select != nil {
		return nil, fmt.Errorf("INSERT INTO view ... SELECT is not supported by INSTEAD OF triggers")
	}
	var chosen *analyzer.TriggerInfo
	for _, t := range s.catalog.TriggersFor(view.Name) {
		if t.Stmt != nil && t.Stmt.Timing == ast.TriggerInsteadOf && t.Stmt.Event == ast.TriggerInsert {
			chosen = t
			break
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("cannot modify %s because it is a view", view.Name)
	}
	viewAnalyzed, err := analyzer.AnalyzeQuery(view.Stmt, s.catalog)
	if err != nil {
		return nil, err
	}
	cols := viewOutputColumns(view, viewAnalyzed)
	viewTable := &analyzer.Table{Name: view.Name, Columns: cols}
	colIdxs := make([]int, 0, len(cols))
	if len(st.Cols) == 0 {
		for i := range cols {
			colIdxs = append(colIdxs, i)
		}
	} else {
		for _, name := range st.Cols {
			found := false
			for i, c := range cols {
				if strings.EqualFold(c.Name, name) {
					colIdxs = append(colIdxs, i)
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("table %s has no column named %s", view.Name, name)
			}
		}
	}
	newVals := make([]format.Value, len(cols))
	for i := range newVals {
		newVals[i] = format.Value{Kind: format.ValueNull}
	}
	var indirect int64
	for _, row := range st.Rows {
		for j, expr := range row {
			if j >= len(colIdxs) {
				return nil, fmt.Errorf("INSERT has %d values but the view has %d columns", len(row), len(colIdxs))
			}
			evaluator, err := exec.Compile(expr)
			if err != nil {
				return nil, err
			}
			v, err := evaluator(nil, params)
			if err != nil {
				return nil, err
			}
			newVals[colIdxs[j]] = v
		}
		res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
			changes, err := exec.FireInsteadOf(ctx, tx, exec.WrapCatalog(s.catalog), viewTable,
				[]*analyzer.TriggerInfo{chosen}, nil, newVals, params,
				s.conn.hdr.PageSize, uint32(s.conn.hdr.ReservedPerPage), nil, 0, s.recursiveTriggersEnabled())
			if err != nil {
				return nil, false, err
			}
			return &ExecResult{rowsAffected: 1, indirectChanges: changes}, false, nil
		})
		if err != nil {
			return nil, err
		}
		indirect += res.indirectChanges
	}
	return &ExecResult{rowsAffected: int64(len(st.Rows)), indirectChanges: indirect}, nil
}

// execAnalyze populates the sqlite_stat1 statistics table: one row per
// table (row count) and one per index (row count plus the average rows
// per distinct first key value). The planner reads but does not depend
// on these values, so correctness is unaffected.
func (s *Stmt) execAnalyze(ctx context.Context, st *ast.AnalyzeStmt) (driver.Result, error) {
	// Determine the target (table, index) pairs: nil index = the whole
	// table, a specific index = only that index.
	type statTarget struct {
		tbl *analyzer.Table
		idx *analyzer.Index
	}
	var targets []statTarget
	if st.Name != "" {
		if tbl := s.catalog.Lookup(st.Name); tbl != nil {
			targets = append(targets, statTarget{tbl: tbl})
		} else if idx := catalogFindIndex(s.catalog, st.Name); idx != nil {
			if tbl := s.catalog.Lookup(idx.Table); tbl != nil {
				targets = append(targets, statTarget{tbl: tbl, idx: idx})
			}
		} else {
			return nil, fmt.Errorf("no such table: %s", st.Name)
		}
	} else {
		for _, tbl := range s.catalog.Tables() {
			targets = append(targets, statTarget{tbl: tbl})
		}
	}
	// Create sqlite_stat1 if missing, then rewrite the target rows with
	// the fresh statistics. Each statement runs in its own transaction
	// (SQLite's ANALYZE is one transaction, but crash-atomicity of the
	// statistics is not observable through the API).
	if s.catalog.Lookup("sqlite_stat1") == nil {
		// The canonical DDL text matches SQLite's ANALYZE exactly.
		stmt, err := s.conn.PrepareContext(ctx, "CREATE TABLE sqlite_stat1(tbl,idx,stat)")
		if err != nil {
			return nil, err
		}
		if _, err := execStmt(ctx, stmt, nil); err != nil {
			_ = stmt.Close()
			return nil, err
		}
		_ = stmt.Close()
	}
	del, err := s.conn.PrepareContext(ctx, "DELETE FROM sqlite_stat1 WHERE tbl = ?")
	if err != nil {
		return nil, err
	}
	ins, err := s.conn.PrepareContext(ctx, "INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES (?, ?, ?)")
	if err != nil {
		_ = del.Close()
		return nil, err
	}
	defer ins.Close()
	defer del.Close()
	for _, target := range targets {
		tbl := target.tbl
		// Internal schema tables are skipped by SQLite's ANALYZE.
		if strings.HasPrefix(strings.ToLower(tbl.Name), "sqlite_") {
			continue
		}
		if _, err := execStmt(ctx, del, []driver.NamedValue{{Ordinal: 1, Value: tbl.Name}}); err != nil {
			return nil, err
		}
		count, err := tableRowCount(ctx, s.conn.pager, tbl)
		if err != nil {
			return nil, err
		}
		// A table-level row is emitted only when the table has no
		// analyzable indexes; otherwise each index gets its own row.
		analyzed := 0
		indexes := tbl.Indexes
		if target.idx != nil {
			indexes = []*analyzer.Index{target.idx}
		}
		for _, idx := range indexes {
			if idx.PrimaryKey && !tbl.WithoutRowID {
				continue
			}
			stat, err := indexStatString(ctx, s.conn.pager, tbl, idx)
			if err != nil {
				return nil, err
			}
			if _, err := execStmt(ctx, ins, []driver.NamedValue{{Ordinal: 1, Value: tbl.Name}, {Ordinal: 2, Value: idx.Name}, {Ordinal: 3, Value: stat}}); err != nil {
				return nil, err
			}
			analyzed++
		}
		if analyzed == 0 {
			if _, err := execStmt(ctx, ins, []driver.NamedValue{{Ordinal: 1, Value: tbl.Name}, {Ordinal: 2, Value: nil}, {Ordinal: 3, Value: fmt.Sprintf("%d", count)}}); err != nil {
				return nil, err
			}
		}
	}
	return &ExecResult{}, nil
}

// tableRowCount scans a table (rowid or WITHOUT ROWID) and returns the
// number of rows.
func tableRowCount(ctx context.Context, r pager.Pager, tbl *analyzer.Table) (int64, error) {
	var count int64
	if tbl.WithoutRowID {
		cur := btree.NewIndexCursor(r, pager.PageNo(tbl.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return 0, err
		}
		for cur.Valid() {
			count++
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return 0, err
			}
		}
		cur.Close()
		return count, nil
	}
	cur := btree.NewTableCursor(r, pager.PageNo(tbl.RootPage))
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return 0, err
	}
	for cur.Valid() {
		count++
		if err := cur.Next(ctx); err != nil {
			cur.Close()
			return 0, err
		}
	}
	cur.Close()
	return count, nil
}

// indexStatString computes the sqlite_stat1 stat value for an index:
// the row count followed by the average rows per distinct first key
// value (SQLite's "N M" shape).
func indexStatString(ctx context.Context, r pager.Pager, tbl *analyzer.Table, idx *analyzer.Index) (string, error) {
	distinct := make(map[string]struct{})
	var count int64
	scan := func(vals []format.Value, rowID int64) {
		key := exec.BuildIndexKeyRecord(tbl, idx, vals, rowID)
		if rec, _, err := format.DecodeRecord(key); err == nil && len(rec.Values) > 0 {
			distinct[valueKeyOf(rec.Values[0])] = struct{}{}
		}
		count++
	}
	if tbl.WithoutRowID {
		cur := btree.NewIndexCursor(r, pager.PageNo(tbl.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return "", err
		}
		for cur.Valid() {
			scan(cur.Key().Values, 0)
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return "", err
			}
		}
		cur.Close()
	} else {
		cur := btree.NewTableCursor(r, pager.PageNo(tbl.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return "", err
		}
		for cur.Valid() {
			decoded, err := exec.DecodeTableRow(cur.Payload(), tbl, cur.RowID())
			if err == nil {
				scan(decoded.Values, cur.RowID())
			}
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return "", err
			}
		}
		cur.Close()
	}
	if count == 0 {
		return "0", nil
	}
	avg := (count + int64(len(distinct)) - 1) / int64(len(distinct))
	if avg < 1 {
		avg = 1
	}
	return fmt.Sprintf("%d %d", count, avg), nil
}

// valueKeyOf builds a stable string key for a single value.
func valueKeyOf(v format.Value) string {
	return string(v.Bytes) + fmt.Sprintf("%d", v.Kind)
}

// execReindex rebuilds the selected index b-trees by deleting and
// re-inserting every key from the underlying table.
func (s *Stmt) execReindex(ctx context.Context, st *ast.ReindexStmt) (driver.Result, error) {
	var targets []*analyzer.Index
	if st.Name == "" {
		for _, tbl := range s.catalog.Tables() {
			for _, idx := range tbl.Indexes {
				if !idx.PrimaryKey || tbl.WithoutRowID {
					targets = append(targets, idx)
				}
			}
		}
	} else if tbl := s.catalog.Lookup(st.Name); tbl != nil {
		for _, idx := range tbl.Indexes {
			if !idx.PrimaryKey || tbl.WithoutRowID {
				targets = append(targets, idx)
			}
		}
	} else if idx := catalogFindIndex(s.catalog, st.Name); idx != nil {
		targets = append(targets, idx)
	} else {
		return nil, fmt.Errorf("unable to identify the object to be reindexed")
	}
	if len(targets) == 0 {
		return &ExecResult{}, nil
	}
	_, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		for _, idx := range targets {
			if err := rebuildIndex(ctx, tx, s.catalog.Lookup(idx.Table), idx, s.conn.hdr.PageSize, uint32(s.conn.hdr.ReservedPerPage)); err != nil {
				return nil, false, err
			}
		}
		return &ExecResult{}, false, nil
	})
	if err != nil {
		return nil, err
	}
	return &ExecResult{}, nil
}

// rebuildIndex clears and repopulates one index b-tree.
func rebuildIndex(ctx context.Context, tx *pager.Tx, tbl *analyzer.Table, idx *analyzer.Index, pageSize, reserved uint32) error {
	if tbl == nil {
		return nil
	}
	type entry struct {
		rowID int64
		vals  []format.Value
	}
	var entries []entry
	if tbl.WithoutRowID {
		cur := btree.NewIndexCursor(tx.AsReader(), pager.PageNo(tbl.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return err
		}
		for cur.Valid() {
			entries = append(entries, entry{vals: cur.Key().Values})
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return err
			}
		}
		cur.Close()
	} else {
		cur := btree.NewTableCursor(tx.AsReader(), pager.PageNo(tbl.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return err
		}
		for cur.Valid() {
			decoded, err := exec.DecodeTableRow(cur.Payload(), tbl, cur.RowID())
			if err == nil {
				entries = append(entries, entry{rowID: cur.RowID(), vals: decoded.Values})
			}
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return err
			}
		}
		cur.Close()
	}
	// Delete all keys, then re-insert them.
	for _, e := range entries {
		includes, err := exec.IndexIncludesRow(tbl, idx, e.vals, nil)
		if err != nil || !includes {
			continue
		}
		deleter := &btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(idx.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: exec.IndexKeySpecs(tbl, idx)}
		if err := deleter.Delete(ctx, exec.BuildIndexKeyRecord(tbl, idx, e.vals, e.rowID)); err != nil {
			return err
		}
	}
	for _, e := range entries {
		includes, err := exec.IndexIncludesRow(tbl, idx, e.vals, nil)
		if err != nil || !includes {
			continue
		}
		inserter := &btree.IndexInserter{Tx: tx, RootPage: pager.PageNo(idx.RootPage), PageSize: pageSize, Reserved: reserved, Unique: idx.Unique, KeySpecs: exec.IndexKeySpecs(tbl, idx)}
		if err := inserter.Insert(ctx, exec.BuildIndexKeyRecord(tbl, idx, e.vals, e.rowID)); err != nil {
			return err
		}
	}
	return nil
}

// quoteIdent double-quotes an identifier for embedding in generated SQL.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// execVacuum implements VACUUM and VACUUM INTO: the database is rebuilt
// into a fresh file (schema replayed, rows copied) and, for the
// in-place form, atomically swapped over the original.
func (s *Stmt) execVacuum(ctx context.Context, st *ast.VacuumStmt) (driver.Result, error) {
	if s.conn.openTx != nil {
		return nil, fmt.Errorf("cannot VACUUM from within a transaction")
	}
	if st.Target != "" {
		if _, err := os.Stat(st.Target); err == nil {
			return nil, fmt.Errorf("cannot VACUUM into an existing file: %s", st.Target)
		}
		if err := vacuumCopy(ctx, s.conn, st.Target); err != nil {
			return nil, err
		}
		return &ExecResult{}, nil
	}
	// In-place VACUUM: rebuild into a temporary file next to the
	// database, then swap it over atomically.
	dir := filepath.Dir(s.conn.databasePath)
	tmp := filepath.Join(dir, fmt.Sprintf(".cbs-vacuum-%d", os.Getpid()))
	_ = os.Remove(tmp)
	if err := vacuumCopy(ctx, s.conn, tmp); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	c := s.conn
	// TEMP tables and views are connection-scoped: they never appear in
	// sqlite_schema, so the rebuilt file does not contain them. Snapshot
	// their definitions (and, for tables, their rows) before the old
	// pager closes, then recreate them in the reopened connection
	// (SQLite's VACUUM likewise leaves the TEMP store untouched).
	type tempTableCopy struct {
		name string
		sql  string
		cols []string
		rows [][]driver.Value
	}
	var tempTables []tempTableCopy
	for _, tbl := range c.catalog.TempTables {
		copyCols := make([]string, 0, len(tbl.Columns))
		for _, col := range tbl.Columns {
			if col.Generated == nil {
				copyCols = append(copyCols, quoteIdent(col.Name))
			}
		}
		sel := "SELECT " + strings.Join(copyCols, ", ") + " FROM " + quoteIdent(tbl.Name)
		stmt, err := c.PrepareContext(ctx, sel)
		if err != nil {
			return nil, fmt.Errorf("VACUUM: prepare temp table %s: %w", tbl.Name, err)
		}
		rows, err := queryStmt(ctx, stmt, nil)
		if err != nil {
			_ = stmt.Close()
			return nil, fmt.Errorf("VACUUM: query temp table %s: %w", tbl.Name, err)
		}
		var all [][]driver.Value
		dest := make([]driver.Value, len(copyCols))
		for {
			if err := rows.Next(dest); err != nil {
				break
			}
			row := make([]driver.Value, len(dest))
			copy(row, dest)
			all = append(all, row)
		}
		rows.Close()
		_ = stmt.Close()
		tempTables = append(tempTables, tempTableCopy{name: tbl.Name, sql: tbl.SQL, cols: copyCols, rows: all})
	}
	var tempViews []*analyzer.View
	for _, v := range c.catalog.TempViews {
		tempViews = append(tempViews, v)
	}
	// Close every handle the current connection holds (pager, WAL and
	// the raw WAL file), then drop the stale -wal file and rename the
	// rebuilt database over the original. Closing the raw WAL file is
	// essential on Windows: wal.Close only marks the WAL closed, and an
	// orphaned handle blocks the rename/remove below.
	if c.closer != nil {
		c.closer()
	}
	_ = os.Remove(c.databasePath + "-wal")
	if err := os.Rename(tmp, c.databasePath); err != nil {
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("VACUUM: swap failed: %w", err)
	}
	// The rebuild was written through the temporary connection's WAL;
	// move it alongside the new main file.
	if _, err := os.Stat(tmp + "-wal"); err == nil {
		_ = os.Rename(tmp+"-wal", c.databasePath+"-wal")
	}

	reopened, err := OpenLocalFile(ctx, c.databasePath, "rw")
	if err != nil {
		return nil, fmt.Errorf("VACUUM: reopen failed: %w", err)
	}
	c.pager = reopened.pager
	c.wpager = reopened.wpager
	c.wal = reopened.wal
	c.hdr = reopened.hdr
	c.catalog = reopened.catalog
	// The reopened connection owns fresh file handles; transfer its
	// closer so Conn.Close releases them (otherwise the database file
	// stays locked on Windows).
	c.closer = reopened.closer
	c.pristine = false
	c.schemaVersion++
	// Recreate connection-scoped TEMP objects in the rebuilt database.
	for _, tc := range tempTables {
		if tc.sql == "" {
			continue
		}
		ddl, err := reopened.PrepareContext(ctx, tc.sql)
		if err != nil {
			return nil, fmt.Errorf("VACUUM: recreate temp table: %w", err)
		}
		if _, err := execStmt(ctx, ddl, nil); err != nil {
			_ = ddl.Close()
			return nil, fmt.Errorf("VACUUM: recreate temp table: %w", err)
		}
		_ = ddl.Close()
		colCount := len(tc.cols)
		placeholders := strings.TrimSuffix(strings.Repeat("?,", colCount), ",")
		ins, err := reopened.PrepareContext(ctx, "INSERT INTO "+quoteIdent(tc.name)+" ("+strings.Join(tc.cols, ", ")+") VALUES ("+placeholders+")")
		if err != nil {
			return nil, fmt.Errorf("VACUUM: prepare temp insert: %w", err)
		}
		var batch []driver.NamedValue
		for _, row := range tc.rows {
			for _, v := range row {
				batch = append(batch, driver.NamedValue{Ordinal: len(batch) + 1, Value: v})
			}
			if len(batch) >= colCount*50 {
				if _, err := vacuumInsertBatch(ctx, reopened, ins, tc.name, colCount, batch); err != nil {
					_ = ins.Close()
					return nil, fmt.Errorf("VACUUM: copy into temp table: %w", err)
				}
				batch = batch[:0]
			}
		}
		if len(batch) > 0 {
			if _, err := vacuumInsertBatch(ctx, reopened, ins, tc.name, colCount, batch); err != nil {
				_ = ins.Close()
				return nil, fmt.Errorf("VACUUM: copy into temp table: %w", err)
			}
		}
		_ = ins.Close()
	}
	for _, v := range tempViews {
		if v.SQL == "" {
			continue
		}
		ddl, err := reopened.PrepareContext(ctx, v.SQL)
		if err != nil {
			return nil, fmt.Errorf("VACUUM: recreate temp view: %w", err)
		}
		if _, err := execStmt(ctx, ddl, nil); err != nil {
			_ = ddl.Close()
			return nil, fmt.Errorf("VACUUM: recreate temp view: %w", err)
		}
		_ = ddl.Close()
	}
	// The recreate statements committed through reopened, and each
	// schema-changing commit replaced its catalog; re-sync the live
	// connection so the recreated TEMP objects stay visible to
	// statements on c (regression: TEMP views vanished after VACUUM
	// when a TEMP table was recreated first).
	c.catalog = reopened.catalog
	c.schemaVersion = reopened.schemaVersion

	return &ExecResult{}, nil
}

// vacuumCopy rebuilds the source database into a fresh file at target:
// the schema DDL is replayed and every table's rows are copied through
// a second connection, then the header version fields are preserved.
func vacuumCopy(ctx context.Context, src *Conn, target string) error {
	dst, err := OpenLocalFile(ctx, target, "rw")
	if err != nil {
		return errs.Wrap(errs.CantOpen, "unable to open database file", err)
	}
	defer dst.Close()

	execDDL := func(sqlText string) error {
		stmt, err := dst.PrepareContext(ctx, sqlText)
		if err != nil {
			return err
		}
		_, err = execStmt(ctx, stmt, nil)
		_ = stmt.Close()
		return err
	}
	// 1. Schema: tables, then their indexes, then views (creation order

	for _, tbl := range src.catalog.Tables() {
		if tbl.SQL != "" {
			if err := execDDL(tbl.SQL); err != nil {
				return fmt.Errorf("VACUUM: replay %s: %w", tbl.Name, err)
			}
		}
	}
	for _, tbl := range src.catalog.Tables() {
		for _, idx := range tbl.Indexes {
			if idx.SQL != "" && !idx.PrimaryKey {
				if err := execDDL(idx.SQL); err != nil {
					return fmt.Errorf("VACUUM: replay index %s: %w", idx.Name, err)
				}
			}
		}
	}
	for _, view := range src.catalog.Views() {
		if view.SQL != "" {
			if err := execDDL(view.SQL); err != nil {
				return fmt.Errorf("VACUUM: replay view %s: %w", view.Name, err)
			}
		}
	}

	// Triggers reference tables, so they are replayed after tables,
	// indexes and views (SQLite's VACUUM preserves them).
	for _, trg := range src.catalog.Triggers() {
		if trg.SQL != "" {
			if err := execDDL(trg.SQL); err != nil {
				return fmt.Errorf("VACUUM: replay trigger %s: %w", trg.Name, err)
			}
		}
	}
	// 2. Header version fields (read live: PRAGMA writes go to the page,
	// not the in-memory header struct).
	liveHdr := src.hdr
	if page, err := src.pager.ReadPage(ctx, 1); err == nil {
		if h, err := format.DecodeDBHeader(page[:format.HeaderSize]); err == nil {
			liveHdr = h
		}
	}
	if stmt, err := dst.PrepareContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", liveHdr.UserVersion)); err != nil {
		return fmt.Errorf("VACUUM: set user_version: %w", err)
	} else if _, err := execStmt(ctx, stmt, nil); err != nil {
		_ = stmt.Close()
		return fmt.Errorf("VACUUM: set user_version: %w", err)
	} else if err := stmt.Close(); err != nil {
		return fmt.Errorf("VACUUM: close user_version stmt: %w", err)
	}
	if stmt, err := dst.PrepareContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", liveHdr.ApplicationID)); err != nil {
		return fmt.Errorf("VACUUM: set application_id: %w", err)
	} else if _, err := execStmt(ctx, stmt, nil); err != nil {
		_ = stmt.Close()
		return fmt.Errorf("VACUUM: set application_id: %w", err)
	} else if err := stmt.Close(); err != nil {
		return fmt.Errorf("VACUUM: close application_id stmt: %w", err)
	}
	// 3. Row data. Generated columns are excluded from both the SELECT
	// Copy rows with triggers suppressed: the rebuilt schema already
	// contains the trigger definitions, and firing them during the
	// copy would double-write the tables they modify (SQLite
	// VACUUM likewise copies data without firing triggers).
	dst.suppressTriggers = true
	defer func() { dst.suppressTriggers = false }()
	// and the INSERT: their values are recomputed on the destination
	// (SQLite's VACUUM likewise never copies generated columns).
	for _, tbl := range src.catalog.Tables() {
		// sqlite_schema is the schema b-tree rooted at page 1: it is
		// queryable as a table but has no data rows of its own to
		// copy (SQLite never copies it during VACUUM either).
		if strings.EqualFold(tbl.Name, "sqlite_schema") || strings.EqualFold(tbl.Name, "sqlite_master") {
			continue
		}
		copyCols := make([]string, 0, len(tbl.Columns))
		for _, col := range tbl.Columns {
			if col.Generated != nil {
				continue
			}
			copyCols = append(copyCols, quoteIdent(col.Name))
		}
		sel := "SELECT " + strings.Join(copyCols, ", ") + " FROM " + quoteIdent(tbl.Name)
		stmt, err := src.PrepareContext(ctx, sel)
		if err != nil {
			return fmt.Errorf("VACUUM: prepare source %s: %w", tbl.Name, err)
		}
		rows, err := queryStmt(ctx, stmt, nil)
		if err != nil {
			_ = stmt.Close()
			return fmt.Errorf("VACUUM: query source %s: %w", tbl.Name, err)
		}
		colCount := len(copyCols)
		placeholders := strings.TrimSuffix(strings.Repeat("?,", colCount), ",")
		ins, err := dst.PrepareContext(ctx, "INSERT INTO "+quoteIdent(tbl.Name)+" ("+strings.Join(copyCols, ", ")+") VALUES ("+placeholders+")")
		if err != nil {
			rows.Close()
			_ = stmt.Close()
			return err
		}
		cols := rows.Columns()
		var batch []driver.NamedValue
		for {
			dest := make([]driver.Value, len(cols))
			dests := make([]driver.Value, len(cols))
			for i := range dest {
				dests[i] = dest[i]
			}
			if err := rows.Next(dests); err != nil {
				break
			}
			dest = dests
			for _, v := range dest {
				batch = append(batch, driver.NamedValue{Ordinal: len(batch) + 1, Value: v})
			}
			if len(batch) >= colCount*50 {
				if _, err := vacuumInsertBatch(ctx, dst, ins, tbl.Name, colCount, batch); err != nil {
					rows.Close()
					_ = ins.Close()
					_ = stmt.Close()
					return fmt.Errorf("VACUUM: copy into %s: %w", tbl.Name, err)
				}
				batch = batch[:0]
			}
		}
		if len(batch) > 0 {
			if _, err := vacuumInsertBatch(ctx, dst, ins, tbl.Name, colCount, batch); err != nil {
				rows.Close()
				_ = ins.Close()
				_ = stmt.Close()
				return err
			}
		}
		rows.Close()
		_ = ins.Close()
		_ = stmt.Close()
	}
	return nil
}

// prepareDmlSubqueries plans scalar/EXISTS/IN subqueries inside UPDATE
// SET and WHERE expressions.
func (s *Stmt) prepareDmlSubqueries(st *ast.UpdateStmt, cat *analyzer.Catalog, params *exec.EvalContext) error {
	for _, us := range st.Sets {
		if err := walkPrepareExists(us.Value, cat, s.conn.pager, s.attached, params, nil); err != nil {
			return err
		}
	}
	if st.Where != nil {
		return walkPrepareExists(st.Where, cat, s.conn.pager, s.attached, params, nil)
	}
	return nil
}

// execUpdateFrom executes UPDATE ... FROM: the target table is joined
// with the FROM sources and SET/WHERE are evaluated over the joined rows.
func (s *Stmt) execUpdateFrom(ctx context.Context, st *ast.UpdateStmt, tbl *analyzer.Table, params *exec.EvalContext) (driver.Result, error) {
	ua, err := analyzer.AnalyzeUpdate(st, s.catalog)
	if err != nil {
		return nil, fmt.Errorf("update-from: %w", err)
	}
	idx := 0
	joinIt, err := buildFromItem(s.conn.pager, s.attached, ua.JoinTree, ua.Sources, ua.ColumnOffsets, &idx, params, nil, false)
	if err != nil {
		return nil, err
	}
	rowidSlot := -1
	if analyzer.HasRowID(tbl) {
		rowidSlot = ua.TargetOffset + ua.TargetWidth
	}
	sets := make([]exec.UpdateSet, len(st.Sets))
	for i, us := range st.Sets {
		ordinal := -1
		for j, c := range tbl.Columns {
			if strings.EqualFold(c.Name, us.Column) {
				ordinal = j
				break
			}
		}
		if ordinal < 0 {
			return nil, fmt.Errorf("%w: column %s", analyzer.ErrColumnNotFound, us.Column)
		}
		if tbl.Columns[ordinal].Generated != nil {
			return nil, fmt.Errorf("cannot UPDATE generated column %s", us.Column)
		}
		ev, err := exec.Compile(us.Value)
		if err != nil {
			return nil, err
		}
		sets[i] = exec.UpdateSet{ColIdx: ordinal, Eval: ev}
	}
	var where exec.Eval
	if st.Where != nil {
		var err error
		where, err = exec.Compile(st.Where)
		if err != nil {
			return nil, err
		}
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ue := &exec.UpdateExec{
			Tx: tx, Table: tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s},
			Sets: sets, Where: where, Params: params,
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Triggers:          s.catalog.TriggersFor(tbl.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
			Join:              joinIt,
			TargetOffset:      ua.TargetOffset,
			TargetRowIDSlot:   rowidSlot,
		}
		r, err := ue.RunJoin(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{rowsAffected: r.RowsAffected}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

func (s *Stmt) execUpdate(ctx context.Context, st *ast.UpdateStmt, params *exec.EvalContext) (driver.Result, error) {
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		if view := s.catalog.LookupView(st.Table.Name); view != nil {
			return s.execInsteadOfViewUpdate(ctx, st, view, params)
		}
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	if tbl.Virtual {
		if vt, ok := tbl.VirtualTbl.(vtab.Table); ok && vt != nil {
			return s.execVtabUpdate(ctx, st, tbl, vt, params)
		}
	}
	if st.From != nil {
		return s.execUpdateFrom(ctx, st, tbl, params)
	}

	// Resolve column references in SET RHS expressions and WHERE, and
	// plan any scalar/EXISTS/IN subqueries inside them.
	sels, err := s.compileWhereForTable(st.Where, tbl)
	if err != nil {
		return nil, err
	}
	sets := make([]exec.UpdateSet, len(st.Sets))
	for i, us := range st.Sets {
		idx := -1
		for j, c := range tbl.Columns {
			if equalFold(c.Name, us.Column) {
				idx = j
				break
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("%w: column %s", analyzer.ErrColumnNotFound, us.Column)
		}
		if tbl.Columns[idx].Generated != nil {
			return nil, fmt.Errorf("cannot UPDATE generated column %s", us.Column)
		}
		// SET RHS: bind any column refs to the table.
		if err := bindExprColumns(us.Value, tbl); err != nil {
			return nil, err
		}
		sets[i] = exec.UpdateSet{ColIdx: idx}
	}
	// Plan scalar/EXISTS/IN subqueries inside SET/WHERE, then compile.
	dmlCat, err := s.dmlCatalog(st.With)
	if err != nil {
		return nil, err
	}
	if err := s.prepareDmlSubqueries(st, dmlCat, params); err != nil {
		return nil, err
	}
	for i, us := range st.Sets {
		ev, err := exec.Compile(us.Value)
		if err != nil {
			return nil, err
		}
		sets[i].Eval = ev
	}

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ue := &exec.UpdateExec{
			Tx: tx, Table: tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s}, Sets: sets, Where: sels, Params: params,
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			ConflictAction:    st.ConflictAction,
			FK:                s.foreignKeyOptions(),
			Triggers:          s.catalog.TriggersFor(tbl.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
		}
		r, err := ue.Run(ctx)
		if err != nil {
			return &ExecResult{rowsAffected: r.RowsAffected}, false, err
		}
		return &ExecResult{rowsAffected: r.RowsAffected}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// rejectGeneratedAssignments prevents direct writes to GENERATED ALWAYS
// columns. Their values are computed by the executor only when base columns
// change; silently overwriting an explicit user value is not SQLite behavior.
func rejectGeneratedAssignments(table *analyzer.Table, columns []int) error {
	for _, index := range columns {
		if index >= 0 && index < len(table.Columns) && table.Columns[index].Generated != nil {
			return fmt.Errorf("cannot INSERT into generated column %s", table.Columns[index].Name)
		}
	}
	return nil
}

func (s *Stmt) execDelete(ctx context.Context, st *ast.DeleteStmt, params *exec.EvalContext) (driver.Result, error) {
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		if view := s.catalog.LookupView(st.Table.Name); view != nil {
			return s.execInsteadOfViewDelete(ctx, st, view, params)
		}
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	if tbl.Virtual {
		if vt, ok := tbl.VirtualTbl.(vtab.Table); ok && vt != nil {
			return s.execVtabDelete(ctx, st, tbl, vt, params)
		}
	}
	if st.Where != nil {
		if err := bindExprColumns(st.Where, tbl); err != nil {
			return nil, err
		}
		dmlCat, err := s.dmlCatalog(st.With)
		if err != nil {
			return nil, err
		}
		if err := walkPrepareExists(st.Where, dmlCat, s.conn.pager, s.attached, params, nil); err != nil {
			return nil, err
		}
	}
	var wherEval exec.Eval
	if st.Where != nil {
		var err error
		wherEval, err = exec.Compile(st.Where)
		if err != nil {
			return nil, err
		}
	}

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		de := &exec.DeleteExec{
			Tx: tx, Table: tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s}, Where: wherEval, Params: params,
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			FK:                s.foreignKeyOptions(),
			Triggers:          s.catalog.TriggersFor(tbl.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
		}
		r, err := de.Run(ctx)
		if err != nil {
			return &ExecResult{rowsAffected: r.RowsAffected, indirectChanges: r.IndirectChanges}, false, err
		}
		return &ExecResult{rowsAffected: r.RowsAffected, indirectChanges: r.IndirectChanges}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

func (s *Stmt) execCreateTable(ctx context.Context, st *ast.CreateTableStmt, params *exec.EvalContext) (driver.Result, error) {
	// CREATE TABLE ... AS SELECT: resolve and run the SELECT before the
	// table exists (SQLite semantics: FROM sources resolve against the
	// pre-existing catalog, so a self-referential CTAS reads the old
	// table), then create the table and populate it inside one transaction.
	var ctasCols []analyzer.Column
	var ctasRows [][]exec.Eval
	if st.AsSelect != nil {
		// SQLite skips the SELECT entirely when IF NOT EXISTS finds the
		// table already present; mirror that before resolving anything.
		if st.IfNotExists && s.catalog.Lookup(st.Name) != nil {
			return &ExecResult{}, nil
		}
		dmlCat, err := s.dmlCatalog(st.AsSelect.With)
		if err != nil {
			return nil, err
		}
		analyzed, err := analyzer.Analyze(st.AsSelect, dmlCat)
		if err != nil {
			return nil, fmt.Errorf("create-table-as-select: %w", err)
		}
		plan, err := buildPlan(s.conn.pager, s.attached, analyzed, params, nil)
		if err != nil {
			return nil, err
		}
		ctasCols = ctasColumns(analyzed)
		width := len(ctasCols)
		if err := plan.Open(ctx); err != nil {
			return nil, err
		}
		for {
			r, err := plan.Next(ctx)
			if err != nil {
				plan.Close(ctx)
				return nil, err
			}
			if r == nil {
				break
			}
			evals := make([]exec.Eval, width)
			for j := 0; j < width; j++ {
				if j < len(r.Values) {
					v := r.Values[j]
					evals[j] = func(*exec.Row, *exec.EvalContext) (format.Value, error) { return v, nil }
				} else {
					evals[j] = func(*exec.Row, *exec.EvalContext) (format.Value, error) {
						return format.Value{Kind: format.ValueNull}, nil
					}
				}
			}
			ctasRows = append(ctasRows, evals)
		}
		plan.Close(ctx)
	}

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		stmt := st
		if ctasCols != nil {
			// SQLite stores CTAS schema text as a regenerated plain
			// CREATE TABLE (no AS SELECT), so schema reload recreates
			// the table without re-running the SELECT.
			stmt = ctasCreateStmt(st, ctasCols)
		}
		ce := &exec.CreateTableExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: stmt,
		}
		r, err := ce.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		if ctasCols != nil {
			tbl := s.catalog.Lookup(st.Name)
			if tbl == nil {
				return nil, false, fmt.Errorf("exec: CTAS table %q not registered", st.Name)
			}
			colIdxs := make([]int, len(tbl.Columns))
			for i := range colIdxs {
				colIdxs[i] = i
			}
			ie := &exec.InsertExec{
				Tx: tx, Table: tbl, Catalog: exec.WrapCatalog(s.catalog),
				Cols: colIdxs, Rows: ctasRows, Params: params,
				PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
				FK: s.foreignKeyOptions(),
			}
			if _, err := ie.Run(ctx); err != nil {
				return nil, false, err
			}
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// ctasColumns derives the columns of CREATE TABLE ... AS SELECT from the
// analyzed SELECT. Names follow SQLite's sqlite3ColumnsFromExprList (AS
// aliases and bare column names win; duplicates get ":N" suffixes) and
// types follow createTableStmt's affinity mapping (BLOB columns have no
// declared type, INTEGER becomes "INT", NUMERIC becomes "NUM").
func ctasColumns(analyzed *analyzer.Analyzed) []analyzer.Column {
	names := analyzed.OutputNames
	var affs []analyzer.Affinity
	if analyzed.Union != nil {
		affs = analyzed.UnionAffinities
	} else {
		affs = make([]analyzer.Affinity, len(analyzed.OutputCols))
		for i, rc := range analyzed.OutputCols {
			affs[i] = ctasExprAffinity(rc.Expr)
		}
	}
	cols := make([]analyzer.Column, len(names))
	seen := make(map[string]bool, len(names))
	for i, name := range names {
		aff := analyzer.AffinityNone
		if i < len(affs) {
			aff = affs[i]
		}
		if aff == analyzer.AffinityNone {
			aff = analyzer.AffinityBlob
		}
		cols[i] = analyzer.Column{Name: ctasUniqueName(name, seen), DeclType: ctasTypeName(aff), Affinity: aff}
	}
	return cols
}

// ctasExprAffinity mirrors sqlite3ExprAffinity for CTAS typing: column
// references carry their column affinity, CAST uses the cast type, and
// everything else (literals, arithmetic, functions) has no affinity and
// falls back to BLOB, exactly like SQLite's CTAS default.
func ctasExprAffinity(e ast.Expr) analyzer.Affinity {
	switch v := e.(type) {
	case *ast.ColumnRef:
		if v.Resolved != nil {
			return analyzer.Affinity(v.Resolved.Affinity)
		}
	case *ast.CollateExpr:
		return ctasExprAffinity(v.Expr)
	case *ast.ParenExpr:
		return ctasExprAffinity(v.Expr)
	case *ast.FuncCall:
		if strings.EqualFold(v.Name, "CAST") && len(v.Args) >= 2 {
			if lit, ok := v.Args[1].(*ast.Literal); ok && lit.Kind == ast.LitString {
				return analyzer.AffinityForDeclType(lit.Str)
			}
		}
	}
	return analyzer.AffinityNone
}

// ctasTypeName maps a CTAS column affinity to the type name SQLite stores
// in the regenerated schema text (azType table in createTableStmt).
func ctasTypeName(aff analyzer.Affinity) string {
	switch aff {
	case analyzer.AffinityText:
		return "TEXT"
	case analyzer.AffinityInteger:
		return "INT"
	case analyzer.AffinityReal:
		return "REAL"
	case analyzer.AffinityNumeric:
		return "NUM"
	}
	return ""
}

// ctasUniqueName makes an output name unique, mimicking SQLite: repeated
// names get ":N" suffixes and a previous suffix is stripped first
// (x -> x:1 -> x:2), so renames stay deterministic.
func ctasUniqueName(name string, seen map[string]bool) string {
	candidate := name
	lower := strings.ToLower(candidate)
	for counter := 1; seen[lower]; counter++ {
		base := candidate
		if i := strings.LastIndexByte(base, ':'); i > 0 {
			j := i + 1
			for j < len(base) && base[j] >= '0' && base[j] <= '9' {
				j++
			}
			if j > i+1 && j == len(base) {
				base = base[:i]
			}
		}
		candidate = base + ":" + strconv.Itoa(counter)
		lower = strings.ToLower(candidate)
	}
	seen[lower] = true
	return candidate
}

// ctasCreateStmt rebuilds a CREATE TABLE statement from the CTAS-derived
// columns, producing the plain schema text SQLite stores for CTAS tables
// (affinity-mapped types, identifiers quoted like identPut).
func ctasCreateStmt(st *ast.CreateTableStmt, cols []analyzer.Column) *ast.CreateTableStmt {
	stmt := *st
	stmt.AsSelect = nil
	stmt.Cols = make([]ast.ColumnDef, len(cols))
	parts := make([]string, len(cols))
	for i, c := range cols {
		stmt.Cols[i] = ast.ColumnDef{Name: c.Name, Type: c.DeclType}
		def := ctasQuoteIdent(c.Name)
		if c.DeclType != "" {
			def += " " + c.DeclType
		}
		parts[i] = def
	}
	stmt.SQL = "CREATE TABLE " + ctasQuoteIdent(st.Name) + "(" + strings.Join(parts, ",") + ")"
	return &stmt
}

// ctasQuoteIdent quotes an identifier like SQLite's identPut: plain
// [A-Za-z_][A-Za-z0-9_]* names that are not keywords stay bare, everything
// else is double-quoted with embedded quotes doubled.
func ctasQuoteIdent(name string) string {
	if name == "" {
		return "\"\""
	}
	plain := true
	for i := 0; i < len(name); i++ {
		c := name[i]
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !alnum && c != '_' {
			plain = false
			break
		}
		if i == 0 && c >= '0' && c <= '9' {
			plain = false
			break
		}
	}
	if plain && !lexer.IsKeyword(strings.ToUpper(name)) {
		return name
	}
	return "\"" + strings.ReplaceAll(name, "\"", "\"\"") + "\""
}

func (s *Stmt) execDropTable(ctx context.Context, st *ast.DropTableStmt) (driver.Result, error) {
	// A virtual table owns shadow tables (FTS/RTree); DROP TABLE removes
	// their schema rows together with the virtual table's (SQLite
	// semantics). TEMP tables shadow regular ones and never own shadows.
	var shadows []string
	if !s.catalog.HasTempTable(st.Name) {
		if tbl := s.catalog.Lookup(st.Name); tbl != nil && tbl.Virtual && tbl.VirtualTbl != nil {
			if so, ok := tbl.VirtualTbl.(vtab.ShadowOwner); ok {
				shadows = so.ShadowTables()
			}
		}
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		de := &exec.DropTableExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: st, ShadowTables: shadows,
		}
		r, err := de.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execDropIndex(ctx context.Context, st *ast.DropIndexStmt) (driver.Result, error) {
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		de := &exec.DropIndexExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog), SchemaRoot: pager.PageNo(1),
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage), Stmt: st,
		}
		r, err := de.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execDropSchemaObject(ctx context.Context, objectType, name string, ifExists bool) (driver.Result, error) {
	// TEMP views live only in the connection catalog; dropping one never
	// touches sqlite_schema.
	if objectType == "view" && s.catalog.HasTempView(name) {
		s.catalog.RemoveTempView(name)
		return &ExecResult{}, nil
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		de := &exec.DropSchemaObjectExec{Tx: tx, Catalog: exec.WrapCatalog(s.catalog), SchemaRoot: pager.PageNo(1),
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage), ObjectType: objectType, Name: name, IfExists: ifExists}
		r, err := de.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execCreateTrigger(ctx context.Context, st *ast.CreateTriggerStmt) (driver.Result, error) {
	tbl := s.catalog.Lookup(st.Table)
	view := s.catalog.LookupView(st.Table)
	if tbl == nil && view == nil {
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table)
	}
	if st.Timing == ast.TriggerInsteadOf && tbl != nil {
		return nil, fmt.Errorf("cannot create INSTEAD OF trigger on table: %s", st.Table)
	}
	if st.Timing != ast.TriggerInsteadOf && view != nil {
		return nil, fmt.Errorf("cannot create trigger on view: %s", st.Table)
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		te := &exec.CreateTriggerExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: st,
		}
		r, err := te.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execAlterTable(ctx context.Context, st *ast.AlterTableStmt) (driver.Result, error) {
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ae := &exec.AlterTableExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: st,
		}
		r, err := ae.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execCreateView(ctx context.Context, st *ast.CreateViewStmt) (driver.Result, error) {
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ve := &exec.CreateViewExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog), SchemaRoot: pager.PageNo(1),
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: st,
		}
		r, err := ve.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execCreateIndex(ctx context.Context, st *ast.CreateIndexStmt) (driver.Result, error) {
	tbl := s.catalog.Lookup(st.Table)
	if tbl == nil {
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table)
	}
	// Resolve key terms: column names → ordinals; expression keys use cid=-2.
	colOrdinals := make([]int, 0, len(st.Keys))
	for _, key := range st.Keys {
		if key.Column == "" {
			if key.Expr == nil {
				return nil, fmt.Errorf("%w: empty index key", ErrUnsupported)
			}
			if countExprParams(key.Expr) != 0 {
				return nil, fmt.Errorf("parameters are prohibited in index expressions")
			}
			if !partialIndexPredicateIsDeterministic(key.Expr) {
				return nil, fmt.Errorf("non-deterministic functions are prohibited in index expressions")
			}
			if err := bindExprColumns(key.Expr, tbl); err != nil {
				return nil, err
			}
			colOrdinals = append(colOrdinals, -2)
			continue
		}
		idx := -1
		for i, c := range tbl.Columns {
			if equalFold(c.Name, key.Column) {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("%w: column %s.%s", analyzer.ErrColumnNotFound, tbl.Name, key.Column)
		}
		colOrdinals = append(colOrdinals, idx)
	}
	if st.Where != nil {
		if countExprParams(st.Where) != 0 {
			return nil, fmt.Errorf("parameters are prohibited in partial index WHERE clauses")
		}
		if !partialIndexPredicateIsDeterministic(st.Where) {
			return nil, fmt.Errorf("non-deterministic functions are prohibited in partial index WHERE clauses")
		}
		if _, err := s.compileWhereForTable(st.Where, tbl); err != nil {
			return nil, err
		}
	}

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ie := &exec.CreateIndexExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			Table: tbl, ColOrdinals: colOrdinals, Keys: st.Keys,
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: st,
		}
		r, err := ie.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// partialIndexPredicateIsDeterministic accepts only row-deterministic scalar
// expressions. ContextFn-backed functions (such as date/time) observe the
// statement clock and therefore cannot define stable index membership.
func partialIndexPredicateIsDeterministic(expression ast.Expr) bool {
	var walk func(ast.Expr) bool
	walk = func(expr ast.Expr) bool {
		switch node := expr.(type) {
		case nil, *ast.Literal, *ast.ColumnRef:
			return true
		case *ast.Param, *ast.SubqueryExpr, *ast.ExistsExpr, *ast.InSubqueryExpr, *ast.MatchExpr:
			return false
		case *ast.UnaryOp:
			return walk(node.Expr)
		case *ast.BinaryOp:
			return walk(node.Left) && walk(node.Right)
		case *ast.IsNullExpr:
			return walk(node.Expr)
		case *ast.IsDistinctFromExpr:
			return walk(node.Left) && walk(node.Right)
		case *ast.InListExpr:
			if !walk(node.Expr) {
				return false
			}
			for _, value := range node.Values {
				if !walk(value) {
					return false
				}
			}
			return true
		case *ast.BetweenExpr:
			return walk(node.Expr) && walk(node.Lower) && walk(node.Upper)
		case *ast.LikeExpr:
			return walk(node.Expr) && walk(node.Pattern) && walk(node.Escape)
		case *ast.ParenExpr:
			return walk(node.Expr)
		case *ast.CaseExpr:
			if !walk(node.CaseExpr) {
				return false
			}
			for _, branch := range node.Whens {
				if !walk(branch.When) || !walk(branch.Then) {
					return false
				}
			}
			return walk(node.Else)
		case *ast.FuncCall:
			if !exec.IsDeterministicScalar(node.Name) || node.Over != nil || node.Filter != nil {
				return false
			}
			for _, arg := range node.Args {
				if !walk(arg) {
					return false
				}
			}
			return true
		}
		return false
	}
	return walk(expression)
}

// compileWhereForTable binds ColumnRef.Resolved against tbl and compiles
// the (optional) WHERE clause.
func (s *Stmt) compileWhereForTable(where ast.Expr, tbl *analyzer.Table) (exec.Eval, error) {
	if where == nil {
		return nil, nil
	}
	if err := bindExprColumns(where, tbl); err != nil {
		return nil, err
	}
	return exec.Compile(where)
}

// bindExprColumns walks an expression tree and binds any ColumnRef to tbl.
// Used for DML (UPDATE/DELETE) WHERE / SET RHS where the analyzer's
// general path isn't a great fit (we don't go through Analyze for DML in
// we bind directly).
func bindExprColumns(e ast.Expr, tbl *analyzer.Table) error {
	if e == nil {
		return nil
	}
	switch v := e.(type) {
	case *ast.Literal, *ast.Param:
		return nil
	case *ast.ColumnRef:
		idx := -1
		for i, c := range tbl.Columns {
			if equalFold(c.Name, v.Column) {
				idx = i
				break
			}
		}
		if idx < 0 {
			switch strings.ToLower(v.Column) {
			case "rowid", "oid", "_rowid_":
				// Hidden rowid slot: SlotIndex = len(Columns).
				v.Resolved = &ast.ResolvedColumn{
					TableIndex: 0, ColIndex: -1, SlotIndex: len(tbl.Columns),
					Name: v.Column, Affinity: uint8(analyzer.AffinityInteger),
				}
				return nil
			}
			return fmt.Errorf("%w: %s", analyzer.ErrColumnNotFound, v.Column)
		}
		v.Resolved = &ast.ResolvedColumn{
			TableIndex: 0, ColIndex: idx, SlotIndex: idx, Name: tbl.Columns[idx].Name,
			Affinity: uint8(tbl.Columns[idx].Affinity),
		}
		return nil
	case *ast.UnaryOp:
		return bindExprColumns(v.Expr, tbl)
	case *ast.IsDistinctFromExpr:
		if err := bindExprColumns(v.Left, tbl); err != nil {
			return err
		}
		return bindExprColumns(v.Right, tbl)
	case *ast.BinaryOp:
		if err := bindExprColumns(v.Left, tbl); err != nil {
			return err
		}
		return bindExprColumns(v.Right, tbl)
	case *ast.FuncCall:
		for _, a := range v.Args {
			if err := bindExprColumns(a, tbl); err != nil {
				return err
			}
		}
		if v.Filter != nil {
			if err := bindExprColumns(v.Filter, tbl); err != nil {
				return err
			}
		}
		return nil
	case *ast.CaseExpr:
		if v.CaseExpr != nil {
			if err := bindExprColumns(v.CaseExpr, tbl); err != nil {
				return err
			}
		}
		for i := range v.Whens {
			if err := bindExprColumns(v.Whens[i].When, tbl); err != nil {
				return err
			}
			if err := bindExprColumns(v.Whens[i].Then, tbl); err != nil {
				return err
			}
		}
		return bindExprColumns(v.Else, tbl)
	case *ast.IsNullExpr:
		return bindExprColumns(v.Expr, tbl)
	case *ast.InListExpr:
		if err := bindExprColumns(v.Expr, tbl); err != nil {
			return err
		}
		for _, x := range v.Values {
			if err := bindExprColumns(x, tbl); err != nil {
				return err
			}
		}
		return nil
	case *ast.BetweenExpr:
		if err := bindExprColumns(v.Expr, tbl); err != nil {
			return err
		}
		if err := bindExprColumns(v.Lower, tbl); err != nil {
			return err
		}
		return bindExprColumns(v.Upper, tbl)
	case *ast.LikeExpr:
		if err := bindExprColumns(v.Expr, tbl); err != nil {
			return err
		}
		if err := bindExprColumns(v.Pattern, tbl); err != nil {
			return err
		}
		return bindExprColumns(v.Escape, tbl)
	case *ast.ParenExpr:
		return bindExprColumns(v.Expr, tbl)
	case *ast.InSubqueryExpr:
		// Bind the IN operand; the subquery body is analyzed separately.
		return bindExprColumns(v.Expr, tbl)
	case *ast.ExistsExpr:
		return nil
	case *ast.SubqueryExpr:
		return nil
	case *ast.CollateExpr:
		return bindExprColumns(v.Expr, tbl)
	case *ast.MatchExpr:
		if err := bindExprColumns(v.Expr, tbl); err != nil {
			return err
		}
		return bindExprColumns(v.Pattern, tbl)
	case *ast.RowExpr:
		for _, x := range v.Values {
			if err := bindExprColumns(x, tbl); err != nil {
				return err
			}
		}
		return nil
	}
	return nil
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

// param-counting helpers for non-SELECT statements.

func countInsertParams(s *ast.InsertStmt) int {
	max := 0
	for _, row := range s.Rows {
		for _, e := range row {
			max = maxInt(max, countExprParams(e))
		}
	}
	if s.Select != nil {
		max = maxInt(max, countParams(s.Select))
	}
	return max
}

func countUpdateParams(s *ast.UpdateStmt) int {
	max := 0
	for _, set := range s.Sets {
		max = maxInt(max, countExprParams(set.Value))
	}
	if s.Where != nil {
		max = maxInt(max, countExprParams(s.Where))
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
		if inner.Where != nil {
			return countExprParams(inner.Where)
		}
	}
	return 0
}

func countUnionParams(u *ast.UnionStmt) int {
	return countParamsQuery(u)
}

func countExprParams(e ast.Expr) int {
	max := 0
	var walk func(ast.Expr)
	walk = func(e ast.Expr) {
		switch v := e.(type) {
		case nil:
			return
		case *ast.Param:
			if v.Index > max {
				max = v.Index
			}
		case *ast.UnaryOp:
			walk(v.Expr)
		case *ast.BinaryOp:
			walk(v.Left)
			walk(v.Right)
		case *ast.IsNullExpr:
			walk(v.Expr)
		case *ast.InListExpr:
			walk(v.Expr)
			for _, x := range v.Values {
				walk(x)
			}
		case *ast.LikeExpr:
			walk(v.Expr)
			walk(v.Pattern)
		case *ast.ParenExpr:
			walk(v.Expr)
		case *ast.FuncCall:
			for _, a := range v.Args {
				walk(a)
			}
		case *ast.IsDistinctFromExpr:
			walk(v.Left)
			walk(v.Right)
		case *ast.BetweenExpr:
			walk(v.Expr)
			walk(v.Lower)
			walk(v.Upper)
		case *ast.CaseExpr:
			for i := range v.Whens {
				walk(v.Whens[i].When)
				walk(v.Whens[i].Then)
			}
			if v.Else != nil {
				walk(v.Else)
			}
		case *ast.ExistsExpr:
			countWalkQuery(walk, v.Query, &max)
		case *ast.SubqueryExpr:
			countWalkQuery(walk, v.Query, &max)
		}
	}
	walk(e)
	return max
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// execAttach handles ATTACH DATABASE. Opens the database file at the given
// path in read-write mode (creating it when missing, like SQLite), loads
// its catalog, and registers it as an attached database under the given
// schema name.
func (s *Stmt) execAttach(ctx context.Context, st *ast.AttachStmt) (driver.Result, error) {
	key := strings.ToLower(st.Name)
	// The main and temp schemas can never be attached, and re-attaching an
	// already-attached name is an error (SQLite reports it before opening
	// the file).
	if key == "main" {
		return nil, fmt.Errorf("database main is already in use")
	}
	if key == "temp" {
		return nil, fmt.Errorf("database temp is already in use")
	}
	s.conn.mu.Lock()
	_, already := s.conn.attached[key]
	s.conn.mu.Unlock()
	if already {
		return nil, fmt.Errorf("database %s is already in use", st.Name)
	}

	// Open the database with RW mode to access WAL data, creating an empty
	// database when the file does not exist (SQLite's ATTACH creates the
	// file).
	v := osvfs.New("")
	f, err := v.Open(ctx, st.Path, vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		return nil, fmt.Errorf("ATTACH: cannot open %q: %w", st.Path, err)
	}

	first := make([]byte, format.HeaderSize)
	n, err := f.ReadAt(ctx, first, 0)
	switch {
	case n == 0:
		// Missing, freshly created or empty file: SQLite's ATTACH
		// initialises it as an empty database.
		if _, initErr := initEmptyDB(ctx, f); initErr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("ATTACH: cannot initialise %q: %w", st.Path, initErr)
		}
		if _, readErr := f.ReadAt(ctx, first, 0); readErr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("ATTACH: cannot read header of %q: %w", st.Path, readErr)
		}
	case err != nil || n < format.HeaderSize:
		// A non-empty file too small for a header is not a database.
		_ = f.Close()
		return nil, format.ErrNotASQLiteDB
	}

	hdr, err := format.DecodeDBHeader(first)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("ATTACH: bad header in %q: %w", st.Path, err)
	}

	// Try WAL-aware open so un-checkpointed data is visible.
	var pgr pager.Pager
	closeAll := func() { _ = f.Close() }
	walPath := st.Path + "-wal"
	wf, walErr := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate)
	if walErr == nil {
		w, wErr := wal.Open(ctx, wf, int(hdr.PageSize))
		if wErr == nil {
			wp, wpErr := pager.NewWithWAL(f, int(hdr.PageSize), int(hdr.ReservedPerPage),
				pager.WriteOpts{WAL: w})
			if wpErr == nil {
				pgr = wp
				closeAll = func() { _ = wp.Close(ctx); _ = w.Close(); _ = wf.Close() }
			} else {
				_ = w.Close()
				_ = wf.Close()
			}
		} else {
			_ = wf.Close()
		}
	}
	if pgr == nil {
		pgr, err = pager.New(f, hdr)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("ATTACH: pager init failed for %q: %w", st.Path, err)
		}
	}

	adbCat, err := loadCatalog(ctx, pgr, hdr, s.conn.vtabShadowStore())
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("ATTACH: catalog load failed for %q: %w", st.Path, err)
	}

	// Register as attached database on the connection under the conn lock.
	s.conn.mu.Lock()
	if s.conn.attached == nil {
		s.conn.attached = make(map[string]*attachedDB)
	}
	attached := &attachedDB{
		pager:   pgr,
		catalog: adbCat,
		hdr:     hdr,
		closer:  closeAll,
		path:    st.Path,
		name:    st.Name,
	}
	s.conn.attached[key] = attached
	s.conn.attachOrder = append(s.conn.attachOrder, key)
	s.conn.runtime.Attach(key, attached)
	// Also register in the main catalog for query resolution.
	if s.conn.catalog != nil {
		if s.conn.catalog.AttachedDBs == nil {
			s.conn.catalog.AttachedDBs = make(map[string]*analyzer.Catalog)
		}
		s.conn.catalog.AttachedDBs[key] = adbCat
	}
	s.conn.schemaVersion++
	s.conn.mu.Unlock()

	// Mark all tables in the attached catalog with their source
	// database name so the planner can route pager access correctly.
	for _, tbl := range adbCat.Tables() {
		tbl.SourceDB = key
	}

	return &ExecResult{}, nil
}

// execDetach handles DETACH DATABASE. Closes the attached database and
// removes it from the connection.
func (s *Stmt) execDetach(ctx context.Context, st *ast.DetachStmt) (driver.Result, error) {
	key := strings.ToLower(st.Name)
	if key == "main" {
		return nil, fmt.Errorf("cannot detach database main")
	}
	if key == "temp" {
		return nil, fmt.Errorf("no such database: %s", st.Name)
	}
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	if s.conn.attached != nil {
		if adb, ok := s.conn.attached[key]; ok {
			adb.closer()
			delete(s.conn.attached, key)
			for i, name := range s.conn.attachOrder {
				if name == key {
					s.conn.attachOrder = append(s.conn.attachOrder[:i], s.conn.attachOrder[i+1:]...)
					break
				}
			}
			s.conn.runtime.Detach(key)
			// Also remove from the main catalog's attached DBs.
			if s.conn.catalog != nil && s.conn.catalog.AttachedDBs != nil {
				delete(s.conn.catalog.AttachedDBs, key)
			}
			s.conn.schemaVersion++
			return &ExecResult{}, nil
		}
	}
	return nil, fmt.Errorf("no such database: %s", st.Name)
}

func (s *Stmt) execCreateVirtualTable(ctx context.Context, st *ast.CreateVirtualTableStmt) (driver.Result, error) {
	if queryOnly, _ := s.conn.runtime.Pragma("query_only"); queryOnly.Int != 0 {
		return nil, errs.New(errs.ReadOnly, "attempt to write a readonly database")
	}
	mod, ok := vtab.Registry[strings.ToLower(st.Module)]
	if !ok {
		return nil, fmt.Errorf("vtab: unknown module %q", st.Module)
	}
	args := append([]string{st.Name}, st.Args...)
	tbl, err := mod.Create(args)
	if err != nil {
		// Module errors surface verbatim so their text matches the
		// reference (SQLite reports the module's pzErr unchanged).
		return nil, err
	}
	// Persistent modules (RTree, FTS5) get the connection's shadow-table
	// store so their data survives through the shadow tables.
	if storer, ok := tbl.(vtab.Storer); ok {
		storer.SetStore(s.conn.vtabShadowStore())
	}
	// Register the virtual table in the catalog.
	sch := tbl.Schema()
	cols := make([]analyzer.Column, len(sch.Names))
	for i, name := range sch.Names {
		aff := analyzer.AffinityText
		if i < len(sch.Affinity) {
			switch strings.ToUpper(sch.Affinity[i]) {
			case "INTEGER":
				aff = analyzer.AffinityInteger
			case "REAL":
				aff = analyzer.AffinityReal
			case "BLOB":
				aff = analyzer.AffinityBlob
			}
		}
		cols[i] = analyzer.Column{Name: name, Affinity: aff}
	}
	at := &analyzer.Table{
		Name:          st.Name,
		Columns:       cols,
		HiddenColumns: vtabHiddenColumns(tbl),
		Virtual:       true,
		VirtualTbl:    tbl,
		VirtualMod:    strings.ToLower(st.Module),
	}
	s.catalog.AddTable(at)

	// Persist the schema row so the virtual table survives reopen.
	// SQLite stores the CREATE VIRTUAL TABLE statement in sqlite_schema
	// with rootpage 0.
	sqlText := "CREATE VIRTUAL TABLE " + st.Name + " USING " + st.Module
	if len(st.Args) > 0 {
		sqlText += "(" + strings.Join(st.Args, ", ") + ")"
	}
	_, err = s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		// The virtual table's schema row first (SQLite writes it before
		// xCreate runs), then the shadow tables, then module shadow
		// initialization — all in one transaction.
		values := []format.Value{
			{Kind: format.ValueText, Bytes: []byte("table")},
			{Kind: format.ValueText, Bytes: []byte(st.Name)},
			{Kind: format.ValueText, Bytes: []byte(st.Name)},
			{Kind: format.ValueInt, Int: 0},
			{Kind: format.ValueText, Bytes: []byte(sqlText)},
		}
		payload := exec.EncodeRecord(values)
		in := &btree.SplittingInserter{
			Tx:       tx,
			RootPage: pager.PageNo(1),
			PageSize: s.conn.hdr.PageSize,
			Reserved: uint32(s.conn.hdr.ReservedPerPage),
		}
		if err := in.Insert(ctx, schemaNextRowID(ctx, tx), payload); err != nil {
			return nil, false, err
		}
		if err := s.createShadowTables(ctx, tx, st.Name, tbl); err != nil {
			return nil, false, err
		}
		return &ExecResult{}, true, nil
	})
	if err != nil {
		return nil, err
	}
	return &ExecResult{}, nil
}

// createShadowTables builds the module's shadow tables and runs its
// shadow initialization inside the CREATE VIRTUAL TABLE transaction.
// Only modules that declare their shadow DDL (currently rtree) get
// persisted shadows; in-memory modules (the FTS prototype) are left
// alone until their own persistence task.
func (s *Stmt) createShadowTables(ctx context.Context, tx *pager.Tx, name string, tbl vtab.Table) error {
	ddlProvider, ok := tbl.(vtab.ShadowDDLer)
	if !ok {
		return nil
	}
	for _, ddl := range ddlProvider.ShadowDDL() {
		stmts, err := sqlparser.Parse(ddl)
		if err != nil || len(stmts) != 1 {
			return fmt.Errorf("vtab: %s: invalid shadow DDL %q: %w", name, ddl, err)
		}
		cst, ok := stmts[0].(*ast.CreateTableStmt)
		if !ok {
			return fmt.Errorf("vtab: %s: shadow DDL is not CREATE TABLE", name)
		}
		ce := &exec.CreateTableExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: cst,
		}
		if _, err := ce.Run(ctx); err != nil {
			return err
		}
	}
	if si, ok := tbl.(vtab.ShadowInitializer); ok {
		if err := si.InitShadow(ctx, tx, int(s.conn.hdr.PageSize), uint32(s.conn.hdr.ReservedPerPage)); err != nil {
			return err
		}
	}
	return nil
}

// schemaNextRowID returns max(sqlite_schema rowid)+1.
func schemaNextRowID(ctx context.Context, tx *pager.Tx) int64 {
	maxRow := int64(0)
	cur := btree.NewTableCursor(tx.AsReader(), pager.PageNo(1))
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return 1
	}
	for cur.Valid() {
		if cur.RowID() > maxRow {
			maxRow = cur.RowID()
		}
		if err := cur.Next(ctx); err != nil {
			break
		}
	}
	return maxRow + 1
}

// pragmaStorageValue returns the current value of a storage pragma,
// applying an assignment when one is present (the query path serves both
// reads and writes for these pragmas).
func pragmaStorageValue(runtime *exec.Runtime, name, assignment string) driver.Rows {
	cols := []string{name}
	if name == "journal_mode" {
		value, exists := runtime.Pragma(name)
		if assignment != "" {
			value = format.Value{Kind: format.ValueText, Bytes: []byte(strings.ToLower(assignment))}
			runtime.SetPragma(name, value)
		}
		if !exists && assignment == "" {
			value = format.Value{Kind: format.ValueText, Bytes: []byte("delete")}
		}
		return &multiRowRows{cols: cols, rows: [][]driver.Value{{string(value.Bytes)}}}
	}
	if name == "locking_mode" {
		value, exists := runtime.Pragma(name)
		if assignment != "" {
			value = format.Value{Kind: format.ValueText, Bytes: []byte(strings.ToLower(assignment))}
			runtime.SetPragma(name, value)
		}
		if !exists && assignment == "" {
			value = format.Value{Kind: format.ValueText, Bytes: []byte("normal")}
		}
		return &multiRowRows{cols: cols, rows: [][]driver.Value{{string(value.Bytes)}}}
	}
	value, exists := runtime.Pragma(name)
	if assignment != "" {
		if name == "synchronous" {
			// Named modes: OFF=0, NORMAL=1, FULL=2, EXTRA=3.
			if v, ok := map[string]int64{"OFF": 0, "NORMAL": 1, "FULL": 2, "EXTRA": 3}[strings.ToUpper(assignment)]; ok {
				value = format.Value{Kind: format.ValueInt, Int: v}
				runtime.SetPragma(name, value)
			} else if v, err := strconv.ParseInt(assignment, 10, 64); err == nil && v >= 0 && v <= 3 {
				value = format.Value{Kind: format.ValueInt, Int: v}
				runtime.SetPragma(name, value)
			}
		} else if v, err := strconv.ParseInt(assignment, 10, 64); err == nil {
			value = format.Value{Kind: format.ValueInt, Int: v}
			runtime.SetPragma(name, value)
		}
		// Assignments return no rows (except journal_mode / busy_timeout).
		return &multiRowRows{cols: []string{}, rows: [][]driver.Value{}}
	}
	if !exists {
		switch name {
		case "synchronous":
			value = format.Value{Kind: format.ValueInt, Int: 2} // FULL
		case "cache_size":
			value = format.Value{Kind: format.ValueInt, Int: -2000}
		}
	}
	return &multiRowRows{cols: cols, rows: [][]driver.Value{{value.Int}}}
}

// storeStoragePragma applies a storage pragma assignment (exec path).
func storeStoragePragma(runtime *exec.Runtime, name, assignment string) {
	pragmaStorageValue(runtime, name, assignment)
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

// vacuumInsertBatch inserts one or more rows by re-preparing the INSERT
// with a VALUES group per row (the placeholder shape must match the
// argument count).
func vacuumInsertBatch(ctx context.Context, dst *Conn, ins driver.Stmt, table string, colCount int, batch []driver.NamedValue) (driver.Result, error) {
	if len(batch) == colCount {
		return execStmt(ctx, ins, batch)
	}
	rows := len(batch) / colCount
	groups := make([]string, rows)
	for i := range groups {
		groups[i] = "(" + strings.TrimSuffix(strings.Repeat("?,", colCount), ",") + ")"
	}
	stmt, err := dst.PrepareContext(ctx, "INSERT INTO "+quoteIdent(table)+" VALUES "+strings.Join(groups, ","))
	if err != nil {
		return nil, fmt.Errorf("VACUUM: copy into %s: %w", table, err)
	}
	defer stmt.Close()
	res, err := execStmt(ctx, stmt, batch)
	if err != nil {
		return nil, fmt.Errorf("VACUUM: copy into %s: %w", table, err)
	}
	return res, nil
}

// catalogFindIndex locates an index by name across all tables.
func catalogFindIndex(cat *analyzer.Catalog, name string) *analyzer.Index {
	for _, tbl := range cat.Tables() {
		for _, idx := range tbl.Indexes {
			if strings.EqualFold(idx.Name, name) {
				return idx
			}
		}
	}
	return nil
}

// execVtabInsert routes INSERT through a virtual table module. Row
// values are evaluated like a normal insert (defaults filled), then
// passed to Table.Insert. The module assigns the rowid. Modules with an
// implicit rowid (FTS5) receive the explicit rowid value (NULL when
// omitted) via RowIDInsertReturner; rowid-keyed modules (RTree) keep
// the rowid as their first column.
func (s *Stmt) execVtabInsert(ctx context.Context, st *ast.InsertStmt, tbl *analyzer.Table, vt vtab.Table, params *exec.EvalContext) (driver.Result, error) {
	colIdxs, _, err := resolveInsertColumns(tbl, st)
	if err != nil {
		return nil, err
	}
	// Build the list of value evals for each row (VALUES or SELECT).
	type vtabRow struct {
		evals   []exec.Eval // user columns in column order
		rowID   exec.Eval   // explicit rowid eval (nil when omitted)
		cmdEval exec.Eval   // FTS5 special-command value (nil unless set)
	}
	var rows []vtabRow
	if st.Select != nil {
		dmlCat, err := s.dmlCatalog(st.With)
		if err != nil {
			return nil, err
		}
		selAnalyzed, err := analyzer.Analyze(st.Select, dmlCat)
		if err != nil {
			return nil, fmt.Errorf("insert-select: %w", err)
		}
		plan, err := buildPlan(s.conn.pager, s.attached, selAnalyzed, params, nil)
		if err != nil {
			return nil, err
		}
		if err := plan.Open(ctx); err != nil {
			return nil, err
		}
		for {
			r, err := plan.Next(ctx)
			if err != nil {
				plan.Close(ctx)
				return nil, err
			}
			if r == nil {
				break
			}
			vr := vtabRow{evals: make([]exec.Eval, len(tbl.Columns))}
			n := len(r.Values)
			for j := 0; j < len(colIdxs); j++ {
				ci := colIdxs[j]
				var v format.Value
				if j < n {
					v = r.Values[j]
				} else {
					v = format.Value{Kind: format.ValueNull}
				}
				if ci == cmdColSentinel {
					vv := v
					vr.cmdEval = func(*exec.Row, *exec.EvalContext) (format.Value, error) { return vv, nil }
				} else if ci < 0 {
					vv := v
					vr.rowID = func(*exec.Row, *exec.EvalContext) (format.Value, error) { return vv, nil }
				} else if ci < len(vr.evals) {
					vv := v
					vr.evals[ci] = func(*exec.Row, *exec.EvalContext) (format.Value, error) { return vv, nil }
				}
			}
			rows = append(rows, vr)
		}
		plan.Close(ctx)
	} else {
		for _, row := range st.Rows {
			if len(row) > len(colIdxs) {
				return nil, fmt.Errorf("%d values for %d columns", len(row), len(colIdxs))
			}
			vr := vtabRow{evals: make([]exec.Eval, len(tbl.Columns))}
			for j, e := range row {
				ci := colIdxs[j]
				if ci == cmdColSentinel {
					ev, err := exec.Compile(e)
					if err != nil {
						return nil, err
					}
					vr.cmdEval = ev
					continue
				}
				if ci < 0 {
					ev, err := exec.Compile(e)
					if err != nil {
						return nil, err
					}
					vr.rowID = ev
					continue
				}
				ev, err := exec.Compile(e)
				if err != nil {
					return nil, err
				}
				vr.evals[ci] = ev
			}
			for j := len(row); j < len(colIdxs); j++ {
				ci := colIdxs[j]
				if ci < 0 {
					vr.rowID = nullEval
					continue
				}
				if ci < len(tbl.Columns) && tbl.Columns[ci].Default != nil {
					ev, err := exec.Compile(tbl.Columns[ci].Default)
					if err != nil {
						vr.evals[ci] = nullEval
					} else {
						vr.evals[ci] = ev
					}
				} else {
					vr.evals[ci] = nullEval
				}
			}
			rows = append(rows, vr)
		}
	}
	lastInsertID := int64(0)
	inserted := 0
	// The whole statement runs in one write transaction so shadow-table
	// writes are atomic with the statement (a failing row rolls back the
	// rows before it, matching SQLite).
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		if cs, ok := vt.(vtab.ConflictSetter); ok {
			cs.SetConflictAction(st.ConflictAction)
		}
		for _, vr := range rows {
			// FTS5 special command (INSERT INTO t(t) VALUES('cmd')):
			// the evaluated values in column-list order go to the
			// module's command handler instead of inserting a row.
			if vr.cmdEval != nil {
				cmdRow := make([]format.Value, len(colIdxs))
				for j, ci := range colIdxs {
					switch {
					case ci == cmdColSentinel:
						v, err := vr.cmdEval(nil, params)
						if err != nil {
							return nil, false, err
						}
						cmdRow[j] = v
					case ci < 0:
						if vr.rowID == nil {
							cmdRow[j] = format.Value{Kind: format.ValueNull}
						} else {
							v, err := vr.rowID(nil, params)
							if err != nil {
								return nil, false, err
							}
							cmdRow[j] = v
						}
					default:
						if vr.evals[ci] == nil {
							cmdRow[j] = format.Value{Kind: format.ValueNull}
						} else {
							v, err := vr.evals[ci](nil, params)
							if err != nil {
								return nil, false, err
							}
							cmdRow[j] = v
						}
					}
				}
				ch, ok := vt.(vtab.CommandHandler)
				if !ok {
					return nil, false, fmt.Errorf("vtab: %s: special command not supported", tbl.Name)
				}
				if err := ch.Command(ctx, cmdRow); err != nil {
					return nil, false, wrapVtabConstraint(err, st.ConflictAction)
				}
				continue
			}
			full := make([]format.Value, len(tbl.Columns))
			for j, ev := range vr.evals {
				if ev == nil {
					full[j] = format.Value{Kind: format.ValueNull}
					continue
				}
				v, err := ev(nil, params)
				if err != nil {
					return nil, false, err
				}
				full[j] = v
			}
			var rowID int64
			if ri, ok := vt.(vtab.RowIDInsertReturner); ok {
				var rowIDVal format.Value = format.Value{Kind: format.ValueNull}
				if vr.rowID != nil {
					v, err := vr.rowID(nil, params)
					if err != nil {
						return nil, false, err
					}
					rowIDVal = v
				}
				id, err := ri.InsertReturningRowID(ctx, rowIDVal, full)
				if err != nil {
					if errors.Is(err, vtab.ErrRowIgnored) {
						continue
					}
					return &ExecResult{rowsAffected: int64(inserted), lastInsertID: lastInsertID, lastInsertValid: inserted > 0}, false, wrapVtabConstraint(err, st.ConflictAction)
				}
				rowID = id
			} else if rr, ok := vt.(vtab.RowIDReturner); ok {
				id, err := rr.InsertReturningRowID(ctx, full)
				if err != nil {
					if errors.Is(err, vtab.ErrRowIgnored) {
						continue
					}
					return &ExecResult{rowsAffected: int64(inserted), lastInsertID: lastInsertID, lastInsertValid: inserted > 0}, false, wrapVtabConstraint(err, st.ConflictAction)
				}
				rowID = id
			} else {
				if err := vt.Insert(ctx, full); err != nil {
					if errors.Is(err, vtab.ErrRowIgnored) {
						continue
					}
					return &ExecResult{rowsAffected: int64(inserted), lastInsertID: lastInsertID, lastInsertValid: inserted > 0}, false, wrapVtabConstraint(err, st.ConflictAction)
				}
			}
			inserted++
			lastInsertID = rowID
		}
		return &ExecResult{rowsAffected: int64(inserted), lastInsertID: lastInsertID, lastInsertValid: inserted > 0}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// wrapVtabConstraint turns a module constraint error into an
// exec.ConflictError carrying the statement's conflict action, so withTx
// applies the correct statement/transaction effect. Other errors pass
// through unchanged.
func wrapVtabConstraint(err error, action string) error {
	var se *errs.Error
	if errors.As(err, &se) {
		return &exec.ConflictError{Action: exec.NormalizeConflictAction(action, ""), Err: se}
	}
	return err
}

// execVtabUpdate routes UPDATE through a virtual table module: scan the
// cursor, evaluate SET/WHERE per row, and call Table.Update.
func (s *Stmt) execVtabUpdate(ctx context.Context, st *ast.UpdateStmt, tbl *analyzer.Table, vt vtab.Table, params *exec.EvalContext) (driver.Result, error) {
	if st.From != nil {
		return nil, fmt.Errorf("%w: UPDATE ... FROM on virtual tables", ErrUnsupported)
	}
	sets := make([]exec.UpdateSet, len(st.Sets))
	for i, set := range st.Sets {
		ci := -1
		for j, c := range tbl.Columns {
			if strings.EqualFold(c.Name, set.Column) {
				ci = j
				break
			}
		}
		if ci < 0 {
			return nil, fmt.Errorf("%w: %s", analyzer.ErrColumnNotFound, set.Column)
		}
		ev, err := exec.Compile(set.Value)
		if err != nil {
			return nil, err
		}
		sets[i] = exec.UpdateSet{ColIdx: ci, Eval: ev}
	}
	var whereEval exec.Eval
	if st.Where != nil {
		if err := bindExprColumns(st.Where, tbl); err != nil {
			return nil, err
		}
		var err error
		whereEval, err = exec.Compile(st.Where)
		if err != nil {
			return nil, err
		}
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		if cs, ok := vt.(vtab.ConflictSetter); ok {
			cs.SetConflictAction(st.ConflictAction)
		}
		cur, err := vt.Open(ctx)
		if err != nil {
			return nil, false, err
		}
		defer cur.Close(ctx)
		updated := int64(0)
		for {
			r, err := cur.Next(ctx)
			if err != nil {
				return nil, false, err
			}
			if r == nil {
				break
			}
			row := padVtabRow(tbl, r)
			if whereEval != nil {
				v, err := whereEval(row, params)
				if err != nil {
					return nil, false, err
				}
				if v.Kind == format.ValueNull || !exec.IsTruthy(v) {
					continue
				}
			}
			newRow := append([]format.Value(nil), r.Values...)
			for _, set := range sets {
				v, err := set.Eval(row, params)
				if err != nil {
					return nil, false, err
				}
				if set.ColIdx < len(newRow) {
					newRow[set.ColIdx] = v
				}
			}
			if err := vt.Update(ctx, r.RowID, newRow); err != nil {
				if errors.Is(err, vtab.ErrRowIgnored) {
					continue
				}
				return &ExecResult{rowsAffected: updated}, false, wrapVtabConstraint(err, st.ConflictAction)
			}
			updated++
		}
		return &ExecResult{rowsAffected: updated}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// execVtabDelete routes DELETE through a virtual table module.
func (s *Stmt) execVtabDelete(ctx context.Context, st *ast.DeleteStmt, tbl *analyzer.Table, vt vtab.Table, params *exec.EvalContext) (driver.Result, error) {
	var whereEval exec.Eval
	if st.Where != nil {
		if err := bindExprColumns(st.Where, tbl); err != nil {
			return nil, err
		}
		var err error
		whereEval, err = exec.Compile(st.Where)
		if err != nil {
			return nil, err
		}
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		if cs, ok := vt.(vtab.ConflictSetter); ok {
			cs.SetConflictAction("")
		}
		cur, err := vt.Open(ctx)
		if err != nil {
			return nil, false, err
		}
		defer cur.Close(ctx)
		deleted := int64(0)
		for {
			r, err := cur.Next(ctx)
			if err != nil {
				return nil, false, err
			}
			if r == nil {
				break
			}
			row := padVtabRow(tbl, r)
			if whereEval != nil {
				v, err := whereEval(row, params)
				if err != nil {
					return nil, false, err
				}
				if v.Kind == format.ValueNull || !exec.IsTruthy(v) {
					continue
				}
			}
			if err := vt.Delete(ctx, r.RowID); err != nil {
				return nil, false, wrapVtabConstraint(err, "")
			}
			deleted++
		}
		return &ExecResult{rowsAffected: deleted}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// padVtabRow lays a vtab cursor row out like a table row: declared
// columns followed by the hidden rowid slot, with missing columns as
// NULL.
func padVtabRow(tbl *analyzer.Table, r *vtab.Row) *exec.Row {
	values := make([]format.Value, 0, len(tbl.Columns)+1)
	for i := 0; i < len(tbl.Columns); i++ {
		if i < len(r.Values) {
			values = append(values, r.Values[i])
		} else {
			values = append(values, format.Value{Kind: format.ValueNull})
		}
	}
	values = append(values, format.Value{Kind: format.ValueInt, Int: r.RowID})
	return &exec.Row{Values: values}
}
