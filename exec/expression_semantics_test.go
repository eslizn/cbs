package exec

import (
	"errors"
	"testing"

	"github.com/eslizn/cbs/engine/format"
)

func TestExpressionIntegerOverflowPromotesToReal(t *testing.T) {
	tests := []struct {
		name  string
		op    string
		left  format.Value
		right format.Value
		want  float64
	}{
		{"addition", "+", format.Value{Kind: format.ValueInt, Int: maxInt64}, format.Value{Kind: format.ValueInt, Int: 1}, float64(maxInt64) + 1},
		{"subtraction", "-", format.Value{Kind: format.ValueInt, Int: minInt64}, format.Value{Kind: format.ValueInt, Int: 1}, float64(minInt64) - 1},
		{"multiplication", "*", format.Value{Kind: format.ValueInt, Int: maxInt64}, format.Value{Kind: format.ValueInt, Int: 2}, float64(maxInt64) * 2},
		{"division", "/", format.Value{Kind: format.ValueInt, Int: minInt64}, format.Value{Kind: format.ValueInt, Int: -1}, -float64(minInt64)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := numericOp(tt.op, tt.left, tt.right)
			if err != nil {
				t.Fatal(err)
			}
			if got.Kind != format.ValueFloat || got.Float != tt.want {
				t.Fatalf("numericOp(%q) = %#v, want REAL %v", tt.op, got, tt.want)
			}
		})
	}
}

func TestExpressionNegateMinIntPromotesToReal(t *testing.T) {
	ev, err := compileUnary("-", func(*Row, *EvalContext) (format.Value, error) {
		return format.Value{Kind: format.ValueInt, Int: minInt64}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ev(nil, NewEvalContext(nil, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != format.ValueFloat || got.Float != -float64(minInt64) {
		t.Fatalf("-minInt64 = %#v, want REAL %v", got, -float64(minInt64))
	}
}

func TestExpressionBooleanShortCircuitSkipsErrors(t *testing.T) {
	boom := errors.New("must not run")
	failing := func(*Row, *EvalContext) (format.Value, error) { return format.Value{}, boom }
	for _, tt := range []struct {
		name string
		op   string
		left format.Value
		want int64
	}{
		{"false and", "AND", format.Value{Kind: format.ValueInt, Int: 0}, 0},
		{"true or", "OR", format.Value{Kind: format.ValueInt, Int: 1}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ev, err := compileBinary(tt.op, func(*Row, *EvalContext) (format.Value, error) { return tt.left, nil }, failing, 0, "BINARY")
			if err != nil {
				t.Fatal(err)
			}
			got, err := ev(nil, NewEvalContext(nil, nil, nil))
			if err != nil {
				t.Fatalf("short-circuited expression returned %v", err)
			}
			if got.Kind != format.ValueInt || got.Int != tt.want {
				t.Fatalf("got %#v, want %d", got, tt.want)
			}
		})
	}
}

func TestExpressionIntegerRemainderMinInt(t *testing.T) {
	got, err := numericOp("%", format.Value{Kind: format.ValueInt, Int: minInt64}, format.Value{Kind: format.ValueInt, Int: -1})
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != format.ValueInt || got.Int != 0 {
		t.Fatalf("minInt64 %% -1 = %#v, want integer 0", got)
	}
}

func TestExpressionBetweenEvaluatesValueOnce(t *testing.T) {
	calls := 0
	value := Eval(func(*Row, *EvalContext) (format.Value, error) {
		calls++
		return format.Value{Kind: format.ValueInt, Int: 2}, nil
	})
	lower := Eval(func(*Row, *EvalContext) (format.Value, error) {
		return format.Value{Kind: format.ValueInt, Int: 1}, nil
	})
	upper := Eval(func(*Row, *EvalContext) (format.Value, error) {
		return format.Value{Kind: format.ValueInt, Int: 3}, nil
	})

	// This uses the same evaluator shape produced by Compile(BetweenExpr).
	got, err := betweenEval(value, lower, upper, false, 0, "BINARY", 0, "BINARY")(nil, &EvalContext{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != format.ValueInt || got.Int != 1 {
		t.Fatalf("BETWEEN result = %#v, want true", got)
	}
	if calls != 1 {
		t.Fatalf("BETWEEN evaluated value %d times, want once", calls)
	}
}

func TestLikeMatchEscUsesUnicodeCharacters(t *testing.T) {
	if !likeMatchEsc("a%b", "a！%b", '！') {
		t.Fatal("Unicode ESCAPE should quote a percent wildcard")
	}
	if !likeMatchEsc("hé", "h_", '\\') {
		t.Fatal("LIKE underscore should match one Unicode character")
	}
}
