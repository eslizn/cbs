package driver

// White-box gap tests (task 52) for driver-internal pure helpers: DSN
// parsing, path/region inference, expression structural equality, slot
// walkers, param counting, partial-index determinism and column binding.

import (
	"net/url"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/vtab"
)

func litInt(v int64) ast.Expr {
	return &ast.Literal{Kind: ast.LitInt, Int: v, Raw: "1"}
}

func TestInternal_RowsColumnsAndVtabPadding(t *testing.T) {
	rows := &Rows{cols: []string{"a", "b"}}
	if got := rows.Columns(); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("Columns = %#v", got)
	}
	table := &analyzer.Table{Columns: []analyzer.Column{{Name: "a"}, {Name: "b"}, {Name: "c"}}}
	row := padVtabRow(table, &vtab.Row{RowID: 7, Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("value")}}})
	if len(row.Values) != 4 || row.Values[0].Kind != format.ValueText || row.Values[1].Kind != format.ValueNull || row.Values[2].Kind != format.ValueNull || row.Values[3].Int != 7 {
		t.Fatalf("padVtabRow = %#v", row.Values)
	}
	if got := quoteIdent(`a"b`); got != `"a""b"` {
		t.Fatalf("quoteIdent = %q", got)
	}
	if maxInt(7, 3) != 7 || maxInt(3, 7) != 7 {
		t.Fatal("maxInt did not select the larger operand")
	}
}

func TestInternal_CTASTypeNames(t *testing.T) {
	cases := []struct {
		affinity analyzer.Affinity
		want     string
	}{
		{analyzer.AffinityText, "TEXT"},
		{analyzer.AffinityInteger, "INT"},
		{analyzer.AffinityReal, "REAL"},
		{analyzer.AffinityNumeric, "NUM"},
		{analyzer.AffinityBlob, ""},
	}
	for _, test := range cases {
		if got := ctasTypeName(test.affinity); got != test.want {
			t.Fatalf("ctasTypeName(%q) = %q, want %q", test.affinity, got, test.want)
		}
	}
}
func litStr(s string) ast.Expr {
	return &ast.Literal{Kind: ast.LitString, Str: s}
}
func colRef(name string, slot int) ast.Expr {
	return &ast.ColumnRef{Column: name, Resolved: &ast.ResolvedColumn{ColIndex: slot, SlotIndex: slot, Name: name}}
}

func TestInternal_DSNHelpers(t *testing.T) {
	// splitPathFirstSegment
	cases := []struct{ in, first, rest string }{
		{"/bucket/prefix/a", "bucket", "prefix/a"},
		{"/bucket", "bucket", ""},
		{"/", "", ""},
		{"", "", ""},
	}
	for _, c := range cases {
		f, r := splitPathFirstSegment(c.in)
		if f != c.first || r != c.rest {
			t.Errorf("splitPathFirstSegment(%q) = (%q, %q), want (%q, %q)", c.in, f, r, c.first, c.rest)
		}
	}
	// inferRegion
	if got := inferRegion("s3.us-east-1.amazonaws.com", url.Values{}); got != "us-east-1" {
		t.Errorf("inferRegion amazonaws = %q", got)
	}
	if got := inferRegion("minio.local:9000", url.Values{"region": {"eu-west-1"}}); got != "eu-west-1" {
		t.Errorf("inferRegion qparam = %q", got)
	}
	if got := inferRegion("minio.local:9000", url.Values{}); got != "" {
		t.Errorf("inferRegion minio = %q", got)
	}
	if got := inferRegion("s3.amazonaws.com", url.Values{}); got != "" {
		t.Errorf("inferRegion bare = %q", got)
	}
	// validateMode
	if err := validateMode("ro"); err != nil {
		t.Errorf("validateMode ro: %v", err)
	}
	if err := validateMode("rw"); err != nil {
		t.Errorf("validateMode rw: %v", err)
	}
	if err := validateMode("weird"); err == nil {
		t.Error("validateMode weird accepted")
	}
	// parseNewS3 success
	d := &DSN{IsCBS: true, DB: "app.db", Mode: "rw"}
	u, err := url.Parse("s3://key:secret@s3.us-west-2.amazonaws.com/bucket/prefix?path_style=1&cache_dir=/tmp/c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseNewS3(d, u, u.Query()); err != nil {
		t.Fatalf("parseNewS3: %v", err)
	}
	if d.Endpoint != "s3.us-west-2.amazonaws.com" || d.Bucket != "bucket" || d.KeyPrefix != "prefix" ||
		!d.UsePathStyle || d.CacheDir != "/tmp/c" || d.AWSAccessKeyID != "key" || d.AWSSecretKey != "secret" {
		t.Errorf("parseNewS3 fields wrong: %+v", d)
	}
	// s3 without bucket -> error
	u2, _ := url.Parse("s3://host/")
	if _, err := parseNewS3(&DSN{DB: "x"}, u2, u2.Query()); err == nil {
		t.Error("parseNewS3 without bucket accepted")
	}
	// s3 without db -> error
	u3, _ := url.Parse("s3://host/bucket")
	if _, err := parseNewS3(&DSN{}, u3, u3.Query()); err == nil {
		t.Error("parseNewS3 without db accepted")
	}
	// parseNewDSN fs backend without path -> error
	u4, _ := url.Parse("s3:///")
	if _, err := parseNewDSN(&DSN{Mode: "rw"}, u4, u4.Query()); err == nil {
		t.Error("parseNewDSN empty path accepted")
	}
}

