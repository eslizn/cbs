package format

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDecodeVarint(t *testing.T) {
	cases := []struct {
		name  string
		bytes []byte
		want  int64
		n     int
	}{
		{"zero", []byte{0x00}, 0, 1},
		{"one", []byte{0x01}, 1, 1},
		{"max single byte", []byte{0x7F}, 127, 1},
		{"two bytes 128", []byte{0x81, 0x00}, 128, 2},
		{"two bytes 129", []byte{0x81, 0x01}, 129, 2},
		{"two bytes 16383", []byte{0xFF, 0x7F}, 16383, 2},
		{"three bytes 16384", []byte{0x81, 0x80, 0x00}, 16384, 3},
		{"three bytes 2097151", []byte{0xFF, 0xFF, 0x7F}, 2097151, 3},
		{"nine bytes max u64", []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, -1, 9},
		{"nine bytes 1<<57", []byte{0x81, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00}, 1 << 57, 9},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, n, err := DecodeVarint(c.bytes)
			require.NoError(t, err)
			require.Equal(t, c.n, n)
			require.Equal(t, c.want, got)
		})
	}
}

func TestDecodeVarint_Errors(t *testing.T) {
	cases := []struct {
		name  string
		bytes []byte
	}{
		{"empty", nil},
		{"truncated 2-byte", []byte{0x81}},
		{"truncated 3-byte", []byte{0x81, 0x80}},
		{"truncated 9-byte", []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := DecodeVarint(c.bytes)
			require.ErrorIs(t, err, ErrShortVarint)
		})
	}
}

func TestVarintSize(t *testing.T) {
	cases := []struct {
		name string
		v    int64
		want int
	}{
		{"0", 0, 1},
		{"127", 127, 1},
		{"128", 128, 2},
		{"16383", 16383, 2},
		{"16384", 16384, 3},
		{"2097151", 2097151, 3},
		{"2097152", 2097152, 4},
		{"max int32", 1 << 31, 5},
		{"large", 1 << 49, 8},
		{"larger", 1 << 56, 9},
		{"max u64 / -1", -1, 9},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, VarintSize(c.v))
		})
	}
}

func TestEncodeVarint_RoundTrip(t *testing.T) {
	values := []int64{
		0, 1, 2, 63, 64, 127, 128, 129, 255, 256,
		16383, 16384, 16385,
		2097151, 2097152,
		1 << 28, 1 << 35, 1 << 42, 1 << 49, 1 << 56,
		-1, -2, -1 << 32, 1 << 62, -(1 << 62),
	}
	for _, v := range values {
		buf := make([]byte, maxVarintBytes)
		n := EncodeVarint(v, buf)
		require.Equal(t, VarintSize(v), n, "v=%d", v)

		got, n2, err := DecodeVarint(buf[:n])
		require.NoError(t, err, "v=%d", v)
		require.Equal(t, n, n2, "v=%d", v)
		require.Equal(t, v, got, "v=%d", v)
	}
}

func FuzzDecodeVarint(f *testing.F) {
	seeds := [][]byte{
		{0x00},
		{0x7F},
		{0x81, 0x00},
		{0xFF, 0x7F},
		{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		// Goal: must not panic for any input.
		_, _, _ = DecodeVarint(data)
	})
}

func BenchmarkDecodeVarint_Single(b *testing.B) {
	buf := []byte{0x42}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, _ = DecodeVarint(buf)
	}
}

func BenchmarkDecodeVarint_Nine(b *testing.B) {
	buf := []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, _ = DecodeVarint(buf)
	}
}
