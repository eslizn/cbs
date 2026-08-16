package format

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEncodeTableLeafCell_RoundTripInline(t *testing.T) {
	pageSize := uint32(4096)
	payload := []byte("hello, sqlite payload bytes")

	cw := EncodeTableLeafCell(42, uint64(len(payload)), payload, 0)
	require.NotEmpty(t, cw.Bytes)

	cell, n, err := DecodeTableLeafCell(cw.Bytes, pageSize, 0)
	require.NoError(t, err)
	require.Equal(t, len(cw.Bytes), n)
	require.Equal(t, int64(42), cell.RowID)
	require.Equal(t, uint64(len(payload)), cell.PayloadSize)
	require.Equal(t, payload, cell.InlinePayload)
	require.Zero(t, cell.OverflowFirstPage)
}

func TestEncodeTableLeafCell_RoundTripOverflow(t *testing.T) {
	pageSize := uint32(4096)

	// Use the formula from PayloadSplit to build a payload that requires
	// overflow, plus pick the inline cut consistent with PayloadSplit.
	totalPayload := uint32(20000)
	inline, overflow := PayloadSplit(LeafTable, pageSize, 0, totalPayload)
	require.NotZero(t, overflow)

	payload := make([]byte, inline)
	for i := range payload {
		payload[i] = byte(i)
	}
	overflowPgno := uint32(99)

	cw := EncodeTableLeafCell(7, uint64(totalPayload), payload, overflowPgno)
	cell, n, err := DecodeTableLeafCell(cw.Bytes, pageSize, 0)
	require.NoError(t, err)
	require.Equal(t, len(cw.Bytes), n)
	require.Equal(t, int64(7), cell.RowID)
	require.Equal(t, uint64(totalPayload), cell.PayloadSize)
	require.Equal(t, payload, cell.InlinePayload)
	require.Equal(t, overflowPgno, cell.OverflowFirstPage)
}

func TestEncodeTableInteriorCell_RoundTrip(t *testing.T) {
	cw := EncodeTableInteriorCell(123, 9999)
	cell, n, err := DecodeTableInteriorCell(cw.Bytes)
	require.NoError(t, err)
	require.Equal(t, len(cw.Bytes), n)
	require.Equal(t, uint32(123), cell.LeftChild)
	require.Equal(t, int64(9999), cell.RowID)
}

func TestTableLeafCellSize_NoOverflow(t *testing.T) {
	// Small payload should be entirely inline, with no overflow link.
	pageSize := uint32(4096)
	rowID := int64(42)
	payloadLen := uint32(100)
	size, overflow := TableLeafCellSize(rowID, payloadLen, pageSize, 0)
	require.Zero(t, overflow)
	expected := uint32(VarintSize(int64(payloadLen))+VarintSize(rowID)) + payloadLen
	require.Equal(t, expected, size)
}

func TestTableLeafCellSize_Overflow(t *testing.T) {
	pageSize := uint32(4096)
	rowID := int64(42)
	payloadLen := uint32(20000)
	size, overflow := TableLeafCellSize(rowID, payloadLen, pageSize, 0)
	require.NotZero(t, overflow)
	// inline + 4-byte overflow link + varint header.
	inline, _ := PayloadSplit(LeafTable, pageSize, 0, payloadLen)
	expected := uint32(VarintSize(int64(payloadLen))+VarintSize(rowID)) + inline + 4
	require.Equal(t, expected, size)
}

func TestTableInteriorCellSize(t *testing.T) {
	// 4 (left child u32) + varint(rowID).
	require.Equal(t, uint32(5), TableInteriorCellSize(1))
	require.Equal(t, uint32(6), TableInteriorCellSize(128)) // 2-byte varint
}

func TestEncodeTableLeafCell_LargeRowID(t *testing.T) {
	// 9-byte varint rowID.
	pageSize := uint32(4096)
	rowID := int64(1<<60) - 1
	payload := []byte("x")
	cw := EncodeTableLeafCell(rowID, uint64(len(payload)), payload, 0)
	cell, _, err := DecodeTableLeafCell(cw.Bytes, pageSize, 0)
	require.NoError(t, err)
	require.Equal(t, rowID, cell.RowID)
}

func TestEncodeIndexLeafCell_RoundTripInline(t *testing.T) {
	pageSize := uint32(4096)
	payload := []byte("index-record-bytes-here-and-more")

	cw := EncodeIndexLeafCell(uint64(len(payload)), payload, 0)
	require.NotEmpty(t, cw.Bytes)

	cell, n, err := DecodeIndexLeafCell(cw.Bytes, pageSize, 0)
	require.NoError(t, err)
	require.Equal(t, len(cw.Bytes), n)
	require.Equal(t, uint64(len(payload)), cell.PayloadSize)
	require.Equal(t, payload, cell.InlinePayload)
	require.Zero(t, cell.OverflowFirstPage)
}

