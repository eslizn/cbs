package wal

import (
	"context"
	"encoding/binary"
	"testing"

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
