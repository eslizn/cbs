package driver_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/eslizn/cbs/errs"
	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestDefaultValuesOmittedColumnsAndReopen(t *testing.T) {
	dsn, path := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, n INTEGER DEFAULT (40+2), s TEXT DEFAULT 'default')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(s) VALUES('explicit')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t DEFAULT VALUES"))
	var beforeCloseN int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT n FROM t WHERE id=2").Scan(&beforeCloseN))
	require.Equal(t, int64(42), beforeCloseN)
	require.NoError(t, db.Close())

	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT id,n,s FROM t ORDER BY id")
	require.NoError(t, err)
	defer rows.Close()
	type item struct {
		id, n int64
		s     string
	}
	var got []item
	for rows.Next() {
		var value item
		require.NoError(t, rows.Scan(&value.id, &value.n, &value.s))
		got = append(got, value)
	}
	require.Equal(t, []item{{1, 42, "explicit"}, {2, 42, "default"}}, got)
}

func TestNotNullConstraintActions(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT NOT NULL DEFAULT 'fallback')"))
	err := exec0(db, ctx, "INSERT INTO t(v) VALUES(NULL)")
	require.Error(t, err)
	var structured *errs.Error
	require.True(t, errors.As(err, &structured))
	require.Equal(t, errs.ConstraintNotNull, structured.ExtendedCode)
	require.NoError(t, exec0(db, ctx, "INSERT OR IGNORE INTO t(v) VALUES(NULL),('kept')"))
	require.NoError(t, exec0(db, ctx, "INSERT OR REPLACE INTO t(v) VALUES(NULL)"))
	var joined string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT group_concat(v,',') FROM t ORDER BY id").Scan(&joined))
	require.Equal(t, "kept,fallback", joined)
}

func TestNotNullReplaceWithoutDefaultFallsBackToAbort(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v TEXT NOT NULL ON CONFLICT REPLACE)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(NULL)"))
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&count))
	require.Zero(t, count)
}

func TestCheckConstraintFalseFailsAndNullPasses(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER, CONSTRAINT positive CHECK(v > 0))"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(NULL),(1)"))
	err := exec0(db, ctx, "INSERT INTO t VALUES(2),(-1),(3)")
	require.Error(t, err)
	var structured *errs.Error
	require.True(t, errors.As(err, &structured))
	require.Equal(t, errs.ConstraintCheck, structured.ExtendedCode)
	require.Error(t, exec0(db, ctx, "UPDATE t SET v=-2 WHERE v=1"))
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE v=1 OR v IS NULL").Scan(&count))
	require.Equal(t, int64(2), count)
}
