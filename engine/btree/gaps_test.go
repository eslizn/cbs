package btree

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// bigTextValue returns a TEXT value long enough to overflow a 4 KiB page.
func bigTextValue(prefix string, n int) format.Value {
	return format.Value{Kind: format.ValueText, Bytes: []byte(prefix + strings.Repeat("x", n))}
}

// TestBtreeGaps_TableOverflowDelete inserts rows with 16 KiB payloads
// (overflow chains) and deletes a subset, driving freeOverflowChain and
// the table deletion rebalance paths.
func TestBtreeGaps_TableOverflowDelete(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	payload := make([]byte, 16*1024)
	for i := range payload {
		payload[i] = byte(i)
	}
	for i := int64(1); i <= 10; i++ {
		require.NoError(t, in.Insert(ctx, i, payload))
	}
	de := &Deleter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	for i := int64(2); i <= 8; i += 2 {
		require.NoError(t, de.Delete(ctx, i))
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
	require.Equal(t, []int64{1, 3, 5, 7, 9, 10}, got)
}

// TestBtreeGaps_IndexOverflowInsertDelete inserts and deletes index keys
// whose text payload overflows the leaf, driving index overflow chains
// and the index deletion rebalance + free paths.
func TestBtreeGaps_IndexOverflowInsertDelete(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	root := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	for i := int64(1); i <= 24; i++ {
		key := bigTextValue(fmt.Sprintf("%05d-", i), 6000)
		require.NoError(t, ii.Insert(ctx, makeIndexKey([]format.Value{key}, i)))
	}
	del := &IndexDeleter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	for i := int64(2); i <= 24; i += 2 {
		key := bigTextValue(fmt.Sprintf("%05d-", i), 6000)
		require.NoError(t, del.Delete(ctx, makeIndexKey([]format.Value{key}, i)))
	}
	require.NoError(t, tx.Commit(ctx))

	require.Equal(t, 12, countIndexEntries(t, ctx, wp, root))
}

// TestBtreeGaps_IndexRootGrowOverflow drives the index root-grow path
// with divider keys that themselves overflow into chains.
func TestBtreeGaps_IndexRootGrowOverflow(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	root := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	for i := int64(1); i <= 60; i++ {
		key := bigTextValue(fmt.Sprintf("%05d-", i), 6000)
		require.NoError(t, ii.Insert(ctx, makeIndexKey([]format.Value{key}, i)))
	}
	require.NoError(t, tx.Commit(ctx))
	require.Equal(t, 60, countIndexEntries(t, ctx, wp, root))
}

// TestBtreeGaps_SplittingAscendingOverflow exercises the SplittingInserter
// ascending fast path with overflow payloads, then forces a stale-cache
// rebuild by deleting a row before further ascending inserts.
func TestBtreeGaps_SplittingAscendingOverflow(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	payload := make([]byte, 8*1024)
	for i := range payload {
		payload[i] = 0xBB
	}
	for i := int64(1); i <= 30; i++ {
		require.NoError(t, in.Insert(ctx, i, payload))
	}
	// Delete a row, then continue ascending inserts: the cached page
	// builder's cell count no longer matches, forcing a rebuild.
	de := &Deleter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	require.NoError(t, de.Delete(ctx, 15))
	for i := int64(31); i <= 40; i++ {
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
	require.Equal(t, 39, len(got))
}

// TestBtreeGaps_SplittingFastPath drives the SplittingInserter ascending
// fast path: small payloads keep several rows in one leaf so the cached
// PageBuilder is reused, then a mid-stream delete forces the stale-cache
// rebuild (cell count mismatch) before further ascending inserts.
func TestBtreeGaps_SplittingFastPath(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	for i := int64(1); i <= 80; i++ {
		payload := []byte(fmt.Sprintf("row-%03d-%s", i, strings.Repeat("x", 40)))
		require.NoError(t, in.Insert(ctx, i, payload))
	}
	// Delete a row, then keep ascending: the cached builder's cell count
	// no longer matches the page and must be rebuilt.
	de := &Deleter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	require.NoError(t, de.Delete(ctx, 40))
	for i := int64(81); i <= 90; i++ {
		payload := []byte(fmt.Sprintf("row-%03d-%s", i, strings.Repeat("x", 40)))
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
	require.Equal(t, 89, len(got))
}

// TestBtreeGaps_SplittingFastPathOverflow drives the ascending fast path
// with payloads that spill into overflow chains while still leaving room
// for several rows in one leaf.
func TestBtreeGaps_SplittingFastPathOverflow(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	payload := make([]byte, 1500)
	for i := range payload {
		payload[i] = byte(i)
	}
	for i := int64(1); i <= 12; i++ {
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
	require.Equal(t, 12, len(got))
}

// TestBtreeGaps_PlainInserterInteriorDescend grows a multi-level table
// tree with the split-aware inserter, then uses the plain Inserter so its
// interior-page descent branch runs.
func TestBtreeGaps_PlainInserterInteriorDescend(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	ins := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	for i := int64(1); i <= 600; i++ {
		require.NoError(t, ins.Insert(ctx, i, []byte(fmt.Sprintf("value-%d", i))))
	}
	for i := int64(1001); i <= 1600; i++ {
		require.NoError(t, ins.Insert(ctx, i, []byte(fmt.Sprintf("value-%d", i))))
	}
	plain := &Inserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	// A rowID below the root's first divider exercises the left-branch
	// descent; the tail row exercises the rightmost fallback.
	require.NoError(t, plain.Insert(ctx, 701, []byte("value-701")))
	require.NoError(t, plain.Insert(ctx, 1601, []byte("value-1601")))
	require.NoError(t, tx.Commit(ctx))

	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	n := 0
	for cur.Valid() {
		n++
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, 1202, n)
}

// TestBtreeGaps_SplitMiddleLeaf frees a middle leaf and refills it past
// capacity so a split fires when the old leaf is not the parent's
// rightmost child (case B divider placement).
func TestBtreeGaps_SplitMiddleLeaf(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	// Build a multi-level tree; the rightmost leaf holds the top range.
	for i := int64(1); i <= 600; i++ {
		require.NoError(t, in.Insert(ctx, i, []byte(fmt.Sprintf("r-%d", i))))
	}
	// Free a middle leaf, then refill it past capacity: its split routes
	// through the parent's non-rightmost cell replacement path.
	de := &Deleter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	for i := int64(101); i <= 400; i++ {
		require.NoError(t, de.Delete(ctx, i))
	}
	// Refill the freed range with much larger payloads so the middle
	// leaves exceed capacity and split while the top leaf stays put.
	for i := int64(101); i <= 400; i++ {
		payload := []byte(strings.Repeat("x", 200) + fmt.Sprintf("-%d", i))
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
	require.Equal(t, 600, len(got))
}

// TestBtreeGaps_IndexEmptyInteriorDescend drives IndexCursor descent
// through an InteriorIndex page with zero cells but a rightmost child.
func TestBtreeGaps_IndexEmptyInteriorDescend(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	leafRoot := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: leafRoot, PageSize: insTestPageSize, Reserved: 0}
	for i := int64(1); i <= 5; i++ {
		key := fmt.Sprintf("k%03d", i)
		require.NoError(t, ii.Insert(ctx, makeIndexKey([]format.Value{
			{Kind: format.ValueText, Bytes: []byte(key)},
		}, i)))
	}
	// Build an InteriorIndex root with no cells that points at the leaf.
	interiorPgno, raw, err := tx.Allocate(ctx)
	require.NoError(t, err)
	pb, err := newInteriorPage(format.InteriorIndex, raw, uint32(interiorPgno))
	require.NoError(t, err)
	require.NoError(t, pb.SetRightMost(uint32(leafRoot)))
	require.NoError(t, tx.Commit(ctx))

	cur := NewIndexCursor(wp, interiorPgno)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []format.Record
	for cur.Valid() {
		got = append(got, cur.Key())
		require.NoError(t, cur.Next(ctx))
	}
	require.Len(t, got, 5)
}

// TestBtreeGaps_TableCursorZeroRightmost drives TableCursor Seek and Last
// through an interior table page whose rightmost pointer is zero.
func TestBtreeGaps_TableCursorZeroRightmost(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	dirty, err := tx.DirtyPage(ctx, root)
	require.NoError(t, err)
	pb, err := newInteriorPage(format.InteriorTable, dirty, uint32(root))
	require.NoError(t, err)
	require.NoError(t, pb.SetRightMost(0))
	cw := format.EncodeTableInteriorCell(0, 100)
	require.NoError(t, pb.InsertLeafCell(0, cw.Bytes))
	require.NoError(t, tx.Commit(ctx))

	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.SeekRowID(ctx, 50))
	require.False(t, cur.Valid())
	require.NoError(t, cur.Last(ctx))
	require.False(t, cur.Valid())
}

// TestBtreeGaps_IndexInteriorRightmostZero builds an InteriorIndex root with
// one cell and a zero rightmost pointer: Next must pop the empty rightmost
// subtree and reach EOF.
func TestBtreeGaps_IndexInteriorRightmostZero(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	leafRoot := newIndexRoot(t, ctx, tx)
	keyRec := makeIndexKey([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("k000")},
	}, 1)
	ii := &IndexInserter{Tx: tx, RootPage: leafRoot, PageSize: insTestPageSize, Reserved: 0}
	require.NoError(t, ii.Insert(ctx, keyRec))

	rootPgno, raw, err := tx.Allocate(ctx)
	require.NoError(t, err)
	pb, err := newInteriorPage(format.InteriorIndex, raw, uint32(rootPgno))
	require.NoError(t, err)
	require.NoError(t, pb.SetRightMost(0))
	cw := format.EncodeIndexInteriorCell(uint32(leafRoot), uint64(len(keyRec)), keyRec, 0)
	require.NoError(t, pb.InsertLeafCell(0, cw.Bytes))
	require.NoError(t, tx.Commit(ctx))

	cur := NewIndexCursor(wp, rootPgno)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []format.Record
	for cur.Valid() {
		got = append(got, cur.Key())
		require.NoError(t, cur.Next(ctx))
	}
	require.Len(t, got, 2)
	require.True(t, cur.Eof())
}

// TestBtreeGaps_IndexInteriorEmptyChildRightmostZero builds an InteriorIndex
// root whose rightmost child is an empty interior page with a zero rightmost
// pointer: Next descends into it and must stop with EOF.
func TestBtreeGaps_IndexInteriorEmptyChildRightmostZero(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	leafRoot := newIndexRoot(t, ctx, tx)
	keyRec := makeIndexKey([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("k000")},
	}, 1)
	ii := &IndexInserter{Tx: tx, RootPage: leafRoot, PageSize: insTestPageSize, Reserved: 0}
	require.NoError(t, ii.Insert(ctx, keyRec))

	childPgno, rawChild, err := tx.Allocate(ctx)
	require.NoError(t, err)
	pbChild, err := newInteriorPage(format.InteriorIndex, rawChild, uint32(childPgno))
	require.NoError(t, err)
	require.NoError(t, pbChild.SetRightMost(0))

	rootPgno, raw, err := tx.Allocate(ctx)
	require.NoError(t, err)
	pb, err := newInteriorPage(format.InteriorIndex, raw, uint32(rootPgno))
	require.NoError(t, err)
	require.NoError(t, pb.SetRightMost(uint32(childPgno)))
	cw := format.EncodeIndexInteriorCell(uint32(leafRoot), uint64(len(keyRec)), keyRec, 0)
	require.NoError(t, pb.InsertLeafCell(0, cw.Bytes))
	require.NoError(t, tx.Commit(ctx))

	cur := NewIndexCursor(wp, rootPgno)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []format.Record
	for cur.Valid() {
		got = append(got, cur.Key())
		require.NoError(t, cur.Next(ctx))
	}
	require.Len(t, got, 2)
	require.True(t, cur.Eof())
}
