package wal

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/eslizn/cbs/internal/benchshared"
	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

const testPageSize = 4096

func openTmpWAL(t testing.TB) (*File, vfs.File) {
	t.Helper()
	dir := t.TempDir()
	v := osvfs.New(dir)
	path := filepath.Join(dir, "test-wal")
	f, err := v.Open(context.Background(), path, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	w, err := Open(context.Background(), f, testPageSize)
	t.Cleanup(func() { _ = f.Close() })
	require.NoError(t, err)
	return w, f
}

func TestFile_Open_FreshInit(t *testing.T) {
	w, _ := openTmpWAL(t)
	defer w.Close()

	require.Equal(t, uint32(0), w.MxFrame())
	h := w.Header()
	require.Equal(t, MagicLE, h.Magic)
	require.Equal(t, FormatVersion, h.FormatVersion)
	require.Equal(t, uint32(testPageSize), h.PageSize)
	// Salts must be non-zero (extremely unlikely otherwise).
	require.NotEqual(t, uint32(0), h.Salt1|h.Salt2)
}

func TestFile_AppendCommit_RoundTrip(t *testing.T) {
	ctx := context.Background()
	w, _ := openTmpWAL(t)
	defer w.Close()

	page := make([]byte, testPageSize)
	for i := range page {
		page[i] = byte(i)
	}

	// Append + commit one frame.
	idx, err := w.AppendFrame(ctx, 1, page, 1) // commit_size = 1 page
	require.NoError(t, err)
	require.Equal(t, uint32(0), idx)

	mx, err := w.Commit(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(1), mx)

	// Read back.
	got, ok, err := w.Read(ctx, 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, page, got)
}

func TestFile_SnapshotRemainsAtCapturedCommit(t *testing.T) {
	ctx := context.Background()
	w, _ := openTmpWAL(t)
	defer w.Close()

	first := make([]byte, testPageSize)
	first[0] = 0xA1
	_, err := w.AppendFrame(ctx, 1, first, 1)
	require.NoError(t, err)
	_, err = w.Commit(ctx)
	require.NoError(t, err)

	snapshot, err := w.Snapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()

	second := make([]byte, testPageSize)
	second[0] = 0xB2
	_, err = w.AppendFrame(ctx, 1, second, 1)
	require.NoError(t, err)
	_, err = w.Commit(ctx)
	require.NoError(t, err)

	got, ok, err := snapshot.Read(ctx, 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, byte(0xA1), got[0])
	require.Equal(t, uint32(1), snapshot.MxFrame())

	got, ok, err = w.Read(ctx, 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, byte(0xB2), got[0])
}

func TestFile_ObserverReportsTimingOperations(t *testing.T) {
	ctx := context.Background()
	w, _ := openTmpWAL(t)
	defer w.Close()
	events := make(map[string]Event)
	w.SetObserver(func(event Event) { events[event.Operation] = event })
	page := make([]byte, testPageSize)
	_, err := w.AppendFrame(ctx, 1, page, 1)
	require.NoError(t, err)
	_, err = w.Commit(ctx)
	require.NoError(t, err)
	snapshot, err := w.Snapshot(ctx)
	require.NoError(t, err)
	require.NoError(t, snapshot.Close())

	for _, operation := range []string{"append", "commit", "refresh", "snapshot"} {
		event, ok := events[operation]
		require.Truef(t, ok, "missing %s event", operation)
		require.GreaterOrEqual(t, event.Duration.Nanoseconds(), int64(0))
	}
	require.Equal(t, int64(FrameSize(testPageSize)), events["append"].Bytes)
}

// BenchmarkFile_Snapshot measures statement read-view creation after the WAL
// index has accumulated a realistic number of committed page entries. The
// setup is intentionally outside the timed loop so the benchmark isolates
// snapshot/index work rather than WAL append or sync cost.
func BenchmarkFile_Snapshot(b *testing.B) {
	ctx := context.Background()
	w, _ := openTmpWAL(b)
	defer w.Close()
	const pages = 2048
	page := make([]byte, testPageSize)
	for i := 0; i < pages; i++ {
		page[0] = byte(i)
		commit := uint32(0)
		if i == pages-1 {
			commit = pages
		}
		if _, err := w.AppendFrame(ctx, uint32(i+1), page, commit); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := w.Commit(ctx); err != nil {
		b.Fatal(err)
	}

	benchshared.ProfiledLoop(b, func() {
		snapshot, err := w.Snapshot(ctx)
		if err != nil {
			b.Fatal(err)
		}
		if err := snapshot.Close(); err != nil {
			b.Fatal(err)
		}
	})
}

// BenchmarkFile_AppendCommitWriteAmplification records the physical WAL frame
// bytes emitted for one logical page update. The metric is intentionally based
// on the observer's write accounting instead of filesystem allocation, which
// keeps it portable and makes frame/header regressions visible.
func BenchmarkFile_AppendCommitWriteAmplification(b *testing.B) {
	ctx := context.Background()
	w, _ := openTmpWAL(b)
	defer w.Close()
	page := make([]byte, testPageSize)
	var walBytes int64
	w.SetObserver(func(event Event) {
		if event.Operation == "append" {
			walBytes += event.Bytes
		}
	})

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page[0] = byte(i)
		if _, err := w.AppendFrame(ctx, 1, page, 1); err != nil {
			b.Fatal(err)
		}
		if _, err := w.Commit(ctx); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	logicalBytes := int64(b.N * testPageSize)
	if logicalBytes > 0 {
		b.ReportMetric(float64(walBytes)/float64(logicalBytes), "wal-bytes/logical-byte")
	}
}

func TestFile_MultipleFrames_OneCommit(t *testing.T) {
	ctx := context.Background()
	w, _ := openTmpWAL(t)
	defer w.Close()

	for i := 0; i < 3; i++ {
		page := make([]byte, testPageSize)
		page[0] = byte(i)
		commit := uint32(0)
		if i == 2 {
			commit = uint32(i + 1)
		}
		_, err := w.AppendFrame(ctx, uint32(i+1), page, commit)
		require.NoError(t, err)
	}
	mx, err := w.Commit(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(3), mx)

	for i := 0; i < 3; i++ {
		got, ok, err := w.Read(ctx, uint32(i+1))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, byte(i), got[0])
	}
}

func TestFile_Rollback(t *testing.T) {
	ctx := context.Background()
	w, _ := openTmpWAL(t)
	defer w.Close()

	page := make([]byte, testPageSize)

	_, err := w.AppendFrame(ctx, 1, page, 0)
	require.NoError(t, err)
	w.Rollback()

	// pageMap empty; Read returns ok=false.
	_, ok, err := w.Read(ctx, 1)
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, uint32(0), w.MxFrame())
}

