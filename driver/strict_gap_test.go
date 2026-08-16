package driver_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStrictTableRealCoercesInteger(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(r REAL) STRICT"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
	var kind string
	var value float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT typeof(r), r FROM t").Scan(&kind, &value))
	require.Equal(t, "real", kind)
	require.Equal(t, 1.0, value)
}

func TestStrictTableBlobRejectsText(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(b BLOB) STRICT"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES('hi')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(x'6869')"))
}
