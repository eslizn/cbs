package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestChangesAndTotalChangesIncludeTriggerSemantics(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	for _, statement := range []string{
		"CREATE TABLE t(v INTEGER UNIQUE)",
		"CREATE TABLE audit(v INTEGER)",
		"CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO audit VALUES(NEW.v) END",
		"INSERT INTO t VALUES(1)",
	} {
		require.NoError(t, exec0(db, ctx, statement), statement)
	}
	assertCounters(t, db, 1, 1, 2)

	require.Error(t, exec0(db, ctx, "INSERT OR FAIL INTO t VALUES(2),(1),(3)"))
	assertCounters(t, db, 2, 1, 4)
	require.Equal(t, []int64{1, 2}, mutationInts(t, db, "SELECT v FROM t ORDER BY v"))

	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(4),(1),(5)"))
	assertCounters(t, db, 3, 0, 5)
	require.Equal(t, []int64{1, 2}, mutationInts(t, db, "SELECT v FROM t ORDER BY v"))
}

func TestLastInsertRowIDUnaffectedByIgnoredAndUpsertRows(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER UNIQUE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
	assertCounters(t, db, 1, 1, 1)
	require.NoError(t, exec0(db, ctx, "INSERT OR IGNORE INTO t VALUES(1)"))
	assertCounters(t, db, 1, 0, 1)
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1) ON CONFLICT(v) DO UPDATE SET v=excluded.v"))
	assertCounters(t, db, 1, 1, 2)
}

func TestChangesCountersSurviveRollbackAndSavepointRollback(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO t VALUES(1)")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	assertCounters(t, db, 1, 1, 1)

	for _, statement := range []string{
		"SAVEPOINT s",
		"INSERT INTO t VALUES(2)",
		"ROLLBACK TO s",
		"RELEASE s",
	} {
		require.NoError(t, exec0(db, ctx, statement), statement)
	}
	assertCounters(t, db, 1, 1, 2)
	require.Empty(t, mutationInts(t, db, "SELECT v FROM t"))
}

func TestChangesCountersArePhysicalConnectionLocal(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(2)
	ctx := context.Background()
	left, err := db.Conn(ctx)
	require.NoError(t, err)
	defer left.Close()
	right, err := db.Conn(ctx)
	require.NoError(t, err)
	defer right.Close()
	_, err = left.ExecContext(ctx, "CREATE TABLE t(v INTEGER)")
	require.NoError(t, err)
	_, err = left.ExecContext(ctx, "INSERT INTO t VALUES(1)")
	require.NoError(t, err)
	var leftLast, leftChanges, leftTotal int64
	require.NoError(t, left.QueryRowContext(ctx, "SELECT last_insert_rowid(),changes(),total_changes()").Scan(&leftLast, &leftChanges, &leftTotal))
	var rightLast, rightChanges, rightTotal int64
	require.NoError(t, right.QueryRowContext(ctx, "SELECT last_insert_rowid(),changes(),total_changes()").Scan(&rightLast, &rightChanges, &rightTotal))
	require.Equal(t, []int64{1, 1, 1}, []int64{leftLast, leftChanges, leftTotal})
	require.Equal(t, []int64{0, 0, 0}, []int64{rightLast, rightChanges, rightTotal})
}

func assertCounters(t *testing.T, db *sql.DB, last, changes, total int64) {
	t.Helper()
	var gotLast, gotChanges, gotTotal int64
	require.NoError(t, db.QueryRow("SELECT last_insert_rowid(),changes(),total_changes()").Scan(&gotLast, &gotChanges, &gotTotal))
	require.Equal(t, []int64{last, changes, total}, []int64{gotLast, gotChanges, gotTotal})
}
