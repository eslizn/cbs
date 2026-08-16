package exec

import (
	"testing"

	"github.com/eslizn/cbs/engine/format"
)

// TestSortBufferedRowsNullFirst verifies that set-operation output is
// emitted in compound-key order with NULLs first (SQLite's ephemeral
// b-tree scan order).
func TestSortBufferedRowsNullFirst(t *testing.T) {
	rows := []*Row{
		{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: 2}}},
		{Values: []format.Value{{Kind: format.ValueNull}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: 3}}},
	}
	keys := [][]format.Value{
		{{Kind: format.ValueInt, Int: 1}},
		{{Kind: format.ValueInt, Int: 2}},
		{{Kind: format.ValueNull}},
		{{Kind: format.ValueInt, Int: 3}},
	}
	out := sortBufferedRows(rows, keys)
	if out[0].Values[0].Kind != format.ValueNull {
		t.Fatalf("NULL should sort first, got %d rows", len(out))
	}
	if got := out[3].Values[0].Int; got != 3 {
		t.Fatalf("last row should be 3, got %d", got)
	}
}
