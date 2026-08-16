package btree

import (
	"bytes"
	"context"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

const insTestPageSize = 4096

// newWriteTestEnv creates: a tmp dir, an empty 1-page main db (where page 1
// is a fresh LeafTable b-tree root for our test "table"), and a WAL on top.
// Returns the WriteablePager + cleanup.
func newWriteTestEnv(t *testing.T) (*pager.WriteablePager, *wal.File, func()) {
	t.Helper()
	dir := t.TempDir()
	v := osvfs.New(dir)
	ctx := context.Background()

	// Main db: one page, initialised as empty LeafTable root.
	dbPath := filepath.Join(dir, "main.db")
	df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	page := make([]byte, insTestPageSize)
	pb, err := format.NewLeafPage(format.LeafTable, page, 1)
	require.NoError(t, err)
	_ = pb
	_, err = df.WriteAt(ctx, page, 0)
	require.NoError(t, err)
	require.NoError(t, df.Sync(ctx, vfs.SyncFull))

	// WAL.
	wf, err := v.Open(ctx, filepath.Join(dir, "main.db-wal"), vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	w, err := wal.Open(ctx, wf, insTestPageSize)
	require.NoError(t, err)

	wp, err := pager.NewWithWAL(df, insTestPageSize, 0, pager.WriteOpts{WAL: w})
	require.NoError(t, err)

	return wp, w, func() {
		wp.Close(ctx)
		w.Close()
		wf.Close()
	}
}

func TestInserter_SingleRow(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)

	in := &Inserter{Tx: tx, RootPage: 1, PageSize: insTestPageSize, Reserved: 0}
	require.NoError(t, in.Insert(ctx, 1, []byte("hello")))
	require.NoError(t, tx.Commit(ctx))

	// Read via cursor.
	cur := NewTableCursor(wp, 1)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	require.True(t, cur.Valid())
	require.Equal(t, int64(1), cur.RowID())
	require.Equal(t, []byte("hello"), cur.Payload())
	require.NoError(t, cur.Next(ctx))
	require.False(t, cur.Valid())
}

func TestInserter_ManyRowsSorted(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	in := &Inserter{Tx: tx, RootPage: 1, PageSize: insTestPageSize, Reserved: 0}

	// Insert 50 small rows in random-ish order to exercise the binary
	// search path.
	rowOrder := []int64{42, 7, 99, 1, 23, 50, 31, 88, 64, 12,
		15, 20, 33, 45, 8, 17, 41, 56, 73, 90,
		3, 4, 5, 6, 10, 11, 13, 14, 16, 19,
		21, 22, 25, 26, 27, 28, 29, 30, 32, 34,
		35, 36, 37, 38, 39, 40, 100, 80, 70, 60}
	for _, id := range rowOrder {
		require.NoError(t, in.Insert(ctx, id, []byte{0xAA}))
	}
	require.NoError(t, tx.Commit(ctx))

	// Cursor must yield ascending rowIDs.
	cur := NewTableCursor(wp, 1)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	prev := int64(0)
	count := 0
	for cur.Valid() {
		id := cur.RowID()
		require.Greater(t, id, prev)
		prev = id
		count++
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, len(rowOrder), count)
}

func TestInserter_UniqueViolation(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &Inserter{Tx: tx, RootPage: 1, PageSize: insTestPageSize, Reserved: 0}
	require.NoError(t, in.Insert(ctx, 5, []byte("a")))
	err := in.Insert(ctx, 5, []byte("b"))
	require.ErrorIs(t, err, ErrUniqueViolation)
	require.NoError(t, tx.Rollback())
}

func TestInserter_PageFullReturnsError(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &Inserter{Tx: tx, RootPage: 1, PageSize: insTestPageSize, Reserved: 0}

	// Insert 1KB rows until the page rejects.
	bigPayload := make([]byte, 1000)
	for i := range bigPayload {
		bigPayload[i] = 0xCC
	}
	var lastErr error
	for i := int64(1); i < 100; i++ {
		err := in.Insert(ctx, i, bigPayload)
		if err != nil {
			lastErr = err
			break
		}
	}
	require.ErrorIs(t, lastErr, ErrPageFull)
	require.NoError(t, tx.Rollback())
}

func TestDeleter_BasicRoundTrip(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &Inserter{Tx: tx, RootPage: 1, PageSize: insTestPageSize, Reserved: 0}
	for _, id := range []int64{1, 2, 3, 4, 5} {
		require.NoError(t, in.Insert(ctx, id, []byte{byte(id)}))
	}
	de := &Deleter{Tx: tx, RootPage: 1, PageSize: insTestPageSize, Reserved: 0}
	require.NoError(t, de.Delete(ctx, 3))
	require.NoError(t, tx.Commit(ctx))

	cur := NewTableCursor(wp, 1)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []int64
	for cur.Valid() {
		got = append(got, cur.RowID())
		require.NoError(t, cur.Next(ctx))
	}
	require.Equal(t, []int64{1, 2, 4, 5}, got)
}

func TestDeleter_NonexistentRowIDIsNoop(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	de := &Deleter{Tx: tx, RootPage: 1, PageSize: insTestPageSize, Reserved: 0}
	require.NoError(t, de.Delete(ctx, 999))
	require.NoError(t, tx.Commit(ctx))
}

func TestInserter_PersistsAcrossCloseReopen(t *testing.T) {
	dir := t.TempDir()
	v := osvfs.New(dir)
	ctx := context.Background()

	dbPath := filepath.Join(dir, "main.db")
	walPath := filepath.Join(dir, "main.db-wal")

	// First session: create empty leaf root + insert 5 rows + commit.
	{
		df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite|vfs.OpenCreate)
		require.NoError(t, err)
		page := make([]byte, insTestPageSize)
		_, err = format.NewLeafPage(format.LeafTable, page, 1)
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
		in := &Inserter{Tx: tx, RootPage: 1, PageSize: insTestPageSize, Reserved: 0}
		for _, id := range []int64{10, 20, 30, 40, 50} {
			require.NoError(t, in.Insert(ctx, id, []byte("X")))
		}
		require.NoError(t, tx.Commit(ctx))
		wp.Close(ctx)
		w.Close()
		wf.Close()
	}

	// Second session: reopen + cursor scan -> still see all 5 rows (via
	// WAL recovery on Open).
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
		require.Equal(t, uint32(1), w.MxFrame(), "single committed tx => exactly one valid frame chain")

		wp, err := pager.NewWithWAL(df, insTestPageSize, 0, pager.WriteOpts{WAL: w})
		require.NoError(t, err)

		cur := NewTableCursor(wp, 1)
		defer cur.Close()
		require.NoError(t, cur.First(ctx))
		var got []int64
		for cur.Valid() {
			got = append(got, cur.RowID())
			require.NoError(t, cur.Next(ctx))
		}
		require.Equal(t, []int64{10, 20, 30, 40, 50}, got)
	}
}

