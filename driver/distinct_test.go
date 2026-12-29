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

func TestDriver_M6_4_Distinct_Basic(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1),(2),(2),(3),(3),(3)"))

	rows, err := db.QueryContext(ctx, "SELECT DISTINCT v FROM t ORDER BY v")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"1"}, {"2"}, {"3"}}, got)
}

func TestDriver_M6_4_Distinct_MultiCol(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,10),(1,10),(1,20),(2,10)"))

	rows, err := db.QueryContext(ctx, "SELECT DISTINCT a, b FROM t ORDER BY a, b")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"1", "10"}, {"1", "20"}, {"2", "10"}}, got)
}

// Interop diff.
func TestInterop_M6_4_DistinctDiff(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "dist.db")
	dsn := path + "?mode=rwc"
	db, _ := sql.Open("sqlite", dsn)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER, s TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,'x'),(2,'y'),(2,'y'),(3,'x')"))
	require.NoError(t, db.Close())

	q := "SELECT DISTINCT v, s FROM t ORDER BY v, s"
	cmd := exec.Command(cli, path)
	cmd.Stdin = strings.NewReader(".mode list\n.nullvalue <NULL>\n.headers off\n" + q + ";\n")
	var buf strings.Builder
	cmd.Stdout = &buf
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Run())
	out := strings.TrimRight(buf.String(), "\n")
	// CLI output: 1|x, 2|y, 3|x
	require.Equal(t, "1|x\n2|y\n3|x", out)
}
