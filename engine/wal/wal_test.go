package wal

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// readGolden returns the bytes of a sample WAL file under testdata/.
func readGolden(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return data
}

// ---- Checksum ------------------------------------------------------------

func TestChecksum_KnownVector(t *testing.T) {
	// Hand-computed: input = 16 zero bytes -> S1, S2 stay 0.
	c := Checksum{}
	c.Update(make([]byte, 16), binary.LittleEndian)
	require.Equal(t, uint32(0), c.S1)
	require.Equal(t, uint32(0), c.S2)
}

func TestChecksum_Continuation(t *testing.T) {
	// Folding the same buffer in two halves must match folding it once.
	full := []byte{
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10,
		0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18,
	}
	a := Checksum{}
	a.Update(full, binary.LittleEndian)

	b := Checksum{}
	b.Update(full[:8], binary.LittleEndian)
	b.Update(full[8:16], binary.LittleEndian)
	b.Update(full[16:], binary.LittleEndian)

	require.Equal(t, a, b)
}

func TestChecksum_LEvsBE(t *testing.T) {
	// Different byte orders produce different sums for the same bytes.
	buf := make([]byte, 8)
	binary.LittleEndian.PutUint32(buf[0:4], 0x12345678)
	binary.LittleEndian.PutUint32(buf[4:8], 0xABCDEF01)
	le := Checksum{}
	le.Update(buf, binary.LittleEndian)
	be := Checksum{}
	be.Update(buf, binary.BigEndian)
	require.NotEqual(t, le, be)
}

func TestChecksum_IgnoresTrailingShortBytes(t *testing.T) {
	full := make([]byte, 8)
	a := Checksum{}
	a.Update(full, binary.LittleEndian)

	// Append 1..7 stray bytes; result must be unchanged.
	for n := 1; n <= 7; n++ {
		short := make([]byte, 8+n)
		copy(short, full)
		b := Checksum{}
		b.Update(short, binary.LittleEndian)
		require.Equal(t, a, b, "n=%d", n)
	}
}

// ---- Header --------------------------------------------------------------

func TestHeader_RoundTrip(t *testing.T) {
	h := &Header{
		Magic:         MagicLE,
		FormatVersion: FormatVersion,
		PageSize:      4096,
		CheckpointSeq: 7,
		Salt1:         0xCAFEBABE,
		Salt2:         0xDEADBEEF,
	}
	buf := make([]byte, HeaderSize)
	require.NoError(t, h.Encode(buf))

	got, err := DecodeHeader(buf)
	require.NoError(t, err)
	require.Equal(t, h.Magic, got.Magic)
	require.Equal(t, h.FormatVersion, got.FormatVersion)
	require.Equal(t, h.PageSize, got.PageSize)
	require.Equal(t, h.CheckpointSeq, got.CheckpointSeq)
	require.Equal(t, h.Salt1, got.Salt1)
	require.Equal(t, h.Salt2, got.Salt2)
}

func TestHeader_DecodeGolden(t *testing.T) {
	data := readGolden(t, "sample.db-wal")
	require.GreaterOrEqual(t, len(data), HeaderSize)
	h, err := DecodeHeader(data[:HeaderSize])
	require.NoError(t, err)

	// We expect the LE magic on amd64/arm64 hosts (sqlite3 picks LE on
	// little-endian machines).
	require.Equal(t, MagicLE, h.Magic)
	require.Equal(t, FormatVersion, h.FormatVersion)
	require.Equal(t, uint32(4096), h.PageSize)
}

func TestHeader_BadMagic(t *testing.T) {
	buf := make([]byte, HeaderSize)
	binary.BigEndian.PutUint32(buf[0:4], 0xDEADBEEF)
	binary.BigEndian.PutUint32(buf[4:8], FormatVersion)
	_, err := DecodeHeader(buf)
	require.ErrorIs(t, err, ErrInvalidMagic)
}