func TestFile_CommitRequiresFinalCommitMarker(t *testing.T) {
	ctx := context.Background()
	w, _ := openTmpWAL(t)
	defer w.Close()

	_, err := w.AppendFrame(ctx, 1, make([]byte, testPageSize), 0)
	require.NoError(t, err)
	_, err = w.Commit(ctx)
	require.ErrorIs(t, err, ErrMissingCommit)
	require.Equal(t, uint32(0), w.MxFrame())
	w.Rollback()
	_, err = w.AppendFrame(ctx, 1, make([]byte, testPageSize), 1)
	require.NoError(t, err)
	_, err = w.Commit(ctx)
	require.NoError(t, err)
}

func TestFile_LatestWriteWins(t *testing.T) {
	ctx := context.Background()
	w, _ := openTmpWAL(t)
	defer w.Close()

	page1 := make([]byte, testPageSize)
	page1[0] = 0xAA
	page2 := make([]byte, testPageSize)
	page2[0] = 0xBB

	// Two frames for pageNo=1; only the second should be visible.
	_, err := w.AppendFrame(ctx, 1, page1, 0)
	require.NoError(t, err)
	_, err = w.AppendFrame(ctx, 1, page2, 1)
	require.NoError(t, err)
	_, err = w.Commit(ctx)
	require.NoError(t, err)

	got, ok, err := w.Read(ctx, 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, byte(0xBB), got[0])
}

