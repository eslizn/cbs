package driver

import (
	"context"
	"database/sql/driver"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalWAL_ActiveSnapshotReturnsBusy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "busy_snap.db")

	c, err := OpenLocalFile(ctx, dbPath, "rwc")
	require.NoError(t, err)
	defer c.Close()

	_, err = c.ExecContext(ctx, "PRAGMA wal_autocheckpoint = 0", nil)
	require.NoError(t, err)
	_, err = c.ExecContext(ctx, "CREATE TABLE items(id INTEGER PRIMARY KEY, payload TEXT)", nil)
	require.NoError(t, err)
	_, err = c.ExecContext(ctx, "INSERT INTO items(id, payload) VALUES (1, zeroblob(2000))", nil)
	require.NoError(t, err)
	_, err = c.ExecContext(ctx, "INSERT INTO items(id, payload) VALUES (2, zeroblob(2000))", nil)
	require.NoError(t, err)

	require.NotNil(t, c.wal)
	require.Greater(t, c.wal.MxFrame(), uint32(0))

	snap, err := c.wal.Snapshot(ctx)
	require.NoError(t, err)
	defer func() {
		if snap != nil {
			_ = snap.Close()
		}
	}()
	require.Equal(t, 1, c.wal.ActiveSnapshots())

	c.mu.Lock()
	busy, logFrames, cp, err := c.checkpointLocalWAL(ctx, checkpointTruncate)
	c.mu.Unlock()
	require.NoError(t, err)
	require.Equal(t, int64(1), busy)
	require.Greater(t, logFrames, int64(0))
	require.Equal(t, int64(0), cp)

	// Snapshot must remain readable while pinning the WAL.
	require.Equal(t, 1, c.wal.ActiveSnapshots())
	page1, ok, err := snap.Read(ctx, 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, page1, int(c.hdr.PageSize))

	require.NoError(t, snap.Close())
	snap = nil

	c.mu.Lock()
	busy, logFrames, cp, err = c.checkpointLocalWAL(ctx, checkpointTruncate)
	c.mu.Unlock()
	require.NoError(t, err)
	require.Equal(t, int64(0), busy)
	require.Greater(t, logFrames, int64(0))
	require.Equal(t, logFrames, cp)

	fi, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err)
	require.Equal(t, int64(0), fi.Size())
}

func TestLocalWAL_OpenAutoCheckpointsLargeExistingWAL(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "open_auto_cp.db")

	c, err := OpenLocalFile(ctx, dbPath, "rwc")
	require.NoError(t, err)

	_, err = c.ExecContext(ctx, "PRAGMA wal_autocheckpoint = 0", nil)
	require.NoError(t, err)
	_, err = c.ExecContext(ctx, "CREATE TABLE big(id INTEGER PRIMARY KEY, b BLOB)", nil)
	require.NoError(t, err)

	const totalRows = 1100
	for txIdx := 0; txIdx < 11; txIdx++ {
		tx, txErr := c.Begin()
		require.NoError(t, txErr)
		for i := 1; i <= 100; i++ {
			id := txIdx*100 + i
			_, execErr := c.ExecContext(ctx, fmt.Sprintf("INSERT INTO big(id, b) VALUES (%d, zeroblob(3500))", id), nil)
			require.NoError(t, execErr)
		}
		require.NoError(t, tx.Commit())
	}
	require.NoError(t, c.Close())

	// With wal_autocheckpoint = 0, Close() leaves the large -wal intact.
	fiBefore, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err)
	require.Greater(t, fiBefore.Size(), int64(1000*4120))

	// Reopen with default wal_autocheckpoint = 1000: OpenLocalFile must auto-checkpoint & truncate.
	c2, err := OpenLocalFile(ctx, dbPath, "rw")
	require.NoError(t, err)
	defer c2.Close()

	fiAfter, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err)
	require.Equal(t, int64(0), fiAfter.Size())

	rows, err := c2.QueryContext(ctx, "SELECT COUNT(*) FROM big", nil)
	require.NoError(t, err)
	defer rows.Close()
	dest := make([]driver.Value, 1)
	require.NoError(t, rows.Next(dest))
	require.Equal(t, int64(totalRows), dest[0])
}
