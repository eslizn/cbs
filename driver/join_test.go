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

// setupJoinDB seeds two related tables for JOIN tests.
func setupJoinDB(t *testing.T) (*sql.DB, context.Context) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE users(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE orders(uid INTEGER, amount INTEGER)"))
	require.NoError(t, exec0(db, ctx,
		"INSERT INTO users VALUES (1,'alice'),(2,'bob'),(3,'carol')"))
	require.NoError(t, exec0(db, ctx,
		"INSERT INTO orders VALUES (1,10),(1,20),(2,30)"))
	return db, ctx
}

// rowsToSlices reads all rows into [][]any (as sql.NullString-style tuples).
func rowsToStrings(t *testing.T, rows *sql.Rows) [][]string {
	t.Helper()
	cols, err := rows.Columns()
	require.NoError(t, err)
	var out [][]string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			var ns sql.NullString
			ptrs[i] = &ns
			vals[i] = &ns
		}
		require.NoError(t, rows.Scan(ptrs...))
		row := make([]string, len(cols))
		for i, v := range vals {
			ns := *v.(*sql.NullString)
			if !ns.Valid {
				row[i] = "<NULL>"
			} else {
				row[i] = ns.String
			}
		}
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestDriver_M4_7_InnerJoin_Basic(t *testing.T) {
	db, ctx := setupJoinDB(t)
	rows, err := db.QueryContext(ctx,
		"SELECT u.name, o.amount FROM users u JOIN orders o ON u.id = o.uid ORDER BY u.name, o.amount")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{
		{"alice", "10"},
		{"alice", "20"},
		{"bob", "30"},
	}, got)
}

func TestDriver_M4_7_InnerJoin_NoMatchEmpty(t *testing.T) {
	db, ctx := setupJoinDB(t)
	// carol (id=3) has no orders → INNER = empty.
	rows, err := db.QueryContext(ctx,
		"SELECT * FROM users u JOIN orders o ON u.id = o.uid WHERE u.name = 'carol'")
	require.NoError(t, err)
	defer rows.Close()
	require.False(t, rows.Next())
}

func TestDriver_M4_7_LeftJoin_NullPad(t *testing.T) {
	db, ctx := setupJoinDB(t)
	rows, err := db.QueryContext(ctx,
		"SELECT u.name, o.amount FROM users u LEFT JOIN orders o ON u.id = o.uid ORDER BY u.name, o.amount")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{
		{"alice", "10"},
		{"alice", "20"},
		{"bob", "30"},
		{"carol", "<NULL>"},
	}, got)
}

func TestDriver_M4_7_LeftJoin_EmptyRight(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(x INTEGER, y TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1),(2)"))
	rows, err := db.QueryContext(ctx,
		"SELECT a.id, b.y FROM a LEFT JOIN b ON a.id = b.x ORDER BY a.id")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{
		{"1", "<NULL>"},
		{"2", "<NULL>"},
	}, got)
}

func TestDriver_M4_7_ThreeTableChain(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER, aname TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(aid INTEGER, bid INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(bid INTEGER, cname TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1,'a1'),(2,'a2')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (1,10),(2,20)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES (10,'c10'),(20,'c20')"))
	rows, err := db.QueryContext(ctx,
		"SELECT a.aname, c.cname FROM a JOIN b ON a.id = b.aid JOIN c ON b.bid = c.bid ORDER BY a.aname")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a1", "c10"}, {"a2", "c20"}}, got)
}

func TestDriver_M4_7_MultiConditionOn(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(x INTEGER, y INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(x INTEGER, y INTEGER, tag TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1,10),(1,20),(2,10)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (1,10,'match'),(1,20,'match2'),(2,20,'nope')"))
	rows, err := db.QueryContext(ctx,
		"SELECT b.tag FROM a JOIN b ON a.x = b.x AND a.y = b.y ORDER BY b.tag")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"match"}, {"match2"}}, got)
}

func TestDriver_M4_7_JoinPlusWhere(t *testing.T) {
	db, ctx := setupJoinDB(t)
	rows, err := db.QueryContext(ctx,
		"SELECT u.name, o.amount FROM users u JOIN orders o ON u.id = o.uid WHERE o.amount > 10 ORDER BY o.amount")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"alice", "20"}, {"bob", "30"}}, got)
}

func TestDriver_M4_7_StarAllSources(t *testing.T) {
	db, ctx := setupJoinDB(t)
	rows, err := db.QueryContext(ctx,
		"SELECT * FROM users u JOIN orders o ON u.id = o.uid ORDER BY u.id, o.amount")
	require.NoError(t, err)
	defer rows.Close()
	cols, err := rows.Columns()
	require.NoError(t, err)
	require.Equal(t, []string{"id", "name", "uid", "amount"}, cols)
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{
		{"1", "alice", "1", "10"},
		{"1", "alice", "1", "20"},
		{"2", "bob", "2", "30"},
	}, got)
}

func TestDriver_M4_7_TableStar(t *testing.T) {
	db, ctx := setupJoinDB(t)
	rows, err := db.QueryContext(ctx,
		"SELECT o.* FROM users u JOIN orders o ON u.id = o.uid ORDER BY o.amount")
	require.NoError(t, err)
	defer rows.Close()
	cols, err := rows.Columns()
	require.NoError(t, err)
	require.Equal(t, []string{"uid", "amount"}, cols)
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{
		{"1", "10"},
		{"1", "20"},
		{"2", "30"},
	}, got)
}

