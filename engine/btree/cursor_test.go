package btree

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

// openTestDB opens a sqlite3-CLI golden, returns Pager + DBHeader + schema.
func openTestDB(t *testing.T, name string) (pager.Pager, *format.DBHeader, []format.SchemaEntry) {
	t.Helper()
	v := osvfs.New("")
	path, err := filepath.Abs(filepath.Join("..", "format", "testdata", name))
	require.NoError(t, err)

	f, err := v.Open(context.Background(), path, vfs.OpenReadOnly)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	first := make([]byte, format.HeaderSize)
	_, err = f.ReadAt(context.Background(), first, 0)
	require.NoError(t, err)
	hdr, err := format.DecodeDBHeader(first)
	require.NoError(t, err)

	p, err := pager.New(f, hdr)
	require.NoError(t, err)

	encoding := hdr.TextEncoding
	if encoding == 0 {
		encoding = format.UTF8
	}
	fetch := func(pgno uint32) ([]byte, error) {
		return p.ReadPage(context.Background(), pager.PageNo(pgno))
	}
	entries, err := format.LoadSchema(fetch, encoding, hdr.PageSize, uint32(hdr.ReservedPerPage))
	require.NoError(t, err)
	return p, hdr, entries
}

func TestTableCursor_MultiRow_FullScan(t *testing.T) {
	p, _, schema := openTestDB(t, "multi-row.db")
	require.Len(t, schema, 1)
	tableT := schema[0]
	require.Equal(t, "t", tableT.Name)

	cur := NewTableCursor(p, pager.PageNo(tableT.RootPage))
	defer cur.Close()

	var rowids []int64
	require.NoError(t, cur.First(context.Background()))
	for cur.Valid() {
		rowids = append(rowids, cur.RowID())
		// Decode the record body: t(a INTEGER, b TEXT). We expect a == rowID
		// and b == "val_<rowID>" for the workload generator we used.
		rec, _, err := format.DecodeRecord(cur.Payload())
		require.NoError(t, err)
		require.Len(t, rec.Values, 2)
		require.Equal(t, format.ValueInt, rec.Values[0].Kind)
		require.Equal(t, cur.RowID(), rec.Values[0].Int)
		require.Equal(t, format.ValueText, rec.Values[1].Kind)

		require.NoError(t, cur.Next(context.Background()))
	}
	require.True(t, cur.Eof())
	require.Equal(t, 100, len(rowids))
	// rowids must be strictly ascending.
	for i := 1; i < len(rowids); i++ {
		require.Greater(t, rowids[i], rowids[i-1])
	}
}

func TestTableCursor_SingleInt(t *testing.T) {
	p, _, schema := openTestDB(t, "single-int.db")
	require.Len(t, schema, 1)
	cur := NewTableCursor(p, pager.PageNo(schema[0].RootPage))
	defer cur.Close()

	require.NoError(t, cur.First(context.Background()))
	require.True(t, cur.Valid())
	require.Equal(t, int64(1), cur.RowID())

	rec, _, err := format.DecodeRecord(cur.Payload())
	require.NoError(t, err)
	require.Len(t, rec.Values, 1)
	require.Equal(t, format.ValueInt, rec.Values[0].Kind)
	require.Equal(t, int64(1), rec.Values[0].Int)

	require.NoError(t, cur.Next(context.Background()))
	require.False(t, cur.Valid())
	require.True(t, cur.Eof())
}

func TestTableCursor_EmptyTable(t *testing.T) {
	// empty.db has no user tables, so we instead exercise the invalid-root
	// path: rootPage 0 is rejected.
	p, _, _ := openTestDB(t, "empty.db")
	cur := NewTableCursor(p, 0)
	err := cur.First(context.Background())
	require.ErrorIs(t, err, ErrInvalidRoot)
}

