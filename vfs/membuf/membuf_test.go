package membuf

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/vfs"
)

func TestMembuf_ReadAt_Basic(t *testing.T) {
	f := New([]byte("hello world"))
	defer f.Close()

	out := make([]byte, 5)
	n, err := f.ReadAt(context.Background(), out, 0)
	require.NoError(t, err)
	require.Equal(t, 5, n)
	require.Equal(t, "hello", string(out))

	n, err = f.ReadAt(context.Background(), out, 6)
	require.NoError(t, err)
	require.Equal(t, 5, n)
	require.Equal(t, "world", string(out))
}

func TestMembuf_ReadAt_PastEOF(t *testing.T) {
	f := New([]byte("abc"))
	out := make([]byte, 4)
	n, err := f.ReadAt(context.Background(), out, 1)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, "bc", string(out[:2]))

	n, err = f.ReadAt(context.Background(), out, 3)
	require.NoError(t, err)
	require.Equal(t, 0, n)
}

func TestMembuf_ReadAt_NegativeOffset(t *testing.T) {
	f := New([]byte("abc"))
	_, err := f.ReadAt(context.Background(), make([]byte, 1), -1)
	require.Error(t, err)
}

func TestMembuf_FileSize(t *testing.T) {
	f := New(make([]byte, 1234))
	size, err := f.FileSize(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(1234), size)
}

func TestMembuf_WriteRejected(t *testing.T) {
	f := New([]byte("ro"))
	_, err := f.WriteAt(context.Background(), []byte("x"), 0)
	require.ErrorIs(t, err, ErrReadOnly)
	require.ErrorIs(t, f.Truncate(context.Background(), 0), ErrReadOnly)
	require.NoError(t, f.Sync(context.Background(), vfs.SyncFull))
}

func TestMembuf_Closed(t *testing.T) {
	f := New([]byte("x"))
	require.NoError(t, f.Close())
	_, err := f.ReadAt(context.Background(), make([]byte, 1), 0)
	require.ErrorIs(t, err, vfs.ErrFileClosed)
}

func TestMembuf_LockStateMachine(t *testing.T) {
	f := New([]byte("x"))
	defer f.Close()
	ctx := context.Background()
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))
	require.NoError(t, f.Lock(ctx, vfs.ReservedLock))
	require.NoError(t, f.Lock(ctx, vfs.PendingLock))
	require.NoError(t, f.Lock(ctx, vfs.ExclusiveLock))
	require.NoError(t, f.Unlock(ctx, vfs.SharedLock))
	require.ErrorIs(t, f.Lock(ctx, vfs.ExclusiveLock), vfs.ErrInvalidLockTrans)
}

func TestMembuf_ConcurrentReads(t *testing.T) {
	buf := make([]byte, 8192)
	for i := range buf {
		buf[i] = byte(i)
	}
	f := New(buf)
	defer f.Close()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(start int64) {
			defer wg.Done()
			out := make([]byte, 256)
			n, err := f.ReadAt(context.Background(), out, start)
			require.NoError(t, err)
			require.Equal(t, 256, n)
			for k := 0; k < 256; k++ {
				require.Equal(t, byte((int(start)+k)&0xff), out[k])
			}
		}(int64(i * 256))
	}
	wg.Wait()
}

func TestMembufRW_WriteAt_Basic(t *testing.T) {
	f := NewRW(0)
	defer f.Close()
	ctx := context.Background()

	n, err := f.WriteAt(ctx, []byte("hello"), 0)
	require.NoError(t, err)
	require.Equal(t, 5, n)

	out := make([]byte, 5)
	n, err = f.ReadAt(ctx, out, 0)
	require.NoError(t, err)
	require.Equal(t, 5, n)
	require.Equal(t, "hello", string(out))
}

func TestMembufRW_WriteAt_Extends(t *testing.T) {
	f := NewRW(0)
	defer f.Close()
	ctx := context.Background()

	// Write beyond current size — should auto-grow.
	_, err := f.WriteAt(ctx, []byte("x"), 4096)
	require.NoError(t, err)

	sz, err := f.FileSize(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, sz, int64(4097))

	out := make([]byte, 1)
	n, err := f.ReadAt(ctx, out, 4096)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, "x", string(out))
}

func TestMembufRW_Truncate_Shrink(t *testing.T) {
	f := NewRW(100)
	defer f.Close()
	ctx := context.Background()

	require.NoError(t, f.Truncate(ctx, 50))
	sz, err := f.FileSize(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(50), sz)
}

func TestMembufRW_Truncate_Extend(t *testing.T) {
	f := NewRW(10)
	defer f.Close()
	ctx := context.Background()

	require.NoError(t, f.Truncate(ctx, 100))
	sz, err := f.FileSize(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(100), sz)
}

func TestMembufRW_WriteAt_NegativeOffset(t *testing.T) {
	f := NewRW(0)
	defer f.Close()
	_, err := f.WriteAt(context.Background(), []byte("x"), -1)
	require.Error(t, err)
}

func TestMembufCtxCancel(t *testing.T) {
	f := New([]byte("x"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := f.ReadAt(ctx, make([]byte, 1), 0)
	require.ErrorIs(t, err, context.Canceled)
}
