//go:build linux

package osvfs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestLinuxOFDLockSurvivesSiblingFDCloseAndFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ofd.db")
	f1, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	require.NoError(t, err)
	defer f1.Close()

	f2, err := os.OpenFile(path, os.O_RDWR, 0o600)
	require.NoError(t, err)
	defer f2.Close()

	// Acquire OFD write lock on f1.
	require.NoError(t, osWriteLock(f1, pendingByte, 1))

	// Open and close a third fd to the same inode in the same process:
	// with POSIX F_SETLK this would silently release f1's lock; with
	// F_OFD_SETLK f1 keeps the lock and f2 still sees errWouldBlock.
	f3, err := os.OpenFile(path, os.O_RDWR, 0o600)
	require.NoError(t, err)
	require.NoError(t, f3.Close())

	require.ErrorIs(t, osWriteLock(f2, pendingByte, 1), errWouldBlock)
	require.NoError(t, osUnlockRange(f1, pendingByte, 1))
	require.NoError(t, osReadLock(f2, sharedFirst, sharedSize))
	require.NoError(t, osUnlockRange(f2, sharedFirst, sharedSize))

	// Test EINVAL fallback from F_OFD_SETLK -> F_SETLK and non-EAGAIN error propagation.
	orig := fcntlFlockFn
	defer func() { fcntlFlockFn = orig }()
	var cmds []int
	fcntlFlockFn = func(fd uintptr, cmd int, lk *unix.Flock_t) error {
		cmds = append(cmds, cmd)
		if cmd == unix.F_OFD_SETLK {
			return syscall.EINVAL
		}
		return nil
	}
	require.NoError(t, osWriteLock(f1, pendingByte, 1))
	require.Equal(t, []int{unix.F_OFD_SETLK, unix.F_SETLK}, cmds)

	fcntlFlockFn = func(fd uintptr, cmd int, lk *unix.Flock_t) error {
		return syscall.EBADF
	}
	require.ErrorIs(t, osWriteLock(f1, pendingByte, 1), syscall.EBADF)
}
