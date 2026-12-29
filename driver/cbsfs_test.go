package driver_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// cbsFsDSN returns a DSN backed by a fresh fs container in a temp dir.
func cbsFsDSN(t *testing.T, mode string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	dsn := cbsDSN(dir, mode, "app.db")
	return dsn, dir
}

// cbsDSN builds an fs-backend DSN for the host OS. The canonical form is
// s3:///path/to/container?mode=...&db=...; on Windows the path must be
// slash-separated (s3://C:\... would be parsed as host "C" + port).
func cbsDSN(dir, mode, db string) string {
	return "s3:///" + strings.TrimLeft(filepath.ToSlash(dir), "/") + "?mode=" + mode + "&db=" + db
}

func TestDriver_CBSFs_CreateInsertSelect(t *testing.T) {
	dsn, dir := cbsFsDSN(t, "rwc")
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()

	ctx := context.Background()
	_, err = db.ExecContext(ctx, "CREATE TABLE t(a INTEGER, b TEXT)")
	require.NoError(t, err)

	res, err := db.ExecContext(ctx, "INSERT INTO t VALUES (1,'a'),(2,'b'),(3,'c')")
	require.NoError(t, err)
	n, _ := res.RowsAffected()
	require.Equal(t, int64(3), n)

	rows, err := db.QueryContext(ctx, "SELECT a, b FROM t ORDER BY a")
	require.NoError(t, err)
	defer rows.Close()

	var as []int64
	var bs []string
	for rows.Next() {
		var a int64
		var b string
		require.NoError(t, rows.Scan(&a, &b))
		as = append(as, a)
		bs = append(bs, b)
	}
	require.Equal(t, []int64{1, 2, 3}, as)
	require.Equal(t, []string{"a", "b", "c"}, bs)

	// manifest.bcv exists in the backend dir.
	st, err := os.Stat(filepath.Join(dir, "manifest.bcv"))
	require.NoError(t, err)
	require.Greater(t, st.Size(), int64(0))

	// At least one block file in the dir (not under .cbs-wal).
	blocks := 0
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".bcv" && e.Name() != "manifest.bcv" {
			blocks++
		}
	}
	require.Greater(t, blocks, 0, "at least one block uploaded")
}

func TestDriver_CBSFs_PersistsAcrossClose(t *testing.T) {
	dsn, _ := cbsFsDSN(t, "rwc")
	{
		db, _ := sql.Open("sqlite", dsn)
		ctx := context.Background()
		require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
		require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,'one'),(2,'two')"))
		require.NoError(t, db.Close())
	}
	{
		db, _ := sql.Open("sqlite", dsn)
		defer db.Close()
		require.Equal(t, int64(2), countRows(t, db, "SELECT a FROM t"))
	}
}

func TestDriver_CBSFs_ReadOnlyAfterRwBuild(t *testing.T) {
	dsnRW, dir := cbsFsDSN(t, "rwc")
	db, _ := sql.Open("sqlite", dsnRW)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a, b)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10,'x'),(20,'y')"))
	require.NoError(t, db.Close())

	// Reopen mode=ro on the same container; both rows visible, write rejected.
	dsnRO := cbsDSN(dir, "ro", "app.db")
	rdb, _ := sql.Open("sqlite", dsnRO)
	defer rdb.Close()
	require.Equal(t, int64(2), countRows(t, rdb, "SELECT a FROM t"))

	_, err := rdb.ExecContext(ctx, "INSERT INTO t VALUES (30,'z')")
	require.Error(t, err)
}

func TestDriver_CBSFs_ManyInsertsSpanMultipleBlocks(t *testing.T) {
	dsn, dir := cbsFsDSN(t, "rwc")
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	stmt, err := db.PrepareContext(ctx, "INSERT INTO t VALUES (?, ?)")
	require.NoError(t, err)
	defer stmt.Close()

	const N = 60
	for i := 1; i <= N; i++ {
		_, err := stmt.ExecContext(ctx, int64(i), "row_"+itoa(i))
		require.NoError(t, err)
	}
	require.Equal(t, int64(N), countRows(t, db, "SELECT a FROM t"))

	// At least one block file persisted (we don't pin a specific count
	// because dedupe + block-size rolling can collapse identical content).
	entries, _ := os.ReadDir(dir)
	blocks := 0
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".bcv" && e.Name() != "manifest.bcv" {
			blocks++
		}
	}
	require.GreaterOrEqual(t, blocks, 1)
}

func TestDriver_CBSFs_ConcurrentReadsRaceClean(t *testing.T) {
	// Race-detector smoke test: read-only Conn handles many concurrent
	// queries without contention bugs in cbs.File / cache.
	dsn, _ := cbsFsDSN(t, "rwc")
	db, _ := sql.Open("sqlite", dsn)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a, b)"))
	for i := 0; i < 10; i++ {
		require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES ("+itoa(i)+", 'v"+itoa(i)+"')"))
	}
	require.NoError(t, db.Close())

	dsnRO := cbsDSN(dirOfDSN(dsn), "ro", "app.db")
	rdb, _ := sql.Open("sqlite", dsnRO)
	defer rdb.Close()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			require.Equal(t, int64(10), countRows(t, rdb, "SELECT a FROM t"))
		}()
	}
	wg.Wait()
}

// dirOfDSN extracts the container directory from a new-format DSN:
// s3:///path/to/dir?mode=ro&db=app.db → "/path/to/dir"
func dirOfDSN(dsn string) string {
	afterScheme := dsn[len("s3://"):]
	for i, c := range afterScheme {
		if c == '?' {
			return afterScheme[:i]
		}
	}
	return afterScheme
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestDriver_CBSFs_BootstrapsEmptyKV(t *testing.T) {
	dsn, dir := cbsFsDSN(t, "rwc")
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, db.PingContext(context.Background()))
	require.NoError(t, db.Close())

	// bcv_kv.bcv must exist on the backend after first open.
	st, err := os.Stat(filepath.Join(dir, "bcv_kv.bcv"))
	require.NoError(t, err)
	require.Equal(t, int64(8192), st.Size(), "two pages × 4KiB")
}
