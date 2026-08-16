package exec

import (
	"bytes"
	"context"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/sql/ast"
)

func TestEvalContextCarriesParametersAndRuntime(t *testing.T) {
	runtime := NewRuntime()
	rowID := int64(42)
	runtime.RecordStatement(3, &rowID)
	evalContext := NewEvalContext(context.Background(), []format.Value{{Kind: format.ValueInt, Int: 7}}, runtime)

	param, err := Compile(&ast.Param{Index: 1})
	if err != nil {
		t.Fatal(err)
	}
	got, err := param(nil, evalContext)
	if err != nil || got.Int != 7 {
		t.Fatalf("parameter=%#v, err=%v", got, err)
	}
	for name, want := range map[string]int64{
		"last_insert_rowid": 42,
		"changes":           3,
		"total_changes":     3,
	} {
		fn, err := Compile(&ast.FuncCall{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		got, err := fn(nil, evalContext)
		if err != nil || got.Int != want {
			t.Fatalf("%s=%#v, err=%v; want %d", name, got, err, want)
		}
	}
	runtime.SetPragma("foreign_keys", format.Value{Kind: format.ValueInt, Int: 1})
	if got, ok := runtime.Pragma("FOREIGN_KEYS"); !ok || got.Int != 1 {
		t.Fatalf("pragma state=%#v,%v", got, ok)
	}
	runtime.SetLimit("length", 1024)
	if got, ok := runtime.Limit("LENGTH"); !ok || got != 1024 {
		t.Fatalf("limit=%d,%v", got, ok)
	}
	runtime.RegisterCollation("reverse", func(a, b []byte) int { return -bytes.Compare(a, b) })
	if collate, ok := runtime.Collation("REVERSE"); !ok || collate([]byte("a"), []byte("b")) <= 0 {
		t.Fatal("connection-local collation registration failed")
	}
	runtime.Attach("Aux", 42)
	if got, ok := runtime.Attachment("aux"); !ok || got != 42 {
		t.Fatalf("attachment=%v,%v", got, ok)
	}
	runtime.Detach("AUX")
	if _, ok := runtime.Attachment("aux"); ok {
		t.Fatal("attachment was not removed")
	}
}
