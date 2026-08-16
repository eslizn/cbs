package pager

import (
	"context"
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/internal/faultvfs"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

// newFaultPager builds a writeable pager whose files route through an
// injector, so tests can simulate crashes at the storage boundary.
func newFaultPager(t *testing.T) (*WriteablePager, *faultvfs.Injector, string) {
	t.Helper()
	dir := t.TempDir()
	inj := &faultvfs.Injector{}
	v := faultvfs.New(osvfs.New(dir), inj)
	ctx := context.Background()

	dbPath := filepath.Join(dir, "crash.db")
	df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	t.Cleanup(func() { _ = df.Close() })
	page := make([]byte, 4096)
	_, err = df.WriteAt(ctx, page, 0)
	require.NoError(t, err)
	require.NoError(t, df.Sync(ctx, vfs.SyncFull))

	walPath := filepath.Join(dir, "crash.db-wal")
	wf, err := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wf.Close() })
	// Clear frames left by the previous writer (checkpoint handoff).
	// Truncating works even while the old WAL handle is still open
	// (a delete would fail on Windows while that handle exists).
	require.NoError(t, wf.Truncate(ctx, 0))
	w, err := wal.Open(ctx, wf, 4096)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	wp, err := NewWithWAL(df, 4096, 0, WriteOpts{WAL: w})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wp.Close(context.Background()) })
	return wp, inj, dir
}

// TestPager_CrashSyncFailureKeepsCommittedState: a commit whose fsync
// fails must error cleanly, and the previously committed pages must remain
// readable.
func TestPager_CrashSyncFailureKeepsCommittedState(t *testing.T) {
	ctx := context.Background()
	wp, inj, _ := newFaultPager(t)

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	pgno, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	buf[0] = 0x42
	require.NoError(t, tx.Commit(ctx))

	inj.FailSync.Store(true)
	tx2, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	_, buf2, err := tx2.Allocate(ctx)
	require.NoError(t, err)
	buf2[0] = 0x99
	require.Error(t, tx2.Commit(ctx), "commit with failed sync must error")
	inj.FailSync.Store(false)
	tx3, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err, "failed commit must release the writer slot")
	require.NoError(t, tx3.Rollback())

	got, err := wp.ReadPage(ctx, pgno)
	require.NoError(t, err)
	require.Equal(t, byte(0x42), got[0])
}

// TestPager_CrashWriteFailureKeepsCommittedState: a commit whose frame
// write fails must error cleanly and leave the old state intact.
func TestPager_CrashWriteFailureKeepsCommittedState(t *testing.T) {
	ctx := context.Background()
	wp, inj, _ := newFaultPager(t)

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	pgno, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	buf[0] = 0x42
	require.NoError(t, tx.Commit(ctx))

	inj.FailWrites.Store(true)
	tx2, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	_, buf2, err := tx2.Allocate(ctx)
	require.NoError(t, err)
	buf2[0] = 0x99
	require.Error(t, tx2.Commit(ctx), "commit with failed writes must error")
	inj.FailWrites.Store(false)
	tx3, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err, "failed commit must release the writer slot")
	require.NoError(t, tx3.Rollback())

	got, err := wp.ReadPage(ctx, pgno)
	require.NoError(t, err)
	require.Equal(t, byte(0x42), got[0])
}

// reopenWithoutWAL closes the pager, deletes the -wal (as a checkpoint
// handoff would), and reopens the main file so tests can corrupt what the
// pager actually reads.
func reopenWithoutWAL(t *testing.T, wp *WriteablePager, dbPath string) *WriteablePager {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, wp.Close(ctx))
	v := osvfs.New("")
	df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite)
	require.NoError(t, err)
	t.Cleanup(func() { _ = df.Close() })
	wf, err := v.Open(ctx, dbPath+"-wal", vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wf.Close() })
	// Clear frames left by the previous writer (checkpoint handoff).
	// Truncating works even while the old WAL handle is still open
	// (a delete would fail on Windows while that handle exists).
	require.NoError(t, wf.Truncate(ctx, 0))
	w, err := wal.Open(ctx, wf, 4096)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	wp2, err := NewWithWAL(df, 4096, 0, WriteOpts{WAL: w})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wp2.Close(ctx) })
	return wp2
}

