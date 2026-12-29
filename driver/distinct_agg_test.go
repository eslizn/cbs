package driver_test

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// setupDistinctDB seeds a table with intentional duplicates + one NULL for
// the DISTINCT-aggregate suite.
func setupDistinctDB(t *testing.T) (*sql.DB, context.Context) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(g TEXT, v INTEGER)"))
	require.NoError(t, exec0(db, ctx, `
INSERT INTO t(g, v) VALUES
  ('a', 1), ('a', 1), ('a', 2), ('a', NULL),
  ('b', 1), ('b', 3), ('b', 3);
`))
	return db, ctx
}

// TestDriver_M4_9_CountDistinct — global COUNT(DISTINCT v) counts unique
// non-NULL values across the whole table.
func TestDriver_M4_9_CountDistinct(t *testing.T) {
	db, ctx := setupDistinctDB(t)
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(DISTINCT v) FROM t").Scan(&n))
	// {1, 2, 3} → 3 distinct non-NULL values.
	require.Equal(t, int64(3), n)
}

// TestDriver_M4_9_CountDistinct_ByGroup — DISTINCT applied per group.
func TestDriver_M4_9_CountDistinct_ByGroup(t *testing.T) {
	db, ctx := setupDistinctDB(t)
	rows, err := db.QueryContext(ctx,
		"SELECT g, COUNT(DISTINCT v) FROM t GROUP BY g ORDER BY g")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{
		{"a", "2"}, // {1, 2} distinct non-NULL
		{"b", "2"}, // {1, 3}
	}, got)
}

// TestDriver_M4_9_CountVsCountDistinct — non-DISTINCT count includes
// duplicates but excludes NULLs; DISTINCT dedups the survivors.
func TestDriver_M4_9_CountVsCountDistinct(t *testing.T) {
	db, ctx := setupDistinctDB(t)
	var total, distinct int64
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT COUNT(v), COUNT(DISTINCT v) FROM t").Scan(&total, &distinct))
	// Non-NULL v values: 1,1,2, 1,3,3 → 6 total; distinct: 3.
	require.Equal(t, int64(6), total)
	require.Equal(t, int64(3), distinct)
}

// TestDriver_M4_9_SumDistinct — SUM(DISTINCT v) sums each unique non-NULL
// value once per group.
func TestDriver_M4_9_SumDistinct(t *testing.T) {
	db, ctx := setupDistinctDB(t)
	rows, err := db.QueryContext(ctx,
		"SELECT g, SUM(v), SUM(DISTINCT v) FROM t GROUP BY g ORDER BY g")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	// group a: sum=1+1+2=4, sum-distinct=1+2=3
	// group b: sum=1+3+3=7, sum-distinct=1+3=4
	require.Equal(t, [][]string{
		{"a", "4", "3"},
		{"b", "7", "4"},
	}, got)
}

// TestDriver_M4_9_AvgDistinct — AVG(DISTINCT v).
func TestDriver_M4_9_AvgDistinct(t *testing.T) {
	db, ctx := setupDistinctDB(t)
	// group b non-NULL v: {1,3,3}. AVG(v) = 7/3 ≈ 2.333; AVG(DISTINCT) = 4/2 = 2.
	rows, err := db.QueryContext(ctx,
		"SELECT AVG(v), AVG(DISTINCT v) FROM t WHERE g = 'b'")
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())
	var avg, avgDistinct float64
	require.NoError(t, rows.Scan(&avg, &avgDistinct))
	require.InDelta(t, 7.0/3.0, avg, 1e-9)
	require.InDelta(t, 2.0, avgDistinct, 1e-9)
}

// TestDriver_M4_9_MinMaxDistinctIsNoOp — MIN/MAX with DISTINCT gives the
// same result as without (SQLite semantics).
func TestDriver_M4_9_MinMaxDistinctIsNoOp(t *testing.T) {
	db, ctx := setupDistinctDB(t)
	var min1, max1, min2, max2 int64
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT MIN(v), MAX(v), MIN(DISTINCT v), MAX(DISTINCT v) FROM t").
		Scan(&min1, &max1, &min2, &max2))
	require.Equal(t, min1, min2)
	require.Equal(t, max1, max2)
}

// TestDriver_M4_9_CountDistinct_NullExcluded — verifies NULL never enters
// the distinct set (i.e. multiple NULLs don't inflate the count).
func TestDriver_M4_9_CountDistinct_NullExcluded(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(v) VALUES (NULL),(NULL),(1),(1),(2)"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(DISTINCT v) FROM t").Scan(&n))
	require.Equal(t, int64(2), n)
}

// Interop diff a few DISTINCT queries against sqlite3 CLI.
func TestInterop_M4_9_DistinctAggDiff(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "distinct.db")
	dsn := path + "?mode=rwc"
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(g TEXT, v INTEGER)"))
	require.NoError(t, exec0(db, ctx, `INSERT INTO t VALUES
  ('a',1),('a',1),('a',2),('a',NULL),
  ('b',1),('b',3),('b',3);`))
	require.NoError(t, db.Close())

	cases := []string{
		"SELECT COUNT(DISTINCT v) FROM t",
		"SELECT g, COUNT(DISTINCT v), SUM(DISTINCT v) FROM t GROUP BY g ORDER BY g",
		"SELECT COUNT(v), COUNT(DISTINCT v), SUM(v), SUM(DISTINCT v) FROM t",
	}
	for _, q := range cases {
		// Let sqlite3 read/checkpoint the closed writer's WAL before opening
		// our read-only connection. Running both engines against the same
		// live WAL is a cross-process locking test, not a result-diff test.
		cmd := exec.Command(cli, path)
		cmd.Stdin = strings.NewReader(".mode list\n.nullvalue <NULL>\n.headers off\n" + q + ";\n")
		var buf strings.Builder
		cmd.Stdout = &buf
		cmd.Stderr = os.Stderr
		require.NoError(t, cmd.Run(), q)
		out := strings.TrimRight(buf.String(), "\n")
		var cliRows [][]string
		if out != "" {
			for _, line := range strings.Split(out, "\n") {
				cliRows = append(cliRows, strings.Split(line, "|"))
			}
		}

		oursDB, err := sql.Open("sqlite", path+"?mode=ro")
		require.NoError(t, err, q)
		rows, err := oursDB.QueryContext(ctx, q)
		require.NoError(t, err, q)
		ours := rowsToStrings(t, rows)
		require.NoError(t, rows.Close())
		require.NoError(t, oursDB.Close())
		require.Equal(t, cliRows, ours, "query %q", q)
	}
}
