package exec

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/vfs/membuf"
	"github.com/stretchr/testify/require"
)

type stubIter struct {
	schema   *Schema
	rows     []*Row
	pos      int
	openErr  error
	nextErr  error
	closeErr error
	failAt   int
}

func (s *stubIter) Schema() *Schema {
	if s.schema != nil {
		return s.schema
	}
	return &Schema{Names: []string{"a"}}
}
func (s *stubIter) Open(context.Context) error {
	s.pos = 0
	return s.openErr
}
func (s *stubIter) Next(context.Context) (*Row, error) {
	if s.nextErr != nil && (s.failAt == 0 || s.pos+1 == s.failAt) {
		return nil, s.nextErr
	}
	if s.pos >= len(s.rows) {
		return nil, nil
	}
	r := s.rows[s.pos]
	s.pos++
	return r, nil
}
func (s *stubIter) Close(context.Context) error { return s.closeErr }

func TestExec_ScalarCastSubstrPrintfJsonDatetimeReview(t *testing.T) {
	ctx := context.Background()

	// 1. substrBounds overflow-safe clamping.
	lo, hi := substrBounds(0, 1, 5, true)
	require.Equal(t, 0, lo)
	require.Equal(t, 0, hi)
	lo, hi = substrBounds(5, 0, 0, true)
	require.Equal(t, 0, lo)
	require.Equal(t, 0, hi)
	lo, hi = substrBounds(5, -10, 0, true)
	require.Equal(t, 0, lo)
	require.Equal(t, 0, hi)
	lo, hi = substrBounds(5, -10, 3, true)
	require.Equal(t, 0, lo)
	require.Equal(t, 0, hi)
	lo, hi = substrBounds(5, -10, 8, true) // skip=5, rem=3
	require.Equal(t, 0, lo)
	require.Equal(t, 3, hi)
	lo, hi = substrBounds(5, -10, 100, true) // rem > total -> clamped to 5
	require.Equal(t, 0, lo)
	require.Equal(t, 5, hi)
	lo, hi = substrBounds(5, 2, -10, true) // lo < 0 clamped to 0
	require.Equal(t, 0, lo)
	require.Equal(t, 1, hi)
	lo, hi = substrBounds(5, 10, -2, true) // hi > total clamped to 5, lo=7 >= hi=5 -> 0,0
	require.Equal(t, 0, lo)
	require.Equal(t, 0, hi)

	// 2. Cast integer overflow / MinInt64 / NaN / real overflow.
	require.Equal(t, int64(math.MaxInt64), parseIntPrefix("99999999999999999999999"))
	require.Equal(t, int64(math.MinInt64), parseIntPrefix("-99999999999999999999999"))
	require.Equal(t, int64(math.MinInt64), parseIntPrefix("-9223372036854775808"))
	require.Equal(t, int64(0), floatToInt64(math.NaN()))
	require.True(t, math.IsInf(parseRealPrefix("1e999"), 1))

	// 3. toFloat rejects NaN/Inf text.
	_, ok := toFloat(format.Value{Kind: format.ValueText, Bytes: []byte("NaN")})
	require.False(t, ok)
	_, ok = toFloat(format.Value{Kind: format.ValueText, Bytes: []byte("Inf")})
	require.False(t, ok)

	// 4. datetime empty modifier.
	var dt sqliteDateTime
	require.False(t, dt.parseModifier("", 1))

	// 5. printf TooBig width / precision / * args / sign prefix.
	_, _, err := sqlitePrintfErr("%999999999s", []format.Value{{Kind: format.ValueText, Bytes: []byte("x")}})
	require.Error(t, err)
	_, _, err = sqlitePrintfErr("%*s", []format.Value{{Kind: format.ValueInt, Int: 999999999}, {Kind: format.ValueText, Bytes: []byte("x")}})
	require.Error(t, err)
	_, _, err = sqlitePrintfErr("%*s", []format.Value{{Kind: format.ValueInt, Int: math.MinInt64}, {Kind: format.ValueText, Bytes: []byte("x")}})
	require.Error(t, err)
	_, _, err = sqlitePrintfErr("%.999999999f", []format.Value{{Kind: format.ValueFloat, Float: 1.0}})
	require.Error(t, err)
	_, _, err = sqlitePrintfErr("%.*f", []format.Value{{Kind: format.ValueInt, Int: 999999999}, {Kind: format.ValueFloat, Float: 1.0}})
	require.Error(t, err)
	_, _, err = sqlitePrintfErr("%.*s", []format.Value{{Kind: format.ValueInt, Int: -5}, {Kind: format.ValueText, Bytes: []byte("hi")}})
	require.NoError(t, err)
	_, _, err = sqlitePrintfErr("%999999999d", []format.Value{{Kind: format.ValueInt, Int: 1}})
	require.Error(t, err)
	out, _, err := sqlitePrintfErr("%+05d % 05d %-05d", []format.Value{{Kind: format.ValueInt, Int: 7}, {Kind: format.ValueInt, Int: 7}, {Kind: format.ValueInt, Int: -7}})
	require.NoError(t, err)
	require.Contains(t, out, "+0007")
	out, _, err = sqlitePrintfErr("%", nil)
	require.NoError(t, err)
	require.Equal(t, "%", out)

	// 6. zeroblob / randomblob TooBig.
	zb := LookupScalar("zeroblob")
	_, err = zb.Fn([]format.Value{{Kind: format.ValueInt, Int: 2_000_000_000}})
	require.Error(t, err)
	rb := LookupScalar("randomblob")
	_, err = rb.Fn([]format.Value{{Kind: format.ValueInt, Int: 2_000_000_000}})
	require.Error(t, err)

	// 7. JSON deep nesting, json_set intermediate object & array append, json_patch, jsonb errors.
	deepArr := strings.Repeat("[", 1005) + strings.Repeat("]", 1005)
	_, err = LookupScalar("json").Fn([]format.Value{{Kind: format.ValueText, Bytes: []byte(deepArr)}})
	require.Error(t, err)
	deepObj := strings.Repeat(`{"a":`, 1005) + "1" + strings.Repeat("}", 1005)
	_, err = LookupScalar("json").Fn([]format.Value{{Kind: format.ValueText, Bytes: []byte(deepObj)}})
	require.Error(t, err)

	jSet := LookupScalar("json_set")
	v, err := jSet.Fn([]format.Value{
		{Kind: format.ValueText, Bytes: []byte(`{}`)},
		{Kind: format.ValueText, Bytes: []byte(`$.a.b`)},
		{Kind: format.ValueInt, Int: 1},
	})
	require.NoError(t, err)
	require.Equal(t, `{"a":{"b":1}}`, string(v.Bytes))

	v, err = jSet.Fn([]format.Value{
		{Kind: format.ValueText, Bytes: []byte(`[1]`)},
		{Kind: format.ValueText, Bytes: []byte(`$[#]`)},
		{Kind: format.ValueInt, Int: 2},
	})
	require.NoError(t, err)
	require.Equal(t, `[1,2]`, string(v.Bytes))

	v, err = jSet.Fn([]format.Value{
		{Kind: format.ValueText, Bytes: []byte(`[1]`)},
		{Kind: format.ValueText, Bytes: []byte(`$[#].x`)},
		{Kind: format.ValueInt, Int: 2},
	})
	require.NoError(t, err)
	require.Equal(t, `[1,{"x":2}]`, string(v.Bytes))

	jPatch := LookupScalar("json_patch")
	v, err = jPatch.Fn([]format.Value{
		{Kind: format.ValueText, Bytes: []byte(`{"a":1}`)},
		{Kind: format.ValueText, Bytes: []byte(`{"a":{"x":2,"y":null}}`)},
	})
	require.NoError(t, err)
	require.Equal(t, `{"a":{"x":2}}`, string(v.Bytes))

	badJSON := format.Value{Kind: format.ValueText, Bytes: []byte(`{bad`)}
	badPath := format.Value{Kind: format.ValueText, Bytes: []byte(`notapath`)}
	for _, fnName := range []string{"jsonb_extract", "jsonb_set", "jsonb_remove", "jsonb_array_length"} {
		spec := LookupScalar(fnName)
		args := []format.Value{badJSON, badPath}
		if fnName == "jsonb_set" {
			args = append(args, format.Value{Kind: format.ValueInt, Int: 1})
		}
		_, err := spec.Fn(args)
		require.Error(t, err, fnName)
	}
	jv, err := LookupScalar("jsonb_valid").Fn([]format.Value{{Kind: format.ValueNull}})
	require.NoError(t, err)
	require.Equal(t, format.ValueNull, jv.Kind)

	// 8. json_each / jsonbUnescapeBytes / rootPath edges.
	require.Equal(t, []byte(`a"b`), jsonbUnescapeBytes([]byte(`a\"b`)))
	k, parent := jsonTreeRootKeyAndParent("$", nil, 0)
	require.Equal(t, format.ValueNull, k.Kind)
	require.Equal(t, "$", parent)
	idxElems := []jsonbPathElem{{kind: jsonbPathIndex}}
	k, parent = jsonTreeRootKeyAndParent("$.a[1]", idxElems, 1)
	require.Equal(t, format.ValueInt, k.Kind)
	require.Equal(t, int64(1), k.Int)
	require.Equal(t, "$.a", parent)
	k, parent = jsonTreeRootKeyAndParent("$[12]", idxElems, 12)
	require.Equal(t, int64(12), k.Int)
	require.Equal(t, "$", parent)
	appendElems := []jsonbPathElem{{kind: jsonbPathAppend}}
	k, parent = jsonTreeRootKeyAndParent("$raw", appendElems, 0)
	require.Equal(t, "raw", string(k.Bytes))
	require.Equal(t, "$", parent)
	k, parent = jsonTreeRootKeyAndParent(`$."a\"b".c`, []jsonbPathElem{{kind: jsonbPathKey, key: []byte(`c`), rawKey: true}}, 0)
	require.Equal(t, "c", string(k.Bytes))
	require.Equal(t, `$."a\"b"`, parent)
	k, parent = jsonTreeRootKeyAndParent(`$."a\"b"`, []jsonbPathElem{{kind: jsonbPathKey, key: []byte(`a\"b`)}}, 0)
	require.Equal(t, `a"b`, string(k.Bytes))
	require.Equal(t, "$", parent)
	_ = jsonPathLastComponentStart(`$."a\"b"[0].c!`)

	// json_each with missing root path -> zero rows, and json_tree with escaped key.
	modEach := &jsonEachModule{tree: false}
	cur, err := modEach.OpenFunc(ctx, []format.Value{
		{Kind: format.ValueText, Bytes: []byte(`{"a\"b":1}`)},
		{Kind: format.ValueText, Bytes: []byte(`$.missing`)},
	})
	require.NoError(t, err)
	r0, err := cur.Next(ctx)
	require.NoError(t, err)
	require.Nil(t, r0)
	require.NoError(t, cur.Close(ctx))

	modTree := &jsonEachModule{tree: true}
	cur2, err := modTree.OpenFunc(ctx, []format.Value{
		{Kind: format.ValueText, Bytes: []byte(`{"a\"b":{"c":2}}`)},
	})
	require.NoError(t, err)
	r1, err := cur2.Next(ctx)
	require.NoError(t, err)
	require.NotNil(t, r1)
	require.NoError(t, cur2.Close(ctx))
}