func TestInternal_DSNParse(t *testing.T) {
	if _, err := ParseDSN(":memory:"); err != nil {
		t.Fatalf("ParseDSN :memory:: %v", err)
	}
	if _, err := ParseDSN("C:/data/app.db?mode=ro"); err != nil {
		t.Fatalf("ParseDSN local ro: %v", err)
	}
	if d, err := ParseDSN("C:/data/app.db?mode=rwc"); err != nil || d.Mode != "rwc" {
		t.Fatalf("ParseDSN local rwc: d=%+v err=%v", d, err)
	}
	if _, err := ParseDSN("s3:///C:/container?db=app.db&mode=rw"); err != nil {
		t.Fatalf("ParseDSN fs container: %v", err)
	}
	if d, err := ParseDSN("s3:///tmp/container?db=app.db&mode=rwc"); err != nil || d.Mode != "rwc" {
		t.Fatalf("ParseDSN CBS rwc: d=%+v err=%v", d, err)
	}
	if _, err := ParseDSN("s3://host/bucket?db=x"); err != nil {
		t.Fatalf("ParseDSN s3: %v", err)
	}
	if _, err := ParseDSN("C:/x.db?mode=bad"); err == nil {
		t.Error("ParseDSN bad mode accepted")
	}
	if _, err := ParseDSN("s3:///C:/container?mode=rw"); err == nil {
		t.Error("ParseDSN fs container without db accepted")
	}
}

