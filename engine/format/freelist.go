package format

import "encoding/binary"

// FreelistTrunk is the parsed contents of a freelist trunk page.
//
// Layout:
//
//	0..3   u32 BE  next trunk page (0 if last)
//	4..7   u32 BE  number of leaf pages stored on this trunk
//	8..    u32[N]  leaf page numbers
//
// Reference: https://www.sqlite.org/fileformat2.html#freelist
type FreelistTrunk struct {
	Next      uint32
	LeafCount uint32
	Leaves    []uint32
}

// MaxFreelistLeavesPerTrunk returns the upper bound on LeafCount for a trunk
// page on a database with the given usable size.
func MaxFreelistLeavesPerTrunk(usableSize uint32) uint32 {
	return (usableSize - 8) / 4
}

// DecodeFreelistTrunk parses a trunk page. usableSize is pageSize - reservedPerPage.
func DecodeFreelistTrunk(page []byte, usableSize uint32) (*FreelistTrunk, error) {
	if uint32(len(page)) < usableSize {
		return nil, ErrShortBuffer
	}
	if usableSize < 8 {
		return nil, ErrShortBuffer
	}
	t := &FreelistTrunk{
		Next:      binary.BigEndian.Uint32(page[0:4]),
		LeafCount: binary.BigEndian.Uint32(page[4:8]),
	}
	if t.LeafCount > MaxFreelistLeavesPerTrunk(usableSize) {
		return nil, ErrCorruptCellPointer
	}
	if t.LeafCount > 0 {
		t.Leaves = make([]uint32, t.LeafCount)
		for i := uint32(0); i < t.LeafCount; i++ {
			off := 8 + i*4
			t.Leaves[i] = binary.BigEndian.Uint32(page[off : off+4])
		}
	}
	return t, nil
}

// Encode writes the trunk page header + leaf array into page. It does NOT
// zero the rest of the page; callers writing a fresh trunk should ensure
// page is zero-initialised first.
func (t *FreelistTrunk) Encode(page []byte) error {
	if uint64(t.LeafCount) > uint64(len(t.Leaves)) || uint64(len(page)) < 8+uint64(t.LeafCount)*4 {
		return ErrShortBuffer
	}
	binary.BigEndian.PutUint32(page[0:4], t.Next)
	binary.BigEndian.PutUint32(page[4:8], t.LeafCount)
	for i := uint32(0); i < t.LeafCount; i++ {
		binary.BigEndian.PutUint32(page[8+i*4:8+(i+1)*4], t.Leaves[i])
	}
	return nil
}