func TestExec_TriggerSubstAlterRewriteAndConstraintWalk(t *testing.T) {
	tbl := &analyzer.Table{
		Name: "t",
		Columns: []analyzer.Column{
			{Name: "a", Affinity: analyzer.AffinityInteger},
			{Name: "b", Affinity: analyzer.AffinityText},
		},
	}
	refs := triggerRowRefs{
		oldVals:     []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueText, Bytes: []byte("old")}},
		newVals:     []format.Value{{Kind: format.ValueInt, Int: 2}, {Kind: format.ValueText, Bytes: []byte("new")}},
		oldRowID:    10,
		newRowID:    20,
		hasOldRowID: true,
		hasNewRowID: true,
	}

	eOld := substExpr(&ast.ColumnRef{Table: "OLD", Column: "rowid"}, tbl, refs)
	require.Equal(t, int64(10), eOld.(*ast.Literal).Int)
	eNew := substExpr(&ast.ColumnRef{Table: "NEW", Column: "_rowid_"}, tbl, refs)
	require.Equal(t, int64(20), eNew.(*ast.Literal).Int)

	refA := &ast.ColumnRef{Table: "NEW", Column: "a"}
	innerSel := &ast.SelectStmt{
		Cols: []ast.ResultCol{{Expr: &ast.FuncCall{
			Name: "sum",
			Args: []ast.Expr{refA},
			Over: &ast.OverClause{
				PartitionBy: []ast.Expr{refA},
				OrderBy:     []ast.OrderTerm{{Expr: refA}},
				Frame:       &ast.WindowFrame{Start: ast.FrameBound{N: refA}, End: ast.FrameBound{N: refA}},
			},
		}}},
		From: &ast.JoinExpr{
			Left: &ast.ParenJoinRef{Inner: &ast.TableRef{Name: "f", Args: []ast.Expr{refA}}},
			Right: &ast.JoinExpr{
				Left:  &ast.SubqueryRef{Query: &ast.SelectStmt{Cols: []ast.ResultCol{{Expr: refA}}}},
				Right: &ast.ValuesRef{Rows: [][]ast.Expr{{refA}}},
				On:    &ast.CollateExpr{Expr: refA, Name: "NOCASE"},
			},
			On: &ast.RowExpr{Values: []ast.Expr{refA}},
		},
		Where: &ast.BinaryOp{
			Op: "AND",
			Left: &ast.InSubqueryExpr{
				Expr:  refA,
				Query: &ast.SelectStmt{Cols: []ast.ResultCol{{Expr: refA}}},
			},
			Right: &ast.BinaryOp{
				Op:    "AND",
				Left:  &ast.SubqueryExpr{Query: &ast.SelectStmt{Cols: []ast.ResultCol{{Expr: refA}}}},
				Right: &ast.ExistsExpr{Query: &ast.SelectStmt{Cols: []ast.ResultCol{{Expr: refA}}}},
			},
		},
		GroupBy: []ast.Expr{refA},
	}
	uStmt := &ast.UnionStmt{
		With: &ast.WithClause{CTEs: []ast.CTE{{
			Name:           "c",
			Query:          &ast.SelectStmt{Cols: []ast.ResultCol{{Expr: refA}}},
			RecursiveQuery: &ast.SelectStmt{Cols: []ast.ResultCol{{Expr: refA}}},
		}}},
		Left:    &ast.UnionStmt{Right: innerSel},
		Right:   innerSel,
		OrderBy: []ast.OrderTerm{{Expr: refA}},
		Limit:   refA,
		Offset:  refA,
	}
	outU := substStmt(uStmt, tbl, refs)
	require.NotNil(t, outU)
	require.Nil(t, substQuery(nil, tbl, refs))
	require.Nil(t, substFromItem(nil, tbl, refs))

	insUp := &ast.InsertStmt{
		Table: &ast.TableRef{Name: "t"},
		Rows:  [][]ast.Expr{{refA}},
		Upsert: &ast.UpsertClause{
			Sets:  []ast.UpsertSet{{Column: "a", Expr: refA}},
			Where: refA,
		},
	}
	require.NotNil(t, substStmt(insUp, tbl, refs))

	// alter_rewrite walkExpr & bracketed identifier quoting & needsQuoting.
	visited := 0
	walkExpr(&ast.FuncCall{
		Name:    "sum",
		OrderBy: []ast.OrderTerm{{Expr: &ast.CollateExpr{Expr: &ast.RowExpr{Values: []ast.Expr{&ast.ColumnRef{Column: "a"}}}, Name: "NOCASE"}}},
		Over: &ast.OverClause{
			PartitionBy: []ast.Expr{&ast.ColumnRef{Column: "a"}},
			OrderBy:     []ast.OrderTerm{{Expr: &ast.ColumnRef{Column: "b"}}},
		},
	}, func(ast.Expr) { visited++ })
	require.Greater(t, visited, 0)
	require.Equal(t, 8, quotedIdentEnd("[my col]", 0))
	require.True(t, needsQuoting(""))
	require.True(t, needsQuoting("1abc"))
	require.True(t, needsQuoting("a b"))

	// mutation.go resolveConstraintColumns on RowExpr, MatchExpr, FuncCall.OrderBy, FuncCall.Filter.
	require.NoError(t, resolveConstraintColumns(&ast.RowExpr{Values: []ast.Expr{&ast.ColumnRef{Column: "a"}}}, tbl))
	require.Error(t, resolveConstraintColumns(&ast.RowExpr{Values: []ast.Expr{&ast.ColumnRef{Column: "missing"}}}, tbl))
	require.NoError(t, resolveConstraintColumns(&ast.MatchExpr{Expr: &ast.ColumnRef{Column: "a"}, Pattern: &ast.ColumnRef{Column: "b"}}, tbl))
	require.Error(t, resolveConstraintColumns(&ast.MatchExpr{Expr: &ast.ColumnRef{Column: "missing"}, Pattern: &ast.ColumnRef{Column: "b"}}, tbl))
	require.Error(t, resolveConstraintColumns(&ast.FuncCall{Name: "count", OrderBy: []ast.OrderTerm{{Expr: &ast.ColumnRef{Column: "missing"}}}}, tbl))
	require.Error(t, resolveConstraintColumns(&ast.FuncCall{Name: "count", Filter: &ast.ColumnRef{Column: "missing"}}, tbl))
}

