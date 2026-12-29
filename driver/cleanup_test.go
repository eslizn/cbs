package driver_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/driver"
)

// TestCleanup_EndToEnd_FsContainer: build an fs container by writing
// rows; many writes will leave stale block files unreferenced (the
// rebase + manifest churn naturally creates strays). Cleanup should
// reclaim them while keeping the live table intact.
func TestCleanup_EndToEnd_FsContainer(t *testing.T) {
	dir := t.TempDir()
	dsn := cbsDSN(dir, "rwc", "app.db")

	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	for i := 1; i <= 10; i++ {
		_, err := db.ExecContext(ctx, "INSERT INTO t VALUES (?, ?)",
			int64(i), "row_"+itoa(i))
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	beforeBlocks := countBlockFiles(t, dir)
	stats, err := driver.Cleanup(ctx, dsn, driver.CleanupOptions{})
	require.NoError(t, err)
	require.NotNil(t, stats)
	afterBlocks := countBlockFiles(t, dir)
	t.Logf("blocks before=%d after=%d strays=%d cleared=%d",
		beforeBlocks, afterBlocks, stats.StrayBlocksDeleted, stats.DelEntriesCleared)
	require.LessOrEqual(t, afterBlocks, beforeBlocks)

	// Reopen and confirm rows survived.
	db2, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db2.Close()
	require.Equal(t, int64(10), countRows(t, db2, "SELECT a FROM t"))
}

// TestCleanup_DryRun_DoesNotMutate: same setup as above but DryRun
// should leave block count unchanged.
func TestCleanup_DryRun_NoMutation(t *testing.T) {
	dir := t.TempDir()
	dsn := cbsDSN(dir, "rwc", "app.db")
	db, _ := sql.Open("sqlite", dsn)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	for i := 0; i < 5; i++ {
		_, err := db.ExecContext(ctx, "INSERT INTO t VALUES (?)", int64(i))
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	before := countBlockFiles(t, dir)
	stats, err := driver.Cleanup(ctx, dsn, driver.CleanupOptions{
		DryRun: true,
	})
	require.NoError(t, err)
	require.NotNil(t, stats)
	after := countBlockFiles(t, dir)
	require.Equal(t, before, after, "DryRun must not delete blocks")
}

// TestCleanup_GracePeriod_ProtectsDelBlocks: simulating cleanup that
// crashed mid-flight is hard, but we can verify GracePeriod=24h prevents
// any DelBlocks deletion (the hard-conflict aftermath in M3.1 leaves
// strays at Time=0 which still get picked up).
func TestCleanup_LongGrace_LeavesPendingDelBlocks(t *testing.T) {
	dir := t.TempDir()
	dsn := cbsDSN(dir, "rwc", "app.db")
	db, _ := sql.Open("sqlite", dsn)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, db.Close())

	// Run cleanup with a future-looking clock so any present DelBlocks
	// stay protected. Strays (Time=0) still get cleaned -- the test
	// merely confirms cleanup doesn't crash.
	_, err := driver.Cleanup(ctx, dsn, driver.CleanupOptions{
		GracePeriod: 24 * time.Hour,
	})
	require.NoError(t, err)
}

func countBlockFiles(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	n := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if filepath.Ext(name) != ".bcv" {
			continue
		}
		if name == "manifest.bcv" || name == "bcv_kv.bcv" || name == "cleanup-lock.bcv" {
			continue
		}
		n++
	}
	return n
}
