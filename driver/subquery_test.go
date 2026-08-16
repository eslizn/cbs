package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestDriver_M6_1_SubqueryFrom_Basic(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10),(20),(30)"))

	rows, err := db.QueryContext(ctx,
		"SELECT x FROM (SELECT v * 2 AS x FROM t WHERE v > 10) sq ORDER BY x")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"40"}, {"60"}}, got)
}

func TestDriver_M6_1_SubqueryFrom_Join(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t1(id INTEGER, a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t1 VALUES (1,10),(2,20)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t2(id INTEGER, b INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t2 VALUES (1,100),(2,200)"))

	rows, err := db.QueryContext(ctx,
		"SELECT sq.a, t2.b FROM (SELECT id, a FROM t1 WHERE a > 10) sq JOIN t2 ON sq.id = t2.id ORDER BY sq.a")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"20", "200"}}, got)
}