func TestEncodeIndexLeafCell_RoundTripOverflow(t *testing.T) {
	pageSize := uint32(4096)

	totalPayload := uint32(20000)
	inline, overflow := PayloadSplit(LeafIndex, pageSize, 0, totalPayload)
	require.NotZero(t, overflow)

	inlinePayload := make([]byte, inline)
	for i := range inlinePayload {
		inlinePayload[i] = byte(i)
	}
	overflowPgno := uint32(77)

	cw := EncodeIndexLeafCell(uint64(totalPayload), inlinePayload, overflowPgno)
	cell, n, err := DecodeIndexLeafCell(cw.Bytes, pageSize, 0)
	require.NoError(t, err)
	require.Equal(t, len(cw.Bytes), n)
	require.Equal(t, uint64(totalPayload), cell.PayloadSize)
	require.Equal(t, inlinePayload, cell.InlinePayload)
	require.Equal(t, overflowPgno, cell.OverflowFirstPage)
}

func TestEncodeIndexInteriorCell_RoundTripInline(t *testing.T) {
	pageSize := uint32(4096)
	payload := []byte("interior-index-key-record")

	cw := EncodeIndexInteriorCell(456, uint64(len(payload)), payload, 0)
	cell, n, err := DecodeIndexInteriorCell(cw.Bytes, pageSize, 0)
	require.NoError(t, err)
	require.Equal(t, len(cw.Bytes), n)
	require.Equal(t, uint32(456), cell.LeftChild)
	require.Equal(t, uint64(len(payload)), cell.PayloadSize)
	require.Equal(t, payload, cell.InlinePayload)
	require.Zero(t, cell.OverflowFirstPage)
}

func TestEncodeIndexInteriorCell_RoundTripOverflow(t *testing.T) {
	pageSize := uint32(4096)

	totalPayload := uint32(15000)
	inline, overflow := PayloadSplit(InteriorIndex, pageSize, 0, totalPayload)
	require.NotZero(t, overflow)

	inlinePayload := make([]byte, inline)
	for i := range inlinePayload {
		inlinePayload[i] = byte(i * 3)
	}
	overflowPgno := uint32(88)

	cw := EncodeIndexInteriorCell(999, uint64(totalPayload), inlinePayload, overflowPgno)
	cell, n, err := DecodeIndexInteriorCell(cw.Bytes, pageSize, 0)
	require.NoError(t, err)
	require.Equal(t, len(cw.Bytes), n)
	require.Equal(t, uint32(999), cell.LeftChild)
	require.Equal(t, uint64(totalPayload), cell.PayloadSize)
	require.Equal(t, inlinePayload, cell.InlinePayload)
	require.Equal(t, overflowPgno, cell.OverflowFirstPage)
}

func TestIndexLeafCellSize_MatchesEncode(t *testing.T) {
	pageSize := uint32(4096)

	// Small (fully inline) case.
	small := []byte("small-record")
	cw := EncodeIndexLeafCell(uint64(len(small)), small, 0)
	size, overflow := IndexLeafCellSize(uint32(len(small)), pageSize, 0)
	require.Zero(t, overflow)
	require.Equal(t, uint32(len(cw.Bytes)), size)

	// Large (overflow) case: pass only inline bytes, verify size accounting.
	total := uint32(20000)
	inline, ov := PayloadSplit(LeafIndex, pageSize, 0, total)
	require.NotZero(t, ov)
	buf := make([]byte, inline)
	cw2 := EncodeIndexLeafCell(uint64(total), buf, 42)
	size2, overflow2 := IndexLeafCellSize(total, pageSize, 0)
	require.Equal(t, ov, overflow2)
	require.Equal(t, uint32(len(cw2.Bytes)), size2)
}

func TestIndexInteriorCellSize_MatchesEncode(t *testing.T) {
	pageSize := uint32(4096)

	// Small.
	small := []byte("small-interior-record")
	cw := EncodeIndexInteriorCell(1, uint64(len(small)), small, 0)
	size, overflow := IndexInteriorCellSize(uint32(len(small)), pageSize, 0)
	require.Zero(t, overflow)
	require.Equal(t, uint32(len(cw.Bytes)), size)

	// Overflow.
	total := uint32(15000)
	inline, ov := PayloadSplit(InteriorIndex, pageSize, 0, total)
	require.NotZero(t, ov)
	buf := make([]byte, inline)
	cw2 := EncodeIndexInteriorCell(2, uint64(total), buf, 55)
	size2, overflow2 := IndexInteriorCellSize(total, pageSize, 0)
	require.Equal(t, ov, overflow2)
	require.Equal(t, uint32(len(cw2.Bytes)), size2)
}