func TestInternal_ExprStructuralEqual(t *testing.T) {
	if !exprStructurallyEqual(nil, nil) {
		t.Error("nil == nil")
	}
	if exprStructurallyEqual(nil, litInt(1)) {
		t.Error("nil != lit")
	}
	if !exprStructurallyEqual(litInt(1), litInt(1)) {
		t.Error("lit equal")
	}
	if exprStructurallyEqual(litInt(1), litInt(2)) {
		t.Error("lit diff")
	}
	if exprStructurallyEqual(litInt(1), litStr("1")) {
		t.Error("lit kind diff")
	}
	if !exprStructurallyEqual(&ast.ColumnRef{Column: "A"}, &ast.ColumnRef{Column: "a"}) {
		t.Error("column case-insensitive equal")
	}
	if exprStructurallyEqual(&ast.ColumnRef{Column: "A"}, &ast.ColumnRef{Column: "B"}) {
		t.Error("column diff")
	}
	if exprStructurallyEqual(&ast.ColumnRef{Column: "A"}, litInt(1)) {
		t.Error("column vs lit")
	}
	if !exprStructurallyEqual(&ast.ParenExpr{Expr: litInt(1)}, litInt(1)) {
		t.Error("paren LHS unwrap")
	}
	if !exprStructurallyEqual(litInt(1), &ast.ParenExpr{Expr: litInt(1)}) {
		t.Error("paren RHS unwrap")
	}
	if !exprStructurallyEqual(
		&ast.BinaryOp{Op: "=", Left: litInt(1), Right: litInt(2)},
		&ast.BinaryOp{Op: "=", Left: litInt(2), Right: litInt(1)}) {
		t.Error("= commute")
	}
	if exprStructurallyEqual(
		&ast.BinaryOp{Op: "-", Left: litInt(1), Right: litInt(2)},
		&ast.BinaryOp{Op: "-", Left: litInt(2), Right: litInt(1)}) {
		t.Error("- must not commute")
	}
	if !exprStructurallyEqual(
		&ast.UnaryOp{Op: "-", Expr: litInt(1)},
		&ast.UnaryOp{Op: "-", Expr: litInt(1)}) {
		t.Error("unary equal")
	}
	if exprStructurallyEqual(litInt(1), &ast.UnaryOp{Op: "-", Expr: litInt(1)}) {
		t.Error("lit vs unary")
	}
}

func TestInternal_SlotWalkers(t *testing.T) {
	inner := colRef("a", 2)
	innerL := colRef("a", 0)
	// exprSlotBelow: every ref slot < base
	base := 2
	exprs := []struct {
		e    ast.Expr
		want bool
	}{
		{nil, true},
		{litInt(1), true},
		{&ast.Param{Index: 1}, true},
		{innerL, true},
		{inner, false},
		{&ast.UnaryOp{Op: "-", Expr: innerL}, true},
		{&ast.UnaryOp{Op: "-", Expr: inner}, false},
		{&ast.BinaryOp{Op: "+", Left: innerL, Right: innerL}, true},
		{&ast.BinaryOp{Op: "+", Left: innerL, Right: inner}, false},
		{&ast.IsNullExpr{Expr: innerL}, true},
		{&ast.IsNullExpr{Expr: inner}, false},
		{&ast.InListExpr{Expr: innerL, Values: []ast.Expr{litInt(1), innerL}}, true},
		{&ast.InListExpr{Expr: innerL, Values: []ast.Expr{inner}}, false},
		{&ast.InListExpr{Expr: inner, Values: []ast.Expr{litInt(1)}}, false},
		{&ast.LikeExpr{Expr: innerL, Pattern: innerL}, true},
		{&ast.LikeExpr{Expr: innerL, Pattern: inner}, false},
		{&ast.ParenExpr{Expr: innerL}, true},
		{&ast.ParenExpr{Expr: inner}, false},
		{&ast.FuncCall{Name: "LOWER", Args: []ast.Expr{innerL}}, true},
		{&ast.FuncCall{Name: "LOWER", Args: []ast.Expr{inner}}, false},
		{&ast.IsDistinctFromExpr{Left: innerL, Right: innerL}, false},
	}
	for i, c := range exprs {
		if got := exprSlotBelow(c.e, base); got != c.want {
			t.Errorf("exprSlotBelow[%d] = %v, want %v (%#v)", i, got, c.want, c.e)
		}
	}
	// noColumnRefs
	col0 := colRef("x", 0)
	nocrs := []struct {
		e    ast.Expr
		want bool
	}{
		{nil, true},
		{litInt(1), true},
		{&ast.Param{Index: 1}, true},
		{col0, false},
		{&ast.UnaryOp{Op: "-", Expr: litInt(1)}, true},
		{&ast.UnaryOp{Op: "-", Expr: col0}, false},
		{&ast.BinaryOp{Op: "+", Left: litInt(1), Right: litInt(2)}, true},
		{&ast.BinaryOp{Op: "+", Left: col0, Right: litInt(2)}, false},
		{&ast.IsNullExpr{Expr: litInt(1)}, true},
		{&ast.InListExpr{Expr: litInt(1), Values: []ast.Expr{litInt(2)}}, true},
		{&ast.InListExpr{Expr: col0, Values: []ast.Expr{litInt(2)}}, false},
		{&ast.LikeExpr{Expr: litInt(1), Pattern: litInt(2)}, true},
		{&ast.LikeExpr{Expr: litInt(1), Pattern: col0}, false},
		{&ast.ParenExpr{Expr: litInt(1)}, true},
		{&ast.FuncCall{Name: "ABS", Args: []ast.Expr{litInt(1)}}, true},
		{&ast.FuncCall{Name: "ABS", Args: []ast.Expr{col0}}, false},
	}
	for i, c := range nocrs {
		if got := noColumnRefs(c.e); got != c.want {
			t.Errorf("noColumnRefs[%d] = %v, want %v (%#v)", i, got, c.want, c.e)
		}
	}
}

