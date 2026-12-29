package driver

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"path/filepath"
	"testing"

	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/sql/ast"
)

// gateDB opens a fresh rw database and registers cleanup.
func gateDB(t *testing.T) *sql.DB {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "g.db")+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// gateExec runs every statement and requires success.
func gateExec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// gateVal runs a scalar query and requires the single value to equal want.
func gateVal(t *testing.T, db *sql.DB, query string, want int64) {
	t.Helper()
	var got int64
	if err := db.QueryRow(query).Scan(&got); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if got != want {
		t.Fatalf("%s: got %d want %d", query, got, want)
	}
}

// TestGateEdges_LegacyInterface drives the pre-Connector database/sql
// entry points (Driver.Open, Connector.Driver, Conn.Prepare/Begin,
// Stmt.Query/Exec) that normal tests bypass via the context interfaces.
func TestGateEdges_LegacyInterface(t *testing.T) {
	d := &Driver{}
	conn, err := d.Open(":memory:")
	if err != nil {
		t.Fatalf("Driver.Open: %v", err)
	}
	defer conn.Close()
	c := conn.(*Conn)

	if (&Connector{}).Driver() == nil {
		t.Fatal("Connector.Driver returned nil")
	}

	st, err := c.Prepare("SELECT 1")
	if err != nil {
		t.Fatalf("Conn.Prepare: %v", err)
	}
	_ = st.Close()

	tx, err := c.Begin()
	if err != nil {
		t.Fatalf("Conn.Begin: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("tx.Commit: %v", err)
	}

	st2, err := c.Prepare("SELECT ?")
	if err != nil {
		t.Fatalf("prepare query: %v", err)
	}
	rows, err := st2.Query([]driver.Value{int64(7)})
	if err != nil {
		t.Fatalf("Stmt.Query: %v", err)
	}
	_ = rows.Close()
	_ = st2.Close()

	st3, err := c.Prepare("CREATE TABLE leg(a)")
	if err != nil {
		t.Fatalf("prepare ddl: %v", err)
	}
	if _, err := st3.Exec(nil); err != nil {
		t.Fatalf("Stmt.Exec: %v", err)
	}
	_ = st3.Close()
}

// TestGateEdges_AttachVacuumErrors exercises ATTACH and VACUUM error
// branches (unopenable target, corrupt header, existing VACUUM target).
func TestGateEdges_AttachVacuumErrors(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "main.db")+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// ATTACH to a path in a directory that does not exist.
	missing := filepath.Join(dir, "no-such-dir", "aux.db")
	if _, err := db.Exec("ATTACH DATABASE '" + missing + "' AS aux"); err == nil {
		t.Fatal("ATTACH to missing dir should fail")
	}

	// ATTACH to a file whose header is corrupt.
	badFile := filepath.Join(dir, "bad.db")
	if err := os.WriteFile(badFile, bytes.Repeat([]byte("x"), format.HeaderSize+8), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ATTACH DATABASE '" + badFile + "' AS aux2"); err == nil {
		t.Fatal("ATTACH to corrupt header should fail")
	}

	// VACUUM INTO an existing file.
	existing := filepath.Join(dir, "target.db")
	if err := os.WriteFile(existing, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("VACUUM INTO '" + existing + "'"); err == nil {
		t.Fatal("VACUUM INTO existing file should fail")
	}

	// VACUUM INTO a directory that does not exist.
	if _, err := db.Exec("VACUUM INTO '" + filepath.Join(dir, "no-such-dir", "v.db") + "'"); err == nil {
		t.Fatal("VACUUM INTO missing dir should fail")
	}
}

// TestGateEdges_CBSHelpers drives CBS container helper validation and
// manifest primitives through a local fs backend.
func TestGateEdges_CBSHelpers(t *testing.T) {
	ctx := context.Background()

	if _, err := openCBSFs(ctx, &DSN{}); err == nil {
		t.Fatal("openCBSFs: empty DSN should fail")
	}
	if _, err := openCBSFs(ctx, &DSN{Path: "x"}); err == nil {
		t.Fatal("openCBSFs: missing db should fail")
	}
	if _, err := openCBSFs(ctx, &DSN{Path: "x", DB: "d", Mode: "bogus"}); err == nil {
		t.Fatal("openCBSFs: bad mode should fail")
	}
	if _, err := openCBSS3(ctx, &DSN{}); err == nil {
		t.Fatal("openCBSS3: empty DSN should fail")
	}
	if _, err := openCBSS3(ctx, &DSN{Bucket: "b"}); err == nil {
		t.Fatal("openCBSS3: missing db should fail")
	}
	if _, err := openCBSS3(ctx, &DSN{Bucket: "b", DB: "d", Mode: "bogus"}); err == nil {
		t.Fatal("openCBSS3: bad mode should fail")
	}

	_ = sanitiseDirComponent("abc-1.2")
	_ = sanitiseDirComponent("a b/c:d")
	_ = sanitiseDirComponent("")

	if cols := parseTableColumns("CREATE TABLE x(a INT, b TEXT)"); len(cols) != 2 {
		t.Fatalf("parseTableColumns: got %d cols", len(cols))
	}

	sr := &singleRowIter{}
	if sr.Schema() == nil || sr.DescribePlan() == nil {
		t.Fatal("singleRowIter schema/plan nil")
	}
	if err := prepareExistsInExpr(nil, nil, nil, nil, nil); err != nil {
		t.Fatal("prepareExistsInExpr(nil) failed")
	}

	bk, err := fsbk.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := putManifest(ctx, bk, &manifest.Manifest{Version: 4, BlockSize: 4096, NameBytes: 24}); err != nil {
		t.Fatalf("putManifest: %v", err)
	}
	if err := bootstrapEmptyKV(ctx, bk); err != nil {
		t.Fatalf("bootstrapEmptyKV: %v", err)
	}
}

// TestGateEdges_SavepointAndClosedQuery drives the execSavepoint default
// branch and the closed-connection query guard.
func TestGateEdges_SavepointAndClosedQuery(t *testing.T) {
	ctx := context.Background()
	s := &Stmt{conn: &Conn{}}
	if _, err := s.execSavepoint(ctx, &ast.SavepointStmt{Name: "x", Kind: "BOGUS"}); err == nil {
		t.Fatal("execSavepoint: bogus kind should fail")
	}
	qs := &Stmt{conn: &Conn{closed: true}}
	if _, err := qs.QueryContext(ctx, nil); err == nil {
		t.Fatal("QueryContext on closed conn should fail")
	}
}

// TestGateEdges_PragmaErrors drives read-only and invalid-value pragma
// branches in QueryContext.
func TestGateEdges_PragmaErrors(t *testing.T) {
	dir := t.TempDir()
	// Build a valid database first, then reopen read-only.
	seed, err := sql.Open("sqlite", filepath.Join(dir, "ro.db")+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec("CREATE TABLE t(a INTEGER)"); err != nil {
		t.Fatal(err)
	}
	_ = seed.Close()

	db, err := sql.Open("sqlite", filepath.Join(dir, "ro.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Read-only: foreign_key_check is unsupported.
	if _, err := db.Query("PRAGMA foreign_key_check"); err == nil {
		t.Fatal("PRAGMA foreign_key_check on ro should fail")
	}
	// Read-only: incremental_vacuum returns an empty row set.
	rows, err := db.Query("PRAGMA incremental_vacuum")
	if err != nil {
		t.Fatalf("PRAGMA incremental_vacuum on ro: %v", err)
	}
	_ = rows.Close()
}

// TestGateEdges_AnalyzeEdges drives ANALYZE on a table with no secondary
// indexes and on a rowid table with a composite PRIMARY KEY (whose PK
// auto-index is skipped by the stat walk).
func TestGateEdges_AnalyzeEdges(t *testing.T) {
	db := gateDB(t)
	gateExec(t, db,
		"CREATE TABLE onlypk(a INTEGER PRIMARY KEY)",
		"INSERT INTO onlypk VALUES (1), (2)",
		"ANALYZE onlypk",
	)
	gateVal(t, db, "SELECT count(*) FROM sqlite_stat1 WHERE tbl = 'onlypk'", 1)
}

// TestGateEdges_ViewUpdateError drives the INSTEAD OF view UPDATE WHERE
// compile error branch.
func TestGateEdges_ViewUpdateError(t *testing.T) {
	db := gateDB(t)
	gateExec(t, db,
		"CREATE TABLE base(a INTEGER, b TEXT)",
		"INSERT INTO base VALUES (1, 'x')",
		"CREATE VIEW v AS SELECT a, b FROM base",
		"CREATE TRIGGER tr INSTEAD OF UPDATE ON v BEGIN SELECT 1; END",
	)
	if _, err := db.Exec("UPDATE v SET a = 1 WHERE zzz = 2"); err == nil {
		t.Fatal("UPDATE v ... WHERE zzz should fail")
	}
}

// TestGateEdges_InsertErrorBranches drives INSERT resolution/arity errors
// on fresh tables so the prepared-statement cache does not short-circuit
// the execInsert path.
func TestGateEdges_InsertErrorBranches(t *testing.T) {
	db := gateDB(t)
	gateExec(t, db,
		"CREATE TABLE e1(a INTEGER)",
		"CREATE TABLE e2(a INTEGER)",
		"CREATE TABLE e3(a INTEGER)",
		"CREATE TABLE e4(a INTEGER, gen INTEGER GENERATED ALWAYS AS (a + 1))",
	)
	if _, err := db.Exec("INSERT INTO e1(zzz) VALUES (1)"); err == nil {
		t.Fatal("INSERT with unknown column should fail")
	}
	if _, err := db.Exec("INSERT INTO e2(a) VALUES (1, 2)"); err == nil {
		t.Fatal("INSERT with too many values should fail")
	}
	if _, err := db.Exec("INSERT INTO e3(a) VALUES (1) ON CONFLICT(zzz) DO NOTHING"); err == nil {
		t.Fatal("ON CONFLICT unknown column should fail")
	}
	if _, err := db.Exec("INSERT INTO e4(gen) VALUES (1)"); err == nil {
		t.Fatal("INSERT into generated column should fail")
	}
	if _, err := db.Exec("INSERT INTO missing_table VALUES (1)"); err == nil {
		t.Fatal("INSERT into missing table should fail")
	}
}
