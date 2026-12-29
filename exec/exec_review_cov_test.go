package exec

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/parser"
	"github.com/eslizn/cbs/vfs/membuf"
	"github.com/stretchr/testify/require"
)

func newExecTestDB(t *testing.T, autoVacuum bool) (*pager.WriteablePager, Catalog) {
	t.Helper()
	ctx := context.Background()
	mem := membuf.NewRW(4096)
	raw1 := make([]byte, 4096)
	_, err := format.NewLeafPage(format.LeafTable, raw1, 1)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(raw1[28:32], 1)
	if autoVacuum {
		binary.BigEndian.PutUint32(raw1[52:56], 1)
	}
	_, err = mem.WriteAt(ctx, raw1, 0)
	require.NoError(t, err)
	wp, err := pager.NewWithWAL(mem, 4096, 0, pager.WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wp.Close(ctx) })
	return wp, WrapCatalog(analyzer.NewCatalog())
}

func mustParseStmt(t *testing.T, sqlText string) ast.Stmt {
	t.Helper()
	s, err := parser.Parse(sqlText)
	require.NoError(t, err, sqlText)
	require.NotEmpty(t, s)
	return s[0]
}

func TestExecReviewSmallFilesCoverage(t *testing.T) {
	ctx := context.Background()

	// 1. aggregate.go: json_group_array/object BLOB errors, unknown AggKind, ordered group_concat sep (non-null & null), jsonGroupResultErr bad json.
	{
		rows := []*Row{
			{Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueBlob, Bytes: []byte{1, 2}}}},
		}
		// json_group_array with BLOB fails finalize (L260, L565-566).
		ha1 := &HashAggregate{
			Child:     &stubIter{rows: rows},
			GroupKeys: []Eval{func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[0], nil }},
			Aggs:      []AggSpec{{Kind: AggJsonGroupArray, ArgEval: func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[1], nil }}},
		}
		require.Error(t, ha1.Open(ctx))
		_ = ha1.Close(ctx)

		// json_group_object with BLOB value fails finalize (L285).
		ha3 := &HashAggregate{
			Child:     &stubIter{rows: rows},
			GroupKeys: []Eval{func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[0], nil }},
			Aggs: []AggSpec{{
				Kind: AggJsonGroupObject,
				ArgEval: func(r *Row, _ *EvalContext) (format.Value, error) {
					return format.Value{Kind: format.ValueText, Bytes: []byte("k")}, nil
				},
				ArgEval2: func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[1], nil },
			}},
		}
		require.Error(t, ha3.Open(ctx))
		_ = ha3.Close(ctx)

		// Unknown AggKind returns NULL (L340).
		var st aggState
		v, err := st.finalize(AggKind(255))
		require.NoError(t, err)
		require.Equal(t, format.ValueNull, v.Kind)

		// Ordered group_concat with non-NULL and NULL separators (L513-516).
		gcRows := []*Row{
			{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("b")}, {Kind: format.ValueInt, Int: 2}}},
			{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("a")}, {Kind: format.ValueInt, Int: 1}}},
		}
		haGC := &HashAggregate{
			Child:     &stubIter{rows: gcRows},
			NoGroupBy: true,
			Aggs: []AggSpec{
				{
					Kind:    AggGroupConcat,
					ArgEval: func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[0], nil },
					SeparatorEval: func(*Row, *EvalContext) (format.Value, error) {
						return format.Value{Kind: format.ValueText, Bytes: []byte("-")}, nil
					},
					OrderBy:   []Eval{func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[1], nil }},
					OrderDesc: []bool{false},
				},
				{
					Kind:          AggGroupConcat,
					ArgEval:       func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[0], nil },
					SeparatorEval: func(*Row, *EvalContext) (format.Value, error) { return format.Value{Kind: format.ValueNull}, nil },
					OrderBy:       []Eval{func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[1], nil }},
					OrderDesc:     []bool{false},
				},
			},
		}
		require.NoError(t, haGC.Open(ctx))
		out, err := haGC.Next(ctx)
		require.NoError(t, err)
		require.Equal(t, "a-b", string(out.Values[0].Bytes))
		require.Equal(t, "ab", string(out.Values[1].Bytes))
		require.NoError(t, haGC.Close(ctx))

		// jsonGroupResultErr invalid JSON text with blob=true (L670).
		_, err = jsonGroupResultErr("{invalid", true)
		require.Error(t, err)
	}

	// 2. builtins.go (PRINTF error L853-854) & printf.go (L110-111, L151-152, L216, L218-219, L673).
	{
		ev, err := Compile(&ast.FuncCall{
			Name: "PRINTF",
			Args: []ast.Expr{
				&ast.Literal{Kind: ast.LitString, Str: "%10000000000s"},
				&ast.Literal{Kind: ast.LitString, Str: "a"},
			},
		})
		require.NoError(t, err)
		_, err = ev(nil, NewEvalContext(ctx, nil, nil))
		require.Error(t, err)

		_, _, err = sqlitePrintfErr("%.10000000000s", []format.Value{{Kind: format.ValueText, Bytes: []byte("a")}})
		require.Error(t, err)
		out, _, err := sqlitePrintfErr("%0.2f", []format.Value{{Kind: format.ValueFloat, Float: math.Inf(-1)}})
		require.NoError(t, err)
		require.Contains(t, out, "-9")
		out, _, err = sqlitePrintfErr("%+0.2f", []format.Value{{Kind: format.ValueFloat, Float: math.Inf(1)}})
		require.NoError(t, err)
		require.Contains(t, out, "+9")
		out, _, err = sqlitePrintfErr("hi%@world", []format.Value{{Kind: format.ValueInt, Int: 1}})
		require.NoError(t, err)
		require.Equal(t, "hi", out)
	}

	// 3. cte.go: CteScan Plan.Close error (L59), RecursiveCteScan re-Open while anchorOpen (L144-146), canceled ctx in recursive loop (L194-195).
	{
		cte := &CteScan{
			Plan: &stubIter{
				rows:     []*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}},
				closeErr: errors.New("close err"),
			},
		}
		require.Error(t, cte.Open(ctx))
		_ = cte.Close(ctx)

		rec := NewRecursiveCteScan(
			&stubIter{rows: []*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}},
			&stubIter{rows: []*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 2}}}}},
			[]string{"x"},
			true,
			0,
			nil,
		)
		require.NoError(t, rec.Open(ctx))
		// Re-open while anchorOpen == true closes previous anchor (L144-146).
		require.NoError(t, rec.Open(ctx))
		// Next with canceled context enters recursive loop and returns context.Canceled (L194-195).
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		_, err := rec.Next(cctx)
		require.ErrorIs(t, err, context.Canceled)
		require.NoError(t, rec.Close(ctx))
	}

	// 4. hashjoin.go L332-333: cloneBytes advancing across multiple byteBlocks on reuse.
	{
		bigStr := bytes.Repeat([]byte("A"), hashJoinByteBlockSize-10)
		medStr := bytes.Repeat([]byte("B"), 100)
		hj := &HashJoin{
			Left: &stubIter{schema: &Schema{Names: []string{"k"}}, rows: []*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}},
			Right: &stubIter{schema: &Schema{Names: []string{"k", "v"}}, rows: []*Row{
				{Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueText, Bytes: bigStr}}},
				{Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueText, Bytes: medStr}}},
			}},
			LeftKeys:  []int{0},
			RightKeys: []int{0},
		}
		for round := 0; round < 2; round++ {
			require.NoError(t, hj.Open(ctx))
			for {
				r, err := hj.Next(ctx)
				require.NoError(t, err)
				if r == nil {
					break
				}
			}
			require.NoError(t, hj.Close(ctx))
		}
	}

	// 5. json1.go (L896-900, L1474-1475), json_each.go (L62-63, L369-370), jsonb_funcs.go (L260, L305, L376).
	{
		evalCall := func(name string, args ...format.Value) (format.Value, error) {
			exprs := make([]ast.Expr, len(args))
			for i, a := range args {
				switch a.Kind {
				case format.ValueNull:
					exprs[i] = &ast.Literal{Kind: ast.LitNull}
				case format.ValueInt:
					exprs[i] = &ast.Literal{Kind: ast.LitInt, Int: a.Int}
				case format.ValueText:
					exprs[i] = &ast.Literal{Kind: ast.LitString, Str: string(a.Bytes)}
				}
			}
			ev, err := Compile(&ast.FuncCall{Name: name, Args: exprs})
			require.NoError(t, err)
			return ev(nil, NewEvalContext(ctx, nil, nil))
		}
		v, err := evalCall("JSON_SET",
			format.Value{Kind: format.ValueText, Bytes: []byte(`[1,2]`)},
			format.Value{Kind: format.ValueText, Bytes: []byte(`$[#-0]`)},
			format.Value{Kind: format.ValueInt, Int: 3},
		)
		require.NoError(t, err)
		require.Equal(t, `[1,2,3]`, string(v.Bytes))

		v, err = evalCall("JSON_SET",
			format.Value{Kind: format.ValueText, Bytes: []byte(`[1,2]`)},
			format.Value{Kind: format.ValueText, Bytes: []byte(`$[#-0].a`)},
			format.Value{Kind: format.ValueInt, Int: 3},
		)
		require.NoError(t, err)
		require.Equal(t, `[1,2,{"a":3}]`, string(v.Bytes))

		v, err = evalCall("JSON_PATCH",
			format.Value{Kind: format.ValueText, Bytes: []byte(`{"a":1}`)},
			format.Value{Kind: format.ValueText, Bytes: []byte(`{"b":{"c":null,"d":2}}`)},
		)
		require.NoError(t, err)
		require.Equal(t, `{"a":1,"b":{"d":2}}`, string(v.Bytes))

		m := &jsonEachModule{}
		cur, err := m.OpenFunc(ctx, []format.Value{
			{Kind: format.ValueText, Bytes: []byte(`{"a":1}`)},
			{Kind: format.ValueNull},
		})
		require.NoError(t, err)
		row, err := cur.Next(ctx)
		require.NoError(t, err)
		require.Nil(t, row)
		require.NoError(t, cur.Close(ctx))

		require.Equal(t, -1, jsonPathLastComponentStart("$@"))
		require.Equal(t, 3, jsonPathLastComponentStart("$.a[1]"))

		v, err = jsonExtractBlob([]format.Value{{Kind: format.ValueNull}, {Kind: format.ValueText, Bytes: []byte("$")}})
		require.NoError(t, err)
		require.Equal(t, format.ValueNull, v.Kind)
		v, err = jsonTypeBlob([]format.Value{{Kind: format.ValueNull}})
		require.NoError(t, err)
		require.Equal(t, format.ValueNull, v.Kind)
		v, err = jsonPrettyBlob([]format.Value{{Kind: format.ValueNull}})
		require.NoError(t, err)
		require.Equal(t, format.ValueNull, v.Kind)
	}

	// 6. op.go (L354 non-int trailing rowid in IndexLookup, L871 decodeRowFromSort error) & page_free.go (L84-85 InteriorIndex overflow error).
	{
		_, err := decodeRowFromSort([]byte{0xFF})
		require.Error(t, err)

		wp, _ := newExecTestDB(t, false)
		tx, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		tblRoot, tblBuf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafTable, tblBuf, uint32(tblRoot))
		require.NoError(t, err)

		// Index leaf with a non-int trailing value (TEXT instead of rowID) -> L354 continue!
		idxRoot, idxBuf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		idxPB, err := format.NewLeafPage(format.LeafIndex, idxBuf, uint32(idxRoot))
		require.NoError(t, err)
		recBad := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 7}, {Kind: format.ValueText, Bytes: []byte("not-rowid")}})
		require.NoError(t, idxPB.InsertLeafCell(0, format.EncodeIndexLeafCell(uint64(len(recBad)), recBad, 0).Bytes))

		// InteriorIndex cell with overflow=900 -> collectTreePages fails at page_free.go:84-85!
		childLeaf, cb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, cb, uint32(childLeaf))
		require.NoError(t, err)
		intIdx, iib, err := tx.Allocate(ctx)
		require.NoError(t, err)
		clear(iib)
		iib[0] = byte(format.InteriorIndex)
		binary.BigEndian.PutUint16(iib[5:7], 4096)
		binary.BigEndian.PutUint32(iib[8:12], uint32(childLeaf))
		ibt, err := format.DecodeBTreePage(iib, uint32(intIdx), 0)
		require.NoError(t, err)
		ipb := format.LoadPageBuilder(ibt, iib)
		_, ovB := format.IndexInteriorCellSize(5000, 4096, 0)
		require.NoError(t, ipb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(childLeaf), 5000, make([]byte, 5000-int(ovB)), 900).Bytes))
		_, err = collectTreePages(ctx, tx, intIdx)
		require.Error(t, err)

		require.NoError(t, tx.Commit(ctx))

		rtx, err := wp.Begin(ctx, pager.TxRead)
		require.NoError(t, err)
		defer rtx.Rollback()
		il := NewIndexLookup(rtx.AsReader(), idxRoot, tblRoot, []string{"a"}, []Eval{
			func(*Row, *EvalContext) (format.Value, error) {
				return format.Value{Kind: format.ValueInt, Int: 7}, nil
			},
		})
		require.NoError(t, il.Open(ctx))
		row, err := il.Next(ctx)
		require.NoError(t, err)
		require.Nil(t, row)
		require.NoError(t, il.Close(ctx))
	}

	// 7. mutation.go: L611 short record, L188-189/L196-198 WITHOUT ROWID dual unique conflict & corrupt index, L472-473 primaryKeyValues error.
	{
		tbl2 := &analyzer.Table{
			Name: "t",
			Columns: []analyzer.Column{
				{Name: "a", Affinity: analyzer.AffinityInteger},
				{Name: "b", Affinity: analyzer.AffinityText},
			},
		}
		shortRec := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 42}})
		r, err := decodeTableRow(shortRec, tbl2, 1)
		require.NoError(t, err)
		require.Equal(t, format.ValueNull, r.Values[1].Kind)

		wp, _ := newExecTestDB(t, false)
		tx, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		defer tx.Rollback()

		wrRoot, wb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, wb, uint32(wrRoot))
		require.NoError(t, err)
		u1Root, u1b, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, u1b, uint32(u1Root))
		require.NoError(t, err)
		u2Root, u2b, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, u2b, uint32(u2Root))
		require.NoError(t, err)

		wrTbl := &analyzer.Table{
			Name: "wr", RootPage: uint32(wrRoot), WithoutRowID: true,
			Columns: []analyzer.Column{
				{Name: "id", PrimaryKey: true, Affinity: analyzer.AffinityInteger},
				{Name: "u1", Unique: true, Affinity: analyzer.AffinityInteger},
				{Name: "u2", Unique: true, Affinity: analyzer.AffinityInteger},
			},
			Indexes: []*analyzer.Index{
				{Name: "idx_u1", Table: "wr", Columns: []int{1}, Unique: true, RootPage: uint32(u1Root)},
				{Name: "idx_u2", Table: "wr", Columns: []int{2}, Unique: true, RootPage: uint32(u2Root)},
			},
		}
		row1 := []format.Value{
			{Kind: format.ValueInt, Int: 1},
			{Kind: format.ValueInt, Int: 100},
			{Kind: format.ValueInt, Int: 200},
		}
		rec1, err := encodeWithoutRowIDRecord(wrTbl, row1)
		require.NoError(t, err)
		require.NoError(t, (&btree.IndexInserter{Tx: tx, RootPage: wrRoot, PageSize: 4096, KeySpecs: withoutRowIDKeySpecs(wrTbl)}).Insert(ctx, rec1))
		for _, idx := range wrTbl.Indexes {
			keyRec, err := buildIndexKeyRecord(wrTbl, idx, row1, 0, nil)
			require.NoError(t, err)
			require.NoError(t, (&btree.IndexInserter{Tx: tx, RootPage: pager.PageNo(idx.RootPage), PageSize: 4096, Unique: true, UniqueCols: 1, KeySpecs: indexKeySpecs(wrTbl, idx)}).Insert(ctx, keyRec))
		}
		// Conflicting on BOTH u1 and u2 against the SAME existing PK [1] -> dedup loop L196-198!
		row2 := []format.Value{
			{Kind: format.ValueInt, Int: 2},
			{Kind: format.ValueInt, Int: 100},
			{Kind: format.ValueInt, Int: 200},
		}
		res := validateRowConstraintsEx(ctx, tx, wrTbl, row2, string(ConflictReplace), 0, nil, nil)
		require.Error(t, res.Err)
		require.Len(t, res.ConflictingPKs, 1)

		// Corrupt secondary index root -> findUniqueConflictsWithoutRowID fails.
		wrTbl.Indexes[0].RootPage = 900
		resErr := validateRowConstraintsEx(ctx, tx, wrTbl, row2, string(ConflictAbort), 0, nil, nil)
		require.Error(t, resErr.Err)
	}
}

