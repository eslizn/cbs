package exec

import (
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/sql/ast"
)

func TestCompileComparisonUsesResolvedAffinityAndCollation(t *testing.T) {
	expr := &ast.BinaryOp{
		Op: "=",
		Left: &ast.ColumnRef{Column: "v", Resolved: &ast.ResolvedColumn{
			ColIndex: 0, SlotIndex: 0, Affinity: uint8(value.AffinityText), Collation: "NOCASE",
		}},
		Right: &ast.Literal{Kind: ast.LitString, Str: "a"},
	}
	eval, err := Compile(expr)
	if err != nil {
		t.Fatal(err)
	}
	got, err := eval(&Row{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("A")}}}, nil)
	if err != nil || got.Kind != format.ValueInt || got.Int != 1 {
		t.Fatalf("got %#v, %v", got, err)
	}
}