func TestInternal_ParamCount(t *testing.T) {
	cases := []struct {
		e    ast.Expr
		want int
	}{
		{nil, 0},
		{&ast.Param{Index: 3}, 3},
		{&ast.UnaryOp{Op: "-", Expr: &ast.Param{Index: 1}}, 1},
		{&ast.BinaryOp{Op: "+", Left: &ast.Param{Index: 2}, Right: &ast.Param{Index: 5}}, 5},
		{&ast.IsNullExpr{Expr: &ast.Param{Index: 4}}, 4},
		{&ast.InListExpr{Expr: &ast.Param{Index: 1}, Values: []ast.Expr{&ast.Param{Index: 6}}}, 6},
		{&ast.LikeExpr{Expr: &ast.Param{Index: 2}, Pattern: &ast.Param{Index: 7}}, 7},
		{&ast.ParenExpr{Expr: &ast.Param{Index: 9}}, 9},
		{&ast.FuncCall{Name: "ABS", Args: []ast.Expr{&ast.Param{Index: 8}}}, 8},
		{&ast.CaseExpr{CaseExpr: &ast.Param{Index: 1}, Whens: []ast.CaseWhen{{When: &ast.Param{Index: 2}, Then: &ast.Param{Index: 3}}}, Else: &ast.Param{Index: 4}}, 4},
		{&ast.IsDistinctFromExpr{Left: &ast.Param{Index: 1}, Right: &ast.Param{Index: 2}}, 2},
		{&ast.BetweenExpr{Expr: &ast.Param{Index: 1}, Lower: &ast.Param{Index: 2}, Upper: &ast.Param{Index: 3}}, 3},
	}
	for i, c := range cases {
		if got := countExprParams(c.e); got != c.want {
			t.Errorf("countExprParams[%d] = %d, want %d", i, got, c.want)
		}
	}
	ins := &ast.InsertStmt{Rows: [][]ast.Expr{{&ast.Param{Index: 1}, &ast.Param{Index: 2}}}}
	if got := countInsertParams(ins); got != 2 {
		t.Errorf("countInsertParams rows = %d", got)
	}
	insSel := &ast.InsertStmt{Select: &ast.SelectStmt{}} // empty select: countParams=0
	if got := countInsertParams(insSel); got != 0 {
		t.Errorf("countInsertParams select = %d", got)
	}
	upd := &ast.UpdateStmt{Sets: []ast.UpdateSet{{Column: "a", Value: &ast.Param{Index: 2}}}, Where: &ast.Param{Index: 4}}
	if got := countUpdateParams(upd); got != 4 {
		t.Errorf("countUpdateParams = %d", got)
	}
}

