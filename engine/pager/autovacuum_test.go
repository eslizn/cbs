package pager

import (
	"context"
	"encoding/binary"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

// newAutoVacuumPager creates a writeable pager whose page-1 header carries
// the given auto-vacuum mode (1 = full, 2 = incremental).
func newAutoVacuumPager(t *testing.T, mode uint32) (*WriteablePager, *wal.File) {
	t.Helper()
	dir := t.TempDir()
	v := osvfs.New(dir)
	ctx := context.Background()

	dbPath := filepath.Join(dir, "av.db")
	df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	t.Cleanup(func() { _ = df.Close() })
	page := make([]byte, 4096)
	hdr := &format.DBHeader{
		PageSize:         4096,
		WriteVersion:     format.FileFormatWAL,
		ReadVersion:      format.FileFormatWAL,
		SchemaFormat:     4,
		TextEncoding:     format.UTF8,
		LargestRootBTree: mode, // bytes 52-55: auto-vacuum flag
	}
	if mode == 2 {
		hdr.IncrementalVacuum = 1
	}
	require.NoError(t, hdr.Encode(page[:format.HeaderSize]))
	page[format.HeaderSize] = byte(format.LeafTable)
	binary.BigEndian.PutUint16(page[format.HeaderSize+5:format.HeaderSize+7], 4096)
	_, err = df.WriteAt(ctx, page, 0)
	require.NoError(t, err)
	require.NoError(t, df.Sync(ctx, vfs.SyncFull))

	walPath := filepath.Join(dir, "av.db-wal")
	wf, err := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wf.Close() })
	w, err := wal.Open(ctx, wf, 4096)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	wp, err := NewWithWAL(df, 4096, 0, WriteOpts{WAL: w})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wp.Close(context.Background()) })
	return wp, w
}

func TestWriteablePager_PtrmapRoundtrip(t *testing.T) {
	wp, _ := newAutoVacuumPager(t, 1)
	ctx := context.Background()
	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)

	// Allocate the pages first (this also creates the pointer-map page 2,
	// mirroring how allocation reserves ptrmap pages).
	for i := 0; i < 5; i++ {
		_, _, err := tx.Allocate(ctx)
		require.NoError(t, err)
	}

	require.NoError(t, tx.PtrmapSet(ctx, 3, PtrmapRootPage, 0))
	require.NoError(t, tx.PtrmapSet(ctx, 4, PtrmapBTree, 3))
	require.NoError(t, tx.PtrmapSet(ctx, 5, PtrmapOverflow1, 4))
	require.NoError(t, tx.PtrmapSet(ctx, 6, PtrmapOverflow2, 5))
	require.NoError(t, tx.PtrmapSet(ctx, 7, PtrmapFreePage, 0))

	// PtrmapSet initialised the header state; the pointer map is at page 2.
	require.True(t, tx.IsPtrmapPage(2), "page 2 must be the pointer-map page")
	require.False(t, tx.IsPtrmapPage(3))

	etype, parent, err := tx.PtrmapGet(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, uint8(PtrmapRootPage), etype)
	require.Equal(t, uint32(0), parent)

	etype, parent, err = tx.PtrmapGet(ctx, 4)
	require.NoError(t, err)
	require.Equal(t, uint8(PtrmapBTree), etype)
	require.Equal(t, uint32(3), parent)

	etype, parent, err = tx.PtrmapGet(ctx, 6)
	require.NoError(t, err)
	require.Equal(t, uint8(PtrmapOverflow2), etype)
	require.Equal(t, uint32(5), parent)

	require.NoError(t, tx.Commit(ctx))

	// The entries survive the commit and are visible to a fresh reader.
	raw, err := wp.ReadPage(ctx, 2)
	require.NoError(t, err)
	off := 5 * (3 - 2 - 1)
	require.Equal(t, byte(PtrmapRootPage), raw[off])
}

func TestWriteablePager_AllocateSkipsPtrmapPages(t *testing.T) {
	wp, _ := newAutoVacuumPager(t, 1)
	ctx := context.Background()
	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)

	// 4096-byte pages: the pointer map covers usable/5+1 = 820 pages per
	// ptrmap page, so the next ptrmap page after page 2 is 822. Allocate
	// pages must skip both.
	pgno, _, err := tx.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(3), pgno, "page 2 is the pointer map")
	pgno, _, err = tx.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(4), pgno)

	// Jump near the second ptrmap page by allocating up to pgno 822.
	for pgno, _, err = tx.Allocate(ctx); pgno < 822; pgno, _, err = tx.Allocate(ctx) {
		require.NoError(t, err)
	}
	require.NoError(t, err)
	require.Equal(t, PageNo(823), pgno, "page 822 is the second pointer map")
	require.NoError(t, tx.Commit(ctx))
}

