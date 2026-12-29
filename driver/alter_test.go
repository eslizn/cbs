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

func TestDriver_M4_15_Alter_RenameTable(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,'one')"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t RENAME TO t2"))

	// Old name gone.
	_, err := db.QueryContext(ctx, "SELECT * FROM t")
	require.Error(t, err)

	// New name works, data preserved.
	var a int64
	var b string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a, b FROM t2").Scan(&a, &b))
	require.Equal(t, int64(1), a)
	require.Equal(t, "one", b)
}

func TestDriver_RenameTableWithIndex(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_a ON t(a)"))
	// SQLite allows RENAME TO while secondary indexes exist; the index row's
	// tbl_name and SQL text are rewritten atomically.
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t RENAME TO t2"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t2 VALUES(1)"))
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t2 WHERE a=1").Scan(&count))
	require.Equal(t, int64(1), count)
	// The index survives a reopen with the renamed table.
	require.NoError(t, db.Close())
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, exec0(db, ctx, "INSERT INTO t2 VALUES(2)"))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t2 WHERE a=2").Scan(&count))
	require.Equal(t, int64(1), count)
}

func TestDriver_RenameTableRejectsSchemaObjectNameConflict(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW taken AS SELECT a FROM t"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE t RENAME TO taken"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
}

func TestDriver_M4_15_Alter_AddColumn(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1)"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t ADD COLUMN b TEXT"))

	// Existing rows get NULL for new column.
	var a int64
	var b sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a, b FROM t").Scan(&a, &b))
	require.Equal(t, int64(1), a)
	require.False(t, b.Valid)

	// New rows can set the column.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (2, 'two')"))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t WHERE a=2").Scan(&b))
	require.True(t, b.Valid)
	require.Equal(t, "two", b.String)
}

func TestDriver_M4_15_Alter_AddColumn_NoType(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER)"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t ADD c")) // no type = BLOB affinity
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 42)"))
}

func TestDriver_M4_15_Alter_PersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "alter.db")
	dsn := path + "?mode=rwc"

	{
		db, _ := sql.Open("sqlite", dsn)
		ctx := context.Background()
		require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
		require.NoError(t, exec0(db, ctx, "ALTER TABLE t RENAME TO renamed"))
		require.NoError(t, db.Close())
	}
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM renamed").Scan(&n))
}

// Interop diff against sqlite3 CLI.
func TestInterop_M4_15_AlterDiff(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "alter.db")
	dsn := path + "?mode=rwc"
	db, _ := sql.Open("sqlite", dsn)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,'one')"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t RENAME TO t2"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t2 ADD c REAL"))
	require.NoError(t, db.Close())

	q := ".schema\n"
	cmd := exec.Command(cli, path)
	cmd.Stdin = strings.NewReader(q)
	var buf strings.Builder
	cmd.Stdout = &buf
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Run())
	out := buf.String()
	require.Contains(t, out, "t2")
	require.Contains(t, out, "c REAL")
}

func TestDriver_DropColumn(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT, c REAL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,'one',1.1)"))
	// Drop column b
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t DROP COLUMN b"))
	// Insert a new row after the DROP (writing data with new column layout).
	// Existing-row rebuild and reopen persistence are covered by alter_rebuild_test.go.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (2, 2.2)"))
	var a int64
	var c float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a, c FROM t WHERE a=2").Scan(&a, &c))
	require.Equal(t, int64(2), a)
	require.Equal(t, 2.2, c)
	// Dropped column should not be accessible
	require.Error(t, exec0(db, ctx, "SELECT b FROM t"))
}

func TestDriver_DropColumnRejectsDependentIndex(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_b ON t(b)"))
	// An index on an unrelated column does not block the drop (SQLite).
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t DROP COLUMN a"))
	// ... but the indexed column itself cannot be dropped.
	require.Error(t, exec0(db, ctx, "ALTER TABLE t DROP COLUMN b"))
	// Rejection leaves both schema and index usable.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES('x')"))
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE b='x'").Scan(&count))
	require.Equal(t, int64(1), count)
}

func TestDriver_RenameColumn(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,'one')"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t RENAME COLUMN b TO c"))
	// Old column name fails
	require.Error(t, exec0(db, ctx, "SELECT b FROM t"))
	// New column name works
	var a int64
	var c string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a, c FROM t").Scan(&a, &c))
	require.Equal(t, int64(1), a)
	require.Equal(t, "one", c)
}

func TestDriver_RenameColumnWithIndex(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_b ON t(b)"))
	// SQLite rewrites the index declaration when the column is renamed.
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t RENAME COLUMN b TO c"))
	require.NoError(t, db.Close())
	// The persisted index declaration stays valid after reconnect.
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1, 'x')"))
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE c='x'").Scan(&count))
	require.Equal(t, int64(1), count)
}

func TestDriver_TempTable(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1)"))
	// Create a TEMP table with same name — it should shadow the regular table
	require.NoError(t, exec0(db, ctx, "CREATE TEMP TABLE t(a INTEGER)"))
	// TEMP table is empty (shadowing regular table)
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&n))
	require.Equal(t, int64(0), n)
}

func TestDriver_TempTable_InsertSelect(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TEMP TABLE tmp(x INTEGER, y TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO tmp VALUES (1,'hello'),(2,'world')"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tmp").Scan(&n))
	require.Equal(t, int64(2), n)
	var x int64
	var y string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT x, y FROM tmp WHERE x=1").Scan(&x, &y))
	require.Equal(t, int64(1), x)
	require.Equal(t, "hello", y)
}

func TestDriver_TempTable_IfNotExists(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TEMP TABLE t(a)"))
	// IF NOT EXISTS should be a no-op
	require.NoError(t, exec0(db, ctx, "CREATE TEMP TABLE IF NOT EXISTS t(a)"))
	// Without IF NOT EXISTS should fail
	require.Error(t, exec0(db, ctx, "CREATE TEMP TABLE t(a)"))
}

func TestDriver_DropColumn_PersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dropcol.db")
	dsn := path + "?mode=rwc"
	{
		db, _ := sql.Open("sqlite", dsn)
		ctx := context.Background()
		require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT, c REAL)"))
		require.NoError(t, exec0(db, ctx, "ALTER TABLE t DROP COLUMN b"))
		require.NoError(t, db.Close())
	}
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	// After reopen, the dropped column b should not be in the schema.
	// The SQL text was updated, so re-parsing from sqlite_schema yields columns a + c.
	require.Error(t, exec0(db, ctx, "SELECT b FROM t"))
}

func TestDriver_RenameColumn_PersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rencol.db")
	dsn := path + "?mode=rwc"
	{
		db, _ := sql.Open("sqlite", dsn)
		ctx := context.Background()
		require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
		require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,'hello')"))
		require.NoError(t, exec0(db, ctx, "ALTER TABLE t RENAME COLUMN b TO z"))
		require.NoError(t, db.Close())
	}
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.Error(t, exec0(db, ctx, "SELECT b FROM t"))
	// New column name exists after reopen.
	var a int64
	var z string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a, z FROM t").Scan(&a, &z))
	require.Equal(t, int64(1), a)
	require.Equal(t, "hello", z)
}