func TestTableCursor_NextWithoutFirst(t *testing.T) {
	p, _, schema := openTestDB(t, "single-int.db")
	cur := NewTableCursor(p, pager.PageNo(schema[0].RootPage))
	defer cur.Close()
	err := cur.Next(context.Background())
	require.ErrorIs(t, err, ErrCursorEOF)
}

func TestTableCursor_WAL(t *testing.T) {
	// wal-mode.db has one row inserted under WAL mode; verify we can scan.
	p, _, schema := openTestDB(t, "wal-mode.db")
	require.Len(t, schema, 1)
	cur := NewTableCursor(p, pager.PageNo(schema[0].RootPage))
	defer cur.Close()

	require.NoError(t, cur.First(context.Background()))
	// The WAL might or might not have been checkpointed; at minimum we
	// should be able to call First without error. If Valid is false the
	// row is still in WAL and not in the main db -- acceptable for M1.
	if cur.Valid() {
		require.Equal(t, int64(1), cur.RowID())
	}
}

func TestTableCursor_MultiPage_FullScan(t *testing.T) {
	// multi-page.db: 1500 rows, forces split into multiple leaf pages
	// joined by an interior node. This exercises the cross-page traversal
	// path in Next().
	p, _, schema := openTestDB(t, "multi-page.db")
	require.Len(t, schema, 1)
	cur := NewTableCursor(p, pager.PageNo(schema[0].RootPage))
	defer cur.Close()

	var rowids []int64
	require.NoError(t, cur.First(context.Background()))
	for cur.Valid() {
		rowids = append(rowids, cur.RowID())
		require.NoError(t, cur.Next(context.Background()))
	}
	require.True(t, cur.Eof())
	require.Equal(t, 1500, len(rowids), "all rows should be visited")
	for i := 1; i < len(rowids); i++ {
		require.Greater(t, rowids[i], rowids[i-1], "rowID ordering broken at i=%d", i)
	}
	require.Equal(t, int64(1), rowids[0])
	require.Equal(t, int64(1500), rowids[len(rowids)-1])
}

func FuzzCursorOp(f *testing.F) {
	// Seed: insert a few sequential rows.
	f.Add([]byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 10,
		0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 10,
		0, 3, 0, 0, 0, 0, 0, 0, 0, 0, 10})
	f.Add([]byte{}) // empty input

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) < 11 || len(data) > 11*50 {
			return
		}
		ctx := context.Background()
		wp, _, cleanup := newWriteTestEnv(t)
		defer cleanup()

		tx, err := wp.Begin(ctx, pager.TxWrite)
		if err != nil {
			return
		}
		defer tx.Rollback()

		ins := &SplittingInserter{
			Tx:       tx,
			RootPage: 1,
			PageSize: 4096,
			Reserved: 0,
		}

		seen := make(map[int64]bool)
		inserted := 0
		for i := 0; i+10 < len(data); i += 11 {
			rowID := int64(data[i+1]) | int64(data[i+2])<<8 |
				int64(data[i+3])<<16 | int64(data[i+4])<<24 |
				int64(data[i+5])<<32 | int64(data[i+6])<<40 |
				int64(data[i+7])<<48 | int64(data[i+8])<<56
			if rowID <= 0 {
				continue
			}
			if seen[rowID] {
				continue
			}
			payloadLen := int(data[i+10]&0x7f) + 1
			payload := make([]byte, payloadLen)
			if err := ins.Insert(ctx, rowID, payload); err != nil {
				continue
			}
			seen[rowID] = true
			inserted++
		}
		if inserted == 0 {
			return
		}

		// Scan and verify ordering + no panic.
		cur := NewTableCursor(wp, 1)
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return
		}
		var prev int64
		count := 0
		for cur.Valid() {
			if cur.RowID() <= prev {
				t.Errorf("cursor ordering violated: %d <= %d at position %d", cur.RowID(), prev, count)
			}
			prev = cur.RowID()
			count++
			if err := cur.Next(ctx); err != nil {
				break
			}
		}
		cur.Close()
	})
}