func TestWriteablePager_AutoVacuumFullCommitReclaims(t *testing.T) {
	wp, _ := newAutoVacuumPager(t, 1)
	ctx := context.Background()

	// Grow the database with a few pages, then free them all in one tx.
	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	var pages []PageNo
	for i := 0; i < 4; i++ {
		pgno, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		pages = append(pages, pgno)
		buf[0] = 0xAB
	}
	// Pages land at 3,4,5,6 (page 2 is the pointer map).
	require.Equal(t, []PageNo{3, 4, 5, 6}, pages)
	for _, p := range pages {
		require.NoError(t, tx.Free(ctx, p))
	}
	require.NoError(t, tx.Commit(ctx))

	// Full auto-vacuum at commit must reclaim everything: the database is
	// back to the header page only.
	count, err := wp.PageCount(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(1), count)

	// Freed content was reclaimed; a fresh allocation starts at page 3.
	tx2, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	pgno, _, err := tx2.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(3), pgno)
	require.NoError(t, tx2.Commit(ctx))
}

func TestWriteablePager_IncrementalVacuumSteps(t *testing.T) {
	wp, _ := newAutoVacuumPager(t, 2)
	ctx := context.Background()

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	var pages []PageNo
	for i := 0; i < 4; i++ {
		pgno, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		pages = append(pages, pgno)
		buf[0] = 0xCD
	}
	for _, p := range pages {
		require.NoError(t, tx.Free(ctx, p))
	}
	// Incremental mode keeps the freed pages after the commit.
	require.NoError(t, tx.Commit(ctx))
	count, err := wp.PageCount(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(6), count)

	// One incremental step moves the tail page (6) out of the way.
	tx2, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	done, err := tx2.IncrementalVacuumStep(ctx)
	require.NoError(t, err)
	require.False(t, done)
	require.NoError(t, tx2.Commit(ctx))

	// Step by step the database shrinks until only the header remains.
	for {
		tx3, err := wp.Begin(ctx, TxWrite)
		require.NoError(t, err)
		done, err := tx3.IncrementalVacuumStep(ctx)
		require.NoError(t, err)
		if done {
			require.NoError(t, tx3.Commit(ctx))
			break
		}
		require.NoError(t, tx3.Commit(ctx))
	}
	count, err = wp.PageCount(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(1), count)

	// The header records the shrunken size.
	raw, err := wp.ReadPage(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint32(1), binary.BigEndian.Uint32(raw[28:32]))
}

