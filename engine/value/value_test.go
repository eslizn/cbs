package value_test

import (
	"math"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/value"
)

func vi(v int64) format.Value   { return format.Value{Kind: format.ValueInt, Int: v} }
func vf(v float64) format.Value { return format.Value{Kind: format.ValueFloat, Float: v} }
func vt(v string) format.Value  { return format.Value{Kind: format.ValueText, Bytes: []byte(v)} }
func vb(v string) format.Value  { return format.Value{Kind: format.ValueBlob, Bytes: []byte(v)} }

func TestNumericBoundaryComparison(t *testing.T) {
	if value.Compare(vi(math.MaxInt64), vf(9223372036854775808.0)) >= 0 {
		t.Fatal("max int64 must compare below 2^63 float")
	}
	if value.Compare(vi(9007199254740993), vf(9007199254740992)) <= 0 {
		t.Fatal("comparison lost integer precision")
	}
	if value.Compare(vi(1), vf(1)) != 0 || value.Key([]format.Value{vi(1)}) != value.Key([]format.Value{vf(1)}) {
		t.Fatal("numeric equality and key equality diverged")
	}
}

func TestStorageClassAndCollation(t *testing.T) {
	if value.Compare(vt("z"), vb("a")) >= 0 {
		t.Fatal("TEXT must sort before BLOB independent of bytes")
	}
	if value.CompareCollated(vt("AbC"), vt("aBc"), value.NoCase) != 0 {
		t.Fatal("ASCII NOCASE mismatch")
	}
	if value.CompareCollated(vt("Ä"), vt("ä"), value.NoCase) == 0 {
		t.Fatal("SQLite NOCASE must not fold non-ASCII")
	}
	if value.CompareCollated(vt("x  "), vt("x"), value.RTrim) != 0 {
		t.Fatal("RTRIM mismatch")
	}
}

func TestAffinityAndNullTruth(t *testing.T) {
	got := value.ApplyAffinity(vt("3.0e+5"), value.AffinityNumeric)
	if got.Kind != format.ValueInt || got.Int != 300000 {
		t.Fatalf("numeric affinity: %#v", got)
	}
	if truth, null := value.Truth(format.Value{Kind: format.ValueNull}); truth || !null {
		t.Fatalf("NULL truth=(%v,%v)", truth, null)
	}
}

func TestAffinityRealToIntegerConversion(t *testing.T) {
	// SQLite sqlite3VdbeIntegerAffinity: a REAL that round-trips exactly
	// through int64 becomes INTEGER for INTEGER/NUMERIC affinity, except
	// the extreme int64 values. REAL affinity keeps the value real.
	for _, aff := range []value.Affinity{value.AffinityInteger, value.AffinityNumeric} {
		got := value.ApplyAffinity(vf(4.0), aff)
		if got.Kind != format.ValueInt || got.Int != 4 {
			t.Fatalf("affinity %d: 4.0 -> %#v, want integer 4", aff, got)
		}
		got = value.ApplyAffinity(vf(4.5), aff)
		if got.Kind != format.ValueFloat || got.Float != 4.5 {
			t.Fatalf("affinity %d: 4.5 -> %#v, want real 4.5", aff, got)
		}
		got = value.ApplyAffinity(vf(float64(math.MinInt64)), aff)
		if got.Kind != format.ValueFloat {
			t.Fatalf("affinity %d: smallest int64 -> %#v, want real", aff, got)
		}
		got = value.ApplyAffinity(vf(9223372036854775808.0), aff)
		if got.Kind != format.ValueFloat {
			t.Fatalf("affinity %d: 2^63 -> %#v, want real", aff, got)
		}
	}
	got := value.ApplyAffinity(vf(4.0), value.AffinityReal)
	if got.Kind != format.ValueFloat || got.Float != 4.0 {
		t.Fatalf("real affinity: 4.0 -> %#v, want real 4.0", got)
	}
	got = value.ApplyAffinity(vi(5), value.AffinityReal)
	if got.Kind != format.ValueFloat || got.Float != 5.0 {
		t.Fatalf("real affinity: 5 -> %#v, want real 5.0", got)
	}
}
