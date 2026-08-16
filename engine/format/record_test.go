package format

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSerialType_Sizes(t *testing.T) {
	cases := []struct {
		st   SerialType
		size int
	}{
		{0, 0},
		{1, 1},
		{2, 2},
		{3, 3},
		{4, 4},
		{5, 6},
		{6, 8},
		{7, 8},
		{8, 0},
		{9, 0},
		{12, 0}, // BLOB len 0
		{14, 1}, // BLOB len 1
		{20, 4}, // BLOB len 4
		{13, 0}, // TEXT len 0
		{15, 1}, // TEXT len 1
		{21, 4}, // TEXT len 4
		{30, 9}, // BLOB len 9
		{31, 9}, // TEXT len 9
	}
	for _, c := range cases {
		require.Equal(t, c.size, c.st.Size(), "st=%d", c.st)
	}
	// Reserved
	require.Equal(t, -1, SerialType(10).Size())
	require.Equal(t, -1, SerialType(11).Size())
}

func TestSerialType_Predicates(t *testing.T) {
	require.True(t, SerialType(0).IsNull())
	require.True(t, SerialType(1).IsInt())
	require.True(t, SerialType(7).IsFloat())
	require.True(t, SerialType(8).IsInt())
	require.True(t, SerialType(9).IsInt())
	require.True(t, SerialType(12).IsBlob())
	require.True(t, SerialType(14).IsBlob())
	require.False(t, SerialType(14).IsText())
	require.True(t, SerialType(13).IsText())
	require.True(t, SerialType(15).IsText())
	require.False(t, SerialType(15).IsBlob())
}

func TestDecodeRecord_Mixed(t *testing.T) {
	// Construct a small record manually:
	//   col0: INT 42  (serial 1, body=0x2A)
	//   col1: TEXT "hi" (serial 13+2*2=17, body="hi")
	//   col2: NULL (serial 0)
	//
	// Header layout: header_size_varint || serials...
	//
	// We'll compute manually:
	//   serials = 1, 17, 0  (3 varints, each 1 byte)
	//   header_size = 1 (the size varint itself) + 3 = 4
	//
	header := []byte{0x04, 0x01, 0x11, 0x00}
	body := []byte{0x2A, 'h', 'i'}
	buf := append(append([]byte{}, header...), body...)

	rec, n, err := DecodeRecord(buf)
	require.NoError(t, err)
	require.Equal(t, len(buf), n)
	require.Equal(t, uint64(4), rec.HeaderSize)
	require.Len(t, rec.Values, 3)

	require.Equal(t, ValueInt, rec.Values[0].Kind)
	require.Equal(t, int64(42), rec.Values[0].Int)

	require.Equal(t, ValueText, rec.Values[1].Kind)
	require.Equal(t, "hi", string(rec.Values[1].Bytes))

	require.Equal(t, ValueNull, rec.Values[2].Kind)
}

func TestDecodeRecord_Constants8And9(t *testing.T) {
	// Two columns: serial 8 (constant 0), serial 9 (constant 1).
	// serials are 1 byte each; header = size varint(1) + 2 = 3
	buf := []byte{0x03, 0x08, 0x09}
	rec, n, err := DecodeRecord(buf)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.Len(t, rec.Values, 2)
	require.Equal(t, int64(0), rec.Values[0].Int)
	require.Equal(t, int64(1), rec.Values[1].Int)
}

func TestDecodeRecord_BadHeaderSize(t *testing.T) {
	// header_size = 100 but buffer is only 4 bytes.
	buf := []byte{0x64, 0x01}
	_, _, err := DecodeRecord(buf)
	require.ErrorIs(t, err, ErrInvalidSerialType)
}

func TestDecodeRecord_ReservedSerialType(t *testing.T) {
	// Single column with reserved serial type 10.
	// header_size varint = 2 (for header_size + serial 10)
	buf := []byte{0x02, 0x0A}
	_, _, err := DecodeRecord(buf)
	require.ErrorIs(t, err, ErrInvalidSerialType)
}

func TestLoadSchema_SingleInt(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "single-int.db"))
	require.NoError(t, err)
	hdr, err := DecodeDBHeader(data)
	require.NoError(t, err)

	fetch := func(pgno uint32) ([]byte, error) {
		off := (pgno - 1) * hdr.PageSize
		end := off + hdr.PageSize
		if end > uint32(len(data)) {
			return nil, ErrShortBuffer
		}
		return data[off:end], nil
	}

	encoding := hdr.TextEncoding
	if encoding == 0 {
		encoding = UTF8
	}
	entries, err := LoadSchema(fetch, encoding, hdr.PageSize, uint32(hdr.ReservedPerPage))
	require.NoError(t, err)
	require.Len(t, entries, 1)

	e := entries[0]
	require.Equal(t, "table", e.Type)
	require.Equal(t, "t", e.Name)
	require.Equal(t, "t", e.TableName)
	require.Equal(t, "CREATE TABLE t(a)", e.SQL)
	require.Greater(t, e.RootPage, uint32(0))
}

func TestLoadSchema_MultiRow(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "multi-row.db"))
	require.NoError(t, err)
	hdr, err := DecodeDBHeader(data)
	require.NoError(t, err)

	fetch := func(pgno uint32) ([]byte, error) {
		off := (pgno - 1) * hdr.PageSize
		end := off + hdr.PageSize
		if end > uint32(len(data)) {
			return nil, ErrShortBuffer
		}
		return data[off:end], nil
	}
	encoding := hdr.TextEncoding
	if encoding == 0 {
		encoding = UTF8
	}
	entries, err := LoadSchema(fetch, encoding, hdr.PageSize, uint32(hdr.ReservedPerPage))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "t", entries[0].Name)
	require.Equal(t, "CREATE TABLE t(a INTEGER, b TEXT)", entries[0].SQL)
}

func TestLoadSchema_UTF16LE(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "utf16le.db"))
	require.NoError(t, err)
	hdr, err := DecodeDBHeader(data)
	require.NoError(t, err)

	fetch := func(pgno uint32) ([]byte, error) {
		off := (pgno - 1) * hdr.PageSize
		end := off + hdr.PageSize
		return data[off:end], nil
	}
	entries, err := LoadSchema(fetch, hdr.TextEncoding, hdr.PageSize, uint32(hdr.ReservedPerPage))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "t", entries[0].Name)
	require.Contains(t, entries[0].SQL, "CREATE TABLE")
}

func FuzzDecodeRecord(f *testing.F) {
	seeds := [][]byte{
		{0x03, 0x01, 0x42},
		{0x04, 0x01, 0x11, 0x00, 0x2A, 'h', 'i'},
		{0x02, 0x09},
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, _ = DecodeRecord(data)
	})
}
