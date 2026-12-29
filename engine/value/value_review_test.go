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

func TestApplyAffinity_Int64BoundaryAndWhitespace(t *testing.T) {
	// Exact MinInt64 stays ValueInt.
	vMin := ApplyAffinity(format.Value{Kind: format.ValueText, Bytes: []byte("-9223372036854775808")}, AffinityInteger)
	require.Equal(t, format.ValueInt, vMin.Kind)
	require.Equal(t, int64(math.MinInt64), vMin.Int)

	// Overflow below MinInt64 must fall back to ValueFloat, not clamp to MinInt64.
	vBelow := ApplyAffinity(format.Value{Kind: format.ValueText, Bytes: []byte("-9223372036854775809")}, AffinityInteger)
	require.Equal(t, format.ValueFloat, vBelow.Kind)

	// Float literal equal to MinInt64.0 has float64 == -2^63, which cannot round-trip without ambiguity in SQLite's strict (< MaxInt64 && > MinInt64) rule -> ValueFloat.
	vMinReal := ApplyAffinity(format.Value{Kind: format.ValueText, Bytes: []byte("-9223372036854775808.0")}, AffinityInteger)
	require.Equal(t, format.ValueFloat, vMinReal.Kind)

	// Non-ASCII NBSP (\u00a0) is NOT trimmed as numeric whitespace in SQLite.
	vNBSP := ApplyAffinity(format.Value{Kind: format.ValueText, Bytes: []byte("\u00a0123")}, AffinityNumeric)
	require.Equal(t, format.ValueText, vNBSP.Kind)
}
