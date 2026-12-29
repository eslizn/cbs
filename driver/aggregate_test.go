package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// openLocalRW returns a fresh local-sqlite rw db handle for aggregate
// tests; uses a temp .db so each test is isolated.
func openLocalRW(t *testing.T) *sql.DB {
	t.Helper()
	dir := t.TempDir()
	dsn := dir + "/agg.db?mode=rwc"
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedKV(t *testing.T, db *sql.DB, rows [][]any) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(k TEXT, v INTEGER)"))
	stmt, err := db.PrepareContext(ctx, "INSERT INTO t(k, v) VALUES (?, ?)")
	require.NoError(t, err)
	defer stmt.Close()
	for _, r := range rows {
		_, err := stmt.ExecContext(ctx, r...)
		require.NoError(t, err)
	}
}

func TestAggregate_CountStar_Empty(t *testing.T) {
	db := openLocalRW(t)
	require.NoError(t, exec0(db, context.Background(), "CREATE TABLE t(a INTEGER)"))
	row := db.QueryRow("SELECT COUNT(*) FROM t")
	var n int64
	require.NoError(t, row.Scan(&n))
	require.Equal(t, int64(0), n)
}

func TestAggregate_CountStar_NonEmpty(t *testing.T) {
	db := openLocalRW(t)
	seedKV(t, db, [][]any{{"a", int64(1)}, {"b", int64(2)}, {"c", int64(3)}})
	row := db.QueryRow("SELECT COUNT(*) FROM t")
	var n int64
	require.NoError(t, row.Scan(&n))
	require.Equal(t, int64(3), n)
}

func TestAggregate_CountColumn_IgnoresNull(t *testing.T) {
	db := openLocalRW(t)
	require.NoError(t, exec0(db, context.Background(), "CREATE TABLE t(k TEXT, v INTEGER)"))
	require.NoError(t, exec0(db, context.Background(), "INSERT INTO t(k, v) VALUES ('a', 1), ('b', NULL), ('c', 2)"))
	var nStar, nCol int64
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM t").Scan(&nStar))
	require.NoError(t, db.QueryRow("SELECT COUNT(v) FROM t").Scan(&nCol))
	require.Equal(t, int64(3), nStar)
	require.Equal(t, int64(2), nCol, "COUNT(col) excludes NULLs")
}

func TestAggregate_SumAvgMinMax(t *testing.T) {
	db := openLocalRW(t)
	seedKV(t, db, [][]any{{"a", int64(1)}, {"a", int64(2)}, {"a", int64(3)}, {"a", int64(10)}})
	row := db.QueryRow("SELECT SUM(v), AVG(v), MIN(v), MAX(v) FROM t")
	var s int64
	var avg float64
	var mn, mx int64
	require.NoError(t, row.Scan(&s, &avg, &mn, &mx))
	require.Equal(t, int64(16), s)
	require.InDelta(t, 4.0, avg, 1e-9)
	require.Equal(t, int64(1), mn)
	require.Equal(t, int64(10), mx)
}

func TestAggregate_GroupBy_Single(t *testing.T) {
	db := openLocalRW(t)
	seedKV(t, db, [][]any{
		{"a", int64(1)}, {"a", int64(2)},
		{"b", int64(10)}, {"b", int64(20)}, {"b", int64(30)},
		{"c", int64(100)},
	})
	rows, err := db.Query("SELECT k, SUM(v), COUNT(*) FROM t GROUP BY k ORDER BY k")
	require.NoError(t, err)
	defer rows.Close()

	var got []struct {
		k string
		s int64
		c int64
	}
	for rows.Next() {
		var r struct {
			k string
			s int64
			c int64
		}
		require.NoError(t, rows.Scan(&r.k, &r.s, &r.c))
		got = append(got, r)
	}
	require.Equal(t, 3, len(got))
	require.Equal(t, "a", got[0].k)
	require.Equal(t, int64(3), got[0].s)
	require.Equal(t, int64(2), got[0].c)
	require.Equal(t, "b", got[1].k)
	require.Equal(t, int64(60), got[1].s)
	require.Equal(t, int64(3), got[1].c)
	require.Equal(t, "c", got[2].k)
	require.Equal(t, int64(100), got[2].s)
	require.Equal(t, int64(1), got[2].c)
}

func TestAggregate_GroupBy_Having(t *testing.T) {
	db := openLocalRW(t)
	seedKV(t, db, [][]any{
		{"a", int64(1)}, {"a", int64(2)}, // sum=3
		{"b", int64(10)}, {"b", int64(20)}, {"b", int64(30)}, // sum=60
		{"c", int64(100)}, // sum=100
	})
	rows, err := db.Query("SELECT k, SUM(v) FROM t GROUP BY k HAVING SUM(v) > 50 ORDER BY k")
	require.NoError(t, err)
	defer rows.Close()

	var keys []string
	for rows.Next() {
		var k string
		var s int64
		require.NoError(t, rows.Scan(&k, &s))
		keys = append(keys, k)
	}
	require.Equal(t, []string{"b", "c"}, keys)
}

func TestAggregate_AvgEmpty_ReturnsNull(t *testing.T) {
	db := openLocalRW(t)
	require.NoError(t, exec0(db, context.Background(), "CREATE TABLE t(v INTEGER)"))
	row := db.QueryRow("SELECT AVG(v) FROM t")
	var v sql.NullFloat64
	require.NoError(t, row.Scan(&v))
	require.False(t, v.Valid, "AVG over empty table returns NULL")
}

func TestAggregate_SumEmpty_ReturnsNull(t *testing.T) {
	db := openLocalRW(t)
	require.NoError(t, exec0(db, context.Background(), "CREATE TABLE t(v INTEGER)"))
	row := db.QueryRow("SELECT SUM(v) FROM t")
	var v sql.NullInt64
	require.NoError(t, row.Scan(&v))
	require.False(t, v.Valid, "SUM over empty table returns NULL")
}

func TestAggregate_NestedInExpr(t *testing.T) {
	db := openLocalRW(t)
	seedKV(t, db, [][]any{
		{"a", int64(1)}, {"a", int64(2)},
		{"b", int64(10)},
	})
	row := db.QueryRow("SELECT SUM(v) + 100 FROM t")
	var n int64
	require.NoError(t, row.Scan(&n))
	require.Equal(t, int64(113), n)
}

func TestAggregate_Where_BeforeAggregate(t *testing.T) {
	db := openLocalRW(t)
	seedKV(t, db, [][]any{
		{"a", int64(1)}, {"a", int64(2)},
		{"b", int64(10)}, {"b", int64(20)},
	})
	row := db.QueryRow("SELECT COUNT(*) FROM t WHERE k = 'a'")
	var n int64
	require.NoError(t, row.Scan(&n))
	require.Equal(t, int64(2), n)
}
