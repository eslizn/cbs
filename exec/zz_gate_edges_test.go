package exec

import (
	"context"
	"math"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/sql/analyzer"
)

// gateStubIter is a trivial in-memory Iterator used to construct operators
// whose Schema/Open/Next/Close methods otherwise go uncovered by SQL paths.
type gateStubIter struct {
	names []string
	rows  []*Row
	idx   int
}

func (g *gateStubIter) Schema() *Schema             { return &Schema{Names: g.names} }
func (g *gateStubIter) Open(context.Context) error  { g.idx = 0; return nil }
func (g *gateStubIter) Close(context.Context) error { return nil }
func (g *gateStubIter) Next(context.Context) (*Row, error) {
	if g.idx >= len(g.rows) {
		return nil, nil
	}
	r := g.rows[g.idx]
	g.idx++
	return r, nil
}

func oneEval() Eval {
	return func(*Row, *EvalContext) (format.Value, error) { return format.Value{}, nil }
}

// TestGateEdges_SmallHelpers drives tiny exported/unexported helpers that
// the SQL-level suites only reach through heavily guarded error paths.
func TestGateEdges_SmallHelpers(t *testing.T) {
	// likeMatch / escape handling.
	if !likeMatch("hello", "h%o") {
		t.Fatal("likeMatch: expected match")
	}
	if likeMatch("hello", "z%") {
		t.Fatal("likeMatch: expected no match")
	}
	if !likeMatchEsc("a_b", "a\\_b", '\\') {
		t.Fatal("likeMatchEsc: expected match")
	}
	if likeMatchEsc("axb", "a\\", '\\') {
		t.Fatal("likeMatchEsc: dangling escape must not match")
	}

	// subPlanSchemaLen with nil and non-nil inputs.
	if subPlanSchemaLen(nil) != 0 {
		t.Fatal("subPlanSchemaLen(nil) != 0")
	}
	stub := &gateStubIter{names: []string{"a", "b"}}
	if subPlanSchemaLen(stub) != 2 {
		t.Fatal("subPlanSchemaLen(stub) != 2")
	}

	// ValidateUnionCols error and success.
	if err := ValidateUnionCols(&Schema{Names: []string{"a"}}, &Schema{Names: []string{"a", "b"}}); err == nil {
		t.Fatal("ValidateUnionCols: expected mismatch error")
	}
	if err := ValidateUnionCols(&Schema{Names: []string{"a"}}, &Schema{Names: []string{"x"}}); err != nil {
		t.Fatal("ValidateUnionCols: unexpected error", err)
	}

	// Scalar registry helpers.
	if !IsScalarFunc("ABS") || IsScalarFunc("NO_SUCH_FUNC_XYZ") {
		t.Fatal("IsScalarFunc misbehaved")
	}
	rt := NewRuntime()
	rt.RegisterScalar(&ScalarSpec{Name: "GATE_FN", MinArgs: 0, MaxArgs: 1, Fn: func(args []format.Value) (format.Value, error) {
		return format.Value{Kind: format.ValueInt, Int: 7}, nil
	}})
	if _, ok := rt.Scalar("gate_fn"); !ok {
		t.Fatal("Scalar: registered function not found")
	}
	if rt.StatementError() != nil {
		t.Fatal("StatementError: expected nil")
	}

	// Alter-rewrite keyword helper.
	if !containsKeyword([]string{"COLUMN", "TABLE"}, "table") {
		t.Fatal("containsKeyword: expected hit")
	}
	if containsKeyword([]string{"A"}, "b") {
		t.Fatal("containsKeyword: expected miss")
	}

	// Catalog shim forwards.
	cat := analyzer.NewCatalog()
	shim := WrapCatalog(cat)
	shim.LookupView("v")
	shim.RemoveTable("t")
	shim.RemoveIndex("i")
	shim.RemoveView("v")
	shim.RemoveTrigger("tr")
	shim.AddTempTable(&analyzer.Table{})
	shim.RemoveTempTable("t")
	shim.HasTempTable("t")
	shim.AddTempView(&analyzer.View{})
	shim.HasTempView("v")
	shim.RemoveTempView("v")

	// Operator Schema methods and Distinct construction.
	if NewHashJoin(stub, stub, nil, nil).Schema() == nil {
		t.Fatal("HashJoin.Schema nil")
	}
	if (&Sort{Child: stub}).Schema() == nil {
		t.Fatal("Sort.Schema nil")
	}
	if (&Limit{Child: stub}).Schema() == nil {
		t.Fatal("Limit.Schema nil")
	}
	ha := &HashAggregate{out: &Schema{}}
	if ha.Schema() == nil {
		t.Fatal("HashAggregate.Schema (cached) nil")
	}
	ha2 := &HashAggregate{GroupKeys: []Eval{oneEval()}, Aggs: []AggSpec{{Kind: AggCount}}}
	if len(ha2.Schema().Names) != 2 {
		t.Fatalf("HashAggregate.Schema names = %d, want 2", len(ha2.Schema().Names))
	}

	// HashJoin appendString + intKeyValue branches.
	hj := &HashJoin{hashStr: map[string]hashBucket{}}
	hj.appendString("k", hashEntry{block: 0, off: 0, len: 1, next: 0})
	if hj.hashStr["k"].head != 1 {
		t.Fatal("appendString did not chain entry")
	}
	if v, ok := hj.intKeyValue([]format.Value{{Kind: format.ValueInt, Int: 42}}, []int{0}); !ok || v != 42 {
		t.Fatal("intKeyValue int case failed")
	}
	if v, ok := hj.intKeyValue([]format.Value{{Kind: format.ValueFloat, Float: 3.0}}, []int{0}); !ok || v != 3 {
		t.Fatal("intKeyValue float case failed")
	}
	if _, ok := hj.intKeyValue([]format.Value{{Kind: format.ValueFloat, Float: math.NaN()}}, []int{0}); ok {
		t.Fatal("intKeyValue NaN should be rejected")
	}
	if _, ok := hj.intKeyValue([]format.Value{{Kind: format.ValueText, Bytes: []byte("x")}}, []int{0}); ok {
		t.Fatal("intKeyValue text should be rejected")
	}
	if _, ok := hj.intKeyValue([]format.Value{{Kind: format.ValueInt, Int: 1}}, []int{9}); ok {
		t.Fatal("intKeyValue out-of-range index should be rejected")
	}

	// jsonValueToFormat type switch.
	cases := []interface{}{nil, true, false, float64(3), float64(3.5), "txt", map[string]interface{}{"a": 1}, []interface{}{1, 2}, int(5)}
	for _, c := range cases {
		jsonValueToFormat(c)
	}

	// Distinct wrapper with a stub source.
	distinct := NewDistinct(stub)
	if distinct.Schema() == nil {
		t.Fatal("Distinct.Schema nil")
	}
	ctx := context.Background()
	if err := distinct.Open(ctx); err != nil {
		t.Fatal(err)
	}
	if err := distinct.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestGateEdges_EmptyIteratorAndJSON drives the EmptyIterator stub and the
// jsonParseError offset-clamp branch.
func TestGateEdges_EmptyIteratorAndJSON(t *testing.T) {
	ei := &EmptyIterator{}
	if ei.Schema() == nil {
		t.Fatal("EmptyIterator.Schema nil")
	}
	ctx := context.Background()
	if err := ei.Open(ctx); err != nil {
		t.Fatal(err)
	}
	if r, err := ei.Next(ctx); err != nil || r != nil {
		t.Fatal("EmptyIterator.Next should yield nil, nil")
	}
	if err := ei.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := jsonParseError("abc", 100); err == nil {
		t.Fatal("jsonParseError should fail")
	}
}