func TestDeleter_LazyMergeLeaves(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize}
	// ~300 small rows fill several leaves.
	for i := int64(1); i <= 300; i++ {
		require.NoError(t, in.Insert(ctx, i, []byte("abcdefghij")))
	}
	require.NoError(t, tx.Commit(ctx))

	// Empty the first leaves: each underflowing leaf triggers the lazy
	// merge path, which relocates its cells into a sibling and removes
	// the emptied leaf from the parent.
	tx2, _ := wp.Begin(ctx, pager.TxWrite)
	de := &Deleter{Tx: tx2, RootPage: root, PageSize: insTestPageSize}
	for i := int64(1); i <= 180; i++ {
		require.NoError(t, de.Delete(ctx, i))
	}
	require.NoError(t, tx2.Commit(ctx))

	// All remaining rows visible exactly once, in ascending order.
	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []int64
	for cur.Valid() {
		got = append(got, cur.RowID())
		require.NoError(t, cur.Next(ctx))
	}
	require.Len(t, got, 120)
	for i, id := range got {
		require.Equal(t, int64(181+i), id)
	}
}

// TestDeleter_TailRangeMergeRightmost is a regression test for the lazy
// leaf merge when the deleted leaf is the parent's rightmost child: the
// merged subtree must be reachable through exactly one pointer. The old
// code kept the last divider cell AND set RightMost to the same sibling,
// so the merged page was referenced twice and every surviving row in it
// appeared twice in the cursor output.
func TestDeleter_TailRangeMergeRightmost(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	const n = 3000
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize}
	// 64-byte payloads force many leaves (and interior pages) so the tail
	// deletion crosses several rightmost leaves.
	payload := bytes.Repeat([]byte("abcdefgh"), 8)
	for i := int64(1); i <= n; i++ {
		require.NoError(t, in.Insert(ctx, i, payload))
	}
	require.NoError(t, tx.Commit(ctx))

	// Delete a long tail range (rows 1001..n). Every rightmost leaf that
	// underflows merges into its left sibling through the
	// siblingIsRightMost path.
	tx2, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	de := &Deleter{Tx: tx2, RootPage: root, PageSize: insTestPageSize}
	for i := int64(1001); i <= n; i++ {
		require.NoError(t, de.Delete(ctx, i))
	}
	require.NoError(t, tx2.Commit(ctx))

	// Exactly rows 1..1000 must remain, each exactly once, ascending.
	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []int64
	for cur.Valid() {
		got = append(got, cur.RowID())
		require.NoError(t, cur.Next(ctx))
	}
	require.Len(t, got, 1000)
	for i, id := range got {
		require.Equal(t, int64(i+1), id)
	}
}
func TestSplittingInserter_UpsertReplacesRow(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize}
	require.NoError(t, in.Insert(ctx, 1, []byte("first")))
	// Replacing an existing row must succeed and keep a single cell.
	require.NoError(t, in.Upsert(ctx, 1, []byte("second")))
	require.NoError(t, tx.Commit(ctx))

	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	require.True(t, cur.Valid())
	require.Equal(t, int64(1), cur.RowID())
	require.Equal(t, []byte("second"), cur.Payload())
	require.NoError(t, cur.Next(ctx))
	require.False(t, cur.Valid())
}

