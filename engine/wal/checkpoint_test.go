package wal

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

func TestFile_ChunkedRecoveryMultiChunk(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "chunked.wal")
	v := osvfs.New("")

	f, err := v.Open(ctx, path, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	w, err := Open(ctx, f, testPageSize)
	require.NoError(t, err)

	const totalFrames = 640 // spans 3 chunks of 256 frames
	want := make(map[uint32][]byte)
	for i := uint32(1); i <= totalFrames; i++ {
		pg := (i % 50) + 1
		content := make([]byte, testPageSize)
		for b := range content {
			content[b] = byte((i + uint32(b)) & 0xff)
		}
		var commitSize uint32
		if i%4 == 0 || i == totalFrames {
			commitSize = 51
		}
		_, err := w.AppendFrame(ctx, pg, content, commitSize)
		require.NoError(t, err)
		if commitSize != 0 {
			_, err = w.Commit(ctx)
			require.NoError(t, err)
		}
		want[pg] = content
	}
	require.Equal(t, uint32(totalFrames), w.MxFrame())
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())

	// Reopen with a cancellable context (exercises osvfs watcher path) and verify chunked recovery.
	rCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f2, err := v.Open(rCtx, path, vfs.OpenReadWrite)
	require.NoError(t, err)
	defer f2.Close()
	w2, err := Open(rCtx, f2, testPageSize)
	require.NoError(t, err)
	defer w2.Close()

	require.Equal(t, uint32(totalFrames), w2.MxFrame())
	for pg, expected := range want {
		got, ok, err := w2.Read(rCtx, pg)
		require.NoError(t, err)
		require.True(t, ok, "page %d missing after chunked recovery", pg)
		require.Equal(t, expected, got, "page %d content mismatch", pg)
	}
}

func TestFile_ResetWithTruncateAndReuse(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "reset_trunc.wal")
	v := osvfs.New("")

	f, err := v.Open(ctx, path, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	defer f.Close()
	w, err := Open(ctx, f, testPageSize)
	require.NoError(t, err)
	defer w.Close()

	p1 := make([]byte, testPageSize)
	p1[0] = 0xAA
	_, err = w.CommitFramesExpected(ctx, []Frame{{PageNo: 1, Content: p1}}, 1, nil)
	require.NoError(t, err)
	require.Equal(t, uint32(1), w.MxFrame())

	require.NoError(t, w.ResetWithTruncate(ctx, true))
	require.Equal(t, uint32(0), w.MxFrame())
	require.Equal(t, uint32(1), w.Header().CheckpointSeq)
	sz, err := f.FileSize(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), sz)

	// Subsequent commit must re-initialize the WAL header cleanly.
	p2 := make([]byte, testPageSize)
	p2[0] = 0xBB
	_, err = w.CommitFramesExpected(ctx, []Frame{{PageNo: 2, Content: p2}}, 2, nil)
	require.NoError(t, err)
	require.Equal(t, uint32(1), w.MxFrame())
	require.Equal(t, uint32(1), w.Header().CheckpointSeq)

	// Reopen and confirm recovery sees the new frame.
	f2, err := v.Open(ctx, path, vfs.OpenReadOnly)
	require.NoError(t, err)
	defer f2.Close()
	w2, err := Open(ctx, f2, testPageSize)
	require.NoError(t, err)
	defer w2.Close()
	require.Equal(t, uint32(1), w2.MxFrame())
	got, ok, err := w2.Read(ctx, 2)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, byte(0xBB), got[0])
}
