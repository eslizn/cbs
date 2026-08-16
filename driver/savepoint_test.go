package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestSavepointStartsAndCommitsTransaction(t *testing.T) {
	dsn, path := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "SAVEPOINT outer"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "RELEASE outer"))
	require.NoError(t, db.Close())

	reopened, err := sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer reopened.Close()
	var count int64
	require.NoError(t, reopened.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&count))
	require.Equal(t, int64(1), count)
}

func TestSavepointRollbackToKeepsTargetActive(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	for _, statement := range []string{
		"CREATE TABLE t(v INTEGER)",
		"SAVEPOINT MixedCase",
		"INSERT INTO t VALUES(1)",
		"SAVEPOINT nested",
		"INSERT INTO t VALUES(2)",
		"ROLLBACK TO mixedcase",
		"INSERT INTO t VALUES(3)",
		"RELEASE MIXEDCASE",
	} {
		require.NoError(t, exec0(db, ctx, statement), statement)
	}
	rows, err := db.QueryContext(ctx, "SELECT v FROM t ORDER BY v")
	require.NoError(t, err)
	defer rows.Close()
	var values []int64
	for rows.Next() {
		var value int64
		require.NoError(t, rows.Scan(&value))
		values = append(values, value)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []int64{3}, values)
}

func TestSavepointDuplicateNameUsesInnermost(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	for _, statement := range []string{
		"CREATE TABLE t(v INTEGER)",
		"SAVEPOINT same",
		"INSERT INTO t VALUES(1)",
		"SAVEPOINT same",
		"INSERT INTO t VALUES(2)",
		"ROLLBACK TO same",
		"RELEASE same",
		"INSERT INTO t VALUES(3)",
		"RELEASE same",
	} {
		require.NoError(t, exec0(db, ctx, statement), statement)
	}
	var sum int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sum(v) FROM t").Scan(&sum))
	require.Equal(t, int64(4), sum)
}

func TestSavepointInsideDatabaseSQLTransaction(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	for _, statement := range []string{
		"INSERT INTO t VALUES(1)",
		"SAVEPOINT child",
		"INSERT INTO t VALUES(2)",
		"ROLLBACK TO child",
		"RELEASE child",
		"INSERT INTO t VALUES(3)",
	} {
		_, err = tx.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	require.NoError(t, tx.Commit())
	var sum int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sum(v) FROM t").Scan(&sum))
	require.Equal(t, int64(4), sum)
}

func TestSavepointFullRollbackClearsFrames(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	for _, statement := range []string{
		"CREATE TABLE t(v INTEGER)",
		"SAVEPOINT outer",
		"SAVEPOINT inner",
		"INSERT INTO t VALUES(1)",
		"ROLLBACK",
	} {
		require.NoError(t, exec0(db, ctx, statement), statement)
	}
	require.ErrorContains(t, exec0(db, ctx, "RELEASE outer"), "no such savepoint")
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(2)"))
	var sum int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sum(v) FROM t").Scan(&sum))
	require.Equal(t, int64(2), sum)
}
