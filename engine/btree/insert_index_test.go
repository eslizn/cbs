package btree

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// newIndexRoot allocates a fresh LeafIndex page inside tx and returns its
// pgno. Panics on failure (test helper).
func newIndexRoot(t *testing.T, ctx context.Context, tx *pager.Tx) pager.PageNo {
	t.Helper()
	pgno, raw, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, raw, uint32(pgno))
	require.NoError(t, err)
	return pgno
}

// makeIndexKey builds a record payload of (values..., rowID). Small helper
// used across tests.
func makeIndexKey(values []format.Value, rowID int64) []byte {
	full := make([]format.Value, 0, len(values)+1)
	full = append(full, values...)
	full = append(full, format.Value{Kind: format.ValueInt, Int: rowID})
	return format.EncodeRecord(full)
}

// countIndexEntries walks the index rooted at root and returns the number
// of entries the cursor emits.
func countIndexEntries(t *testing.T, ctx context.Context, p pager.Pager, root pager.PageNo) int {
	t.Helper()
	cur := NewIndexCursor(p, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	n := 0
	for cur.Valid() {
		n++
		require.NoError(t, cur.Next(ctx))
	}
	return n
}

func TestIndexInserter_SingleEntry(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)

	root := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	payload := makeIndexKey([]format.Value{{Kind: format.ValueInt, Int: 42}}, 1)
	require.NoError(t, ii.Insert(ctx, payload))
	require.NoError(t, tx.Commit(ctx))

	require.Equal(t, 1, countIndexEntries(t, ctx, wp, root))

	cur := NewIndexCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	require.True(t, cur.Valid())
	require.Equal(t, int64(42), cur.Key().Values[0].Int)
	require.Equal(t, int64(1), cur.RowID())
}

func TestIndexInserter_ManyEntries_LeafOnly(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	root := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}

	// Random-ish key order to exercise linear-scan lower_bound insertion.
	keys := []int64{42, 7, 99, 1, 23, 50, 31, 88, 64, 12, 15, 20, 33, 45, 8, 17}
	for i, k := range keys {
		payload := makeIndexKey([]format.Value{{Kind: format.ValueInt, Int: k}}, int64(i+1))
		require.NoError(t, ii.Insert(ctx, payload))
	}
	require.NoError(t, tx.Commit(ctx))

	// Cursor emits ascending order.
	cur := NewIndexCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []int64
	for cur.Valid() {
		got = append(got, cur.Key().Values[0].Int)
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, []int64{1, 7, 8, 12, 15, 17, 20, 23, 31, 33, 42, 45, 50, 64, 88, 99}, got)
}

// TestIndexInserter_SharedPrefixKeys_NearFullParent covers a regression
// where replacing an interior divider with two cells (divider + rewritten
// old cell) mis-accounted the page free space: DeleteCell leaves a dead
// gap in the middle of the content area and InsertLeafCell only appends at
// the tail, so the pre-delete room check could pass while the second
// insert hit ErrCellOverflow. Keys share a long common prefix so the
// index grows to a full multi-level interior page.
func TestIndexInserter_SharedPrefixKeys_NearFullParent(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	root := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	for i := 0; i < 3000; i++ {
		key := strings.Repeat("v", 40) + strconv.Itoa(i)
		payload := makeIndexKey([]format.Value{{Kind: format.ValueText, Bytes: []byte(key)}}, int64(i))
		require.NoError(t, ii.Insert(ctx, payload), "insert %d", i)
	}
	require.NoError(t, tx.Commit(ctx))
	require.Equal(t, 3000, countIndexEntries(t, ctx, wp, root))
}

