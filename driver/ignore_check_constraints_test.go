package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIgnoreCheckConstraints(t *testing.T) {
	db := batteryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER CHECK(v > 0))"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(-1)"))
	require.NoError(t, exec0(db, ctx, "PRAGMA ignore_check_constraints=ON"))
	batteryVal(t, db, "PRAGMA ignore_check_constraints", int64(1))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(-1)"))
	require.NoError(t, exec0(db, ctx, "PRAGMA ignore_check_constraints=OFF"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(-2)"))
}

func TestReadUncommittedState(t *testing.T) {
	db := batteryDB(t)
	require.NoError(t, exec0(db, context.Background(), "PRAGMA read_uncommitted=ON"))
	batteryVal(t, db, "PRAGMA read_uncommitted", int64(1))
	require.NoError(t, exec0(db, context.Background(), "PRAGMA read_uncommitted=OFF"))
	batteryVal(t, db, "PRAGMA read_uncommitted", int64(0))
}

func TestReadUncommittedDoesNotExposeUncommittedRows(t *testing.T) {
	ctx := context.Background()
	dsn := t.TempDir() + "/read-uncommitted.db?mode=rwc"
	seed, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer seed.Close()
	require.NoError(t, exec0(seed, ctx, "CREATE TABLE ru(v INTEGER)"))
	writer, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer writer.Close()
	reader, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer reader.Close()
	require.NoError(t, exec0(reader, ctx, "PRAGMA read_uncommitted=ON"))
	tx, err := writer.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO ru VALUES(7)")
	require.NoError(t, err)
	var count int64
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT count(*) FROM ru").Scan(&count))
	require.Equal(t, int64(0), count)
	require.NoError(t, tx.Commit())
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT count(*) FROM ru").Scan(&count))
	require.Equal(t, int64(1), count)
}

func TestCompatibilityPragmasHaveQueryAndAssignmentPaths(t *testing.T) {
	db := batteryDB(t)
	ctx := context.Background()
	for _, name := range []string{"analysis_limit", "automatic_index", "journal_size_limit", "legacy_alter_table", "optimize", "stats", "wal_autocheckpoint"} {
		rows, err := db.QueryContext(ctx, "PRAGMA "+name)
		require.NoError(t, err, name)
		require.NoError(t, rows.Close())
		require.NoError(t, exec0(db, ctx, "PRAGMA "+name+"=1"), name)
		rows, err = db.QueryContext(ctx, "PRAGMA "+name)
		require.NoError(t, err, name)
		require.NoError(t, rows.Close())
	}
	require.Error(t, exec0(db, ctx, "PRAGMA analysis_limit=not-a-number"))
	require.Error(t, exec0(db, ctx, "PRAGMA read_uncommitted=not-a-boolean"))
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "PRAGMA foreign_keys=OFF")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	rows, err := db.QueryContext(ctx, "PRAGMA unknown_compatibility_pragma")
	require.NoError(t, err)
	cols, err := rows.Columns()
	require.NoError(t, err)
	require.Empty(t, cols)
	require.NoError(t, rows.Close())
}

