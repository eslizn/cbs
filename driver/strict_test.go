package driver_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/eslizn/cbs/errs"
	"github.com/stretchr/testify/require"
)

func TestStrictTableRejectsIncompatibleStorageClass(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(i INTEGER, s TEXT) STRICT"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES('42',42)"))
	err := exec0(db, ctx, "INSERT INTO t VALUES('not an integer','ok')")
	var structured *errs.Error
	require.True(t, errors.As(err, &structured))
	require.Equal(t, errs.ConstraintDataType, structured.ExtendedCode)
	require.Error(t, exec0(db, ctx, "UPDATE t SET s=x'00'"))
}

func TestStrictTableRejectsUnsupportedDeclaredType(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	err := exec0(db, context.Background(), "CREATE TABLE invalid_strict(v VARCHAR) STRICT")
	var structured *errs.Error
	require.True(t, errors.As(err, &structured))
	require.Equal(t, errs.ConstraintDataType, structured.ExtendedCode)
}

func TestStrictTablePrimaryKeyIsImplicitlyNotNull(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT, PRIMARY KEY(a,b)) STRICT"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(NULL,'x')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(1,NULL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'x')"))
}

func TestStrictAnyPreservesStorageClassAcrossReopen(t *testing.T) {
	dsn, path := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v ANY) STRICT"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES('000123')"))
	var value string
	var kind string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT v, typeof(v) FROM t").Scan(&value, &kind))
	require.Equal(t, "000123", value)
	require.Equal(t, "text", kind)
	require.NoError(t, db.Close())

	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.QueryRowContext(ctx, "SELECT v, typeof(v) FROM t").Scan(&value, &kind))
	require.Equal(t, "000123", value)
	require.Equal(t, "text", kind)
}
