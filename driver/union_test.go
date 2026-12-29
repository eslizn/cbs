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

func TestDriver_M5_3_UnionAll(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1),(2)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (3),(4)"))

	rows, err := db.QueryContext(ctx,
		"SELECT v FROM a UNION ALL SELECT v FROM b ORDER BY v")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"1"}, {"2"}, {"3"}, {"4"}}, got)
}

// Interop diff.
func TestInterop_M5_3_UnionAllDiff(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "union.db")
	dsn := path + "?mode=rwc"
	db, _ := sql.Open("sqlite", dsn)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t1(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t1 VALUES (1),(2)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t2(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t2 VALUES (2),(3)"))
	require.NoError(t, db.Close())

	q := "SELECT v FROM t1 UNION ALL SELECT v FROM t2 ORDER BY v"
	cmd := exec.Command(cli, path)
	cmd.Stdin = strings.NewReader(".mode list\n.headers off\n" + q + ";\n")
	var buf strings.Builder
	cmd.Stdout = &buf
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Run())
	out := strings.TrimRight(buf.String(), "\n")
	var cliRows []string
	if out != "" {
		for _, line := range strings.Split(out, "\n") {
			cliRows = append(cliRows, line)
		}
	}
	// CLI outputs: 1,2,2,3
	require.Equal(t, []string{"1", "2", "2", "3"}, cliRows)
}

func TestDriver_M5_5_UnionDedup(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1),(2)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (2),(3)"))

	rows, err := db.QueryContext(ctx,
		"SELECT v FROM a UNION SELECT v FROM b ORDER BY v")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	// UNION dedups: 1,2,3 (2 from b is deduplicated).
	require.Equal(t, [][]string{{"1"}, {"2"}, {"3"}}, got)
}