func TestReverseUnorderedSelectsChangesScanOrder(t *testing.T) {
	db := batteryDB(t)
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE rev(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO rev VALUES(1),(2),(3)"))
	require.NoError(t, exec0(db, ctx, "PRAGMA reverse_unordered_selects=ON"))
	batteryVal(t, db, "PRAGMA reverse_unordered_selects", int64(1))
	rows, err := db.Query("SELECT v FROM rev")
	require.NoError(t, err)
	defer rows.Close()
	var got []int
	for rows.Next() {
		var v int
		require.NoError(t, rows.Scan(&v))
		got = append(got, v)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []int{3, 2, 1}, got)
}

func TestMaxPageCountStopsTailAllocation(t *testing.T) {
	db := batteryDB(t)
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE limited(v BLOB)"))
	require.NoError(t, exec0(db, ctx, "PRAGMA max_page_count=2"))
	batteryVal(t, db, "PRAGMA max_page_count", int64(2))
	err := exec0(db, ctx, "INSERT INTO limited VALUES(randomblob(10000))")
	require.Error(t, err)
}

func TestDataVersionChangesForAnotherConnectionCommit(t *testing.T) {
	ctx := context.Background()
	mem := batteryDB(t)
	var memVersion int64
	require.NoError(t, mem.QueryRowContext(ctx, "PRAGMA data_version").Scan(&memVersion))
	dsn := t.TempDir() + "/data-version.db?mode=rwc"
	seed, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer seed.Close()
	require.NoError(t, exec0(seed, ctx, "CREATE TABLE dv(v INTEGER)"))
	readerDB, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer readerDB.Close()
	readerDB.SetMaxOpenConns(1)
	writerDB, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer writerDB.Close()
	var before, after int64
	require.NoError(t, readerDB.QueryRowContext(ctx, "PRAGMA data_version").Scan(&before))
	_, err = readerDB.ExecContext(ctx, "INSERT INTO dv VALUES(0)")
	require.NoError(t, err)
	require.NoError(t, readerDB.QueryRowContext(ctx, "PRAGMA data_version").Scan(&after))
	require.Equal(t, before, after, "own commits must not change data_version")
	_, err = writerDB.ExecContext(ctx, "INSERT INTO dv VALUES(1)")
	require.NoError(t, err)
	require.NoError(t, readerDB.QueryRowContext(ctx, "PRAGMA data_version").Scan(&after))
	require.NotEqual(t, before, after)
}

func TestColumnNamePragmas(t *testing.T) {
	db := batteryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE cn(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO cn VALUES(1)"))
	rows, err := db.Query("SELECT cn.a FROM cn")
	require.NoError(t, err)
	cols, err := rows.Columns()
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, cols)
	require.NoError(t, rows.Close())
	require.NoError(t, exec0(db, ctx, "PRAGMA full_column_names=ON"))
	rows, err = db.Query("SELECT cn.a FROM cn")
	require.NoError(t, err)
	cols, err = rows.Columns()
	require.NoError(t, err)
	require.Equal(t, []string{"cn.a"}, cols)
	require.NoError(t, rows.Close())
	require.NoError(t, exec0(db, ctx, "PRAGMA full_column_names=OFF"))
	require.NoError(t, exec0(db, ctx, "PRAGMA short_column_names=OFF"))
	rows, err = db.Query("SELECT cn.a FROM cn")
	require.NoError(t, err)
	cols, err = rows.Columns()
	require.NoError(t, err)
	require.Equal(t, []string{"cn.a"}, cols)
	require.NoError(t, rows.Close())
	require.NoError(t, exec0(db, ctx, "CREATE TABLE cn2(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO cn2 VALUES(2)"))
	rows, err = db.Query("SELECT cn.a, cn2.a, cn.a+1 AS plus FROM cn JOIN cn2")
	require.NoError(t, err)
	cols, err = rows.Columns()
	require.NoError(t, err)
	require.Equal(t, []string{"cn.a", "cn2.a", "plus"}, cols)
	require.NoError(t, rows.Close())
}

func TestRandomFunctionBoundaries(t *testing.T) {
	db := batteryDB(t)
	for i := 0; i < 64; i++ {
		var value int64
		require.NoError(t, db.QueryRow("SELECT random()").Scan(&value))
		require.NotEqual(t, int64(-1<<63), value)
	}
	var length int
	require.NoError(t, db.QueryRow("SELECT length(randomblob(NULL))").Scan(&length))
	require.Equal(t, 1, length)
	require.NoError(t, db.QueryRow("SELECT length(randomblob(-5))").Scan(&length))
	require.Equal(t, 1, length)
	require.NoError(t, db.QueryRow("SELECT length(randomblob(8))").Scan(&length))
	require.Equal(t, 8, length)
}
