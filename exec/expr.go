package exec

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	valuecmp "github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/sql/ast"
)

// Eval is a compiled expression. The row may be nil for constant expressions.
type Eval func(row *Row, eval *EvalContext) (format.Value, error)

// Compile turns an analyzed ast.Expr into an Eval closure. The analyzer
// must have populated ColumnRef.Resolved.
func Compile(e ast.Expr) (Eval, error) {
	switch v := e.(type) {
	case *ast.Literal:
		val := litToValue(v)
		return func(*Row, *EvalContext) (format.Value, error) {
			return val, nil
		}, nil

	case *ast.ColumnRef:
		if v.Resolved == nil {
			return nil, fmt.Errorf("%w: column ref %s (table %s) not resolved", ErrEvalUnsupportedExpr, v.Column, v.Table)
		}
		// SlotIndex is the absolute slot in the (possibly joined) row;
		// analyzer sets SlotIndex == ColIndex for single-source queries.
		idx := v.Resolved.SlotIndex
		alts := v.Resolved.AltSlots
		if v.Resolved.Outer {
			// Correlated reference: read from the enclosing query's row.
			return func(_ *Row, eval *EvalContext) (format.Value, error) {
				if eval == nil || eval.OuterRow == nil {
					return format.Value{Kind: format.ValueNull}, nil
				}
				return readRowSlotWithAlts(eval.OuterRow.Values, idx, alts), nil
			}, nil
		}
		if len(alts) > 0 {
			return func(row *Row, _ *EvalContext) (format.Value, error) {
				if row == nil {
					return format.Value{Kind: format.ValueNull}, nil
				}
				return readRowSlotWithAlts(row.Values, idx, alts), nil
			}, nil
		}
		return func(row *Row, _ *EvalContext) (format.Value, error) {
			if row == nil || idx >= len(row.Values) {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return row.Values[idx], nil
		}, nil

	case *ast.ParenExpr:
		return Compile(v.Expr)

	case *ast.Param:
		i := v.Index
		return func(_ *Row, eval *EvalContext) (format.Value, error) {
			if eval == nil || i <= 0 || i > len(eval.Params) {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return eval.Params[i-1], nil
		}, nil

	case *ast.UnaryOp:
		inner, err := Compile(v.Expr)
		if err != nil {
			return nil, err
		}
		return compileUnary(v.Op, inner)

	case *ast.BinaryOp:
		switch v.Op {
		case "=", "==", "IS", "IS NOT", "<>", "!=", "<", "<=", ">", ">=":
			if isRowExpr(v.Left) || isRowExpr(v.Right) {
				return compileRowComparison(v.Op, v.Left, v.Right)
			}
		}
		left, err := Compile(v.Left)
		if err != nil {
			return nil, err
		}
		right, err := Compile(v.Right)
		if err != nil {
			return nil, err
		}
		affinity, collation := comparisonSemantics(v.Left, v.Right)
		return compileBinary(v.Op, left, right, affinity, collation)

	case *ast.IsNullExpr:
		inner, err := Compile(v.Expr)
		if err != nil {
			return nil, err
		}
		not := v.Not
		return func(row *Row, params *EvalContext) (format.Value, error) {
			x, err := inner(row, params)
			if err != nil {
				return format.Value{}, err
			}
			isNull := x.Kind == format.ValueNull
			if not {
				isNull = !isNull
			}
			return boolValue(isNull), nil
		}, nil

	case *ast.IsDistinctFromExpr:
		left, err := Compile(v.Left)
		if err != nil {
			return nil, err
		}
		right, err := Compile(v.Right)
		if err != nil {
			return nil, err
		}
		not := v.Not
		affinity, collation := comparisonSemantics(v.Left, v.Right)
		return func(row *Row, params *EvalContext) (format.Value, error) {
			lv, lerr := left(row, params)
			if lerr != nil {
				return format.Value{}, lerr
			}
			rv, rerr := right(row, params)
			if rerr != nil {
				return format.Value{}, rerr
			}
			// IS DISTINCT FROM: true if values differ or exactly one is NULL.
			// IS NOT DISTINCT FROM: true if equal or both NULL.
			bothNull := lv.Kind == format.ValueNull && rv.Kind == format.ValueNull
			oneNull := lv.Kind == format.ValueNull || rv.Kind == format.ValueNull
			if !oneNull && affinity != valuecmp.AffinityNone && affinity != valuecmp.AffinityBlob {
				lv = valuecmp.ApplyAffinity(lv, affinity)
				rv = valuecmp.ApplyAffinity(rv, affinity)
			}
			distinct := oneNull && !bothNull || (!oneNull && valuecmp.CompareCollated(lv, rv, collation) != 0)
			return boolValue(distinct != not), nil
		}, nil

	case *ast.InListExpr:
		inner, err := Compile(v.Expr)
		if err != nil {
			return nil, err
		}
		vals := make([]Eval, len(v.Values))
		affinities := make([]valuecmp.Affinity, len(v.Values))
		collations := make([]valuecmp.Collation, len(v.Values))
		for i, x := range v.Values {
			f, err := Compile(x)
			if err != nil {
				return nil, err
			}
			vals[i] = f
			affinities[i], collations[i] = comparisonSemantics(v.Expr, x)
		}
		not := v.Not
		return func(row *Row, params *EvalContext) (format.Value, error) {
			x, err := inner(row, params)
			if err != nil {
				return format.Value{}, err
			}
			if len(vals) == 0 {
				// x IN () is always FALSE — even when x is NULL — and
				// x NOT IN () is always TRUE.
				return boolValue(not), nil
			}
			if x.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			hadNull := false
			for i, fn := range vals {
				y, err := fn(row, params)
				if err != nil {
					return format.Value{}, err
				}
				if y.Kind == format.ValueNull {
					hadNull = true
					continue
				}
				equal := false
				if x.Kind == format.ValueRow || y.Kind == format.ValueRow {
					// Row-value IN: element-wise equality with SQLite 3VL NULL
					// propagation — any definite inequality proves non-equal,
					// otherwise any NULL element makes the row match unknown.
					if x.Kind == format.ValueRow && y.Kind == format.ValueRow && len(x.Row) == len(y.Row) {
						equal = true
						rowNull := false
						for e := range x.Row {
							l, r := x.Row[e], y.Row[e]
							if l.Kind == format.ValueNull || r.Kind == format.ValueNull {
								equal = false
								rowNull = true
								continue
							}
							_, _, aff, coll := rowElementComparison(v.Expr, v.Values[i], e)
							if aff != valuecmp.AffinityNone && aff != valuecmp.AffinityBlob {
								l = valuecmp.ApplyAffinity(l, aff)
								r = valuecmp.ApplyAffinity(r, aff)
							}
							if valuecmp.CompareCollated(l, r, coll) != 0 {
								equal = false
								rowNull = false
								break
							}
						}
						if rowNull {
							hadNull = true
							continue
						}
					}
				} else {
					leftValue, rightValue := x, y
					if affinities[i] != valuecmp.AffinityNone && affinities[i] != valuecmp.AffinityBlob {
						leftValue = valuecmp.ApplyAffinity(leftValue, affinities[i])
						rightValue = valuecmp.ApplyAffinity(rightValue, affinities[i])
					}
					equal = valuecmp.CompareCollated(leftValue, rightValue, collations[i]) == 0
				}
				if equal {
					if not {
						return boolValue(false), nil
					}
					return boolValue(true), nil
				}
			}
			if hadNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return boolValue(not), nil
		}, nil

	case *ast.BetweenExpr:
		inner, err := Compile(v.Expr)
		if err != nil {
			return nil, err
		}
		lower, err := Compile(v.Lower)
		if err != nil {
			return nil, err
		}
		upper, err := Compile(v.Upper)
		if err != nil {
			return nil, err
		}
		lowerAffinity, lowerCollation := comparisonSemantics(v.Expr, v.Lower)
		upperAffinity, upperCollation := comparisonSemantics(v.Expr, v.Upper)
		return betweenEval(inner, lower, upper, v.Not, lowerAffinity, lowerCollation, upperAffinity, upperCollation), nil

	case *ast.MatchExpr:
		// MATCH: evaluate the pattern and test the current row of the FTS
		// scan through the per-statement MATCH state registered by the
		// vtab cursor (EvalContext.MatchFTS[source index]).
		if _, err := Compile(v.Expr); err != nil {
			return nil, err
		}
		pat, err := Compile(v.Pattern)
		if err != nil {
			return nil, err
		}
		tableIndex, colIndex := -1, -1
		if cr, ok := v.Expr.(*ast.ColumnRef); ok && cr.Resolved != nil {
			tableIndex = cr.Resolved.TableIndex
			colIndex = cr.Resolved.ColIndex
		}
		return func(row *Row, params *EvalContext) (format.Value, error) {
			if tableIndex < 0 || params == nil || params.MatchFTS == nil ||
				tableIndex >= len(params.MatchFTS) || params.MatchFTS[tableIndex] == nil {
				return format.Value{}, fmt.Errorf("unable to use function MATCH in the requested context")
			}
			st := params.MatchFTS[tableIndex]
			pv, err := pat(row, params)
			if err != nil {
				return format.Value{}, err
			}
			pattern := valueToText(pv)
			iCol := -1
			if colIndex >= 0 && colIndex < len(st.Cols) {
				iCol = colIndex
			}
			set, err := st.MatchSet(params.Context, pattern, iCol)
			if err != nil {
				return format.Value{}, err
			}
			_, ok := set[st.RowID]
			return boolValue(ok), nil
		}, nil

	case *ast.LikeExpr:
		inner, err := Compile(v.Expr)
		if err != nil {
			return nil, err
		}
		pat, err := Compile(v.Pattern)
		if err != nil {
			return nil, err
		}
		var escape Eval
		if v.Escape != nil {
			escape, err = Compile(v.Escape)
			if err != nil {
				return nil, err
			}
		}
		not := v.Not
		return func(row *Row, params *EvalContext) (format.Value, error) {
			x, err := inner(row, params)
			if err != nil {
				return format.Value{}, err
			}
			y, err := pat(row, params)
			if err != nil {
				return format.Value{}, err
			}
			if x.Kind == format.ValueNull || y.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			s := valueToText(x)
			pp := valueToText(y)
			var match bool
			if v.Glob {
				match = globMatch(s, pp)
			} else {
				var esc rune
				hasEsc := false
				if escape != nil {
					escapeValue, err := escape(row, params)
					if err != nil {
						return format.Value{}, err
					}
					if escapeValue.Kind == format.ValueNull {
						return format.Value{Kind: format.ValueNull}, nil
					}
					escapeRunes := []rune(valueToText(escapeValue))
					if len(escapeRunes) != 1 {
						return format.Value{}, fmt.Errorf("ESCAPE expression must be a single character")
					}
					esc = escapeRunes[0]
					hasEsc = true
				}
				caseSensitive := false
				if params != nil && params.Runtime != nil {
					value, _ := params.Runtime.Pragma("case_sensitive_like")
					caseSensitive = value.Int != 0
				}
				match = likeMatchOpt(s, pp, esc, hasEsc, caseSensitive)
			}
			if not || v.Not {
				match = !match
			}
			return boolValue(match), nil
		}, nil

	case *ast.SubqueryExpr:
		if v.Eval != nil {
			return v.Eval.(Eval), nil
		}
		return nil, fmt.Errorf("%w: SubqueryExpr must be planned", ErrEvalUnsupportedExpr)
	case *ast.InSubqueryExpr:
		if v.Eval != nil {
			return v.Eval.(Eval), nil
		}
		return nil, fmt.Errorf("%w: InSubqueryExpr must be planned", ErrEvalUnsupportedExpr)
	case *ast.RowExpr:
		return compileRowEval(v)
	case *ast.CollateExpr:
		return Compile(v.Expr)
	case *ast.ExistsExpr:
		if v.Eval != nil {
			ev := v.Eval.(Eval)
			not := v.Not
			return func(row *Row, params *EvalContext) (format.Value, error) {
				result, err := ev(row, params)
				if err != nil {
					return format.Value{}, err
				}
				isTrue := result.Kind != format.ValueNull
				if result.Kind == format.ValueInt {
					isTrue = result.Int != 0
				} else if result.Kind == format.ValueFloat {
					isTrue = result.Float != 0.0
				}
				if not {
					isTrue = !isTrue
				}
				if isTrue {
					return format.Value{Kind: format.ValueInt, Int: 1}, nil
				}
				return format.Value{Kind: format.ValueInt, Int: 0}, nil
			}, nil
		}
		return nil, fmt.Errorf("%w: ExistsExpr must be planned", ErrEvalUnsupportedExpr)
	case *ast.CaseExpr:
		return compileCase(v)
	case *ast.FuncCall:
		if v.Over != nil {
			// Window function: compiled by the planner against the
			// WindowSort output (see plan.go buildWindowPipeline).
			// The slot is determined at plan time; here we fall through
			// if the planner didn't pre-compile it.
			return nil, fmt.Errorf("%w: window function %s must be planned", ErrEvalUnsupportedExpr, v.Name)
		}
		if strings.EqualFold(v.Name, "RAISE") {
			return compileRaise(v)
		}
		// The scalar form of min/max takes two or more arguments and
		// returns NULL if any argument is NULL (SQLite's minmaxFunc).
		if len(v.Args) >= 2 && (strings.EqualFold(v.Name, "MIN") || strings.EqualFold(v.Name, "MAX")) {
			isMin := strings.EqualFold(v.Name, "MIN")
			argEvals := make([]Eval, len(v.Args))
			for i, arg := range v.Args {
				evaluator, err := Compile(arg)
				if err != nil {
					return nil, err
				}
				argEvals[i] = evaluator
			}
			return func(row *Row, params *EvalContext) (format.Value, error) {
				best := format.Value{Kind: format.ValueNull}
				have := false
				for _, ev := range argEvals {
					val, err := ev(row, params)
					if err != nil {
						return format.Value{}, err
					}
					if val.Kind == format.ValueNull {
						return format.Value{Kind: format.ValueNull}, nil
					}
					if !have {
						best = val
						have = true
						continue
					}
					cmp := compareValues(val, best)
					if (isMin && cmp < 0) || (!isMin && cmp > 0) {
						best = val
					}
				}
				if !have {
					return format.Value{Kind: format.ValueNull}, nil
				}
				return best, nil
			}, nil
		}
		// Aggregate calls are handled by the planner via compileOverAgg;
		// they never reach exec.Compile in a plain WHERE / projection.
		if isFTSAuxName(v.Name) {
			return compileFTSAux(v)
		}
		spec := LookupScalar(v.Name)
		if spec == nil {
			return nil, fmt.Errorf("%w: unknown function %s", ErrEvalUnsupportedExpr, v.Name)
		}
		if v.Star {
			return nil, fmt.Errorf("%w: %s(*) not allowed", ErrEvalUnsupportedExpr, v.Name)
		}
		if err := ValidateScalarCall(v.Name, len(v.Args)); err != nil {
			return nil, err
		}
		// SQLite's conditional null-handling functions evaluate only the
		// branch that determines the result. Keep their arguments as Eval
		// closures instead of materialising the full argument list first.
		switch strings.ToUpper(v.Name) {
		case "IIF", "IF":
			argEvals := make([]Eval, len(v.Args))
			for i, arg := range v.Args {
				evaluator, err := Compile(arg)
				if err != nil {
					return nil, err
				}
				argEvals[i] = evaluator
			}
			return func(row *Row, params *EvalContext) (format.Value, error) {
				for i := 0; i+1 < len(argEvals); i += 2 {
					condition, err := argEvals[i](row, params)
					if err != nil {
						return format.Value{}, err
					}
					if isTruthy(condition) {
						return argEvals[i+1](row, params)
					}
				}
				if len(argEvals)%2 != 0 {
					return argEvals[len(argEvals)-1](row, params)
				}
				return format.Value{Kind: format.ValueNull}, nil
			}, nil
		case "IFNULL", "COALESCE":
			argEvals := make([]Eval, len(v.Args))
			for i, arg := range v.Args {
				evaluator, err := Compile(arg)
				if err != nil {
					return nil, err
				}
				argEvals[i] = evaluator
			}
			return func(row *Row, params *EvalContext) (format.Value, error) {
				for _, evaluator := range argEvals {
					value, err := evaluator(row, params)
					if err != nil {
						return format.Value{}, err
					}
					if value.Kind != format.ValueNull {
						return value, nil
					}
				}
				return format.Value{Kind: format.ValueNull}, nil
			}, nil
		}
		argEvals := make([]Eval, len(v.Args))
		for i, a := range v.Args {
			ev, err := Compile(a)
			if err != nil {
				return nil, err
			}
			argEvals[i] = ev
		}
		return func(row *Row, params *EvalContext) (format.Value, error) {
			vals := make([]format.Value, len(argEvals))
			for i, ev := range argEvals {
				v, err := ev(row, params)
				if err != nil {
					return format.Value{}, err
				}
				vals[i] = v
			}
			actual := spec
			if params != nil && params.Runtime != nil {
				if registered, ok := params.Runtime.Scalar(v.Name); ok {
					actual = registered
				}
			}
			return actual.Call(params, vals)
		}, nil
	}
	return nil, fmt.Errorf("%w: %T", ErrEvalUnsupportedExpr, e)
}

// CompileUnaryFromEvals exposes compileUnary for callers that already
// hold a child Eval (driver's aggregate-context plan builder needs this).
func CompileUnaryFromEvals(op string, inner Eval) (Eval, error) {
	return compileUnary(op, inner)
}

// CompileBinaryFromEvals exposes compileBinary similarly.
func CompileBinaryFromEvals(op string, left, right Eval) (Eval, error) {
	return compileBinary(op, left, right, valuecmp.AffinityNone, valuecmp.Binary)
}

func compileCase(ce *ast.CaseExpr) (Eval, error) {
	// Simple CASE: CASE expr WHEN val THEN res ...
	if ce.CaseExpr != nil {
		return compileSimpleCase(ce)
	}
	// Search CASE: CASE WHEN cond THEN res ...
	var branches []struct {
		when Eval
		then Eval
	}
	for _, cw := range ce.Whens {
		w, err := Compile(cw.When)
		if err != nil {
			return nil, err
		}
		t, err := Compile(cw.Then)
		if err != nil {
			return nil, err
		}
		branches = append(branches, struct{ when, then Eval }{w, t})
	}
	var elseEval Eval
	if ce.Else != nil {
		ev, err := Compile(ce.Else)
		if err != nil {
			return nil, err
		}
		elseEval = ev
	}
	return func(row *Row, params *EvalContext) (format.Value, error) {
		for _, br := range branches {
			v, err := br.when(row, params)
			if err != nil {
				return format.Value{}, err
			}
			if v.Kind != format.ValueNull && isTruthy(v) {
				return br.then(row, params)
			}
		}
		if elseEval != nil {
			return elseEval(row, params)
		}
		return format.Value{Kind: format.ValueNull}, nil
	}, nil
}

// compileSimpleCase compiles Simple CASE: CASE expr WHEN val THEN res ...
// The case expression is evaluated once and compared against each WHEN value.
func compileSimpleCase(ce *ast.CaseExpr) (Eval, error) {
	caseEval, err := Compile(ce.CaseExpr)
	if err != nil {
		return nil, err
	}
	var branches []struct {
		when, then Eval
		affinity   valuecmp.Affinity
		collation  valuecmp.Collation
	}
	for _, cw := range ce.Whens {
		w, err := Compile(cw.When)
		if err != nil {
			return nil, err
		}
		t, err := Compile(cw.Then)
		if err != nil {
			return nil, err
		}
		affinity, collation := comparisonSemantics(ce.CaseExpr, cw.When)
		branches = append(branches, struct {
			when, then Eval
			affinity   valuecmp.Affinity
			collation  valuecmp.Collation
		}{w, t, affinity, collation})
	}
	var elseEval Eval
	if ce.Else != nil {
		ev, err := Compile(ce.Else)
		if err != nil {
			return nil, err
		}
		elseEval = ev
	}
	return func(row *Row, params *EvalContext) (format.Value, error) {
		caseVal, err := caseEval(row, params)
		if err != nil {
			return format.Value{}, err
		}
		for _, br := range branches {
			v, err := br.when(row, params)
			if err != nil {
				return format.Value{}, err
			}
			// Simple CASE uses the same equality semantics as "=". A NULL
			// comparison is unknown, including NULL = NULL, and therefore never
			// selects a WHEN arm.
			if caseVal.Kind == format.ValueNull || v.Kind == format.ValueNull {
				continue
			}
			leftValue, rightValue := caseVal, v
			if br.affinity != valuecmp.AffinityNone && br.affinity != valuecmp.AffinityBlob {
				leftValue = valuecmp.ApplyAffinity(leftValue, br.affinity)
				rightValue = valuecmp.ApplyAffinity(rightValue, br.affinity)
			}
			if valuecmp.CompareCollated(leftValue, rightValue, br.collation) == 0 {
				return br.then(row, params)
			}
		}
		if elseEval != nil {
			return elseEval(row, params)
		}
		return format.Value{Kind: format.ValueNull}, nil
	}, nil
}

func compileUnary(op string, inner Eval) (Eval, error) {
	switch op {
	case "+":
		return inner, nil
	case "NOT":
		return func(row *Row, p *EvalContext) (format.Value, error) {
			x, err := inner(row, p)
			if err != nil {
				return format.Value{}, err
			}
			if x.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return boolValue(!isTruthy(x)), nil
		}, nil
	case "-":
		return func(row *Row, p *EvalContext) (format.Value, error) {
			x, err := inner(row, p)
			if err != nil {
				return format.Value{}, err
			}
			if x.Kind == format.ValueInt {
				// SQLite promotes the one integer negation which cannot be
				// represented as an int64 instead of wrapping it.
				if x.Int == minInt64 {
					return format.Value{Kind: format.ValueFloat, Float: -float64(x.Int)}, nil
				}
				return format.Value{Kind: format.ValueInt, Int: -x.Int}, nil
			}
			if x.Kind == format.ValueFloat {
				return format.Value{Kind: format.ValueFloat, Float: -x.Float}, nil
			}
			if x.Kind == format.ValueNull {
				return x, nil
			}
			n, ok := toFloat(x)
			if !ok {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return format.Value{Kind: format.ValueFloat, Float: -n}, nil
		}, nil
	case "~":
		return func(row *Row, p *EvalContext) (format.Value, error) {
			x, err := inner(row, p)
			if err != nil {
				return format.Value{}, err
			}
			n, ok := toInt(x)
			if !ok {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return format.Value{Kind: format.ValueInt, Int: ^n}, nil
		}, nil
	}
	return nil, fmt.Errorf("%w: unary %s", ErrEvalUnsupportedExpr, op)
}

func compileBinary(op string, left, right Eval, affinity valuecmp.Affinity, collation valuecmp.Collation) (Eval, error) {
	switch op {
	case "AND":
		return func(row *Row, p *EvalContext) (format.Value, error) {
			lv, err := left(row, p)
			if err != nil {
				return format.Value{}, err
			}
			// Short-circuit: NULL AND FALSE == FALSE; FALSE AND anything == FALSE.
			if lv.Kind != format.ValueNull && !isTruthy(lv) {
				return boolValue(false), nil
			}
			rv, err := right(row, p)
			if err != nil {
				return format.Value{}, err
			}
			if lv.Kind == format.ValueNull || rv.Kind == format.ValueNull {
				if lv.Kind != format.ValueNull && !isTruthy(lv) {
					return boolValue(false), nil
				}
				if rv.Kind != format.ValueNull && !isTruthy(rv) {
					return boolValue(false), nil
				}
				return format.Value{Kind: format.ValueNull}, nil
			}
			return boolValue(isTruthy(lv) && isTruthy(rv)), nil
		}, nil
	case "OR":
		return func(row *Row, p *EvalContext) (format.Value, error) {
			lv, err := left(row, p)
			if err != nil {
				return format.Value{}, err
			}
			if lv.Kind != format.ValueNull && isTruthy(lv) {
				return boolValue(true), nil
			}
			rv, err := right(row, p)
			if err != nil {
				return format.Value{}, err
			}
			if lv.Kind == format.ValueNull || rv.Kind == format.ValueNull {
				if rv.Kind != format.ValueNull && isTruthy(rv) {
					return boolValue(true), nil
				}
				if lv.Kind != format.ValueNull && isTruthy(lv) {
					return boolValue(true), nil
				}
				return format.Value{Kind: format.ValueNull}, nil
			}
			return boolValue(isTruthy(lv) || isTruthy(rv)), nil
		}, nil

	case "=", "==", "IS", "IS NOT":
		nullsEq := op == "IS" || op == "IS NOT"
		negate := op == "IS NOT"
		base := cmpFn(left, right, func(c int) bool { return c == 0 }, nullsEq, affinity, collation)
		if !negate {
			return base, nil
		}
		return func(row *Row, p *EvalContext) (format.Value, error) {
			v, err := base(row, p)
			if err != nil {
				return format.Value{}, err
			}
			// cmpFn with nullsEq already folds NULL operands to a bool,
			// so plain negation matches IS NOT's NULL semantics.
			return boolValue(!isTruthy(v)), nil
		}, nil
	case "<>", "!=":
		return cmpFn(left, right, func(c int) bool { return c != 0 }, false, affinity, collation), nil
	case "<":
		return cmpFn(left, right, func(c int) bool { return c < 0 }, false, affinity, collation), nil
	case "<=":
		return cmpFn(left, right, func(c int) bool { return c <= 0 }, false, affinity, collation), nil
	case ">":
		return cmpFn(left, right, func(c int) bool { return c > 0 }, false, affinity, collation), nil
	case ">=":
		return cmpFn(left, right, func(c int) bool { return c >= 0 }, false, affinity, collation), nil
	case "IS TRUE", "IS NOT TRUE", "IS FALSE", "IS NOT FALSE":
		wantTrue := op == "IS TRUE" || op == "IS NOT TRUE"
		negate := op == "IS NOT TRUE" || op == "IS NOT FALSE"
		return func(row *Row, p *EvalContext) (format.Value, error) {
			value, err := left(row, p)
			if err != nil {
				return format.Value{}, err
			}
			matches := value.Kind != format.ValueNull && isTruthy(value) == wantTrue
			if negate {
				matches = !matches
			}
			return boolValue(matches), nil
		}, nil

	case "+", "-", "*", "/", "%":
		op := op
		return func(row *Row, p *EvalContext) (format.Value, error) {
			lv, err := left(row, p)
			if err != nil {
				return format.Value{}, err
			}
			rv, err := right(row, p)
			if err != nil {
				return format.Value{}, err
			}
			if lv.Kind == format.ValueNull || rv.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return numericOp(op, lv, rv)
		}, nil

	case "<<", ">>", "&", "|":
		op := op
		return func(row *Row, p *EvalContext) (format.Value, error) {
			lv, err := left(row, p)
			if err != nil {
				return format.Value{}, err
			}
			rv, err := right(row, p)
			if err != nil {
				return format.Value{}, err
			}
			if lv.Kind == format.ValueNull || rv.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			ln, ok := toInt(lv)
			if !ok {
				return format.Value{Kind: format.ValueNull}, nil
			}
			rn, ok := toInt(rv)
			if !ok {
				return format.Value{Kind: format.ValueNull}, nil
			}
			var result int64
			switch op {
			case "<<":
				if rn < 0 {
					result = arithmeticRightShift(ln, -rn)
				} else {
					result = ln << uint64(rn)
				}
			case ">>":
				if rn < 0 {
					result = ln << uint64(-rn)
				} else {
					result = arithmeticRightShift(ln, rn)
				}
			case "&":
				result = ln & rn
			case "|":
				result = ln | rn
			}
			return format.Value{Kind: format.ValueInt, Int: result}, nil
		}, nil

	case "||":
		return func(row *Row, p *EvalContext) (format.Value, error) {
			lv, err := left(row, p)
			if err != nil {
				return format.Value{}, err
			}
			rv, err := right(row, p)
			if err != nil {
				return format.Value{}, err
			}
			if lv.Kind == format.ValueNull || rv.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			s := valueToText(lv) + valueToText(rv)
			return format.Value{Kind: format.ValueText, Bytes: []byte(s)}, nil
		}, nil

	case "->", "->>":
		textOut := op == "->>"
		return func(row *Row, p *EvalContext) (format.Value, error) {
			lv, err := left(row, p)
			if err != nil {
				return format.Value{}, err
			}
			blob, ok, err := jsonbArgBlob(lv)
			if err != nil {
				return format.Value{}, err
			}
			if !ok {
				return format.Value{Kind: format.ValueNull}, nil
			}
			rv, err := right(row, p)
			if err != nil {
				return format.Value{}, err
			}
			if rv.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			var node []byte
			var found bool
			switch rv.Kind {
			case format.ValueInt:
				if rv.Int < 0 {
					return format.Value{Kind: format.ValueNull}, nil
				}
				node, found, err = jsonbExtractNodes(blob, fmt.Sprintf("$[%d]", rv.Int))
			case format.ValueFloat:
				return format.Value{Kind: format.ValueNull}, nil
			default:
				key := valueToText(rv)
				switch {
				case len(key) > 0 && key[0] == '$':
					node, found, err = jsonbExtractNodes(blob, key)
				case isAllASCIIDigits(key):
					node, found, err = jsonbExtractNodes(blob, "$["+key+"]")
				default:
					res := jsonbLookup(blob, 0, []jsonbPathElem{{kind: jsonbPathKey, key: []byte(key), rawKey: true}}, 0, 0, nil)
					if res.found {
						if _, n, sz, ok2 := jsonbNode(blob, res.idx); ok2 {
							node = append([]byte(nil), blob[res.idx:res.idx+n+sz]...)
							found = true
						}
					}
				}
			}
			if err != nil {
				return format.Value{}, err
			}
			if !found {
				return format.Value{Kind: format.ValueNull}, nil
			}
			if textOut {
				return jsonbNodeToValue(node, 0, false)
			}
			return jsonNormalizeBlob(format.Value{Kind: format.ValueBlob, Bytes: node})
		}, nil
	}
	return nil, fmt.Errorf("%w: binary %s", ErrEvalUnsupportedExpr, op)
}

// arithmeticRightShift makes SQLite's signed right-shift behavior explicit
// for counts at and beyond the word width, instead of relying on conversion to
// uint64 and implementation details.
func arithmeticRightShift(value, count int64) int64 {
	if count >= 64 {
		if value < 0 {
			return -1
		}
		return 0
	}
	return value >> uint64(count)
}

func betweenEval(inner, lower, upper Eval, not bool, lowerAffinity valuecmp.Affinity, lowerCollation valuecmp.Collation, upperAffinity valuecmp.Affinity, upperCollation valuecmp.Collation) Eval {
	return func(row *Row, params *EvalContext) (format.Value, error) {
		x, err := inner(row, params)
		if err != nil {
			return format.Value{}, err
		}
		lo, err := lower(row, params)
		if err != nil {
			return format.Value{}, err
		}
		hi, err := upper(row, params)
		if err != nil {
			return format.Value{}, err
		}
		compare := func(left, right format.Value, affinity valuecmp.Affinity, collation valuecmp.Collation, accept func(int) bool) format.Value {
			if left.Kind == format.ValueNull || right.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}
			}
			left, right = applyComparisonAffinity(left, right, affinity)
			return boolValue(accept(valuecmp.CompareCollated(left, right, collation)))
		}
		lowerResult := compare(x, lo, lowerAffinity, lowerCollation, func(c int) bool { return c >= 0 })
		upperResult := compare(x, hi, upperAffinity, upperCollation, func(c int) bool { return c <= 0 })
		// BETWEEN is (x >= lo) AND (x <= hi), including SQL's three-valued
		// short-circuit: FALSE AND NULL is FALSE rather than NULL.
		if (lowerResult.Kind != format.ValueNull && !isTruthy(lowerResult)) || (upperResult.Kind != format.ValueNull && !isTruthy(upperResult)) {
			if not {
				return boolValue(true), nil
			}
			return boolValue(false), nil
		}
		if lowerResult.Kind == format.ValueNull || upperResult.Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		matched := true
		if not {
			matched = !matched
		}
		return boolValue(matched), nil
	}
}

func cmpFn(left, right Eval, accept func(int) bool, nullsEq bool, affinity valuecmp.Affinity, collation valuecmp.Collation) Eval {
	return func(row *Row, p *EvalContext) (format.Value, error) {
		lv, err := left(row, p)
		if err != nil {
			return format.Value{}, err
		}
		rv, err := right(row, p)
		if err != nil {
			return format.Value{}, err
		}
		if lv.Kind == format.ValueNull || rv.Kind == format.ValueNull {
			if nullsEq {
				return boolValue(lv.Kind == format.ValueNull && rv.Kind == format.ValueNull), nil
			}
			return format.Value{Kind: format.ValueNull}, nil
		}
		lv, rv = applyComparisonAffinity(lv, rv, affinity)
		c := valuecmp.CompareCollated(lv, rv, collation)
		return boolValue(accept(c)), nil
	}
}

func applyComparisonAffinity(left, right format.Value, affinity valuecmp.Affinity) (format.Value, format.Value) {
	if affinity != valuecmp.AffinityNone && affinity != valuecmp.AffinityBlob {
		return valuecmp.ApplyAffinity(left, affinity), valuecmp.ApplyAffinity(right, affinity)
	}
	return left, right
}

func comparisonSemantics(left, right ast.Expr) (valuecmp.Affinity, valuecmp.Collation) {
	la, lc := expressionSemantics(left)
	ra, rc := expressionSemantics(right)
	var affinity valuecmp.Affinity
	if isNumericAffinity(la) || isNumericAffinity(ra) {
		affinity = valuecmp.AffinityNumeric
	} else if la == valuecmp.AffinityText || ra == valuecmp.AffinityText {
		affinity = valuecmp.AffinityText
	}
	if lc != "" {
		return affinity, valuecmp.Collation(lc)
	}
	return affinity, valuecmp.Collation(rc)
}

func readRowSlotWithAlts(vals []format.Value, idx int, alts []int) format.Value {
	if idx >= 0 && idx < len(vals) && vals[idx].Kind != format.ValueNull {
		return vals[idx]
	}
	for _, alt := range alts {
		if alt >= 0 && alt < len(vals) && vals[alt].Kind != format.ValueNull {
			return vals[alt]
		}
	}
	if idx >= 0 && idx < len(vals) {
		return vals[idx]
	}
	return format.Value{Kind: format.ValueNull}
}

func expressionSemantics(expr ast.Expr) (valuecmp.Affinity, string) {
	for {
		if p, ok := expr.(*ast.ParenExpr); ok {
			expr = p.Expr
			continue
		}
		if c, ok := expr.(*ast.CollateExpr); ok {
			aff, _ := expressionSemantics(c.Expr)
			return aff, c.Name
		}
		break
	}
	if col, ok := expr.(*ast.ColumnRef); ok && col.Resolved != nil {
		return valuecmp.Affinity(col.Resolved.Affinity), col.Resolved.Collation
	}
	if fc, ok := expr.(*ast.FuncCall); ok {
		if strings.EqualFold(fc.Name, "CAST") && len(fc.Args) == 2 {
			if lit, ok := fc.Args[1].(*ast.Literal); ok {
				return valuecmp.AffinityForDeclType(lit.Str), ""
			}
		}
		if strings.EqualFold(fc.Name, "NULLIF") && len(fc.Args) >= 1 {
			_, coll := expressionSemantics(fc.Args[0])
			return valuecmp.AffinityNone, coll
		}
	}
	return valuecmp.AffinityNone, ""
}

func isNumericAffinity(affinity valuecmp.Affinity) bool {
	return affinity == valuecmp.AffinityInteger || affinity == valuecmp.AffinityReal || affinity == valuecmp.AffinityNumeric
}

const (
	maxInt64 = int64(^uint64(0) >> 1)
	minInt64 = -maxInt64 - 1
)

// numericOp implements arithmetic with SQLite-style coercion: if
// either operand is REAL the result is REAL; otherwise INTEGER. Division
// always yields REAL (matching SQLite for "/" between integers when not
// using INTEGER division semantics).
func numericOp(op string, lv, rv format.Value) (format.Value, error) {
	li, lf, lIsInt := numericPair(lv)
	ri, rf, rIsInt := numericPair(rv)
	switch op {
	case "+":
		if lIsInt && rIsInt {
			if (ri > 0 && li > maxInt64-ri) || (ri < 0 && li < minInt64-ri) {
				return format.Value{Kind: format.ValueFloat, Float: lf + rf}, nil
			}
			return format.Value{Kind: format.ValueInt, Int: li + ri}, nil
		}
		return format.Value{Kind: format.ValueFloat, Float: lf + rf}, nil
	case "-":
		if lIsInt && rIsInt {
			if (ri < 0 && li > maxInt64+ri) || (ri > 0 && li < minInt64+ri) {
				return format.Value{Kind: format.ValueFloat, Float: lf - rf}, nil
			}
			return format.Value{Kind: format.ValueInt, Int: li - ri}, nil
		}
		return format.Value{Kind: format.ValueFloat, Float: lf - rf}, nil
	case "*":
		if lIsInt && rIsInt {
			if intMultiplyOverflows(li, ri) {
				return format.Value{Kind: format.ValueFloat, Float: lf * rf}, nil
			}
			return format.Value{Kind: format.ValueInt, Int: li * ri}, nil
		}
		return format.Value{Kind: format.ValueFloat, Float: lf * rf}, nil
	case "/":
		if rf == 0 {
			return format.Value{Kind: format.ValueNull}, nil
		}
		if lIsInt && rIsInt && ri != 0 {
			if li == minInt64 && ri == -1 {
				return format.Value{Kind: format.ValueFloat, Float: lf / rf}, nil
			}
			return format.Value{Kind: format.ValueInt, Int: li / ri}, nil
		}
		return format.Value{Kind: format.ValueFloat, Float: lf / rf}, nil
	case "%":
		if lIsInt && rIsInt {
			if ri == 0 {
				return format.Value{Kind: format.ValueNull}, nil
			}
			// Go's integer remainder is defined for this pair, but spelling it
			// out avoids relying on overflow-adjacent division behaviour.
			if li == minInt64 && ri == -1 {
				return format.Value{Kind: format.ValueInt, Int: 0}, nil
			}
			return format.Value{Kind: format.ValueInt, Int: li % ri}, nil
		}
		// SQLite's real remainder truncates both operands to integers and
		// computes the integer remainder (OP_Remainder's fp_math path:
		// iB % iA on the IntValue() of each operand). A divisor that
		// truncates to zero yields NULL, and -1 is treated as 1.
		li2, lok := toInt(lv)
		ri2, rok := toInt(rv)
		if !lok || !rok {
			return format.Value{Kind: format.ValueNull}, nil
		}
		if ri2 == 0 {
			return format.Value{Kind: format.ValueNull}, nil
		}
		if ri2 == -1 {
			ri2 = 1
		}
		return format.Value{Kind: format.ValueFloat, Float: float64(li2 % ri2)}, nil
	}
	return format.Value{}, fmt.Errorf("%w: numericOp %s", ErrEvalUnsupportedExpr, op)
}

func intMultiplyOverflows(a, b int64) bool {
	if a == 0 || b == 0 {
		return false
	}
	if a == -1 {
		return b == minInt64
	}
	if b == -1 {
		return a == minInt64
	}
	product := a * b
	return product/b != a
}

func numericPair(v format.Value) (i int64, f float64, isInt bool) {
	switch v.Kind {
	case format.ValueInt:
		return v.Int, float64(v.Int), true
	case format.ValueFloat:
		return int64(v.Float), v.Float, false
	case format.ValueText:
		// SQLite implicit coercion: try int first, then float.
		s := strings.TrimSpace(string(v.Bytes))
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, float64(n), true
		}
		if x, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(x) && !math.IsInf(x, 0) {
			return int64(x), x, false
		}
		return 0, 0, true
	}
	return 0, 0, true
}

// CompareValues compares two values with SQLite's type ordering; the
// exported form is used by the driver planner.
func CompareValues(a, b format.Value) int {
	return compareValues(a, b)
}

func compareValues(a, b format.Value) int {
	return valuecmp.Compare(a, b)
}

// compareValuesWithCollation performs a comparison with an optional
// collation sequence. Supported collations:
//
//	NOCASE - case-insensitive (ASCII-only) comparison for text values.
//	RTRIM  - trims trailing whitespace before comparison.
//	BINARY or "" - default binary comparison.
//
// Other collation names fall back to the default binary comparison.
func compareValuesWithCollation(a, b format.Value, collation string) int {
	return valuecmp.CompareCollated(a, b, valuecmp.Collation(collation))
}

func equalValues(a, b format.Value) bool {
	return compareValues(a, b) == 0
}

// LitToValue converts a literal AST node to its value; exported for the
// driver planner.
func LitToValue(l *ast.Literal) format.Value {
	return litToValue(l)
}

func litToValue(l *ast.Literal) format.Value {
	switch l.Kind {
	case ast.LitNull:
		return format.Value{Kind: format.ValueNull}
	case ast.LitInt:
		return format.Value{Kind: format.ValueInt, Int: l.Int}
	case ast.LitFloat:
		return format.Value{Kind: format.ValueFloat, Float: l.Float}
	case ast.LitString:
		return format.Value{Kind: format.ValueText, Bytes: []byte(l.Str)}
	case ast.LitBlob:
		return format.Value{Kind: format.ValueBlob, Bytes: []byte(l.Str)}
	case ast.LitTrue:
		return format.Value{Kind: format.ValueInt, Int: 1}
	case ast.LitFalse:
		return format.Value{Kind: format.ValueInt, Int: 0}
	}
	return format.Value{Kind: format.ValueNull}
}

func boolValue(b bool) format.Value {
	if b {
		return format.Value{Kind: format.ValueInt, Int: 1}
	}
	return format.Value{Kind: format.ValueInt, Int: 0}
}

// IsTruthy reports whether a value is truthy in SQLite's sense.
func IsTruthy(v format.Value) bool {
	return isTruthy(v)
}

func isTruthy(v format.Value) bool {
	truth, _ := valuecmp.Truth(v)
	return truth
}

func toFloat(v format.Value) (float64, bool) {
	switch v.Kind {
	case format.ValueInt:
		return float64(v.Int), true
	case format.ValueFloat:
		return v.Float, true
	case format.ValueText, format.ValueBlob:
		x, err := strconv.ParseFloat(strings.TrimSpace(string(v.Bytes)), 64)
		if err == nil && !math.IsNaN(x) && !math.IsInf(x, 0) {
			return x, true
		}
	}
	return 0, false
}

func toInt(v format.Value) (int64, bool) {
	switch v.Kind {
	case format.ValueInt:
		return v.Int, true
	case format.ValueFloat:
		return int64(v.Float), true
	case format.ValueText, format.ValueBlob:
		n, err := strconv.ParseInt(strings.TrimSpace(string(v.Bytes)), 10, 64)
		if err == nil {
			return n, true
		}
	}
	return 0, false
}

func valueToText(v format.Value) string {
	switch v.Kind {
	case format.ValueText, format.ValueBlob:
		return string(v.Bytes)
	case format.ValueInt:
		return strconv.FormatInt(v.Int, 10)
	case format.ValueFloat:
		text, _ := sqlitePrintf("%!.15g", []format.Value{v})
		return text
	}
	return ""
}

func asciiLowerRune(r rune) rune {
	if r >= 'A' && r <= 'Z' {
		return r + ('a' - 'A')
	}
	return r
}

func likeRuneEqual(a, b rune, caseSensitive bool) bool {
	if caseSensitive {
		return a == b
	}
	return asciiLowerRune(a) == asciiLowerRune(b)
}

// likeMatch implements SQL LIKE: '%' = any number of chars, '_' = exactly
// one char.
func likeMatch(s, p string) bool              { return likeMatchOpt(s, p, 0, false, true) }
func likeMatchEsc(s, p string, esc rune) bool { return likeMatchOpt(s, p, esc, true, true) }
func likeMatchOpt(s, p string, esc rune, hasEsc, caseSensitive bool) bool {
	input, pattern := []rune(s), []rune(p)
	si, pi := 0, 0
	star := -1
	starS := 0
	for si < len(input) {
		// Escape char: matched case-sensitively against the pattern, then the
		// following pattern char is matched literally (with case folding if
		// caseSensitive is false). A dangling escape never matches.
		if hasEsc && pi < len(pattern) && pattern[pi] == esc {
			if pi+1 >= len(pattern) {
				return false
			}
			if likeRuneEqual(pattern[pi+1], input[si], caseSensitive) {
				si++
				pi += 2
				continue
			}
			if star != -1 {
				pi = star + 1
				starS++
				si = starS
				continue
			}
			return false
		}
		if pi < len(pattern) && (pattern[pi] == '_' || likeRuneEqual(pattern[pi], input[si], caseSensitive)) {
			si++
			pi++
		} else if pi < len(pattern) && pattern[pi] == '%' {
			star = pi
			starS = si
			pi++
		} else if star != -1 {
			pi = star + 1
			starS++
			si = starS
		} else {
			return false
		}
	}
	// Trailing wildcards can match the empty remainder; a dangling escape
	// at the end never matches.
	for pi < len(pattern) && pattern[pi] == '%' {
		pi++
	}
	if hasEsc && pi < len(pattern) && pattern[pi] == esc {
		return false
	}
	return pi == len(pattern)
}

// globMatch implements SQLite GLOB: * matches any sequence, ? matches one
// UTF-8 character, [...] matches a UTF-8 character class. Case-sensitive, no
// escaping. Returns true if s matches pattern p.
// globClassMatch evaluates a GLOB character class starting at p[pi]=='['
// against rune ch. Returns (matched, nextPatternIndex); the class consumes
// through the closing ']'. A leading ']' right after '[' or '[^' is treated
// as a literal member of the class, matching SQLite's patternCompare.
func globClassMatch(p []rune, pi int, ch rune) (bool, int) {
	i := pi + 1
	negate := false
	if i < len(p) && p[i] == '^' {
		negate = true
		i++
	}
	seen := false
	prior := rune(0)
	havePrior := false
	first := true
	for i < len(p) && (first || p[i] != ']') {
		first = false
		c := p[i]
		if c == '-' && havePrior && i+1 < len(p) && p[i+1] != ']' {
			hi := p[i+1]
			if ch >= prior && ch <= hi {
				seen = true
			}
			prior = 0
			havePrior = false
			i += 2
			continue
		}
		if c == ch {
			seen = true
		}
		prior = c
		havePrior = true
		i++
	}
	if i >= len(p) {
		// Unterminated class: no match.
		return false, len(p)
	}
	return seen != negate, i + 1
}

func globMatch(s, p string) bool {
	input, pattern := []rune(s), []rune(p)
	si, pi := 0, 0
	star, match := -1, 0
	for si < len(input) {
		matched := false
		next := pi
		if pi < len(pattern) && pattern[pi] == '[' {
			var consumed int
			matched, consumed = globClassMatch(pattern, pi, input[si])
			next = consumed
		} else if pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == input[si]) {
			matched = true
			next = pi + 1
		}
		if matched {
			si++
			pi = next
		} else if pi < len(pattern) && pattern[pi] == '*' {
			star = pi
			match = si
			pi++
		} else if star != -1 {
			pi = star + 1
			match++
			si = match
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

// bindOuterRow exposes row as the enclosing query's current row to any
// correlated reference evaluated inside a subquery plan. restoreOuterRow
// (deferred) reverts to the previous binding so nested evaluations keep
// their own scope.
func bindOuterRow(eval *EvalContext, row *Row) {
	if eval == nil || row == nil {
		return
	}
	eval.outerRowStack = append(eval.outerRowStack, eval.OuterRow)
	eval.OuterRow = row
}

func restoreOuterRow(eval *EvalContext) {
	if eval == nil || len(eval.outerRowStack) == 0 {
		return
	}
	eval.OuterRow = eval.outerRowStack[len(eval.outerRowStack)-1]
	eval.outerRowStack = eval.outerRowStack[:len(eval.outerRowStack)-1]
}

// CompileExistsEval creates an Eval that executes a pre-built sub-plan
// (Iterator) and returns 1 if the subquery produces at least one row, or
// 0 if the subquery is empty. The not flag inverts the result. This is
// used by the plan builder to pre-compile EXISTS (subquery) expressions.
// CompileExistsEval creates an Eval that executes a pre-built sub-plan
// (Iterator) and returns 1 if the subquery produces at least one row, or
// 0 if the subquery is empty. The not flag inverts the result.
//
// NOTE: Uses context.Background() because the Eval signature (func(*Row, []Value))
// does not accept a context. The parent query's cancellation will not propagate
// to the sub-plan's IO. This is a known limitation of the Eval design.
func CompileExistsEval(subPlan Iterator, not bool) Eval {
	return func(row *Row, eval *EvalContext) (format.Value, error) {
		ctx := eval.Context
		bindOuterRow(eval, row)
		defer restoreOuterRow(eval)
		if err := subPlan.Open(ctx); err != nil {
			return format.Value{}, err
		}
		row, err := subPlan.Next(ctx)
		closeErr := subPlan.Close(ctx)
		if err != nil {
			return format.Value{}, err
		}
		if closeErr != nil {
			return format.Value{}, closeErr
		}
		hasRows := row != nil
		if not {
			hasRows = !hasRows
		}
		if hasRows {
			return format.Value{Kind: format.ValueInt, Int: 1}, nil
		}
		return format.Value{Kind: format.ValueInt, Int: 0}, nil
	}
}

// CompileScalarSubqueryEval creates an Eval that evaluates a scalar
// subquery: the first column of the first row, or NULL when the
// subquery returns no rows.
func CompileScalarSubqueryEval(subPlan Iterator) Eval {
	return func(row *Row, eval *EvalContext) (format.Value, error) {
		ctx := eval.Context
		bindOuterRow(eval, row)
		defer restoreOuterRow(eval)
		if err := subPlan.Open(ctx); err != nil {
			return format.Value{}, err
		}
		row, err := subPlan.Next(ctx)
		closeErr := subPlan.Close(ctx)
		if err != nil {
			return format.Value{}, err
		}
		if closeErr != nil {
			return format.Value{}, closeErr
		}
		if row == nil || len(row.Values) == 0 {
			return format.Value{Kind: format.ValueNull}, nil
		}
		return row.Values[0], nil
	}
}

// CompileInSubqueryEval creates an Eval that evaluates expr IN (subquery).
func CompileInSubqueryEval(expr ast.Expr, subPlan Iterator, not bool) Eval {
	return CompileInSubqueryEvalWithSemantics(expr, subPlan, not, valuecmp.AffinityNone, "")
}

// CompileInSubqueryEvalWithSemantics evaluates expr [NOT] IN (subquery),
// applying the combined SQLite comparison affinity and collation of expr and
// the subquery's output column.
func CompileInSubqueryEvalWithSemantics(expr ast.Expr, subPlan Iterator, not bool, subAffinity valuecmp.Affinity, subCollation string) Eval {
	inner, err := Compile(expr)
	if err != nil {
		return func(_ *Row, _ *EvalContext) (format.Value, error) {
			return format.Value{}, err
		}
	}
	la, lc := expressionSemantics(expr)
	var affinity valuecmp.Affinity
	if isNumericAffinity(la) || isNumericAffinity(subAffinity) {
		affinity = valuecmp.AffinityNumeric
	} else if la == valuecmp.AffinityText || subAffinity == valuecmp.AffinityText {
		affinity = valuecmp.AffinityText
	}
	collation := valuecmp.Collation(subCollation)
	if lc != "" {
		collation = valuecmp.Collation(lc)
	}
	return func(row *Row, params *EvalContext) (format.Value, error) {
		if subPlan.Schema() == nil || len(subPlan.Schema().Names) != 1 {
			return format.Value{}, fmt.Errorf("sub-select returns %d columns - expected 1", subPlanSchemaLen(subPlan))
		}
		x, err := inner(row, params)
		if err != nil {
			return format.Value{}, err
		}
		ctx := params.Context
		bindOuterRow(params, row)
		defer restoreOuterRow(params)
		if x.Kind == format.ValueNull {
			// SQLite: NULL IN (empty set) is false (and NULL NOT IN
			// (empty set) is true); NULL IN (non-empty set) is NULL.
			if err := subPlan.Open(ctx); err != nil {
				return format.Value{}, err
			}
			first, err := subPlan.Next(ctx)
			closeErr := subPlan.Close(ctx)
			if err != nil {
				return format.Value{}, err
			}
			if closeErr != nil {
				return format.Value{}, closeErr
			}
			if first == nil {
				return boolValue(not), nil
			}
			return format.Value{Kind: format.ValueNull}, nil
		}

		if err := subPlan.Open(ctx); err != nil {
			return format.Value{}, err
		}
		var matched bool
		var hasNull bool
		for {
			subRow, err := subPlan.Next(ctx)
			if err != nil {
				subPlan.Close(ctx)
				return format.Value{}, err
			}
			if subRow == nil {
				break
			}
			if len(subRow.Values) != 1 {
				subPlan.Close(ctx)
				return format.Value{}, fmt.Errorf("IN subquery returned %d columns, want one", len(subRow.Values))
			}
			if subRow.Values[0].Kind == format.ValueNull {
				hasNull = true
				continue
			}
			lv, rv := applyComparisonAffinity(x, subRow.Values[0], affinity)
			if valuecmp.CompareCollated(lv, rv, collation) == 0 {
				matched = true
				break
			}
		}
		if err := subPlan.Close(ctx); err != nil {
			return format.Value{}, err
		}
		if matched {
			if not {
				return boolValue(false), nil
			}
			return boolValue(true), nil
		}
		if hasNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		return boolValue(not), nil
	}
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isRowExpr reports whether e is a parenthesised row value.
func isRowExpr(e ast.Expr) bool {
	_, ok := e.(*ast.RowExpr)
	return ok
}

// compileRowEval compiles a row-value expression into an evaluator that
// produces []format.Value.
func compileRowEval(e ast.Expr) (Eval, error) {
	re, ok := e.(*ast.RowExpr)
	if !ok {
		return nil, nil
	}
	evals := make([]Eval, len(re.Values))
	for i, x := range re.Values {
		ev, err := Compile(x)
		if err != nil {
			return nil, err
		}
		evals[i] = ev
	}
	return func(row *Row, p *EvalContext) (format.Value, error) {
		values := make([]format.Value, len(evals))
		for i, ev := range evals {
			v, err := ev(row, p)
			if err != nil {
				return format.Value{}, err
			}
			values[i] = v
		}
		return format.Value{Kind: format.ValueRow, Row: values}, nil
	}, nil
}

// compileRowComparison implements SQLite's row-value comparisons:
// element-wise with NULL propagation, lexicographic ordering for the
// ordering operators, and IS/IS NOT treating NULL elements as equal.
func compileRowComparison(op string, left, right ast.Expr) (Eval, error) {
	lRow, err := compileRowEval(left)
	if err != nil {
		return nil, err
	}
	rRow, err := compileRowEval(right)
	if err != nil {
		return nil, err
	}
	if lRow == nil || rRow == nil {
		return nil, fmt.Errorf("%w: row value misused", ErrEvalUnsupportedExpr)
	}
	return func(row *Row, p *EvalContext) (format.Value, error) {
		lv, err := lRow(row, p)
		if err != nil {
			return format.Value{}, err
		}
		rv, err := rRow(row, p)
		if err != nil {
			return format.Value{}, err
		}
		leftVals := lv.Row
		rightVals := rv.Row
		if len(leftVals) != len(rightVals) {
			return format.Value{}, fmt.Errorf("row value misused: %d vs %d elements", len(leftVals), len(rightVals))
		}
		nullsEq := op == "IS" || op == "IS NOT"
		negate := op == "IS NOT"
		var hadNull bool
		for i := range leftVals {
			l, r := leftVals[i], rightVals[i]
			if l.Kind == format.ValueNull || r.Kind == format.ValueNull {
				if nullsEq {
					if l.Kind != r.Kind {
						return boolValue(negate), nil
					}
					continue
				}
				switch op {
				case "<", "<=", ">", ">=":
					return format.Value{Kind: format.ValueNull}, nil
				}
				hadNull = true
				continue
			}
			// Apply per-element affinity like a scalar comparison of the
			// element expressions.
			la, ra, aff, coll := rowElementComparison(left, right, i)
			_ = la
			_ = ra
			if aff != valuecmp.AffinityNone && aff != valuecmp.AffinityBlob {
				l = valuecmp.ApplyAffinity(l, aff)
				r = valuecmp.ApplyAffinity(r, aff)
			}
			c := valuecmp.CompareCollated(l, r, coll)
			switch op {
			case "=", "==", "IS", "IS NOT":
				if c != 0 {
					return boolValue(negate), nil
				}
			case "<>", "!=":
				if c != 0 {
					return boolValue(true), nil
				}
			case "<":
				if c < 0 {
					return boolValue(true), nil
				}
				if c > 0 {
					return boolValue(false), nil
				}
			case "<=":
				if c < 0 {
					return boolValue(true), nil
				}
				if c > 0 {
					return boolValue(false), nil
				}
			case ">":
				if c > 0 {
					return boolValue(true), nil
				}
				if c < 0 {
					return boolValue(false), nil
				}
			case ">=":
				if c > 0 {
					return boolValue(true), nil
				}
				if c < 0 {
					return boolValue(false), nil
				}
			}
		}
		if hadNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		switch op {
		case "=", "==", "IS":
			return boolValue(true), nil
		case "IS NOT":
			return boolValue(false), nil
		case "<>", "!=":
			return boolValue(false), nil
		case "<", ">":
			return boolValue(false), nil
		default: // <=, >=
			return boolValue(true), nil
		}
	}, nil
}

// rowElementComparison returns the comparison semantics (affinity and
// collation) for the i-th elements of two row expressions.
func rowElementComparison(left, right ast.Expr, i int) (ast.Expr, ast.Expr, valuecmp.Affinity, valuecmp.Collation) {
	lr, ok1 := left.(*ast.RowExpr)
	rr, ok2 := right.(*ast.RowExpr)
	if ok1 && ok2 && i < len(lr.Values) && i < len(rr.Values) {
		aff, coll := comparisonSemantics(lr.Values[i], rr.Values[i])
		return lr.Values[i], rr.Values[i], aff, coll
	}
	return nil, nil, valuecmp.AffinityNone, valuecmp.Binary
}

func subPlanSchemaLen(p Iterator) int {
	if p == nil || p.Schema() == nil {
		return 0
	}
	return len(p.Schema().Names)
}

// isFTSAuxName reports whether name is an FTS5 auxiliary function.
func isFTSAuxName(name string) bool {
	switch strings.ToUpper(name) {
	case "BM25", "HIGHLIGHT", "SNIPPET", "OFFSETS":
		return true
	}
	return false
}

// compileFTSAux compiles an FTS5 auxiliary function call. The first
// argument must resolve to a column of the FTS table in the query; the
// per-statement MATCH state is found through EvalContext.MatchFTS.
func compileFTSAux(v *ast.FuncCall) (Eval, error) {
	name := strings.ToUpper(v.Name)
	tableIndex := -1
	colIndex := -1
	if len(v.Args) > 0 {
		if cr, ok := v.Args[0].(*ast.ColumnRef); ok && cr.Resolved != nil {
			tableIndex = cr.Resolved.TableIndex
			colIndex = cr.Resolved.ColIndex
		}
	}
	argEvals := make([]Eval, len(v.Args))
	for i, arg := range v.Args {
		evaluator, err := Compile(arg)
		if err != nil {
			return nil, err
		}
		argEvals[i] = evaluator
	}
	return func(row *Row, params *EvalContext) (format.Value, error) {
		if tableIndex < 0 || params == nil || params.MatchFTS == nil ||
			tableIndex >= len(params.MatchFTS) || params.MatchFTS[tableIndex] == nil {
			return format.Value{}, fmt.Errorf("unable to use function %s in the requested context", v.Name)
		}
		st := params.MatchFTS[tableIndex]
		// The first argument must be the table-name (hidden) column; a
		// regular column is not a cursor reference (reference: "no such
		// cursor").
		if colIndex >= 0 && colIndex < len(st.Cols) {
			return format.Value{}, fmt.Errorf("no such cursor: %d", colIndex)
		}
		args := make([]format.Value, len(argEvals))
		for i, ev := range argEvals {
			val, err := ev(row, params)
			if err != nil {
				return format.Value{}, err
			}
			args[i] = val
		}
		// The scan advances past the row before buffering operators
		// (Sort, aggregates) re-evaluate the projection, so prefer the
		// row's own rowid over the cursor's current position.
		rowID := st.RowID
		if row != nil && row.RowID != 0 {
			rowID = row.RowID
		}
		switch name {
		case "BM25":
			weights := make([]float64, 0, len(args)-1)
			for _, w := range args[1:] {
				f, _ := toFloat(w)
				weights = append(weights, f)
			}
			return format.Value{Kind: format.ValueFloat, Float: st.Bm25(rowID, weights)}, nil
		case "HIGHLIGHT":
			if len(args) != 4 {
				return format.Value{}, fmt.Errorf("wrong number of arguments to function highlight()")
			}
			col, _ := toInt(args[1])
			text, err := st.Highlight(params.Context, rowID, int(col), valueToText(args[2]), valueToText(args[3]))
			if err != nil {
				return format.Value{}, err
			}
			return format.Value{Kind: format.ValueText, Bytes: []byte(text)}, nil
		case "SNIPPET":
			if len(args) != 6 {
				return format.Value{}, fmt.Errorf("wrong number of arguments to function snippet()")
			}
			col, _ := toInt(args[1])
			n, _ := toInt(args[5])
			text, err := st.Snippet(params.Context, rowID, int(col), valueToText(args[2]), valueToText(args[3]), valueToText(args[4]), int(n))
			if err != nil {
				return format.Value{}, err
			}
			return format.Value{Kind: format.ValueText, Bytes: []byte(text)}, nil
		default: // OFFSETS: FTS5 has no offsets() implementation.
			return format.Value{}, fmt.Errorf("unable to use function offsets in the requested context")
		}
	}, nil
}
