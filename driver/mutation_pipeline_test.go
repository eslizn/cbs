package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestConflictAbortRollsBackWholeStatement(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER UNIQUE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
	err := exec0(db, ctx, "INSERT INTO t VALUES(2),(1),(3)")
	require.Error(t, err)
	require.Equal(t, []int64{1}, mutationInts(t, db, "SELECT v FROM t ORDER BY v"))
}

func TestConflictIgnoreSkipsOnlyConflictingRows(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER UNIQUE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
	result, err := db.ExecContext(ctx, "INSERT OR IGNORE INTO t VALUES(2),(1),(3)")
	require.NoError(t, err)
	changed, err := result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(2), changed)
	require.Equal(t, []int64{1, 2, 3}, mutationInts(t, db, "SELECT v FROM t ORDER BY v"))
}

func TestConflictFailPreservesEarlierRows(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER UNIQUE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
	err := exec0(db, ctx, "INSERT OR FAIL INTO t VALUES(2),(1),(3)")
	require.Error(t, err)
	require.Equal(t, []int64{1, 2}, mutationInts(t, db, "SELECT v FROM t ORDER BY v"))
}

func TestConflictReplaceDeletesEveryConflictingRow(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER UNIQUE, b INTEGER UNIQUE, note TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,10,'left'),(2,20,'right')"))
	require.NoError(t, exec0(db, ctx, "INSERT OR REPLACE INTO t VALUES(1,20,'replacement')"))
	var count int64
	var note string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*),max(note) FROM t").Scan(&count, &note))
	require.Equal(t, int64(1), count)
	require.Equal(t, "replacement", note)
}

func TestConflictRollbackEndsOuterTransaction(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER UNIQUE)"))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO t VALUES(1)")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT OR ROLLBACK INTO t VALUES(2),(1)")
	require.Error(t, err)
	// The conflict algorithm has already rolled back the physical transaction;
	// this call merely releases database/sql's logical transaction handle.
	require.Error(t, tx.Rollback())
	require.Empty(t, mutationInts(t, db, "SELECT v FROM t"))
}

func TestMutationPipelineNotNullAndCheck(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER NOT NULL ON CONFLICT IGNORE CHECK(v > 0))"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(NULL),(2)"))
	require.Equal(t, []int64{2}, mutationInts(t, db, "SELECT v FROM t"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(-1)"))
	require.Equal(t, []int64{2}, mutationInts(t, db, "SELECT v FROM t"))
}

func TestMutationPipelineUpdateConflictActions(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER UNIQUE, note TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'one'),(2,'two')"))
	require.NoError(t, exec0(db, ctx, "UPDATE OR IGNORE t SET v=1 WHERE v=2"))
	require.Equal(t, []int64{1, 2}, mutationInts(t, db, "SELECT v FROM t ORDER BY v"))
	require.NoError(t, exec0(db, ctx, "UPDATE OR REPLACE t SET v=1,note='kept' WHERE v=2"))
	var count int64
	var note string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*),max(note) FROM t").Scan(&count, &note))
	require.Equal(t, int64(1), count)
	require.Equal(t, "kept", note)
}

func openMutationDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func mutationInts(t *testing.T, db *sql.DB, query string) []int64 {
	t.Helper()
	rows, err := db.Query(query)
	require.NoError(t, err)
	defer rows.Close()
	var values []int64
	for rows.Next() {
		var value int64
		require.NoError(t, rows.Scan(&value))
		values = append(values, value)
	}
	require.NoError(t, rows.Err())
	return values
}
