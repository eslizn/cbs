package driver_test

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/eslizn/cbs"
	"github.com/stretchr/testify/require"
)

func TestGeneratedVirtualNotPersistedAcrossReopenComputation(t *testing.T) {
	dsn, path := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (a * 2) VIRTUAL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(a) VALUES(5)"))
	var b int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t").Scan(&b))
	require.Equal(t, int64(10), b)
	require.NoError(t, db.Close())
	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t").Scan(&b))
	require.Equal(t, int64(10), b)
	require.NoError(t, exec0(db, ctx, "UPDATE t SET a=7"))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t").Scan(&b))
	require.Equal(t, int64(14), b)
}

func TestGeneratedVirtualIndexMembership(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (a * 2) VIRTUAL)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_b ON t(b)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(a) VALUES(2)"))
	require.NoError(t, exec0(db, ctx, "UPDATE t SET a=3"))
	var oldCount, newCount int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE b=4").Scan(&oldCount))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE b=6").Scan(&newCount))
	require.Zero(t, oldCount)
	require.Equal(t, int64(1), newCount)
}

func TestGeneratedUniqueConstraint(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (a) STORED UNIQUE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(a) VALUES(1)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t(a) VALUES(1)"))
}

func TestGeneratedVirtualAndStoredOfficialInterop(t *testing.T) {
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 CLI not available")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "mixed.db")
	db, err := sql.Open("sqlite", path+"?mode=rwc")
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (a*2) VIRTUAL, c INTEGER GENERATED ALWAYS AS (a*3) STORED)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(a) VALUES(5)"))
	var a, b, c int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a,b,c FROM t").Scan(&a, &b, &c))
	require.Equal(t, []int64{5, 10, 15}, []int64{a, b, c})
	require.NoError(t, db.Close())

	cmd := exec.Command(sqlite3, path, "SELECT a,b,c FROM t; PRAGMA integrity_check;")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "5|10|15")
	require.Contains(t, strings.TrimSpace(string(out)), "ok")
	_ = os.Remove(path)
}

func TestStrictTableRealBlobAndAny(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(r REAL, b BLOB, a ANY) STRICT"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,x'00','hi')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(x'00','hi',1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(NULL,NULL,NULL)"))
	var kind string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT typeof(r) FROM t WHERE a='hi'").Scan(&kind))
	require.Equal(t, "real", kind)
}

func TestStrictTableNotNull(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v TEXT NOT NULL) STRICT"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(NULL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES('x')"))
}

func TestStrictTableWithGenerated(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER GENERATED ALWAYS AS (a+1) STORED) STRICT"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(a) VALUES(1)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t(a) VALUES('nope')"))
	var b int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t").Scan(&b))
	require.Equal(t, int64(2), b)
}
