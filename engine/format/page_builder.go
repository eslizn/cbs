package format

import "encoding/binary"

// PageBuilder helps construct or modify a B-Tree leaf or interior page in
// place. It owns a []byte of length PageSize and tracks header / cell
// pointer / free area state. Used by btree write paths.
//
// Page-1 callers must pass headerOffset = HeaderSize (100); other pages
// use 0.
//
// Layout invariant (after every successful operation):
//
//	[headerOffset .. headerOffset + headerSize)        b-tree header
//	[next .. next + 2*CellCount)                        cell pointer array
//	[gap .. CellContentStart)                           free area (zeros)
//	[CellContentStart .. PageSize)                      cell content (high to low)
type PageBuilder struct {
	raw          []byte
	pageType     PageType
	headerOff    uint16
	cellPtrStart uint16

	// Live header state.
	cellCount        uint16
	cellContentStart uint32 // 0 means 65536; we store the resolved value
	firstFreeblock   uint16
	fragmented       uint8
	rightMost        uint32 // interior only

	// cellPtrs[i] is byte offset of cell i within raw. Sorted by key
	// position (i.e. matches the on-page cell pointer order).
	cellPtrs []uint16
}

// NewLeafPage returns a freshly initialised empty leaf page (no cells).
// pgno is 1-based; for pgno==1 the b-tree header is offset by HeaderSize.
//
// raw must be a zero-initialised []byte of length pageSize. The caller
// later places this raw onto disk via pager.Tx.DirtyPage / WriteAt.
func NewLeafPage(pt PageType, raw []byte, pgno uint32) (*PageBuilder, error) {
	return NewLeafPageWithReserved(pt, raw, pgno, 0)
}

// NewLeafPageWithReserved returns a freshly initialised empty leaf page whose
// usable cell content area ends below the reserved trailer of reservedPerPage bytes.
func NewLeafPageWithReserved(pt PageType, raw []byte, pgno, reservedPerPage uint32) (*PageBuilder, error) {
	if !pt.IsLeaf() {
		return nil, ErrUnknownPageType
	}
	hdrOff := uint16(0)
	if pgno == 1 {
		hdrOff = HeaderSize
	}
	pb := &PageBuilder{
		raw:              raw,
		pageType:         pt,
		headerOff:        hdrOff,
		cellPtrStart:     hdrOff + 8, // leaf header is 8 bytes
		cellCount:        0,
		cellContentStart: uint32(len(raw)) - reservedPerPage,
	}
	pb.writeHeader()
	return pb, nil
}

// LoadPageBuilder wraps an existing page (already populated with cells)
// for in-place modification. The caller is expected to have decoded the
// page first via DecodeBTreePage.
func LoadPageBuilder(bt *BTreePage, raw []byte) *PageBuilder {
	pb := &PageBuilder{
		raw:              raw,
		pageType:         bt.Type,
		headerOff:        bt.HeaderOffset,
		cellPtrStart:     bt.HeaderOffset + uint16(bt.Type.headerSize()),
		cellCount:        bt.CellCount,
		cellContentStart: bt.CellContentStart,
		firstFreeblock:   bt.FirstFreeblock,
		fragmented:       bt.FragmentedFree,
		rightMost:        bt.RightMost,
		cellPtrs:         append([]uint16(nil), bt.CellPointers...),
	}
	return pb
}

// FreeSpace returns the contiguous bytes available between the cell pointer
// array tail and the cell content area start. Does NOT account for
// freeblocks within the content area (those are returned by Defragmented*).
func (pb *PageBuilder) FreeSpace() int {
	cellPtrEnd := int(pb.cellPtrStart) + int(pb.cellCount)*2
	return int(pb.cellContentStart) - cellPtrEnd
}

// CellCount returns the number of cells currently on the page.
func (pb *PageBuilder) CellCount() uint16 { return pb.cellCount }

// PageSize returns the underlying page byte count.
func (pb *PageBuilder) PageSize() int { return len(pb.raw) }

// CellAt returns the bytes of cell i. Panics if i is out of range.
func (pb *PageBuilder) CellAt(i int) []byte {
	off := pb.cellPtrs[i]
	return pb.raw[off:]
}

// InsertLeafCell places a fresh cell at index pos in the cell pointer array.
// pos is 0-based; subsequent cells are shifted right.
//
// Returns ErrPageFull if the page does not have enough contiguous free
// bytes to hold this cell; callers should split before retrying.
func (pb *PageBuilder) InsertLeafCell(pos int, cellBytes []byte) error {
	if pos < 0 || pos > int(pb.cellCount) {
		return ErrCorruptCellPointer
	}
	cellSize := len(cellBytes)
	// Need cellSize bytes in the cell content area, plus 2 bytes for the
	// new cell pointer.
	needed := cellSize + 2
	if pb.FreeSpace() < needed {
		return ErrPageFull
	}

	// Allocate space in cell content area: extend leftward.
	newContentStart := pb.cellContentStart - uint32(cellSize)
	copy(pb.raw[newContentStart:newContentStart+uint32(cellSize)], cellBytes)
	pb.cellContentStart = newContentStart

	// Insert pointer at pos.
	pb.cellPtrs = append(pb.cellPtrs, 0)
	copy(pb.cellPtrs[pos+1:], pb.cellPtrs[pos:])
	pb.cellPtrs[pos] = uint16(newContentStart)
	pb.cellCount++

	pb.writeHeader()
	pb.writeCellPtrs()
	return nil
}

