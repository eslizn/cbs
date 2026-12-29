//go:build !windows

package osvfs

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/vfs"
	"github.com/stretchr/testify/require"
)

func TestOSFile_ReviewEdges(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "test.db")
	require.NoError(t, os.WriteFile(p, []byte("0123456789"), 0o644))

	// 1. Unlock on never-locked existing file hits registry lookup returning nil.
	v := New("")
	f, err := v.Open(ctx, p, vfs.OpenReadWrite)
	require.NoError(t, err)
	of := f.(*File)
	of.maxFD = 1
	require.NoError(t, of.Unlock(ctx, vfs.NoLock))
	require.NoError(t, releaseLock(of, vfs.NoLock))

	// 2. Borrow reader when pool exhausted hits select ctx.Done().
	fd, gen, err := of.borrowReader(ctx)
	require.NoError(t, err)
	shortCtx, cancel := context.WithTimeout(ctx, 200*time.Microsecond)
	defer cancel()
	_, _, err = of.borrowReader(shortCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	of.returnReader(fd, gen)

	// 3. Reopen replaces writer fd and drains idle reader pool.
	require.NoError(t, of.Reopen())

	// 4. Nil writeFd -> Replaced() returns false, and canceled ctx fails borrowReader.
	require.False(t, (&File{}).Replaced())
	canceled, cancelNow := context.WithCancel(ctx)
	cancelNow()
	_, _, err = of.borrowReader(canceled)
	require.ErrorIs(t, err, context.Canceled)

	// 5. Unlinked path causes borrowReader os.OpenFile error; closed causes ErrFileClosed.
	p2 := filepath.Join(t.TempDir(), "gone.db")
	require.NoError(t, os.WriteFile(p2, []byte("abc"), 0o644))
	f2Raw, err := v.Open(ctx, p2, vfs.OpenReadWrite)
	require.NoError(t, err)
	f2 := f2Raw.(*File)
	require.NoError(t, os.Remove(p2))
	_, _, err = f2.borrowReader(ctx)
	require.Error(t, err)
	require.NoError(t, f2.Close())
	_, _, err = f2.borrowReader(ctx)
	require.ErrorIs(t, err, vfs.ErrFileClosed)

	// Invalid LockLevel bounds in Lock and Unlock.
	require.ErrorIs(t, of.Lock(ctx, vfs.LockLevel(99)), vfs.ErrInvalidLockTrans)
	require.ErrorIs(t, of.Unlock(ctx, vfs.LockLevel(99)), vfs.ErrInvalidLockTrans)

	// applyOSLocks SharedLock -> ExclusiveLock when osWriteLock fails on a read-only fd restores osReadLock.
	pRO := filepath.Join(t.TempDir(), "ro.db")
	require.NoError(t, os.WriteFile(pRO, []byte("ro"), 0o644))
	roFd, err := os.Open(pRO)
	require.NoError(t, err)
	defer roFd.Close()
	require.NoError(t, applyOSLocks(roFd, vfs.NoLock, vfs.SharedLock))
	require.Error(t, applyOSLocks(roFd, vfs.SharedLock, vfs.ExclusiveLock))
	require.NoError(t, applyOSLocks(roFd, vfs.SharedLock, vfs.NoLock))

	require.NoError(t, of.writeFd.Close())
	require.False(t, of.Replaced())
	_ = of.Close()
}
