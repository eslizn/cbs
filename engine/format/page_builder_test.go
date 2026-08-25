package format

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPageBuilder_NewLeafPage_Empty(t *testing.T) {
	raw := make([]byte, 4096)
	pb, err := NewLeafPage(LeafTable, raw, 2)
	require.NoError(t, err)
	require.Equal(t, uint16(0), pb.CellCount())
	require.Equal(t, 4096-int(pb.cellPtrStart), pb.FreeSpace())

	// Decode back to verify on-page header is correct.
	bt, err := DecodeBTreePage(raw, 2, 0)
	require.NoError(t, err)
	require.Equal(t, LeafTable, bt.Type)
	require.Equal(t, uint16(0), bt.CellCount)
}

func TestPageBuilder_InsertSingleCell(t *testing.T) {
	raw := make([]byte, 4096)
	pb, err := NewLeafPage(LeafTable, raw, 2)
	require.NoError(t, err)

	payload := []byte("hello world")
	cw := EncodeTableLeafCell(1, uint64(len(payload)), payload, 0)
	require.NoError(t, pb.InsertLeafCell(0, cw.Bytes))
	require.Equal(t, uint16(1), pb.CellCount())

	// Decode and verify.
	bt, err := DecodeBTreePage(raw, 2, 0)
	require.NoError(t, err)
	require.Equal(t, uint16(1), bt.CellCount)
	cell, _, err := DecodeTableLeafCell(raw[bt.CellPointers[0]:], 4096, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), cell.RowID)
	require.Equal(t, payload, cell.InlinePayload)
}

func TestPageBuilder_InsertSortedRows(t *testing.T) {
	raw := make([]byte, 4096)
	pb, err := NewLeafPage(LeafTable, raw, 2)
	require.NoError(t, err)

	rows := []struct {
		rowID   int64
		payload string
	}{
		{1, "alpha"},
		{2, "beta"},
		{3, "gamma"},
		{4, "delta"},
		{5, "epsilon"},
	}
	for _, r := range rows {
		cw := EncodeTableLeafCell(r.rowID, uint64(len(r.payload)), []byte(r.payload), 0)
		idx, exact, err := pb.FindLeafTablePosition(r.rowID, 4096, 0)
		require.NoError(t, err)
		require.False(t, exact)
		require.NoError(t, pb.InsertLeafCell(idx, cw.Bytes))
	}
	require.Equal(t, uint16(len(rows)), pb.CellCount())

	// Decode and check ordering.
	bt, err := DecodeBTreePage(raw, 2, 0)
	require.NoError(t, err)
	require.Equal(t, uint16(len(rows)), bt.CellCount)
	for i, want := range rows {
		cell, _, err := DecodeTableLeafCell(raw[bt.CellPointers[i]:], 4096, 0)
		require.NoError(t, err)
		require.Equal(t, want.rowID, cell.RowID)
		require.Equal(t, []byte(want.payload), cell.InlinePayload)
	}
}

func TestPageBuilder_FindLeafTablePosition(t *testing.T) {
	raw := make([]byte, 4096)
	pb, err := NewLeafPage(LeafTable, raw, 2)
	require.NoError(t, err)

	for _, id := range []int64{1, 3, 5, 7, 9} {
		cw := EncodeTableLeafCell(id, 1, []byte{0x42}, 0)
		idx, _, err := pb.FindLeafTablePosition(id, 4096, 0)
		require.NoError(t, err)
		require.NoError(t, pb.InsertLeafCell(idx, cw.Bytes))
	}

	// Search for existing.
	idx, exact, _ := pb.FindLeafTablePosition(5, 4096, 0)
	require.True(t, exact)
	require.Equal(t, 2, idx)

	// Search for missing in middle.
	idx, exact, _ = pb.FindLeafTablePosition(4, 4096, 0)
	require.False(t, exact)
	require.Equal(t, 2, idx)

	// Search for missing before all.
	idx, exact, _ = pb.FindLeafTablePosition(0, 4096, 0)
	require.False(t, exact)
	require.Equal(t, 0, idx)

	// Search for missing after all.
	idx, exact, _ = pb.FindLeafTablePosition(100, 4096, 0)
	require.False(t, exact)
	require.Equal(t, 5, idx)
}