// DeleteCell removes the cell at index i. Surviving cells are deliberately not
// moved: active cursors may retain their offsets until the statement ends.
// fragmented is used as an internal dirty marker; pager commit defragments the
// page before it becomes visible on disk.
func (pb *PageBuilder) DeleteCell(i int) error {
	if i < 0 || i >= int(pb.cellCount) {
		return ErrCorruptCellPointer
	}
	pb.cellPtrs = append(pb.cellPtrs[:i], pb.cellPtrs[i+1:]...)
	pb.cellCount--
	if pb.fragmented < 255 {
		pb.fragmented++
	}

	pb.writeHeader()
	pb.writeCellPtrs()
	return nil
}

// CellBytes returns the raw cell bytes starting at the cell pointer for cell i.
func (pb *PageBuilder) CellBytes(i int) []byte {
	if i < 0 || i >= int(pb.cellCount) {
		return nil
	}
	return pb.raw[pb.cellPtrs[i]:]
}

// FindLeafTablePosition returns the (insertion index, exactMatch) for rowID
// in a LeafTable page. exactMatch means a cell with this rowID already
// exists at the returned index.
//
// pageSize/reservedPerPage are needed to decode each cell to read its rowID.
func (pb *PageBuilder) FindLeafTablePosition(rowID int64, pageSize, reservedPerPage uint32) (int, bool, error) {
	lo, hi := 0, int(pb.cellCount)
	for lo < hi {
		mid := (lo + hi) / 2
		cell, _, err := DecodeTableLeafCell(pb.raw[pb.cellPtrs[mid]:], pageSize, reservedPerPage)
		if err != nil {
			return 0, false, err
		}
		switch {
		case cell.RowID == rowID:
			return mid, true, nil
		case cell.RowID < rowID:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return lo, false, nil
}

// Defragment compacts cells to remove gaps. Call when FreeSpace reports
// insufficient room but PageSize - cellPtrEnd - sum(cellSize) suggests
// enough total free bytes exist.
//
// Implementation: rewrite cells to the very end of the page in pointer
// order, then update cellPtrs and cellContentStart.
func (pb *PageBuilder) Defragment(pageSize, reservedPerPage uint32) error {
	cells := make([][]byte, pb.cellCount)
	for i := 0; i < int(pb.cellCount); i++ {
		// Find this cell's encoded length by re-decoding.
		var cellLen int
		switch pb.pageType {
		case LeafTable:
			_, n, err := DecodeTableLeafCell(pb.raw[pb.cellPtrs[i]:], pageSize, reservedPerPage)
			if err != nil {
				return err
			}
			cellLen = n
		case InteriorTable:
			_, n, err := DecodeTableInteriorCell(pb.raw[pb.cellPtrs[i]:])
			if err != nil {
				return err
			}
			cellLen = n
		case LeafIndex:
			_, n, err := DecodeIndexLeafCell(pb.raw[pb.cellPtrs[i]:], pageSize, reservedPerPage)
			if err != nil {
				return err
			}
			cellLen = n
		case InteriorIndex:
			_, n, err := DecodeIndexInteriorCell(pb.raw[pb.cellPtrs[i]:], pageSize, reservedPerPage)
			if err != nil {
				return err
			}
			cellLen = n
		default:
			return ErrUnknownPageType
		}
		buf := make([]byte, cellLen)
		copy(buf, pb.raw[pb.cellPtrs[i]:int(pb.cellPtrs[i])+cellLen])
		cells[i] = buf
	}

	usable := uint32(len(pb.raw)) - reservedPerPage
	// Zero out the usable cell content area (preserving reserved trailer bytes).
	cellPtrEnd := int(pb.cellPtrStart) + int(pb.cellCount)*2
	for j := cellPtrEnd; j < int(usable); j++ {
		pb.raw[j] = 0
	}

	// Rewrite cells from the high end of the usable region downward.
	contentStart := usable
	for i := int(pb.cellCount) - 1; i >= 0; i-- {
		contentStart -= uint32(len(cells[i]))
		copy(pb.raw[contentStart:contentStart+uint32(len(cells[i]))], cells[i])
		pb.cellPtrs[i] = uint16(contentStart)
	}
	pb.cellContentStart = contentStart
	pb.firstFreeblock = 0
	pb.fragmented = 0
	pb.writeHeader()
	pb.writeCellPtrs()
	return nil
}

// writeHeader serialises the b-tree header into raw at headerOff.
func (pb *PageBuilder) writeHeader() {
	off := int(pb.headerOff)
	pb.raw[off] = byte(pb.pageType)
	binary.BigEndian.PutUint16(pb.raw[off+1:off+3], pb.firstFreeblock)
	binary.BigEndian.PutUint16(pb.raw[off+3:off+5], pb.cellCount)
	csb := pb.cellContentStart
	if csb == 65536 {
		csb = 0
	}
	binary.BigEndian.PutUint16(pb.raw[off+5:off+7], uint16(csb))
	pb.raw[off+7] = pb.fragmented
	if pb.pageType.IsInterior() {
		binary.BigEndian.PutUint32(pb.raw[off+8:off+12], pb.rightMost)
	}
}

// writeCellPtrs serialises the cell pointer array.
func (pb *PageBuilder) writeCellPtrs() {
	for i, p := range pb.cellPtrs {
		off := int(pb.cellPtrStart) + i*2
		binary.BigEndian.PutUint16(pb.raw[off:off+2], p)
	}
}

// SetRightMost updates the right-most child pointer (interior pages only).
func (pb *PageBuilder) SetRightMost(child uint32) error {
	if pb.pageType.IsLeaf() {
		return ErrUnknownPageType
	}
	pb.rightMost = child
	pb.writeHeader()
	return nil
}

// RightMost returns the current right-most child pointer (interior pages).
func (pb *PageBuilder) RightMost() uint32 { return pb.rightMost }

// PageType returns the page kind.
func (pb *PageBuilder) PageType() PageType { return pb.pageType }
