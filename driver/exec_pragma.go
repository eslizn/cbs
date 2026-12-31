package driver

import (
	"context"
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/ast"
)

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
		if err := s.execBCVPragma(ctx, name); err != nil {
			return nil, err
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
		s.conn.mu.Lock()
		_, _, _, cpErr := s.conn.checkpointLocalWAL(ctx, parseCheckpointMode(statement.Value))
		s.conn.mu.Unlock()
		return &ExecResult{}, cpErr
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

func (s *Stmt) execBCVPragma(ctx context.Context, name string) error {
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	if name == "bcv_poll" {
		if s.conn.openTx != nil || s.conn.stmtTx != nil {
			return errs.New(errs.Busy, "cannot poll from within a transaction")
		}
		if s.conn.wal != nil && s.conn.wal.MxFrame() > 0 {
			return errs.New(errs.Busy, "local WAL contains unuploaded transactions")
		}
		return s.conn.reloadIfStaleOpts(ctx, true)
	}
	if name == "bcv_upload" {
		if s.conn.openTx != nil || s.conn.stmtTx != nil {
			return errs.New(errs.Busy, "cannot upload from within a transaction")
		}
		if s.conn.cbs != nil && s.conn.wal != nil {
			return s.conn.drainWALToCBS(ctx)
		}
	}
	return nil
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

func bumpSchemaCookieInTx(ctx context.Context, tx *pager.Tx) error {
	page, err := tx.DirtyPage(ctx, pager.PageNo(1))
	if err != nil {
		return err
	}
	header, err := format.DecodeDBHeader(page[:format.HeaderSize])
	if err != nil {
		return err
	}
	header.SchemaCookie++
	return header.Encode(page[:format.HeaderSize])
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
