package osvfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/vfs"
)

// TestOS_ReadOnlyOps exercises the read-only fast paths: writes, truncates
// and syncs degrade to permissions errors or no-ops, and the registry falls
// back to a read-only lock fd for the shared (read) phase.
func TestOS_ReadOnlyOps(t *testing.T) {
	dir := t.TempDir()
	v := New(dir)
	path := filepath.Join(dir, "ro.bin")
	f, err := v.Open(context.Background(), path, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	_, err = f.WriteAt(context.Background(), []byte("seed"), 0)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.Chmod(path, 0o444))
	defer os.Chmod(path, 0o644) //nolint:errcheck // allow temp-dir cleanup

	ro, err := v.Open(context.Background(), path, vfs.OpenReadOnly)
	require.NoError(t, err)
	defer ro.Close()

	ctx := context.Background()
	_, err = ro.WriteAt(ctx, []byte("x"), 0)
	require.ErrorIs(t, err, os.ErrPermission)
	require.ErrorIs(t, ro.Truncate(ctx, 0), os.ErrPermission)
	require.NoError(t, ro.Sync(ctx, vfs.SyncFull))

	// A read lock on the read-only fallback fd succeeds and the downgrade
	// back to NoLock releases it cleanly.
	require.NoError(t, ro.Lock(ctx, vfs.SharedLock))
	require.NoError(t, ro.Unlock(ctx, vfs.NoLock))
}

// TestOS_LockFdClosedError drives the non-contention error path inside
// acquireLock: once the registry lock fd is closed underneath the entry, the
// next OS lock attempt fails and the owner is rolled back.
func TestOS_LockFdClosedError(t *testing.T) {
	_, f, path := newFile(t, 0)
	defer f.Close()

	ctx := context.Background()
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))

	key, err := fileKey(path)
	require.NoError(t, err)
	registryMu.Lock()
	entry, ok := registry[key]
	registryMu.Unlock()
	require.True(t, ok)
	entry.mu.Lock()
	require.NoError(t, entry.lockFd.Close())
	entry.mu.Unlock()

	err = f.Lock(ctx, vfs.ReservedLock)
	require.Error(t, err)
	require.False(t, errors.Is(err, context.DeadlineExceeded))
	require.False(t, errors.Is(err, vfs.ErrInvalidLockTrans))
}

// TestOS_CancelledContext verifies every entry point honours a cancelled
// context before touching the OS.
func TestOS_CancelledContext(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := f.ReadAt(cancelled, make([]byte, 1), 0)
	require.ErrorIs(t, err, context.Canceled)
	_, err = f.WriteAt(cancelled, make([]byte, 1), 0)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, f.Truncate(cancelled, 0), context.Canceled)
	require.ErrorIs(t, f.Sync(cancelled, vfs.SyncFull), context.Canceled)
	_, err = f.FileSize(cancelled)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, f.Lock(cancelled, vfs.SharedLock), context.Canceled)
	// Unlock must succeed even when ctx is already canceled so deferred
	// cleanup reliably releases held locks.
	require.NoError(t, f.Lock(context.Background(), vfs.SharedLock))
	require.NoError(t, f.Unlock(cancelled, vfs.NoLock))
}

// TestOS_Exists covers the VFS Exists helper for present and absent paths.
func TestOS_Exists(t *testing.T) {
	_, f, path := newFile(t, 0)
	require.NoError(t, f.Close())
	v := New("")
	ok, err := v.Exists(context.Background(), path)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = v.Exists(context.Background(), filepath.Join(path, "..", "nope.bin"))
	require.NoError(t, err)
	require.False(t, ok)
}

// TestOS_DeleteOnClose covers the OpenDeleteOnClose lifecycle: Close
// removes the underlying file.
func TestOS_DeleteOnClose(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tmp.bin")
	v := New(dir)
	f, err := v.Open(context.Background(), path, vfs.OpenReadWrite|vfs.OpenCreate|vfs.OpenDeleteOnClose)
	require.NoError(t, err)
	_, err = f.WriteAt(context.Background(), []byte("x"), 0)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

// TestOS_ReaderPoolExhaustion blocks a reader on the fd pool limit and
// verifies the context-cancellation path inside borrowReader.
func TestOS_ReaderPoolExhaustion(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()
	f.(*File).maxFD = 1

	ctx := context.Background()
	_, err := f.WriteAt(ctx, make([]byte, 4096), 0)
	require.NoError(t, err)

	// Occupy the only reader slot.
	held, gen, err := f.(*File).borrowReader(ctx)
	require.NoError(t, err)
	defer f.(*File).returnReader(held, gen)

	blocked, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = f.ReadAt(blocked, make([]byte, 16), 0)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)
}

// TestOS_UnlockFileKeyError verifies unlocked Unlock is a no-op and drives the
// releaseLock early return when an unregistered handle's path cannot be resolved.
func TestOS_UnlockFileKeyError(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()
	fc := f.(*File)
	origPath := fc.path
	fc.path = filepath.Join(t.TempDir(), "missing.bin")
	require.NoError(t, f.Unlock(context.Background(), vfs.NoLock))

	fc.lockLevel = vfs.SharedLock
	require.Error(t, f.Unlock(context.Background(), vfs.NoLock))
	fc.lockLevel = vfs.NoLock
	fc.path = origPath
}

// TestOS_LockFileKeyError drives the acquireLock early return for a path
// that cannot be stat'd.
func TestOS_LockFileKeyError(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()
	f.(*File).path = filepath.Join(t.TempDir(), "missing.bin")
	err := f.Lock(context.Background(), vfs.SharedLock)
	require.Error(t, err)
}

// TestOS_LockAfterClose verifies Lock/Unlock reject closed handles.
func TestOS_LockAfterClose(t *testing.T) {
	_, f, _ := newFile(t, 0)
	require.NoError(t, f.Close())
	ctx := context.Background()
	require.ErrorIs(t, f.Lock(ctx, vfs.SharedLock), vfs.ErrFileClosed)
	require.ErrorIs(t, f.Unlock(ctx, vfs.NoLock), vfs.ErrFileClosed)
}

// TestOS_SyncFullOnDirectoryError is a belt-and-braces check that Sync
// with SyncFull still returns nil for a writable file (parent-dir sync is
// best-effort on Windows).
func TestOS_SyncFullOnDirectoryError(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()
	_, err := f.WriteAt(context.Background(), []byte("x"), 0)
	require.NoError(t, err)
	require.NoError(t, f.Sync(context.Background(), vfs.SyncFull))
}
