package format

import "encoding/binary"

// CellWriter holds the encoded bytes of a single cell ready to be placed
// into a B-Tree page's cell content area.
type CellWriter struct {
	Bytes []byte // cell header + inline payload [+ overflow link]
}

// EncodeTableLeafCell encodes a LeafTable cell into bytes:
//
//	varint(payloadSize) || varint(rowID) || inlinePayload [|| u32 overflowFirstPgno]
//
// totalPayload is the full record byte length (inline + overflow). If
// totalPayload <= len(payload) the cell is inline-only and overflowFirstPgno
// is ignored. If overflowFirstPgno != 0 the trailing 4-byte BE link is
// appended.
//
// Callers responsible for picking the inline cut via PayloadSplit and
// providing exactly that many bytes in payload.
func EncodeTableLeafCell(rowID int64, totalPayload uint64, payload []byte, overflowFirstPgno uint32) CellWriter {
	hdrBuf := [maxVarintBytes * 2]byte{}
	n1 := EncodeVarint(int64(totalPayload), hdrBuf[:])
	n2 := EncodeVarint(rowID, hdrBuf[n1:])

	out := make([]byte, 0, n1+n2+len(payload)+4)
	out = append(out, hdrBuf[:n1+n2]...)
	out = append(out, payload...)
	if overflowFirstPgno != 0 {
		var ofb [4]byte
		binary.BigEndian.PutUint32(ofb[:], overflowFirstPgno)
		out = append(out, ofb[:]...)
	}
	return CellWriter{Bytes: out}
}

// EncodeTableInteriorCell encodes an InteriorTable cell:
//
//	u32 leftChild || varint(rowID)
func EncodeTableInteriorCell(leftChild uint32, rowID int64) CellWriter {
	hdrBuf := [maxVarintBytes]byte{}
	n := EncodeVarint(rowID, hdrBuf[:])
	out := make([]byte, 4+n)
	binary.BigEndian.PutUint32(out[0:4], leftChild)
	copy(out[4:], hdrBuf[:n])
	return CellWriter{Bytes: out}
}

// TableLeafCellSize returns the on-page byte size for a LeafTable cell with
// the given total payload size, given the page's payload geometry. It is
// PayloadSplit-aware: cells whose payload spills to overflow include the
// 4-byte overflow link.
//
// Returns inlineSize (varint header + inline payload bytes [+ 4 if overflow])
// and overflowBytes (0 if fully inline).
func TableLeafCellSize(rowID int64, totalPayload uint32, pageSize, reservedPerPage uint32) (cellSize, overflowBytes uint32) {
	headerSize := uint32(VarintSize(int64(totalPayload)) + VarintSize(rowID))
	inline, overflow := PayloadSplit(LeafTable, pageSize, reservedPerPage, totalPayload)
	cellSize = headerSize + inline
	if overflow > 0 {
		cellSize += 4
	}
	return cellSize, overflow
}

// TableInteriorCellSize returns the on-page byte size for an InteriorTable
// cell.
func TableInteriorCellSize(rowID int64) uint32 {
	return 4 + uint32(VarintSize(rowID))
}

// EncodeIndexLeafCell encodes a LeafIndex cell into bytes:
//
//	varint(payloadSize) || inlinePayload [|| u32 overflowFirstPgno]
//
// Note: unlike TableLeafCell there is no rowID varint — the rowid is the
// trailing column of the record itself (SQLite stores it as the last value
// in every index-btree record so lookups can round-trip to the table).
//
// Callers pick the inline cut via PayloadSplit(LeafIndex, ...) and provide
// exactly that many bytes in inlinePayload; overflowFirstPgno is the head
// of the overflow chain holding the remainder (0 means fully inline).
func EncodeIndexLeafCell(payloadSize uint64, inlinePayload []byte, overflowFirstPgno uint32) CellWriter {
	hdrBuf := [maxVarintBytes]byte{}
	n := EncodeVarint(int64(payloadSize), hdrBuf[:])

	out := make([]byte, 0, n+len(inlinePayload)+4)
	out = append(out, hdrBuf[:n]...)
	out = append(out, inlinePayload...)
	if overflowFirstPgno != 0 {
		var ofb [4]byte
		binary.BigEndian.PutUint32(ofb[:], overflowFirstPgno)
		out = append(out, ofb[:]...)
	}
	return CellWriter{Bytes: out}
}

// EncodeIndexInteriorCell encodes an InteriorIndex cell into bytes:
//
//	u32 leftChild || varint(payloadSize) || inlinePayload [|| u32 overflowFirstPgno]
func EncodeIndexInteriorCell(leftChild uint32, payloadSize uint64, inlinePayload []byte, overflowFirstPgno uint32) CellWriter {
	hdrBuf := [maxVarintBytes]byte{}
	n := EncodeVarint(int64(payloadSize), hdrBuf[:])

	out := make([]byte, 0, 4+n+len(inlinePayload)+4)
	var lcb [4]byte
	binary.BigEndian.PutUint32(lcb[:], leftChild)
	out = append(out, lcb[:]...)
	out = append(out, hdrBuf[:n]...)
	out = append(out, inlinePayload...)
	if overflowFirstPgno != 0 {
		var ofb [4]byte
		binary.BigEndian.PutUint32(ofb[:], overflowFirstPgno)
		out = append(out, ofb[:]...)
	}
	return CellWriter{Bytes: out}
}

// IndexLeafCellSize returns the on-page byte size for a LeafIndex cell with
// the given total payload byte length. Returns (cellSize, overflowBytes);
// overflowBytes==0 means fully inline.
func IndexLeafCellSize(totalPayload uint32, pageSize, reservedPerPage uint32) (cellSize, overflowBytes uint32) {
	headerSize := uint32(VarintSize(int64(totalPayload)))
	inline, overflow := PayloadSplit(LeafIndex, pageSize, reservedPerPage, totalPayload)
	cellSize = headerSize + inline
	if overflow > 0 {
		cellSize += 4
	}
	return cellSize, overflow
}

// IndexInteriorCellSize returns the on-page byte size for an InteriorIndex
// cell with the given total payload byte length.
func IndexInteriorCellSize(totalPayload uint32, pageSize, reservedPerPage uint32) (cellSize, overflowBytes uint32) {
	headerSize := uint32(VarintSize(int64(totalPayload)))
	inline, overflow := PayloadSplit(InteriorIndex, pageSize, reservedPerPage, totalPayload)
	cellSize = 4 + headerSize + inline
	if overflow > 0 {
		cellSize += 4
	}
	return cellSize, overflow
}
