package cbs

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/cache"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/cloud/upload"
	"github.com/eslizn/cbs/vfs"
)

func rwFile(t *testing.T) (*File, *manifest.Manifest) {
	t.Helper()
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	enc, err := man.Encode()
	require.NoError(t, err)
	_, err = b.Put(context.Background(), manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{})
	require.NoError(t, err)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}
	f, err := Open(snap, Options{Uploader: &upload.Uploader{Backend: b}})
	require.NoError(t, err)
	return f, man
}

func TestCBSFile_OpenErrors(t *testing.T) {
	_, err := Open(nil, Options{})
	require.Error(t, err)
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: cache.New(b, cache.Config{MaxSlots: 2})}
	_, err = Open(snap, Options{})
	require.Error(t, err)
}

func TestCBSFile_LockEdgeCases(t *testing.T) {
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}
	f, _ := OpenReadOnly(snap)

	ctx := context.Background()
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))
	// Re-lock at the same level is a no-op.
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))
	// Invalid jump must fail.
	require.ErrorIs(t, f.Lock(ctx, vfs.ExclusiveLock), vfs.ErrInvalidLockTrans)
	// Unlock above the current level must fail.
	require.ErrorIs(t, f.Unlock(ctx, vfs.ReservedLock), vfs.ErrInvalidLockTrans)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, f.Lock(cancelled, vfs.ReservedLock), context.Canceled)

	require.NoError(t, f.Close())
	require.ErrorIs(t, f.Lock(ctx, vfs.SharedLock), vfs.ErrFileClosed)
	require.ErrorIs(t, f.Unlock(ctx, vfs.NoLock), vfs.ErrFileClosed)
}

func TestCBSFile_SwapSnapshotErrors(t *testing.T) {
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}
	f, _ := OpenReadOnly(snap)

	require.Error(t, f.SwapSnapshot(nil))

	// Dirty pages block the swap.
	f2, _ := rwFile(t)
	_, err := f2.WriteAt(context.Background(), []byte("x"), 0)
	require.NoError(t, err)
	require.Error(t, f2.SwapSnapshot(snap))

	// Committing clears the dirty set, then a clean swap succeeds.
	require.NoError(t, f2.Sync(context.Background(), vfs.SyncFull))
	require.NoError(t, f2.SwapSnapshot(snap))
	require.NoError(t, f2.Close())

	require.NoError(t, f.Close())
	require.ErrorIs(t, f.SwapSnapshot(snap), vfs.ErrFileClosed)
}

func TestCBSFile_WriteTruncateErrors(t *testing.T) {
	f, _ := rwFile(t)
	defer f.Close()
	ctx := context.Background()
	_, err := f.WriteAt(ctx, []byte("x"), -1)
	require.Error(t, err)
	require.Error(t, f.Truncate(ctx, -1))

	ro, _ := OpenReadOnly(&Snapshot{
		Manifest: f.snap.Manifest,
		DB:       f.snap.DB,
		Cache:    f.snap.Cache,
	})
	_, err = ro.ReadAt(ctx, []byte{0}, -1)
	require.Error(t, err)
	require.NoError(t, ro.Close())
}

func TestCBSFile_SyncNoopPaths(t *testing.T) {
	f, _ := rwFile(t)
	defer f.Close()
	ctx := context.Background()
	// Non-SyncFull flags never commit.
	require.NoError(t, f.Sync(ctx, vfs.SyncNormal))
	require.NoError(t, f.Sync(ctx, vfs.SyncDataOnly))
	// Nothing dirty + size matching the manifest: flush no-ops.
	require.NoError(t, f.Sync(ctx, vfs.SyncFull))

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, f.Sync(cancelled, vfs.SyncFull), context.Canceled)
}

func TestCBSFile_FileSizeEdges(t *testing.T) {
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	f, _ := OpenReadOnly(&Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c})
	ctx := context.Background()
	sz, err := f.FileSize(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(4096)*int64(len(man.DBs[0].BlocksOrig)), sz)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = f.FileSize(cancelled)
	require.ErrorIs(t, err, context.Canceled)

	require.NoError(t, f.Close())
	_, err = f.FileSize(ctx)
	require.ErrorIs(t, err, vfs.ErrFileClosed)
}

func TestCBSFile_DirtyRangeHelpers(t *testing.T) {
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}
	f, _ := OpenReadOnly(snap)
	defer f.Close()

	start, end, ok := f.DirtyRange(0)
	require.False(t, ok)
	require.Zero(t, start)
	require.Zero(t, end)

	s, e, ok := dirtyRangeForBlock(nil, snap, 0)
	require.False(t, ok)
	require.Zero(t, s)
	require.Zero(t, e)

	// Block beyond the original set is fully new.
	s, e, ok = dirtyRangeForBlock(make([]byte, 4096), snap, int64(len(man.DBs[0].BlocksOrig)))
	require.True(t, ok)
	require.Equal(t, int64(0), s)
	require.Equal(t, int64(4096), e)
}
