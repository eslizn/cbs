package value

import (
	"math"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/stretchr/testify/require"
)

func TestTruth_FloatAndLeadingReal(t *testing.T) {
	// Float values: NaN, 0, non-zero.
	b, isNull := Truth(format.Value{Kind: format.ValueFloat, Float: math.NaN()})
	require.False(t, b)
	require.False(t, isNull)
	b, _ = Truth(format.Value{Kind: format.ValueFloat, Float: 0})
	require.False(t, b)
	b, _ = Truth(format.Value{Kind: format.ValueFloat, Float: 1.5})
	require.True(t, b)

	// Text/Blob leading real parsing covering whitespace, sign, frac, exponent, no digits, overflow.
	cases := []struct {
		text string
		want bool
	}{
		{"", false},
		{"   abc", false},
		{"  +0.0xyz", false},
		{"  -0.5abc", true},
		{" \t\n\r\f\v+1.25e+2foo", true},
		{"2E-1bar", true},
		{"1e999", true},
		{"1e-999", false},
		{"1e+", true}, // invalid exponent ignored -> parses "1"
	}
	for _, tc := range cases {
		got, isNull := Truth(format.Value{Kind: format.ValueText, Bytes: []byte(tc.text)})
		require.False(t, isNull, tc.text)
		require.Equal(t, tc.want, got, tc.text)
	}
}
