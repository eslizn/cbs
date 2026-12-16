package format

import (
	"encoding/binary"
	"fmt"
)

// PageType identifies the four kinds of B-Tree page in a SQLite database.
//
// Reference: https://www.sqlite.org/fileformat2.html#b_tree_pages
type PageType uint8

const (
	InteriorIndex PageType = 0x02
	InteriorTable PageType = 0x05
	LeafIndex     PageType = 0x0A
	LeafTable     PageType = 0x0D
)

// IsLeaf reports whether the page is a leaf node.
func (p PageType) IsLeaf() bool { return p == LeafIndex || p == LeafTable }

// IsInterior reports whether the page is an interior (non-leaf) node.
func (p PageType) IsInterior() bool { return !p.IsLeaf() }

// IsTable reports whether the page belongs to a table B-Tree.
func (p PageType) IsTable() bool { return p == InteriorTable || p == LeafTable }

// IsIndex reports whether the page belongs to an index B-Tree.
func (p PageType) IsIndex() bool { return p == InteriorIndex || p == LeafIndex }

// String returns a human-readable name.
func (p PageType) String() string {
	switch p {
	case InteriorIndex:
		return "interior-index"
	case InteriorTable:
		return "interior-table"
	case LeafIndex:
		return "leaf-index"
	case LeafTable:
		return "leaf-table"
	default:
		return "unknown"
	}
}

// btreeHeaderSize returns the byte length of the b-tree page header.
// Interior pages have an extra u32 (right-most pointer) appended.
func (p PageType) headerSize() int {
	if p.IsInterior() {
		return 12
	}
	return 8
}

// BTreePage is a parsed B-Tree page header plus its cell pointer array.
//
// The decoded value references the original page buffer (Raw); callers must
// not retain Raw past the lifetime of the page in cache.
//
// For page 1 of a database, the b-tree header begins at offset 100 (after
// the DBHeader) -- callers are responsible for accounting for that offset
// before passing the slice in. See the PageNo field for context.
type BTreePage struct {
	Type             PageType
	FirstFreeblock   uint16
	CellCount        uint16
	CellContentStart uint32 // 0 in the on-disk format means 65536; we expand here
	FragmentedFree   uint8
	RightMost        uint32 // valid only for interior pages

	CellPointers []uint16

	// Raw is the page buffer (not including any leading DBHeader bytes for
	// page 1). For pages > 1 it is the entire page; for page 1 it is the
	// portion *after* the 100-byte DBHeader. Cell pointer offsets are
	// relative to the start of the page (not Raw), so callers must adjust.
	//
	// HeaderOffset records the byte offset of the b-tree header within the
	// page itself (0 for normal pages, 100 for page 1).
	Raw          []byte
	PageNo       uint32
	PageSize     uint32
	HeaderOffset uint16
}

// DecodeBTreePage parses a b-tree page header at offset HeaderOffset within
// the supplied page buffer. The buffer must cover the full page (PageSize
// bytes); the cell pointer array is read in-place.
//
// pageNo is 1-based. For page 1, pass pageNo=1 and headerOffset=100. For
// any other page, pass headerOffset=0.
func DecodeBTreePage(page []byte, pageNo uint32, headerOffset uint16) (*BTreePage, error) {
	if pageNo == 0 {
		return nil, ErrCorruptCellPointer
	}
	pageSize := uint32(len(page))
	if pageSize < uint32(headerOffset)+8 {
		return nil, ErrShortBuffer
	}

	h := page[headerOffset:]
	pt := PageType(h[0])
	switch pt {
	case InteriorIndex, InteriorTable, LeafIndex, LeafTable:
	default:
		return nil, ErrUnknownPageType
	}

	hdrSize := uint16(pt.headerSize())
	if uint32(headerOffset)+uint32(hdrSize) > pageSize {
		return nil, ErrShortBuffer
	}

	bt := &BTreePage{
		Type:           pt,
		FirstFreeblock: binary.BigEndian.Uint16(h[1:3]),
		CellCount:      binary.BigEndian.Uint16(h[3:5]),
		FragmentedFree: h[7],
		Raw:            page,
		PageNo:         pageNo,
		PageSize:       pageSize,
		HeaderOffset:   headerOffset,
	}

	rawCellStart := binary.BigEndian.Uint16(h[5:7])
	if rawCellStart == 0 {
		bt.CellContentStart = 65536
	} else {
		bt.CellContentStart = uint32(rawCellStart)
	}

	if pt.IsInterior() {
		bt.RightMost = binary.BigEndian.Uint32(h[8:12])
	}

	// Cell pointer array follows the header.
	cellPtrOff := uint32(headerOffset) + uint32(hdrSize)
	cellPtrEnd := cellPtrOff + uint32(bt.CellCount)*2
	if cellPtrEnd > pageSize || bt.CellContentStart < cellPtrEnd || bt.CellContentStart > pageSize {
		return nil, ErrCorruptCellPointer
	}

	if bt.CellCount > 0 {
		bt.CellPointers = make([]uint16, bt.CellCount)
		for i := uint16(0); i < bt.CellCount; i++ {
			off := cellPtrOff + uint32(i)*2
			ptr := binary.BigEndian.Uint16(page[off : off+2])
			// Cell pointers must point into [CellContentStart, PageSize).
			if uint32(ptr) < bt.CellContentStart || uint32(ptr) >= pageSize {
				return nil, fmt.Errorf("cell pointer out of bounds (page %d type %d cell %d ptr %d start %d size %d): %w", pageNo, bt.Type, i, ptr, bt.CellContentStart, pageSize, ErrCorruptCellPointer)
			}
			bt.CellPointers[i] = ptr
		}
	}

	return bt, nil
}

// CellSlice returns the buffer slice starting at the i-th cell pointer.
// The returned slice extends to the end of the page; the caller is
// responsible for decoding the cell and stopping at the appropriate length.
func (b *BTreePage) CellSlice(i int) ([]byte, error) {
	if i < 0 || i >= int(b.CellCount) {
		return nil, ErrCorruptCellPointer
	}
	off := b.CellPointers[i]
	return b.Raw[off:], nil
}
