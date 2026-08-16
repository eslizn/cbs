package btree

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// collectIndexRecords scans the index in in-order emission order and
// returns every record.
func collectIndexRecords(t *testing.T, ctx context.Context, p pager.Pager, root pager.PageNo) []format.Record {
	t.Helper()
	cur := NewIndexCursor(p, root)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	var got []format.Record
	for cur.Valid() {
		got = append(got, cur.Key())
		require.NoError(t, cur.Next(ctx))
	}
	return got
}

// firstDividerRecord returns the full payload record of the first
// InteriorIndex divider cell found (a lifted key), or nil for a leaf root.
func firstDividerRecord(t *testing.T, ctx context.Context, p pager.Pager, root pager.PageNo, pageSize, reserved uint32) []byte {
	t.Helper()
	pgno := root
	for {
		raw, err := p.ReadPage(ctx, pgno)
		require.NoError(t, err)
		bt, err := format.DecodeBTreePage(raw, uint32(pgno), 0)
		require.NoError(t, err)
		if bt.Type == format.LeafIndex {
			return nil
		}
		require.Equal(t, format.InteriorIndex, bt.Type)
		cellBuf, err := bt.CellSlice(0)
		require.NoError(t, err)
		cell, _, err := format.DecodeIndexInteriorCell(cellBuf, pageSize, reserved)
		require.NoError(t, err)
		full, err := format.AssemblePayload(
			func(pg uint32) ([]byte, error) { return p.ReadPage(ctx, pager.PageNo(pg)) },
			cell.InlinePayload, cell.OverflowFirstPage, int(cell.PayloadSize), int(pageSize-reserved))
		require.NoError(t, err)
		return full
	}
}

// TestIndexDeleter_LiftedDivider verifies that deleting a key lifted out
// of the leaves into an InteriorIndex divider removes the divider and pulls
// the previous entry up to replace it (SQLite's sqlite3BtreeDelete).
func TestIndexDeleter_LiftedDivider(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	root := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}

	// ~40-byte payloads force several leaf splits: multi-level tree.
	pad := bytes.Repeat([]byte("x"), 40)
	for i := int64(1); i <= 600; i++ {
		key := fmt.Sprintf("k%05d", i)
		payload := makeIndexKey([]format.Value{
			{Kind: format.ValueText, Bytes: []byte(key)},
			{Kind: format.ValueInt, Int: i % 7},
			{Kind: format.ValueBlob, Bytes: pad},
		}, i)
		require.NoError(t, ii.Insert(ctx, payload))
	}
	require.NoError(t, tx.Commit(ctx))

	before := collectIndexRecords(t, ctx, wp, root)
	require.Len(t, before, 600)

	var deletedRowIDs []int64
	for round := 0; round < 3; round++ {
		divPayload := firstDividerRecord(t, ctx, wp, root, insTestPageSize, 0)
		require.NotNil(t, divPayload, "tree should stay multi-level")
		rec, _, err := format.DecodeRecord(divPayload)
		require.NoError(t, err)
		deletedRowIDs = append(deletedRowIDs, rec.Values[len(rec.Values)-1].Int)

		tx2, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		de := &IndexDeleter{Tx: tx2, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
		require.NoError(t, de.Delete(ctx, divPayload))
		require.NoError(t, tx2.Commit(ctx))

		after := collectIndexRecords(t, ctx, wp, root)
		require.Len(t, after, 600-round-1)
		for i := range after {
			if i > 0 {
				require.Less(t, CompareRecords(after[i-1], after[i], nil), 0, "records must stay sorted")
			}
			for _, d := range deletedRowIDs {
				require.NotEqual(t, d, after[i].Values[len(after[i].Values)-1].Int, "deleted key must not reappear")
			}
		}
	}

	// SeekGE across the modified divider boundary still routes correctly:
	// a scan started near the first divider must emit exactly the records
	// >= that prefix, with no duplicates or gaps.
	divPayload := firstDividerRecord(t, ctx, wp, root, insTestPageSize, 0)
	require.NotNil(t, divPayload)
	divRec, _, err := format.DecodeRecord(divPayload)
	require.NoError(t, err)
	prefix := divRec.Values[:len(divRec.Values)-1]
	cur := NewIndexCursor(wp, root)
	defer cur.Close()
	require.NoError(t, cur.SeekGE(ctx, prefix))
	var got []format.Record
	for cur.Valid() {
		got = append(got, cur.Key())
		require.NoError(t, cur.Next(ctx))
	}
	require.Greater(t, len(got), 0)
	require.Equal(t, 0, CompareRecordPrefix(got[0], prefix, nil), "seek must start at the divider key")
	for i := range got {
		if i > 0 {
			require.Less(t, CompareRecords(got[i-1], got[i], nil), 0)
		}
	}
}

// TestIndexDeleter_LiftedDivider_Idempotent verifies deleting an absent
// divider key twice is a no-op.
func TestIndexDeleter_LiftedDivider_Idempotent(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	root := newIndexRoot(t, ctx, tx)
	ii := &IndexInserter{Tx: tx, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	pad := bytes.Repeat([]byte("x"), 40)
	for i := int64(1); i <= 600; i++ {
		key := fmt.Sprintf("k%05d", i)
		payload := makeIndexKey([]format.Value{
			{Kind: format.ValueText, Bytes: []byte(key)},
			{Kind: format.ValueInt, Int: i % 7},
			{Kind: format.ValueBlob, Bytes: pad},
		}, i)
		require.NoError(t, ii.Insert(ctx, payload))
	}
	require.NoError(t, tx.Commit(ctx))

	divPayload := firstDividerRecord(t, ctx, wp, root, insTestPageSize, 0)
	require.NotNil(t, divPayload)

	tx2, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	de := &IndexDeleter{Tx: tx2, RootPage: root, PageSize: insTestPageSize, Reserved: 0}
	require.NoError(t, de.Delete(ctx, divPayload))
	require.NoError(t, de.Delete(ctx, divPayload)) // second delete: no-op
	require.NoError(t, tx2.Commit(ctx))

	require.Len(t, collectIndexRecords(t, ctx, wp, root), 599)
}
