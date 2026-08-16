package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestExpressionIndex_MaintainsKeysAcrossMutations(t *testing.T) {
	dsn, path := rwDSN(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX t_expr ON t(a+1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,1,'x')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(2,1,'y')")) // a+1 conflict
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(2,2,'y')"))
	require.NoError(t, exec0(db, ctx, "UPDATE t SET a=3 WHERE id=1"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(3,1,'z')"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM t WHERE id=2"))
	require.NoError(t, db.Close())

	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(4,1,'w')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(4,2,'w')"))
}

func TestExpressionIndex_IndexXInfoAndInterop(t *testing.T) {
	dsn, path := rwDSN(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INT, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_expr ON t(a+1, lower(b))"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'Ab'),(2,'Cd')"))
	var seq, cid, desc, key int64
	var name any
	var coll string
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA index_xinfo(t_expr)").Scan(&seq, &cid, &name, &desc, &coll, &key))
	require.Equal(t, int64(-2), cid)
	require.NoError(t, db.Close())
	requireSqlite3IntegrityStrict(t, path)
}

func TestPartialIndex_ImpliedPredicateAllowsLookup(t *testing.T) {
	dsn, _ := rwDSN(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, v INT, flag INT)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_v_flag ON t(v) WHERE flag = 1"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,10,0),(2,10,1),(3,20,1)"))
	var id int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM t WHERE flag = 1 AND v = 10").Scan(&id))
	require.Equal(t, int64(2), id)
	// Without implying flag=1, still correct via table scan (row with flag=0).
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM t WHERE v = 10 AND flag = 0").Scan(&id))
	require.Equal(t, int64(1), id)
}

func TestPartialIndex_QueryUsesScanWhenPredicateNotImplied(t *testing.T) {
	dsn, _ := rwDSN(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, v INT)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_v_pos ON t(v) WHERE v > 0"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,-1),(2,1),(3,2)"))
	var n int64
	// Values outside the partial predicate must still be visible via table scan.
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE v = -1").Scan(&n))
	require.Equal(t, int64(1), n)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE v = 1").Scan(&n))
	require.Equal(t, int64(1), n)
}

func TestExpressionIndex_RejectsNonDeterministic(t *testing.T) {
	dsn, _ := rwDSN(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INT)"))
	require.Error(t, exec0(db, ctx, "CREATE INDEX t_r ON t(random())"))
	require.Error(t, exec0(db, ctx, "CREATE INDEX t_p ON t(a) WHERE a > ?"))
}

func TestExpressionIndex_OfficialRoundTrip(t *testing.T) {
	cli := requireSqlite3(t)
	dir := t.TempDir()
	cbsPath := filepath.Join(dir, "cbs.db")
	db, err := sql.Open("sqlite", cbsPath+"?mode=rwc")
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INT, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_expr ON t(a+1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'x'),(2,'y')"))
	require.NoError(t, db.Close())
	out := strings.TrimSpace(runSqlite3(t, cli, cbsPath, "PRAGMA integrity_check; SELECT a FROM t WHERE a+1=3;"))
	require.Contains(t, out, "ok")
	require.Contains(t, out, "2")
}
