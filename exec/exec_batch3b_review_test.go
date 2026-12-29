package exec

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	valuecmp "github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/parser"
	"github.com/eslizn/cbs/vfs/membuf"
)

func openReviewExecDB(t *testing.T) (*pager.WriteablePager, *analyzer.Catalog) {
	t.Helper()
	ctx := context.Background()
	f := membuf.NewRW(format.DefaultPageSize)
	hdr := &format.DBHeader{
		PageSize: format.DefaultPageSize, WriteVersion: format.FileFormatWAL, ReadVersion: format.FileFormatWAL,
		SchemaFormat: 4, TextEncoding: format.UTF8,
	}
	page := make([]byte, format.DefaultPageSize)
	require.NoError(t, hdr.Encode(page[:format.HeaderSize]))
	page[format.HeaderSize] = byte(format.LeafTable)
	page[format.HeaderSize+5] = byte(format.DefaultPageSize >> 8)
	page[format.HeaderSize+6] = byte(format.DefaultPageSize & 0xff)
	_, err := f.WriteAt(ctx, page, 0)
	require.NoError(t, err)
	wp, err := pager.NewWithWAL(f, format.DefaultPageSize, 0, pager.WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = wp.Close(context.Background())
		_ = f.Close()
	})
	return wp, analyzer.NewCatalog()
}

func runReviewDDL(t *testing.T, wp *pager.WriteablePager, cat *analyzer.Catalog, sql string) {
	t.Helper()
	ctx := context.Background()
	st := mustParseStmt(t, sql)
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	switch s := st.(type) {
	case *ast.CreateTableStmt:
		_, err = (&CreateTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: s}).Run(ctx)
	case *ast.CreateIndexStmt:
		_, err = (&CreateIndexExec{Tx: tx, Table: cat.Lookup(s.Table), Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: s}).Run(ctx)
	case *ast.DropTableStmt:
		_, err = (&DropTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: s}).Run(ctx)
	case *ast.AlterTableStmt:
		_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: s}).Run(ctx)
	default:
		t.Fatalf("unsupported DDL: %T", st)
	}
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("DDL %q failed: %v", sql, err)
	}
	require.NoError(t, tx.Commit(ctx))
}

func runReviewInsert(t *testing.T, wp *pager.WriteablePager, cat *analyzer.Catalog, tblName string, vals ...format.Value) (ExecResult, error) {
	t.Helper()
	ctx := context.Background()
	tbl := cat.Lookup(tblName)
	require.NotNil(t, tbl)
	var cols []int
	var evals []Eval
	for i, v := range vals {
		vv := v
		cols = append(cols, i)
		evals = append(evals, func(*Row, *EvalContext) (format.Value, error) { return vv, nil })
	}
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	res, err := (&InsertExec{
		Tx: tx, Table: tbl, Catalog: WrapCatalog(cat), Cols: cols, Rows: [][]Eval{evals}, PageSize: 4096,
	}).Run(ctx)
	if err != nil {
		_ = tx.Rollback()
		return res, err
	}
	require.NoError(t, tx.Commit(ctx))
	return res, nil
}

func TestBatch3bExec_ExprJSONPrintCastBuiltins(t *testing.T) {
	// AltSlots fallback (FULL OUTER JOIN USING / NATURAL).
	ev, err := Compile(&ast.ColumnRef{
		Column:   "k",
		Resolved: &ast.ResolvedColumn{SlotIndex: 0, AltSlots: []int{1, 2}},
	})
	require.NoError(t, err)
	v, err := ev(nil, nil)
	require.NoError(t, err)
	require.Equal(t, format.ValueNull, v.Kind)
	v, err = ev(&Row{Values: []format.Value{{Kind: format.ValueNull}, {Kind: format.ValueInt, Int: 7}}}, nil)
	require.NoError(t, err)
	require.Equal(t, int64(7), v.Int)

	// expressionSemantics for CAST and NULLIF.
	aff, coll := expressionSemantics(&ast.FuncCall{Name: "CAST", Args: []ast.Expr{&ast.Literal{Kind: ast.LitInt, Int: 1}, &ast.Literal{Kind: ast.LitString, Str: "INTEGER"}}})
	require.Equal(t, valuecmp.AffinityInteger, aff)
	require.Empty(t, coll)
	aff, coll = expressionSemantics(&ast.FuncCall{Name: "NULLIF", Args: []ast.Expr{&ast.CollateExpr{Expr: &ast.Literal{Kind: ast.LitString, Str: "a"}, Name: "NOCASE"}, &ast.Literal{Kind: ast.LitString, Str: "b"}}})
	require.Equal(t, valuecmp.AffinityNone, aff)
	require.Equal(t, "NOCASE", coll)
	lcAff, lcColl := comparisonSemantics(
		&ast.CollateExpr{Expr: &ast.Literal{Kind: ast.LitString, Str: "a"}, Name: "NOCASE"},
		&ast.Literal{Kind: ast.LitString, Str: "b"},
	)
	require.Equal(t, valuecmp.AffinityNone, lcAff)
	require.Equal(t, valuecmp.Collation("NOCASE"), lcColl)

	// CompileInSubqueryEval wrapper.
	inEv := CompileInSubqueryEval(&ast.Literal{Kind: ast.LitInt, Int: 1}, NewValuesScan([]*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}, []string{"x"}), false)
	v, err = inEv(nil, &EvalContext{Context: context.Background()})
	require.NoError(t, err)
	require.Equal(t, int64(1), v.Int)

	// -> and ->> operators with JSONB, NULL, int, negative int, float, digit string, malformed JSON/path, erroring child.
	evalArrow := func(op string, left, right ast.Expr) (format.Value, error) {
		e, err := Compile(&ast.BinaryOp{Op: op, Left: left, Right: right})
		if err != nil {
			return format.Value{}, err
		}
		return e(nil, nil)
	}
	v, err = evalArrow("->", &ast.Literal{Kind: ast.LitString, Str: "[10,20]"}, &ast.Literal{Kind: ast.LitNull})
	require.NoError(t, err)
	require.Equal(t, format.ValueNull, v.Kind)
	v, err = evalArrow("->", &ast.Literal{Kind: ast.LitString, Str: "[10,20]"}, &ast.Literal{Kind: ast.LitInt, Int: 1})
	require.NoError(t, err)
	require.Equal(t, "20", string(v.Bytes))
	v, err = evalArrow("->", &ast.Literal{Kind: ast.LitString, Str: "[10,20]"}, &ast.Literal{Kind: ast.LitInt, Int: -1})
	require.NoError(t, err)
	require.Equal(t, format.ValueNull, v.Kind)
	v, err = evalArrow("->", &ast.Literal{Kind: ast.LitString, Str: "[10,20]"}, &ast.Literal{Kind: ast.LitFloat, Float: 1.5})
	require.NoError(t, err)
	require.Equal(t, format.ValueNull, v.Kind)
	v, err = evalArrow("->", &ast.Literal{Kind: ast.LitString, Str: "[10,20]"}, &ast.Literal{Kind: ast.LitString, Str: "0"})
	require.NoError(t, err)
	require.Equal(t, "10", string(v.Bytes))
	_, err = evalArrow("->", &ast.Literal{Kind: ast.LitString, Str: "[10,20]"}, &ast.Literal{Kind: ast.LitString, Str: "$["})
	require.Error(t, err)
	_, err = evalArrow("->", &ast.Literal{Kind: ast.LitString, Str: "[10,20]"}, &ast.Literal{Kind: ast.LitString, Str: "$a"})
	require.Error(t, err)
	_, err = evalArrow("->", &ast.Literal{Kind: ast.LitString, Str: "{bad"}, &ast.Literal{Kind: ast.LitString, Str: "a"})
	require.Error(t, err)
	_, err = evalArrow("->", &ast.BinaryOp{Op: "->", Left: &ast.Literal{Kind: ast.LitString, Str: "{bad"}, Right: &ast.Literal{Kind: ast.LitString, Str: "a"}}, &ast.Literal{Kind: ast.LitString, Str: "b"})
	require.Error(t, err)
	require.False(t, isAllASCIIDigits(""))
	require.True(t, isAllASCIIDigits("123"))
	require.False(t, isAllASCIIDigits("12a"))

	// REPLACE empty pattern on BLOB -> TEXT.
	rep := LookupScalar("replace")
	v, err = rep.Fn([]format.Value{
		{Kind: format.ValueBlob, Bytes: []byte("abc")},
		{Kind: format.ValueText, Bytes: nil},
		{Kind: format.ValueText, Bytes: []byte("x")},
	})
	require.NoError(t, err)
	require.Equal(t, format.ValueText, v.Kind)
	require.Equal(t, "abc", string(v.Bytes))

	// JSON1 & JSONB edges.
	_, err = jsonParsePath("$[-1]")
	require.Error(t, err)
	jSet := LookupScalar("json_set")
	v, err = jSet.Fn([]format.Value{
		{Kind: format.ValueText, Bytes: []byte(`[]`)},
		{Kind: format.ValueText, Bytes: []byte(`$[#][0]`)},
		{Kind: format.ValueInt, Int: 1},
	})
	require.NoError(t, err)
	require.Equal(t, `[[1]]`, string(v.Bytes))
	v, err = jSet.Fn([]format.Value{
		{Kind: format.ValueText, Bytes: []byte(`[]`)},
		{Kind: format.ValueText, Bytes: []byte(`$[#][1]`)},
		{Kind: format.ValueInt, Int: 1},
	})
	require.NoError(t, err)
	require.Equal(t, `[]`, string(v.Bytes))
	jIns := LookupScalar("json_insert")
	v, err = jIns.Fn([]format.Value{
		{Kind: format.ValueText, Bytes: []byte(`[]`)},
		{Kind: format.ValueText, Bytes: []byte(`$[#][0]`)},
		{Kind: format.ValueInt, Int: 2},
	})
	require.NoError(t, err)
	require.Equal(t, `[[2]]`, string(v.Bytes))
	v, err = jIns.Fn([]format.Value{
		{Kind: format.ValueText, Bytes: []byte(`[]`)},
		{Kind: format.ValueText, Bytes: []byte(`$[#][1]`)},
		{Kind: format.ValueInt, Int: 2},
	})
	require.NoError(t, err)
	require.Equal(t, `[]`, string(v.Bytes))
	jRep := LookupScalar("json_replace")
	v, err = jRep.Fn([]format.Value{
		{Kind: format.ValueText, Bytes: []byte(`{"a":1}`)},
		{Kind: format.ValueText, Bytes: []byte(`$.a`)},
		{Kind: format.ValueInt, Int: 2},
	})
	require.NoError(t, err)
	require.Equal(t, `{"a":2}`, string(v.Bytes))
	_, err = jSet.Fn([]format.Value{{Kind: format.ValueText, Bytes: []byte(`{}`)}, {Kind: format.ValueText, Bytes: []byte(`$.a`)}})
	require.Error(t, err)

	jbBlob, err := LookupScalar("jsonb").Fn([]format.Value{{Kind: format.ValueText, Bytes: []byte(`{"a":1}`)}})
	require.NoError(t, err)
	v, err = jSet.Fn([]format.Value{{Kind: format.ValueText, Bytes: []byte(`{}`)}, {Kind: format.ValueText, Bytes: []byte(`$.x`)}, jbBlob})
	require.NoError(t, err)
	require.Equal(t, `{"x":{"a":1}}`, string(v.Bytes))
	_, err = jsonValueFromSQL(format.Value{Kind: format.ValueBlob, Bytes: []byte{0xFF}})
	require.Error(t, err)

	jbSet := LookupScalar("jsonb_set")
	jbRep := LookupScalar("jsonb_replace")
	jbIns := LookupScalar("jsonb_insert")
	v, err = jbSet.Fn([]format.Value{jbBlob, {Kind: format.ValueText, Bytes: []byte(`$.a`)}, {Kind: format.ValueInt, Int: 2}})
	require.NoError(t, err)
	require.Equal(t, format.ValueBlob, v.Kind)
	v, err = jbRep.Fn([]format.Value{jbBlob, {Kind: format.ValueText, Bytes: []byte(`$.a`)}, {Kind: format.ValueInt, Int: 3}})
	require.NoError(t, err)
	require.Equal(t, format.ValueBlob, v.Kind)
	v, err = jbIns.Fn([]format.Value{jbBlob, {Kind: format.ValueText, Bytes: []byte(`$.b`)}, {Kind: format.ValueInt, Int: 4}})
	require.NoError(t, err)
	require.Equal(t, format.ValueBlob, v.Kind)
	_, err = jbSet.Fn([]format.Value{jbBlob, {Kind: format.ValueText, Bytes: []byte(`$.a`)}})
	require.Error(t, err)
	// Nested JSONB array creation and non-zero missing index.
	emptyArrJB, err := LookupScalar("jsonb").Fn([]format.Value{{Kind: format.ValueText, Bytes: []byte(`[]`)}})
	require.NoError(t, err)
	_, err = jbSet.Fn([]format.Value{emptyArrJB, {Kind: format.ValueText, Bytes: []byte(`$[#][0]`)}, {Kind: format.ValueInt, Int: 1}})
	require.NoError(t, err)
	_, err = jbSet.Fn([]format.Value{emptyArrJB, {Kind: format.ValueText, Bytes: []byte(`$[0][0]`)}, {Kind: format.ValueInt, Int: 1}})
	require.NoError(t, err)
	_, err = jbSet.Fn([]format.Value{emptyArrJB, {Kind: format.ValueText, Bytes: []byte(`$[0][1]`)}, {Kind: format.ValueInt, Int: 1}})
	require.NoError(t, err)
	_, err = jbSet.Fn([]format.Value{emptyArrJB, {Kind: format.ValueText, Bytes: []byte(`$[#][1]`)}, {Kind: format.ValueInt, Int: 1}})
	require.NoError(t, err)
	_, err = jbSet.Fn([]format.Value{jbBlob, {Kind: format.ValueText, Bytes: []byte(`$.x[1].y`)}, {Kind: format.ValueInt, Int: 1}})
	require.NoError(t, err)
	// JSON_REPLACE / JSON_INSERT dispatched to JSONB when first arg is BLOB.
	_, err = jRep.Fn([]format.Value{jbBlob, {Kind: format.ValueText, Bytes: []byte(`$.a`)}, {Kind: format.ValueInt, Int: 9}})
	require.NoError(t, err)
	_, err = jIns.Fn([]format.Value{jbBlob, {Kind: format.ValueText, Bytes: []byte(`$.c`)}, {Kind: format.ValueInt, Int: 9}})
	require.NoError(t, err)

	// json_valid flags: float, text/blob, null.
	jValid := LookupScalar("json_valid")
	for _, flag := range []format.Value{
		{Kind: format.ValueFloat, Float: 1.0},
		{Kind: format.ValueText, Bytes: []byte("1")},
		{Kind: format.ValueNull},
	} {
		v, err = jValid.Fn([]format.Value{{Kind: format.ValueText, Bytes: []byte(`{"a":1}`)}, flag})
		require.NoError(t, err)
		if flag.Kind == format.ValueNull {
			require.Equal(t, format.ValueNull, v.Kind)
		} else {
			require.Equal(t, int64(1), v.Int)
		}
	}

	// json_set / json_insert with nested missing non-zero array index under object.
	v, err = jSet.Fn([]format.Value{
		{Kind: format.ValueText, Bytes: []byte(`{}`)},
		{Kind: format.ValueText, Bytes: []byte(`$.a[1]`)},
		{Kind: format.ValueInt, Int: 1},
	})
	require.NoError(t, err)
	require.Equal(t, `{}`, string(v.Bytes))
	v, err = jIns.Fn([]format.Value{
		{Kind: format.ValueText, Bytes: []byte(`{}`)},
		{Kind: format.ValueText, Bytes: []byte(`$.a[1]`)},
		{Kind: format.ValueInt, Int: 1},
	})
	require.NoError(t, err)
	require.Equal(t, `{}`, string(v.Bytes))

	// unistrQuote with float value.
	vq := unistrQuote(format.Value{Kind: format.ValueFloat, Float: 1.5})
	require.Equal(t, "1.5", string(vq.Bytes))

	// printf checkPrintfLen error branches.
	require.Error(t, checkPrintfLen(maxSQLStringOrBlobLen, 1))
	_, _, err = sqlitePrintfErr("a%100000000f", []format.Value{{Kind: format.ValueFloat, Float: 1}})
	require.Error(t, err)
	_, _, err = sqlitePrintfErr("a%100000000c", []format.Value{{Kind: format.ValueText, Bytes: []byte("x")}})
	require.Error(t, err)
	_, _, err = sqlitePrintfErr("a%-100000000c", []format.Value{{Kind: format.ValueText, Bytes: []byte("x")}})
	require.Error(t, err)
}