func TestHeader_BadVersion(t *testing.T) {
	h := &Header{
		Magic: MagicLE, FormatVersion: 9999, PageSize: 4096,
	}
	buf := make([]byte, HeaderSize)
	require.NoError(t, h.Encode(buf))
	_, err := DecodeHeader(buf)
	require.ErrorIs(t, err, ErrUnsupportedVersion)
}

func TestHeader_TamperedChecksum(t *testing.T) {
	h := &Header{
		Magic: MagicLE, FormatVersion: FormatVersion,
		PageSize: 4096, Salt1: 1, Salt2: 2,
	}
	buf := make([]byte, HeaderSize)
	require.NoError(t, h.Encode(buf))

	// Flip a byte in the body but leave the cksum intact -> mismatch.
	buf[12] ^= 0x01
	_, err := DecodeHeader(buf)
	require.ErrorIs(t, err, ErrChecksumMismatch)
}

func TestHeader_ShortBuffer(t *testing.T) {
	_, err := DecodeHeader(make([]byte, 16))
	require.ErrorIs(t, err, ErrShortBuffer)
}

// ---- Frame header --------------------------------------------------------

func TestFrameHeader_RoundTrip(t *testing.T) {
	fh := FrameHeader{
		PageNo:     5,
		CommitSize: 100,
		Salt1:      0xCAFEBABE,
		Salt2:      0xDEADBEEF,
		Cksum1:     0xAAAAAAAA,
		Cksum2:     0xBBBBBBBB,
	}
	buf := make([]byte, FrameHeaderSize)
	require.NoError(t, fh.Encode(buf))
	got, err := DecodeFrameHeader(buf)
	require.NoError(t, err)
	require.Equal(t, fh, got)
}

func TestFrameHeader_DecodeGolden(t *testing.T) {
	data := readGolden(t, "sample.db-wal")
	require.GreaterOrEqual(t, len(data), HeaderSize+FrameHeaderSize)
	fh, err := DecodeFrameHeader(data[HeaderSize : HeaderSize+FrameHeaderSize])
	require.NoError(t, err)
	require.NotZero(t, fh.PageNo)
}

// ---- Frame chain ---------------------------------------------------------

// TestGoldenWAL_FrameChainValid walks every frame in the sqlite3-CLI sample,
// computing cksum_v1 over (frame_header[0..8] || page) chained from the
// header initial state, and verifies it matches the per-frame stored cksum.
//
// Salt mismatch or checksum drift truncates the chain -- this is the
// standard recovery rule (design 03 §6.3).
func TestGoldenWAL_FrameChainValid(t *testing.T) {
	data := readGolden(t, "sample.db-wal")
	h, err := DecodeHeader(data[:HeaderSize])
	require.NoError(t, err)
	order := byteOrderForMagic(h.Magic)

	// Initial cksum state for first frame = the header self-cksum, which is
	// stored at bytes [24..32). DecodeHeader has already verified those.
	c := Checksum{S1: h.HeaderCksum1, S2: h.HeaderCksum2}

	pageSize := int(h.PageSize)
	frameSize := FrameSize(pageSize)
	body := data[HeaderSize:]
	require.Equal(t, 0, len(body)%frameSize, "WAL body must be N×frameSize")

	frames := len(body) / frameSize
	require.Greater(t, frames, 0, "sample should contain at least one frame")

	commitSeen := false
	for i := 0; i < frames; i++ {
		off := i * frameSize
		fh, err := DecodeFrameHeader(body[off : off+FrameHeaderSize])
		require.NoError(t, err)
		require.Equal(t, h.Salt1, fh.Salt1, "frame %d salt1", i)
		require.Equal(t, h.Salt2, fh.Salt2, "frame %d salt2", i)

		// Continue cksum: first frame_header[0..8] then the page payload.
		c.Update(body[off:off+8], order)
		c.Update(body[off+FrameHeaderSize:off+frameSize], order)
		require.Equal(t, fh.Cksum1, c.S1, "frame %d cksum1", i)
		require.Equal(t, fh.Cksum2, c.S2, "frame %d cksum2", i)

		if fh.CommitSize != 0 {
			commitSeen = true
		}
	}
	require.True(t, commitSeen, "sample should contain at least one commit frame")
}
