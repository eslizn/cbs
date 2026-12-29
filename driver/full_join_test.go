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

func setupFullJoinDB(t *testing.T) (*sql.DB, context.Context) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE u(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE o(uid INTEGER, amt INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO u VALUES (1,'a'),(2,'b'),(4,'d')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO o VALUES (1,10),(1,20),(3,30)"))
	return db, ctx
}

func TestDriver_M4_12_FullJoin_BothSidesPreserved(t *testing.T) {
	db, ctx := setupFullJoinDB(t)
	// u: (1,a),(2,b),(4,d); o: (1,10),(1,20),(3,30)
	// matches: u1-{o1,o2} → 2 rows; unmatched u: 2,b;4,d; unmatched o: 3,30
	// Total: 5 rows.
	rows, err := db.QueryContext(ctx,
		"SELECT u.name, o.amt FROM u FULL JOIN o ON u.id = o.uid ORDER BY u.name, o.amt")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	// SQLite NULL < any value in ASC ordering, so (NULL,30) appears first.
	require.Equal(t, [][]string{
		{"<NULL>", "30"},
		{"a", "10"},
		{"a", "20"},
		{"b", "<NULL>"},
		{"d", "<NULL>"},
	}, got)
}

func TestDriver_M4_12_FullJoin_NoMatches(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER, ta TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(id INTEGER, tb TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1,'a1')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (99,'b99')"))
	// No match at all → both sides preserved with NULLs.
	rows, err := db.QueryContext(ctx,
		"SELECT a.ta, b.tb FROM a FULL JOIN b ON a.id = b.id ORDER BY a.ta IS NULL, a.ta, b.tb IS NULL, b.tb")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a1", "<NULL>"}, {"<NULL>", "b99"}}, got)
}

func TestDriver_M4_12_FullJoin_Using(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE u(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE o(id INTEGER, amt INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO u VALUES (1,'a'),(2,'b')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO o VALUES (1,10),(3,30)"))
	rows, err := db.QueryContext(ctx,
		"SELECT name, amt FROM u FULL JOIN o USING (id) ORDER BY name, amt")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"<NULL>", "30"}, {"a", "10"}, {"b", "<NULL>"}}, got)
}

func TestDriver_M4_12_FullJoin_Count(t *testing.T) {
	db, ctx := setupFullJoinDB(t)
	var n int64
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM u FULL JOIN o ON u.id = o.uid").Scan(&n))
	require.Equal(t, int64(5), n)
}

// Interop: our FULL JOIN vs sqlite3 CLI.
func TestInterop_M4_12_FullJoinDiff(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	requireSqlite3RightFullJoin(t, cli)
	dir := t.TempDir()
	path := filepath.Join(dir, "full.db")
	dsn := path + "?mode=rwc"
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER, ta TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(id INTEGER, tb TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1,'a1'),(2,'a2'),(5,'a5')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (1,'b1'),(3,'b3'),(5,'b5')"))

	q := "SELECT a.ta, b.tb FROM a FULL JOIN b ON a.id = b.id ORDER BY a.ta, b.tb"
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