func TestDriver_M4_7_AmbiguousColumnRejected(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(id INTEGER)"))
	// unqualified 'id' matches both → ambiguous.
	_, err := db.QueryContext(ctx, "SELECT id FROM a JOIN b ON a.id = b.id")
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "ambiguous")
}

func TestDriver_M4_7_CountStarInJoin(t *testing.T) {
	db, ctx := setupJoinDB(t)
	var n int64
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM users u JOIN orders o ON u.id = o.uid").Scan(&n))
	require.Equal(t, int64(3), n)
}

func TestDriver_M4_7_CountNonNullInLeftJoin(t *testing.T) {
	db, ctx := setupJoinDB(t)
	// LEFT JOIN produces 4 rows (carol paired with NULL). COUNT(o.amount)
	// excludes NULLs → 3.
	var total, nonNull int64
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT COUNT(*), COUNT(o.amount) FROM users u LEFT JOIN orders o ON u.id = o.uid").
		Scan(&total, &nonNull))
	require.Equal(t, int64(4), total)
	require.Equal(t, int64(3), nonNull)
}

func TestDriver_M4_7_GroupByJoin(t *testing.T) {
	db, ctx := setupJoinDB(t)
	rows, err := db.QueryContext(ctx,
		"SELECT u.name, SUM(o.amount) FROM users u JOIN orders o ON u.id = o.uid GROUP BY u.name ORDER BY u.name")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"alice", "30"}, {"bob", "30"}}, got)
}

func TestDriver_M4_7_OrderByQualifier(t *testing.T) {
	db, ctx := setupJoinDB(t)
	rows, err := db.QueryContext(ctx,
		"SELECT o.amount FROM users u JOIN orders o ON u.id = o.uid ORDER BY o.amount DESC")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"30"}, {"20"}, {"10"}}, got)
}

func TestDriver_M4_7_LimitAfterJoin(t *testing.T) {
	db, ctx := setupJoinDB(t)
	rows, err := db.QueryContext(ctx,
		"SELECT o.amount FROM users u JOIN orders o ON u.id = o.uid ORDER BY o.amount LIMIT 2")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"10"}, {"20"}}, got)
}

// Interop: our driver builds the DB and executes JOIN queries; sqlite3
// CLI executes the same queries; results must match.
func TestInterop_M4_7_JoinDiff(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "join.db")

	dsn := path + "?mode=rwc"
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE users(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE orders(uid INTEGER, amount INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO users VALUES (1,'alice'),(2,'bob'),(3,'carol')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO orders VALUES (1,10),(1,20),(2,30)"))
	require.NoError(t, db.Close())

	cases := []struct {
		name, query string
	}{
		{"inner", "SELECT u.name, o.amount FROM users u JOIN orders o ON u.id = o.uid ORDER BY u.name, o.amount"},
		{"left", "SELECT u.name, o.amount FROM users u LEFT JOIN orders o ON u.id = o.uid ORDER BY u.name, o.amount"},
		{"count-nonnull", "SELECT COUNT(o.amount) FROM users u LEFT JOIN orders o ON u.id = o.uid"},
	}
	for _, c := range cases {
		// CLI goes first so it can checkpoint the closed writer's WAL. A
		// live-writer WAL test needs real cross-process locks and belongs in
		// a separate concurrency suite.
		cmd := exec.Command(cli, path)
		cmd.Stdin = strings.NewReader(".mode list\n.nullvalue <NULL>\n.headers off\n" + c.query + ";\n")
		var buf strings.Builder
		cmd.Stdout = &buf
		cmd.Stderr = os.Stderr
		require.NoError(t, cmd.Run(), c.name)
		out := strings.TrimRight(buf.String(), "\n")

		var cliRows [][]string
		if out != "" {
			for _, line := range strings.Split(out, "\n") {
				cliRows = append(cliRows, strings.Split(line, "|"))
			}
		}

		oursDB, err := sql.Open("sqlite", path+"?mode=ro")
		require.NoError(t, err, c.name)
		rows, err := oursDB.QueryContext(ctx, c.query)
		require.NoError(t, err, c.name)
		ours := rowsToStrings(t, rows)
		require.NoError(t, rows.Close())
		require.NoError(t, oursDB.Close())
		require.Equal(t, cliRows, ours, "case %s: query %q", c.name, c.query)
	}
}

func TestDriver_M4_17_CrossJoin_Cartesian(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(x TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1),(2)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES ('x'),('y')"))
	rows, err := db.QueryContext(ctx, "SELECT a.v, b.x FROM a CROSS JOIN b ORDER BY a.v, b.x")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"1", "x"}, {"1", "y"}, {"2", "x"}, {"2", "y"}}, got)
}

func TestDriver_M5_2_NaturalJoin(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER, x TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(id INTEGER, y TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1,'a1'),(2,'a2')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (1,'b1'),(3,'b3')"))
	rows, err := db.QueryContext(ctx,
		"SELECT x, y FROM a NATURAL JOIN b ORDER BY x")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a1", "b1"}}, got)
}

func TestDriver_M5_2_NaturalLeftJoin(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER, x TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(id INTEGER, y TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1,'a1'),(2,'a2')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (1,'b1')"))
	rows, err := db.QueryContext(ctx,
		"SELECT x, y FROM a NATURAL LEFT JOIN b ORDER BY x")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a1", "b1"}, {"a2", "<NULL>"}}, got)
}
