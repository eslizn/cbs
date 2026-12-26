package btree

import (
	"bytes"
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

func TestSplittingInserter_ThreeWayLeafSplitRoot(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	p1 := bytes.Repeat([]byte("A"), 1900)
	p2 := bytes.Repeat([]byte("B"), 3000)
	p3 := bytes.Repeat([]byte("C"), 1900)

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize}
	require.NoError(t, in.Insert(ctx, 1, p1))
	require.NoError(t, in.Insert(ctx, 3, p3))
	// Inserting 3000B between two 1900B inline cells cannot fit in a 2-way split.
	require.NoError(t, in.Insert(ctx, 2, p2))
	require.NoError(t, tx.Commit(ctx))

	want := map[int64][]byte{1: p1, 2: p2, 3: p3}
	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var gotIDs []int64
	for cur.Valid() {
		id := cur.RowID()
		gotIDs = append(gotIDs, id)
		require.Equal(t, want[id], cur.Payload(), "payload mismatch for rowID %d", id)
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, []int64{1, 2, 3}, gotIDs)
	for id, pay := range want {
		require.NoError(t, cur.SeekRowID(ctx, id))
		require.True(t, cur.Valid())
		require.Equal(t, id, cur.RowID())
		require.Equal(t, pay, cur.Payload())
	}
}

func TestSplittingInserter_ThreeWayLeafSplitNonRootAndFullParent(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize}

	want := make(map[int64][]byte)
	insert := func(id int64, pay []byte) {
		t.Helper()
		require.NoError(t, in.Insert(ctx, id, pay))
		want[id] = pay
	}

	// Fill root interior page until it cannot accept another divider cell.
	// Using pairs of 1900B cells ensures leaves hold two 1900B rows so inserting
	// a 3000B row between them forces a 3-way split.
	for i := int64(1); i <= 1000; i++ {
		id1 := i * 10
		id2 := i*10 + 4
		insert(id1, bytes.Repeat([]byte{byte(i)}, 1900))
		insert(id2, bytes.Repeat([]byte{byte(i + 7)}, 1900))

		raw, rErr := tx.AsReader().ReadPage(ctx, root)
		require.NoError(t, rErr)
		bt, dErr := format.DecodeBTreePage(raw, uint32(root), 0)
		require.NoError(t, dErr)
		if bt.Type != format.InteriorTable {
			continue
		}
		pb := format.LoadPageBuilder(bt, raw)
		// Wait until root is full (cannot fit a worst-case 12-byte divider + 2-byte ptr).
		if pb.FreeSpace() < 14 {
			// Verify we have a 2-cell leaf under root holding [r0, r1] of 1900B each.
			foundTarget := false
			for ci := 0; ci < int(bt.CellCount); ci++ {
				cb, cErr := bt.CellSlice(ci)
				require.NoError(t, cErr)
				ic, _, decErr := format.DecodeTableInteriorCell(cb)
				require.NoError(t, decErr)
				lraw, lrErr := tx.AsReader().ReadPage(ctx, pager.PageNo(ic.LeftChild))
				require.NoError(t, lrErr)
				lbt, ldErr := format.DecodeBTreePage(lraw, ic.LeftChild, 0)
				require.NoError(t, ldErr)
				if lbt.Type != format.LeafTable || lbt.CellCount != 2 {
					continue
				}
				c0b, _ := lbt.CellSlice(0)
				c1b, _ := lbt.CellSlice(1)
				c0, _, _ := format.DecodeTableLeafCell(c0b, insTestPageSize, 0)
				c1, _, _ := format.DecodeTableLeafCell(c1b, insTestPageSize, 0)
				if c1.RowID-c0.RowID >= 2 {
					midID := c0.RowID + 1
					insert(midID, bytes.Repeat([]byte("M"), 3000))
					foundTarget = true
					break
				}
			}
			require.True(t, foundTarget, "expected a 2-cell leaf under full root interior page")
			break
		}
	}
	require.NoError(t, tx.Commit(ctx))

	// Full scan must return every inserted row in strict ascending order with exact payload.
	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	count := 0
	prev := int64(0)
	for cur.Valid() {
		id := cur.RowID()
		require.Greater(t, id, prev)
		prev = id
		exp, ok := want[id]
		require.True(t, ok, "unexpected rowID %d", id)
		require.Equal(t, exp, cur.Payload(), "payload mismatch for rowID %d", id)
		count++
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, len(want), count)

	// Spot-check seeks including the newly inserted middle row.
	for id, exp := range want {
		if id%10 == 1 || id == 10 || id == prev {
			require.NoError(t, cur.SeekRowID(ctx, id))
			require.True(t, cur.Valid())
			require.Equal(t, id, cur.RowID())
			require.Equal(t, exp, cur.Payload())
		}
	}
}

func TestSplittingInserter_ThreeWayLeafSplitWithOverflowCells(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	// For 4096B pages, PayloadSplit(5981) -> inline=1889B, overflow=4092B (1 page),
	// and PayloadSplit(7081) -> inline=2989B, overflow=4092B (1 page).
	pLeft := bytes.Repeat([]byte("L"), 5981)
	pMid := bytes.Repeat([]byte("M"), 3000)
	pRight := bytes.Repeat([]byte("R"), 5981)
	pMidOv := bytes.Repeat([]byte("O"), 7081)

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize}
	require.NoError(t, in.Insert(ctx, 10, pLeft))
	require.NoError(t, in.Insert(ctx, 30, pRight))
	// 3-way split moving overflow cell 30 to a new sibling page.
	require.NoError(t, in.Insert(ctx, 20, pMid))

	// Also test a 3-way split where the newly inserted middle cell itself overflows.
	require.NoError(t, in.Insert(ctx, 100, bytes.Repeat([]byte("X"), 1900)))
	require.NoError(t, in.Insert(ctx, 120, bytes.Repeat([]byte("Z"), 5981)))
	require.NoError(t, in.Insert(ctx, 110, pMidOv))
	require.NoError(t, tx.Commit(ctx))

	want := map[int64][]byte{
		10:  pLeft,
		20:  pMid,
		30:  pRight,
		100: bytes.Repeat([]byte("X"), 1900),
		110: pMidOv,
		120: bytes.Repeat([]byte("Z"), 5981),
	}
	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var gotIDs []int64
	for cur.Valid() {
		id := cur.RowID()
		gotIDs = append(gotIDs, id)
		require.Equal(t, want[id], cur.Payload(), "payload mismatch for rowID %d", id)
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, []int64{10, 20, 30, 100, 110, 120}, gotIDs)
}
