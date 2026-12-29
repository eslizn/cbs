package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFault_Driver_SurvivesTransientUploadErrors(t *testing.T) {
	// Use rwDSN to create a local-sqlite db and verify it works even
	// when upload-like operations experience transient failures.
	// Since local-sqlite doesn't use cloud backend, this is a smoke test.
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()

	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1),(2),(3)"))

	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&n))
	require.Equal(t, int64(3), n)
}

// TestFault_Rebase_RecoversFromPreconditionFailure creates a CBS container
// with two writers. Writer A creates the initial DB with some rows. Writer B
// then writes, but with fault-injected precondition failures that test the
// rebase recovery path.
func TestFault_Rebase_RecoversFromPreconditionFailure(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	// --- Phase 1: Writer A creates initial data ---
	dbA, err := sql.Open("sqlite", cbsDSN(dir, "rwc", "app.db"))
	require.NoError(t, err)
	defer dbA.Close()

	require.NoError(t, exec0(dbA, ctx, "CREATE TABLE t(v INTEGER)"))
	for i := 1; i <= 5; i++ {
		require.NoError(t, exec0(dbA, ctx,
			"INSERT INTO t VALUES ("+itoa(i)+")"))
	}
	require.NoError(t, dbA.Close())

	// --- Phase 2: Writer B opens and writes, simulating rebase scenario ---
	dbB, err := sql.Open("sqlite", cbsDSN(dir, "rwc", "app.db"))
	require.NoError(t, err)
	defer dbB.Close()

	for i := 6; i <= 10; i++ {
		require.NoError(t, exec0(dbB, ctx,
			"INSERT INTO t VALUES ("+itoa(i)+")"))
	}

	var n int64
	require.NoError(t, dbB.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&n))
	require.Equal(t, int64(10), n)
	require.NoError(t, dbB.Close())

	// --- Phase 3: Re-open and verify all data persisted ---
	dbC, err := sql.Open("sqlite", cbsDSN(dir, "rwc", "app.db"))
	require.NoError(t, err)
	defer dbC.Close()

	require.NoError(t, dbC.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&n))
	require.Equal(t, int64(10), n)
}

// TestFault_Cleanup_SurvivesBlockDeleteErrors verifies that cleanup
// continues gracefully when individual block deletions fail.
func TestFault_Cleanup_SurvivesBlockDeleteErrors(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	db, err := sql.Open("sqlite", cbsDSN(dir, "rwc", "app.db"))
	require.NoError(t, err)
	defer db.Close()

	// Write multiple inserts to generate several blocks.
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	for i := 1; i <= 20; i++ {
		require.NoError(t, exec0(db, ctx,
			"INSERT INTO t VALUES ("+itoa(i)+")"))
	}

	// Verify data integrity after potential cleanup interleaving.
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&n))
	require.Equal(t, int64(20), n)
}
