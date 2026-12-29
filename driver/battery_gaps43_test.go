// Gap-closing battery tests (task 53 continuation) part 43: vtab DML
// fallback and error branches (plain Insert / RowIDInsertReturner errors
// / command-without-handler), INSERT...SELECT edges, ANALYZE/PRAGMA/EXPLAIN
// edges, ATTACH fallback, local-file open errors and CBS empty-db reads.
package driver_test

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/vtab"
)

// plainTable43 implements vtab.Table WITHOUT RowIDInsertReturner, so
// execVtabInsert takes the plain vt.Insert else branch. Insert injects
// errors (a == -999 -> ErrRowIgnored, a < 0 -> constraint error); Update
// and Delete fail on rowid 2 so the module error branches of
// execVtabUpdate/execVtabDelete are reachable.
type plainModule43 struct{}

type plainTable43 struct {
	mu       sync.Mutex
	rows     []memRow42
	conflict string
}

func (plainModule43) Create(args []string) (vtab.Table, error) { return &plainTable43{}, nil }

func (t *plainTable43) Schema() *vtab.Schema {
	return &vtab.Schema{Names: []string{"a", "b"}, Affinity: []string{"INTEGER", "TEXT"}}
}

func (t *plainTable43) SetConflictAction(action string) {
	t.mu.Lock()
	t.conflict = action
	t.mu.Unlock()
}

func (t *plainTable43) Insert(_ context.Context, row []format.Value) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if row[0].Kind == format.ValueInt {
		switch row[0].Int {
		case -999:
			return vtab.ErrRowIgnored
		case -1:
			return errs.New(errs.Constraint, "plain insert conflict")
		}
	}
	t.rows = append(t.rows, memRow42{id: int64(len(t.rows) + 1), a: row[0].Int, b: string(row[1].Bytes)})
	return nil
}

func (t *plainTable43) Open(context.Context) (vtab.Cursor, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return &memCursor42{rows: append([]memRow42(nil), t.rows...)}, nil
}

func (t *plainTable43) Update(_ context.Context, rowid int64, row []format.Value) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rowid == 2 {
		return errs.New(errs.Constraint, "plain update conflict")
	}
	for i := range t.rows {
		if t.rows[i].id == rowid {
			t.rows[i].a = row[0].Int
			t.rows[i].b = string(row[1].Bytes)
			return nil
		}
	}
	return vtab.ErrRowIgnored
}

func (t *plainTable43) Delete(_ context.Context, rowid int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rowid == 2 {
		return errs.New(errs.Constraint, "plain delete conflict")
	}
	for i := range t.rows {
		if t.rows[i].id == rowid {
			t.rows = append(t.rows[:i], t.rows[i+1:]...)
			return nil
		}
	}
	return vtab.ErrRowIgnored
}

// rowIDErrTable43 implements RowIDInsertReturner with error injection:
// a == -1 -> ErrRowIgnored, a == -2 -> constraint error.
type rowIDErrModule43 struct{}

type rowIDErrTable43 struct {
	mu   sync.Mutex
	rows []memRow42
}

func (rowIDErrModule43) Create(args []string) (vtab.Table, error) { return &rowIDErrTable43{}, nil }

func (t *rowIDErrTable43) Schema() *vtab.Schema {
	return &vtab.Schema{Names: []string{"a", "b"}, Affinity: []string{"INTEGER", "TEXT"}}
}

func (t *rowIDErrTable43) InsertReturningRowID(_ context.Context, rowID format.Value, row []format.Value) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(row) > 0 && row[0].Kind == format.ValueInt {
		switch row[0].Int {
		case -1:
			return 0, vtab.ErrRowIgnored
		case -2:
			return 0, errs.New(errs.Constraint, "rowid conflict")
		}
	}
	id := int64(len(t.rows) + 1)
	t.rows = append(t.rows, memRow42{id: id, a: row[0].Int, b: string(row[1].Bytes)})
	return id, nil
}

