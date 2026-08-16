package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestGeneratedColumnComputedOnInsertUpdateAndReopen(t *testing.T) {
	dsn, path := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (a * 2) STORED)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(a) VALUES(3)"))
	require.NoError(t, exec0(db, ctx, "UPDATE t SET a=4"))
	var b int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t").Scan(&b))
	require.Equal(t, int64(8), b)
	require.NoError(t, db.Close())
	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t").Scan(&b))
	require.Equal(t, int64(8), b)
}

func TestGeneratedColumnsRespectDependencies(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, c INTEGER GENERATED ALWAYS AS (b + 1) STORED, b INTEGER GENERATED ALWAYS AS (a * 2) STORED)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(a) VALUES(4)"))
	var b, c int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b,c FROM t").Scan(&b, &c))
	require.Equal(t, int64(8), b)
	require.Equal(t, int64(9), c)
}

func TestGeneratedColumnCycleRejectedAtCreate(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	err := exec0(db, context.Background(), "CREATE TABLE t(a INTEGER GENERATED ALWAYS AS (b), b INTEGER GENERATED ALWAYS AS (a))")
	require.Error(t, err)
	var count int64
	require.NoError(t, db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='t'").Scan(&count))
	require.Zero(t, count)
}

func TestGeneratedColumnRejectsExplicitInsertAndUpdate(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (a * 2) STORED)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t(a,b) VALUES(2,99)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(a) VALUES(2)"))
	require.Error(t, exec0(db, ctx, "UPDATE t SET b=99"))
	var b int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t").Scan(&b))
	require.Equal(t, int64(4), b)
}

func TestGeneratedColumnIndexTracksBaseColumnUpdates(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (a * 2) STORED)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_b ON t(b)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(a) VALUES(2)"))
	require.NoError(t, exec0(db, ctx, "UPDATE t SET a=3"))
	var oldCount, newCount int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE b=4").Scan(&oldCount))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE b=6").Scan(&newCount))
	require.Zero(t, oldCount)
	require.Equal(t, int64(1), newCount)
}

func TestGeneratedColumnCannotBePrimaryKey(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.Error(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (a * 2) STORED PRIMARY KEY)"))
	require.Error(t, exec0(db, ctx, "CREATE TABLE u(a INTEGER, b INTEGER GENERATED ALWAYS AS (a * 2) STORED, PRIMARY KEY(b))"))
}

func TestGeneratedColumnCannotHaveDefault(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	err := exec0(db, context.Background(), "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (a * 2) STORED DEFAULT 0)")
	require.Error(t, err)
}

func TestGeneratedColumnCannotReferenceHiddenRowID(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	err := exec0(db, context.Background(), "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (rowid + 1) STORED)")
	require.Error(t, err)
}

func TestGeneratedColumnRejectsUnknownColumnAtCreate(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	err := exec0(db, context.Background(), "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (missing + 1) STORED)")
	require.Error(t, err)
}

func TestGeneratedColumnRejectsStatementClockFunctions(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	err := exec0(db, context.Background(), "CREATE TABLE t(a INTEGER, b TEXT GENERATED ALWAYS AS (date()) STORED)")
	require.Error(t, err)
}

func TestGeneratedColumnRejectsRandomFunctions(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	err := exec0(db, context.Background(), "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (random()) STORED)")
	require.Error(t, err)
}