func TestAutoVacuum_SavepointRollbackTailReallocAndMovedRoots(t *testing.T) {
	ctx := context.Background()
	wp, _ := newAutoVacuumPager(t, 2) // incremental vacuum

	// Allocate pages 3, 4, 5 (page 2 is ptrmap) and mark them as root pages.
	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	var pages []PageNo
	for i := 0; i < 3; i++ {
		pgno, raw, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafTable, raw, uint32(pgno))
		require.NoError(t, err)
		raw[100] = byte(0xA0 + i)
		require.NoError(t, tx.PtrmapSet(ctx, pgno, PtrmapRootPage, 0))
		pages = append(pages, pgno)
	}
	require.NoError(t, tx.Commit(ctx))
	// pages = [3, 4, 5]

	// 1. Pre-savepoint dirty modification on tail page 5, then inside savepoint free page 3,
	// run IncrementalVacuumStep (relocating tail page 5 -> 3 and truncating to 4), then
	// Allocate again (re-allocating slot 5 over pre-existing t.dirty[5] -> saveRewrittenLocked),
	// then RollbackTo("sp1") must restore pre-savepoint tail page 5!
	tx2, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	d5, err := tx2.DirtyPage(ctx, pages[2])
	require.NoError(t, err)
	d5[100] = 0xEE

	tx2.Savepoint("sp1")
	require.NoError(t, tx2.Free(ctx, pages[0])) // free page 3
	done, err := tx2.IncrementalVacuumStep(ctx)
	require.NoError(t, err)
	require.False(t, done)

	// Re-allocate tail page 5 inside sp1 (hits allocDirtySlotLocked with existing t.dirty[5]).
	rePg, reBuf, err := tx2.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, pages[2], rePg)
	reBuf[100] = 0x77

	require.NoError(t, tx2.RollbackTo("sp1"))
	restored, err := tx2.Page(ctx, pages[2])
	require.NoError(t, err)
	require.Equal(t, byte(0xEE), restored[100])
	require.NoError(t, tx2.Rollback())

	// 2. Transitive movedRoots collapse: move root 5 -> 4 -> 3, then 3 -> 5 (identity removal).
	tx3, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	tx3.movedRoots = make(map[uint32]uint32)
	require.NoError(t, tx3.relocatePageLocked(ctx, uint32(pages[2]), PtrmapRootPage, 0, uint32(pages[1]))) // 5 -> 4
	require.Equal(t, map[uint32]uint32{uint32(pages[2]): uint32(pages[1])}, tx3.MovedRoots())
	require.NoError(t, tx3.relocatePageLocked(ctx, uint32(pages[1]), PtrmapRootPage, 0, uint32(pages[0]))) // 4 -> 3 => 5 -> 3
	require.Equal(t, map[uint32]uint32{uint32(pages[2]): uint32(pages[0])}, tx3.MovedRoots())
	require.NoError(t, tx3.relocatePageLocked(ctx, uint32(pages[0]), PtrmapRootPage, 0, uint32(pages[2]))) // 3 -> 5 => identity deleted
	require.Empty(t, tx3.MovedRoots())
	require.NoError(t, tx3.Rollback())
}

func TestWriteablePager_CrossConnectionConflictAndPageCount(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	v := osvfs.New(dir)

	dbPath := filepath.Join(dir, "shared.db")
	walPath := filepath.Join(dir, "shared.db-wal")

	openPair := func() *WriteablePager {
		df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite|vfs.OpenCreate)
		require.NoError(t, err)
		t.Cleanup(func() { _ = df.Close() })
		sz, err := df.FileSize(ctx)
		require.NoError(t, err)
		if sz == 0 {
			p1 := make([]byte, 4096)
			hdr := &format.DBHeader{
				PageSize:     4096,
				WriteVersion: format.FileFormatWAL,
				ReadVersion:  format.FileFormatWAL,
				SchemaFormat: 4,
				TextEncoding: format.UTF8,
			}
			require.NoError(t, hdr.Encode(p1[:format.HeaderSize]))
			binary.BigEndian.PutUint32(p1[28:32], 1)
			p1[format.HeaderSize] = byte(format.LeafTable)
			binary.BigEndian.PutUint16(p1[format.HeaderSize+5:format.HeaderSize+7], 4096)
			_, err = df.WriteAt(ctx, p1, 0)
			require.NoError(t, err)
		}
		wf, err := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate)
		require.NoError(t, err)
		t.Cleanup(func() { _ = wf.Close() })
		w, err := wal.Open(ctx, wf, 4096)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		wp, err := NewWithWAL(df, 4096, 0, WriteOpts{WAL: w})
		require.NoError(t, err)
		t.Cleanup(func() { _ = wp.Close(ctx) })
		return wp
	}

	wp1 := openPair()
	wp2 := openPair()

	tx1, err := wp1.Begin(ctx, TxWrite)
	require.NoError(t, err)
	tx2, err := wp2.Begin(ctx, TxWrite)
	require.NoError(t, err)

	// Both transactions read page 1 (pinning their WAL StateStamp), then tx1 allocates page 2 and commits.
	_, err = tx1.DirtyPage(ctx, 1)
	require.NoError(t, err)
	_, _, err = tx1.Allocate(ctx)
	require.NoError(t, err)
	_, err = tx2.DirtyPage(ctx, 1)
	require.NoError(t, err)

	require.NoError(t, tx1.Commit(ctx))

	// wp2.PageCount must observe wp1's WAL commit growing the database to 2 pages.
	cnt2, err := wp2.PageCount(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(2), cnt2)

	// tx2's overlapping commit must fail with vfs.ErrBusySnapshot rather than overwriting tx1's frame.
	require.ErrorIs(t, tx2.Commit(ctx), vfs.ErrBusySnapshot)
}
