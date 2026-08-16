package osvfs

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/vfs"
)

func newFile(t *testing.T, flags vfs.OpenFlags) (*VFS, vfs.File, string) {
	t.Helper()
	dir := t.TempDir()
	v := New(dir)
	path := filepath.Join(dir, "test.bin")
	if flags == 0 {
		flags = vfs.OpenReadWrite | vfs.OpenCreate
	}
	f, err := v.Open(context.Background(), path, flags)
	require.NoError(t, err)
	return v, f, path
}

func TestVFS_OpenWriteReadClose(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()

	ctx := context.Background()
	data := []byte("hello cbs")
	n, err := f.WriteAt(ctx, data, 0)
	require.NoError(t, err)
	require.Equal(t, len(data), n)

	require.NoError(t, f.Sync(ctx, vfs.SyncFull))

	size, err := f.FileSize(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(len(data)), size)

	out := make([]byte, len(data))
	n, err = f.ReadAt(ctx, out, 0)
	require.NoError(t, err)
	require.Equal(t, len(data), n)
	require.Equal(t, data, out)
}

func TestVFS_ConcurrentReadAt(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()

	ctx := context.Background()
	// Lay down 1 MiB of random-ish bytes.
	data := make([]byte, 1<<20)
	for i := range data {
		data[i] = byte(i)
	}
	_, err := f.WriteAt(ctx, data, 0)
	require.NoError(t, err)
	require.NoError(t, f.Sync(ctx, vfs.SyncFull))

	const G = 32
	const reps = 100
	var wg sync.WaitGroup
	wg.Add(G)
	errCh := make(chan error, G)
	for g := 0; g < G; g++ {
		go func(g int) {
			defer wg.Done()
			out := make([]byte, 4096)
			for i := 0; i < reps; i++ {
				off := int64((g*reps + i) % (len(data) - 4096))
				n, err := f.ReadAt(ctx, out, off)
				if err != nil {
					errCh <- err
					return
				}
				if n != 4096 {
					errCh <- errors.New("short read")
					return
				}
				for k := 0; k < 4096; k++ {
					if out[k] != byte(off)+byte(k) && out[k] != data[off+int64(k)] {
						errCh <- errors.New("data mismatch")
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
}

func TestVFS_ReadAtCancelDoesNotAffectOthers(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()

	ctx := context.Background()
	data := make([]byte, 1<<20)
	_, err := f.WriteAt(ctx, data, 0)
	require.NoError(t, err)
	require.NoError(t, f.Sync(ctx, vfs.SyncFull))

	// Spawn 8 long-running readers; cancel one of them mid-flight.
	const G = 8
	var wg sync.WaitGroup
	cancellable, cancel := context.WithCancel(ctx)

	results := make([]error, G)
	for g := 0; g < G; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			useCtx := ctx
			if g == 0 {
				useCtx = cancellable
			}
			out := make([]byte, 4096)
			for i := 0; i < 50; i++ {
				_, err := f.ReadAt(useCtx, out, int64(i*4096))
				if err != nil {
					results[g] = err
					return
				}
			}
		}(g)
	}

	time.Sleep(2 * time.Millisecond)
	cancel()
	wg.Wait()

	// Goroutine 0 might or might not have hit the cancelled ctx (depends on
	// timing); but goroutines 1..G-1 must succeed.
	for i := 1; i < G; i++ {
		require.NoError(t, results[i], "goroutine %d", i)
	}
}

func TestVFS_TruncateAndSize(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()

	ctx := context.Background()
	require.NoError(t, f.Truncate(ctx, 1024))
	size, err := f.FileSize(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1024), size)

	require.NoError(t, f.Truncate(ctx, 0))
	size, err = f.FileSize(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), size)
}

func TestVFS_OpenNotExist(t *testing.T) {
	v := New("")
	_, err := v.Open(context.Background(), "/no/such/path/should/exist", vfs.OpenReadOnly)
	require.ErrorIs(t, err, vfs.ErrNotFound)
}

func TestVFS_DeleteIdempotent(t *testing.T) {
	_, f, path := newFile(t, 0)
	require.NoError(t, f.Close())
	v := New("")
	ctx := context.Background()
	require.NoError(t, v.Delete(ctx, path))
	// second time: still nil
	require.NoError(t, v.Delete(ctx, path))
}

func TestVFS_LockTransitions(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()

	ctx := context.Background()
	// Up the chain.
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))
	require.NoError(t, f.Lock(ctx, vfs.ReservedLock))
	require.NoError(t, f.Lock(ctx, vfs.PendingLock))
	require.NoError(t, f.Lock(ctx, vfs.ExclusiveLock))

	// Re-lock at same level: no-op.
	require.NoError(t, f.Lock(ctx, vfs.ExclusiveLock))

	// Unlock down.
	require.NoError(t, f.Unlock(ctx, vfs.SharedLock))
	require.NoError(t, f.Unlock(ctx, vfs.NoLock))

	// Up again.
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))
}

