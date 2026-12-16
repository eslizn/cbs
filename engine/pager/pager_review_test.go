package pager

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/vfs"
	"github.com/eslizn/cbs/vfs/membuf"
	"github.com/stretchr/testify/require"
)

type failTruncFile struct {
	vfs.File
	failTrunc bool
}

func (f *failTruncFile) Truncate(ctx context.Context, size int64) error {
	if f.failTrunc {
		return errors.New("truncate boom")
	}
	return f.File.Truncate(ctx, size)
}

func TestPager_ReviewEdges(t *testing.T) {
	ctx := context.Background()

	// 1. DirectWrite Truncate + evictAbove + AsReader PageCount/Page under truncateTo.
	mem := membuf.NewRW(4 * 4096)
	raw1 := make([]byte, 4096)
	_, err := format.NewLeafPage(format.LeafTable, raw1, 1)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(raw1[28:32], 4)
	_, err = mem.WriteAt(ctx, raw1, 0)
	require.NoError(t, err)

	ftf := &failTruncFile{File: mem}
	wp, err := NewWithWAL(ftf, 4096, 0, WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	defer wp.Close(ctx)

	// Populate cache with pages 1..4.
	for i := PageNo(1); i <= 4; i++ {
		_, err := wp.ReadPage(ctx, i)
		require.NoError(t, err)
	}

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	// Cannot free page 1.
	require.Error(t, tx.Free(ctx, 1))
	// Truncate to 2 pages, then allocate -> exercises curSize = t.truncateTo & t.truncateTo = pgno.
	tx.truncateTo = 2
	r := tx.AsReader()
	cnt, err := r.PageCount(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(2), cnt)
	_, err = r.ReadPage(ctx, 2)
	require.NoError(t, err)
	pg, _, err := tx.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(3), pg)
	tx.truncateTo = 2
	// Savepoint capturing movedRoots + freed, then rollback restores both.
	require.NoError(t, tx.Savepoint("sp1"))
	tx.mu.Lock()
	tx.movedRoots[2] = 3
	tx.freed[4] = struct{}{}
	tx.mu.Unlock()
	require.NoError(t, tx.Savepoint("sp2"))
	tx.mu.Lock()
	tx.movedRoots[2] = 9
	delete(tx.freed, 4)
	tx.mu.Unlock()
	require.NoError(t, tx.RollbackTo("sp2"))
	require.Equal(t, uint32(3), tx.movedRoots[2])
	_, stillFreed := tx.freed[4]
	require.True(t, stillFreed)
	require.NoError(t, tx.RollbackTo("sp1"))

	// Commit with truncation succeeding evicts pages > 2 from cache.
	require.NoError(t, tx.Commit(ctx))
	sz, err := mem.FileSize(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2*4096), sz)

	// Commit with failing file.Truncate aborts commit cleanly.
	tx2, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	tx2.truncateTo = 1
	ftf.failTrunc = true
	require.Error(t, tx2.Commit(ctx))
	ftf.failTrunc = false

	// Commit with corrupt dirty B-tree page fails defragmentDirtyBTreePagesLocked -> abortCommit.
	tx3, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	p2, err := tx3.DirtyPage(ctx, 2)
	require.NoError(t, err)
	p2[0] = byte(format.LeafTable)
	binary.BigEndian.PutUint16(p2[3:5], 1)     // 1 cell
	binary.BigEndian.PutUint16(p2[8:10], 4095) // OOB cell pointer -> Decode/Defragment fails
	require.Error(t, tx3.Commit(ctx))

	// 2. Freelist corruption errors: corrupt leaf pgno <= 1 and canceled ctx during Free trunk load.
	tx4, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	p3, _, err := tx4.Allocate(ctx)
	require.NoError(t, err)
	require.NoError(t, tx4.Free(ctx, p3))
	// Corrupt trunk leaf count=1 with leaf=1 (invalid <= 1).
	trunk, err := tx4.DirtyPage(ctx, p3)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(trunk[4:8], 1)
	binary.BigEndian.PutUint32(trunk[8:12], 1)
	_, _, err = tx4.popFreePage(ctx)
	require.ErrorIs(t, err, errFreelistCorrupt)

	// Free when trunk page load fails (corrupt trunk > db size + canceled ctx).
	tx4.freelistCount = 0
	p4, _, err := tx4.Allocate(ctx)
	require.NoError(t, err)
	tx4.freelistTrunk = 99
	tx4.freelistCount = 1
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, tx4.Free(canceled, p4))
	require.NoError(t, tx4.Rollback())

	// 3. Autovacuum ptrmap errors: non-interior page for PtrmapBTree & short cellBuf < 4.
	tx5, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	// Leaf page (not interior) referenced as PtrmapBTree parent -> errPtrmapCorrupt.
	leafP, err := tx5.DirtyPage(ctx, 2)
	require.NoError(t, err)
	clear(leafP)
	leafP[0] = byte(format.LeafTable)
	binary.BigEndian.PutUint16(leafP[5:7], 4096)
	require.ErrorIs(t, tx5.modifyPagePointerLocked(ctx, 2, 3, 4, PtrmapBTree), errPtrmapCorrupt)

	// Interior page with a cell whose slice starts at offset 4094 (< 4 bytes left) -> errPtrmapCorrupt.
	intP, err := tx5.DirtyPage(ctx, 2)
	require.NoError(t, err)
	clear(intP)
	intP[0] = byte(format.InteriorTable)
	binary.BigEndian.PutUint16(intP[3:5], 1)
	binary.BigEndian.PutUint16(intP[5:7], 4094)
	binary.BigEndian.PutUint16(intP[12:14], 4094)
	require.ErrorIs(t, tx5.modifyPagePointerLocked(ctx, 2, 3, 4, PtrmapBTree), errPtrmapCorrupt)
	tx5.truncateTo = 2
	pc, err := tx5.AsReader().PageCount(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(2), pc)
	require.NoError(t, tx5.Rollback())
}

