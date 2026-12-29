package membuf

import (
	"context"
	"testing"

	"github.com/eslizn/cbs/vfs"
	"github.com/stretchr/testify/require"
)

func TestMemBuf_ClosedCanceledAndGrowWithinCap(t *testing.T) {
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	f := NewRW(4)
	// Grow beyond initial cap, shrink via Truncate, then grow again within existing cap.
	_, err := f.WriteAt(ctx, []byte("hello world"), 0)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(ctx, 2))
	require.NoError(t, f.Truncate(ctx, 8))
	buf := make([]byte, 8)
	n, err := f.ReadAt(ctx, buf, 0)
	require.NoError(t, err)
	require.Equal(t, 8, n)
	require.Equal(t, []byte{'h', 'e', 0, 0, 0, 0, 0, 0}, buf)

	// Canceled context checks.
	_, err = f.WriteAt(canceled, []byte("x"), 0)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, f.Truncate(canceled, 1), context.Canceled)
	require.ErrorIs(t, f.Sync(canceled, vfs.SyncFull), context.Canceled)

	// Invalid LockLevel bounds before close.
	fBounds := NewRW(4)
	require.ErrorIs(t, fBounds.Lock(ctx, vfs.LockLevel(99)), vfs.ErrInvalidLockTrans)
	require.ErrorIs(t, fBounds.Unlock(ctx, vfs.LockLevel(99)), vfs.ErrInvalidLockTrans)

	// Closed file checks.
	require.NoError(t, f.Close())
	_, err = f.FileSize(ctx)
	require.ErrorIs(t, err, vfs.ErrFileClosed)
	_, err = f.WriteAt(ctx, []byte("x"), 0)
	require.ErrorIs(t, err, vfs.ErrFileClosed)
	require.ErrorIs(t, f.Truncate(ctx, 1), vfs.ErrFileClosed)
	require.ErrorIs(t, f.Sync(ctx, vfs.SyncFull), vfs.ErrFileClosed)
	require.ErrorIs(t, f.Lock(ctx, vfs.SharedLock), vfs.ErrFileClosed)
	require.ErrorIs(t, f.Unlock(ctx, vfs.NoLock), vfs.ErrFileClosed)
}