func TestIndexInserter_LeafSplit_GrowRoot(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	root := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}

	// Wide payloads to force a leaf split within a couple hundred entries.
	// Each record's leading column is a text value ~40 bytes, so a single
	// 4 KiB page holds ~50-70 entries.
	const n = 300
	pad := bytes.Repeat([]byte("x"), 40)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("k%05d", i)
		vals := []format.Value{
			{Kind: format.ValueText, Bytes: []byte(key)},
			{Kind: format.ValueText, Bytes: pad},
		}
		payload := makeIndexKey(vals, int64(i+1))
		if err := ii.Insert(ctx, payload); err != nil {
			t.Fatalf("Insert i=%d failed: %v", i, err)
		}
	}
	require.NoError(t, tx.Commit(ctx))

	// Root should now be InteriorIndex (grow triggered).
	rawRoot, err := wp.ReadPage(ctx, root)
	require.NoError(t, err)
	bt, err := format.DecodeBTreePage(rawRoot, uint32(root), 0)
	require.NoError(t, err)
	require.Equal(t, format.InteriorIndex, bt.Type, "root should have grown to interior")

	require.Equal(t, n, countIndexEntries(t, ctx, wp, root))

	// Ordering preserved.
	cur := NewIndexCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var last string
	first := true
	for cur.Valid() {
		v := string(cur.Key().Values[0].Bytes)
		if !first {
			require.Less(t, last, v, "index must emit ascending keys")
		}
		last = v
		first = false
		require.NoError(t, cur.Next(ctx))
	}
}

func TestIndexInserter_TwoLevelSplit(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	root := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}

	// Enough entries that we split once, then keep going and split again on
	// one of the child leaves. 800 entries * ~50 bytes each ≈ 12 leaf pages
	// worth on 4 KiB — should exercise placeDividerOnParentIndex once.
	const n = 800
	pad := bytes.Repeat([]byte("y"), 30)
	// M4.13: the multi-level split path handles parent-full by splitting
	// recursively. All 800 rows must insert (no ErrParentFull).
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("k%06d", i)
		vals := []format.Value{
			{Kind: format.ValueText, Bytes: []byte(key)},
			{Kind: format.ValueText, Bytes: pad},
		}
		payload := makeIndexKey(vals, int64(i+1))
		require.NoError(t, ii.Insert(ctx, payload), "insert i=%d", i)
	}
	require.NoError(t, tx.Commit(ctx))

	require.Equal(t, n, countIndexEntries(t, ctx, wp, root))

	cur := NewIndexCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var last string
	first := true
	for cur.Valid() {
		v := string(cur.Key().Values[0].Bytes)
		if !first {
			require.Less(t, last, v)
		}
		last = v
		first = false
		require.NoError(t, cur.Next(ctx))
	}
}

func TestIndexInserter_LargePayload_Overflow(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	root := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}

	// Payload big enough to require overflow on a LeafIndex cell.
	big := bytes.Repeat([]byte{0xAB}, 8000)
	vals := []format.Value{
		{Kind: format.ValueBlob, Bytes: big},
	}
	payload := makeIndexKey(vals, 1)
	require.NoError(t, ii.Insert(ctx, payload))
	require.NoError(t, tx.Commit(ctx))

	cur := NewIndexCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	require.True(t, cur.Valid())
	require.Equal(t, big, cur.Key().Values[0].Bytes)
	require.Equal(t, int64(1), cur.RowID())
}

func TestIndexDeleter_RemovesEntry(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	root := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}

	for i := int64(1); i <= 5; i++ {
		payload := makeIndexKey([]format.Value{{Kind: format.ValueInt, Int: i * 10}}, i)
		require.NoError(t, ii.Insert(ctx, payload))
	}

	// Delete the middle entry.
	del := &IndexDeleter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	target := makeIndexKey([]format.Value{{Kind: format.ValueInt, Int: 30}}, 3)
	require.NoError(t, del.Delete(ctx, target))
	require.NoError(t, tx.Commit(ctx))

	// Verify remaining entries.
	cur := NewIndexCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []int64
	for cur.Valid() {
		got = append(got, cur.Key().Values[0].Int)
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, []int64{10, 20, 40, 50}, got)
}

func TestIndexDeleter_MissingIsNoop(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	root := newIndexRoot(t, ctx, tx)

	del := &IndexDeleter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	target := makeIndexKey([]format.Value{{Kind: format.ValueInt, Int: 999}}, 1)
	require.NoError(t, del.Delete(ctx, target)) // empty tree
	require.NoError(t, tx.Commit(ctx))
}
