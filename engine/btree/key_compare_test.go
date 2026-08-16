package btree

import (
	"testing"

	"github.com/eslizn/cbs/engine/format"
)

func TestCompareRecords_DescAndCollate(t *testing.T) {
	a := format.Record{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("a")}}}
	c := format.Record{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("c")}}}
	if got := CompareRecords(a, c, nil); got >= 0 {
		t.Fatalf("BINARY ASC: a < c want negative, got %d", got)
	}
	if got := CompareRecords(a, c, []KeySpec{{Desc: true}}); got <= 0 {
		t.Fatalf("DESC: a > c under inverted order want positive, got %d", got)
	}

	alpha := format.Record{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("Alpha")}}}
	beta := format.Record{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("beta")}}}
	if got := CompareRecords(alpha, beta, []KeySpec{{Collation: "NOCASE"}}); got >= 0 {
		t.Fatalf("NOCASE: Alpha < beta want negative, got %d", got)
	}
	if got := CompareRecordPrefix(alpha, []format.Value{{Kind: format.ValueText, Bytes: []byte("alpha")}}, []KeySpec{{Collation: "NOCASE"}}); got != 0 {
		t.Fatalf("NOCASE prefix equality: got %d", got)
	}
}
