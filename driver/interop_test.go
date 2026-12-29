package driver_test

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// requireSqlite3 skips the test if sqlite3 CLI is missing. Don't fail CI
// where it isn't installed.
func requireSqlite3(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	return path
}

// requireSqlite3RightFullJoin skips CLI interop tests when the system sqlite3
// predates RIGHT/FULL JOIN support (introduced in SQLite 3.39.0). The CBS
// implementation is still covered by the in-process RIGHT/FULL JOIN tests;
// this only avoids treating an older reference CLI as an interop failure.
func requireSqlite3RightFullJoin(t *testing.T, cli string) {
	t.Helper()
	probe := "SELECT 1 FROM (SELECT 1 AS x) a RIGHT JOIN (SELECT 1 AS y) b ON a.x=b.y;" +
		"SELECT 1 FROM (SELECT 1 AS x) a FULL JOIN (SELECT 1 AS y) b ON a.x=b.y;"
	if out, err := exec.Command(cli, ":memory:", probe).CombinedOutput(); err != nil {
		t.Skipf("sqlite3 CLI lacks RIGHT/FULL JOIN support: %v: %s", err, strings.TrimSpace(string(out)))
	}
}

// runSqlite3 runs sqlite3 with the given dot-commands / SQL, captures
// stdout. Errors propagate as test failures.
func runSqlite3(t *testing.T, sqlite3, dbPath, script string) string {
	t.Helper()
	cmd := exec.Command(sqlite3, dbPath)
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "sqlite3 stderr: %s", string(out))
	return string(out)
}

// TestInterop_OurDB_ReadByCLI: we write a .db with our local-sqlite
// driver; sqlite3 CLI reads it back and the rows match.
func TestInterop_OurDB_ReadByCLI(t *testing.T) {
	cli := requireSqlite3(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "ours.db")

	db, err := sql.Open("sqlite",
		path+"?mode=rwc")
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,'one'),(2,'two'),(3,'three')"))
	require.NoError(t, db.Close())

	// SQLite CLI must see the same rows. CLI reads WAL too if -wal file exists.
	out := runSqlite3(t, cli, path,
		".mode list\n.headers off\nSELECT a, b FROM t ORDER BY a;\n")
	require.Equal(t, "1|one\n2|two\n3|three\n", out)
}

// TestInterop_OurIndex_ReadByCLI: our driver creates a secondary index;
// the sqlite3 CLI must see it in sqlite_schema, and its query planner
// should route equality lookups through the index.
func TestInterop_OurIndex_ReadByCLI(t *testing.T) {
	cli := requireSqlite3(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "our-idx.db")

	db, err := sql.Open("sqlite",
		path+"?mode=rwc")
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10,'x'),(20,'y'),(30,'z'),(40,'w')"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_a ON t(a)"))
	require.NoError(t, db.Close())

	// (1) sqlite_schema must contain a type='index' row for idx_a with the
	// original CREATE statement.
	out := runSqlite3(t, cli, path,
		".mode list\n.headers off\nSELECT type, name, tbl_name FROM sqlite_schema WHERE type='index' ORDER BY name;\n")
	require.Contains(t, out, "index|idx_a|t")

	// (2) The CLI's own EXPLAIN QUERY PLAN should route WHERE a = ? through
	// the index we created.
	plan := runSqlite3(t, cli, path,
		"EXPLAIN QUERY PLAN SELECT b FROM t WHERE a = 20;\n")
	require.Contains(t, plan, "USING INDEX idx_a")

	// (3) The CLI must be able to read rows using the index.
	rows := runSqlite3(t, cli, path,
		".mode list\n.headers off\nSELECT b FROM t WHERE a = 30;\n")
	require.Equal(t, "z\n", rows)
}

// TestInterop_CLI_DB_ReadByUs: sqlite3 CLI creates a db; our driver opens
// it and reads back the expected rows.
func TestInterop_CLI_DB_ReadByUs(t *testing.T) {
	cli := requireSqlite3(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "cli.db")

	// Build the CLI db from scratch.
	runSqlite3(t, cli, path, `
CREATE TABLE t(a INTEGER, b TEXT);
INSERT INTO t VALUES (10, 'x'), (20, 'y'), (30, 'z');
`)

	db, err := sql.Open("sqlite",
		path+"?mode=ro")
	require.NoError(t, err)
	defer db.Close()

	rows, err := db.Query("SELECT a, b FROM t ORDER BY a")
	require.NoError(t, err)
	defer rows.Close()

	var got [][2]string
	for rows.Next() {
		var a int64
		var b string
		require.NoError(t, rows.Scan(&a, &b))
		got = append(got, [2]string{itoa(int(a)), b})
	}
	require.Equal(t, [][2]string{{"10", "x"}, {"20", "y"}, {"30", "z"}}, got)
}

// TestInterop_OurFsContainer_DBExtractedReadByCLI: we write to an fs
// container, recover the db's blocks into a flat .db file, and confirm
// the CLI reads it. This validates that our cbs writer emits SQLite-
// compatible main-file bytes.
func TestInterop_OurFsContainer_DBExtractedReadByCLI(t *testing.T) {
	cli := requireSqlite3(t)
	dir := t.TempDir()
	dsn := cbsDSN(dir, "rwc", "app.db")

	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE notes(id INTEGER, body TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO notes VALUES (1,'hello'),(2,'world')"))
	require.NoError(t, db.Close())

	// Recover the post-commit bytes for app.db. Same trick as kv_test.go's
	// buildKVBytes: walk manifest -> concat blocks in order -> trim to
	// DBSizePages * PageSize.
	raw := recoverFsContainerDB(t, dir)
	flatPath := filepath.Join(t.TempDir(), "flat.db")
	require.NoError(t, os.WriteFile(flatPath, raw, 0o644))

	out := runSqlite3(t, cli, flatPath,
		".mode list\n.headers off\nSELECT id, body FROM notes ORDER BY id;\n")
	require.Equal(t, "1|hello\n2|world\n", out)
}
