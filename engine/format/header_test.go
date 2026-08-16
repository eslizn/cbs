package format

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func readGolden(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join("testdata", name)
	data, err := os.ReadFile(path)
	require.NoError(t, err, "read %s", path)
	return data
}

func TestDecodeDBHeader_Empty(t *testing.T) {
	buf := readGolden(t, "empty.db")
	h, err := DecodeDBHeader(buf)
	require.NoError(t, err)
	require.Equal(t, uint32(4096), h.PageSize)
	require.Equal(t, FileFormatLegacy, h.WriteVersion)
	require.Equal(t, FileFormatLegacy, h.ReadVersion)
	require.Equal(t, uint8(0), h.ReservedPerPage)
	// Empty (VACUUMed) databases store 0 for both schema_format and
	// text_encoding; the reader treats them as "use defaults" (UTF-8 / latest).
	require.Equal(t, TextEncoding(0), h.TextEncoding)
	require.Equal(t, uint32(0), h.SchemaFormat)
}

func TestDecodeDBHeader_Page512(t *testing.T) {
	buf := readGolden(t, "page-512.db")
	h, err := DecodeDBHeader(buf)
	require.NoError(t, err)
	require.Equal(t, uint32(512), h.PageSize)
}

func TestDecodeDBHeader_WAL(t *testing.T) {
	buf := readGolden(t, "wal-mode.db")
	h, err := DecodeDBHeader(buf)
	require.NoError(t, err)
	require.Equal(t, FileFormatWAL, h.WriteVersion)
	require.Equal(t, FileFormatWAL, h.ReadVersion)
}

func TestDecodeDBHeader_UTF16LE(t *testing.T) {
	buf := readGolden(t, "utf16le.db")
	h, err := DecodeDBHeader(buf)
	require.NoError(t, err)
	require.Equal(t, UTF16LE, h.TextEncoding)
}

func TestDecodeDBHeader_AllSamples(t *testing.T) {
	for _, f := range []string{"empty.db", "single-int.db", "multi-row.db", "page-512.db", "utf16le.db", "wal-mode.db"} {
		t.Run(f, func(t *testing.T) {
			h, err := DecodeDBHeader(readGolden(t, f))
			require.NoError(t, err)
			require.NotNil(t, h)
			require.GreaterOrEqual(t, h.PageSize, uint32(MinPageSize))
			require.LessOrEqual(t, h.PageSize, uint32(MaxPageSize))
		})
	}
}

