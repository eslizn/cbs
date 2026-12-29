package driver_test

import (
	"context"
	"database/sql"
	"encoding/binary"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// walFrameSize is 24 bytes of frame header + a 4096-byte page.
const walFrameSize = 24 + 4096

// walHeaderSize is the 32-byte WAL header.
const walHeaderSize = 32

// lastCommitFrameEnd returns the byte offset just past the last frame that
// carries a commit marker, or -1 when the WAL has no commit yet.
func lastCommitFrameEnd(t *testing.T, walPath string) int64 {
	t.Helper()
	data, err := os.ReadFile(walPath)
	require.NoError(t, err)
	if len(data) < walHeaderSize {
		return -1
	}
	last := int64(-1)
	for off := walHeaderSize; off+walFrameSize <= len(data); off += walFrameSize {
		commitSize := binary.BigEndian.Uint32(data[off+4 : off+8])
		if commitSize != 0 {
			last = int64(off + walFrameSize)
		}
	}
	return last
}

// TestCrash_TornWALTail: truncating the WAL at the last commit boundary
// discards a later torn commit; reopening must expose only the committed
// state.
func TestCrash_TornWALTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "crash.db")
	dsn := path + "?mode=rwc"
	ctx := context.Background()

	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1)"))
	firstEnd := lastCommitFrameEnd(t, path+"-wal")
	require.Greater(t, firstEnd, int64(0))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (2)"))
	require.NoError(t, db.Close())

	// Simulate a crash: the second commit's frames are torn away.
	require.NoError(t, os.Truncate(path+"-wal", firstEnd))

	db2, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db2.Close()
	require.Equal(t, int64(1), countRows(t, db2, "SELECT a FROM t"), "torn commit must be rolled back")
	var v int64
	require.NoError(t, db2.QueryRowContext(ctx, "SELECT a FROM t").Scan(&v))
	require.Equal(t, int64(1), v)
}

// TestCrash_GarbageWALTail: garbage appended after the last commit is
// ignored by recovery.
func TestCrash_GarbageWALTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "garbage.db")
	dsn := path + "?mode=rwc"
	ctx := context.Background()

	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (2)"))
	require.NoError(t, db.Close())

	// Append garbage bytes (and a plausible-but-wrong frame) past the end.
	f, err := os.OpenFile(path+"-wal", os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	garbage := make([]byte, walFrameSize*2+17)
	_, _ = rand.Read(garbage)
	_, err = f.Write(garbage)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	db2, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db2.Close()
	require.Equal(t, int64(2), countRows(t, db2, "SELECT a FROM t"), "garbage tail must be ignored")
}

// TestCrash_MidFrameTruncation: a partial frame at the tail is ignored.
func TestCrash_MidFrameTruncation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mid.db")
	dsn := path + "?mode=rwc"

	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, context.Background(), "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, context.Background(), "INSERT INTO t VALUES (1)"))
	firstEnd := lastCommitFrameEnd(t, path+"-wal")
	require.Greater(t, firstEnd, int64(0))
	require.NoError(t, exec0(db, context.Background(), "INSERT INTO t VALUES (2)"))
	require.NoError(t, db.Close())

	fi, err := os.Stat(path + "-wal")
	require.NoError(t, err)
	// Cut the WAL mid-frame: 24 bytes into the last frame. The commit
	// marker of the second INSERT is lost with it, so that commit must be
	// rolled back while the first INSERT survives.
	require.Greater(t, fi.Size()-24, firstEnd)
	require.NoError(t, os.Truncate(path+"-wal", fi.Size()-24))

	db2, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db2.Close()
	require.Equal(t, int64(1), countRows(t, db2, "SELECT a FROM t"), "torn commit rolled back, earlier commit survives")
}

// TestCrash_MissingWAL: with the WAL gone but the main file intact, the
// last committed state is lost (WAL durability contract) but the open and
// reads must not panic; a fresh table works.
func TestCrash_MissingWAL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nowal.db")
	dsn := path + "?mode=rwc"

	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, context.Background(), "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, context.Background(), "INSERT INTO t VALUES (1)"))
	require.NoError(t, db.Close())

	require.NoError(t, os.Remove(path+"-wal"))

	db2, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db2.Close()
	// The schema is gone with the WAL; the driver must still open cleanly
	// and accept new writes.
	require.NoError(t, exec0(db2, context.Background(), "CREATE TABLE t2(a INTEGER)"))
	require.NoError(t, exec0(db2, context.Background(), "INSERT INTO t2 VALUES (5)"))
	var v int64
	require.NoError(t, db2.QueryRowContext(context.Background(), "SELECT a FROM t2").Scan(&v))
	require.Equal(t, int64(5), v)
}

// TestCrash_CorruptMainFile: a corrupted page-1 header in the main file
// (with the WAL removed, as after a checkpoint handoff) fails the open
// cleanly instead of panicking.
func TestCrash_CorruptMainFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "corrupt.db")
	dsn := path + "?mode=rwc"

	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, context.Background(), "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, db.Close())
	require.NoError(t, os.Remove(path+"-wal"))

	// Flip the magic bytes of the main file header.
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data[0] ^= 0xFF
	require.NoError(t, os.WriteFile(path, data, 0o644))

	db2, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db2.Close()
	_, err = db2.ExecContext(context.Background(), "SELECT count(*) FROM t")
	require.Error(t, err, "corrupt main file must error, not panic")
}