func TestBatch3bExec_OperatorsAndJoins(t *testing.T) {
	ctx := context.Background()

	// HashJoinKeyAffinities with parens and non-BinaryOp.
	require.Nil(t, HashJoinKeyAffinities(&ast.ParenExpr{Expr: &ast.Literal{Kind: ast.LitInt, Int: 1}}))

	// MergeJoin with KeyAffinity.
	left := NewValuesScan([]*Row{
		{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("1")}, {Kind: format.ValueText, Bytes: []byte("L1")}}},
	}, []string{"k", "l"})
	right := NewValuesScan([]*Row{
		{Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueText, Bytes: []byte("R1")}}},
	}, []string{"k", "r"})
	mj := NewMergeJoin(left, right, 0, 0)
	mj.SetKeyAffinity(valuecmp.AffinityInteger)
	require.NoError(t, mj.Open(ctx))
	row, err := mj.Next(ctx)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.NoError(t, mj.Close(ctx))

	// Distinct.SetCollations(nil) and empty-collation encodeKey.
	d := NewDistinct(NewValuesScan([]*Row{{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("a")}}}}, []string{"x"}))
	d.SetCollations(nil)
	require.NoError(t, d.Open(ctx))
	row, err = d.Next(ctx)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.NoError(t, d.Close(ctx))

	// UnionAll.SetCollations(nil).
	u := NewUnionAll(NewValuesScan(nil, []string{"x"}), NewValuesScan(nil, []string{"x"}), true)
	u.SetCollations(nil)

	// RecursiveCteScan SetLimit(0/neg/false) and SetCollations(nil).
	anchor := NewValuesScan([]*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}, []string{"n"})
	rcs := NewRecursiveCteScan(anchor, &EmptyIterator{}, []string{"n"}, true, 0, nil)
	rcs.SetLimit(5, false)
	rcs.SetLimit(-1, true)
	rcs.SetCollations(nil)
	rcs.SetLimit(0, true)
	require.NoError(t, rcs.Open(ctx))
	row, err = rcs.Next(ctx)
	require.NoError(t, err)
	require.Nil(t, row)
	require.NoError(t, rcs.Close(ctx))

	// HashAggregate OrderNullsFirst / OrderNullsSet / both-null / eval error.
	aggChild := NewValuesScan([]*Row{
		{Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueText, Bytes: []byte("a")}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueNull}}},
		{Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueNull}}},
	}, []string{"g", "v"})
	agg := &HashAggregate{
		Child: aggChild, NoGroupBy: true,
		Aggs: []AggSpec{{
			Kind: AggGroupConcat, ArgEval: func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[1], nil },
			OrderBy:         []Eval{func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[1], nil }},
			OrderDesc:       []bool{false},
			OrderNullsFirst: []bool{false},
			OrderNullsSet:   []bool{true},
			OrderCollations: []string{"NOCASE"},
		}},
	}
	require.NoError(t, agg.Open(ctx))
	row, err = agg.Next(ctx)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.NoError(t, agg.Close(ctx))

	errEval := func(*Row, *EvalContext) (format.Value, error) { return format.Value{}, errors.New("boom") }
	for _, distinct := range []bool{false, true} {
		aggErr := &HashAggregate{
			Child:     NewValuesScan([]*Row{{Values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}, []string{"v"}),
			NoGroupBy: true,
			Aggs: []AggSpec{{
				Kind: AggGroupConcat, Distinct: distinct,
				ArgEval: func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[0], nil },
				OrderBy: []Eval{errEval}, OrderDesc: []bool{false},
			}},
		}
		err = aggErr.Open(ctx)
		require.Error(t, err)
		_ = aggErr.Close(ctx)
	}

	// WindowSort normalizeForCollation branch.
	k := encodeValuesCollated([]Eval{func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[0], nil }}, []string{"NOCASE"}, &Row{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("AbC")}}}, nil)
	require.NotEmpty(t, k)
}

