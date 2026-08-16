package osvfs

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/vfs"
)

// TestVFS_HelperProcess is the child-mode entry point: it opens the file
// named by TEST_LOCK_HELPER_PATH, acquires an EXCLUSIVE lock, and holds it
// until stdin closes.
func TestVFS_HelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	path := os.Getenv("TEST_LOCK_HELPER_PATH")
	v := New("")
	f, err := v.Open(context.Background(), path, vfs.OpenReadWrite)
	if err != nil {
		os.Exit(2)
	}
	defer f.Close()
	if err := f.Lock(context.Background(), vfs.ExclusiveLock); err != nil {
		os.Exit(3)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// TestVFS_LockContentionAcrossProcesses verifies that a lock held by one
// process blocks acquisition in another process, and that releasing it
// unblocks the waiter.
func TestVFS_LockContentionAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "locked.db")
	// The file must exist before either side opens it.
	require.NoError(t, os.WriteFile(path, nil, 0o644))

	helper := exec.Command(os.Args[0], "-test.run=TestVFS_HelperProcess")
	helper.Env = append(os.Environ(),
		"GO_WANT_HELPER_PROCESS=1",
		"TEST_LOCK_HELPER_PATH="+path,
	)
	stdin, err := helper.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, helper.Start())
	defer func() {
		_ = stdin.Close()
		_ = helper.Wait()
	}()

	// Wait until the helper has taken the EXCLUSIVE lock: poll until our
	// own acquisition attempt blocks (a bounded probe).
	v := New("")
	deadline := time.Now().Add(5 * time.Second)
	locked := false
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		f, err := v.Open(ctx, path, vfs.OpenReadWrite)
		require.NoError(t, err)
		err = f.Lock(ctx, vfs.SharedLock)
		cancel()
		if err != nil {
			// Contended: the helper holds EXCLUSIVE.
			locked = true
			_ = f.Close()
			break
		}
		_ = f.Unlock(context.Background(), vfs.NoLock)
		_ = f.Close()
		time.Sleep(10 * time.Millisecond)
	}
	require.True(t, locked, "helper process never acquired the lock")

	// A real acquisition attempt must block while the helper holds the lock.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	probe, err := v.Open(ctx, path, vfs.OpenReadWrite)
	require.NoError(t, err)
	defer probe.Close()
	err = probe.Lock(ctx, vfs.SharedLock)
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, probe.Unlock(context.Background(), vfs.NoLock))

	// Release the helper; the same acquisition now succeeds.
	require.NoError(t, stdin.Close())
	require.NoError(t, helper.Wait())
	require.NoError(t, probe.Lock(context.Background(), vfs.SharedLock))
	require.NoError(t, probe.Unlock(context.Background(), vfs.NoLock))
}