func TestDecodeDBHeader_Errors(t *testing.T) {
	good := readGolden(t, "empty.db")

	t.Run("short buffer", func(t *testing.T) {
		_, err := DecodeDBHeader(good[:50])
		require.ErrorIs(t, err, ErrShortBuffer)
	})

	t.Run("bad magic", func(t *testing.T) {
		bad := append([]byte(nil), good...)
		bad[0] = 'X'
		_, err := DecodeDBHeader(bad)
		require.ErrorIs(t, err, ErrNotASQLiteDB)
	})

	t.Run("bad page size: 256", func(t *testing.T) {
		bad := append([]byte(nil), good...)
		bad[16], bad[17] = 0x01, 0x00 // 256, below MinPageSize
		// Note: 1 means 65536; 256 is invalid because MinPageSize=512.
		bad[16], bad[17] = 0x01, 0x00 // raw=256
		_, err := DecodeDBHeader(bad)
		// raw=256 is < MinPageSize → ErrInvalidPageSize.
		require.ErrorIs(t, err, ErrInvalidPageSize)
	})

	t.Run("bad page size: not power of two", func(t *testing.T) {
		bad := append([]byte(nil), good...)
		bad[16], bad[17] = 0x07, 0x00 // 1792
		_, err := DecodeDBHeader(bad)
		require.ErrorIs(t, err, ErrInvalidPageSize)
	})

	t.Run("page size encoding 1 -> 65536", func(t *testing.T) {
		bad := append([]byte(nil), good...)
		bad[16], bad[17] = 0x00, 0x01 // 1 -> 65536
		h, err := DecodeDBHeader(bad)
		require.NoError(t, err)
		require.Equal(t, uint32(65536), h.PageSize)
	})

	t.Run("bad payload fraction", func(t *testing.T) {
		bad := append([]byte(nil), good...)
		bad[21] = 100 // must be 64
		_, err := DecodeDBHeader(bad)
		require.ErrorIs(t, err, ErrUnsupportedPayloadFraction)
	})

	t.Run("invalid text encoding", func(t *testing.T) {
		bad := append([]byte(nil), good...)
		// offset 56..60: text encoding (BE u32). Set to 4 (invalid).
		bad[59] = 4
		_, err := DecodeDBHeader(bad)
		require.ErrorIs(t, err, ErrInvalidTextEncoding)
	})

	t.Run("text encoding 0 is allowed", func(t *testing.T) {
		bad := append([]byte(nil), good...)
		bad[56], bad[57], bad[58], bad[59] = 0, 0, 0, 0
		_, err := DecodeDBHeader(bad)
		require.NoError(t, err)
	})

	t.Run("text encoding 0 is allowed", func(t *testing.T) {
		bad := append([]byte(nil), good...)
		bad[56], bad[57], bad[58], bad[59] = 0, 0, 0, 0
		_, err := DecodeDBHeader(bad)
		require.NoError(t, err)
	})

	t.Run("invalid schema format 5", func(t *testing.T) {
		bad := append([]byte(nil), good...)
		bad[44], bad[45], bad[46], bad[47] = 0, 0, 0, 5
		_, err := DecodeDBHeader(bad)
		require.ErrorIs(t, err, ErrUnsupportedSchemaFormat)
	})

	t.Run("schema format 0 is allowed", func(t *testing.T) {
		bad := append([]byte(nil), good...)
		bad[44], bad[45], bad[46], bad[47] = 0, 0, 0, 0
		_, err := DecodeDBHeader(bad)
		require.NoError(t, err)
	})

	t.Run("invalid read version", func(t *testing.T) {
		bad := append([]byte(nil), good...)
		bad[19] = 3 // only 1, 2 valid
		_, err := DecodeDBHeader(bad)
		require.ErrorIs(t, err, ErrUnsupportedReadVersion)
	})
}

func TestEncodeDBHeader_RoundTrip(t *testing.T) {
	for _, f := range []string{"empty.db", "single-int.db", "page-512.db", "wal-mode.db", "utf16le.db"} {
		t.Run(f, func(t *testing.T) {
			orig := readGolden(t, f)
			h, err := DecodeDBHeader(orig)
			require.NoError(t, err)

			out := make([]byte, HeaderSize)
			require.NoError(t, h.Encode(out))

			// The first 100 bytes of the file equal our encoded header,
			// because we faithfully read every field SQLite uses.
			require.Equal(t, orig[:HeaderSize], out, "header round-trip mismatch for %s", f)
		})
	}
}

func TestEncodeDBHeader_ShortBuffer(t *testing.T) {
	h := &DBHeader{PageSize: 4096, WriteVersion: 1, ReadVersion: 1, SchemaFormat: 4, TextEncoding: UTF8}
	out := make([]byte, 50)
	err := h.Encode(out)
	require.ErrorIs(t, err, ErrShortBuffer)
}

// ensure errors.Is works through join+invalidValueError wrapping.
func TestErrorsIsThroughJoin(t *testing.T) {
	bad := append([]byte(nil), readGolden(t, "empty.db")...)
	bad[16], bad[17] = 0x07, 0x00
	_, err := DecodeDBHeader(bad)
	require.True(t, errors.Is(err, ErrInvalidPageSize))
}

func FuzzDecodeDBHeader(f *testing.F) {
	for _, name := range []string{"empty.db", "wal-mode.db"} {
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = DecodeDBHeader(data)
	})
}
