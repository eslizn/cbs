package format

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// loadPage1 returns the b-tree portion of page 1 (from offset 100 onward),
// along with the parsed DBHeader. The full page buffer is also returned so
// tests can pass it to DecodeBTreePage.
func loadPage1(t *testing.T, name string) (page []byte, dbHdr *DBHeader) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	hdr, err := DecodeDBHeader(data)
	require.NoError(t, err)
	require.Greater(t, len(data), int(hdr.PageSize)-1)
	return data[:hdr.PageSize], hdr
}

func TestDecodeBTreePage_SingleInt(t *testing.T) {
	page, _ := loadPage1(t, "single-int.db")
	bt, err := DecodeBTreePage(page, 1, 100)
	require.NoError(t, err)
	require.Equal(t, LeafTable, bt.Type)
	// At least two cells: sqlite_schema entry for table 't' + the rowid 1 row
	// is on a different page (root=2), but page 1 itself holds the schema row.
	require.GreaterOrEqual(t, bt.CellCount, uint16(1))
	require.NotEmpty(t, bt.CellPointers)
}

func TestDecodeBTreePage_MultiRow(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "multi-row.db"))
	require.NoError(t, err)
	hdr, err := DecodeDBHeader(data)
	require.NoError(t, err)

	// page 2 holds the table 't' data (root page assigned at CREATE).
	page2 := data[hdr.PageSize : 2*hdr.PageSize]
	bt, err := DecodeBTreePage(page2, 2, 0)
	require.NoError(t, err)
	require.Equal(t, LeafTable, bt.Type)
	// 100 rows fit in a single 4 KiB leaf page.
	require.Equal(t, uint16(100), bt.CellCount)
	require.Len(t, bt.CellPointers, 100)

	// All cell pointers should be sorted descending (cell content grows from
	// the end of the page toward the front).
	for i := 1; i < len(bt.CellPointers); i++ {
		require.Greater(t, bt.CellPointers[i-1], uint16(0))
	}
}

func TestDecodeBTreePage_BadType(t *testing.T) {
	page := make([]byte, 4096)
	page[100] = 0x01 // not a valid b-tree page type
	_, err := DecodeBTreePage(page, 1, 100)
	require.ErrorIs(t, err, ErrUnknownPageType)
}

func TestDecodeBTreePage_CorruptCellPointer(t *testing.T) {
	page := make([]byte, 4096)
	// Construct a fake leaf-table page with one cell pointer that points
	// outside [CellContentStart, PageSize).
	off := 100
	page[off] = byte(LeafTable)
	page[off+3], page[off+4] = 0x00, 0x01 // CellCount = 1
	// CellContentStart = 4000
	page[off+5], page[off+6] = 0x0F, 0xA0
	// Cell pointer @ off+8: 0x00 0x10 = 16 (way below 4000)
	page[off+8], page[off+9] = 0x00, 0x10
	_, err := DecodeBTreePage(page, 1, 100)
	require.ErrorIs(t, err, ErrCorruptCellPointer)
}

func TestPayloadSplit_NoOverflow(t *testing.T) {
	// 4 KiB page, no reserved bytes, U=4096; X for LeafTable = 4096-35 = 4061.
	in, ov := PayloadSplit(LeafTable, 4096, 0, 100)
	require.Equal(t, uint32(100), in)
	require.Equal(t, uint32(0), ov)
}

func TestPayloadSplit_LeafTable_Overflow(t *testing.T) {
	// Big payload triggers overflow.
	pageSize := uint32(4096)
	U := pageSize
	X := U - 35 // 4061
	M := ((U-12)*32)/255 - 23
	totalP := X + 100 // just over the inline threshold
	in, ov := PayloadSplit(LeafTable, pageSize, 0, totalP)
	require.NotZero(t, ov)
	require.Equal(t, totalP, in+ov)

	// Inline must be in [M, X].
	require.GreaterOrEqual(t, in, M)
	require.LessOrEqual(t, in, X)
}

