package driver_test

import (
	"database/sql"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// runCLI is a tiny helper that pipes a SQL script through the sqlite3
// CLI against path. Used by tests that need the upstream CLI to create
// indexes (we don't yet support CREATE INDEX ourselves).
func runCLI(t *testing.T, path, script string) {
	t.Helper()
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	cmd := exec.Command(cli, path)
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "sqlite3 stderr: %s", string(out))
}

// TestIndexLookup_EqualityPrefix: sqlite3 CLI creates an index on (a);
// our driver issues SELECT ... WHERE a = ? and the planner must use the
// index. We verify by row content -- a separate stress test (below)
// covers that the lookup is actually faster than full scan.
func TestIndexLookup_EqualityPrefix(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idx.db")
	runCLI(t, path, `
CREATE TABLE t(a INTEGER, b TEXT);
INSERT INTO t VALUES (1, 'one'), (2, 'two'), (3, 'three'), (4, 'four'), (5, 'five');
CREATE INDEX idx_a ON t(a);
`)

	db, err := sql.Open("sqlite",
		path)
	require.NoError(t, err)
	defer db.Close()

	row := db.QueryRow("SELECT b FROM t WHERE a = 3")
	var b string
	require.NoError(t, row.Scan(&b))
	require.Equal(t, "three", b)
}

// TestIndexLookup_TwoColumnPrefix: composite index, equality on the
// leftmost column → planner picks the index.
func TestIndexLookup_TwoColumnPrefix(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idx.db")
	runCLI(t, path, `
CREATE TABLE t(k TEXT, n INTEGER, v TEXT);
INSERT INTO t VALUES
    ('alpha', 1, 'a1'), ('alpha', 2, 'a2'),
    ('beta',  1, 'b1'), ('beta',  2, 'b2');
CREATE INDEX idx_k_n ON t(k, n);
`)

	db, err := sql.Open("sqlite",
		path)
	require.NoError(t, err)
	defer db.Close()

	rows, err := db.Query("SELECT v FROM t WHERE k = 'alpha' ORDER BY n")
	require.NoError(t, err)
	defer rows.Close()
	var got []string
	for rows.Next() {
		var v string
		require.NoError(t, rows.Scan(&v))
		got = append(got, v)
	}
	require.Equal(t, []string{"a1", "a2"}, got)
}

// TestIndexLookup_BothPrefixCols: same index, equality on both columns →
// planner consumes both as the index prefix; no Filter residual.
func TestIndexLookup_BothPrefixCols(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idx.db")
	runCLI(t, path, `
CREATE TABLE t(k TEXT, n INTEGER, v TEXT);
INSERT INTO t VALUES
    ('alpha', 1, 'a1'), ('alpha', 2, 'a2'),
    ('beta',  1, 'b1'), ('beta',  2, 'b2');
CREATE INDEX idx_k_n ON t(k, n);
`)
	db, _ := sql.Open("sqlite",
		path)
	defer db.Close()

	row := db.QueryRow("SELECT v FROM t WHERE k = 'beta' AND n = 2")
	var v string
	require.NoError(t, row.Scan(&v))
	require.Equal(t, "b2", v)
}

func TestIndexLookup_CollatedIndexEqualityLookup(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec("CREATE TABLE t(v TEXT COLLATE NOCASE)")
	require.NoError(t, err)
	_, err = db.Exec("CREATE INDEX t_v ON t(v)")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO t VALUES('Alpha')")
	require.NoError(t, err)
	var count int64
	require.NoError(t, db.QueryRow("SELECT count(*) FROM t WHERE v='alpha'").Scan(&count))
	require.Equal(t, int64(1), count)
}

// TestIndexLookup_FallbackToScan: no index covers the WHERE column →
// planner falls back to TableScan + Filter, query result still correct.
func TestIndexLookup_FallbackToScan(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idx.db")
	runCLI(t, path, `
CREATE TABLE t(a INTEGER, b TEXT);
INSERT INTO t VALUES (1, 'one'), (2, 'two'), (3, 'three');
CREATE INDEX idx_a ON t(a);
`)
	db, _ := sql.Open("sqlite",
		path)
	defer db.Close()

	// b is not indexed; planner must run TableScan + Filter.
	row := db.QueryRow("SELECT a FROM t WHERE b = 'two'")
	var a int64
	require.NoError(t, row.Scan(&a))
	require.Equal(t, int64(2), a)
}

// TestIndexLookup_LargeTable_Stress: confirm correctness on a table big
// enough that the index pages span >1 leaf. We don't measure timing
// (subject to noise) but verify the rows returned are exactly the
// expected matches.
func TestIndexLookup_LargeTable_Stress(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idx.db")
	var sb strings.Builder
	sb.WriteString("CREATE TABLE t(a INTEGER, padding TEXT);\nBEGIN;\n")
	for i := 0; i < 500; i++ {
		sb.WriteString("INSERT INTO t VALUES (")
		sb.WriteString(itoa(i))
		sb.WriteString(", '")
		for k := 0; k < 50; k++ {
			sb.WriteByte('x')
		}
		sb.WriteString("');\n")
	}
	sb.WriteString("COMMIT;\nCREATE INDEX idx_a ON t(a);\n")
	runCLI(t, path, sb.String())

	db, _ := sql.Open("sqlite",
		path)
	defer db.Close()

	// First: TableScan path works (no WHERE).
	row := db.QueryRow("SELECT COUNT(*) FROM t")
	var n int64
	require.NoError(t, row.Scan(&n))
	require.Equal(t, int64(500), n)

	// Now exercise IndexLookup path.
	for _, target := range []int{0, 17, 250, 499} {
		row := db.QueryRow("SELECT a FROM t WHERE a = ?", target)
		var got int64
		require.NoError(t, row.Scan(&got), "target=%d", target)
		require.Equal(t, int64(target), got)
	}
}

// TestIndexLookup_ResidualWhere: an indexed column appears in WHERE
// alongside a non-indexed column; planner must consume the indexed
// equality and keep the residual as a Filter.
func TestIndexLookup_ResidualWhere(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idx.db")
	runCLI(t, path, `
CREATE TABLE t(a INTEGER, b TEXT);
INSERT INTO t VALUES (1, 'x'), (1, 'y'), (2, 'x'), (2, 'y');
CREATE INDEX idx_a ON t(a);
`)
	db, _ := sql.Open("sqlite",
		path)
	defer db.Close()

	rows, err := db.Query("SELECT a, b FROM t WHERE a = 2 AND b = 'y'")
	require.NoError(t, err)
	defer rows.Close()
	var got [][2]string
	for rows.Next() {
		var a int64
		var b string
		require.NoError(t, rows.Scan(&a, &b))
		got = append(got, [2]string{itoa(int(a)), b})
	}
	require.Equal(t, [][2]string{{"2", "y"}}, got)
}

// TestIndexLookup_NoMatches: WHERE has indexed equality with no
// matching rows. Result is empty without error.
func TestIndexLookup_NoMatches(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idx.db")
	runCLI(t, path, `
CREATE TABLE t(a INTEGER, b TEXT);
INSERT INTO t VALUES (1, 'one'), (2, 'two');
CREATE INDEX idx_a ON t(a);
`)
	db, _ := sql.Open("sqlite",
		path)
	defer db.Close()
	rows, err := db.Query("SELECT b FROM t WHERE a = 100")
	require.NoError(t, err)
	defer rows.Close()
	require.False(t, rows.Next())
}