func (t *rowIDErrTable43) Insert(_ context.Context, row []format.Value) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rows = append(t.rows, memRow42{id: int64(len(t.rows) + 1), a: row[0].Int, b: string(row[1].Bytes)})
	return nil
}

func (t *rowIDErrTable43) Open(context.Context) (vtab.Cursor, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return &memCursor42{rows: append([]memRow42(nil), t.rows...)}, nil
}

func (t *rowIDErrTable43) Update(_ context.Context, rowid int64, row []format.Value) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.rows {
		if t.rows[i].id == rowid {
			t.rows[i].a = row[0].Int
			t.rows[i].b = string(row[1].Bytes)
			return nil
		}
	}
	return vtab.ErrRowIgnored
}

func (t *rowIDErrTable43) Delete(_ context.Context, rowid int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.rows {
		if t.rows[i].id == rowid {
			t.rows = append(t.rows[:i], t.rows[i+1:]...)
			return nil
		}
	}
	return vtab.ErrRowIgnored
}

// cmdNoHandlerTable43 exposes the table-name command column but does NOT
// implement vtab.CommandHandler, exercising execVtabInsert's
// "special command not supported" branch.
type cmdNoHandlerModule43 struct{}

type cmdNoHandlerTable43 struct {
	name string
	mu   sync.Mutex
	rows []memRow42
}

func (cmdNoHandlerModule43) Create(args []string) (vtab.Table, error) {
	name := "cmdnh43"
	if len(args) > 0 {
		name = args[0]
	}
	return &cmdNoHandlerTable43{name: name}, nil
}

func (t *cmdNoHandlerTable43) Schema() *vtab.Schema {
	return &vtab.Schema{Names: []string{"a"}, Affinity: []string{"INTEGER"}}
}

func (t *cmdNoHandlerTable43) CommandColumn() string { return t.name }

func (t *cmdNoHandlerTable43) Insert(_ context.Context, row []format.Value) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rows = append(t.rows, memRow42{id: int64(len(t.rows) + 1), a: row[0].Int})
	return nil
}

func (t *cmdNoHandlerTable43) Open(context.Context) (vtab.Cursor, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return &memCursor42{rows: append([]memRow42(nil), t.rows...)}, nil
}

func (t *cmdNoHandlerTable43) Update(_ context.Context, rowid int64, row []format.Value) error {
	return vtab.ErrRowIgnored
}

func (t *cmdNoHandlerTable43) Delete(_ context.Context, rowid int64) error {
	return vtab.ErrRowIgnored
}

// TestBattery43_VtabInsertPlainPath drives the execVtabInsert plain
// vt.Insert else branch (module without RowIDInsertReturner), including
// ErrRowIgnored, constraint errors, unknown column, too many values,
// insert-select failures and the missing-rowid defaults loop.
func TestBattery43_VtabInsertPlainPath(t *testing.T) {
	vtab.Registry["plain43"] = plainModule43{}
	t.Cleanup(func() { delete(vtab.Registry, "plain43") })
	db := batteryDB(t)
	db.SetMaxOpenConns(1)

	batteryOK(t, db,
		"CREATE VIRTUAL TABLE pt USING plain43(a, b)",
		"INSERT INTO pt(a, b) VALUES (1, 'x'), (2, 'y')",
		"INSERT OR IGNORE INTO pt(a, b) VALUES (-999, 'skip')",
		"INSERT INTO pt(a, rowid) VALUES (3, NULL)",
		"INSERT INTO pt(a) SELECT 1",
	)
	batteryVal(t, db, "SELECT count(*) FROM pt", int64(4))
	batteryErr(t, db, "INSERT INTO pt(a, rowid) VALUES (3)", "1 values for 2 columns")
	batteryErr(t, db, "INSERT INTO pt(a, b) SELECT 1", "1 values for 2 columns")
	batteryErr(t, db, "INSERT INTO pt(a, b) VALUES (-1, 'boom')", "plain insert conflict")
	batteryErr(t, db, "INSERT INTO pt(z) VALUES (1)", "column not found")
	batteryErr(t, db, "INSERT INTO pt(a, b) VALUES (1, 2, 3)", "values for 2 columns")
	batteryErr(t, db, "INSERT INTO pt SELECT * FROM nope", "table not found")
}

