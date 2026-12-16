package format

import (
	"encoding/binary"
	"math"
)

// PayloadSplit returns (inlineBytes, overflowBytes) for a cell payload of
// size totalPayload on a page with usable size = pageSize - reservedPerPage.
//
// SQLite's payload split formulae (fileformat2 §1.6):
//
//	U = pageSize - reservedPerPage
//
//	For LeafTable cells:
//	    X = U - 35
//	For LeafIndex / InteriorIndex cells:
//	    X = ((U - 12) * 64 / 255) - 23
//
//	M = ((U - 12) * 32 / 255) - 23
//
//	if P <= X:
//	    inline = P                     // no overflow
//	else:
//	    K = M + ((P - M) % (U - 4))
//	    if K <= X: inline = K
//	    else:      inline = M
//	    overflow = P - inline
//
// All arithmetic uses integer (truncating) division.
func PayloadSplit(pt PageType, pageSize, reservedPerPage, totalPayload uint32) (inline, overflow uint32) {
	if pt == InteriorTable {
		// InteriorTable cells have no payload.
		return 0, 0
	}

	U := pageSize - reservedPerPage
	var X uint32
	if pt == LeafTable {
		X = U - 35
	} else { // LeafIndex / InteriorIndex
		X = ((U-12)*64)/255 - 23
	}

	if totalPayload <= X {
		return totalPayload, 0
	}

	M := ((U-12)*32)/255 - 23
	K := M + ((totalPayload - M) % (U - 4))
	var ib uint32
	if K <= X {
		ib = K
	} else {
		ib = M
	}
	return ib, totalPayload - ib
}

// TableLeafCell encodes one row in a table B-Tree leaf page.
type TableLeafCell struct {
	PayloadSize       uint64 // varint: total record bytes (including overflow)
	RowID             int64  // varint
	InlinePayload     []byte // first inline bytes; remainder lives on overflow chain
	OverflowFirstPage uint32 // 0 if no overflow
}

func (TableLeafCell) PageType() PageType { return LeafTable }

// TableInteriorCell encodes one (rowID, leftChild) pointer.
type TableInteriorCell struct {
	LeftChild uint32
	RowID     int64
}

func (TableInteriorCell) PageType() PageType { return InteriorTable }

// IndexLeafCell encodes one index key (with optional rowid suffix encoded
// inside the record) in an index B-Tree leaf page.
type IndexLeafCell struct {
	PayloadSize       uint64
	InlinePayload     []byte
	OverflowFirstPage uint32
}

func (IndexLeafCell) PageType() PageType { return LeafIndex }

// IndexInteriorCell encodes one (leftChild, key) pointer in an index B-Tree
// interior page.
type IndexInteriorCell struct {
	LeftChild         uint32
	PayloadSize       uint64
	InlinePayload     []byte
	OverflowFirstPage uint32
}

func (IndexInteriorCell) PageType() PageType { return InteriorIndex }

// DecodeTableLeafCell decodes a LeafTable cell starting at buf[0]. usableSize
// is the page's payload area (pageSize - reservedPerPage). The returned
// consumed-byte count includes both varints, the inline payload, and the
// trailing 4-byte overflow link if present.
func DecodeTableLeafCell(buf []byte, pageSize, reservedPerPage uint32) (TableLeafCell, int, error) {
	off := 0
	pSize, n, err := DecodeVarint(buf)
	if err != nil {
		return TableLeafCell{}, 0, err
	}
	if pSize < 0 || uint64(pSize) > math.MaxUint32 {
		return TableLeafCell{}, 0, ErrInvalidSerialType
	}
	off += n

	rowid, n, err := DecodeVarint(buf[off:])
	if err != nil {
		return TableLeafCell{}, 0, err
	}
	off += n

	inline, overflow := PayloadSplit(LeafTable, pageSize, reservedPerPage, uint32(pSize))

	if uint64(off)+uint64(inline) > uint64(len(buf)) {
		return TableLeafCell{}, 0, ErrCellOverflow
	}
	payload := buf[off : off+int(inline)]
	off += int(inline)

	cell := TableLeafCell{
		PayloadSize:   uint64(pSize),
		RowID:         rowid,
		InlinePayload: payload,
	}
	if overflow > 0 {
		if off+4 > len(buf) {
			return TableLeafCell{}, 0, ErrCellOverflow
		}
		cell.OverflowFirstPage = binary.BigEndian.Uint32(buf[off : off+4])
		off += 4
	}
	return cell, off, nil
}

