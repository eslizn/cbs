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
}