func TestBatch3bExec_DDLAlterDropAndIndexErrors(t *testing.T) {
	ctx := context.Background()
	wp, cat := openReviewExecDB(t)

	// TEMP table lifecycle: CREATE, CREATE INDEX, ALTER RENAME TO, RENAME COLUMN, ADD COLUMN (regular/CHECK/VIRTUAL/STORED), DROP COLUMN, DROP TABLE.
	runReviewDDL(t, wp, cat, "CREATE TEMP TABLE tt(id INTEGER PRIMARY KEY, a INT, b TEXT, CHECK(a > 0))")
	runReviewDDL(t, wp, cat, "CREATE INDEX tt_b ON tt(b)")
	_, err := runReviewInsert(t, wp, cat, "tt", format.Value{Kind: format.ValueInt, Int: 1}, format.Value{Kind: format.ValueInt, Int: 5}, format.Value{Kind: format.ValueText, Bytes: []byte("hi")})
	require.NoError(t, err)

	// RENAME TO existing temp table fails.
	runReviewDDL(t, wp, cat, "CREATE TEMP TABLE tt_dup(id INT)")
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE tt RENAME TO tt_dup").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()

	// RENAME TO new name succeeds.
	runReviewDDL(t, wp, cat, "ALTER TABLE tt RENAME TO tt2")
	require.NotNil(t, cat.Lookup("tt2"))
	require.Equal(t, "tt2", cat.Lookup("tt2").Indexes[0].Table)

	// DROP COLUMN blocked by table-level CHECK.
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE tt2 DROP COLUMN a").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()

	// DROP COLUMN b succeeds on TEMP table (frees oldRoot).
	runReviewDDL(t, wp, cat, "ALTER TABLE tt2 DROP COLUMN b")

	// ADD COLUMN STORED rejected.
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE tt2 ADD COLUMN s INT GENERATED ALWAYS AS (a+1) STORED").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()

	// ADD COLUMN VIRTUAL with invalid expr rejected.
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE tt2 ADD COLUMN v INT GENERATED ALWAYS AS (nosuch+1) VIRTUAL").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()

	// ADD COLUMN VIRTUAL with CHECK passing & failing.
	runReviewDDL(t, wp, cat, "ALTER TABLE tt2 ADD COLUMN v INT GENERATED ALWAYS AS (a+1) VIRTUAL CHECK (v > 0)")
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE tt2 ADD COLUMN badv INT GENERATED ALWAYS AS (a-10) VIRTUAL CHECK (badv > 0)").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()

	// ADD COLUMN regular with CHECK failing, invalid CHECK expr, and CHECK passing (also defText empty fallback).
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE tt2 ADD COLUMN c INT DEFAULT -1 CHECK (c > 0)").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE tt2 ADD COLUMN c2 INT CHECK (unknown_col > 0)").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	runReviewDDL(t, wp, cat, "ALTER TABLE tt2 ADD COLUMN c INT DEFAULT 10 CHECK (c > 0)")

	// WITHOUT ROWID TEMP table ADD COLUMN VIRTUAL CHECK.
	runReviewDDL(t, wp, cat, "CREATE TEMP TABLE wr_t(k TEXT PRIMARY KEY, n INT) WITHOUT ROWID")
	_, err = runReviewInsert(t, wp, cat, "wr_t", format.Value{Kind: format.ValueText, Bytes: []byte("k1")}, format.Value{Kind: format.ValueInt, Int: 2})
	require.NoError(t, err)
	runReviewDDL(t, wp, cat, "ALTER TABLE wr_t ADD COLUMN vn INT GENERATED ALWAYS AS (n*2) VIRTUAL CHECK (vn > 0)")

	// DROP TEMP table with secondary index frees pages.
	runReviewDDL(t, wp, cat, "CREATE TEMP TABLE tt3(id INT, b TEXT)")
	runReviewDDL(t, wp, cat, "CREATE INDEX tt3_b ON tt3(b)")
	runReviewDDL(t, wp, cat, "DROP TABLE tt3")

	// Regular table ALTER missing sqlite_schema row.
	cat.AddTable(&analyzer.Table{Name: "ghost", RootPage: 2, Columns: []analyzer.Column{{Name: "id", Affinity: analyzer.AffinityInteger}}})
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE ghost RENAME TO ghost2").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()

	// buildIndexKeyRecord(nil) returns empty record.
	rec, err := buildIndexKeyRecord(nil, nil, nil, 0, nil)
	require.NoError(t, err)
	require.NotEmpty(t, rec)

	// Integrity check logs key evaluation failure for expression index dividing by 0.
	runReviewDDL(t, wp, cat, "CREATE TABLE ie(id INTEGER PRIMARY KEY, x INT)")
	_, err = runReviewInsert(t, wp, cat, "ie", format.Value{Kind: format.ValueInt, Int: 1}, format.Value{Kind: format.ValueInt, Int: 2})
	require.NoError(t, err)
	ieTbl := cat.Lookup("ie")
	ieTbl.Indexes = append(ieTbl.Indexes, &analyzer.Index{
		Name: "ie_bad", Table: "ie", RootPage: 1, Columns: []int{-2},
		Keys: []ast.IndexKey{{Expr: &ast.FuncCall{Name: "zeroblob", Args: []ast.Expr{&ast.Literal{Kind: ast.LitInt, Int: maxSQLStringOrBlobLen + 1}}}}},
	})
	probs := CheckIntegrity(ctx, wp, &format.DBHeader{PageSize: 4096, TextEncoding: format.UTF8}, cat, nil, false, 10)
	require.NotEmpty(t, probs)

	// CHECK constraint resolving hidden rowid.
	runReviewDDL(t, wp, cat, "CREATE TABLE chk_r(x INT CHECK (rowid > 0))")
	_, err = runReviewInsert(t, wp, cat, "chk_r", format.Value{Kind: format.ValueInt, Int: 1})
	require.NoError(t, err)
	_ = fmt.Sprintf("%v", probs)
}

func TestBatch3bExec_WithoutRowIDConflictTriggersAndFK(t *testing.T) {
	ctx := context.Background()
	wp, cat := openReviewExecDB(t)

	// WITHOUT ROWID ConflictHandler (PK + secondary unique index) and OnReturning.
	runReviewDDL(t, wp, cat, "CREATE TABLE wrc(k TEXT PRIMARY KEY, u INT UNIQUE, v TEXT) WITHOUT ROWID")
	var retRows [][]format.Value
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&InsertExec{
		Tx: tx, Table: cat.Lookup("wrc"), Catalog: WrapCatalog(cat), Cols: []int{0, 1, 2},
		Rows: [][]Eval{{
			func(*Row, *EvalContext) (format.Value, error) {
				return format.Value{Kind: format.ValueText, Bytes: []byte("a")}, nil
			},
			func(*Row, *EvalContext) (format.Value, error) {
				return format.Value{Kind: format.ValueInt, Int: 1}, nil
			},
			func(*Row, *EvalContext) (format.Value, error) {
				return format.Value{Kind: format.ValueText, Bytes: []byte("one")}, nil
			},
		}},
		PageSize:    4096,
		OnReturning: func(_ int64, vals []format.Value) { retRows = append(retRows, vals) },
	}).Run(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	require.Len(t, retRows, 1)

	// PK conflict handled=true, handled=false, and error.
	for _, tc := range []struct {
		name    string
		handler ConflictHandler
		wantErr bool
	}{
		{"pk_handled", func(context.Context, []format.Value, MutationConflict) (int64, bool, error) { return 1, true, nil }, false},
		{"pk_err", func(context.Context, []format.Value, MutationConflict) (int64, bool, error) {
			return 0, true, errors.New("handler fail")
		}, true},
		{"pk_unhandled", func(context.Context, []format.Value, MutationConflict) (int64, bool, error) { return 0, false, nil }, true},
	} {
		tx, err = wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		_, err = (&InsertExec{
			Tx: tx, Table: cat.Lookup("wrc"), Catalog: WrapCatalog(cat), Cols: []int{0, 1, 2},
			Rows: [][]Eval{{
				func(*Row, *EvalContext) (format.Value, error) {
					return format.Value{Kind: format.ValueText, Bytes: []byte("a")}, nil
				},
				func(*Row, *EvalContext) (format.Value, error) {
					return format.Value{Kind: format.ValueInt, Int: 2}, nil
				},
				func(*Row, *EvalContext) (format.Value, error) {
					return format.Value{Kind: format.ValueText, Bytes: []byte("two")}, nil
				},
			}},
			PageSize: 4096, ConflictHandler: tc.handler,
		}).Run(ctx)
		if tc.wantErr {
			require.Error(t, err, tc.name)
		} else {
			require.NoError(t, err, tc.name)
		}
		_ = tx.Rollback()
	}

	// Secondary unique conflict handled=true and error.
	for _, tc := range []struct {
		name    string
		handler ConflictHandler
		wantErr bool
	}{
		{"u_handled", func(context.Context, []format.Value, MutationConflict) (int64, bool, error) { return 1, true, nil }, false},
		{"u_err", func(context.Context, []format.Value, MutationConflict) (int64, bool, error) {
			return 0, true, errors.New("u handler fail")
		}, true},
	} {
		tx, err = wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		_, err = (&InsertExec{
			Tx: tx, Table: cat.Lookup("wrc"), Catalog: WrapCatalog(cat), Cols: []int{0, 1, 2},
			Rows: [][]Eval{{
				func(*Row, *EvalContext) (format.Value, error) {
					return format.Value{Kind: format.ValueText, Bytes: []byte("b")}, nil
				},
				func(*Row, *EvalContext) (format.Value, error) {
					return format.Value{Kind: format.ValueInt, Int: 1}, nil
				},
				func(*Row, *EvalContext) (format.Value, error) {
					return format.Value{Kind: format.ValueText, Bytes: []byte("dup")}, nil
				},
			}},
			PageSize: 4096, ConflictHandler: tc.handler,
		}).Run(ctx)
		if tc.wantErr {
			require.Error(t, err, tc.name)
		} else {
			require.NoError(t, err, tc.name)
		}
		_ = tx.Rollback()
	}

	// WITHOUT ROWID UpdateExec with PKs filter and OnReturning + DeleteExec with OnReturning.
	retRows = nil
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	res, err := (&UpdateExec{
		Tx: tx, Table: cat.Lookup("wrc"), Catalog: WrapCatalog(cat),
		PKs: [][]format.Value{{{Kind: format.ValueText, Bytes: []byte("a")}}},
		Sets: []UpdateSet{{ColIdx: 2, Eval: func(*Row, *EvalContext) (format.Value, error) {
			return format.Value{Kind: format.ValueText, Bytes: []byte("upd")}, nil
		}}},
		PageSize:    4096,
		OnReturning: func(_ int64, vals []format.Value) { retRows = append(retRows, vals) },
	}).Run(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), res.RowsAffected)
	require.Len(t, retRows, 1)
	require.NoError(t, tx.Commit(ctx))

	retRows = nil
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	res, err = (&DeleteExec{
		Tx: tx, Table: cat.Lookup("wrc"), Catalog: WrapCatalog(cat), PageSize: 4096,
		OnReturning: func(_ int64, vals []format.Value) { retRows = append(retRows, vals) },
	}).Run(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), res.RowsAffected)
	require.Len(t, retRows, 1)
	require.NoError(t, tx.Commit(ctx))

	// seekWithoutRowIDByPK missing row path.
	tx, err = wp.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	_, found, err := seekWithoutRowIDByPK(ctx, tx, cat.Lookup("wrc"), []format.Value{{Kind: format.ValueText, Bytes: []byte("missing")}})
	require.NoError(t, err)
	require.False(t, found)
	_ = tx.Rollback()

	// Rowid DELETE and UPDATE with BEFORE trigger deleting the target row.
	runReviewDDL(t, wp, cat, "CREATE TABLE trd(id INTEGER PRIMARY KEY, v INT)")
	tx, err = wp.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	_, found, err = seekRowByRowID(ctx, tx, cat.Lookup("trd"), 9999)
	require.NoError(t, err)
	require.False(t, found)
	_ = tx.Rollback()
	_, err = runReviewInsert(t, wp, cat, "trd", format.Value{Kind: format.ValueInt, Int: 1}, format.Value{Kind: format.ValueInt, Int: 10})
	require.NoError(t, err)
	delSelf := mustParseStmt(t, "CREATE TRIGGER trd_bd BEFORE DELETE ON trd BEGIN DELETE FROM trd WHERE id = OLD.id; END").(*ast.CreateTriggerStmt)
	trig := &analyzer.TriggerInfo{Name: delSelf.Name, Table: "trd", Stmt: delSelf}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	res, err = (&DeleteExec{Tx: tx, Table: cat.Lookup("trd"), Catalog: WrapCatalog(cat), PageSize: 4096, Triggers: []*analyzer.TriggerInfo{trig}}).Run(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	// Rowid UPDATE with BEFORE trigger deleting the target row.
	_, err = runReviewInsert(t, wp, cat, "trd", format.Value{Kind: format.ValueInt, Int: 2}, format.Value{Kind: format.ValueInt, Int: 20})
	require.NoError(t, err)
	updSelf := mustParseStmt(t, "CREATE TRIGGER trd_bu BEFORE UPDATE ON trd BEGIN DELETE FROM trd WHERE id = OLD.id; END").(*ast.CreateTriggerStmt)
	trigU := &analyzer.TriggerInfo{Name: updSelf.Name, Table: "trd", Stmt: updSelf}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&UpdateExec{
		Tx: tx, Table: cat.Lookup("trd"), Catalog: WrapCatalog(cat),
		Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) {
			return format.Value{Kind: format.ValueInt, Int: 99}, nil
		}}},
		PageSize: 4096, Triggers: []*analyzer.TriggerInfo{trigU},
	}).Run(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	// WITHOUT ROWID DELETE and UPDATE with BEFORE trigger deleting the target row.
	runReviewDDL(t, wp, cat, "CREATE TABLE twr(k TEXT PRIMARY KEY, v INT)")
	_, err = runReviewInsert(t, wp, cat, "twr", format.Value{Kind: format.ValueText, Bytes: []byte("a")}, format.Value{Kind: format.ValueInt, Int: 10})
	require.NoError(t, err)
	delWr := mustParseStmt(t, "CREATE TRIGGER twr_bd BEFORE DELETE ON twr BEGIN DELETE FROM twr WHERE k = OLD.k; END").(*ast.CreateTriggerStmt)
	trigWrD := &analyzer.TriggerInfo{Name: delWr.Name, Table: "twr", Stmt: delWr}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&DeleteExec{Tx: tx, Table: cat.Lookup("twr"), Catalog: WrapCatalog(cat), PageSize: 4096, Triggers: []*analyzer.TriggerInfo{trigWrD}}).Run(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	_, err = runReviewInsert(t, wp, cat, "twr", format.Value{Kind: format.ValueText, Bytes: []byte("b")}, format.Value{Kind: format.ValueInt, Int: 20})
	require.NoError(t, err)
	updWr := mustParseStmt(t, "CREATE TRIGGER twr_bu BEFORE UPDATE ON twr BEGIN DELETE FROM twr WHERE k = OLD.k; END").(*ast.CreateTriggerStmt)
	trigWrU := &analyzer.TriggerInfo{Name: updWr.Name, Table: "twr", Stmt: updWr}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&UpdateExec{
		Tx: tx, Table: cat.Lookup("twr"), Catalog: WrapCatalog(cat),
		Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) {
			return format.Value{Kind: format.ValueInt, Int: 99}, nil
		}}},
		PageSize: 4096, Triggers: []*analyzer.TriggerInfo{trigWrU},
	}).Run(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	// FK prepareChildFKUpdate error paths (generated, STRICT, null PK, constraint, IPK datatype, IPK conflict) and parent non-PK index lookup.
	runReviewDDL(t, wp, cat, "CREATE TABLE fkp(id INTEGER PRIMARY KEY, u TEXT UNIQUE)")
	runReviewDDL(t, wp, cat, "CREATE TABLE fkc(id INTEGER PRIMARY KEY, p TEXT REFERENCES fkp(u) ON UPDATE SET NULL, g INT GENERATED ALWAYS AS (1) VIRTUAL) STRICT")
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = prepareChildFKUpdate(ctx, tx, cat.Lookup("fkc"), 1,
		[]format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueNull}, {Kind: format.ValueNull}},
		[]format.Value{{Kind: format.ValueText, Bytes: []byte("bad")}, {Kind: format.ValueNull}, {Kind: format.ValueNull}})
	require.Error(t, err)
	_, err = prepareChildFKUpdate(ctx, tx, &analyzer.Table{
		Name: "fkgen", RootPage: 2,
		Columns: []analyzer.Column{{Name: "g", Generated: &ast.FuncCall{Name: "unknown_fn"}}},
	}, 1, []format.Value{{Kind: format.ValueNull}}, []format.Value{{Kind: format.ValueNull}})
	require.Error(t, err)
	_, err = prepareChildFKUpdate(ctx, tx, &analyzer.Table{
		Name: "fkipk", RootPage: 2,
		Columns: []analyzer.Column{{Name: "id", DeclType: "INTEGER", Affinity: analyzer.AffinityInteger, PrimaryKey: true}},
	}, 1, []format.Value{{Kind: format.ValueInt, Int: 1}}, []format.Value{{Kind: format.ValueText, Bytes: []byte("bad")}})
	require.Error(t, err)
	// WITHOUT ROWID null PK error path.
	_, err = prepareChildFKUpdate(ctx, tx, &analyzer.Table{
		Name: "wfk", WithoutRowID: true, RootPage: 2,
		Columns: []analyzer.Column{{Name: "k", Affinity: analyzer.AffinityText, PrimaryKey: true, NotNull: true}},
	}, 0, []format.Value{{Kind: format.ValueText, Bytes: []byte("a")}}, []format.Value{{Kind: format.ValueNull}})
	require.Error(t, err)
	// WITHOUT ROWID missing PK metadata error path.
	_, err = prepareChildFKUpdate(ctx, tx, &analyzer.Table{
		Name: "wfk2", WithoutRowID: true, RootPage: 2,
		Columns: []analyzer.Column{{Name: "k", Affinity: analyzer.AffinityText}},
	}, 0, []format.Value{{Kind: format.ValueText, Bytes: []byte("a")}}, []format.Value{{Kind: format.ValueText, Bytes: []byte("b")}})
	require.Error(t, err)
	_ = tx.Rollback()

	// Check parent non-PK unique index lookup via lookupParentRow.
	_, err = runReviewInsert(t, wp, cat, "fkp", format.Value{Kind: format.ValueInt, Int: 1}, format.Value{Kind: format.ValueText, Bytes: []byte("u1")})
	require.NoError(t, err)
	tx, err = wp.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	found, err = lookupParentRow(ctx, tx, cat.Lookup("fkp"), []string{"u"}, []format.Value{{Kind: format.ValueText, Bytes: []byte("u1")}})
	require.NoError(t, err)
	require.True(t, found)
	_ = tx.Rollback()

	// Check sql/parser unused check & verify btree import.
	_, err = parser.Parse("SELECT 1")
	require.NoError(t, err)
	_ = btree.CompareRecordPrefix
}

