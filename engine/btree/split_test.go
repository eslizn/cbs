package btree

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

// newSplitTestEnv creates a 2-page db: page 1 reserved (zero / placeholder
// for SQLite header), page 2 = empty LeafTable root for our test table.
// This ensures the b-tree can grow its root because root != page 1.
func newSplitTestEnv(t *testing.T) (*pager.WriteablePager, *wal.File, pager.PageNo, func()) {
	t.Helper()
	dir := t.TempDir()
	v := osvfs.New(dir)
	ctx := context.Background()

	df, err := v.Open(ctx, filepath.Join(dir, "main.db"), vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	// Two pages: page 1 = blank, page 2 = empty LeafTable root.
	page := make([]byte, insTestPageSize*2)
	pb, err := format.NewLeafPage(format.LeafTable, page[insTestPageSize:], 2)
	require.NoError(t, err)
	_ = pb
	_, err = df.WriteAt(ctx, page, 0)
	require.NoError(t, err)
	require.NoError(t, df.Sync(ctx, vfs.SyncFull))

	wf, err := v.Open(ctx, filepath.Join(dir, "main.db-wal"), vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	w, err := wal.Open(ctx, wf, insTestPageSize)
	require.NoError(t, err)

	wp, err := pager.NewWithWAL(df, insTestPageSize, 0, pager.WriteOpts{WAL: w})
	require.NoError(t, err)
	return wp, w, 2, func() {
		wp.Close(ctx)
		w.Close()
		wf.Close()
	}
}

func TestSplittingInserter_FewRowsNoSplit(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize}
	for _, id := range []int64{1, 2, 3, 4, 5} {
		require.NoError(t, in.Insert(ctx, id, []byte{byte(id)}))
	}
	require.NoError(t, tx.Commit(ctx))

	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []int64
	for cur.Valid() {
		got = append(got, cur.RowID())
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, []int64{1, 2, 3, 4, 5}, got)
}

func TestSplittingInserter_TriggersSplit(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize}

	// 200 rows of 30-byte payload each => well over a single 4 KiB leaf,
	// forcing root grow + leaf split.
	payload := make([]byte, 30)
	for i := range payload {
		payload[i] = 0xAA
	}
	const N = 200
	for i := int64(1); i <= N; i++ {
		require.NoError(t, in.Insert(ctx, i, payload))
	}
	require.NoError(t, tx.Commit(ctx))

	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []int64
	for cur.Valid() {
		got = append(got, cur.RowID())
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, N, len(got))
	for i, id := range got {
		require.Equal(t, int64(i+1), id, "rowID at index %d", i)
	}
}

func TestSplittingInserter_OutOfOrderInsertion(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize}

	payload := make([]byte, 50)
	// Insert 200 rows in reverse order to stress split + descent.
	for i := int64(200); i >= 1; i-- {
		require.NoError(t, in.Insert(ctx, i, payload))
	}
	require.NoError(t, tx.Commit(ctx))

	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	count := 0
	prev := int64(0)
	for cur.Valid() {
		id := cur.RowID()
		require.Greater(t, id, prev, "ordering broken at idx=%d", count)
		prev = id
		count++
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, 200, count)
}

func TestSplittingInserter_MultiTransactionPersistence(t *testing.T) {
	wp, w, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	// Tx 1: insert rows 1..50.
	tx1, _ := wp.Begin(ctx, pager.TxWrite)
	in := &SplittingInserter{Tx: tx1, RootPage: root, PageSize: insTestPageSize}
	for i := int64(1); i <= 50; i++ {
		require.NoError(t, in.Insert(ctx, i, []byte("v1")))
	}
	require.NoError(t, tx1.Commit(ctx))
	require.Equal(t, uint32(1), w.MxFrame())

	// Tx 2: insert rows 51..150 (forcing split if cells are big enough).
	tx2, _ := wp.Begin(ctx, pager.TxWrite)
	in2 := &SplittingInserter{Tx: tx2, RootPage: root, PageSize: insTestPageSize}
	bigPayload := make([]byte, 50)
	for i := int64(51); i <= 150; i++ {
		require.NoError(t, in2.Insert(ctx, i, bigPayload))
	}
	require.NoError(t, tx2.Commit(ctx))
	require.GreaterOrEqual(t, w.MxFrame(), uint32(2))

	// All 150 rows visible.
	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	count := 0
	for cur.Valid() {
		count++
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, 150, count)
}

func TestSplittingInserter_AfterReopenSeesAllRows(t *testing.T) {
	dir := t.TempDir()
	v := osvfs.New(dir)
	ctx := context.Background()

	dbPath := filepath.Join(dir, "main.db")
	walPath := filepath.Join(dir, "main.db-wal")

	// First session: build db, open, write 200 rows in single tx, commit, close.
	{
		df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite|vfs.OpenCreate)
		require.NoError(t, err)
		page := make([]byte, insTestPageSize*2)
		_, err = format.NewLeafPage(format.LeafTable, page[insTestPageSize:], 2)
		require.NoError(t, err)
		_, err = df.WriteAt(ctx, page, 0)
		require.NoError(t, err)
		require.NoError(t, df.Sync(ctx, vfs.SyncFull))

		wf, err := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate)
		require.NoError(t, err)
		w, err := wal.Open(ctx, wf, insTestPageSize)
		require.NoError(t, err)
		wp, err := pager.NewWithWAL(df, insTestPageSize, 0, pager.WriteOpts{WAL: w})
		require.NoError(t, err)

		tx, _ := wp.Begin(ctx, pager.TxWrite)
		in := &SplittingInserter{Tx: tx, RootPage: 2, PageSize: insTestPageSize}
		payload := make([]byte, 40)
		for i := int64(1); i <= 200; i++ {
			require.NoError(t, in.Insert(ctx, i, payload))
		}
		require.NoError(t, tx.Commit(ctx))
		wp.Close(ctx)
		w.Close()
		wf.Close()
	}

	// Second session: reopen, scan, expect 200 rows in order.
	{
		df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite)
		require.NoError(t, err)
		defer df.Close()
		wf, err := v.Open(ctx, walPath, vfs.OpenReadWrite)
		require.NoError(t, err)
		defer wf.Close()
		w, err := wal.Open(ctx, wf, insTestPageSize)
		require.NoError(t, err)
		defer w.Close()
		wp, err := pager.NewWithWAL(df, insTestPageSize, 0, pager.WriteOpts{WAL: w})
		require.NoError(t, err)

		cur := NewTableCursor(wp, 2)
		defer cur.Close()
		require.NoError(t, cur.First(ctx))
		got := 0
		prev := int64(0)
		for cur.Valid() {
			require.Greater(t, cur.RowID(), prev)
			prev = cur.RowID()
			got++
			require.NoError(t, cur.Next(ctx))
		}
		require.Equal(t, 200, got)
		require.Equal(t, int64(200), prev)
	}
}