func TestPageBuilder_DeleteCell(t *testing.T) {
	raw := make([]byte, 4096)
	pb, err := NewLeafPage(LeafTable, raw, 2)
	require.NoError(t, err)

	for _, id := range []int64{10, 20, 30} {
		cw := EncodeTableLeafCell(id, 1, []byte{0xAA}, 0)
		idx, _, _ := pb.FindLeafTablePosition(id, 4096, 0)
		require.NoError(t, pb.InsertLeafCell(idx, cw.Bytes))
	}
	require.Equal(t, uint16(3), pb.CellCount())

	require.NoError(t, pb.DeleteCell(1)) // remove rowID=20
	require.Equal(t, uint16(2), pb.CellCount())

	bt, err := DecodeBTreePage(raw, 2, 0)
	require.NoError(t, err)
	require.Equal(t, uint16(2), bt.CellCount)
	cell0, _, _ := DecodeTableLeafCell(raw[bt.CellPointers[0]:], 4096, 0)
	cell1, _, _ := DecodeTableLeafCell(raw[bt.CellPointers[1]:], 4096, 0)
	require.Equal(t, int64(10), cell0.RowID)
	require.Equal(t, int64(30), cell1.RowID)
}

func TestPageBuilder_DeleteCellMarksPageWithoutMovingCells(t *testing.T) {
	raw := make([]byte, 4096)
	pb, err := NewLeafPage(LeafTable, raw, 1)
	require.NoError(t, err)
	for _, id := range []int64{10, 20, 30} {
		cell := EncodeTableLeafCell(id, 64, make([]byte, 64), 0)
		require.NoError(t, pb.InsertLeafCell(int(pb.CellCount()), cell.Bytes))
	}
	firstOffset := pb.cellPtrs[0]
	thirdOffset := pb.cellPtrs[2]
	require.NoError(t, pb.DeleteCell(1))

	bt, err := DecodeBTreePage(raw, 1, HeaderSize)
	require.NoError(t, err)
	require.Equal(t, uint8(1), bt.FragmentedFree)
	require.Equal(t, uint16(0), bt.FirstFreeblock)
	require.Equal(t, uint16(2), bt.CellCount)
	require.Equal(t, []uint16{firstOffset, thirdOffset}, bt.CellPointers)
	cell0, _, err := DecodeTableLeafCell(raw[bt.CellPointers[0]:], 4096, 0)
	require.NoError(t, err)
	cell1, _, err := DecodeTableLeafCell(raw[bt.CellPointers[1]:], 4096, 0)
	require.NoError(t, err)
	require.Equal(t, int64(10), cell0.RowID)
	require.Equal(t, int64(30), cell1.RowID)
}

func TestPageBuilder_InsertOverflowReturnsError(t *testing.T) {
	raw := make([]byte, 4096)
	pb, err := NewLeafPage(LeafTable, raw, 2)
	require.NoError(t, err)

	// Insert giant cells until full.
	bigCell := make([]byte, 1000)
	for i := range bigCell {
		bigCell[i] = 0xCC
	}
	cw := EncodeTableLeafCell(1, uint64(len(bigCell)), bigCell, 0)
	for i := 0; i < 4; i++ {
		// Need fresh rowID each time.
		cw2 := EncodeTableLeafCell(int64(i+1), uint64(len(bigCell)), bigCell, 0)
		err := pb.InsertLeafCell(int(pb.CellCount()), cw2.Bytes)
		if err != nil {
			require.ErrorIs(t, err, ErrCellOverflow)
			return
		}
	}
	// 5th attempt must overflow if any earlier didn't.
	err = pb.InsertLeafCell(int(pb.CellCount()), cw.Bytes)
	require.ErrorIs(t, err, ErrCellOverflow)
}

func TestPageBuilder_LoadAndModify(t *testing.T) {
	raw := make([]byte, 4096)
	pb, err := NewLeafPage(LeafTable, raw, 2)
	require.NoError(t, err)
	for _, id := range []int64{1, 5, 10} {
		cw := EncodeTableLeafCell(id, 1, []byte{0xDD}, 0)
		idx, _, _ := pb.FindLeafTablePosition(id, 4096, 0)
		pb.InsertLeafCell(idx, cw.Bytes)
	}

	// Reload from raw bytes (simulating "page came back from disk") and add
	// another cell.
	bt, err := DecodeBTreePage(raw, 2, 0)
	require.NoError(t, err)
	pb2 := LoadPageBuilder(bt, raw)
	require.Equal(t, uint16(3), pb2.CellCount())

	cw := EncodeTableLeafCell(7, 1, []byte{0xDD}, 0)
	idx, _, _ := pb2.FindLeafTablePosition(7, 4096, 0)
	require.NoError(t, pb2.InsertLeafCell(idx, cw.Bytes))

	// Verify final state.
	bt2, err := DecodeBTreePage(raw, 2, 0)
	require.NoError(t, err)
	require.Equal(t, uint16(4), bt2.CellCount)
	want := []int64{1, 5, 7, 10}
	for i, w := range want {
		cell, _, err := DecodeTableLeafCell(raw[bt2.CellPointers[i]:], 4096, 0)
		require.NoError(t, err)
		require.Equal(t, w, cell.RowID)
	}
}