// TestBattery43_VtabInsertReturnerErrors drives the RowIDInsertReturner
// error branches (ErrRowIgnored continue, constraint wrap) and the
// command-column-without-CommandHandler branch.
func TestBattery43_VtabInsertReturnerErrors(t *testing.T) {
	vtab.Registry["riderr43"] = rowIDErrModule43{}
	vtab.Registry["cmdnh43"] = cmdNoHandlerModule43{}
	t.Cleanup(func() {
		delete(vtab.Registry, "riderr43")
		delete(vtab.Registry, "cmdnh43")
	})
	db := batteryDB(t)
	db.SetMaxOpenConns(1)

	batteryOK(t, db,
		"CREATE VIRTUAL TABLE rt USING riderr43(a, b)",
		"INSERT INTO rt(a, b) VALUES (-1, 'ignored')",
	)
	batteryErr(t, db, "INSERT INTO rt(a, b) VALUES (-2, 'boom')", "rowid conflict")
	batteryOK(t, db, "INSERT INTO rt(a, b) VALUES (5, 'ok')")
	batteryVal(t, db, "SELECT count(*) FROM rt", int64(1))

	batteryOK(t, db, "CREATE VIRTUAL TABLE ct USING cmdnh43(a)")
	batteryErr(t, db, "INSERT INTO ct(ct) VALUES ('x')", "special command not supported")
	batteryOK(t, db, "INSERT INTO ct(a) VALUES (1)")
	batteryVal(t, db, "SELECT count(*) FROM ct", int64(1))
}

// TestBattery43_VtabUpdateDeleteErrors drives execVtabUpdate /
// execVtabDelete error branches (UPDATE FROM, unknown column, module
// Update/Delete errors).
func TestBattery43_VtabUpdateDeleteErrors(t *testing.T) {
	vtab.Registry["plain43"] = plainModule43{}
	t.Cleanup(func() { delete(vtab.Registry, "plain43") })
	db := batteryDB(t)
	db.SetMaxOpenConns(1)

	batteryOK(t, db,
		"CREATE VIRTUAL TABLE ut USING plain43(a, b)",
		"INSERT INTO ut(a, b) VALUES (1, 'x'), (2, 'y')",
	)
	batteryVal(t, db, "SELECT count(*) FROM ut", int64(2))
	batteryErr(t, db, "UPDATE ut SET b = 'z' FROM m", "UPDATE ... FROM on virtual tables")
	batteryErr(t, db, "UPDATE ut SET z = 1", "column not found")
	batteryErr(t, db, "UPDATE ut SET b = 'z' WHERE a = 2", "plain update conflict")
	// The failed UPDATE reloads the catalog, recreating every vtab module
	// fresh; create the DELETE target after that so its rows are intact.
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE dt USING plain43(a, b)",
		"INSERT INTO dt(a, b) VALUES (1, 'x'), (2, 'y')",
	)
	batteryVal(t, db, "SELECT count(*) FROM dt", int64(2))
	batteryErr(t, db, "DELETE FROM dt WHERE a = 2", "plain delete conflict")
}

// TestBattery43_InsertSelectEdges drives the non-cached INSERT...SELECT
// and OR IGNORE VALUES error/default branches in execInsert.
func TestBattery43_InsertSelectEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a, b)",
		"CREATE TABLE g(a, b GENERATED ALWAYS AS (a*2))",
	)
	batteryErr(t, db, "INSERT INTO g(b) SELECT 1", "cannot INSERT into generated column b")
	batteryErr(t, db, "INSERT INTO t(a) SELECT x FROM nope", "table not found")
	batteryErr(t, db, "INSERT INTO t(a) SELECT 1, 2", "2 values for 1 columns")
	batteryErr(t, db, "INSERT INTO t(a, b) SELECT 7", "1 values for 2 columns")
	batteryErr(t, db, "INSERT INTO t(a, b) SELECT 7 WHERE 0", "1 values for 2 columns")
	batteryErr(t, db, "INSERT OR IGNORE INTO t(a, b) VALUES (8)", "1 values for 2 columns")
	batteryOK(t, db,
		"INSERT INTO t(a) SELECT 1",
		"INSERT INTO t(a, b) SELECT 7, 8",
		"INSERT OR IGNORE INTO t(a, b) VALUES (8, 9)",
	)
	batteryVal(t, db, "SELECT count(*) FROM t", int64(3))
}