func TestVFS_LockInvalidJump(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()
	ctx := context.Background()
	// SharedLock → ExclusiveLock skips RESERVED+PENDING; must fail.
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))
	err := f.Lock(ctx, vfs.ExclusiveLock)
	require.ErrorIs(t, err, vfs.ErrInvalidLockTrans)
}

func TestVFS_UnlockBeyondCurrent(t *testing.T) {
	_, f, _ := newFile(t, 0)
	defer f.Close()
	ctx := context.Background()
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))
	err := f.Unlock(ctx, vfs.ReservedLock)
	require.ErrorIs(t, err, vfs.ErrInvalidLockTrans)
}

func TestVFS_LockContentionAcrossHandles(t *testing.T) {
	v, first, path := newFile(t, 0)
	defer first.Close()
	second, err := v.Open(context.Background(), path, vfs.OpenReadWrite)
	require.NoError(t, err)
	defer second.Close()

	require.NoError(t, first.Lock(context.Background(), vfs.SharedLock))
	blocked, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err = second.Lock(blocked, vfs.ExclusiveLock)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	require.NoError(t, first.Unlock(context.Background(), vfs.NoLock))
	require.NoError(t, second.Lock(context.Background(), vfs.SharedLock))
	require.NoError(t, second.Lock(context.Background(), vfs.ReservedLock))
}

func TestVFS_FullPath(t *testing.T) {
	root := filepath.Join("/", "var", "cache", "foo")
	v := New(root)
	require.Equal(t, filepath.Join(root, "bar.db"), v.FullPath("bar.db"))
	abs := "/abs/path"
	if runtime.GOOS == "windows" {
		abs = "C:\\abs\\path"
	}
	require.Equal(t, abs, v.FullPath(abs))
}

func TestVFS_Randomness(t *testing.T) {
	v := New("")
	buf := make([]byte, 32)
	n := v.Randomness(buf)
	require.Equal(t, 32, n)
	// Extremely unlikely all-zero.
	allZero := true
	for _, b := range buf {
		if b != 0 {
			allZero = false
			break
		}
	}
	require.False(t, allZero)
}

func TestVFS_SleepCancel(t *testing.T) {
	v := New("")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := v.Sleep(ctx, time.Hour)
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(start), 100*time.Millisecond)
}

func TestFile_AfterCloseReturnsErr(t *testing.T) {
	_, f, _ := newFile(t, 0)
	require.NoError(t, f.Close())

	ctx := context.Background()
	out := make([]byte, 1)

	_, err := f.ReadAt(ctx, out, 0)
	require.ErrorIs(t, err, vfs.ErrFileClosed)

	_, err = f.WriteAt(ctx, out, 0)
	require.ErrorIs(t, err, vfs.ErrFileClosed)

	_, err = f.FileSize(ctx)
	require.ErrorIs(t, err, vfs.ErrFileClosed)
}