func TestInternal_PartialIndexDeterminism(t *testing.T) {
	col0 := colRef("a", 0)
	det := []ast.Expr{
		litInt(1),
		col0,
		&ast.UnaryOp{Op: "-", Expr: litInt(1)},
		&ast.BinaryOp{Op: "+", Left: col0, Right: litInt(1)},
		&ast.IsNullExpr{Expr: col0},
		&ast.IsDistinctFromExpr{Left: col0, Right: litInt(1)},
		&ast.InListExpr{Expr: col0, Values: []ast.Expr{litInt(1)}},
		&ast.BetweenExpr{Expr: col0, Lower: litInt(1), Upper: litInt(2)},
		&ast.LikeExpr{Expr: col0, Pattern: litStr("x%")},
		&ast.ParenExpr{Expr: col0},
		&ast.CaseExpr{CaseExpr: col0, Whens: []ast.CaseWhen{{When: col0, Then: litInt(1)}}},
		&ast.FuncCall{Name: "ABS", Args: []ast.Expr{col0}},
	}
	for i, e := range det {
		if !partialIndexPredicateIsDeterministic(e) {
			t.Errorf("deterministic[%d] rejected: %#v", i, e)
		}
	}
	nondet := []ast.Expr{
		&ast.Param{Index: 1},
		&ast.SubqueryExpr{},
		&ast.ExistsExpr{},
		&ast.InSubqueryExpr{},
		&ast.MatchExpr{},
		&ast.FuncCall{Name: "RANDOM"},
		&ast.FuncCall{Name: "ABS", Over: &ast.OverClause{}},
		&ast.FuncCall{Name: "ABS", Filter: litInt(1)},
	}
	for i, e := range nondet {
		if partialIndexPredicateIsDeterministic(e) {
			t.Errorf("non-deterministic[%d] accepted: %#v", i, e)
		}
	}
}

func TestInternal_BindExprColumns(t *testing.T) {
	tbl := &analyzer.Table{RootPage: 2, Columns: []analyzer.Column{
		{Name: "a", Affinity: analyzer.AffinityInteger},
		{Name: "b", Affinity: analyzer.AffinityText},
	}}
	exprs := []ast.Expr{
		nil,
		litInt(1),
		&ast.Param{Index: 1},
		&ast.ColumnRef{Column: "a"},
		&ast.ColumnRef{Column: "rowid"},
		&ast.ColumnRef{Column: "oid"},
		&ast.ColumnRef{Column: "_rowid_"},
		&ast.ColumnRef{Column: "missing"},
		&ast.UnaryOp{Op: "-", Expr: &ast.ColumnRef{Column: "a"}},
		&ast.BinaryOp{Op: "+", Left: &ast.ColumnRef{Column: "a"}, Right: litInt(1)},
		&ast.IsNullExpr{Expr: &ast.ColumnRef{Column: "a"}},
		&ast.InListExpr{Expr: &ast.ColumnRef{Column: "a"}, Values: []ast.Expr{litInt(1)}},
		&ast.LikeExpr{Expr: &ast.ColumnRef{Column: "b"}, Pattern: litStr("x%")},
		&ast.ParenExpr{Expr: &ast.ColumnRef{Column: "a"}},
		&ast.FuncCall{Name: "ABS", Args: []ast.Expr{&ast.ColumnRef{Column: "a"}}},
	}
	for _, e := range exprs {
		err := bindExprColumns(e, tbl)
		if cr, ok := e.(*ast.ColumnRef); ok && cr.Column == "missing" {
			if err == nil {
				t.Error("missing column should error")
			}
			continue
		}
		if err != nil {
			t.Errorf("bindExprColumns(%#v): %v", e, err)
		}
	}
}