func TestExecReviewWindowCoverage(t *testing.T) {
	ctx := context.Background()
	col0 := &ast.ColumnRef{Column: "a", Resolved: &ast.ResolvedColumn{SlotIndex: 0}}
	col1 := &ast.ColumnRef{Column: "b", Resolved: &ast.ResolvedColumn{SlotIndex: 1}}
	badCompile := &ast.ColumnRef{Column: "unresolved"}
	runtimeErrExpr := &ast.FuncCall{
		Name: "PRINTF",
		Args: []ast.Expr{
			&ast.Literal{Kind: ast.LitString, Str: "%10000000000s"},
			&ast.Literal{Kind: ast.LitString, Str: "x"},
		},
	}

	rows := []*Row{
		{Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueInt, Int: 10}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueInt, Int: 20}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: 2}, {Kind: format.ValueInt, Int: 30}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: 3}, {Kind: format.ValueInt, Int: 40}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: 4}, {Kind: format.ValueInt, Int: 50}}},
	}
	runWin := func(ws *WindowSort) ([]*Row, error) {
		if err := ws.Open(ctx); err != nil {
			_ = ws.Close(ctx)
			return nil, err
		}
		var out []*Row
		for {
			r, err := ws.Next(ctx)
			if err != nil {
				_ = ws.Close(ctx)
				return nil, err
			}
			if r == nil {
				break
			}
			out = append(out, r)
		}
		return out, ws.Close(ctx)
	}
	cloneRows := func(src []*Row) []*Row {
		out := make([]*Row, len(src))
		for i, r := range src {
			out[i] = &Row{Values: append([]format.Value(nil), r.Values...)}
		}
		return out
	}

	// 1. LAG / LEAD edge and error paths (L348, L352, L361, L365-366, L388-389, L397, L401).
	_, err := runWin(NewWindowSort(&stubIter{rows: cloneRows(rows[:2])}, &ast.OverClause{}, []WindowFuncSpec{{Name: "LAG", Args: nil}}, nil))
	require.NoError(t, err)
	for _, args := range [][]ast.Expr{
		{badCompile},
		{col0, badCompile},
		{col0, runtimeErrExpr},
		{runtimeErrExpr, &ast.Literal{Kind: ast.LitInt, Int: 1}},
		{col0, &ast.Literal{Kind: ast.LitInt, Int: 5}, badCompile},
		{col0, &ast.Literal{Kind: ast.LitInt, Int: 5}, runtimeErrExpr},
	} {
		_, err = runWin(NewWindowSort(&stubIter{rows: cloneRows(rows[:2])}, &ast.OverClause{}, []WindowFuncSpec{{Name: "LAG", Args: args}}, nil))
		require.Error(t, err)
	}

	// 2. FIRST_VALUE / LAST_VALUE / NTH_VALUE edges & errors (L412, L416, L423-424, L427, L432, L437-438, L445, L449-453, L459-460, L474-475).
	emptyFrame := &ast.OverClause{
		Frame: &ast.WindowFrame{
			Mode:  ast.FrameRows,
			Start: ast.FrameBound{Kind: ast.BoundNFollowing, N: &ast.Literal{Kind: ast.LitInt, Int: 10}},
			End:   ast.FrameBound{Kind: ast.BoundNFollowing, N: &ast.Literal{Kind: ast.LitInt, Int: 20}},
		},
	}
	_, err = runWin(NewWindowSort(&stubIter{rows: cloneRows(rows[:2])}, &ast.OverClause{}, []WindowFuncSpec{{Name: "FIRST_VALUE", Args: nil}}, nil))
	require.NoError(t, err)
	_, err = runWin(NewWindowSort(&stubIter{rows: cloneRows(rows[:2])}, emptyFrame, []WindowFuncSpec{
		{Name: "FIRST_VALUE", Args: []ast.Expr{col0}},
		{Name: "LAST_VALUE", Args: []ast.Expr{col0}},
	}, nil))
	require.NoError(t, err)
	// NTH_VALUE with NULL 2nd arg returns NULL (L452-453).
	_, err = runWin(NewWindowSort(&stubIter{rows: cloneRows(rows[:2])}, &ast.OverClause{}, []WindowFuncSpec{
		{Name: "NTH_VALUE", Args: []ast.Expr{col0, &ast.Literal{Kind: ast.LitNull}}},
	}, nil))
	require.NoError(t, err)
	for _, spec := range []WindowFuncSpec{
		{Name: "FIRST_VALUE", Args: []ast.Expr{badCompile}},
		{Name: "FIRST_VALUE", Args: []ast.Expr{runtimeErrExpr}},
		{Name: "LAST_VALUE", Args: []ast.Expr{runtimeErrExpr}},
		{Name: "NTH_VALUE", Args: []ast.Expr{col0, badCompile}},
		{Name: "NTH_VALUE", Args: []ast.Expr{col0, runtimeErrExpr}},
		{Name: "NTH_VALUE", Args: []ast.Expr{col0, &ast.Literal{Kind: ast.LitString, Str: "abc"}}},
		{Name: "NTH_VALUE", Args: []ast.Expr{runtimeErrExpr, &ast.Literal{Kind: ast.LitInt, Int: 1}}},
	} {
		_, err = runWin(NewWindowSort(&stubIter{rows: cloneRows(rows[:2])}, &ast.OverClause{}, []WindowFuncSpec{spec}, nil))
		require.Error(t, err)
	}

	// 3. loadErr triggered via invalid ORDER BY expression compilation.
	_, err = runWin(NewWindowSort(
		&stubIter{rows: cloneRows(rows[:2])},
		&ast.OverClause{
			OrderBy: []ast.OrderTerm{{Expr: badCompile}},
		},
		[]WindowFuncSpec{{Name: "SUM", Spec: &ast.FuncCall{Name: "SUM", Args: []ast.Expr{col0}}}},
		nil,
	))
	require.Error(t, err)

	// 4. Negative float bound (L643-644) & RANGE with mixed numeric + TEXT column (L761-762).
	mixedRows := []*Row{
		{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: 2}}},
		{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("zzz")}}},
	}
	_, err = runWin(NewWindowSort(
		&stubIter{rows: cloneRows(mixedRows)},
		&ast.OverClause{
			OrderBy: []ast.OrderTerm{{Expr: col0}},
			Frame: &ast.WindowFrame{
				Mode:  ast.FrameRange,
				Start: ast.FrameBound{Kind: ast.BoundNPreceding, N: &ast.Literal{Kind: ast.LitFloat, Float: -1.5}},
				End:   ast.FrameBound{Kind: ast.BoundNFollowing, N: &ast.Literal{Kind: ast.LitInt, Int: 1}},
			},
		},
		[]WindowFuncSpec{{Name: "COUNT", Spec: &ast.FuncCall{Name: "COUNT", Args: []ast.Expr{col0}}}},
		nil,
	))
	require.NoError(t, err)

	// 5. GROUPS BETWEEN 2 PRECEDING AND 1 PRECEDING and GROUPS BETWEEN 1 FOLLOWING AND 2 FOLLOWING (L668-690).
	for _, fr := range []*ast.WindowFrame{
		{
			Mode:  ast.FrameGroups,
			Start: ast.FrameBound{Kind: ast.BoundNPreceding, N: &ast.Literal{Kind: ast.LitInt, Int: 2}},
			End:   ast.FrameBound{Kind: ast.BoundNPreceding, N: &ast.Literal{Kind: ast.LitInt, Int: 1}},
		},
		{
			Mode:  ast.FrameGroups,
			Start: ast.FrameBound{Kind: ast.BoundNFollowing, N: &ast.Literal{Kind: ast.LitInt, Int: 1}},
			End:   ast.FrameBound{Kind: ast.BoundNFollowing, N: &ast.Literal{Kind: ast.LitInt, Int: 2}},
		},
	} {
		_, err = runWin(NewWindowSort(
			&stubIter{rows: cloneRows(rows)},
			&ast.OverClause{OrderBy: []ast.OrderTerm{{Expr: col0}}, Frame: fr},
			[]WindowFuncSpec{{Name: "SUM", Spec: &ast.FuncCall{Name: "SUM", Args: []ast.Expr{col1}}}},
			nil,
		))
		require.NoError(t, err)
	}

	// 6. Window aggregate compile/runtime/NULL-sep/overflow paths (L836, L846-847, L854-855, L867-868, L872, L909, L922, L934, L958).
	_, err = runWin(NewWindowSort(&stubIter{rows: cloneRows(rows[:2])}, &ast.OverClause{}, []WindowFuncSpec{
		{Name: "GROUP_CONCAT", Spec: &ast.FuncCall{Name: "GROUP_CONCAT", Args: []ast.Expr{col0, &ast.Literal{Kind: ast.LitNull}}}},
	}, nil))
	require.NoError(t, err)

	overflowRows := []*Row{
		{Values: []format.Value{{Kind: format.ValueInt, Int: math.MaxInt64}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: math.MaxInt64}}},
	}
	_, err = runWin(NewWindowSort(&stubIter{rows: overflowRows}, &ast.OverClause{}, []WindowFuncSpec{
		{Name: "SUM", Spec: &ast.FuncCall{Name: "SUM", Args: []ast.Expr{col0}}},
	}, nil))
	require.Error(t, err)

	for _, spec := range []WindowFuncSpec{
		{Name: "SUM", Spec: &ast.FuncCall{Name: "SUM", Args: []ast.Expr{badCompile}}},
		{Name: "GROUP_CONCAT", Spec: &ast.FuncCall{Name: "GROUP_CONCAT", Args: []ast.Expr{col0, badCompile}}},
		{Name: "SUM", Spec: &ast.FuncCall{Name: "SUM", Args: []ast.Expr{col0}, Filter: badCompile}},
		{Name: "GROUP_CONCAT", Spec: &ast.FuncCall{Name: "GROUP_CONCAT", Args: []ast.Expr{col0, runtimeErrExpr}}},
		{Name: "SUM", Spec: &ast.FuncCall{Name: "SUM", Args: []ast.Expr{col0}, Filter: runtimeErrExpr}},
		{Name: "SUM", Spec: &ast.FuncCall{Name: "SUM", Args: []ast.Expr{runtimeErrExpr}}},
		{Name: "JSON_GROUP_OBJECT", Spec: &ast.FuncCall{Name: "JSON_GROUP_OBJECT", Args: []ast.Expr{col0, runtimeErrExpr}}},
	} {
		_, err = runWin(NewWindowSort(&stubIter{rows: cloneRows(rows[:2])}, &ast.OverClause{}, []WindowFuncSpec{spec}, nil))
		require.Error(t, err)
	}
}

