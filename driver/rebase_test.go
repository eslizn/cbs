package driver_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
	"github.com/eslizn/cbs/cloud/manifest"
)

// TestRebase_TwoConns_DisjointDBs_AllSucceed: two database/sql.DB
// instances pointing at the same fs container, each writing to its own
// db. Both commits must land; OCC retries auto-rebase.
//
// SetMaxOpenConns(1) gives each sql.DB exactly one Conn so the in-memory
// CBS snapshot stays consistent across statements.
func TestRebase_TwoConns_DisjointDBs_AllSucceed(t *testing.T) {
	dir := t.TempDir()
	dsnA := cbsDSN(dir, "rwc", "a.db")
	dsnB := cbsDSN(dir, "rwc", "b.db")

	dbA, err := sql.Open("sqlite", dsnA)
	require.NoError(t, err)
	dbA.SetMaxOpenConns(1)
	defer dbA.Close()
	dbB, err := sql.Open("sqlite", dsnB)
	require.NoError(t, err)
	dbB.SetMaxOpenConns(1)
	defer dbB.Close()

	ctx := context.Background()
	require.NoError(t, exec0(dbA, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(dbB, ctx, "CREATE TABLE t(a INTEGER)"))

	// Sanity check: manifest must hold 2 distinct dbIds with our names.
	manBytes, err := os.ReadFile(filepath.Join(dir, "manifest.bcv"))
	require.NoError(t, err)
	man, err := manifest.Decode(manBytes)
	require.NoError(t, err)
	require.Len(t, man.DBs, 2)

	var wg sync.WaitGroup
	const N = 10
	for i := 0; i < N; i++ {
		wg.Add(2)
		i := i
		go func() {
			defer wg.Done()
			_, err := dbA.ExecContext(ctx, "INSERT INTO t VALUES (?)", int64(i))
			require.NoError(t, err)
		}()
		go func() {
			defer wg.Done()
			_, err := dbB.ExecContext(ctx, "INSERT INTO t VALUES (?)", int64(100+i))
			require.NoError(t, err)
		}()
	}
	wg.Wait()

	require.Equal(t, int64(N), countRows(t, dbA, "SELECT a FROM t"))
	require.Equal(t, int64(N), countRows(t, dbB, "SELECT a FROM t"))
}

// (Same-db cross-conn writes are NOT a M3.1 invariant: each Conn caches
// its own snapshot + block cache, and there is no inter-conn invalidation
// yet. M3.2 adds that. Tests for that scenario live in rebase_test.go
// once the invalidation lands.)

// TestRebase_RO_Reader_PicksUpRemoteWrites: a long-lived read-only Conn
// must observe writes another (rw) Conn committed after the reader
// opened, thanks to reload-on-stmt-prepare.
func TestRebase_RO_Reader_PicksUpRemoteWrites(t *testing.T) {
	dir := t.TempDir()
	dsnRW := cbsDSN(dir, "rwc", "app.db")
	dsnRO := cbsDSN(dir, "ro", "app.db")

	wdb, err := sql.Open("sqlite", dsnRW)
	require.NoError(t, err)
	wdb.SetMaxOpenConns(1)
	defer wdb.Close()
	ctx := context.Background()
	require.NoError(t, exec0(wdb, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(wdb, ctx, "INSERT INTO t VALUES (1)"))

	rdb, err := sql.Open("sqlite", dsnRO)
	require.NoError(t, err)
	rdb.SetMaxOpenConns(1)
	defer rdb.Close()
	require.Equal(t, int64(1), countRows(t, rdb, "SELECT a FROM t"))

	// Writer keeps committing while the reader stays open. Each new
	// Query must see the latest count.
	for i := 2; i <= 5; i++ {
		_, err := wdb.ExecContext(ctx, "INSERT INTO t VALUES (?)", int64(i))
		require.NoError(t, err)
		require.Equal(t, int64(i), countRows(t, rdb, "SELECT a FROM t"),
			"reader must see %d rows after writer's INSERT %d", i, i)
	}
}