func TestBatch3bPrintfLenGuards(t *testing.T) {
	orig := maxPrintfLen
	t.Cleanup(func() { maxPrintfLen = orig })

	cases := []struct {
		name string
		max  int
		fmt  string
		args []format.Value
	}{
		{"literal", 1, "ab", nil},
		{"trailing_percent", 1, "a%", nil},
		{"float_width", 5, "%10.1f", []format.Value{{Kind: format.ValueFloat, Float: 1.5}}},
		{"float_buf", 2, "%.1f", []format.Value{{Kind: format.ValueFloat, Float: 1.5}}},
		{"char_repeat_width", 3, "%10.3c", []format.Value{{Kind: format.ValueText, Bytes: []byte("x")}}},
		{"char_repeat_first", 0, "%.3c", []format.Value{{Kind: format.ValueText, Bytes: []byte("x")}}},
		{"char_repeat_copy", 1, "%.5c", []format.Value{{Kind: format.ValueText, Bytes: []byte("x")}}},
		{"dowidth_padded", 5, "%10s", []format.Value{{Kind: format.ValueText, Bytes: []byte("hi")}}},
		{"dowidth_unpadded", 1, "%s", []format.Value{{Kind: format.ValueText, Bytes: []byte("hi")}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			maxPrintfLen = tc.max
			_, _, err := sqlitePrintfErr(tc.fmt, tc.args)
			require.Error(t, err)
		})
	}
}