// TestBattery43_AnalyzeEdges drives ANALYZE over a rowid table whose only
// index is its PRIMARY KEY (skipped) and over an index-less table, hitting
// the table-level stat row branch.
func TestBattery43_AnalyzeEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE pk(a, b, PRIMARY KEY(a, b))",
		"CREATE TABLE noidx(x)",
		"INSERT INTO pk VALUES (1, 2)",
		"INSERT INTO noidx VALUES (7)",
		"ANALYZE pk",
		"ANALYZE noidx",
	)
	batteryVal(t, db, "SELECT count(*) FROM sqlite_stat1 WHERE tbl = 'pk'", int64(1))
	batteryVal(t, db, "SELECT count(*) FROM sqlite_stat1 WHERE tbl = 'noidx'", int64(1))
}

// TestBattery43_PragmaExecEdges drives execPragma branches that query-form
// pragmas do not reach: empty values, foreign_keys inside a transaction
// and secure_delete assignments.
func TestBattery43_PragmaExecEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA user_version",
		"PRAGMA foreign_keys",
		"PRAGMA secure_delete=fast",
		"BEGIN",
		"PRAGMA foreign_keys=1",
		"COMMIT",
	)
}

// TestBattery43_ExplainDMLEdges drives EXPLAIN of UPDATE/DELETE (scan
// plan rows) and the missing-table / attached-schema branches of
// explainTargetExists.
func TestBattery43_ExplainDMLEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(a)")
	batteryDrain(t, db, "EXPLAIN UPDATE t SET a = 1", "EXPLAIN DELETE FROM t")
	if _, err := db.Query("EXPLAIN UPDATE nope SET a = 1"); err != nil {
		require.Contains(t, err.Error(), "table not found")
	} else {
		t.Fatal("EXPLAIN UPDATE missing table did not fail")
	}
	if _, err := db.Query("EXPLAIN SELECT * FROM nope"); err != nil {
		require.Contains(t, err.Error(), "table not found")
	} else {
		t.Fatal("EXPLAIN SELECT missing table did not fail")
	}
	if _, err := db.Query("EXPLAIN SELECT * FROM nope UNION SELECT 1"); err != nil {
		require.Contains(t, err.Error(), "table not found")
	} else {
		t.Fatal("EXPLAIN UNION missing table did not fail")
	}

	dir := t.TempDir()
	other := filepath.Join(dir, "aux.db")
	adb, err := sql.Open("sqlite", other+"?mode=rwc")
	require.NoError(t, err)
	_, err = adb.Exec("CREATE TABLE o(x)")
	require.NoError(t, err)
	require.NoError(t, adb.Close())

	batteryOK(t, db, "ATTACH '"+other+"' AS aux")
	batteryDrain(t, db, "EXPLAIN UPDATE aux.o SET x = 1")
	if _, err := db.Query("EXPLAIN DELETE FROM aux.nope"); err != nil {
		require.Contains(t, err.Error(), "table not found")
	} else {
		t.Fatal("EXPLAIN DELETE attached missing table did not fail")
	}
	batteryOK(t, db, "DETACH aux")
}