func TestExec_IterErrorCleanupCTEWindowAndPageFree(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("iter boom")

	// 1. NestedLoopJoin, HashJoin, UnionAll error & Close cleanup.
	nlj := NewNestedLoopJoin(&stubIter{rows: []*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}}, &stubIter{openErr: boom}, nil, false, true, nil)
	require.ErrorIs(t, nlj.Open(ctx), boom)
	nlj2 := NewNestedLoopJoin(&stubIter{}, &stubIter{nextErr: boom}, nil, false, true, nil)
	require.ErrorIs(t, nlj2.Open(ctx), boom)
	nlj3 := NewNestedLoopJoin(&stubIter{rows: []*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}}, &stubIter{closeErr: boom}, nil, false, true, nil)
	require.ErrorIs(t, nlj3.Open(ctx), boom)

	hj := NewHashJoin(
		&stubIter{closeErr: boom},
		&stubIter{closeErr: errors.New("right close")},
		nil, nil,
	)
	require.ErrorIs(t, hj.Close(ctx), boom)
	hj2 := NewHashJoin(&stubIter{}, &stubIter{closeErr: boom}, nil, nil)
	require.ErrorIs(t, hj2.Close(ctx), boom)

	ua := &UnionAll{Left: &stubIter{}, Right: &stubIter{openErr: boom}, setOp: SetOpIntersect}
	require.ErrorIs(t, ua.Open(ctx), boom)
	uaNext := &UnionAll{Left: &stubIter{}, Right: &stubIter{nextErr: boom}, setOp: SetOpIntersect}
	require.ErrorIs(t, uaNext.Open(ctx), boom)
	uaClose := &UnionAll{Left: &stubIter{}, Right: &stubIter{closeErr: boom}, setOp: SetOpIntersect}
	require.ErrorIs(t, uaClose.Open(ctx), boom)
	ua2 := &UnionAll{Left: &stubIter{}, Right: &stubIter{nextErr: boom}}
	require.NoError(t, ua2.Open(ctx))
	_, err := ua2.Next(ctx)
	require.ErrorIs(t, err, boom)
	ua3 := &UnionAll{Left: &stubIter{closeErr: boom}, Right: &stubIter{closeErr: errors.New("r")}, leftOpen: true, rightOpen: true}
	require.ErrorIs(t, ua3.Close(ctx), boom)
	ua4 := &UnionAll{Left: &stubIter{}, Right: &stubIter{closeErr: boom}, leftOpen: true, rightOpen: true}
	require.ErrorIs(t, ua4.Close(ctx), boom)

	// 2. CTE error cleanup and injectIntoPlan across all plan wrapper types.
	cs := &CteScan{Plan: &stubIter{nextErr: boom}}
	require.ErrorIs(t, cs.Open(ctx), boom)
	cs2 := &CteScan{Plan: &stubIter{openErr: boom}}
	require.ErrorIs(t, cs2.Open(ctx), boom)

	recErr := &RecursiveCteScan{Anchor: &stubIter{openErr: boom}}
	require.ErrorIs(t, recErr.Open(ctx), boom)
	recErr2 := &RecursiveCteScan{Anchor: &stubIter{nextErr: boom}}
	require.NoError(t, recErr2.Open(ctx))
	_, err = recErr2.Next(ctx)
	require.ErrorIs(t, err, boom)
	recErrAnchorClose := &RecursiveCteScan{Anchor: &stubIter{closeErr: boom}}
	require.NoError(t, recErrAnchorClose.Open(ctx))
	_, err = recErrAnchorClose.Next(ctx)
	require.ErrorIs(t, err, boom)
	recErr3 := &RecursiveCteScan{
		Anchor:    &stubIter{rows: []*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}},
		Recursive: &stubIter{openErr: boom},
	}
	require.NoError(t, recErr3.Open(ctx))
	_, err = recErr3.Next(ctx)
	require.ErrorIs(t, err, boom)
	require.NoError(t, recErr3.Close(ctx))
	recErr4 := &RecursiveCteScan{
		Anchor:    &stubIter{rows: []*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}},
		Recursive: &stubIter{nextErr: boom},
	}
	require.NoError(t, recErr4.Open(ctx))
	_, err = recErr4.Next(ctx)
	require.ErrorIs(t, err, boom)
	recErr5 := &RecursiveCteScan{
		Anchor:    &stubIter{rows: []*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}},
		Recursive: &stubIter{closeErr: boom},
	}
	require.NoError(t, recErr5.Open(ctx))
	_, err = recErr5.Next(ctx)
	require.ErrorIs(t, err, boom)
	recCloseOpen := &RecursiveCteScan{Anchor: &stubIter{closeErr: boom}}
	require.NoError(t, recCloseOpen.Open(ctx))
	require.ErrorIs(t, recCloseOpen.Close(ctx), boom)

	leafWork := &CteScan{Plan: &EmptyIterator{}}
	tree := &UnionAll{
		Left: &NestedLoopJoin{
			Left:  &CteScan{Plan: &Reverse{Child: leafWork}},
			Right: &HashJoin{Left: &stubIter{}, Right: &stubIter{}},
		},
		Right: &MergeJoin{Left: &stubIter{}, Right: &stubIter{}},
	}
	require.True(t, injectIntoPlan(tree, []*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}))

	// 3. WindowSort GROUPS frame + DESC RANGE frame + lag/nth_value/ntile/group_concat edge cases.
	rows := []*Row{
		{Values: []format.Value{{Kind: format.ValueNull}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: 10}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: 10}}},
		{Values: []format.Value{{Kind: format.ValueFloat, Float: 8.5}}},
		{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("z")}}},
	}
	col0 := &ast.ColumnRef{Column: "a", Resolved: &ast.ResolvedColumn{SlotIndex: 0}}
	runWin := func(ws *WindowSort) error {
		if err := ws.Open(ctx); err != nil {
			return err
		}
		for {
			r, err := ws.Next(ctx)
			if err != nil {
				_ = ws.Close(ctx)
				return err
			}
			if r == nil {
				break
			}
		}
		return ws.Close(ctx)
	}
	wsRangeDesc := NewWindowSort(
		&stubIter{rows: rows},
		&ast.OverClause{
			OrderBy: []ast.OrderTerm{{Expr: col0, Desc: true}},
			Frame: &ast.WindowFrame{
				Mode:  ast.FrameRange,
				Start: ast.FrameBound{Kind: ast.BoundNPreceding, N: &ast.Literal{Kind: ast.LitFloat, Float: 1.5}},
				End:   ast.FrameBound{Kind: ast.BoundNFollowing, N: &ast.Literal{Kind: ast.LitFloat, Float: 1.5}},
			},
		},
		[]WindowFuncSpec{{Name: "SUM", Args: []ast.Expr{col0}, Spec: &ast.FuncCall{Name: "sum", Args: []ast.Expr{col0}}}},
		nil,
	)
	require.NoError(t, runWin(wsRangeDesc))

	wsGroups := NewWindowSort(
		&stubIter{rows: rows},
		&ast.OverClause{
			OrderBy: []ast.OrderTerm{{Expr: col0}},
			Frame: &ast.WindowFrame{
				Mode:  ast.FrameGroups,
				Start: ast.FrameBound{Kind: ast.BoundNPreceding, N: &ast.Literal{Kind: ast.LitInt, Int: 2}},
				End:   ast.FrameBound{Kind: ast.BoundNFollowing, N: &ast.Literal{Kind: ast.LitInt, Int: 2}},
			},
		},
		[]WindowFuncSpec{
			{Name: "SUM", Args: []ast.Expr{col0}, Spec: &ast.FuncCall{Name: "sum", Args: []ast.Expr{col0}}},
			{Name: "LAG", Args: []ast.Expr{col0, &ast.Literal{Kind: ast.LitNull}, &ast.Literal{Kind: ast.LitInt, Int: 99}}},
			{Name: "GROUP_CONCAT", Args: []ast.Expr{col0, &ast.Literal{Kind: ast.LitNull}}, Spec: &ast.FuncCall{Name: "group_concat", Args: []ast.Expr{col0, &ast.Literal{Kind: ast.LitNull}}}},
		},
		nil,
	)
	require.NoError(t, runWin(wsGroups))

	wsNthErr := NewWindowSort(
		&stubIter{rows: rows[:2]},
		&ast.OverClause{},
		[]WindowFuncSpec{{Name: "NTH_VALUE", Args: []ast.Expr{col0, &ast.Literal{Kind: ast.LitInt, Int: 0}}}},
		nil,
	)
	require.Error(t, runWin(wsNthErr))

	wsNtileErr := NewWindowSort(
		&stubIter{rows: rows[:2]},
		&ast.OverClause{},
		[]WindowFuncSpec{{Name: "NTILE", Args: []ast.Expr{&ast.Literal{Kind: ast.LitString, Str: "abc"}}}},
		nil,
	)
	require.Error(t, runWin(wsNtileErr))

	// 4. HashAggregate group_concat with NULL separator and non-null separator.
	ha := &HashAggregate{
		Child:     &stubIter{rows: rows[:3]},
		NoGroupBy: true,
		Aggs: []AggSpec{
			{
				Kind:          AggGroupConcat,
				ArgEval:       func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[0], nil },
				SeparatorEval: func(*Row, *EvalContext) (format.Value, error) { return format.Value{Kind: format.ValueNull}, nil },
			},
			{
				Kind:    AggGroupConcat,
				ArgEval: func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[0], nil },
				SeparatorEval: func(*Row, *EvalContext) (format.Value, error) {
					return format.Value{Kind: format.ValueText, Bytes: []byte("|")}, nil
				},
			},
		},
	}
	require.NoError(t, ha.Open(ctx))
	r, err := ha.Next(ctx)
	require.NoError(t, err)
	require.NotNil(t, r)
	require.NoError(t, ha.Close(ctx))

	// 5. collectTreePages overflow chain + cyclic overflow + canceled ctx.
	mem := membuf.NewRW(4096)
	raw1 := make([]byte, 4096)
	_, err = format.NewLeafPage(format.LeafTable, raw1, 1)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(raw1[28:32], 1)
	_, err = mem.WriteAt(ctx, raw1, 0)
	require.NoError(t, err)
	wp, err := pager.NewWithWAL(mem, 4096, 0, pager.WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	defer wp.Close(ctx)
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	defer tx.Rollback()

	ovPg, ovBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(ovBuf[0:4], uint32(ovPg))
	leafPg, leafBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	lpb, err := format.NewLeafPage(format.LeafTable, leafBuf, uint32(leafPg))
	require.NoError(t, err)
	_, ovBytes := format.TableLeafCellSize(1, 5000, 4096, 0)
	require.NoError(t, lpb.InsertLeafCell(0, format.EncodeTableLeafCell(1, 5000, make([]byte, 5000-int(ovBytes)), uint32(ovPg)).Bytes))

	pgs, err := collectTreePages(ctx, tx, leafPg)
	require.NoError(t, err)
	require.Equal(t, []pager.PageNo{leafPg, ovPg}, pgs)

	// Error reading missing overflow page and missing root page.
	binary.BigEndian.PutUint32(ovBuf[0:4], 999)
	_, err = collectTreePages(ctx, tx, leafPg)
	require.Error(t, err)
	_, err = collectTreePages(ctx, tx, pager.PageNo(999))
	require.Error(t, err)
}