func TestBatch3bExec_RemainingErrors(t *testing.T) {
	ctx := context.Background()
	errEval := func(*Row, *EvalContext) (format.Value, error) { return format.Value{}, errors.New("boom") }
	nullVal := format.Value{Kind: format.ValueNull}
	intOne := format.Value{Kind: format.ValueInt, Int: 1}
	badJSONExpr := &ast.FuncCall{Name: "json", Args: []ast.Expr{&ast.Literal{Kind: ast.LitString, Str: "{"}}}
	badExprIdx := func(tbl *analyzer.Table, root uint32) *analyzer.Index {
		return &analyzer.Index{Name: "bad_eidx", Table: tbl.Name, RootPage: root, Keys: []ast.IndexKey{{Expr: badJSONExpr}}}
	}

	// aggregate.go:205-206, 210-211, 548-549, 574-575.
	require.Equal(t, 0, compareOrderedKey(nullVal, nullVal, false, false, false, ""))
	require.Equal(t, 1, compareOrderedKey(nullVal, intOne, false, false, true, ""))
	for _, kind := range []AggKind{AggJsonGroupArray, AggJsonGroupObject} {
		agg := &HashAggregate{
			Child:     NewValuesScan([]*Row{{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("k")}}}}, []string{"v"}),
			NoGroupBy: true,
			Aggs: []AggSpec{{
				Kind:    kind,
				ArgEval: func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[0], nil },
				ArgEval2: func(r *Row, _ *EvalContext) (format.Value, error) {
					return intOne, nil
				},
				OrderBy: []Eval{errEval}, OrderDesc: []bool{false},
			}},
		}
		require.Error(t, agg.Open(ctx))
		_ = agg.Close(ctx)
	}

	// jsonb_funcs.go:455-456, 508-509.
	_, err := jsonValidImpl([]format.Value{{Kind: format.ValueText, Bytes: []byte("{}")}, {Kind: format.ValueKind(99)}})
	require.Error(t, err)
	_, err = jsonSetBlob([]format.Value{{Kind: format.ValueBlob}, {Kind: format.ValueText, Bytes: []byte("$.a")}}, jsonbEditSet, "json_set")
	require.Error(t, err)

	// jsonb_path.go:480, 489-490.
	_, ok, err := jsonbBuildSubstructure([]jsonbPathElem{{kind: jsonbPathAppend}, {kind: jsonbPathIndex, idx: 2}}, 0, []byte{0})
	require.NoError(t, err)
	require.False(t, ok)
	bOut, ok, err := jsonbBuildSubstructure([]jsonbPathElem{{kind: jsonbPathAppend}}, 0, []byte{0x10})
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEmpty(t, bOut)

	// json1.go:865, 871-872, 902, 908-909.
	jSet := LookupScalar("json_set")
	for _, p := range []string{"$[0][0]", "$[0][#-9]", "$[#-0][0]", "$[#-0][#-9]"} {
		_, err = jSet.Fn([]format.Value{{Kind: format.ValueText, Bytes: []byte("[]")}, {Kind: format.ValueText, Bytes: []byte(p)}, intOne})
		require.NoError(t, err, p)
	}

	// expr.go:1601-1602 (CompileInSubqueryEvalWithSemantics with non-empty left collation).
	inCollEv := CompileInSubqueryEvalWithSemantics(
		&ast.CollateExpr{Expr: &ast.Literal{Kind: ast.LitString, Str: "a"}, Name: "NOCASE"},
		NewValuesScan([]*Row{{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("A")}}}}, []string{"x"}),
		false, valuecmp.AffinityText, "BINARY",
	)
	v, err := inCollEv(nil, &EvalContext{Context: ctx})
	require.NoError(t, err)
	require.Equal(t, int64(1), v.Int)

	// Setup DB for DDL/DML/FK/mutation error paths.
	wp, cat := openReviewExecDB(t)
	runReviewDDL(t, wp, cat, "CREATE TABLE er(id INTEGER PRIMARY KEY, a INT, b TEXT)")
	runReviewDDL(t, wp, cat, "CREATE TABLE ew(k TEXT PRIMARY KEY, u INT, v TEXT) WITHOUT ROWID")
	_, err = runReviewInsert(t, wp, cat, "er", intOne, intOne, format.Value{Kind: format.ValueText, Bytes: []byte("x")})
	require.NoError(t, err)
	_, err = runReviewInsert(t, wp, cat, "ew", format.Value{Kind: format.ValueText, Bytes: []byte("a")}, intOne, format.Value{Kind: format.ValueText, Bytes: []byte("x")})
	require.NoError(t, err)

	// ddl_table.go:705-706, 711-712 (DropTableExec TEMP table freeTreePages errors).
	runReviewDDL(t, wp, cat, "CREATE TEMP TABLE td_bad(id INT)")
	tdTbl := cat.Lookup("td_bad")
	origRoot := tdTbl.RootPage
	tdTbl.RootPage = 9999
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&DropTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "DROP TABLE td_bad").(*ast.DropTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	tdTbl.RootPage = origRoot
	tdTbl.Indexes = []*analyzer.Index{{Name: "td_bad_idx", Table: "td_bad", RootPage: 9999}}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&DropTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "DROP TABLE td_bad").(*ast.DropTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()

	// ddl_objects.go:221-223 (CreateIndexExec on WITHOUT ROWID with failing expression index).
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&CreateIndexExec{
		Tx: tx, Table: cat.Lookup("ew"), Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096,
		Keys: []ast.IndexKey{{Expr: badJSONExpr}},
		Stmt: mustParseStmt(t, "CREATE INDEX ew_bad ON ew(u)").(*ast.CreateIndexStmt),
	}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()

	// dml_insert.go:308-309 (rowid InsertExec index insert failure) & 528-529 (WITHOUT ROWID InsertExec index insert failure).
	erTbl := cat.Lookup("er")
	ewTbl := cat.Lookup("ew")
	erTbl.Indexes = []*analyzer.Index{{Name: "er_badroot", Table: "er", Columns: []int{1}, RootPage: erTbl.RootPage}}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&InsertExec{
		Tx: tx, Table: erTbl, Catalog: WrapCatalog(cat), Cols: []int{0, 1, 2}, PageSize: 4096,
		Rows: [][]Eval{{
			func(*Row, *EvalContext) (format.Value, error) {
				return format.Value{Kind: format.ValueInt, Int: 2}, nil
			},
			func(*Row, *EvalContext) (format.Value, error) { return intOne, nil },
			func(*Row, *EvalContext) (format.Value, error) { return nullVal, nil },
		}},
	}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	erTbl.Indexes = nil

	ewTbl.Indexes = []*analyzer.Index{{Name: "ew_badroot", Table: "ew", Columns: []int{1}, RootPage: 9999}}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&InsertExec{
		Tx: tx, Table: ewTbl, Catalog: WrapCatalog(cat), Cols: []int{0, 1, 2}, PageSize: 4096,
		Rows: [][]Eval{{
			func(*Row, *EvalContext) (format.Value, error) {
				return format.Value{Kind: format.ValueText, Bytes: []byte("b")}, nil
			},
			func(*Row, *EvalContext) (format.Value, error) { return intOne, nil },
			func(*Row, *EvalContext) (format.Value, error) { return nullVal, nil },
		}},
	}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()

	// dml_insert.go:602-603 (deleteWithoutRowIDRowsForReplace buildIndexKeyRecord error).
	ewTbl.Indexes = []*analyzer.Index{badExprIdx(ewTbl, 9999)}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	err = deleteWithoutRowIDRowsForReplace(ctx, tx, ewTbl, rowConstraintResult{ConflictingPKs: [][]format.Value{{{Kind: format.ValueText, Bytes: []byte("a")}}}}, 4096, 0, WrapCatalog(cat), FKOptions{})
	require.Error(t, err)
	_ = tx.Rollback()
	ewTbl.Indexes = nil

	// json1.go:1060-1061 and expr.go:961-962 (jsonbRenderText error on superficially valid INT5 blob).
	badInt5 := []byte{(4 << 4) | jsonbInt5, '0', 'x', 'Z', 'Z'}
	_, err = jsonValueFromSQL(format.Value{Kind: format.ValueBlob, Bytes: badInt5})
	require.Error(t, err)
	// Wrap badInt5 as {"a": badInt5}.
	objPayload := append([]byte{(1 << 4) | jsonbText, 'a'}, badInt5...)
	badObj := append([]byte{(byte(len(objPayload)) << 4) | jsonbObject}, objPayload...)
	arrowEv, err := Compile(&ast.BinaryOp{Op: "->", Left: &ast.Literal{Kind: ast.LitBlob, Str: string(badObj)}, Right: &ast.Literal{Kind: ast.LitString, Str: "a"}})
	require.NoError(t, err)
	_, err = arrowEv(nil, nil)
	require.Error(t, err)

	// mutation.go:507-508 (deleteRowsForReplace buildIndexKeyRecord error).
	erTbl.Indexes = []*analyzer.Index{badExprIdx(erTbl, 9999)}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	err = deleteRowsForReplace(ctx, tx, erTbl, []int64{1}, 4096, 0, WrapCatalog(cat), FKOptions{})
	require.Error(t, err)
	_ = tx.Rollback()

	// dml_modify.go:50-51, 57-58, 67-68, 74-75 (seekRowByRowID & seekWithoutRowIDByPK errors).
	tx, err = wp.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	_, _, err = seekRowByRowID(ctx, tx, &analyzer.Table{Name: "bad", RootPage: 9999}, 1)
	require.Error(t, err)
	_, _, err = seekWithoutRowIDByPK(ctx, tx, &analyzer.Table{Name: "bad", WithoutRowID: true, RootPage: 9999, Columns: ewTbl.Columns}, []format.Value{{Kind: format.ValueText, Bytes: []byte("a")}})
	require.Error(t, err)
	_ = tx.Rollback()

	// dml_modify.go:188-189, 308-309, 612-613, 618-619, 945-946, 951-952 (buildIndexKeyRecord errors in Delete/Update).
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&DeleteExec{Tx: tx, Table: erTbl, Catalog: WrapCatalog(cat), PageSize: 4096}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&UpdateExec{Tx: tx, Table: erTbl, Catalog: WrapCatalog(cat), PageSize: 4096, Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) {
		return format.Value{Kind: format.ValueInt, Int: 2}, nil
	}}}}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	erTbl.Indexes = nil

	ewTbl.Indexes = []*analyzer.Index{badExprIdx(ewTbl, 9999)}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&DeleteExec{Tx: tx, Table: ewTbl, Catalog: WrapCatalog(cat), PageSize: 4096}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&UpdateExec{Tx: tx, Table: ewTbl, Catalog: WrapCatalog(cat), PageSize: 4096, Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) {
		return format.Value{Kind: format.ValueInt, Int: 2}, nil
	}}}}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	ewTbl.Indexes = nil

	// ddl_alter.go:710-711 (column CHECK blocks DROP COLUMN), 733 (schemaRows err), 107-108 (findSchemaRow err).
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 9999, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE er RENAME TO er2").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	runReviewDDL(t, wp, cat, "CREATE TABLE ac(id INTEGER PRIMARY KEY, a INT, b INT CHECK(a > 0))")
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE ac DROP COLUMN a").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	// ddl_alter.go:1067-1068 (ADD COLUMN with failing CHECK on non-empty table) & 1097-1098/1102-1103 (VIRTUAL CHECK error).
	_, err = runReviewInsert(t, wp, cat, "ac", intOne, intOne, format.Value{Kind: format.ValueInt, Int: 2})
	require.NoError(t, err)
	for _, ddl := range []string{
		"ALTER TABLE ac ADD COLUMN c INT DEFAULT 1 CHECK(json('{'))",
		"ALTER TABLE ac ADD COLUMN d INT GENERATED ALWAYS AS (json('{')) VIRTUAL CHECK(d > 0)",
		"ALTER TABLE ac ADD COLUMN e INT GENERATED ALWAYS AS (a + 1) VIRTUAL CHECK(json('{'))",
	} {
		tx, err = wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, ddl).(*ast.AlterTableStmt)}).Run(ctx)
		require.Error(t, err, ddl)
		_ = tx.Rollback()
	}
	// ddl_alter.go:1122-1123 (TEMP table ADD COLUMN freeTreePages error).
	runReviewDDL(t, wp, cat, "CREATE TEMP TABLE ta_err(id INT)")
	taTbl := cat.Lookup("ta_err")
	taOrig := taTbl.RootPage
	taTbl.RootPage = 9999
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE ta_err ADD COLUMN c INT DEFAULT 1").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	taTbl.RootPage = taOrig

	// ddl_table.go:582-587, 609-614 (createAutoIndex with failing expression index).
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	err = (&CreateTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096}).createAutoIndex(ctx, erTbl, autoIndexSpec{columns: []int{1}, keys: []ast.IndexKey{{Expr: badJSONExpr}}}, "er_auto_bad")
	require.Error(t, err)
	_ = tx.Rollback()
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	err = (&CreateTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096}).createAutoIndex(ctx, ewTbl, autoIndexSpec{columns: []int{1}, keys: []ast.IndexKey{{Expr: badJSONExpr}}}, "ew_auto_bad")
	require.Error(t, err)
	_ = tx.Rollback()

	// fk.go:393-394 (non-PK index lookup on parent), 656-657, 668-669, 739-740, 796-797, 881-882 (FK cascade/set-null/set-default/update errors).
	runReviewDDL(t, wp, cat, "CREATE TABLE fkpar(id INTEGER PRIMARY KEY, u TEXT UNIQUE)")
	runReviewDDL(t, wp, cat, "CREATE TABLE fkch(id INTEGER PRIMARY KEY, p TEXT REFERENCES fkpar(u) ON DELETE CASCADE ON UPDATE CASCADE)")
	_, err = runReviewInsert(t, wp, cat, "fkpar", intOne, format.Value{Kind: format.ValueText, Bytes: []byte("k1")})
	require.NoError(t, err)
	_, err = runReviewInsert(t, wp, cat, "fkch", intOne, format.Value{Kind: format.ValueText, Bytes: []byte("k1")})
	require.NoError(t, err)
	fkch := cat.Lookup("fkch")
	fkpar := cat.Lookup("fkpar")
	fkch.Indexes = []*analyzer.Index{badExprIdx(fkch, 9999)}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.Error(t, rewriteChildForeignKeys(ctx, tx, fkch, []string{"p"}, []format.Value{{Kind: format.ValueText, Bytes: []byte("k1")}}, []format.Value{{Kind: format.ValueText, Bytes: []byte("k2")}}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	require.Error(t, cascadeDeleteFromChild(ctx, tx, fkch, []string{"p"}, []format.Value{{Kind: format.ValueText, Bytes: []byte("k1")}}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	require.Error(t, setNullInChild(ctx, tx, fkch, []string{"p"}, []format.Value{{Kind: format.ValueText, Bytes: []byte("k1")}}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	require.Error(t, setDefaultInChild(ctx, tx, fkch, []string{"p"}, []format.Value{{Kind: format.ValueText, Bytes: []byte("k1")}}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	_ = tx.Rollback()
	fkch.Indexes = nil
	tx, err = wp.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	_, err = lookupParentRow(ctx, tx, fkpar, []string{"u"}, []format.Value{{Kind: format.ValueText, Bytes: []byte("k1")}})
	require.NoError(t, err)
	_ = tx.Rollback()
}

type mutatingCatalog struct {
	Catalog
	onLookup func(name string)
}

func (m mutatingCatalog) Lookup(name string) *analyzer.Table {
	if m.onLookup != nil {
		m.onLookup(name)
	}
	return m.Catalog.Lookup(name)
}

func TestBatch3bExec_ZeroUncovered(t *testing.T) {
	ctx := context.Background()
	intOne := format.Value{Kind: format.ValueInt, Int: 1}
	intTwo := format.Value{Kind: format.ValueInt, Int: 2}
	txtA := format.Value{Kind: format.ValueText, Bytes: []byte("a")}
	txtB := format.Value{Kind: format.ValueText, Bytes: []byte("b")}
	txtK1 := format.Value{Kind: format.ValueText, Bytes: []byte("k1")}
	txtK2 := format.Value{Kind: format.ValueText, Bytes: []byte("k2")}
	badJSONExpr := &ast.FuncCall{Name: "json", Args: []ast.Expr{&ast.Literal{Kind: ast.LitString, Str: "{"}}}
	badExprIdx := func(tbl *analyzer.Table, root uint32, where ast.Expr) *analyzer.Index {
		return &analyzer.Index{Name: "bad_eidx", Table: tbl.Name, RootPage: root, Where: where, Keys: []ast.IndexKey{{Expr: badJSONExpr}}}
	}

	// 1. expr.go:956-957 (->> on JSONB object).
	jb, err := jsonbFromText(`{"a":1}`)
	require.NoError(t, err)
	arrowTxtEv, err := Compile(&ast.BinaryOp{Op: "->>", Left: &ast.Literal{Kind: ast.LitBlob, Str: string(jb)}, Right: &ast.Literal{Kind: ast.LitString, Str: "a"}})
	require.NoError(t, err)
	v, err := arrowTxtEv(nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), v.Int)

	// 2. json1.go: ValueBlob accepts valid JSONB and rejects non-JSONB blobs.
	_, err = jsonValueFromSQL(format.Value{Kind: format.ValueBlob, Bytes: jb})
	require.NoError(t, err)
	_, err = jsonValueFromSQL(format.Value{Kind: format.ValueBlob, Bytes: []byte{0xff}})
	require.Error(t, err)

	wp, cat := openReviewExecDB(t)
	runReviewDDL(t, wp, cat, "CREATE TABLE er(id INTEGER PRIMARY KEY, a INT, b TEXT)")
	runReviewDDL(t, wp, cat, "CREATE TABLE ew(k TEXT PRIMARY KEY, u INT, v TEXT) WITHOUT ROWID")
	_, err = runReviewInsert(t, wp, cat, "er", intOne, intOne, txtA)
	require.NoError(t, err)
	_, err = runReviewInsert(t, wp, cat, "er", intTwo, intOne, txtB)
	require.NoError(t, err)
	_, err = runReviewInsert(t, wp, cat, "ew", txtA, intOne, txtA)
	require.NoError(t, err)
	_, err = runReviewInsert(t, wp, cat, "ew", txtB, intOne, txtB)
	require.NoError(t, err)

	// 3. ddl_table.go:587, 614 (createAutoIndex inserter.Insert duplicate error on rowid and WITHOUT ROWID).
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	err = (&CreateTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096}).createAutoIndex(ctx, cat.Lookup("er"), autoIndexSpec{columns: []int{1}}, "er_dup_auto")
	require.Error(t, err)
	_ = tx.Rollback()
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	err = (&CreateTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096}).createAutoIndex(ctx, cat.Lookup("ew"), autoIndexSpec{columns: []int{1}}, "ew_dup_auto")
	require.Error(t, err)
	_ = tx.Rollback()

	// 4. ddl_alter.go:1133-1136 (ADD COLUMN with empty Raw) + 573-574, 579-580, 733, 782-783, 1150-1151, 1228-1229, 1274-1275.
	runReviewDDL(t, wp, cat, "CREATE TABLE al(id INTEGER PRIMARY KEY, a INT, CONSTRAINT ck_a CHECK (a > 0))")
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096, Stmt: &ast.AlterTableStmt{
		Action: ast.AlterAddColumn, Name: "al", NewCol: &ast.ColumnDef{Name: "z", Type: "INT"},
	}}).Run(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	// Add view referencing al.a so alterRenameColumn tries replaceSchemaRow on the view first.
	runReviewDDL(t, wp, cat, "CREATE INDEX al_a ON al(a)")
	alTbl := cat.Lookup("al")
	tx, err = wp.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	aeRO := &AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 1, PageSize: 4096}
	alRow, alRowID, err := aeRO.findSchemaRow(ctx, "al")
	require.NoError(t, err)
	// 573-574: replaceSchemaRow error on dependent index row.
	aeRO.Stmt = mustParseStmt(t, "ALTER TABLE al RENAME COLUMN a TO a2").(*ast.AlterTableStmt)
	_, err = aeRO.alterRenameColumn(ctx, alTbl, alRow, alRowID, false)
	require.Error(t, err)
	// 579-580: replaceSchemaRow error on table row itself (when no dependent rows match).
	aeRO.Stmt = mustParseStmt(t, "ALTER TABLE al RENAME COLUMN z TO z2").(*ast.AlterTableStmt)
	_, err = aeRO.alterRenameColumn(ctx, alTbl, alRow, alRowID, false)
	require.Error(t, err)
	// 733: schemaRows error in alterDropColumn.
	aeDropBadSchema := &AlterTableExec{Tx: tx, Catalog: WrapCatalog(cat), SchemaRoot: 9999, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE al DROP COLUMN z").(*ast.AlterTableStmt)}
	_, err = aeDropBadSchema.alterDropColumn(ctx, alTbl, alRow, alRowID, false)
	require.Error(t, err)
	// 1228-1229: replaceSchemaRow error in alterAddConstraint.
	aeRO.Stmt = mustParseStmt(t, "ALTER TABLE al ADD CONSTRAINT ck_z CHECK (z >= 0)").(*ast.AlterTableStmt)
	_, err = aeRO.alterAddConstraint(ctx, alTbl, alRow, alRowID, false)
	require.Error(t, err)
	// 1274-1275: replaceSchemaRow error in alterDropConstraint.
	aeRO.Stmt = mustParseStmt(t, "ALTER TABLE al DROP CONSTRAINT ck_a").(*ast.AlterTableStmt)
	_, err = aeRO.alterDropConstraint(ctx, alTbl, alRow, alRowID, false)
	require.Error(t, err)
	// 1150-1151: replaceSchemaRow error in alterAddColumn (VIRTUAL skips backfill/allocate).
	aeRO.Stmt = mustParseStmt(t, "ALTER TABLE al ADD COLUMN w INT GENERATED ALWAYS AS (1) VIRTUAL").(*ast.AlterTableStmt)
	_, err = aeRO.alterAddColumn(ctx, alTbl, alRow, alRowID, false)
	require.Error(t, err)
	_ = tx.Rollback()

	// Poisoned freelist helper: Allocate pops trunk page p (leaving freelistTrunk=9999, freelistCount=1),
	// so the next Allocate (schema split) or Free (freeTreePages) fails with ErrPageOutOfRange.
	openPoisonFreelistDB := func() (*pager.WriteablePager, *analyzer.Catalog) {
		pwp, pcat := openReviewExecDB(t)
		return pwp, pcat
	}
	poisonFreelist := func(pwp *pager.WriteablePager) {
		ptx, err := pwp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		trunkPg, trunkBuf, err := ptx.Allocate(ctx)
		require.NoError(t, err)
		clear(trunkBuf)
		binary.BigEndian.PutUint32(trunkBuf[0:4], 9999) // next trunk out-of-range
		binary.BigEndian.PutUint32(trunkBuf[4:8], 0)    // leaf count = 0
		p1, err := ptx.DirtyPage(ctx, 1)
		require.NoError(t, err)
		binary.BigEndian.PutUint32(p1[32:36], uint32(trunkPg))
		binary.BigEndian.PutUint32(p1[36:40], 2)
		require.NoError(t, ptx.Commit(ctx))
	}
	// 771-772: TEMP table alterDropColumn freeTreePages error.
	pwp1, pcat1 := openPoisonFreelistDB()
	runReviewDDL(t, pwp1, pcat1, "CREATE TEMP TABLE td_ft(id INT, b INT)")
	poisonFreelist(pwp1)
	tx, err = pwp1.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(pcat1), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE td_ft DROP COLUMN b").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	// 1122-1123: TEMP table alterAddColumn freeTreePages error.
	pwp2, pcat2 := openPoisonFreelistDB()
	runReviewDDL(t, pwp2, pcat2, "CREATE TEMP TABLE ta_ft(id INT)")
	poisonFreelist(pwp2)
	tx, err = pwp2.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&AlterTableExec{Tx: tx, Catalog: WrapCatalog(pcat2), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE ta_ft ADD COLUMN c INT DEFAULT 1").(*ast.AlterTableStmt)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	// 782-783: non-temp alterDropColumn replaceSchemaRow error via schema page split hitting poisoned freelist.
	pwp3, pcat3 := openPoisonFreelistDB()
	runReviewDDL(t, pwp3, pcat3, "CREATE TABLE ds_err(id INT, b INT)")
	dsTbl := pcat3.Lookup("ds_err")
	poisonFreelist(pwp3)
	tx, err = pwp3.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	aeDS := &AlterTableExec{Tx: tx, Catalog: WrapCatalog(pcat3), SchemaRoot: 1, PageSize: 4096, Stmt: mustParseStmt(t, "ALTER TABLE ds_err DROP COLUMN b").(*ast.AlterTableStmt)}
	hugeSQL := "CREATE TABLE ds_err(id INT, b INT /* " + strings.Repeat("x", 4500) + " */)"
	oldDS := []format.Value{
		{Kind: format.ValueText, Bytes: []byte("table")},
		{Kind: format.ValueText, Bytes: []byte("ds_err")},
		{Kind: format.ValueText, Bytes: []byte("ds_err")},
		{Kind: format.ValueInt, Int: int64(dsTbl.RootPage)},
		{Kind: format.ValueText, Bytes: []byte(hugeSQL)},
	}
	_, err = aeDS.alterDropColumn(ctx, dsTbl, oldDS, 1, false)
	require.Error(t, err)
	_ = tx.Rollback()

	// 5. dml_modify.go:57-58, 74-75 (decodeTableRow & decodeWithoutRowIDRecord errors).
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	badRowPg, badRowBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	clear(badRowBuf)
	badRowBuf[0] = byte(format.LeafTable)
	binary.BigEndian.PutUint16(badRowBuf[3:5], 1)
	cellPos := uint16(4096 - 4)
	binary.BigEndian.PutUint16(badRowBuf[5:7], cellPos)
	binary.BigEndian.PutUint16(badRowBuf[8:10], cellPos)
	badRowBuf[cellPos] = 2   // payload len = 2
	badRowBuf[cellPos+1] = 1 // rowid = 1
	badRowBuf[cellPos+2] = 0xff
	badRowBuf[cellPos+3] = 0xff // truncated varint record header
	require.NoError(t, tx.Commit(ctx))
	tx, err = wp.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	_, _, err = seekRowByRowID(ctx, tx, &analyzer.Table{Name: "bad_dec", RootPage: uint32(badRowPg), Columns: []analyzer.Column{{Name: "a"}}}, 1)
	require.Error(t, err)
	_, _, err = seekWithoutRowIDByPK(ctx, tx, &analyzer.Table{Name: "ew_nopk", WithoutRowID: true, RootPage: cat.Lookup("ew").RootPage, Columns: []analyzer.Column{{Name: "k"}}}, []format.Value{txtA})
	require.Error(t, err)
	_ = tx.Rollback()

	// 6. dml_modify.go:265-266, 794-796 (primaryKeyValues error on WithoutRowID table lacking PK metadata).
	noPKTbl := &analyzer.Table{Name: "nopk", WithoutRowID: true, RootPage: cat.Lookup("ew").RootPage, Columns: []analyzer.Column{{Name: "k"}}}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&DeleteExec{Tx: tx, Table: noPKTbl, Catalog: WrapCatalog(cat), PageSize: 4096}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&UpdateExec{Tx: tx, Table: noPKTbl, Catalog: WrapCatalog(cat), PageSize: 4096, PKs: [][]format.Value{{txtA}}}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()

	// 7. dml_modify.go:145-146, 269-270, 522-523, 871-872 (post-scan seek errors by mutating RootPage inside Where).
	erTbl := cat.Lookup("er")
	ewTbl := cat.Lookup("ew")
	erOrig := erTbl.RootPage
	ewOrig := ewTbl.RootPage
	breakRoot := func(tbl *analyzer.Table) Eval {
		return func(*Row, *EvalContext) (format.Value, error) {
			tbl.RootPage = 9999
			return intOne, nil
		}
	}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&DeleteExec{Tx: tx, Table: erTbl, Catalog: WrapCatalog(cat), PageSize: 4096, Where: breakRoot(erTbl)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	erTbl.RootPage = erOrig
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&DeleteExec{Tx: tx, Table: ewTbl, Catalog: WrapCatalog(cat), PageSize: 4096, Where: breakRoot(ewTbl)}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	ewTbl.RootPage = ewOrig
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&UpdateExec{Tx: tx, Table: erTbl, Catalog: WrapCatalog(cat), PageSize: 4096, Where: breakRoot(erTbl), Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) { return intTwo, nil }}}}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	erTbl.RootPage = erOrig
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&UpdateExec{Tx: tx, Table: ewTbl, Catalog: WrapCatalog(cat), PageSize: 4096, Where: breakRoot(ewTbl), Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) { return intTwo, nil }}}}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	ewTbl.RootPage = ewOrig

	// 8. dml_modify.go:618-619, 951-952 (partial index buildIndexKeyRecord error only on newVals).
	whereA2 := &ast.BinaryOp{Op: "=", Left: &ast.ColumnRef{Column: "a", Resolved: &ast.ResolvedColumn{SlotIndex: 1}}, Right: &ast.Literal{Kind: ast.LitInt, Int: 2}}
	whereU2 := &ast.BinaryOp{Op: "=", Left: &ast.ColumnRef{Column: "u", Resolved: &ast.ResolvedColumn{SlotIndex: 1}}, Right: &ast.Literal{Kind: ast.LitInt, Int: 2}}
	erTbl.Indexes = []*analyzer.Index{badExprIdx(erTbl, 9999, whereA2)}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&UpdateExec{Tx: tx, Table: erTbl, Catalog: WrapCatalog(cat), PageSize: 4096, Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) { return intTwo, nil }}}}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	erTbl.Indexes = nil
	ewTbl.Indexes = []*analyzer.Index{badExprIdx(ewTbl, 9999, whereU2)}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = (&UpdateExec{Tx: tx, Table: ewTbl, Catalog: WrapCatalog(cat), PageSize: 4096, Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) { return intTwo, nil }}}}).Run(ctx)
	require.Error(t, err)
	_ = tx.Rollback()
	ewTbl.Indexes = nil

	// 9. dml_modify.go:148, 272, 525, 874 (!found skip on victim 2) + 293, 914 (!found after BEFORE trigger on WITHOUT ROWID)
	//    + 169-170, 290-291, 575-576, 911-912 (post-trigger seek error via mutatingCatalog).
	runReviewDDL(t, wp, cat, "CREATE TABLE dm_r(id INTEGER PRIMARY KEY, v INT)")
	runReviewDDL(t, wp, cat, "CREATE TABLE dm_w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID")
	runReviewDDL(t, wp, cat, "CREATE TABLE dm_dummy(id INT)")
	dmR := cat.Lookup("dm_r")
	dmW := cat.Lookup("dm_w")
	trigDelPeerR := mustParseStmt(t, "CREATE TRIGGER tr_dmr_bd BEFORE DELETE ON dm_r BEGIN DELETE FROM dm_r WHERE id = 2; END").(*ast.CreateTriggerStmt)
	trigUpdPeerR := mustParseStmt(t, "CREATE TRIGGER tr_dmr_bu BEFORE UPDATE ON dm_r BEGIN DELETE FROM dm_r WHERE id = 2; END").(*ast.CreateTriggerStmt)
	trigDelSelfW := mustParseStmt(t, "CREATE TRIGGER tr_dmw_bd BEFORE DELETE ON dm_w BEGIN DELETE FROM dm_w WHERE k = OLD.k; END").(*ast.CreateTriggerStmt)
	trigUpdSelfW := mustParseStmt(t, "CREATE TRIGGER tr_dmw_bu BEFORE UPDATE ON dm_w BEGIN DELETE FROM dm_w WHERE k = OLD.k; END").(*ast.CreateTriggerStmt)
	trigTouchDummyRDel := mustParseStmt(t, "CREATE TRIGGER tr_dum_rd BEFORE DELETE ON dm_r BEGIN DELETE FROM dm_dummy WHERE id = 1; END").(*ast.CreateTriggerStmt)
	trigTouchDummyRUpd := mustParseStmt(t, "CREATE TRIGGER tr_dum_ru BEFORE UPDATE ON dm_r BEGIN DELETE FROM dm_dummy WHERE id = 1; END").(*ast.CreateTriggerStmt)
	trigTouchDummyWDel := mustParseStmt(t, "CREATE TRIGGER tr_dum_wd BEFORE DELETE ON dm_w BEGIN DELETE FROM dm_dummy WHERE id = 1; END").(*ast.CreateTriggerStmt)
	trigTouchDummyWUpd := mustParseStmt(t, "CREATE TRIGGER tr_dum_wu BEFORE UPDATE ON dm_w BEGIN DELETE FROM dm_dummy WHERE id = 1; END").(*ast.CreateTriggerStmt)
	for _, run := range []func(){
		func() { // 148
			_, _ = runReviewInsert(t, wp, cat, "dm_r", intOne, intOne)
			_, _ = runReviewInsert(t, wp, cat, "dm_r", intTwo, intTwo)
			tx, _ := wp.Begin(ctx, pager.TxWrite)
			_, err := (&DeleteExec{Tx: tx, Table: dmR, Catalog: WrapCatalog(cat), PageSize: 4096, Triggers: []*analyzer.TriggerInfo{{Name: "t", Table: "dm_r", Stmt: trigDelPeerR}}}).Run(ctx)
			require.NoError(t, err)
			_ = tx.Rollback()
		},
		func() { // 525
			tx, _ := wp.Begin(ctx, pager.TxWrite)
			_, err := (&UpdateExec{Tx: tx, Table: dmR, Catalog: WrapCatalog(cat), PageSize: 4096, Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) { return intTwo, nil }}}, Triggers: []*analyzer.TriggerInfo{{Name: "t", Table: "dm_r", Stmt: trigUpdPeerR}}}).Run(ctx)
			require.NoError(t, err)
			_ = tx.Rollback()
		},
		func() { // 272 (peer delete) & 293 (self delete)
			_, _ = runReviewInsert(t, wp, cat, "dm_w", txtA, intOne)
			_, _ = runReviewInsert(t, wp, cat, "dm_w", txtB, intTwo)
			tx, _ := wp.Begin(ctx, pager.TxWrite)
			peerDel := mustParseStmt(t, "CREATE TRIGGER tr_dmw_pbd BEFORE DELETE ON dm_w BEGIN DELETE FROM dm_w WHERE k = 'b'; END").(*ast.CreateTriggerStmt)
			_, err := (&DeleteExec{Tx: tx, Table: dmW, Catalog: WrapCatalog(cat), PageSize: 4096, Triggers: []*analyzer.TriggerInfo{{Name: "t", Table: "dm_w", Stmt: peerDel}}}).Run(ctx)
			require.NoError(t, err)
			_ = tx.Rollback()
			tx, _ = wp.Begin(ctx, pager.TxWrite)
			_, err = (&DeleteExec{Tx: tx, Table: dmW, Catalog: WrapCatalog(cat), PageSize: 4096, Triggers: []*analyzer.TriggerInfo{{Name: "t", Table: "dm_w", Stmt: trigDelSelfW}}}).Run(ctx)
			require.NoError(t, err)
			_ = tx.Rollback()
		},
		func() { // 874 (peer delete) & 914 (self delete)
			tx, _ := wp.Begin(ctx, pager.TxWrite)
			peerUpd := mustParseStmt(t, "CREATE TRIGGER tr_dmw_pbu BEFORE UPDATE ON dm_w BEGIN DELETE FROM dm_w WHERE k = 'b'; END").(*ast.CreateTriggerStmt)
			_, err := (&UpdateExec{Tx: tx, Table: dmW, Catalog: WrapCatalog(cat), PageSize: 4096, Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) { return intTwo, nil }}}, Triggers: []*analyzer.TriggerInfo{{Name: "t", Table: "dm_w", Stmt: peerUpd}}}).Run(ctx)
			require.NoError(t, err)
			_ = tx.Rollback()
			tx, _ = wp.Begin(ctx, pager.TxWrite)
			_, err = (&UpdateExec{Tx: tx, Table: dmW, Catalog: WrapCatalog(cat), PageSize: 4096, Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) { return intTwo, nil }}}, Triggers: []*analyzer.TriggerInfo{{Name: "t", Table: "dm_w", Stmt: trigUpdSelfW}}}).Run(ctx)
			require.NoError(t, err)
			_ = tx.Rollback()
		},
		func() { // 169-170
			orig := dmR.RootPage
			mc := mutatingCatalog{Catalog: WrapCatalog(cat), onLookup: func(n string) {
				if n == "dm_dummy" {
					dmR.RootPage = 9999
				}
			}}
			tx, _ := wp.Begin(ctx, pager.TxWrite)
			_, err := (&DeleteExec{Tx: tx, Table: dmR, Catalog: mc, PageSize: 4096, Triggers: []*analyzer.TriggerInfo{{Name: "t", Table: "dm_r", Stmt: trigTouchDummyRDel}}}).Run(ctx)
			require.Error(t, err)
			_ = tx.Rollback()
			dmR.RootPage = orig
		},
		func() { // 575-576
			orig := dmR.RootPage
			mc := mutatingCatalog{Catalog: WrapCatalog(cat), onLookup: func(n string) {
				if n == "dm_dummy" {
					dmR.RootPage = 9999
				}
			}}
			tx, _ := wp.Begin(ctx, pager.TxWrite)
			_, err := (&UpdateExec{Tx: tx, Table: dmR, Catalog: mc, PageSize: 4096, Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) { return intTwo, nil }}}, Triggers: []*analyzer.TriggerInfo{{Name: "t", Table: "dm_r", Stmt: trigTouchDummyRUpd}}}).Run(ctx)
			require.Error(t, err)
			_ = tx.Rollback()
			dmR.RootPage = orig
		},
		func() { // 290-291
			orig := dmW.RootPage
			mc := mutatingCatalog{Catalog: WrapCatalog(cat), onLookup: func(n string) {
				if n == "dm_dummy" {
					dmW.RootPage = 9999
				}
			}}
			tx, _ := wp.Begin(ctx, pager.TxWrite)
			_, err := (&DeleteExec{Tx: tx, Table: dmW, Catalog: mc, PageSize: 4096, Triggers: []*analyzer.TriggerInfo{{Name: "t", Table: "dm_w", Stmt: trigTouchDummyWDel}}}).Run(ctx)
			require.Error(t, err)
			_ = tx.Rollback()
			dmW.RootPage = orig
		},
		func() { // 911-912
			orig := dmW.RootPage
			mc := mutatingCatalog{Catalog: WrapCatalog(cat), onLookup: func(n string) {
				if n == "dm_dummy" {
					dmW.RootPage = 9999
				}
			}}
			tx, _ := wp.Begin(ctx, pager.TxWrite)
			_, err := (&UpdateExec{Tx: tx, Table: dmW, Catalog: mc, PageSize: 4096, Sets: []UpdateSet{{ColIdx: 1, Eval: func(*Row, *EvalContext) (format.Value, error) { return intTwo, nil }}}, Triggers: []*analyzer.TriggerInfo{{Name: "t", Table: "dm_w", Stmt: trigTouchDummyWUpd}}}).Run(ctx)
			require.Error(t, err)
			_ = tx.Rollback()
			dmW.RootPage = orig
		},
	} {
		run()
	}

	// 10. fk.go:393-394 (WITHOUT ROWID parent secondary UNIQUE index), 613-614, 624-625, 656-657, 687-688, 820-821, 824, 866-867, 903-904, 907.
	runReviewDDL(t, wp, cat, "CREATE TABLE fkwr_p(k TEXT PRIMARY KEY, u TEXT UNIQUE) WITHOUT ROWID")
	_, err = runReviewInsert(t, wp, cat, "fkwr_p", txtA, txtK1)
	require.NoError(t, err)
	tx, err = wp.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	found, err := lookupParentRow(ctx, tx, cat.Lookup("fkwr_p"), []string{"u"}, []format.Value{txtK1})
	require.NoError(t, err)
	require.True(t, found)
	_ = tx.Rollback()

	runReviewDDL(t, wp, cat, "CREATE TABLE fkwr_c(k TEXT PRIMARY KEY, p TEXT CHECK(p != 'bad')) WITHOUT ROWID")
	_, err = runReviewInsert(t, wp, cat, "fkwr_c", txtA, txtK1)
	require.NoError(t, err)
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = prepareChildFKUpdate(ctx, tx, cat.Lookup("fkwr_c"), 0, []format.Value{txtA, txtK1}, []format.Value{txtA, {Kind: format.ValueText, Bytes: []byte("bad")}})
	require.Error(t, err)
	_ = tx.Rollback()

	runReviewDDL(t, wp, cat, "CREATE TABLE fk_ipk(id INTEGER PRIMARY KEY, p TEXT)")
	_, err = runReviewInsert(t, wp, cat, "fk_ipk", intOne, txtK1)
	require.NoError(t, err)
	_, err = runReviewInsert(t, wp, cat, "fk_ipk", intTwo, txtK2)
	require.NoError(t, err)
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	_, err = prepareChildFKUpdate(ctx, tx, cat.Lookup("fk_ipk"), 1, []format.Value{intOne, txtK1}, []format.Value{intTwo, txtK1})
	require.Error(t, err)
	_ = tx.Rollback()

	// fk.go:656-657 (rewriteChildForeignKeys prepareChildFKUpdate fail) & 866-867 (setDefaultInChild prepareChildFKUpdate fail).
	runReviewDDL(t, wp, cat, "CREATE TABLE fk_chk_c(id INTEGER PRIMARY KEY, p TEXT DEFAULT 'bad' CHECK(p != 'k2' AND p != 'bad'))")
	_, err = runReviewInsert(t, wp, cat, "fk_chk_c", intOne, txtK1)
	require.NoError(t, err)
	runReviewDDL(t, wp, cat, "CREATE TABLE fkpar(id INTEGER PRIMARY KEY, u TEXT UNIQUE)")
	runReviewDDL(t, wp, cat, "CREATE TABLE fkch(id INTEGER PRIMARY KEY, p TEXT REFERENCES fkpar(u) ON DELETE CASCADE ON UPDATE CASCADE)")
	_, err = runReviewInsert(t, wp, cat, "fkpar", intOne, txtK1)
	require.NoError(t, err)
	_, err = runReviewInsert(t, wp, cat, "fkch", intOne, txtK1)
	require.NoError(t, err)
	fkpar := cat.Lookup("fkpar")
	fkChkC := cat.Lookup("fk_chk_c")
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.Error(t, rewriteChildForeignKeys(ctx, tx, fkChkC, []string{"p"}, []format.Value{txtK1}, []format.Value{txtK2}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	require.Error(t, setDefaultInChild(ctx, tx, fkChkC, []string{"p"}, []format.Value{txtK1}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	_ = tx.Rollback()

	// fk.go:695 (rewriteChildForeignKeys partial index insert error on newVals).
	wherePK2 := &ast.BinaryOp{Op: "=", Left: &ast.ColumnRef{Column: "p", Resolved: &ast.ResolvedColumn{SlotIndex: 1}}, Right: &ast.Literal{Kind: ast.LitString, Str: "k2"}}
	fkch := cat.Lookup("fkch")
	fkch.Indexes = []*analyzer.Index{badExprIdx(fkch, 9999, wherePK2)}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.Error(t, rewriteChildForeignKeys(ctx, tx, fkch, []string{"p"}, []format.Value{txtK1}, []format.Value{txtK2}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	_ = tx.Rollback()
	fkch.Indexes = []*analyzer.Index{{Name: "fkch_ins_bad", Table: "fkch", Columns: []int{1}, RootPage: 9999, Where: wherePK2}}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.Error(t, rewriteChildForeignKeys(ctx, tx, fkch, []string{"p"}, []format.Value{txtK1}, []format.Value{txtK2}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	_ = tx.Rollback()
	fkch.Indexes = nil

	// fk.go:822-823 (setNullInChild buildIndexKeyRecord error), 906-907 (setDefaultInChild buildIndexKeyRecord error), plus RootPage 9999 insert errors & grandchild FK errors.
	runReviewDDL(t, wp, cat, "CREATE TABLE fk_sn(id INTEGER PRIMARY KEY, p TEXT DEFAULT 'd')")
	_, err = runReviewInsert(t, wp, cat, "fk_sn", intOne, txtK1)
	require.NoError(t, err)
	fkSN := cat.Lookup("fk_sn")
	wherePNull := &ast.IsNullExpr{Expr: &ast.ColumnRef{Column: "p", Resolved: &ast.ResolvedColumn{SlotIndex: 1}}}
	fkSN.Indexes = []*analyzer.Index{badExprIdx(fkSN, 9999, wherePNull)}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.Error(t, setNullInChild(ctx, tx, fkSN, []string{"p"}, []format.Value{txtK1}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	_ = tx.Rollback()
	fkSN.Indexes = []*analyzer.Index{{Name: "sn_bad", Table: "fk_sn", Columns: []int{1}, RootPage: 9999, Where: wherePNull}}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.Error(t, setNullInChild(ctx, tx, fkSN, []string{"p"}, []format.Value{txtK1}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	_ = tx.Rollback()
	wherePD := &ast.BinaryOp{Op: "=", Left: &ast.ColumnRef{Column: "p", Resolved: &ast.ResolvedColumn{SlotIndex: 1}}, Right: &ast.Literal{Kind: ast.LitString, Str: "d"}}
	fkSN.Indexes = []*analyzer.Index{badExprIdx(fkSN, 9999, wherePD)}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.Error(t, setDefaultInChild(ctx, tx, fkSN, []string{"p"}, []format.Value{txtK1}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	_ = tx.Rollback()
	fkSN.Indexes = []*analyzer.Index{{Name: "sd_bad", Table: "fk_sn", Columns: []int{1}, RootPage: 9999, Where: wherePD}}
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.Error(t, setDefaultInChild(ctx, tx, fkSN, []string{"p"}, []format.Value{txtK1}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	_ = tx.Rollback()
	fkSN.Indexes = nil

	// Grandchild referencing fk_sn(p) blocks setNullInChild (824) and setDefaultInChild (907).
	runReviewDDL(t, wp, cat, "CREATE TABLE fk_gc(id INTEGER PRIMARY KEY, gp TEXT REFERENCES fk_sn(p) ON UPDATE RESTRICT)")
	_, err = runReviewInsert(t, wp, cat, "fk_gc", intOne, txtK1)
	require.NoError(t, err)
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.Error(t, setNullInChild(ctx, tx, fkSN, []string{"p"}, []format.Value{txtK1}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	_ = tx.Rollback()
	tx, err = wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.Error(t, setDefaultInChild(ctx, tx, fkSN, []string{"p"}, []format.Value{txtK1}, fkpar, []string{"u"}, WrapCatalog(cat), 4096, 0, FKOptions{Enabled: true}))
	_ = tx.Rollback()
}

func TestSort_SpillPreservesStabilityAndJSONSubtype(t *testing.T) {
	ctx := context.Background()

	// Direct round-trip for rows with and without Subtype.
	plain := &Row{RowID: 7, Values: []format.Value{
		{Kind: format.ValueInt, Int: 1},
		{Kind: format.ValueText, Bytes: []byte("plain")},
	}}
	gotPlain, err := decodeRowFromSort(encodeRowForSort(plain))
	require.NoError(t, err)
	require.Equal(t, int64(7), gotPlain.RowID)
	require.Len(t, gotPlain.Values, 2)
	require.Equal(t, byte(0), gotPlain.Values[1].Subtype)

	withSub := &Row{RowID: 9, Values: []format.Value{
		{Kind: format.ValueInt, Int: 1},
		{Kind: format.ValueText, Bytes: []byte(`{"a":1}`), Subtype: format.JSONSubtype},
		{Kind: format.ValueText, Bytes: []byte("normal")},
	}}
	gotSub, err := decodeRowFromSort(encodeRowForSort(withSub))
	require.NoError(t, err)
	require.Equal(t, int64(9), gotSub.RowID)
	require.Len(t, gotSub.Values, 3)
	require.Equal(t, byte(format.JSONSubtype), gotSub.Values[1].Subtype)
	require.Equal(t, byte(0), gotSub.Values[2].Subtype)

	// Force exec.Sort past sortMemLimit (2 MiB) across equal keys with JSONSubtype.
	bigPad := bytes.Repeat([]byte("x"), 220*1024)
	var rows []*Row
	for i := 0; i < 12; i++ {
		sub := byte(0)
		if i%2 == 0 {
			sub = format.JSONSubtype
		}
		rows = append(rows, &Row{
			RowID: int64(i + 1),
			Values: []format.Value{
				{Kind: format.ValueInt, Int: int64(i % 2)},
				{Kind: format.ValueInt, Int: int64(i)},
				{Kind: format.ValueText, Bytes: []byte(`{"idx":1}`), Subtype: sub},
				{Kind: format.ValueBlob, Bytes: bigPad},
			},
		})
	}
	op := &Sort{
		Child: NewValuesScan(rows, []string{"k", "seq", "j", "pad"}),
		Keys: []SortKey{{
			Eval: func(r *Row, _ *EvalContext) (format.Value, error) { return r.Values[0], nil },
		}},
	}
	require.NoError(t, op.Open(ctx))
	defer op.Close(ctx)
	var got []*Row
	for {
		r, err := op.Next(ctx)
		require.NoError(t, err)
		if r == nil {
			break
		}
		got = append(got, r)
	}
	require.True(t, op.spilled, "expected exec.Sort to spill to disk")
	require.Len(t, got, 12)
	wantSeq := []int64{0, 2, 4, 6, 8, 10, 1, 3, 5, 7, 9, 11}
	for i, r := range got {
		require.Equal(t, wantSeq[i], r.Values[1].Int)
		wantSub := byte(0)
		if wantSeq[i]%2 == 0 {
			wantSub = format.JSONSubtype
		}
		require.Equal(t, wantSub, r.Values[2].Subtype)
	}
}
