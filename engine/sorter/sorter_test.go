package sorter_test

import (
	"math"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/sorter"
	valuecmp "github.com/eslizn/cbs/engine/value"
)

func TestCompareKeysNumericBoundaryAndStorageClass(t *testing.T) {
	max := format.Value{Kind: format.ValueInt, Int: math.MaxInt64}
	two63 := format.Value{Kind: format.ValueFloat, Float: 9223372036854775808.0}
	if sorter.CompareKeys([]format.Value{max}, []format.Value{two63}) >= 0 {
		t.Fatal("integer/real boundary comparison lost precision")
	}
	text := format.Value{Kind: format.ValueText, Bytes: []byte("z")}
	blob := format.Value{Kind: format.ValueBlob, Bytes: []byte("a")}
	if sorter.CompareKeys([]format.Value{text}, []format.Value{blob}) >= 0 {
		t.Fatal("TEXT must sort before BLOB")
	}
}

func TestCompareKeysOrderedDescDoesNotNegateMinInt(t *testing.T) {
	min := format.Value{Kind: format.ValueInt, Int: math.MinInt64}
	zero := format.Value{Kind: format.ValueInt, Int: 0}
	orders := []sorter.KeyOrder{{Desc: true}}
	if sorter.CompareKeysOrdered([]format.Value{zero}, []format.Value{min}, orders) >= 0 {
		t.Fatal("zero must precede min int in descending order")
	}
	orders[0] = sorter.KeyOrder{Collation: valuecmp.NoCase}
	a := format.Value{Kind: format.ValueText, Bytes: []byte("A")}
	b := format.Value{Kind: format.ValueText, Bytes: []byte("a")}
	if sorter.CompareKeysOrdered([]format.Value{a}, []format.Value{b}, orders) != 0 {
		t.Fatal("NOCASE order mismatch")
	}
}
