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

func TestDriver_M5_1_RowNumber_Basic(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (30),(10),(20)"))

	rows, err := db.QueryContext(ctx,
		"SELECT v, ROW_NUMBER() OVER (ORDER BY v) AS rn FROM t ORDER BY v")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"10", "1"}, {"20", "2"}, {"30", "3"}}, got)
}

func TestDriver_M5_1_RowNumber_Desc(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10),(20),(30)"))

	rows, err := db.QueryContext(ctx,
		"SELECT v, ROW_NUMBER() OVER (ORDER BY v DESC) AS rn FROM t")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"30", "1"}, {"20", "2"}, {"10", "3"}}, got)
}

func TestDriver_M5_1_RowNumber_MultiOrderBy(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,3),(1,1),(1,2)"))

	rows, err := db.QueryContext(ctx,
		"SELECT a, b, ROW_NUMBER() OVER (ORDER BY a, b) AS rn FROM t")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"1", "1", "1"}, {"1", "2", "2"}, {"1", "3", "3"}}, got)
}

// Interop diff.
func TestInterop_M5_1_RowNumberDiff(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "row.db")
	dsn := path + "?mode=rwc"
	db, _ := sql.Open("sqlite", dsn)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (30),(10),(20),(50)"))

	q := "SELECT v, ROW_NUMBER() OVER (ORDER BY v) AS rn FROM t ORDER BY v"
	rows, err := db.QueryContext(ctx, q)
	require.NoError(t, err)
	ours := rowsToStrings(t, rows)
	rows.Close()
	require.NoError(t, db.Close())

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

func TestDriver_M5_1_PartitionBy(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(grp TEXT, v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES ('a',3),('a',1),('a',2),('b',5),('b',4)"))

	rows, err := db.QueryContext(ctx,
		"SELECT grp, v, ROW_NUMBER() OVER (PARTITION BY grp ORDER BY v) AS rn FROM t ORDER BY grp, v")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{
		{"a", "1", "1"}, {"a", "2", "2"}, {"a", "3", "3"},
		{"b", "4", "1"}, {"b", "5", "2"},
	}, got)
}

func TestDriver_M5_1_Rank(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10),(20),(20),(30)"))

	rows, err := db.QueryContext(ctx,
		"SELECT v, RANK() OVER (ORDER BY v) AS rk FROM t")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"10", "1"}, {"20", "2"}, {"20", "2"}, {"30", "4"}}, got)
}

func TestDriver_M5_1_DenseRank(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10),(20),(20),(30)"))

	rows, err := db.QueryContext(ctx,
		"SELECT v, DENSE_RANK() OVER (ORDER BY v) AS dr FROM t")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"10", "1"}, {"20", "2"}, {"20", "2"}, {"30", "3"}}, got)
}

// Interop: PARTITION BY + RANK diff with sqlite3 CLI.
func TestInterop_M5_1_RankDiff(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "rank.db")
	dsn := path + "?mode=rwc"
	db, _ := sql.Open("sqlite", dsn)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(grp TEXT, v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES ('a',1),('a',1),('a',2),('b',3)"))

	q := "SELECT grp, v, RANK() OVER (PARTITION BY grp ORDER BY v) AS rk FROM t"
	rows, err := db.QueryContext(ctx, q)
	require.NoError(t, err)
	ours := rowsToStrings(t, rows)
	rows.Close()
	require.NoError(t, db.Close())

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

func TestDriver_M6_5_LagBasic(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10),(20),(30)"))
	rows, err := db.QueryContext(ctx, "SELECT v, LAG(v) OVER (ORDER BY v) AS prev FROM t")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"10", "<NULL>"}, {"20", "10"}, {"30", "20"}}, got)
}

func TestDriver_M6_5_LeadBasic(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10),(20),(30)"))
	rows, err := db.QueryContext(ctx, "SELECT v, LEAD(v) OVER (ORDER BY v) AS nxt FROM t")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"10", "20"}, {"20", "30"}, {"30", "<NULL>"}}, got)
}