// TestPager_CorruptFreelistBounds reports corruption instead of looping or
// panicking when the page-1 freelist header references out-of-range pages.
func TestPager_CorruptFreelistBounds(t *testing.T) {
	ctx := context.Background()
	wp, _, dbPath := newFaultPager(t)

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	pgno, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	buf[0] = 1
	require.NoError(t, tx.Free(ctx, pgno))
	require.NoError(t, tx.Commit(ctx))

	// Corrupt the committed page-1 header on disk: freelist count huge,
	// trunk pointing beyond the file.
	raw, err := wp.ReadPage(ctx, 1)
	require.NoError(t, err)
	copy(raw[32:36], []byte{0x00, 0x00, 0x0F, 0xFF}) // trunk = 4095
	copy(raw[36:40], []byte{0x7F, 0xFF, 0xFF, 0xFF}) // count = huge
	file, err := osvfs.New("").Open(ctx, filepath.Join(dbPath, "crash.db"), vfs.OpenReadWrite)
	require.NoError(t, err)
	defer file.Close()
	_, err = file.WriteAt(ctx, raw, 0)
	require.NoError(t, err)
	require.NoError(t, file.Sync(ctx, vfs.SyncFull))

	wp2 := reopenWithoutWAL(t, wp, filepath.Join(dbPath, "crash.db"))
	tx2, err := wp2.Begin(ctx, TxWrite)
	require.NoError(t, err)
	_, _, err = tx2.Allocate(ctx)
	require.Error(t, err, "allocation on a corrupt freelist must error")
}

// TestPager_CorruptFreelistTrunkCycle terminates instead of looping when
// the trunk chain contains a cycle.
func TestPager_CorruptFreelistTrunkCycle(t *testing.T) {
	ctx := context.Background()
	wp, _, dbPath := newFaultPager(t)

	// Two free pages: page 3 becomes the first trunk holding page 4.
	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	var pages []PageNo
	for i := 0; i < 2; i++ {
		pgno, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		pages = append(pages, pgno)
		buf[0] = 1
	}
	for _, p := range pages {
		require.NoError(t, tx.Free(ctx, p))
	}
	require.NoError(t, tx.Commit(ctx))

	// Corrupt the trunk page so its next-trunk pointer loops to itself.
	raw, err := wp.ReadPage(ctx, 3)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(raw[0:4], 3) // next trunk = itself
	file, err := osvfs.New("").Open(ctx, filepath.Join(dbPath, "crash.db"), vfs.OpenReadWrite)
	require.NoError(t, err)
	defer file.Close()
	_, err = file.WriteAt(ctx, raw, 2*4096)
	require.NoError(t, err)
	require.NoError(t, file.Sync(ctx, vfs.SyncFull))

	wp2 := reopenWithoutWAL(t, wp, filepath.Join(dbPath, "crash.db"))
	tx2, err := wp2.Begin(ctx, TxWrite)
	require.NoError(t, err)
	err = tx2.popFreePageExact(ctx, 3)
	require.Error(t, err)
	require.True(t, errors.Is(err, errFreelistCorrupt), "cyclic trunk chain must report corruption, got %v", err)
}

// TestPager_CorruptPtrmapType reports invalid pointer-map entries as
// corruption instead of misbehaving.
func TestPager_CorruptPtrmapType(t *testing.T) {
	ctx := context.Background()
	wp, _ := newAutoVacuumPager(t, 1)

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	_, _, err = tx.Allocate(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.PtrmapSet(ctx, 3, PtrmapRootPage, 0))

	// Corrupt the pointer-map entry for page 3 in the dirty page.
	page2, err := tx.DirtyPage(ctx, 2)
	require.NoError(t, err)
	off := 5 * (3 - 2 - 1)
	page2[off] = 0xEE // not a valid PTRMAP type

	_, _, err = tx.PtrmapGet(ctx, 3)
	require.Error(t, err)
	require.True(t, errors.Is(err, errPtrmapCorrupt), "invalid ptrmap type must report corruption, got %v", err)

	// A valid entry still reads back fine.
	page2[off] = PtrmapRootPage
	etype, _, err := tx.PtrmapGet(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, uint8(PtrmapRootPage), etype)
}

// TestPager_CorruptPageType decodes a garbage page type as an error rather
// than panicking.
func TestPager_CorruptPageType(t *testing.T) {
	ctx := context.Background()
	wp, _, _ := newFaultPager(t)

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	pgno, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	buf[0] = 0xEE // garbage page type
	require.NoError(t, tx.Commit(ctx))

	raw, err := wp.ReadPage(ctx, pgno)
	require.NoError(t, err)
	require.Equal(t, byte(0xEE), raw[0])
	_, err = format.DecodeBTreePage(raw, uint32(pgno), 0)
	require.Error(t, err, "garbage page type must not decode")

	_, err = wp.ReadBTreePage(ctx, pgno)
	require.Error(t, err)
}
