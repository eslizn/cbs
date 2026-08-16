package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/eslizn/cbs/errs"
	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestAutoIncrementSequenceNeverReusesAndReopens(t *testing.T) {
	dsn, path := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(v) VALUES('one'),('two')"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM t WHERE id=2"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(v) VALUES('three')"))
	var id int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM t WHERE v='three'").Scan(&id))
	require.Equal(t, int64(3), id)
	var sequence int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT seq FROM sqlite_sequence WHERE name='t'").Scan(&sequence))
	require.Equal(t, int64(3), sequence)
	require.NoError(t, db.Close())

	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(v) VALUES('four')"))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM t WHERE v='four'").Scan(&id))
	require.Equal(t, int64(4), id)
}

func TestAutoIncrementRollbackDoesNotAdvanceSequence(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT)"))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO t DEFAULT VALUES")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	require.NoError(t, exec0(db, ctx, "INSERT INTO t DEFAULT VALUES"))
	var id int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM t").Scan(&id))
	require.Equal(t, int64(1), id)
}

func TestAutoIncrementExplicitHighWaterMark(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(40)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t DEFAULT VALUES"))
	var id int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT max(id) FROM t").Scan(&id))
	require.Equal(t, int64(41), id)
}

func TestAutoIncrementSavepointRollbackRestoresSequence(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT)"))
	require.NoError(t, exec0(db, ctx, "BEGIN"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t DEFAULT VALUES"))
	require.NoError(t, exec0(db, ctx, "SAVEPOINT s"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t DEFAULT VALUES"))
	require.NoError(t, exec0(db, ctx, "ROLLBACK TO s"))
	require.NoError(t, exec0(db, ctx, "RELEASE s"))
	require.NoError(t, exec0(db, ctx, "COMMIT"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t DEFAULT VALUES"))
	var ids []int64
	rows, err := db.QueryContext(ctx, "SELECT id FROM t ORDER BY id")
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.Equal(t, []int64{1, 2}, ids)
}

func TestAutoIncrementReplaceAdvancesSequence(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT UNIQUE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(v) VALUES('same')"))
	require.NoError(t, exec0(db, ctx, "INSERT OR REPLACE INTO t(v) VALUES('same')"))
	var id, sequence int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM t").Scan(&id))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT seq FROM sqlite_sequence WHERE name='t'").Scan(&sequence))
	require.Equal(t, int64(2), id)
	require.Equal(t, int64(2), sequence)
}

func TestAutoIncrementMaxRowIDIsFull(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(9223372036854775807)"))
	err := exec0(db, ctx, "INSERT INTO t DEFAULT VALUES")
	require.ErrorIs(t, err, errs.ErrFull)
}
