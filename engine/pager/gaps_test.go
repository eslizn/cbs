package pager

import (
	"context"
	"encoding/binary"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

// TestPager_FreeListTrunkPromote exercises popFreePageExact on a trunk
// page that still owns leaves: the first leaf is promoted to trunk
// (SQLite's BTALLOC_EXACT trunk-removal path).
func TestPager_FreeListTrunkPromote(t *testing.T) {
	ctx := context.Background()
	wp, _, _ := newFaultPager(t)

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	var pages []PageNo
	for i := 0; i < 4; i++ {
		pgno, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		pages = append(pages, pgno)
		buf[0] = 1
	}
	// First Free makes pages[0] the trunk; the rest become its leaves.
	for _, p := range pages {
		require.NoError(t, tx.Free(ctx, p))
	}
	require.Equal(t, pages[0], PageNo(tx.freelistTrunk))

	require.NoError(t, tx.popFreePageExact(ctx, pages[0]))
	// The first leaf was promoted to trunk and the count dropped by one.
	require.Equal(t, pages[1], PageNo(tx.freelistTrunk))
	require.Equal(t, uint32(3), tx.freelistCount)
	require.NoError(t, tx.Commit(ctx))
}

// TestPager_FreeListTrunkNoLeaves exercises popFreePageExact on a trunk
// page with no leaves: the next trunk in the chain takes over.
func TestPager_FreeListTrunkNoLeaves(t *testing.T) {
	ctx := context.Background()
	wp, _, _ := newFaultPager(t)

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	pgno, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	buf[0] = 1
	require.NoError(t, tx.Free(ctx, pgno))
	require.Equal(t, pgno, PageNo(tx.freelistTrunk))

	require.NoError(t, tx.popFreePageExact(ctx, pgno))
	require.Equal(t, PageNo(0), PageNo(tx.freelistTrunk))
	require.Equal(t, uint32(0), tx.freelistCount)
	require.NoError(t, tx.Commit(ctx))
}

// TestPager_FreeListPopLeaf removes a page that sits among a trunk's
// leaves: it is swapped with the last leaf and the leaf count drops.
func TestPager_FreeListPopLeaf(t *testing.T) {
	ctx := context.Background()
	wp, _, _ := newFaultPager(t)

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	var pages []PageNo
	for i := 0; i < 3; i++ {
		pgno, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		pages = append(pages, pgno)
		buf[0] = 1
	}
	for _, p := range pages {
		require.NoError(t, tx.Free(ctx, p))
	}
	// pages[1] is a leaf of trunk pages[0].
	require.NoError(t, tx.popFreePageExact(ctx, pages[1]))
	require.Equal(t, uint32(2), tx.freelistCount)
	require.NoError(t, tx.Commit(ctx))
}

// newSmallPager builds a writeable pager with a configurable page size.
func newSmallPager(t *testing.T, pageSize int) (*WriteablePager, *wal.File) {
	t.Helper()
	dir := t.TempDir()
	v := osvfs.New(dir)
	ctx := context.Background()

	dbPath := filepath.Join(dir, "small.db")
	df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	t.Cleanup(func() { _ = df.Close() })
	page := make([]byte, pageSize)
	_, err = df.WriteAt(ctx, page, 0)
	require.NoError(t, err)
	require.NoError(t, df.Sync(ctx, vfs.SyncFull))

	walPath := filepath.Join(dir, "small.db-wal")
	wf, err := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wf.Close() })
	w, err := wal.Open(ctx, wf, pageSize)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	wp, err := NewWithWAL(df, pageSize, 0, WriteOpts{WAL: w})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wp.Close(ctx) })
	return wp, w
}

// TestPager_FreeListTrunkChain pops a non-first trunk that owns leaves,
// forcing the predecessor trunk's next pointer to be rewritten, and pops a
// leaf-less non-first trunk whose successor takes over.
func TestPager_FreeListTrunkChain(t *testing.T) {
	ctx := context.Background()
	wp, _ := newSmallPager(t, 512)

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	maxLeaves := 512/4 - 8 // 120 leaves per trunk
	total := 2*maxLeaves + 3
	var pages []PageNo
	for i := 0; i < total; i++ {
		pgno, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		pages = append(pages, pgno)
		buf[0] = 1
	}
	for _, p := range pages {
		require.NoError(t, tx.Free(ctx, p))
	}
	// Frees produce the chain: trunk(pages[total-2], k=1) ->
	// trunk(pages[maxLeaves], k=120) -> trunk(pages[0], k=120).
	midTrunk := pages[maxLeaves]
	lastTrunk := pages[0]

	// Pop the middle trunk (has leaves, non-first): its first leaf is
	// promoted and the first trunk's next pointer is rewritten.
	require.NoError(t, tx.popFreePageExact(ctx, midTrunk))
	require.Equal(t, pages[total-1], PageNo(tx.freelistTrunk))
	require.Equal(t, uint32(2*maxLeaves+2), tx.freelistCount)

	// Pop the last trunk: promotion rewrites a non-first predecessor again.
	require.NoError(t, tx.popFreePageExact(ctx, lastTrunk))
	require.Equal(t, uint32(2*maxLeaves+1), tx.freelistCount)
	require.NoError(t, tx.Commit(ctx))
}

// TestPager_FreeListMidTrunkNoLeaves pops a leaf-less trunk that is not
// the first in the chain: its predecessor's next pointer is rewritten to
// the successor trunk.
func TestPager_FreeListMidTrunkNoLeaves(t *testing.T) {
	ctx := context.Background()
	wp, _ := newSmallPager(t, 512)

	tx, err := wp.Begin(ctx, TxWrite)
	require.NoError(t, err)
	maxLeaves := 512/4 - 8
	var pages []PageNo
	for i := 0; i < maxLeaves+1; i++ {
		pgno, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		pages = append(pages, pgno)
		buf[0] = 1
	}
	for _, p := range pages {
		require.NoError(t, tx.Free(ctx, p))
	}
	// Chain so far: trunk(pages[maxLeaves], k=0) -> trunk(pages[0], k=120).
	trunk1 := pages[0]

	// Hand-link two extra leaf-less trunks on top: trunk3 -> trunk2 -> trunk1.
	var trunk2, trunk3 PageNo
	for i := 0; i < 2; i++ {
		pgno, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		if i == 0 {
			trunk2 = pgno
		} else {
			trunk3 = pgno
		}
		buf[0] = 1
	}
	t2, err := tx.DirtyPage(ctx, trunk2)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(t2[0:4], uint32(trunk1))
	binary.BigEndian.PutUint32(t2[4:8], 0)
	t3, err := tx.DirtyPage(ctx, trunk3)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(t3[0:4], uint32(trunk2))
	binary.BigEndian.PutUint32(t3[4:8], 0)
	page1, err := tx.DirtyPage(ctx, 1)
	require.NoError(t, err)
	tx.freelistTrunk = uint32(trunk3)
	setHeaderFreelist(page1, uint32(trunk3), tx.freelistCount)

	require.NoError(t, tx.popFreePageExact(ctx, trunk2))
	// trunk3's next pointer now skips trunk2 and points at trunk1.
	got := binary.BigEndian.Uint32(t3[0:4])
	require.Equal(t, uint32(trunk1), got)
	require.NoError(t, tx.Commit(ctx))
}