// TestInternal_BindExprColumns_DeepErrors drives bindExprColumns error
// branches with a missing column nested in every expression node type.
func TestInternal_BindExprColumns_DeepErrors(t *testing.T) {
	tbl := &analyzer.Table{RootPage: 2, Columns: []analyzer.Column{
		{Name: "a", Affinity: analyzer.AffinityInteger},
	}}
	col := func(name string) ast.Expr { return &ast.ColumnRef{Column: name} }
	missing := "zzz"
	bad := func() ast.Expr { return col(missing) }
	cases := []ast.Expr{
		&ast.IsDistinctFromExpr{Left: bad(), Right: col("a")},
		&ast.IsDistinctFromExpr{Left: col("a"), Right: bad()},
		&ast.BinaryOp{Op: "+", Left: bad(), Right: col("a")},
		&ast.BinaryOp{Op: "+", Left: col("a"), Right: bad()},
		&ast.FuncCall{Name: "ABS", Args: []ast.Expr{bad()}},
		&ast.FuncCall{Name: "ABS", Filter: bad()},
		&ast.CaseExpr{CaseExpr: bad()},
		&ast.CaseExpr{Whens: []ast.CaseWhen{{When: bad(), Then: col("a")}}},
		&ast.CaseExpr{Whens: []ast.CaseWhen{{When: col("a"), Then: bad()}}},
		&ast.CaseExpr{Else: bad()},
		&ast.IsNullExpr{Expr: bad()},
		&ast.InListExpr{Expr: bad()},
		&ast.InListExpr{Expr: col("a"), Values: []ast.Expr{bad()}},
		&ast.BetweenExpr{Expr: bad()},
		&ast.BetweenExpr{Expr: col("a"), Lower: bad()},
		&ast.BetweenExpr{Expr: col("a"), Lower: col("a"), Upper: bad()},
		&ast.LikeExpr{Expr: bad()},
		&ast.LikeExpr{Expr: col("a"), Pattern: bad()},
		&ast.LikeExpr{Expr: col("a"), Pattern: col("a"), Escape: bad()},
		&ast.ParenExpr{Expr: bad()},
		&ast.InSubqueryExpr{Expr: bad()},
		&ast.CollateExpr{Expr: bad()},
		&ast.MatchExpr{Expr: bad(), Pattern: col("a")},
		&ast.MatchExpr{Expr: col("a"), Pattern: bad()},
		&ast.RowExpr{Values: []ast.Expr{bad()}},
	}
	for i, e := range cases {
		if err := bindExprColumns(e, tbl); err == nil {
			t.Errorf("bindExprColumns deep error case %d (%T) accepted", i, e)
		}
	}
	// Success paths that also resolve rowid aliases.
	okCases := []ast.Expr{
		&ast.IsDistinctFromExpr{Left: col("a"), Right: col("a")},
		&ast.BinaryOp{Op: "+", Left: col("rowid"), Right: col("a")},
		&ast.FuncCall{Name: "ABS", Args: []ast.Expr{col("a")}},
		&ast.CaseExpr{CaseExpr: col("a"), Whens: []ast.CaseWhen{{When: col("a"), Then: col("a")}}, Else: col("a")},
		&ast.InListExpr{Expr: col("a"), Values: []ast.Expr{col("a")}},
		&ast.BetweenExpr{Expr: col("a"), Lower: col("a"), Upper: col("a")},
		&ast.LikeExpr{Expr: col("a"), Pattern: col("a")},
		&ast.ParenExpr{Expr: col("a")},
		&ast.CollateExpr{Expr: col("a")},
		&ast.RowExpr{Values: []ast.Expr{col("a")}},
	}
	for i, e := range okCases {
		if err := bindExprColumns(e, tbl); err != nil {
			t.Errorf("bindExprColumns ok case %d (%T): %v", i, e, err)
		}
	}
	if cr := (&ast.ColumnRef{Column: "rowid"}); bindExprColumns(cr, tbl) == nil && cr.Resolved == nil {
		t.Error("rowid binding left Resolved nil")
	}
}

