package driver_test

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestIntegerPrimaryKeyRowIDAlias(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, value TEXT)"))
	for _, statement := range []string{
		"INSERT INTO t(value) VALUES('auto')",
		"INSERT INTO t(id,value) VALUES(NULL,'null')",
		"INSERT INTO t(id,value) VALUES(0,'zero')",
		"INSERT INTO t(id,value) VALUES(-5,'negative')",
		"INSERT INTO t(rowid,value) VALUES(100,'hidden')",
	} {
		require.NoError(t, exec0(db, ctx, statement), statement)
	}
	rows, err := db.QueryContext(ctx, "SELECT id,rowid,_rowid_,oid,value FROM t ORDER BY rowid")
	require.NoError(t, err)
	defer rows.Close()
	type item struct {
		id    int64
		value string
	}
	var got []item
	for rows.Next() {
		var id, rowid, private, oid int64
		var value string
		require.NoError(t, rows.Scan(&id, &rowid, &private, &oid, &value))
		require.Equal(t, id, rowid)
		require.Equal(t, id, private)
		require.Equal(t, id, oid)
		got = append(got, item{id: id, value: value})
	}
	require.Equal(t, []item{{-5, "negative"}, {0, "zero"}, {1, "auto"}, {2, "null"}, {100, "hidden"}}, got)
}

func TestIntegerPrimaryKeyTableConstraintAliasesRowID(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER, value TEXT, PRIMARY KEY(id))"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(value) VALUES('x')"))
	var id, rowID int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id,rowid FROM t").Scan(&id, &rowID))
	require.Equal(t, int64(1), id)
	require.Equal(t, id, rowID)
}

func TestIntegerPrimaryKeyConflictAndUpdateBehavior(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, value TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(7,'original')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(7,'duplicate')"))
	require.NoError(t, exec0(db, ctx, "INSERT OR IGNORE INTO t VALUES(7,'ignored')"))
	require.NoError(t, exec0(db, ctx, "INSERT OR REPLACE INTO t VALUES(7,'replacement')"))
	require.NoError(t, exec0(db, ctx, "UPDATE t SET id=9 WHERE id=7"))
	var id, rowID int64
	var value string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id,rowid,value FROM t").Scan(&id, &rowID, &value))
	require.Equal(t, int64(9), id)
	require.Equal(t, id, rowID)
	require.Equal(t, "replacement", value)
}

func TestRowIDNameShadowing(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(rowid TEXT, value TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(rowid,value) VALUES('declared','x')"))
	var declared string
	var hidden int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT rowid,_rowid_ FROM t").Scan(&declared, &hidden))
	require.Equal(t, "declared", declared)
	require.Equal(t, int64(1), hidden)
}

func TestRowIDMaximumFallbackBoundValue(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY)"))
	_, err := db.ExecContext(ctx, "INSERT INTO t VALUES(?)", int64(math.MaxInt64))
	require.NoError(t, err)
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(NULL)"))
	var count int64
	var minimum int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*),min(id) FROM t").Scan(&count, &minimum))
	require.Equal(t, int64(2), count)
	require.Greater(t, minimum, int64(0))
	require.Less(t, minimum, int64(math.MaxInt64))
}

func TestPrimaryKeyDescIsNotRowIDAlias(t *testing.T) {
	db := openMutationDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY DESC, value TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(8,'x')"))
	var id, rowID int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id,rowid FROM t").Scan(&id, &rowID))
	require.Equal(t, int64(8), id)
	require.Equal(t, int64(1), rowID)
}