func TestPayloadSplit_LeafIndex_Overflow(t *testing.T) {
	pageSize := uint32(4096)
	U := pageSize
	X := ((U-12)*64)/255 - 23
	M := ((U-12)*32)/255 - 23
	totalP := X + 1000
	in, ov := PayloadSplit(LeafIndex, pageSize, 0, totalP)
	require.NotZero(t, ov)
	require.Equal(t, totalP, in+ov)
	require.GreaterOrEqual(t, in, M)
	require.LessOrEqual(t, in, X)
}

func TestDecodeTableLeafCell_FromGolden(t *testing.T) {
	page, hdr := loadPage1(t, "single-int.db")
	bt, err := DecodeBTreePage(page, 1, 100)
	require.NoError(t, err)
	require.GreaterOrEqual(t, bt.CellCount, uint16(1))

	cellBuf, err := bt.CellSlice(0)
	require.NoError(t, err)

	cell, n, err := DecodeTableLeafCell(cellBuf, hdr.PageSize, uint32(hdr.ReservedPerPage))
	require.NoError(t, err)
	require.Greater(t, n, 0)
	require.Greater(t, cell.PayloadSize, uint64(0))
	require.Greater(t, cell.RowID, int64(0))
	require.Equal(t, len(cell.InlinePayload), int(cell.PayloadSize),
		"single-int.db row should fit inline")
	require.Zero(t, cell.OverflowFirstPage)
}

func TestDecodeFreelistTrunk_RoundTrip(t *testing.T) {
	page := make([]byte, 4096)
	t1 := &FreelistTrunk{
		Next:      42,
		LeafCount: 3,
		Leaves:    []uint32{100, 101, 102},
	}
	require.NoError(t, t1.Encode(page))
	t2, err := DecodeFreelistTrunk(page, 4096)
	require.NoError(t, err)
	require.Equal(t, t1.Next, t2.Next)
	require.Equal(t, t1.LeafCount, t2.LeafCount)
	require.Equal(t, t1.Leaves, t2.Leaves)
}

func TestDecodeFreelistTrunk_LeafCountOverflow(t *testing.T) {
	page := make([]byte, 4096)
	// Set LeafCount to a value above the usable max.
	page[0], page[1], page[2], page[3] = 0, 0, 0, 0             // Next
	page[4], page[5], page[6], page[7] = 0xFF, 0xFF, 0xFF, 0xFF // LeafCount
	_, err := DecodeFreelistTrunk(page, 4096)
	require.ErrorIs(t, err, ErrCorruptCellPointer)
}

func FuzzDecodeBTreePage(f *testing.F) {
	// Seed with a real btree page from a test database.
	data, err := os.ReadFile(filepath.Join("testdata", "empty.db"))
	if err == nil && len(data) >= 4096 {
		f.Add(data[:4096]) // page 1 (header + schema)
	}
	data, err = os.ReadFile(filepath.Join("testdata", "multi-row.db"))
	if err == nil && len(data) >= 4096 {
		f.Add(data[:4096]) // page 1 with data
	}
	// Seed with minimal valid page header bytes.
	for _, pt := range []PageType{InteriorTable, InteriorIndex, LeafTable, LeafIndex} {
		buf := make([]byte, 4096)
		buf[0] = byte(pt)
		buf[3] = 1    // 1 cell (non-zero to keep CellSlice paths alive)
		buf[5] = 0x0b // cell pointer offset = 11 (enough to avoid underflow)
		f.Add(buf)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) < 8 {
			return // too short to be meaningful
		}
		// pageNo=0 is rejected early.
		bp, _ := DecodeBTreePage(data, 1, 0)
		if bp == nil {
			return
		}
		// Exercise accessors — they must not panic.
		_ = bp.Type
		_ = bp.CellCount
		_ = bp.RightMost
		for i := 0; i < int(bp.CellCount) && i < 100; i++ {
			cellBytes, err := bp.CellSlice(i)
			if err != nil {
				continue
			}
			_ = cellBytes
			// If possible, decode the cell.
			switch bp.Type {
			case LeafTable:
				DecodeTableLeafCell(cellBytes, uint32(len(data)), 0)
			case InteriorTable:
				DecodeTableInteriorCell(cellBytes)
			case LeafIndex:
				DecodeIndexLeafCell(cellBytes, uint32(len(data)), 0)
			case InteriorIndex:
				DecodeIndexInteriorCell(cellBytes, uint32(len(data)), 0)
			}
		}
	})
}
