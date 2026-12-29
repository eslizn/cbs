package wal

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/eslizn/cbs/vfs"
	"github.com/eslizn/cbs/vfs/membuf"
	"github.com/stretchr/testify/require"
)

func TestWAL_RefreshTruncatedAndSaltReset(t *testing.T) {
	ctx := context.Background()
	walFile := membuf.NewRW(0)

	w, err := Open(ctx, walFile, 4096)
	require.NoError(t, err)

	p1 := make([]byte, 4096)
	p1[0] = 0x42
	_, err = w.AppendFrame(ctx, 1, p1, 1)
	require.NoError(t, err)
	_, err = w.Commit(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(1), w.CommittedSize())

	// Simulate external WAL truncation to 0 bytes -> refresh resets all state.
	require.NoError(t, walFile.Truncate(ctx, 0))
	_, ok, err := w.Read(ctx, 1)
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, uint32(0), w.CommittedSize())
	require.Equal(t, uint32(0), w.MxFrame())

	// Reset WAL, append + commit again, then rewrite WAL header with a fresh salt (simulating
	// external checkpoint/reset by another writer) -> refresh clears committedSize.
	require.NoError(t, w.Reset(ctx))
	_, err = w.AppendFrame(ctx, 1, p1, 1)
	require.NoError(t, err)
	_, err = w.Commit(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(1), w.CommittedSize())

	var hdr [HeaderSize]byte
	_, err = walFile.ReadAt(ctx, hdr[:], 0)
	require.NoError(t, err)
	salt1 := binary.BigEndian.Uint32(hdr[16:20]) + 1
	binary.BigEndian.PutUint32(hdr[16:20], salt1)
	var cksum Checksum
	cksum.Update(hdr[0:24], byteOrderForMagic(binary.BigEndian.Uint32(hdr[0:4])))
	binary.BigEndian.PutUint32(hdr[24:28], cksum.S1)
	binary.BigEndian.PutUint32(hdr[28:32], cksum.S2)
	_, err = walFile.WriteAt(ctx, hdr[:], 0)
	require.NoError(t, err)

	_, ok, err = w.Read(ctx, 1)
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, uint32(0), w.CommittedSize())
}

func TestWAL_CommitFrames(t *testing.T) {
	ctx := context.Background()
	w, _ := openTmpWAL(t)
	defer w.Close()

	// Empty frame slice is a no-op.
	mx, err := w.CommitFrames(ctx, nil, 1)
	require.NoError(t, err)
	require.Equal(t, uint32(0), mx)

	p1 := make([]byte, testPageSize)
	p1[0] = 0x11
	p2 := make([]byte, testPageSize)
	p2[0] = 0x22

	// commitSize == 0 rejects commit.
	_, err = w.CommitFrames(ctx, []Frame{{PageNo: 1, Content: p1}}, 0)
	require.ErrorIs(t, err, ErrMissingCommit)

	// Content length mismatch returns an error.
	_, err = w.CommitFrames(ctx, []Frame{{PageNo: 1, Content: []byte{1, 2, 3}}}, 1)
	require.Error(t, err)

	// Pending frame from AppendFrame is promoted alongside CommitFrames.
	_, err = w.AppendFrame(ctx, 1, p1, 0)
	require.NoError(t, err)
	mx, err = w.CommitFrames(ctx, []Frame{{PageNo: 2, Content: p2}}, 2)
	require.NoError(t, err)
	require.Equal(t, uint32(2), mx)
	got1, ok, err := w.Read(ctx, 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, byte(0x11), got1[0])
	got2, ok, err := w.Read(ctx, 2)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, byte(0x22), got2[0])

	// Closed WAL rejects CommitFrames.
	require.NoError(t, w.Close())
	_, err = w.CommitFrames(ctx, []Frame{{PageNo: 1, Content: p1}}, 1)
	require.ErrorIs(t, err, ErrFileClosed)
}

type failRefreshWALFile struct {
	vfs.File
	failSize bool
}

func (f *failRefreshWALFile) FileSize(ctx context.Context) (int64, error) {
	if f.failSize {
		return 0, errors.New("injected wal filesize error")
	}
	return f.File.FileSize(ctx)
}

func TestWAL_Batch1Regressions(t *testing.T) {
	ctx := context.Background()
	raw := membuf.NewRW(0)
	fw := &failRefreshWALFile{File: raw}
	w, err := Open(ctx, fw, 4096)
	require.NoError(t, err)
	defer w.Close()

	p1 := make([]byte, 4096)
	p1[0] = 0x55

	// 1. AppendFrame with commitSize > 0 must NOT prematurely promote on Read before Commit,
	// and Rollback must truncate the WAL file back to mxFrame.
	_, err = w.AppendFrame(ctx, 1, p1, 1)
	require.NoError(t, err)
	_, ok, err := w.Read(ctx, 1)
	require.NoError(t, err)
	require.False(t, ok)
	w.Rollback()
	sz, err := raw.FileSize(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(HeaderSize), sz)

	// 2. AppendFrame and CommitFramesExpected propagate refreshLocked errors when no pending frames exist.
	fw.failSize = true
	_, err = w.AppendFrame(ctx, 1, p1, 1)
	require.Error(t, err)
	_, err = w.CommitFramesExpected(ctx, []Frame{{PageNo: 1, Content: p1}}, 1, nil)
	require.Error(t, err)
	fw.failSize = false

	// 3. CommitFramesExpected rejects stale StateStamp with vfs.ErrBusySnapshot.
	stamp0, err := w.StateStamp(ctx)
	require.NoError(t, err)
	_, err = w.CommitFramesExpected(ctx, []Frame{{PageNo: 1, Content: p1}}, 1, &stamp0)
	require.NoError(t, err)
	_, err = w.CommitFramesExpected(ctx, []Frame{{PageNo: 1, Content: p1}}, 1, &stamp0)
	require.ErrorIs(t, err, vfs.ErrBusySnapshot)

	// 4. Read / Snapshot.Read detect frame header salt or pageNo mismatch after scan.
	snap, err := w.Snapshot(ctx)
	require.NoError(t, err)
	defer snap.Close()
	corruptHdr := make([]byte, 4)
	binary.BigEndian.PutUint32(corruptHdr, 99) // wrong PageNo on frame 0
	_, err = raw.WriteAt(ctx, corruptHdr, HeaderSize)
	require.NoError(t, err)
	_, _, err = snap.Read(ctx, 1)
	require.ErrorIs(t, err, ErrSaltMismatch)
	_, _, err = w.Read(ctx, 1)
	require.ErrorIs(t, err, ErrSaltMismatch)
}
