package conformance_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

// TestCrossProcessLock_CBSBlocksReference verifies that CBS's OS byte-range
// locks (fcntl on SQLite's reserved byte layout) are observed by a real
// SQLite process: while CBS holds an EXCLUSIVE lock, the reference runner
// cannot write; after release it can.
func TestCrossProcessLock_CBSBlocksReference(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	require.NoError(t, reference.Build(ctx, referenceRunner))

	dbPath := filepath.Join(t.TempDir(), "locked.db")

	// A real SQLite database must exist first so the reference process can
	// open it and lock its bytes.
	seed, err := protocol.Start(ctx, referenceRunner)
	require.NoError(t, err)
	require.NoError(t, errOf(seed, ctx, protocol.Request{Op: "open", Path: dbPath, Mode: "rwc"}))
	require.NoError(t, errOf(seed, ctx, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(v INTEGER)"}))
	require.NoError(t, errOf(seed, ctx, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES(1)"}))
	require.NoError(t, errOf(seed, ctx, protocol.Request{Op: "shutdown"}))

	// CBS takes an EXCLUSIVE OS lock on the same file.
	v := osvfs.New("")
	f, err := v.Open(ctx, dbPath, vfs.OpenReadWrite)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, f.Lock(ctx, vfs.ExclusiveLock))

	// The reference SQLite process must fail to write with BUSY.
	client, err := protocol.Start(ctx, referenceRunner)
	require.NoError(t, err)
	defer client.Close()
	_, err = client.Call(ctx, protocol.Request{Op: "open", Path: dbPath, Mode: "rwc"})
	require.NoError(t, err)
	_, err = client.Call(ctx, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES(2)"})
	var remote *protocol.RemoteError
	require.True(t, errors.As(err, &remote), "reference write should fail while CBS holds the lock: %v", err)
	require.Equal(t, 5, remote.Code) // SQLITE_BUSY

	// Release; the reference write now succeeds.
	require.NoError(t, f.Unlock(ctx, vfs.NoLock))
	_, err = client.Call(ctx, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES(3)"})
	require.NoError(t, err)
	resp, err := client.Call(ctx, protocol.Request{Op: "query", SQL: "SELECT count(*) FROM t"})
	require.NoError(t, err)
	require.Len(t, resp.Rows, 1)
	require.Equal(t, "integer", resp.Rows[0][0].Type)
}

// TestCrossProcessLock_ReferenceBlocksCBS is the inverse schedule: a real
// SQLite process holds its RESERVED lock (during a write transaction) and
// CBS must be blocked from upgrading to EXCLUSIVE until SQLite commits.
func TestCrossProcessLock_ReferenceBlocksCBS(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	require.NoError(t, reference.Build(ctx, referenceRunner))

	dbPath := filepath.Join(t.TempDir(), "locked2.db")
	seed, err := protocol.Start(ctx, referenceRunner)
	require.NoError(t, err)
	require.NoError(t, errOf(seed, ctx, protocol.Request{Op: "open", Path: dbPath, Mode: "rwc"}))
	require.NoError(t, errOf(seed, ctx, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(v INTEGER)"}))
	require.NoError(t, errOf(seed, ctx, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES(1)"}))
	require.NoError(t, errOf(seed, ctx, protocol.Request{Op: "shutdown"}))

	// The reference holds a write transaction open (RESERVED lock).
	writer, err := protocol.Start(ctx, referenceRunner)
	require.NoError(t, err)
	defer writer.Close()
	_, err = writer.Call(ctx, protocol.Request{Op: "open", Path: dbPath, Mode: "rwc"})
	require.NoError(t, err)
	_, err = writer.Call(ctx, protocol.Request{Op: "exec", SQL: "BEGIN IMMEDIATE"})
	require.NoError(t, err)
	_, err = writer.Call(ctx, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES(2)"})
	require.NoError(t, err)

	// CBS cannot reach RESERVED (let alone EXCLUSIVE) while SQLite holds
	// its reserved-byte write lock.
	v := osvfs.New("")
	f, err := v.Open(ctx, dbPath, vfs.OpenReadWrite)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))
	blocked, cancelBlocked := context.WithTimeout(ctx, 150*time.Millisecond)
	err = f.Lock(blocked, vfs.ReservedLock)
	cancelBlocked()
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// CBS releases its SHARED lock so SQLite can commit (a concurrent
	// reader would otherwise block the commit's exclusive phase).
	require.NoError(t, f.Unlock(ctx, vfs.NoLock))
	_, err = writer.Call(ctx, protocol.Request{Op: "exec", SQL: "COMMIT"})
	require.NoError(t, err)
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))
	require.NoError(t, f.Lock(ctx, vfs.ReservedLock))
	require.NoError(t, f.Lock(ctx, vfs.PendingLock))
	require.NoError(t, f.Lock(ctx, vfs.ExclusiveLock))
	require.NoError(t, f.Unlock(ctx, vfs.NoLock))
}

func errOf(c *protocol.Client, ctx context.Context, req protocol.Request) error {
	_, err := c.Call(ctx, req)
	return err
}