func TestInsertExec_LazyMaxRowIDErrors(t *testing.T) {
	ctx := context.Background()
	mem := membuf.NewRW(4096)
	raw1 := make([]byte, 4096)
	_, err := format.NewLeafPage(format.LeafTable, raw1, 1)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(raw1[28:32], 1)
	_, err = mem.WriteAt(ctx, raw1, 0)
	require.NoError(t, err)
	wp, err := pager.NewWithWAL(mem, 4096, 0, pager.WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	defer wp.Close(ctx)
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	// Close the transaction so maxRowID fails with ErrTxClosed.
	require.NoError(t, tx.Rollback())

	nullVal := func(*Row, *EvalContext) (format.Value, error) {
		return format.Value{Kind: format.ValueNull}, nil
	}
	intVal := func(*Row, *EvalContext) (format.Value, error) {
		return format.Value{Kind: format.ValueInt, Int: 1}, nil
	}

	// AutoIncrement path calls ensureMaxRowID up front.
	ieAuto := &InsertExec{
		Tx: tx,
		Table: &analyzer.Table{
			Name:          "t_auto",
			RootPage:      2,
			AutoIncrement: true,
			Columns:       []analyzer.Column{{Name: "id", Affinity: analyzer.AffinityInteger, PrimaryKey: true, AutoIncrement: true}},
		},
		Cols:     []int{0},
		Rows:     [][]Eval{{nullVal}},
		PageSize: 4096,
	}
	_, err = ieAuto.Run(ctx)
	require.Error(t, err)

	// Non-AutoIncrement implicit rowID path calls ensureMaxRowID lazily in the loop.
	ieLazy := &InsertExec{
		Tx: tx,
		Table: &analyzer.Table{
			Name:     "t_lazy",
			RootPage: 2,
			Columns:  []analyzer.Column{{Name: "a", Affinity: analyzer.AffinityInteger}},
		},
		Cols:     []int{0},
		Rows:     [][]Eval{{intVal}},
		PageSize: 4096,
	}
	_, err = ieLazy.Run(ctx)
	require.Error(t, err)
}