// TestInternal_CountWalk drives countWalkSelect/countWalkQuery across
// compound statements, WITH CTEs and recursive CTEs.
func TestInternal_CountWalk(t *testing.T) {
	count := func(walker func(ast.Expr), q ast.Query, max *int) {
		countWalkQuery(walker, q, max)
	}
	sel := &ast.SelectStmt{Cols: []ast.ResultCol{{Expr: litInt(1)}}}
	un := &ast.UnionStmt{Left: &ast.UnionStmt{Left: &ast.UnionStmt{Right: sel}, Right: sel, Op: "UNION"}, Right: sel, Op: "UNION ALL"}
	if members, _ := un.Members(); len(members) != 3 {
		t.Fatalf("UnionStmt.Members len = %d", len(members))
	}
	max := 0
	count(func(ast.Expr) { max++ }, un, &max)
	// Recursive CTE: base + recursive members.
	rec := &ast.SelectStmt{Cols: []ast.ResultCol{{Expr: litInt(1)}}}
	with := &ast.SelectStmt{
		Cols: []ast.ResultCol{{Expr: litInt(1)}},
		With: &ast.WithClause{CTEs: []ast.CTE{{
			Query:          sel,
			RecursiveQuery: rec,
		}}},
	}
	max = 0
	count(func(ast.Expr) { max++ }, with, &max)
	if max == 0 {
		t.Error("countWalkQuery with CTE walked nothing")
	}
	u := &ast.UnionStmt{Left: &ast.UnionStmt{Right: sel}, Right: sel, Op: "EXCEPT", OrderBy: []ast.OrderTerm{{Expr: litInt(1)}}, Limit: litInt(1), Offset: litInt(0)}
	if members, _ := u.Members(); len(members) != 2 {
		t.Fatalf("UnionStmt.Members len = %d", len(members))
	}
	max = 0
	count(func(ast.Expr) { max++ }, u, &max)
}

// TestInternal_CTASUniqueName drives ctasUniqueName suffix stripping.
func TestInternal_CTASUniqueName(t *testing.T) {
	seen := map[string]bool{}
	if got := ctasUniqueName("x", seen); got != "x" {
		t.Errorf("first = %q", got)
	}
	if got := ctasUniqueName("x", seen); got != "x:1" {
		t.Errorf("second = %q", got)
	}
	if got := ctasUniqueName("x:1", seen); got != "x:2" {
		t.Errorf("x:1 -> %q", got)
	}
	if got := ctasUniqueName("X", seen); got == "X" {
		t.Error("case-insensitive dedup failed")
	}
	seen2 := map[string]bool{}
	_ = ctasUniqueName("y", seen2)
	_ = ctasUniqueName("y", seen2)
	_ = ctasUniqueName("y", seen2)
	_ = ctasUniqueName("y", seen2)
	if got := ctasUniqueName("y:3", seen2); got != "y:4" {
		t.Errorf("y:3 -> %q", got)
	}
}

// TestInternal_ReturningCompile drives compileReturningExprs star,
// column and expression result columns.
func TestInternal_ReturningCompile(t *testing.T) {
	tbl := &analyzer.Table{Columns: []analyzer.Column{
		{Name: "a", Affinity: analyzer.AffinityInteger},
		{Name: "b", Affinity: analyzer.AffinityText},
	}}
	returning := []ast.ResultCol{
		{Star: true},
		{Expr: &ast.ColumnRef{Column: "a"}},
		{Expr: &ast.ColumnRef{Column: "a"}, Alias: "aa"},
		{Expr: &ast.BinaryOp{Op: "+", Left: &ast.ColumnRef{Column: "a"}, Right: litInt(1)}},
	}
	exprs, err := compileReturningExprs(tbl, returning)
	if err != nil {
		t.Fatalf("compileReturningExprs: %v", err)
	}
	if len(exprs) != 5 {
		t.Errorf("exprs len = %d, want 5", len(exprs))
	}
	// Expression result columns are bound and compiled; unresolved columns
	// must fail.
	bad := []ast.ResultCol{{Expr: &ast.BinaryOp{Op: "+", Left: &ast.ColumnRef{Column: "nope"}, Right: litInt(1)}}}
	if _, err := compileReturningExprs(tbl, bad); err == nil {
		t.Error("compileReturningExprs accepted missing column")
	}
}