func TestPager_WALReadCacheAndInvalidation(t *testing.T) {
	ctx := context.Background()
	page := make([]byte, 4096)
	_, err := format.NewLeafPage(format.LeafTable, page, 1)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(page[28:32], 2)
	p2 := make([]byte, 4096)
	_, err = format.NewLeafPage(format.LeafTable, p2, 2)
	require.NoError(t, err)

	dbFile := membuf.NewRW(2 * 4096)
	_, err = dbFile.WriteAt(ctx, page, 0)
	require.NoError(t, err)
	_, err = dbFile.WriteAt(ctx, p2, 4096)
	require.NoError(t, err)
	walFile := membuf.NewRW(0)
	w, err := wal.Open(ctx, walFile, 4096)
	require.NoError(t, err)
	defer w.Close()

	wp, err := NewWithWAL(dbFile, 4096, 0, WriteOpts{WAL: w})
	require.NoError(t, err)
	defer wp.Close(ctx)

	// 1. ReadPage & ReadBTreePage populate and hit clean cache in WAL mode.
	raw1, err := wp.ReadPage(ctx, 1)
	require.NoError(t, err)
	require.Len(t, raw1, 4096)
	hits0 := wp.CacheMetrics().Hits
	raw1Again, err := wp.ReadPage(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, raw1, raw1Again)
	require.Greater(t, wp.CacheMetrics().Hits, hits0)

	bt1, err := wp.ReadBTreePage(ctx, 1)
	require.NoError(t, err)
	require.NotNil(t, bt1)
	hits1 := wp.CacheMetrics().Hits
	bt1Again, err := wp.ReadBTreePage(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, bt1, bt1Again)
	require.Greater(t, wp.CacheMetrics().Hits, hits1)

	// ReadBTreePage cold miss (page 2 not in cache yet) -> reads from main file and caches parsed page.
	bt2, err := wp.ReadBTreePage(ctx, 2)
	require.NoError(t, err)
	require.NotNil(t, bt2)

	// 2. Snapshot shares warm WAL cache and falls back to statement-local cache after concurrent commit.
	snap1, err := wp.Snapshot(ctx)
	require.NoError(t, err)
	sp1 := snap1.(*snapshotPager)
	hitsBeforeSnap := wp.CacheMetrics().Hits
	_, err = sp1.ReadPage(ctx, 1)
	require.NoError(t, err)
	_, err = sp1.ReadBTreePage(ctx, 2)
	require.NoError(t, err)
	require.Greater(t, wp.CacheMetrics().Hits, hitsBeforeSnap)

	// Commit page 2 in WAL while snap1 is still open -> advances wp's WAL stamp!
	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	dp2, err := tx.DirtyPage(ctx, 2)
	require.NoError(t, err)
	dp2[100] = 0x77
	require.NoError(t, tx.Commit(ctx))

	// snap1 now has an older stamp, so reads use snap1's statement-local cache cleanly.
	s1p2, err := sp1.ReadPage(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, byte(0), s1p2[100])
	_, err = sp1.ReadPage(ctx, 2) // hits snap1's own cache
	require.NoError(t, err)
	_, err = sp1.ReadBTreePage(ctx, 2) // parses and caches on snap1
	require.NoError(t, err)
	_, err = sp1.ReadBTreePage(ctx, 2) // hits snap1's parsed cache
	require.NoError(t, err)
	_, err = sp1.ReadPage(ctx, 99) // out-of-range page in snapshotPager
	require.Error(t, err)
	require.NoError(t, snap1.Close(ctx))

	// wp's own ReadPage sees the committed WAL byte 0x77 from cache (updated by onWALCommit).
	got2, err := wp.ReadPage(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, byte(0x77), got2[100])

	// 3. Truncation commit evicts pages above totalCount; InvalidateCache clears clean cache.
	txT, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	txT.truncateTo = 1
	_, err = txT.DirtyPage(ctx, 1)
	require.NoError(t, err)
	require.NoError(t, txT.Commit(ctx))

	// Commit while cache is uninitialized (invalidated after DirtyPage) hits onWALCommit else clear branch.
	txU, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	dp1, err := txU.DirtyPage(ctx, 1)
	require.NoError(t, err)
	dp1[format.HeaderSize+50] = 0x33
	wp.InvalidateCache()
	require.Equal(t, 0, wp.CacheMetrics().ResidentSlots)
	require.NoError(t, txU.Commit(ctx))

	// Non-WAL, non-DirectWrite WriteablePager ReadPage reads main file directly.
	plainFile := membuf.NewRW(4096)
	_, err = plainFile.WriteAt(ctx, page, 0)
	require.NoError(t, err)
	wpPlain, err := NewWithWAL(plainFile, 4096, 0, WriteOpts{})
	require.NoError(t, err)
	plainP1, err := wpPlain.ReadPage(ctx, 1)
	require.NoError(t, err)
	require.Len(t, plainP1, 4096)
	require.NoError(t, wpPlain.Close(ctx))

	// 4. Error paths: corrupt page decode in WAL ReadBTreePage, out-of-range page, WAL frame Read error, bad WAL header.
	txBad, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	badP, err := txBad.DirtyPage(ctx, 2)
	require.NoError(t, err)
	badP[0] = 0xFF // invalid B-tree page type
	require.NoError(t, txBad.Commit(ctx))
	_, err = wp.ReadBTreePage(ctx, 2)
	require.Error(t, err)
	_, err = wp.ReadPage(ctx, 99)
	require.Error(t, err)
	_, err = wp.ReadBTreePage(ctx, 99)
	require.Error(t, err)

	// WAL frame Read error in ReadBTreePage (header read succeeds for StateStamp, frame ReadAt fails).
	wfBase := membuf.NewRW(0)
	wfWrap := &failFrameReadFile{File: wfBase}
	wErr, err := wal.Open(ctx, wfWrap, 4096)
	require.NoError(t, err)
	defer wErr.Close()
	wpErr, err := NewWithWAL(dbFile, 4096, 0, WriteOpts{WAL: wErr})
	require.NoError(t, err)
	defer wpErr.Close(ctx)
	txE, err := wpErr.Begin(ctx, TxWrite)
	require.NoError(t, err)
	_, err = txE.DirtyPage(ctx, 1)
	require.NoError(t, err)
	require.NoError(t, txE.Commit(ctx))
	wpErr.InvalidateCache()
	wfWrap.failFrames = true
	_, err = wpErr.ReadBTreePage(ctx, 1)
	require.Error(t, err)

	// Corrupt WAL header page size -> StateStamp returns ErrPageSizeMismatch.
	badHdr := make([]byte, wal.HeaderSize)
	h := w.Header()
	h.PageSize = 8192
	require.NoError(t, h.Encode(badHdr))
	_, err = walFile.WriteAt(ctx, badHdr, 0)
	require.NoError(t, err)
	_, err = wp.ReadPage(ctx, 1)
	require.ErrorIs(t, err, wal.ErrPageSizeMismatch)
	_, err = wp.ReadBTreePage(ctx, 1)
	require.ErrorIs(t, err, wal.ErrPageSizeMismatch)
	_, err = wp.readWALPageWithStamp(ctx, wal.StateStamp{}, 1)
	require.ErrorIs(t, err, wal.ErrPageSizeMismatch)
	txBadWAL, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	_, err = txBadWAL.Page(ctx, 1)
	require.ErrorIs(t, err, wal.ErrPageSizeMismatch)
	require.NoError(t, txBadWAL.Rollback())

	// PageCount error during Commit aborts commit cleanly (tx.go:1018-1021).
	fsBase := membuf.NewRW(4096)
	_, err = fsBase.WriteAt(ctx, page, 0)
	require.NoError(t, err)
	fsWrap := &failFrameReadFile{File: fsBase}
	wpFS, err := NewWithWAL(fsWrap, 4096, 0, WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	defer wpFS.Close(ctx)
	txFS, err := wpFS.Begin(ctx, TxWrite)
	require.NoError(t, err)
	_, err = txFS.DirtyPage(ctx, 1)
	require.NoError(t, err)
	fsWrap.failSize = true
	require.Error(t, txFS.Commit(ctx))
}

type failFrameReadFile struct {
	*membuf.File
	failFrames bool
	failSize   bool
}

func (f *failFrameReadFile) FileSize(ctx context.Context) (int64, error) {
	if f.failSize {
		return 0, errors.New("injected filesize error")
	}
	return f.File.FileSize(ctx)
}

func (f *failFrameReadFile) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if f.failFrames && off >= wal.HeaderSize {
		return 0, errors.New("injected wal frame read error")
	}
	return f.File.ReadAt(ctx, p, off)
}
