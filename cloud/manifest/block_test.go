package manifest

import (
	"bytes"
	"crypto/md5"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBlockID_Validate(t *testing.T) {
	cases := []struct {
		name      string
		id        BlockID
		nameBytes int
		wantErr   error
	}{
		{"ok 16", make(BlockID, 16), 16, nil},
		{"ok 24", make(BlockID, 24), 24, nil},
		{"ok 32", make(BlockID, 32), 32, nil},
		{"size mismatch", make(BlockID, 15), 16, ErrInvalidBlockID},
		{"nameBytes too small", make(BlockID, 8), 8, ErrInvalidNameBytes},
		{"nameBytes too big", make(BlockID, 33), 33, ErrInvalidNameBytes},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.id.Validate(c.nameBytes)
			if c.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, c.wantErr)
			}
		})
	}
}

func TestBlockID_StringAndFilename(t *testing.T) {
	id := BlockID{0xAB, 0xcd, 0x12, 0x34}
	// String returns upper-case hex regardless of input casing.
	require.Equal(t, "ABCD1234", id.String())
	require.Equal(t, "ABCD1234.bcv", id.Filename())
}

func TestParseID_RoundTrip(t *testing.T) {
	for _, n := range []int{12, 16, 24, 32} {
		id := make(BlockID, n)
		for i := range id {
			id[i] = byte(i * 7)
		}
		filename := id.Filename()
		got, err := ParseID(filename, n)
		require.NoError(t, err)
		require.True(t, bytes.Equal(id, got), "n=%d", n)
	}
}

func TestParseID_RejectsLowerCase(t *testing.T) {
	id := BlockID{0xab, 0xcd}
	upper := strings.ToUpper("abcd") + ".bcv"
	lower := "abcd.bcv"
	_ = id

	got, err := ParseID(upper, 2) // nameBytes 2 is invalid (< Min) but format ok
	require.ErrorIs(t, err, ErrInvalidNameBytes)
	_ = got

	// Now test with valid nameBytes 16 but lower-case hex.
	full := make(BlockID, 16)
	for i := range full {
		full[i] = 0xAB // produces "AB" hex pairs that differ in case
	}
	upperName := full.Filename()
	require.Contains(t, upperName, "AB")
	require.NotContains(t, upperName, "ab")
	_, err = ParseID(strings.ToLower(upperName), 16)
	require.ErrorIs(t, err, ErrInvalidBlockID)
	_ = lower
}

func TestParseID_BadInputs(t *testing.T) {
	cases := []struct {
		name      string
		s         string
		nameBytes int
	}{
		{"missing suffix", "AABB", 2},
		{"length mismatch", "AABBCCDD.bcv", 16}, // 4 bytes hex but expecting 16 → 32 hex chars
		{"non-hex chars", "ZZZZ.bcv", 2},
		{"empty", "", 16},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseID(c.s, c.nameBytes)
			require.Error(t, err)
		})
	}
}

func TestMakeID_24Bytes_HasMD5Prefix(t *testing.T) {
	content := []byte("hello world")
	id, err := MakeID(content, 24, nil)
	require.NoError(t, err)
	require.Len(t, id, 24)
	expected := md5.Sum(content)
	require.True(t, bytes.Equal(id[:16], expected[:]),
		"first 16 bytes must be MD5(content)")
	// Trailing 8 bytes should be (overwhelmingly likely) non-zero from
	// crypto/rand.
	tailZero := true
	for _, b := range id[16:] {
		if b != 0 {
			tailZero = false
			break
		}
	}
	require.False(t, tailZero, "random tail unexpectedly all zero")
}

func TestMakeID_32Bytes_HasMD5Prefix(t *testing.T) {
	content := []byte("foo")
	id, err := MakeID(content, 32, nil)
	require.NoError(t, err)
	require.Len(t, id, 32)
	expected := md5.Sum(content)
	require.True(t, bytes.Equal(id[:16], expected[:]))
}

func TestMakeID_16Bytes_AllRandom(t *testing.T) {
	// With nameBytes < 24 we don't write MD5, just random.
	content := []byte("hello")
	id1, err := MakeID(content, 16, nil)
	require.NoError(t, err)
	id2, err := MakeID(content, 16, nil)
	require.NoError(t, err)
	require.False(t, bytes.Equal(id1, id2), "two random IDs for same content must differ")
}

func TestMakeID_DeterministicWithCustomReader(t *testing.T) {
	// Inject a deterministic reader; verify id bytes are exact.
	content := []byte("xyz")

	// 24-byte: prefix is MD5; tail (8 bytes) comes from reader.
	zeros := bytes.NewReader(make([]byte, 8))
	id, err := MakeID(content, 24, zeros)
	require.NoError(t, err)
	require.Len(t, id, 24)
	require.True(t, bytes.Equal(id[16:], make([]byte, 8)))

	// 16-byte: all from reader.
	pattern := bytes.NewReader([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
	id, err = MakeID(content, 16, pattern)
	require.NoError(t, err)
	require.True(t, bytes.Equal(id, []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}))
}

func TestMakeID_InvalidNameBytes(t *testing.T) {
	_, err := MakeID([]byte("x"), 8, nil)
	require.ErrorIs(t, err, ErrInvalidNameBytes)
	_, err = MakeID([]byte("x"), 64, nil)
	require.ErrorIs(t, err, ErrInvalidNameBytes)
}