func TestFile_RecoveryAfterReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	v := osvfs.New(dir)
	path := filepath.Join(dir, "test-wal")
	f, err := v.Open(ctx, path, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)

	w, err := Open(ctx, f, testPageSize)
	require.NoError(t, err)

	// Write 5 frames in two transactions:
	//   tx1: pages 1, 2, 3 commit=3
	//   tx2: pages 4, 5    commit=5
	for _, tx := range [][]struct {
		pgno   uint32
		marker byte
		commit uint32
	}{
		{{1, 0x11, 0}, {2, 0x22, 0}, {3, 0x33, 3}},
		{{4, 0x44, 0}, {5, 0x55, 5}},
	} {
		for _, fr := range tx {
			page := make([]byte, testPageSize)
			page[0] = fr.marker
			_, err := w.AppendFrame(ctx, fr.pgno, page, fr.commit)
			require.NoError(t, err)
		}
		_, err := w.Commit(ctx)
		require.NoError(t, err)
	}

	// Append (but DO NOT commit) a third "transaction" that should be lost
	// after recovery.
	tornPage := make([]byte, testPageSize)
	tornPage[0] = 0xFF
	_, err = w.AppendFrame(ctx, 6, tornPage, 0)
	require.NoError(t, err)

	require.NoError(t, w.Close())
	require.NoError(t, f.Close())

	// Reopen + recover.
	f2, err := v.Open(ctx, path, vfs.OpenReadWrite)
	require.NoError(t, err)
	w2, err := Open(ctx, f2, testPageSize)
	require.NoError(t, err)
	defer w2.Close()
	defer f2.Close()

	require.Equal(t, uint32(5), w2.MxFrame(), "recovery should stop at last commit boundary")

	// Pages 1..5 visible; page 6 (uncommitted) NOT visible.
	for _, c := range []struct {
		pgno   uint32
		marker byte
	}{{1, 0x11}, {2, 0x22}, {3, 0x33}, {4, 0x44}, {5, 0x55}} {
		got, ok, err := w2.Read(ctx, c.pgno)
		require.NoError(t, err)
		require.True(t, ok, "pgno=%d", c.pgno)
		require.Equal(t, c.marker, got[0])
	}
	_, ok, err := w2.Read(ctx, 6)
	require.NoError(t, err)
	require.False(t, ok, "uncommitted frame must be invisible after recovery")
}

func TestFile_PageSizeMismatch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	v := osvfs.New(dir)
	path := filepath.Join(dir, "wal")
	f, err := v.Open(ctx, path, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	w, err := Open(ctx, f, 4096)
	require.NoError(t, err)
	page := make([]byte, 4096)
	_, err = w.AppendFrame(ctx, 1, page, 1)
	require.NoError(t, err)
	_, err = w.Commit(ctx)
	require.NoError(t, err)
	w.Close()
	f.Close()

	// Reopen with a different page size -> error.
	f2, err := v.Open(ctx, path, vfs.OpenReadWrite)
	require.NoError(t, err)
	defer f2.Close()
	_, err = Open(ctx, f2, 8192)
	require.ErrorIs(t, err, ErrPageSizeMismatch)
}

func TestFile_RecoveryIgnoresCorruptTail(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	v := osvfs.New(dir)
	path := filepath.Join(dir, "wal")
	f, err := v.Open(ctx, path, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	w, err := Open(ctx, f, testPageSize)
	require.NoError(t, err)

	page := make([]byte, testPageSize)
	page[0] = 0xCC
	_, err = w.AppendFrame(ctx, 1, page, 1)
	require.NoError(t, err)
	_, err = w.Commit(ctx)
	require.NoError(t, err)
	w.Close()

	// Manually append garbage at end of the WAL.
	garbage := make([]byte, FrameSize(testPageSize))
	for i := range garbage {
		garbage[i] = 0xDD
	}
	size, err := f.FileSize(ctx)
	require.NoError(t, err)
	_, err = f.WriteAt(ctx, garbage, size)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// Reopen: recovery must accept frame 1, reject the garbage.
	f2, err := v.Open(ctx, path, vfs.OpenReadWrite)
	require.NoError(t, err)
	defer f2.Close()
	w2, err := Open(ctx, f2, testPageSize)
	require.NoError(t, err)
	defer w2.Close()
	require.Equal(t, uint32(1), w2.MxFrame())
}

func TestFile_AppendWrongSizeRejected(t *testing.T) {
	ctx := context.Background()
	w, _ := openTmpWAL(t)
	defer w.Close()
	_, err := w.AppendFrame(ctx, 1, []byte{1, 2, 3}, 1)
	require.Error(t, err)
}