// TestBattery43_AttachRollbackDB attaches a rollback-journal database whose
// -wal path cannot be opened, forcing execAttach's pager.New fallback.
func TestBattery43_AttachRollbackDB(t *testing.T) {
	db := batteryDB(t)
	dir := t.TempDir()
	other := filepath.Join(dir, "other.db")
	fixture, err := os.ReadFile(filepath.Join("..", "engine", "format", "testdata", "multi-row.db"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(other, fixture, 0o644))
	// A directory where the -wal file would live makes the wal-open path
	// fail, forcing execAttach's pager.New fallback.
	require.NoError(t, os.Mkdir(other+"-wal", 0o755))
	batteryOK(t, db, "ATTACH '"+other+"' AS aux")
	batteryVal(t, db, "SELECT count(*) FROM aux.sqlite_schema", int64(1))
	batteryOK(t, db, "DETACH aux")
}

// TestBattery43_OpenLocalFileErrors drives OpenLocalFile read/header
// error branches on empty and corrupt files.
func TestBattery43_OpenLocalFileErrors(t *testing.T) {
	dir := t.TempDir()

	empty := filepath.Join(dir, "empty.db")
	require.NoError(t, os.WriteFile(empty, nil, 0o644))
	db, err := sql.Open("sqlite", empty+"?mode=ro")
	require.NoError(t, err)
	require.Error(t, db.Ping())
	require.NoError(t, db.Close())

	corrupt := filepath.Join(dir, "corrupt.db")
	require.NoError(t, os.WriteFile(corrupt, bytes.Repeat([]byte{0xAA}, 4096), 0o644))
	db2, err := sql.Open("sqlite", corrupt+"?mode=rw")
	require.NoError(t, err)
	require.Error(t, db2.Ping())
	require.NoError(t, db2.Close())
}

// TestBattery43_CBSEmptyDBRO opens a container whose manifest exists but
// whose db object is empty in mode=ro, hitting the empty-db error path of
// openCBSContainer.
func TestBattery43_CBSEmptyDBRO(t *testing.T) {
	dir := t.TempDir()
	bk, err := fsbk.New(dir)
	require.NoError(t, err)
	man := &manifest.Manifest{
		Version:   manifest.Version,
		BlockSize: manifest.DefaultBlockSize,
		NameBytes: manifest.DefaultNameBytes,
		MaxDbID:   1,
		DBs:       []manifest.DB{{DbID: 1, Version: 1, Name: "app.db"}},
	}
	enc, err := man.Encode()
	require.NoError(t, err)
	_, err = bk.Put(context.Background(), manifest.ManifestFile, bytes.NewReader(enc), backend.PutOptions{ContentLength: int64(len(enc))})
	require.NoError(t, err)
	db, err := sql.Open("sqlite", cbsDSN(dir, "ro", "app.db"))
	require.NoError(t, err)
	defer db.Close()
	require.Error(t, db.Ping())
}

// TestBattery43_SavepointEdges drives execSavepoint's SAVEPOINT, ROLLBACK
// TO and RELEASE cases: the savepoint-owns-transaction commit path, the
// missing-savepoint error branches, the read-only rejection and the
// query_only rejection.
func TestBattery43_SavepointEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(a)")
	batteryOK(t, db,
		"SAVEPOINT sp1",
		"INSERT INTO t VALUES (1)",
		"SAVEPOINT sp2",
		"ROLLBACK TO sp2",
		"RELEASE sp1",
	)
	batteryVal(t, db, "SELECT count(*) FROM t", int64(1))
	batteryErr(t, db, "ROLLBACK TO missing", "no such savepoint")
	batteryErr(t, db, "RELEASE missing", "no such savepoint")

	// query_only rejects SAVEPOINT.
	db2 := batteryDB(t)
	batteryOK(t, db2, "PRAGMA query_only=1")
	batteryErr(t, db2, "SAVEPOINT q", "readonly")
	batteryOK(t, db2, "PRAGMA query_only=0")

	// A read-only connection rejects SAVEPOINT.
	dir := t.TempDir()
	path := filepath.Join(dir, "ro.db")
	w, err := sql.Open("sqlite", path+"?mode=rwc")
	require.NoError(t, err)
	_, err = w.Exec("CREATE TABLE t(a)")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	ro, err := sql.Open("sqlite", path+"?mode=ro")
	require.NoError(t, err)
	defer ro.Close()
	batteryErr(t, ro, "SAVEPOINT r", "cannot SAVEPOINT on read-only connection")
}
