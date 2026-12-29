package format

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFormat_PtrmapAndSchemaReviewEdges(t *testing.T) {
	// PtrmapPageNo and PtrmapEntryIndex edge cases.
	require.Equal(t, uint32(0), PtrmapPageNo(4096, 1))
	require.Equal(t, uint32(0), PtrmapPageNo(4, 2))
	require.Equal(t, uint32(2), PtrmapPageNo(4096, 2))
	require.Equal(t, uint32(2), PtrmapPageNo(4096, 3))
	require.Equal(t, -1, PtrmapEntryIndex(4096, 1))
	require.Equal(t, -1, PtrmapEntryIndex(4096, 2))
	require.Equal(t, 0, PtrmapEntryIndex(4096, 3))
	require.Equal(t, 1, PtrmapEntryIndex(4096, 4))

	// UTF-16BE decoding (big-endian "Hi" = 0x00 'H' 0x00 'i').
	require.Equal(t, "Hi", decodeUTF16([]byte{0x00, 'H', 0x00, 'i'}, true))

	// AssemblePayload invalid usable/totalPayload and cyclic overflow chain.
	_, err := AssemblePayload(nil, []byte("abcd"), 2, 2, 4096)
	require.ErrorIs(t, err, ErrCellOverflow)
	_, err = AssemblePayload(nil, []byte("a"), 2, 10, 4)
	require.ErrorIs(t, err, ErrCellOverflow)

	cycPage := make([]byte, 16)
	binary.BigEndian.PutUint32(cycPage[0:4], 2) // page 2 points back to page 2
	_, err = AssemblePayload(func(pgno uint32) ([]byte, error) {
		return cycPage, nil
	}, []byte("a"), 2, 100, 16)
	require.ErrorIs(t, err, ErrCellOverflow)

	// SerialType.Size overflow beyond MaxInt32 returns -1.
	hugeSerial := SerialType(12 + 2*(uint64(1)<<32))
	require.Equal(t, -1, hugeSerial.Size())

	// NewLeafPageWithReserved & Defragment preserve reserved trailer bytes.
	raw := make([]byte, 512)
	for i := 512 - 32; i < 512; i++ {
		raw[i] = 0xAA
	}
	pb, err := NewLeafPageWithReserved(LeafTable, raw, 2, 32)
	require.NoError(t, err)
	c1 := EncodeTableLeafCell(1, 20, make([]byte, 20), 0)
	c2 := EncodeTableLeafCell(2, 20, make([]byte, 20), 0)
	require.NoError(t, pb.InsertLeafCell(0, c1.Bytes))
	require.NoError(t, pb.InsertLeafCell(1, c2.Bytes))
	require.NoError(t, pb.DeleteCell(0))
	require.NoError(t, pb.Defragment(512, 32))
	for i := 512 - 32; i < 512; i++ {
		require.Equal(t, byte(0xAA), raw[i])
	}
	bt, err := DecodeBTreePage(raw, 2, 0)
	require.NoError(t, err)
	require.LessOrEqual(t, int(bt.CellContentStart)+len(c2.Bytes), 512-32)

	// LoadSchema detects cyclic interior pages on sqlite_schema.
	schemaPage1 := make([]byte, 4096)
	hdr := &DBHeader{PageSize: 4096, WriteVersion: FileFormatWAL, ReadVersion: FileFormatWAL, SchemaFormat: 4, TextEncoding: UTF8}
	require.NoError(t, hdr.Encode(schemaPage1[:HeaderSize]))
	schemaPage1[HeaderSize] = byte(InteriorTable)
	binary.BigEndian.PutUint16(schemaPage1[HeaderSize+5:HeaderSize+7], 4096)
	binary.BigEndian.PutUint32(schemaPage1[HeaderSize+8:HeaderSize+12], 1) // cycle to page 1
	_, err = LoadSchema(func(pgno uint32) ([]byte, error) {
		return schemaPage1, nil
	}, UTF8, 4096, 0)
	require.ErrorIs(t, err, ErrCorruptCellPointer)
}