// TestSplittingInserter_UpdateStyleDeleteReinsert exercises the UPDATE
// write pattern: rows are deleted and re-inserted through the same
// Deleter + SplittingInserter instances. Regression: the inserter's
// descent fast path and cached PageBuilder must not reuse state from
// before the delete (rows landed in the wrong leaf / silently
// undelatable rowids).
func TestSplittingInserter_UpdateStyleDeleteReinsert(t *testing.T) {
	wp, _, root, cleanup := newSplitTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &SplittingInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize}
	de := &Deleter{Tx: tx, RootPage: root, PageSize: insTestPageSize}
	// ~400 rows to force a multi-leaf tree.
	for i := int64(1); i <= 400; i++ {
		require.NoError(t, in.Insert(ctx, i, []byte("abcdefghij")))
	}
	// UPDATE-style rewrite: delete + re-insert every third row.
	for i := int64(3); i <= 399; i += 3 {
		require.NoError(t, de.Delete(ctx, i))
		require.NoError(t, in.Insert(ctx, i, []byte("jihgfedcba")))
	}
	require.NoError(t, tx.Commit(ctx))

	// Every rowid must still resolve through the descenders: delete a
	// sample of previously-rewritten rows and verify they actually go away.
	tx2, _ := wp.Begin(ctx, pager.TxWrite)
	de2 := &Deleter{Tx: tx2, RootPage: root, PageSize: insTestPageSize}
	for _, id := range []int64{117, 120, 222, 223, 399} {
		require.NoError(t, de2.Delete(ctx, id))
	}
	require.NoError(t, tx2.Commit(ctx))

	cur := NewTableCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []int64
	for cur.Valid() {
		got = append(got, cur.RowID())
		require.NoError(t, cur.Next(ctx))
	}
	require.Len(t, got, 395)
	gone := map[int64]bool{117: true, 120: true, 222: true, 223: true, 399: true}
	for _, id := range got {
		if gone[id] {
			t.Fatalf("row %d should have been deleted", id)
		}
	}
}
