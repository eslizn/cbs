package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// M8.4: ALTER TABLE physical rebuild tests.

func TestDriver_DropColumn_ExistingRows(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT, c REAL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,'one',1.1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (2,'two',2.2)"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t DROP COLUMN b"))

	// After physical rebuild, existing rows should have correct values.
	var a int64
	var c float64

	require.NoError(t, db.QueryRowContext(ctx, "SELECT a, c FROM t WHERE a=1").Scan(&a, &c))
	require.Equal(t, int64(1), a)
	require.InDelta(t, 1.1, c, 0.001)

	require.NoError(t, db.QueryRowContext(ctx, "SELECT a, c FROM t WHERE a=2").Scan(&a, &c))
	require.Equal(t, int64(2), a)
	require.InDelta(t, 2.2, c, 0.001)

	// New rows work too.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (3, 3.3)"))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a, c FROM t WHERE a=3").Scan(&a, &c))
	require.Equal(t, int64(3), a)
	require.InDelta(t, 3.3, c, 0.001)
}

func TestDriver_DropColumn_MiddleColumn(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER, c INTEGER, d INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 2, 3, 4)"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t DROP COLUMN c"))

	var a, b, d int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a, b, d FROM t WHERE a=1").Scan(&a, &b, &d))
	require.Equal(t, int64(1), a)
	require.Equal(t, int64(2), b)
	require.Equal(t, int64(4), d)
}

func TestDriver_DropColumn_PersistsAfterReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "droprebuild.db")
	dsn := path + "?mode=rwc"

	{
		db, _ := sql.Open("sqlite", dsn)
		ctx := context.Background()
		require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT, c REAL)"))
		require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,'one',1.1)"))
		require.NoError(t, exec0(db, ctx, "ALTER TABLE t DROP COLUMN b"))
		db.Close()
	}

	// Reopen and verify data is correct after catalog reload.
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	// Column b should not exist.
	require.Error(t, exec0(db, ctx, "SELECT b FROM t"))

	// Existing row should have correct values after reopen.
	var a int64
	var c float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a, c FROM t WHERE a=1").Scan(&a, &c))
	require.Equal(t, int64(1), a)
	require.InDelta(t, 1.1, c, 0.001)
}
