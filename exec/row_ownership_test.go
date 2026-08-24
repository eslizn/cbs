package exec

import (
	"context"
	"sort"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/sql/ast"
)

// reuseIterator intentionally invalidates both the row/value slice and text
// bytes on every Next call, exercising the Iterator ownership contract.
type reuseIterator struct {
	rows   [][]format.Value
	pos    int
	row    Row
	values []format.Value
	bytes  []byte
	schema *Schema
}

func newReuseIterator(values ...string) *reuseIterator {
	rows := make([][]format.Value, len(values))
	for i, value := range values {
		rows[i] = []format.Value{{Kind: format.ValueText, Bytes: []byte(value)}}
	}
	return &reuseIterator{rows: rows, schema: &Schema{Names: []string{"v"}}}
}
func (r *reuseIterator) Schema() *Schema { return r.schema }
func (r *reuseIterator) Open(context.Context) error {
	r.pos = 0
	return nil
}
func (r *reuseIterator) Close(context.Context) error { return nil }
func (r *reuseIterator) Next(context.Context) (*Row, error) {
	if r.pos >= len(r.rows) {
		return nil, nil
	}
	source := r.rows[r.pos]
	r.pos++
	if cap(r.values) < len(source) {
		r.values = make([]format.Value, len(source))
	}
	r.values = r.values[:len(source)]
	for i, value := range source {
		r.values[i] = value
		if value.Kind == format.ValueText || value.Kind == format.ValueBlob {
			r.bytes = append(r.bytes[:0], value.Bytes...)
			r.values[i].Bytes = r.bytes
		}
	}
	r.row.Values = r.values
	return &r.row, nil
}

func textColumnEval(t *testing.T) Eval {
	t.Helper()
	eval, err := Compile(&ast.ColumnRef{Column: "v", Resolved: &ast.ResolvedColumn{ColIndex: 0, SlotIndex: 0}})
	if err != nil {
		t.Fatal(err)
	}
	return eval
}

func collectText(t *testing.T, iterator Iterator) []string {
	t.Helper()
	ctx := context.Background()
	if err := iterator.Open(ctx); err != nil {
		t.Fatal(err)
	}
	defer iterator.Close(ctx)
	var got []string
	for {
		row, err := iterator.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if row == nil {
			return got
		}
		got = append(got, string(row.Values[0].Bytes))
	}
}

func TestRowOwnershipBufferingOperators(t *testing.T) {
	evalContext := NewEvalContext(context.Background(), nil, NewRuntime())
	t.Run("cte", func(t *testing.T) {
		got := collectText(t, NewCteScan(newReuseIterator("a", "b", "c"), []string{"v"}))
		if want := []string{"a", "b", "c"}; !equalStrings(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
	t.Run("sort", func(t *testing.T) {
		operator := &Sort{Child: newReuseIterator("c", "a", "b"), Keys: []SortKey{{Eval: textColumnEval(t)}}, Params: evalContext}
		got := collectText(t, operator)
		if want := []string{"a", "b", "c"}; !equalStrings(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
	t.Run("aggregate", func(t *testing.T) {
		operator := &HashAggregate{Child: newReuseIterator("a", "b", "c"), GroupKeys: []Eval{textColumnEval(t)}, Aggs: []AggSpec{{Kind: AggCountStar}}, Params: evalContext}
		got := collectText(t, operator)
		sort.Strings(got)
		if want := []string{"a", "b", "c"}; !equalStrings(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
	t.Run("window", func(t *testing.T) {
		over := &ast.OverClause{OrderBy: []ast.OrderTerm{{Expr: &ast.ColumnRef{Column: "v", Resolved: &ast.ResolvedColumn{ColIndex: 0, SlotIndex: 0}}}}}
		operator := NewWindowSort(newReuseIterator("c", "a", "b"), over, []WindowFuncSpec{{Name: "ROW_NUMBER"}}, evalContext)
		got := collectText(t, operator)
		if want := []string{"a", "b", "c"}; !equalStrings(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
	t.Run("full_join", func(t *testing.T) {
		never := func(*Row, *EvalContext) (format.Value, error) { return format.Value{Kind: format.ValueInt}, nil }
		operator := NewNestedLoopJoin(newReuseIterator("left"), newReuseIterator("a", "b"), never, true, true, evalContext)
		ctx := context.Background()
		if err := operator.Open(ctx); err != nil {
			t.Fatal(err)
		}
		defer operator.Close(ctx)
		var rights []string
		for {
			row, err := operator.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if row == nil {
				break
			}
			if len(row.Values) > 1 && row.Values[1].Kind == format.ValueText {
				rights = append(rights, string(row.Values[1].Bytes))
			}
		}
		if want := []string{"a", "b"}; !equalStrings(rights, want) {
			t.Fatalf("got %v, want %v", rights, want)
		}
	})
}

func TestRowArenaClonesByteValues(t *testing.T) {
	bytes := []byte("before")
	row := &Row{Values: []format.Value{{Kind: format.ValueText, Bytes: bytes}}}
	var arena RowArena
	cloned := arena.Clone(row)
	copy(bytes, "after!")
	if got := string(cloned.Values[0].Bytes); got != "before" {
		t.Fatalf("clone aliased input bytes: %q", got)
	}
	arena.Reset()
}

func TestProjectReusesOutputRow(t *testing.T) {
	project := &Project{
		Child: newReuseIterator("first", "second"),
		Exprs: []Eval{func(row *Row, _ *EvalContext) (format.Value, error) {
			return row.Values[0], nil
		}},
		Outputs: &Schema{Names: []string{"v"}},
	}
	ctx := context.Background()
	if err := project.Open(ctx); err != nil {
		t.Fatal(err)
	}
	defer project.Close(ctx)
	first, err := project.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := project.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("Project allocated a distinct row for the next tuple")
	}
	if got := string(second.Values[0].Bytes); got != "second" {
		t.Fatalf("got %q, want second", got)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
