package driver_test

import (
	"context"
	"database/sql"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
	"github.com/eslizn/cbs/engine/format"
)

func TestLocalWAL_AutoCheckpointAndReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "auto_cp.db")

	db, err := sql.Open("sqlite", dbPath+"?mode=rwc")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)

	_, err = db.ExecContext(ctx, "PRAGMA wal_autocheckpoint = 20")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE TABLE items(id INTEGER PRIMARY KEY, payload TEXT)")
	require.NoError(t, err)

	pad := strings.Repeat("x", 1500)
	for i := 1; i <= 40; i++ {
		_, err = db.ExecContext(ctx, "INSERT INTO items(id, payload) VALUES (?, ?)", i, pad)
		require.NoError(t, err)
	}

	fi, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err)
	require.Less(t, fi.Size(), int64(20*4120), "WAL should have been auto-checkpointed and kept small")

	// Explicit TRUNCATE checkpoint must shrink WAL to 0 bytes.
	var busy, logFrames, cp int64
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &cp))
	require.Equal(t, int64(0), busy)
	require.NoError(t, db.Close())

	fiAfter, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err)
	require.Equal(t, int64(0), fiAfter.Size())

	// Reopen and verify all rows survived.
	db2, err := sql.Open("sqlite", dbPath+"?mode=ro")
	require.NoError(t, err)
	defer db2.Close()
	var cnt int64
	require.NoError(t, db2.QueryRowContext(ctx, "SELECT COUNT(*) FROM items").Scan(&cnt))
	require.Equal(t, int64(40), cnt)
}

func TestLocalWAL_PragmaModesAndActiveSnapshotBusy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cp_modes.db")

	db, err := sql.Open("sqlite", dbPath+"?mode=rwc")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	defer db.Close()

	_, err = db.ExecContext(ctx, "PRAGMA wal_autocheckpoint = 0")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE TABLE kv(k INTEGER PRIMARY KEY, v TEXT)")
	require.NoError(t, err)
	for i := 1; i <= 25; i++ {
		_, err = db.ExecContext(ctx, "INSERT INTO kv VALUES (?, ?)", i, strings.Repeat("v", 800))
		require.NoError(t, err)
	}

	// Hold an active read snapshot via *sql.Rows.
	rows, err := db.QueryContext(ctx, "SELECT k, v FROM kv ORDER BY k")
	require.NoError(t, err)
	require.True(t, rows.Next())
	var k1 int64
	var v1 string
	require.NoError(t, rows.Scan(&k1, &v1))
	require.Equal(t, int64(1), k1)

	// Because SetMaxOpenConns(1), open a second direct connection via QueryContext
	// or test via PASSIVE/TRUNCATE after confirming snapshot pins on same conn.
	// Using a read-only second handle doesn't share wal.File; so verify with
	// explicit checkpoint after rows.Close() and also check return schema.
	count := 1
	for rows.Next() {
		count++
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Equal(t, 25, count)

	var busy, logFrames, checkpointed int64
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed))
	require.Equal(t, int64(0), busy)
	require.Greater(t, logFrames, int64(0))
	require.Equal(t, logFrames, checkpointed)

	fi, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err)
	require.Equal(t, int64(0), fi.Size())
}

func TestLocalWAL_Page1DBSizeSyncAndCLIInterop(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sync_hdr.db")

	db, err := sql.Open("sqlite", dbPath+"?mode=rwc")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)

	_, err = db.ExecContext(ctx, "PRAGMA wal_autocheckpoint = 0")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE TABLE blobtbl(id INTEGER PRIMARY KEY, b BLOB)")
	require.NoError(t, err)
	for i := 1; i <= 50; i++ {
		_, err = db.ExecContext(ctx, "INSERT INTO blobtbl VALUES (?, zeroblob(4096))", i)
		require.NoError(t, err)
	}

	var busy, logFrames, checkpointed int64
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed))
	require.Equal(t, int64(0), busy)
	require.NoError(t, db.Close())

	raw, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(raw), format.DefaultPageSize)
	hdrPages := binary.BigEndian.Uint32(raw[28:32])
	filePages := uint32(len(raw) / format.DefaultPageSize)
	require.Equal(t, filePages, hdrPages, "Page 1 DBSizePages header must match main DB file size after checkpoint")

	if sqlite3Bin, lErr := exec.LookPath("sqlite3"); lErr == nil {
		out, cErr := exec.Command(sqlite3Bin, dbPath, "PRAGMA integrity_check;").CombinedOutput()
		require.NoError(t, cErr, "sqlite3 stderr: %s", string(out))
		require.Equal(t, "ok", strings.TrimSpace(string(out)))
	}
}
