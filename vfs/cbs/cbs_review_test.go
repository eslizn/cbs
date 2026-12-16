package cbs

import (
	"context"
	"testing"

	"github.com/eslizn/cbs/cloud/cache"
	"github.com/eslizn/cbs/cloud/upload"
	"github.com/eslizn/cbs/vfs"
	"github.com/stretchr/testify/require"
)

type lifecycleProvider struct {
	cache.Provider
	beginCalls int
	endCalls   int
}

func (l *lifecycleProvider) BeginRead(context.Context) error {
	l.beginCalls++
	return nil
}

func (l *lifecycleProvider) EndRead(context.Context) error {
	l.endCalls++
	return nil
}

func TestCBSFile_ReviewEdges(t *testing.T) {
	ctx := context.Background()
	b, m, _ := buildContainer(t, "single-int.db", 4096, 24)
	baseCache := cache.New(b, cache.Config{MaxSlots: 16})
	lp := &lifecycleProvider{Provider: baseCache}
	snap := &Snapshot{Manifest: m, DB: &m.DBs[0], Cache: lp}

	f, err := Open(snap, Options{Uploader: &upload.Uploader{Backend: b}})
	require.NoError(t, err)

	// Zero-length ReadAt and WriteAt.
	n, err := f.ReadAt(ctx, nil, 0)
	require.NoError(t, err)
	require.Equal(t, 0, n)
	n, err = f.WriteAt(ctx, nil, 0)
	require.NoError(t, err)
	require.Equal(t, 0, n)

	// Dirty block 0, check DirtyRange, then truncate mid-block to zero tail.
	_, err = f.WriteAt(ctx, []byte("ABCDEF"), 0)
	require.NoError(t, err)
	start, end, ok := f.DirtyRange(0)
	require.True(t, ok)
	require.Equal(t, int64(0), start)
	require.Equal(t, int64(4096), end)

	require.NoError(t, f.Truncate(ctx, 3))
	buf := make([]byte, 6)
	// Grow past manifest blocks and read sparse grown block + truncated tail.
	growSize := int64(len(m.DBs[0].BlocksOrig)+2) * 4096
	require.NoError(t, f.Truncate(ctx, growSize))
	n, err = f.ReadAt(ctx, buf, 0)
	require.NoError(t, err)
	require.Equal(t, 6, n)
	require.Equal(t, []byte{'A', 'B', 'C', 0, 0, 0}, buf)

	sparse := make([]byte, 16)
	for i := range sparse {
		sparse[i] = 0xFF
	}
	n, err = f.ReadAt(ctx, sparse, int64(len(m.DBs[0].BlocksOrig))*4096)
	require.NoError(t, err)
	require.Equal(t, 16, n)
	require.Equal(t, make([]byte, 16), sparse)

	// Hold SharedLock and Close() -> must call lifecycle.EndRead.
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))
	require.Equal(t, 1, lp.beginCalls)
	require.NoError(t, f.Close())
	require.Equal(t, 1, lp.endCalls)

	// Operations on closed file return ErrFileClosed.
	_, err = f.WriteAt(ctx, []byte("x"), 0)
	require.ErrorIs(t, err, vfs.ErrFileClosed)
	require.ErrorIs(t, f.Truncate(ctx, 1), vfs.ErrFileClosed)
	require.ErrorIs(t, f.Sync(ctx, vfs.SyncFull), vfs.ErrFileClosed)
	require.ErrorIs(t, f.flush(ctx), vfs.ErrFileClosed)
}