// DecodeTableInteriorCell decodes one InteriorTable cell:
//
//	left_child u32 BE
//	rowid      varint
func DecodeTableInteriorCell(buf []byte) (TableInteriorCell, int, error) {
	if len(buf) < 4 {
		return TableInteriorCell{}, 0, ErrShortBuffer
	}
	left := binary.BigEndian.Uint32(buf[:4])
	rowid, n, err := DecodeVarint(buf[4:])
	if err != nil {
		return TableInteriorCell{}, 0, err
	}
	return TableInteriorCell{LeftChild: left, RowID: rowid}, 4 + n, nil
}

// DecodeIndexLeafCell decodes one LeafIndex cell.
func DecodeIndexLeafCell(buf []byte, pageSize, reservedPerPage uint32) (IndexLeafCell, int, error) {
	pSize, n, err := DecodeVarint(buf)
	if err != nil {
		return IndexLeafCell{}, 0, err
	}
	if pSize < 0 || uint64(pSize) > math.MaxUint32 {
		return IndexLeafCell{}, 0, ErrInvalidSerialType
	}
	off := n
	inline, overflow := PayloadSplit(LeafIndex, pageSize, reservedPerPage, uint32(pSize))
	if uint64(off)+uint64(inline) > uint64(len(buf)) {
		return IndexLeafCell{}, 0, ErrCellOverflow
	}
	payload := buf[off : off+int(inline)]
	off += int(inline)
	cell := IndexLeafCell{PayloadSize: uint64(pSize), InlinePayload: payload}
	if overflow > 0 {
		if off+4 > len(buf) {
			return IndexLeafCell{}, 0, ErrCellOverflow
		}
		cell.OverflowFirstPage = binary.BigEndian.Uint32(buf[off : off+4])
		off += 4
	}
	return cell, off, nil
}

// DecodeIndexInteriorCell decodes one InteriorIndex cell.
func DecodeIndexInteriorCell(buf []byte, pageSize, reservedPerPage uint32) (IndexInteriorCell, int, error) {
	if len(buf) < 4 {
		return IndexInteriorCell{}, 0, ErrShortBuffer
	}
	left := binary.BigEndian.Uint32(buf[:4])
	off := 4

	pSize, n, err := DecodeVarint(buf[off:])
	if err != nil {
		return IndexInteriorCell{}, 0, err
	}
	if pSize < 0 || uint64(pSize) > math.MaxUint32 {
		return IndexInteriorCell{}, 0, ErrInvalidSerialType
	}
	off += n

	inline, overflow := PayloadSplit(InteriorIndex, pageSize, reservedPerPage, uint32(pSize))
	if uint64(off)+uint64(inline) > uint64(len(buf)) {
		return IndexInteriorCell{}, 0, ErrCellOverflow
	}
	payload := buf[off : off+int(inline)]
	off += int(inline)
	cell := IndexInteriorCell{
		LeftChild:     left,
		PayloadSize:   uint64(pSize),
		InlinePayload: payload,
	}
	if overflow > 0 {
		if off+4 > len(buf) {
			return IndexInteriorCell{}, 0, ErrCellOverflow
		}
		cell.OverflowFirstPage = binary.BigEndian.Uint32(buf[off : off+4])
		off += 4
	}
	return cell, off, nil
}