func TestExecReviewDMLDDLCoverage(t *testing.T) {
	ctx := context.Background()

	// 1. Helpers: uniqueColsForIndex (L610-611), generatedExprIsDeterministic CollateExpr/RowExpr (L3073-3081).
	require.Equal(t, 2, uniqueColsForIndex(&analyzer.Index{Unique: true, Columns: []int{0}, Keys: []ast.IndexKey{{}, {}}}))
	require.True(t, generatedExprIsDeterministic(&ast.CollateExpr{Expr: &ast.Literal{Kind: ast.LitString, Str: "a"}, Name: "NOCASE"}))
	require.True(t, generatedExprIsDeterministic(&ast.RowExpr{Values: []ast.Expr{&ast.Literal{Kind: ast.LitInt, Int: 1}}}))
	require.False(t, generatedExprIsDeterministic(&ast.RowExpr{Values: []ast.Expr{&ast.FuncCall{Name: "RANDOM"}}}))

	// 2. FK helpers: ForeignKeyCheck lookupParentRow error (L345, L352-353), onParentDelete NULL key (L515), setDefaultInChild OOB col (L798).
	{
		wp, cat := newExecTestDB(t, false)
		tx, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		defer tx.Rollback()

		pRoot, pb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafTable, pb, uint32(pRoot))
		require.NoError(t, err)
		cRoot, cb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		cpb, err := format.NewLeafPage(format.LeafTable, cb, uint32(cRoot))
		require.NoError(t, err)
		cRec := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueInt, Int: 10}})
		require.NoError(t, cpb.InsertLeafCell(0, format.EncodeTableLeafCell(1, uint64(len(cRec)), cRec, 0).Bytes))

		parent := &analyzer.Table{
			Name: "p", RootPage: 900, // corrupt root triggers lookupParentRow error!
			Columns: []analyzer.Column{{Name: "id", PrimaryKey: true}},
		}
		child := &analyzer.Table{
			Name: "c", RootPage: uint32(cRoot),
			Columns: []analyzer.Column{{Name: "id", PrimaryKey: true}, {Name: "pid"}},
			Constraints: []*analyzer.TableConstraint{{
				Kind: analyzer.ConstraintForeignKey, Cols: []string{"pid"},
				FTable: "p", FCols: []string{"id"}, OnDelete: ast.FKCascade,
			}},
		}
		cat.AddTable(parent)
		cat.AddTable(child)

		_, err = ForeignKeyViolations(ctx, tx, cat, "c")
		require.Error(t, err)

		// onParentDelete with NULL parent key skips child scan (L515).
		parent.RootPage = uint32(pRoot)
		require.NoError(t, onParentDelete(ctx, tx, cat, parent, []format.Value{{Kind: format.ValueNull}}, 4096, 0, FKOptions{Enabled: true}))

		// setDefaultInChild with unknown column name skips it (L798).
		require.NoError(t, setDefaultInChild(ctx, tx, child, []string{"nosuch"}, []format.Value{{Kind: format.ValueInt, Int: 10}}, parent, []string{"id"}, cat, 4096, 0, FKOptions{Enabled: true}))
	}

	// 3. Triggers + rowid & WITHOUT ROWID UPDATE/DELETE trigger RAISE(IGNORE)/RAISE(ABORT) + conflicts + ALTER/DROP/CREATE edges.
	{
		wp, cat := newExecTestDB(t, false)
		execTx := func(fn func(tx *pager.Tx) error) error {
			tx, err := wp.Begin(ctx, pager.TxWrite)
			require.NoError(t, err)
			err = fn(tx)
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			return tx.Commit(ctx)
		}
		createTbl := func(sqlText string) {
			require.NoError(t, execTx(func(tx *pager.Tx) error {
				_, err := (&CreateTableExec{
					Tx: tx, Stmt: mustParseStmt(t, sqlText).(*ast.CreateTableStmt),
					Catalog: cat, SchemaRoot: 1, PageSize: 4096,
				}).Run(ctx)
				return err
			}))
		}
		createIdx := func(sqlText string, tblName string, ordinals []int) {
			require.NoError(t, execTx(func(tx *pager.Tx) error {
				st := mustParseStmt(t, sqlText).(*ast.CreateIndexStmt)
				_, err := (&CreateIndexExec{
					Tx: tx, Stmt: st, Table: cat.Lookup(tblName),
					ColOrdinals: ordinals, Keys: st.Keys,
					Catalog: cat, SchemaRoot: 1, PageSize: 4096,
				}).Run(ctx)
				return err
			}))
		}
		createTrig := func(sqlText string) {
			require.NoError(t, execTx(func(tx *pager.Tx) error {
				_, err := (&CreateTriggerExec{
					Tx: tx, Stmt: mustParseStmt(t, sqlText).(*ast.CreateTriggerStmt),
					Catalog: cat, SchemaRoot: 1, PageSize: 4096,
				}).Run(ctx)
				return err
			}))
		}

		createTbl("CREATE TABLE logg(x INT, g INT GENERATED ALWAYS AS (x + 1) VIRTUAL)")
		createTbl("CREATE TABLE t1(id INTEGER PRIMARY KEY, u INT UNIQUE, v INT)")
		createTbl("CREATE TABLE wr(k INT PRIMARY KEY, u INT UNIQUE, v INT) WITHOUT ROWID")
		createIdx("CREATE INDEX wr_v_idx ON wr(v) WHERE v > 0", "wr", []int{2})

		// Seed rows into t1 and wr.
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&InsertExec{
				Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096,
				Cols: []int{0, 1, 2},
				Rows: [][]Eval{
					{constEval(1), constEval(10), constEval(100)},
					{constEval(2), constEval(20), constEval(200)},
				},
			}).Run(ctx)
			return err
		}))
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&InsertExec{
				Tx: tx, Table: cat.Lookup("wr"), Catalog: cat, PageSize: 4096,
				Cols: []int{0, 1, 2},
				Rows: [][]Eval{
					{constEval(1), constEval(10), constEval(100)},
					{constEval(2), constEval(20), constEval(200)},
					{constEval(3), constEval(30), constEval(0)},
				},
			}).Run(ctx)
			return err
		}))

		whereCol0 := func(n int64) Eval {
			return func(r *Row, _ *EvalContext) (format.Value, error) {
				return format.Value{Kind: format.ValueInt, Int: boolToInt(r.Values[0].Int == n)}, nil
			}
		}

		// Trigger INSERT into table with generated column (trigger.go:168) + mismatched count (trigger.go:241).
		createTrig("CREATE TRIGGER tr_gen AFTER INSERT ON t1 BEGIN INSERT INTO logg VALUES (NEW.id); END")
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&InsertExec{
				Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096,
				Cols: []int{0, 1, 2}, Triggers: cat.TriggersFor("t1"),
				Rows: [][]Eval{{constEval(3), constEval(30), constEval(300)}},
			}).Run(ctx)
			return err
		}))
		createTrig("CREATE TRIGGER tr_bad_ins AFTER DELETE ON t1 BEGIN INSERT INTO logg VALUES (1, 2); END")
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&DeleteExec{
				Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096,
				Triggers: cat.TriggersFor("t1"), Where: whereCol0(3),
			}).Run(ctx)
			return err
		}))
		cat.RemoveTrigger("tr_bad_ins")

		// Rowid DELETE BEFORE/AFTER trigger RAISE(ABORT) & RAISE(IGNORE) (dml_ddl.go:1989, 2038, 2078, 2080).
		createTrig("CREATE TRIGGER tr_bd_abort BEFORE DELETE ON t1 WHEN OLD.id = 1 BEGIN SELECT RAISE(ABORT, 'bd'); END")
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&DeleteExec{Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096, Triggers: cat.TriggersFor("t1"), Where: whereCol0(1)}).Run(ctx)
			return err
		}))
		cat.RemoveTrigger("tr_bd_abort")

		createTrig("CREATE TRIGGER tr_ad_ign AFTER DELETE ON t1 WHEN OLD.id = 3 BEGIN SELECT RAISE(IGNORE); END")
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&DeleteExec{Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096, Triggers: cat.TriggersFor("t1"), Where: whereCol0(3)}).Run(ctx)
			return err
		}))
		cat.RemoveTrigger("tr_ad_ign")

		createTrig("CREATE TRIGGER tr_ad_abort AFTER DELETE ON t1 WHEN OLD.id = 2 BEGIN SELECT RAISE(ABORT, 'ad'); END")
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&DeleteExec{Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096, Triggers: cat.TriggersFor("t1"), Where: whereCol0(2)}).Run(ctx)
			return err
		}))
		cat.RemoveTrigger("tr_ad_abort")

		// WITHOUT ROWID DELETE BEFORE/AFTER triggers (dml_ddl.go:2038, 2078, 2080).
		createTrig("CREATE TRIGGER tr_wr_bd BEFORE DELETE ON wr WHEN OLD.k = 3 BEGIN SELECT RAISE(ABORT, 'wrbd'); END")
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&DeleteExec{
				Tx: tx, Table: cat.Lookup("wr"), Catalog: cat, PageSize: 4096,
				Triggers: cat.TriggersFor("wr"), Where: whereCol0(3),
			}).Run(ctx)
			return err
		}))
		cat.RemoveTrigger("tr_wr_bd")
		createTrig("CREATE TRIGGER tr_wr_ad_ign AFTER DELETE ON wr WHEN OLD.k = 3 BEGIN SELECT RAISE(IGNORE); END")
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&DeleteExec{
				Tx: tx, Table: cat.Lookup("wr"), Catalog: cat, PageSize: 4096,
				Triggers: cat.TriggersFor("wr"), Where: whereCol0(3),
			}).Run(ctx)
			return err
		}))
		cat.RemoveTrigger("tr_wr_ad_ign")
		// Re-insert k=3 and trigger AFTER DELETE RAISE(ABORT).
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&InsertExec{
				Tx: tx, Table: cat.Lookup("wr"), Catalog: cat, PageSize: 4096,
				Cols: []int{0, 1, 2}, Rows: [][]Eval{{constEval(3), constEval(30), constEval(0)}},
			}).Run(ctx)
			return err
		}))
		createTrig("CREATE TRIGGER tr_wr_ad_ab AFTER DELETE ON wr WHEN OLD.k = 3 BEGIN SELECT RAISE(ABORT, 'wrad'); END")
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&DeleteExec{
				Tx: tx, Table: cat.Lookup("wr"), Catalog: cat, PageSize: 4096,
				Triggers: cat.TriggersFor("wr"), Where: whereCol0(3),
			}).Run(ctx)
			return err
		}))
		cat.RemoveTrigger("tr_wr_ad_ab")

		// Rowid UPDATE ... FROM (RunJoin): duplicate origRowID (L2418) and non-int PK datatype mismatch (L2442).
		dupJoinRows := []*Row{
			{Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueInt, Int: 10}, {Kind: format.ValueInt, Int: 100}, {Kind: format.ValueInt, Int: 1}}},
			{Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueInt, Int: 10}, {Kind: format.ValueInt, Int: 100}, {Kind: format.ValueInt, Int: 1}}},
		}
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{
				Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096,
				Join: &stubIter{rows: dupJoinRows}, TargetOffset: 0, TargetRowIDSlot: 3,
				Sets: []UpdateSet{{ColIdx: 2, Eval: constEval(101)}},
			}).RunJoin(ctx)
			return err
		}))
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{
				Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096,
				Join: &stubIter{rows: dupJoinRows[:1]}, TargetOffset: 0, TargetRowIDSlot: 3,
				Sets: []UpdateSet{{ColIdx: 0, Eval: func(*Row, *EvalContext) (format.Value, error) {
					return format.Value{Kind: format.ValueText, Bytes: []byte("bad")}, nil
				}}},
			}).RunJoin(ctx)
			return err
		}))

		// Rowid UPDATE: rowid conflict ABORT (L2266), rowid/unique REPLACE failure via FK RESTRICT (L2263, L2276), AFTER UPDATE RAISE(ABORT) (L2368).
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{
				Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096,
				RowIDs: map[int64]struct{}{1: {}}, ConflictAction: string(ConflictAbort),
				Sets: []UpdateSet{{ColIdx: 0, Eval: constEval(2)}},
			}).Run(ctx)
			return err
		}))
		createTbl("CREATE TABLE fk_ref(a INT REFERENCES t1(id) ON DELETE RESTRICT, b INT REFERENCES t1(u) ON DELETE RESTRICT)")
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&InsertExec{
				Tx: tx, Table: cat.Lookup("fk_ref"), Catalog: cat, PageSize: 4096,
				Cols: []int{0, 1}, Rows: [][]Eval{{constEval(2), constEval(20)}},
			}).Run(ctx)
			return err
		}))
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{
				Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096, FK: FKOptions{Enabled: true},
				RowIDs: map[int64]struct{}{1: {}}, ConflictAction: string(ConflictReplace),
				Sets: []UpdateSet{{ColIdx: 0, Eval: constEval(2)}},
			}).Run(ctx)
			return err
		}))
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{
				Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096, FK: FKOptions{Enabled: true},
				RowIDs: map[int64]struct{}{1: {}}, ConflictAction: string(ConflictReplace),
				Sets: []UpdateSet{{ColIdx: 1, Eval: constEval(20)}},
			}).Run(ctx)
			return err
		}))
		createTrig("CREATE TRIGGER tr_au_abort AFTER UPDATE ON t1 BEGIN SELECT RAISE(ABORT, 'au'); END")
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{
				Tx: tx, Table: cat.Lookup("t1"), Catalog: cat, PageSize: 4096,
				Triggers: cat.TriggersFor("t1"), RowIDs: map[int64]struct{}{1: {}},
				Sets: []UpdateSet{{ColIdx: 2, Eval: constEval(102)}},
			}).Run(ctx)
			return err
		}))
		cat.RemoveTrigger("tr_au_abort")

		// WITHOUT ROWID UPDATE: ConflictIgnore on PK (including partial index include/exclude), ConflictReplace on PK & secondary UNIQUE,
		// BEFORE/AFTER triggers RAISE(IGNORE)/RAISE(ABORT), and FK RESTRICT errors.
		wrTbl := cat.Lookup("wr")
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			res, err := (&UpdateExec{
				Tx: tx, Table: wrTbl, Catalog: cat, PageSize: 4096, ConflictAction: string(ConflictIgnore),
				Where: whereCol0(1), Sets: []UpdateSet{{ColIdx: 0, Eval: constEval(2)}},
			}).Run(ctx)
			require.Equal(t, int64(0), res.RowsAffected)
			return err
		}))
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{
				Tx: tx, Table: wrTbl, Catalog: cat, PageSize: 4096, ConflictAction: string(ConflictIgnore),
				Where: whereCol0(3), Sets: []UpdateSet{{ColIdx: 0, Eval: constEval(2)}},
			}).Run(ctx)
			return err
		}))
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			res, err := (&UpdateExec{
				Tx: tx, Table: wrTbl, Catalog: cat, PageSize: 4096, ConflictAction: string(ConflictReplace),
				Where: whereCol0(1), Sets: []UpdateSet{{ColIdx: 0, Eval: constEval(2)}},
			}).Run(ctx)
			require.Equal(t, int64(1), res.RowsAffected)
			return err
		}))
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{
				Tx: tx, Table: wrTbl, Catalog: cat, PageSize: 4096, ConflictAction: string(ConflictReplace),
				Where: whereCol0(3), Sets: []UpdateSet{{ColIdx: 1, Eval: constEval(10)}},
			}).Run(ctx)
			return err
		}))
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&InsertExec{
				Tx: tx, Table: wrTbl, Catalog: cat, PageSize: 4096,
				Cols: []int{0, 1, 2},
				Rows: [][]Eval{{constEval(1), constEval(11), constEval(5)}, {constEval(2), constEval(22), constEval(6)}},
			}).Run(ctx)
			return err
		}))
		createTrig("CREATE TRIGGER tr_wru_bi BEFORE UPDATE ON wr WHEN OLD.k = 1 BEGIN SELECT RAISE(IGNORE); END")
		createTrig("CREATE TRIGGER tr_wru_ba BEFORE UPDATE ON wr WHEN OLD.k = 2 BEGIN SELECT RAISE(ABORT, 'ba'); END")
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{Tx: tx, Table: wrTbl, Catalog: cat, PageSize: 4096, Triggers: cat.TriggersFor("wr"), Where: whereCol0(1), Sets: []UpdateSet{{ColIdx: 2, Eval: constEval(7)}}}).Run(ctx)
			return err
		}))
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{Tx: tx, Table: wrTbl, Catalog: cat, PageSize: 4096, Triggers: cat.TriggersFor("wr"), Where: whereCol0(2), Sets: []UpdateSet{{ColIdx: 2, Eval: constEval(7)}}}).Run(ctx)
			return err
		}))
		cat.RemoveTrigger("tr_wru_bi")
		cat.RemoveTrigger("tr_wru_ba")

		createTrig("CREATE TRIGGER tr_wru_ai AFTER UPDATE ON wr WHEN OLD.k = 1 BEGIN SELECT RAISE(IGNORE); END")
		createTrig("CREATE TRIGGER tr_wru_aa AFTER UPDATE ON wr WHEN OLD.k = 2 BEGIN SELECT RAISE(ABORT, 'aa'); END")
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{Tx: tx, Table: wrTbl, Catalog: cat, PageSize: 4096, Triggers: cat.TriggersFor("wr"), Where: whereCol0(1), Sets: []UpdateSet{{ColIdx: 2, Eval: constEval(8)}}}).Run(ctx)
			return err
		}))
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{Tx: tx, Table: wrTbl, Catalog: cat, PageSize: 4096, Triggers: cat.TriggersFor("wr"), Where: whereCol0(2), Sets: []UpdateSet{{ColIdx: 2, Eval: constEval(8)}}}).Run(ctx)
			return err
		}))
		cat.RemoveTrigger("tr_wru_ai")
		cat.RemoveTrigger("tr_wru_aa")

		createTbl("CREATE TABLE wr_fk(pk INT REFERENCES wr(k) ON DELETE RESTRICT, uk INT REFERENCES wr(u) ON DELETE RESTRICT)")
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&InsertExec{
				Tx: tx, Table: cat.Lookup("wr_fk"), Catalog: cat, PageSize: 4096,
				Cols: []int{0, 1}, Rows: [][]Eval{{constEval(2), constEval(22)}},
			}).Run(ctx)
			return err
		}))
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{
				Tx: tx, Table: wrTbl, Catalog: cat, PageSize: 4096, FK: FKOptions{Enabled: true}, ConflictAction: string(ConflictReplace),
				Where: whereCol0(1), Sets: []UpdateSet{{ColIdx: 0, Eval: constEval(2)}},
			}).Run(ctx)
			return err
		}))
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&UpdateExec{
				Tx: tx, Table: wrTbl, Catalog: cat, PageSize: 4096, FK: FKOptions{Enabled: true}, ConflictAction: string(ConflictReplace),
				Where: whereCol0(1), Sets: []UpdateSet{{ColIdx: 1, Eval: constEval(22)}},
			}).Run(ctx)
			return err
		}))

		// 4. AlterTableExec: STRICT invalid type, STRICT ANY affinity, backfill resolve/compile/runtime errors, expression index DROP COLUMN check, finishRootSwap.
		createTbl("CREATE TABLE st(id INT PRIMARY KEY, a INT) STRICT")
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&InsertExec{
				Tx: tx, Table: cat.Lookup("st"), Catalog: cat, PageSize: 4096,
				Cols: []int{0, 1}, Rows: [][]Eval{{constEval(1), constEval(5)}},
			}).Run(ctx)
			return err
		}))
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&AlterTableExec{
				Tx: tx, Stmt: mustParseStmt(t, "ALTER TABLE st ADD COLUMN bad VARCHAR(10)").(*ast.AlterTableStmt),
				Catalog: cat, SchemaRoot: 1, PageSize: 4096,
			}).Run(ctx)
			return err
		}))
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&AlterTableExec{
				Tx: tx, Stmt: mustParseStmt(t, "ALTER TABLE st ADD COLUMN extra ANY DEFAULT 'hi'").(*ast.AlterTableStmt),
				Catalog: cat, SchemaRoot: 1, PageSize: 4096,
			}).Run(ctx)
			return err
		}))
		require.Equal(t, analyzer.AffinityNone, cat.Lookup("st").Columns[2].Affinity)
		for _, badDef := range []ast.Expr{
			&ast.ColumnRef{Column: "no_such_col"},
			&ast.SubqueryExpr{},
			&ast.FuncCall{Name: "PRINTF", Args: []ast.Expr{&ast.Literal{Kind: ast.LitString, Str: "%10000000000s"}, &ast.Literal{Kind: ast.LitString, Str: "a"}}},
		} {
			require.Error(t, execTx(func(tx *pager.Tx) error {
				stmt := &ast.AlterTableStmt{
					Name:   "st",
					Action: ast.AlterAddColumn,
					NewCol: &ast.ColumnDef{Name: "errcol", Type: "ANY", Default: badDef},
				}
				_, err := (&AlterTableExec{Tx: tx, Stmt: stmt, Catalog: cat, SchemaRoot: 1, PageSize: 4096}).Run(ctx)
				return err
			}))
		}
		createIdx("CREATE INDEX st_expr_idx ON st(a + 1)", "st", nil)
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&AlterTableExec{
				Tx: tx, Stmt: mustParseStmt(t, "ALTER TABLE st DROP COLUMN a").(*ast.AlterTableStmt),
				Catalog: cat, SchemaRoot: 1, PageSize: 4096,
			}).Run(ctx)
			return err
		}))
		require.Error(t, execTx(func(tx *pager.Tx) error {
			p1, err := tx.DirtyPage(ctx, 1)
			require.NoError(t, err)
			binary.BigEndian.PutUint32(p1[32:36], 900)
			binary.BigEndian.PutUint32(p1[36:40], 1)
			return (&AlterTableExec{Tx: tx, SchemaRoot: 1, PageSize: 4096}).finishRootSwap(ctx, pager.PageNo(cat.Lookup("st").RootPage))
		}))

		// WITHOUT ROWID update error paths: insertSecondaryIndexes indexIncludesRow/ii.Insert error, ConflictIgnore/ConflictReplace/normal primary.Insert overflow errors.
		{
			wr2 := cat.Lookup("wr")
			// 1) Normal insertSecondaryIndexes indexIncludesRow error ONLY on newVals (v=9), succeeding on oldVals (v=5) (L2594-2595)!
			condErrWhere := mustParseStmt(t, "SELECT 1 WHERE CASE WHEN v = 9 THEN printf('%10000000000s', 'x') ELSE 1 END").(*ast.SelectStmt).Where
			badPartIdx := &analyzer.Index{Name: "wr_bad_part", Table: "wr", Columns: []int{2}, RootPage: wr2.Indexes[0].RootPage, Where: condErrWhere}
			wr2.Indexes = append(wr2.Indexes, badPartIdx)
			require.Error(t, execTx(func(tx *pager.Tx) error {
				_, err := (&UpdateExec{Tx: tx, Table: wr2, Catalog: cat, PageSize: 4096, Where: whereCol0(1), Sets: []UpdateSet{{ColIdx: 2, Eval: constEval(9)}}}).Run(ctx)
				return err
			}))
			wr2.Indexes = wr2.Indexes[:len(wr2.Indexes)-1]

			// Non-unique primary.Insert error (L2638) & ConflictReplace primary.Insert(newPayload) error (L2633-2634).
			bigValEval := func(*Row, *EvalContext) (format.Value, error) {
				return format.Value{Kind: format.ValueText, Bytes: bytes.Repeat([]byte("Z"), 5000)}, nil
			}
			require.Error(t, execTx(func(tx *pager.Tx) error {
				p1, err := tx.DirtyPage(ctx, 1)
				require.NoError(t, err)
				binary.BigEndian.PutUint32(p1[32:36], 900)
				binary.BigEndian.PutUint32(p1[36:40], 1)
				_, err = (&UpdateExec{Tx: tx, Table: wr2, Catalog: cat, PageSize: 4096, Where: whereCol0(1), Sets: []UpdateSet{{ColIdx: 2, Eval: bigValEval}}}).Run(ctx)
				return err
			}))
			require.Error(t, execTx(func(tx *pager.Tx) error {
				p1, err := tx.DirtyPage(ctx, 1)
				require.NoError(t, err)
				binary.BigEndian.PutUint32(p1[32:36], 900)
				binary.BigEndian.PutUint32(p1[36:40], 1)
				_, err = (&UpdateExec{Tx: tx, Table: wr2, Catalog: cat, PageSize: 4096, ConflictAction: string(ConflictReplace), Where: whereCol0(1), Sets: []UpdateSet{{ColIdx: 0, Eval: constEval(2)}, {ColIdx: 2, Eval: bigValEval}}}).Run(ctx)
				return err
			}))

			// Packed full secondary index -> ii.Insert fails on split with corrupt freelist trunk (L2606-2607, L2625-2626, L2643-2644).
			fullIdxPg, err := func() (pager.PageNo, error) {
				var pg pager.PageNo
				err := execTx(func(tx *pager.Tx) error {
					var buf []byte
					var e error
					pg, buf, e = tx.Allocate(ctx)
					if e != nil {
						return e
					}
					pb, e := format.NewLeafPage(format.LeafIndex, buf, uint32(pg))
					if e != nil {
						return e
					}
					for i := 0; pb.FreeSpace() >= 12; i++ {
						padLen := 80
						if pb.FreeSpace() < padLen+20 {
							padLen = pb.FreeSpace() - 16
						}
						if padLen < 1 {
							padLen = 1
						}
						rec := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: int64(i + 100)}, {Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("a"), padLen)}})
						c := format.EncodeIndexLeafCell(uint64(len(rec)), rec, 0).Bytes
						if pb.FreeSpace() < len(c)+2 {
							break
						}
						if e := pb.InsertLeafCell(i, c); e != nil {
							return e
						}
					}
					for j := 0; pb.FreeSpace() >= 6; j++ {
						rec := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 1}})
						c := format.EncodeIndexLeafCell(uint64(len(rec)), rec, 0).Bytes
						if pb.FreeSpace() < len(c)+2 {
							break
						}
						if e := pb.InsertLeafCell(int(pb.CellCount()), c); e != nil {
							return e
						}
					}
					return nil
				})
				return pg, err
			}()
			require.NoError(t, err)
			wr2.Indexes = append(wr2.Indexes, &analyzer.Index{Name: "wr_full", Table: "wr", Columns: []int{2}, RootPage: uint32(fullIdxPg)})
			require.Error(t, execTx(func(tx *pager.Tx) error {
				p1, err := tx.DirtyPage(ctx, 1)
				require.NoError(t, err)
				binary.BigEndian.PutUint32(p1[32:36], 900)
				binary.BigEndian.PutUint32(p1[36:40], 1)
				_, err = (&UpdateExec{Tx: tx, Table: wr2, Catalog: cat, PageSize: 4096, Where: whereCol0(1), Sets: []UpdateSet{{ColIdx: 2, Eval: constEval(55)}}}).Run(ctx)
				return err
			}))
			require.Error(t, execTx(func(tx *pager.Tx) error {
				p1, err := tx.DirtyPage(ctx, 1)
				require.NoError(t, err)
				binary.BigEndian.PutUint32(p1[32:36], 900)
				binary.BigEndian.PutUint32(p1[36:40], 1)
				_, err = (&UpdateExec{Tx: tx, Table: wr2, Catalog: cat, PageSize: 4096, ConflictAction: string(ConflictIgnore), Where: whereCol0(1), Sets: []UpdateSet{{ColIdx: 0, Eval: constEval(2)}}}).Run(ctx)
				return err
			}))
			wr2.Indexes = wr2.Indexes[:len(wr2.Indexes)-1]

			// ConflictIgnore primary.Insert(oldPayload) error (L2622-2623):
			// Build a 2-level WITHOUT ROWID tree whose interior divider is k=50, left leaf has k=49, and right leaf is packed full (with k=60..).
			// Updating k=50 -> k=60 with ConflictIgnore deletes k=50 (promoting k=49 to divider), fails unique on k=60,
			// then re-inserts k=50 into the FULL right leaf (50 > 49) -> splits -> Allocate hits corrupt freelist trunk!
			var wrDivTbl *analyzer.Table
			require.NoError(t, execTx(func(tx *pager.Tx) error {
				leftL, lb, err := tx.Allocate(ctx)
				require.NoError(t, err)
				lpb, err := format.NewLeafPage(format.LeafIndex, lb, uint32(leftL))
				require.NoError(t, err)
				r49 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 49}, {Kind: format.ValueInt, Int: 1}})
				require.NoError(t, lpb.InsertLeafCell(0, format.EncodeIndexLeafCell(uint64(len(r49)), r49, 0).Bytes))

				rightL, rb, err := tx.Allocate(ctx)
				require.NoError(t, err)
				rpb, err := format.NewLeafPage(format.LeafIndex, rb, uint32(rightL))
				require.NoError(t, err)
				for i := 0; rpb.FreeSpace() >= 14; i++ {
					padLen := 80
					if rpb.FreeSpace() < padLen+22 {
						padLen = rpb.FreeSpace() - 18
					}
					if padLen < 1 {
						padLen = 1
					}
					rec := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: int64(60 + i)}, {Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("r"), padLen)}})
					c := format.EncodeIndexLeafCell(uint64(len(rec)), rec, 0).Bytes
					if rpb.FreeSpace() < len(c)+2 {
						break
					}
					require.NoError(t, rpb.InsertLeafCell(i, c))
				}
				rootPg, rootBuf, err := tx.Allocate(ctx)
				require.NoError(t, err)
				clear(rootBuf)
				rootBuf[0] = byte(format.InteriorIndex)
				binary.BigEndian.PutUint16(rootBuf[5:7], 4096)
				binary.BigEndian.PutUint32(rootBuf[8:12], uint32(rightL))
				rbt, err := format.DecodeBTreePage(rootBuf, uint32(rootPg), 0)
				require.NoError(t, err)
				rtpb := format.LoadPageBuilder(rbt, rootBuf)
				r50 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 50}, {Kind: format.ValueText, Bytes: bytes.Repeat([]byte("m"), 30)}})
				require.NoError(t, rtpb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(leftL), uint64(len(r50)), r50, 0).Bytes))

				wrDivTbl = &analyzer.Table{
					Name: "wr_div", RootPage: uint32(rootPg), WithoutRowID: true,
					Columns: []analyzer.Column{
						{Name: "k", PrimaryKey: true, Affinity: analyzer.AffinityInteger},
						{Name: "v", Affinity: analyzer.AffinityText},
					},
				}
				return nil
			}))
			require.Error(t, execTx(func(tx *pager.Tx) error {
				p1, err := tx.DirtyPage(ctx, 1)
				require.NoError(t, err)
				binary.BigEndian.PutUint32(p1[32:36], 900)
				binary.BigEndian.PutUint32(p1[36:40], 1)
				_, err = (&UpdateExec{
					Tx: tx, Table: wrDivTbl, Catalog: cat, PageSize: 4096,
					ConflictAction: string(ConflictIgnore),
					Where:          whereCol0(50),
					Sets:           []UpdateSet{{ColIdx: 0, Eval: constEval(60)}},
				}).Run(ctx)
				return err
			}))
		}

		// 4. AlterTableExec: finishRootSwap error via actual DROP COLUMN and ADD COLUMN (L4665-4667, L4962-4963)!
		{
			createTbl("CREATE TABLE st_swap(id INT PRIMARY KEY, a INT, b INT)")
			var trunkPg pager.PageNo
			require.NoError(t, execTx(func(tx *pager.Tx) error {
				var trb []byte
				var err error
				trunkPg, trb, err = tx.Allocate(ctx)
				if err != nil {
					return err
				}
				clear(trb)
				binary.BigEndian.PutUint32(trb[0:4], 900)
				binary.BigEndian.PutUint32(trb[4:8], 0)
				return nil
			}))
			require.Error(t, execTx(func(tx *pager.Tx) error {
				p1, err := tx.DirtyPage(ctx, 1)
				require.NoError(t, err)
				binary.BigEndian.PutUint32(p1[32:36], uint32(trunkPg))
				binary.BigEndian.PutUint32(p1[36:40], 2)
				_, err = (&AlterTableExec{
					Tx: tx, Stmt: mustParseStmt(t, "ALTER TABLE st_swap DROP COLUMN b").(*ast.AlterTableStmt),
					Catalog: cat, SchemaRoot: 1, PageSize: 4096,
				}).Run(ctx)
				return err
			}))
			require.Error(t, execTx(func(tx *pager.Tx) error {
				p1, err := tx.DirtyPage(ctx, 1)
				require.NoError(t, err)
				binary.BigEndian.PutUint32(p1[32:36], uint32(trunkPg))
				binary.BigEndian.PutUint32(p1[36:40], 2)
				_, err = (&AlterTableExec{
					Tx: tx, Stmt: mustParseStmt(t, "ALTER TABLE st_swap ADD COLUMN c INT DEFAULT 1").(*ast.AlterTableStmt),
					Catalog: cat, SchemaRoot: 1, PageSize: 4096,
				}).Run(ctx)
				return err
			}))
		}

		// Auto-vacuum finishRootSwap, CreateTableExec refreshLargestRootPage error (L2898-2899), and createAutoIndex schema errors (L3278-3286).
		{
			wpAV, _ := newExecTestDB(t, true)
			txAV, err := wpAV.Begin(ctx, pager.TxWrite)
			require.NoError(t, err)
			dummyPg, dbuf, err := txAV.Allocate(ctx)
			require.NoError(t, err)
			_, err = format.NewLeafPage(format.LeafTable, dbuf, uint32(dummyPg))
			require.NoError(t, err)
			require.Error(t, (&AlterTableExec{Tx: txAV, SchemaRoot: 900, PageSize: 4096}).finishRootSwap(ctx, dummyPg))
			_ = txAV.Rollback()

			// Fresh txAV2: insert a corrupt cell onto page 1 so CreateTableExec inserts cleanly, then refreshLargestRootPage fails on decodeRow (L2898-2899)!
			txAV2, err := wpAV.Begin(ctx, pager.TxWrite)
			require.NoError(t, err)
			p1, err := txAV2.DirtyPage(ctx, 1)
			require.NoError(t, err)
			bt1, err := format.DecodeBTreePage(p1, 1, format.HeaderSize)
			require.NoError(t, err)
			pb1 := format.LoadPageBuilder(bt1, p1)
			badRec := []byte{0xFF}
			require.NoError(t, pb1.InsertLeafCell(0, format.EncodeTableLeafCell(1, uint64(len(badRec)), badRec, 0).Bytes))
			_, err = (&CreateTableExec{
				Tx: txAV2, Stmt: mustParseStmt(t, "CREATE TABLE avt(a INT)").(*ast.CreateTableStmt),
				Catalog: WrapCatalog(analyzer.NewCatalog()), SchemaRoot: 1, PageSize: 4096,
			}).Run(ctx)
			require.Error(t, err)
			_ = txAV2.Rollback()

			// Fresh txAV3 with an unfreed dummyPg2: createAutoIndex schema cursor Next error (L3278-3280) and schemaInserter.Insert error (L3285-3286).
			txAV3, err := wpAV.Begin(ctx, pager.TxWrite)
			require.NoError(t, err)
			dummyPg2, dbuf2, err := txAV3.Allocate(ctx)
			require.NoError(t, err)
			_, err = format.NewLeafPage(format.LeafTable, dbuf2, uint32(dummyPg2))
			require.NoError(t, err)
			tblDummy := &analyzer.Table{Name: "d", RootPage: uint32(dummyPg2), Columns: []analyzer.Column{{Name: "a"}}}
			ceBadIns := &CreateTableExec{Tx: txAV3, Stmt: &ast.CreateTableStmt{Name: "d"}, Catalog: WrapCatalog(analyzer.NewCatalog()), SchemaRoot: 900, PageSize: 4096}
			require.Error(t, ceBadIns.createAutoIndex(ctx, tblDummy, autoIndexSpec{columns: []int{0}}, "sqlite_autoindex_d_1"))

			sLeaf, slb, err := txAV3.Allocate(ctx)
			require.NoError(t, err)
			slpb, err := format.NewLeafPage(format.LeafTable, slb, uint32(sLeaf))
			require.NoError(t, err)
			require.NoError(t, slpb.InsertLeafCell(0, format.EncodeTableLeafCell(1, 2, []byte{1, 0}, 0).Bytes))
			sInt, sib, err := txAV3.Allocate(ctx)
			require.NoError(t, err)
			clear(sib)
			sib[0] = byte(format.InteriorTable)
			binary.BigEndian.PutUint16(sib[5:7], 4096)
			binary.BigEndian.PutUint32(sib[8:12], 900) // invalid RightMost!
			sibt, err := format.DecodeBTreePage(sib, uint32(sInt), 0)
			require.NoError(t, err)
			sipb := format.LoadPageBuilder(sibt, sib)
			require.NoError(t, sipb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(sLeaf), 1).Bytes))
			ceBadNext := &CreateTableExec{Tx: txAV3, Stmt: &ast.CreateTableStmt{Name: "d"}, Catalog: WrapCatalog(analyzer.NewCatalog()), SchemaRoot: sInt, PageSize: 4096}
			require.Error(t, ceBadNext.createAutoIndex(ctx, tblDummy, autoIndexSpec{columns: []int{0}}, "sqlite_autoindex_d_1"))
			_ = txAV3.Rollback()
		}

		// 5. DropTableExec & AlterTableExec(RENAME): shadow table trigger cleanup & sqlite_sequence Deleter.Delete errors (L3421-3423, L4379-4381).
		createTbl("CREATE TABLE vt_main(id INT)")
		createTbl("CREATE TABLE vt_shadow(id INT)")
		createTrig("CREATE TRIGGER tr_main AFTER INSERT ON vt_main BEGIN SELECT 1; END")
		createTrig("CREATE TRIGGER tr_sh AFTER INSERT ON vt_shadow BEGIN SELECT 1; END")
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&DropTableExec{
				Tx: tx, Stmt: mustParseStmt(t, "DROP TABLE vt_main").(*ast.DropTableStmt),
				Catalog: cat, SchemaRoot: 1, PageSize: 4096, ShadowTables: []string{"vt_shadow"},
			}).Run(ctx)
			return err
		}))
		require.Empty(t, cat.TriggersFor("vt_shadow"))

		createTbl("CREATE TABLE seq_t(id INTEGER PRIMARY KEY AUTOINCREMENT, v INT)")
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, err := (&InsertExec{
				Tx: tx, Table: cat.Lookup("seq_t"), Catalog: cat, PageSize: 4096,
				Cols: []int{1}, Rows: [][]Eval{{constEval(1)}},
			}).Run(ctx)
			return err
		}))
		seqTbl := cat.Lookup("sqlite_sequence")
		require.NotNil(t, seqTbl)
		savedSeqRoot := seqTbl.RootPage
		seqTbl.RootPage = 900
		require.Error(t, execTx(func(tx *pager.Tx) error {
			_, err := (&DropTableExec{
				Tx: tx, Stmt: mustParseStmt(t, "DROP TABLE seq_t").(*ast.DropTableStmt),
				Catalog: cat, SchemaRoot: 1, PageSize: 4096,
			}).Run(ctx)
			return err
		}))
		seqTbl.RootPage = savedSeqRoot

		// Replace seq_t's row in sqlite_sequence with an overflow record (extra trailing blob) so Deleter.Delete calls tx.Free(ovPg) -> fails on corrupt freelist trunk!
		require.NoError(t, execTx(func(tx *pager.Tx) error {
			_, rowID, err := readSequence(ctx, tx, seqTbl, "seq_t")
			require.NoError(t, err)
			require.NoError(t, (&btree.Deleter{Tx: tx, RootPage: pager.PageNo(seqTbl.RootPage), PageSize: 4096}).Delete(ctx, rowID))
			ovPayload := encodeRecord([]format.Value{
				{Kind: format.ValueText, Bytes: []byte("seq_t")},
				{Kind: format.ValueInt, Int: 1},
				{Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("Q"), 5000)},
			})
			return (&btree.SplittingInserter{Tx: tx, RootPage: pager.PageNo(seqTbl.RootPage), PageSize: 4096}).Insert(ctx, rowID, ovPayload)
		}))
		// DropTableExec sqlite_sequence Deleter.Delete error (L3421-3423).
		require.Error(t, execTx(func(tx *pager.Tx) error {
			p1, err := tx.DirtyPage(ctx, 1)
			require.NoError(t, err)
			binary.BigEndian.PutUint32(p1[32:36], 900)
			binary.BigEndian.PutUint32(p1[36:40], 1)
			_, err = (&DropTableExec{
				Tx: tx, Stmt: mustParseStmt(t, "DROP TABLE seq_t").(*ast.DropTableStmt),
				Catalog: cat, SchemaRoot: 1, PageSize: 4096,
			}).Run(ctx)
			return err
		}))
		// AlterTableExec RENAME TABLE sqlite_sequence Deleter.Delete error (L4379-4381).
		require.Error(t, execTx(func(tx *pager.Tx) error {
			p1, err := tx.DirtyPage(ctx, 1)
			require.NoError(t, err)
			binary.BigEndian.PutUint32(p1[32:36], 900)
			binary.BigEndian.PutUint32(p1[36:40], 1)
			_, err = (&AlterTableExec{
				Tx: tx, Stmt: mustParseStmt(t, "ALTER TABLE seq_t RENAME TO seq_t2").(*ast.AlterTableStmt),
				Catalog: cat, SchemaRoot: 1, PageSize: 4096,
			}).Run(ctx)
			return err
		}))
	}

	// 6. FixRootPageMoves: happy path + bad schemaRoot + corrupt cell + unmatched move + Deleter.Delete error + Insert error + Commit error.
	{
		wp, _ := newExecTestDB(t, true)
		require.Error(t, FixRootPageMoves(ctx, wp, 900, 4096, 0, map[uint32]uint32{2: 3}))
		require.Error(t, FixRootPageMoves(ctx, wp, 1, 4096, 0, map[uint32]uint32{77: 88}))

		// Insert valid schema row for root 5 and run happy path (5 -> 6).
		tx, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		row5 := encodeRecord([]format.Value{
			{Kind: format.ValueText, Bytes: []byte("table")},
			{Kind: format.ValueText, Bytes: []byte("t5")},
			{Kind: format.ValueText, Bytes: []byte("t5")},
			{Kind: format.ValueInt, Int: 5},
			{Kind: format.ValueText, Bytes: []byte("CREATE TABLE t5(a)")},
		})
		require.NoError(t, (&btree.SplittingInserter{Tx: tx, RootPage: 1, PageSize: 4096}).Insert(ctx, 1, row5))
		require.NoError(t, tx.Commit(ctx))
		require.NoError(t, FixRootPageMoves(ctx, wp, 1, 4096, 0, map[uint32]uint32{5: 6}))

		// Overflow schema row + corrupt freelist trunk -> Deleter.Delete error (L5290-5291).
		tx2, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		rowOv := encodeRecord([]format.Value{
			{Kind: format.ValueText, Bytes: []byte("table")},
			{Kind: format.ValueText, Bytes: []byte("t7")},
			{Kind: format.ValueText, Bytes: []byte("t7")},
			{Kind: format.ValueInt, Int: 7},
			{Kind: format.ValueText, Bytes: bytes.Repeat([]byte("A"), 5000)},
		})
		require.NoError(t, (&btree.SplittingInserter{Tx: tx2, RootPage: 1, PageSize: 4096}).Insert(ctx, 2, rowOv))
		p1, err := tx2.DirtyPage(ctx, 1)
		require.NoError(t, err)
		binary.BigEndian.PutUint32(p1[32:36], 900)
		binary.BigEndian.PutUint32(p1[36:40], 1)
		require.NoError(t, tx2.Commit(ctx))
		require.Error(t, FixRootPageMoves(ctx, wp, 1, 4096, 0, map[uint32]uint32{7: 8}))

		// Pack page 1 full (no overflow on row 1) + corrupt freelist trunk -> Delete succeeds, Insert grows root -> Allocate fails (L5293-5294)!
		wpFull, _ := newExecTestDB(t, false)
		txF, err := wpFull.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		p1F, err := txF.DirtyPage(ctx, 1)
		require.NoError(t, err)
		btF, err := format.DecodeBTreePage(p1F, 1, format.HeaderSize)
		require.NoError(t, err)
		pbF := format.LoadPageBuilder(btF, p1F)
		rowSmall := encodeRecord([]format.Value{
			{Kind: format.ValueText, Bytes: []byte("table")},
			{Kind: format.ValueText, Bytes: []byte("t1")},
			{Kind: format.ValueText, Bytes: []byte("t1")},
			{Kind: format.ValueInt, Int: 1},
			{Kind: format.ValueText, Bytes: []byte("x")},
		})
		require.NoError(t, pbF.InsertLeafCell(0, format.EncodeTableLeafCell(1, uint64(len(rowSmall)), rowSmall, 0).Bytes))
		for id := int64(2); pbF.FreeSpace() > 50; id++ {
			padLen := 200
			if pbF.FreeSpace() < padLen+30 {
				padLen = pbF.FreeSpace() - 28
			}
			if padLen < 1 {
				break
			}
			padRec := encodeRecord([]format.Value{
				{Kind: format.ValueText, Bytes: []byte("table")},
				{Kind: format.ValueText, Bytes: []byte("p")},
				{Kind: format.ValueText, Bytes: []byte("p")},
				{Kind: format.ValueInt, Int: id + 10},
				{Kind: format.ValueText, Bytes: bytes.Repeat([]byte("p"), padLen)},
			})
			c := format.EncodeTableLeafCell(id, uint64(len(padRec)), padRec, 0).Bytes
			if pbF.FreeSpace() < len(c)+2 {
				break
			}
			require.NoError(t, pbF.InsertLeafCell(int(pbF.CellCount()), c))
		}
		// Fill remaining gap so expanding row1's rootpage from 1 (1 byte) to 1<<30 (4 bytes) forces a split!
		for id := int64(1000); pbF.FreeSpace() >= 6; id++ {
			c := format.EncodeTableLeafCell(id, 1, []byte{1}, 0).Bytes
			if pbF.FreeSpace() < len(c)+2 {
				break
			}
			require.NoError(t, pbF.InsertLeafCell(int(pbF.CellCount()), c))
		}
		binary.BigEndian.PutUint32(p1F[32:36], 900)
		binary.BigEndian.PutUint32(p1F[36:40], 1)
		require.NoError(t, txF.Commit(ctx))
		require.Error(t, FixRootPageMoves(ctx, wpFull, 1, 4096, 0, map[uint32]uint32{1: 1 << 30}))

		// Corrupt cell on page 1 -> decodeRow error.
		wpBad, _ := newExecTestDB(t, true)
		txB, err := wpBad.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		p1B, err := txB.DirtyPage(ctx, 1)
		require.NoError(t, err)
		btB, err := format.DecodeBTreePage(p1B, 1, format.HeaderSize)
		require.NoError(t, err)
		pbB := format.LoadPageBuilder(btB, p1B)
		badRec := []byte{0xFF}
		require.NoError(t, pbB.InsertLeafCell(0, format.EncodeTableLeafCell(1, uint64(len(badRec)), badRec, 0).Bytes))
		require.NoError(t, txB.Commit(ctx))
		require.Error(t, FixRootPageMoves(ctx, wpBad, 1, 4096, 0, map[uint32]uint32{5: 6}))

		// FixRootPageMoves Commit write error (L5298).
		fwMem := membuf.NewRW(4096)
		rawFW := make([]byte, 4096)
		_, err = format.NewLeafPage(format.LeafTable, rawFW, 1)
		require.NoError(t, err)
		binary.BigEndian.PutUint32(rawFW[28:32], 1)
		_, err = fwMem.WriteAt(ctx, rawFW, 0)
		require.NoError(t, err)
		fw := &failWriteExecFile{File: fwMem}
		wpFW, err := pager.NewWithWAL(fw, 4096, 0, pager.WriteOpts{DirectWrite: true})
		require.NoError(t, err)
		defer wpFW.Close(ctx)
		txFW, err := wpFW.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		require.NoError(t, (&btree.SplittingInserter{Tx: txFW, RootPage: 1, PageSize: 4096}).Insert(ctx, 1, row5))
		require.NoError(t, txFW.Commit(ctx))
		fw.failWrite = true
		require.Error(t, FixRootPageMoves(ctx, wpFW, 1, 4096, 0, map[uint32]uint32{5: 6}))
	}
}

