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

func setupRightJoinDB(t *testing.T) (*sql.DB, context.Context) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE u(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE o(uid INTEGER, amt INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO u VALUES (1,'a'),(2,'b'),(3,'c')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO o VALUES (1,10),(1,20),(2,30)"))
	return db, ctx
}

func TestDriver_M4_11_RightJoin_Basic(t *testing.T) {
	db, ctx := setupRightJoinDB(t)
	// RIGHT JOIN: o is preserved → all orders appear, even unmatched.
	rows, err := db.QueryContext(ctx,
		"SELECT u.name, o.amt FROM u RIGHT JOIN o ON u.id = o.uid ORDER BY o.amt")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a", "10"}, {"a", "20"}, {"b", "30"}}, got)
}

func TestDriver_M4_11_RightJoin_UnmatchedLeft(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(id INTEGER, tag TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (1,'m1'),(2,'m2'),(3,'m3')"))
	// b is preserved — all b rows appear, a.id=1 matches b.id=1, the rest NULL-padded.
	rows, err := db.QueryContext(ctx,
		"SELECT a.id, b.tag FROM a RIGHT JOIN b ON a.id = b.id ORDER BY b.tag")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"1", "m1"}, {"<NULL>", "m2"}, {"<NULL>", "m3"}}, got)
}

func TestDriver_M4_11_RightJoin_Using(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE u(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE o(id INTEGER, amt INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO u VALUES (1,'a'),(2,'b')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO o VALUES (1,10),(3,30)"))
	rows, err := db.QueryContext(ctx,
		"SELECT u.name, o.amt FROM u RIGHT JOIN o USING (id) ORDER BY o.amt")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a", "10"}, {"<NULL>", "30"}}, got)
}

func TestDriver_M4_11_RightJoin_IndexOptimized(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE u(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE o(uid INTEGER, amt INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO u VALUES (1,'a'),(2,'b'),(3,'c')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO o VALUES (1,10),(2,20)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_u_id ON u(id)"))
	rows, err := db.QueryContext(ctx,
		"SELECT u.name, o.amt FROM u RIGHT JOIN o ON u.id = o.uid ORDER BY o.amt")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a", "10"}, {"b", "20"}}, got)
}

// Interop: our RIGHT JOIN vs sqlite3 CLI.
func TestInterop_M4_11_RightJoinDiff(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	requireSqlite3RightFullJoin(t, cli)
	dir := t.TempDir()
	path := filepath.Join(dir, "right.db")
	dsn := path + "?mode=rwc"
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER, ta TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(id INTEGER, tb TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1,'a1'),(2,'a2')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (1,'b1'),(3,'b3')"))

	q := "SELECT a.ta, b.tb FROM a RIGHT JOIN b ON a.id = b.id ORDER BY b.tb"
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
