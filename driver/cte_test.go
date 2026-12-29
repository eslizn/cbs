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

func TestDriver_M4_14_Cte_BareSelect(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "WITH c AS (SELECT 42 AS x) SELECT x FROM c").Scan(&n))
	require.Equal(t, int64(42), n)
}

func TestDriver_M4_14_Cte_MultipleRefs(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE src(id INTEGER, v TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO src VALUES (1,'x'),(2,'y'),(3,'z')"))
	// Same CTE referenced twice in a self-join style.
	rows, err := db.QueryContext(ctx,
		"WITH a AS (SELECT id, v FROM src WHERE id <= 2) "+
			"SELECT a1.v, a2.v FROM a a1 JOIN a a2 ON a1.id < a2.id ORDER BY a1.v")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"x", "y"}}, got)
}

func TestDriver_M4_14_Cte_ExplicitColumns(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	rows, err := db.QueryContext(ctx,
		"WITH c(x, y) AS (SELECT 1, 'hello') SELECT x, y FROM c")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"1", "hello"}}, got)
}

func TestDriver_M4_14_Cte_DependentCtes(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	// b references a.
	var n int64
	require.NoError(t, db.QueryRowContext(ctx,
		"WITH a AS (SELECT 10 AS v), b AS (SELECT v * 2 AS d FROM a) SELECT d FROM b").
		Scan(&n))
	require.Equal(t, int64(20), n)
}

func TestDriver_M4_14_Cte_Aggregate(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1),(2),(3),(3)"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx,
		"WITH c AS (SELECT v FROM t WHERE v > 1) SELECT COUNT(DISTINCT v) FROM c").
		Scan(&n))
	require.Equal(t, int64(2), n)
}

func TestDriver_M6_13_Cte_RecursiveAccepted(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	// WITH RECURSIVE is now accepted; non-UNION ALL body may fail at analysis.
	// Simple anchor-only recursive CTE works as regular CTE.
	var n int64
	err := db.QueryRow("WITH RECURSIVE c AS (SELECT 42 AS x) SELECT x FROM c").Scan(&n)
	require.NoError(t, err)
	require.Equal(t, int64(42), n)
}

func TestDriver_M4_14_Cte_ColumnCountMismatch(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	// CTE declares 3 columns but subquery outputs 2.
	_, err := db.Query("WITH c(a, b, c) AS (SELECT 1, 2) SELECT * FROM c")
	require.Error(t, err)
}

// Interop diff against sqlite3 CLI.
func TestInterop_M4_14_CteDiff(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "cte.db")
	dsn := path + "?mode=rwc"
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1),(2),(2),(3)"))

	q := "WITH c AS (SELECT v, COUNT(*) AS cnt FROM t GROUP BY v) SELECT v, cnt FROM c ORDER BY v"
	rows, err := db.QueryContext(ctx, q)
	require.NoError(t, err)
	ours := rowsToStrings(t, rows)
	rows.Close()

	cmd := exec.Command(cli, path)
	cmd.Stdin = strings.NewReader(".mode list\n.nullvalue <NULL>\n.headers off\n" + q + ";\n")
	var buf strings.Builder
	cmd.Stdout = &buf
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Run())
	out := strings.TrimRight(buf.String(), "\n")
	var cliRows [][]string
	if out != "" {
		for _, line := range strings.Split(out, "\n") {
			cliRows = append(cliRows, strings.Split(line, "|"))
		}
	}
	require.Equal(t, cliRows, ours)
}