func TestExecReviewCov_UniqueConflictResetIndexAndWindowEdges(t *testing.T) {
	ctx := context.Background()

	// 1. findUniqueConflictsWithoutRowID: PK conflict (RootPage=0, PrimaryKey=true) and missing PK error.
	wp, cat := newExecTestDB(t, false)
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	wrRoot, wrBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, wrBuf, uint32(wrRoot))
	require.NoError(t, err)
	tblWR := &analyzer.Table{
		Name:         "wr",
		RootPage:     uint32(wrRoot),
		WithoutRowID: true,
		Columns: []analyzer.Column{
			{Name: "id", Affinity: analyzer.AffinityInteger, PrimaryKey: true},
			{Name: "v", Affinity: analyzer.AffinityText},
		},
	}
	cat.AddTable(tblWR)
	rec1, err := encodeWithoutRowIDRecord(tblWR, []format.Value{
		{Kind: format.ValueInt, Int: 10},
		{Kind: format.ValueText, Bytes: []byte("hello")},
	})
	require.NoError(t, err)
	require.NoError(t, (&btree.IndexInserter{
		Tx: tx, RootPage: wrRoot, PageSize: 4096,
		Unique: true, UniqueCols: 1, KeySpecs: withoutRowIDKeySpecs(tblWR),
	}).Insert(ctx, rec1))
	pkIdx := &analyzer.Index{Table: "wr", PrimaryKey: true, Unique: true, Columns: []int{0}}
	conflicts, err := findUniqueConflictsWithoutRowID(ctx, tx, tblWR, pkIdx, []format.Value{{Kind: format.ValueInt, Int: 10}}, nil)
	require.NoError(t, err)
	require.Len(t, conflicts, 1)
	require.Equal(t, int64(10), conflicts[0][0].Int)

	// Missing PK column on WITHOUT ROWID table returns error.
	badWR := &analyzer.Table{Name: "bad_wr", RootPage: uint32(wrRoot), WithoutRowID: true}
	_, err = findUniqueConflictsWithoutRowID(ctx, tx, badWR, pkIdx, []format.Value{{Kind: format.ValueInt, Int: 10}}, nil)
	require.Error(t, err)

	// 2. ResetIndexTree error paths: missing root (collectTreePages error), read-only tx Free error (multi-page),
	//    and read-only tx DirtyPage error (single-page).
	require.Error(t, ResetIndexTree(ctx, tx, 999))

	// Build a multi-page index so collectTreePages finds non-root pages, commit, then call ResetIndexTree with TxRead.
	idxRoot, idxBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, idxBuf, uint32(idxRoot))
	require.NoError(t, err)
	idxIns := &btree.IndexInserter{Tx: tx, RootPage: idxRoot, PageSize: 4096}
	pad := bytes.Repeat([]byte("a"), 200)
	for i := int64(1); i <= 40; i++ {
		require.NoError(t, idxIns.Insert(ctx, encodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: i},
			{Kind: format.ValueBlob, Bytes: pad},
		})))
	}
	onePgRoot, onePgBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, onePgBuf, uint32(onePgRoot))
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	roTx, err := wp.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	defer roTx.Rollback()
	require.Error(t, ResetIndexTree(ctx, roTx, idxRoot))   // fails at tx.Free
	require.Error(t, ResetIndexTree(ctx, roTx, onePgRoot)) // fails at tx.DirtyPage

	// 3. WindowSort COUNT() with 0 args & Star=false (window.go:197) and partitionBounds out-of-range fallback (L1018).
	ws := &WindowSort{
		Child: &stubIter{
			schema: &Schema{Names: []string{"x"}},
			rows: []*Row{
				{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}},
				{Values: []format.Value{{Kind: format.ValueInt, Int: 2}}},
			},
		},
		Over: &ast.OverClause{},
		funcSpecs: []WindowFuncSpec{
			{Name: "COUNT", Spec: &ast.FuncCall{Name: "COUNT"}},
		},
	}
	require.NoError(t, ws.Open(ctx))
	r1, err := ws.Next(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), r1.Values[1].Int)
	s, e := ws.partitionBounds(-1)
	require.Equal(t, 0, s)
	require.Equal(t, 1, e)
	require.NoError(t, ws.Close(ctx))

	// 4. ddl_alter.go (L610 DROP missing col, L970-971 STRICT ADD COLUMN backfill error, L1133-1134 visitRowsRowid decode error)
	//    and fk.go (L296-297 missing FK col, L309 missing parent table in ForeignKeyViolations).
	wpA, catA := newExecTestDB(t, false)
	txA, err := wpA.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	defer txA.Rollback()
	_, err = (&CreateTableExec{
		Tx: txA, Catalog: catA, SchemaRoot: 1, PageSize: 4096,
		Stmt: mustParseStmt(t, "CREATE TABLE st(id INT PRIMARY KEY, v TEXT) STRICT").(*ast.CreateTableStmt),
	}).Run(ctx)
	require.NoError(t, err)
	stTbl := catA.Lookup("st")
	require.NoError(t, (&btree.SplittingInserter{Tx: txA, RootPage: pager.PageNo(stTbl.RootPage), PageSize: 4096}).Insert(ctx, 1, encodeRecord([]format.Value{
		{Kind: format.ValueInt, Int: 1},
		{Kind: format.ValueText, Bytes: []byte("ok")},
	})))

	// DROP COLUMN missing column (ddl_alter.go:610).
	_, err = (&AlterTableExec{
		Tx: txA, Catalog: catA, SchemaRoot: 1, PageSize: 4096,
		Stmt: mustParseStmt(t, "ALTER TABLE st DROP COLUMN nosuch").(*ast.AlterTableStmt),
	}).Run(ctx)
	require.Error(t, err)

	// STRICT ADD COLUMN with non-integer DEFAULT fails validateStrictTable during backfill (ddl_alter.go:970-971).
	_, err = (&AlterTableExec{
		Tx: txA, Catalog: catA, SchemaRoot: 1, PageSize: 4096,
		Stmt: mustParseStmt(t, "ALTER TABLE st ADD COLUMN badnum INT DEFAULT 'not-an-int'").(*ast.AlterTableStmt),
	}).Run(ctx)
	require.Error(t, err)

	// visitRowsRowid corrupt record triggers decodeTableRow error (ddl_alter.go:1133-1134).
	badRowPg, badRowBuf, err := txA.Allocate(ctx)
	require.NoError(t, err)
	brPB, err := format.NewLeafPage(format.LeafTable, badRowBuf, uint32(badRowPg))
	require.NoError(t, err)
	require.NoError(t, brPB.InsertLeafCell(0, format.EncodeTableLeafCell(1, 2, []byte{0xFF, 0xFF}, 0).Bytes))
	require.Error(t, (&AlterTableExec{Tx: txA}).visitRowsRowid(ctx, &analyzer.Table{Name: "bad_row", RootPage: uint32(badRowPg), Columns: stTbl.Columns}, func(int64, []format.Value) error { return nil }))

	// ForeignKeyViolations: missing FK column (fk.go:296-297) and missing parent table (fk.go:309).
	stTbl.Constraints = []*analyzer.TableConstraint{
		{Kind: analyzer.ConstraintForeignKey, Cols: []string{"nosuch_fk_col"}, FTable: "missing_parent"},
		{Kind: analyzer.ConstraintForeignKey, Cols: []string{"id"}, FTable: "missing_parent"},
	}
	viols, err := ForeignKeyViolations(ctx, txA, catA, "st")
	require.NoError(t, err)
	require.Empty(t, viols)
}

type failWriteExecFile struct {
	*membuf.File
	failWrite bool
}

func (f *failWriteExecFile) WriteAt(ctx context.Context, p []byte, off int64) (int, error) {
	if f.failWrite {
		return 0, errors.New("injected write error")
	}
	return f.File.WriteAt(ctx, p, off)
}

func constEval(n int64) Eval {
	return func(*Row, *EvalContext) (format.Value, error) {
		return format.Value{Kind: format.ValueInt, Int: n}, nil
	}
}
