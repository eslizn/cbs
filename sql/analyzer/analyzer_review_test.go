package analyzer

import (
	"testing"

	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/parser"
	"github.com/stretchr/testify/require"
)

func parseSelectOrQuery(t *testing.T, sql string) ast.Stmt {
	t.Helper()
	sts, err := parser.Parse(sql)
	require.NoError(t, err, sql)
	require.Len(t, sts, 1)
	return sts[0]
}

func TestAnalyzer_ReviewEdgePaths(t *testing.T) {
	cat := NewCatalog()
	t1 := &Table{
		Name:     "t1",
		RootPage: 2,
		Columns: []Column{
			{Name: "id", DeclType: "INTEGER", Affinity: AffinityInteger, PrimaryKey: true},
			{Name: "a", Affinity: AffinityInteger},
			{Name: "b", Affinity: AffinityText, Collation: "NOCASE"},
		},
		HiddenColumns: []Column{{Name: "rank", Affinity: AffinityReal}},
		Indexes:       []*Index{{Name: "idx_t1", Table: "t1", Columns: []int{1}}},
	}
	t2 := &Table{
		Name:     "t2",
		RootPage: 3,
		Columns: []Column{
			{Name: "c", Affinity: AffinityInteger},
			{Name: "d", Affinity: AffinityText},
		},
		HiddenColumns: []Column{{Name: "rank", Affinity: AffinityReal}},
	}
	cat.AddTable(t1)
	cat.AddTable(t2)

	// Temp table with index -> RemoveIndex removes from TempTables.
	tempT := &Table{
		Name:    "tt",
		Columns: []Column{{Name: "x", Affinity: AffinityInteger}},
		Indexes: []*Index{{Name: "idx_tt", Table: "tt", Columns: []int{0}}},
	}
	cat.AddTempTable(tempT)
	cat.RemoveIndex("idx_tt")
	require.Empty(t, tempT.Indexes)

	// Views: main view, temp view, circular views.
	vStmt := parseSelectOrQuery(t, "SELECT a FROM t1")
	cat.AddView(&View{Name: "mv", Stmt: vStmt})
	cat.AddTempView(&View{Name: "tv", Stmt: vStmt})
	cat.AddView(&View{Name: "cyc1", Stmt: parseSelectOrQuery(t, "SELECT * FROM cyc2")})
	cat.AddView(&View{Name: "cyc2", Stmt: parseSelectOrQuery(t, "SELECT * FROM cyc1")})

	// Attached DB.
	att := NewCatalog()
	att.AddTable(&Table{Name: "at", Columns: []Column{{Name: "k", Affinity: AffinityInteger}}})
	cat.AttachedDBs = map[string]*Catalog{"att": att}

	// 1. Parenthesized join alias star expansion: SELECT x.* FROM (t1 JOIN t2) AS x.
	st := parseSelectOrQuery(t, "SELECT x.* FROM (t1 JOIN t2) AS x")
	a, err := AnalyzeQuery(st, cat)
	require.NoError(t, err)
	require.Len(t, a.OutputCols, 5)

	// 2. GROUP BY / ORDER BY ordinals, aliases, COLLATE aliases, and errors.
	for _, sql := range []string{
		"SELECT a + 1 AS k, count(*) FROM t1 GROUP BY 1",
		"SELECT a + 1 AS k, count(*) FROM t1 GROUP BY k",
		"SELECT b AS k, count(*) FROM t1 GROUP BY k COLLATE NOCASE",
		"SELECT a + 1 AS k FROM t1 ORDER BY k",
		"SELECT b AS k FROM t1 ORDER BY k COLLATE NOCASE",
		"WITH c AS (SELECT x FROM tt) SELECT * FROM c",
		"SELECT * FROM temp.tt",
		"SELECT * FROM temp.tv",
		"SELECT * FROM main.mv",
		"SELECT * FROM t1 JOIN t2 ON t1.a IN (SELECT c FROM t2)",
		"SELECT a FROM t1 UNION SELECT c FROM t2 ORDER BY a",
		"SELECT a FROM t1 WHERE EXISTS (SELECT 1 FROM t2 WHERE c = rank)",
		"SELECT a FROM t1 WHERE EXISTS (SELECT 1 FROM t2 WHERE c = rowid)",
		"SELECT sum(a) OVER (ORDER BY count(*)) FROM t1",
	} {
		_, err := AnalyzeQuery(parseSelectOrQuery(t, sql), cat)
		require.NoError(t, err, sql)
	}

	// 3. Expected analyzer errors.
	badSQL := []string{
		"SELECT a FROM t1 GROUP BY 0",
		"SELECT a FROM t1 GROUP BY t1.nonexistent",
		"SELECT a FROM t1 GROUP BY nonexistent",
		"SELECT a FROM t1 ORDER BY nonexistent",
		"SELECT a FROM t1 UNION SELECT nope FROM t2",
		"SELECT a FROM t1 UNION SELECT c FROM t2 ORDER BY nope",
		"WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT 1, 2 FROM r) SELECT * FROM r",
		"SELECT * FROM cyc1",
		"SELECT * FROM att.missing",
		"SELECT * FROM temp.cyc1",
		// Aggregate in WHERE / window in MATCH / window in HAVING.
		"SELECT a FROM t1 WHERE a IN (count(*), 1)",
		"SELECT a FROM t1 WHERE CASE WHEN count(*) > 0 THEN 1 ELSE 0 END",
		"SELECT a FROM t1 WHERE (b MATCH row_number() OVER ())",
		"SELECT a FROM t1 GROUP BY row_number() OVER ()",
		"SELECT a FROM t1 GROUP BY (a + 1) HAVING a IN (row_number() OVER ())",
	}
	for _, sql := range badSQL {
		_, err := AnalyzeQuery(parseSelectOrQuery(t, sql), cat)
		require.Error(t, err, sql)
	}

	// 3b. Direct AnalyzeOuter tests for outer hidden columns and outer rowid (unique + ambiguous + no-FROM).
	singleOuter := &OuterScope{Sources: []*Table{t1}, Aliases: []string{"t1"}, Offsets: []int{0}}
	_, err = AnalyzeOuter(parseSelectOrQuery(t, "SELECT rank, rowid").(*ast.SelectStmt), cat, singleOuter)
	require.NoError(t, err)
	bothOuter := &OuterScope{Sources: []*Table{t1, t2}, Aliases: []string{"t1", "t2"}, Offsets: []int{0, 5}}
	_, err = AnalyzeOuter(parseSelectOrQuery(t, "SELECT rank").(*ast.SelectStmt), cat, bothOuter)
	require.ErrorIs(t, err, ErrAmbiguous)
	_, err = AnalyzeOuter(parseSelectOrQuery(t, "SELECT rowid").(*ast.SelectStmt), cat, bothOuter)
	require.ErrorIs(t, err, ErrAmbiguous)

	// 4. Direct helper coverage: ordinalSuffix (11/12/13), matchOutputAlias,
	//    exprHasWindow / exprHasAggregate shapes, and exprSQLText shapes.
	require.Equal(t, "th", ordinalSuffix(11))
	require.Equal(t, "th", ordinalSuffix(12))
	require.Equal(t, "th", ordinalSuffix(13))
	require.Nil(t, matchOutputAlias(&ast.ColumnRef{Table: "t", Column: "a"}, nil))
	require.Nil(t, matchOutputAlias(&ast.Literal{Kind: ast.LitInt}, nil))

	win := &ast.FuncCall{Name: "row_number", Over: &ast.OverClause{}}
	agg := &ast.FuncCall{Name: "count", Star: true}
	lit := &ast.Literal{Kind: ast.LitInt, Int: 1}
	require.True(t, exprHasWindow(&ast.InListExpr{Expr: win}))
	require.True(t, exprHasWindow(&ast.InListExpr{Expr: lit, Values: []ast.Expr{win}}))
	require.True(t, exprHasWindow(&ast.CaseExpr{CaseExpr: win}))
	require.True(t, exprHasWindow(&ast.CaseExpr{Whens: []ast.CaseWhen{{When: win, Then: lit}}}))
	require.True(t, exprHasWindow(&ast.CaseExpr{Else: win}))
	require.True(t, exprHasWindow(&ast.MatchExpr{Expr: lit, Pattern: win}))
	require.True(t, exprHasWindow(&ast.RowExpr{Values: []ast.Expr{win}}))
	require.True(t, exprHasWindow(&ast.FuncCall{Name: "abs", Args: []ast.Expr{win}}))
	require.True(t, exprHasWindow(&ast.FuncCall{Name: "count", Filter: win}))
	require.True(t, exprHasAggregate(&ast.CaseExpr{CaseExpr: agg}))
	require.True(t, exprHasAggregate(&ast.CaseExpr{Else: agg}))
	require.True(t, exprHasAggregate(&ast.FuncCall{Name: "abs", Filter: agg}))
	require.True(t, exprHasAggregate(&ast.FuncCall{Name: "abs", OrderBy: []ast.OrderTerm{{Expr: agg}}}))

	// exprSQLText shapes including named/positional params, MatchExpr, window OVER, and unsupported inner exprs.
	unsup := &ast.SubqueryExpr{}
	require.Equal(t, ":p", exprSQLText(&ast.Param{Name: "p"}))
	require.Equal(t, "?", exprSQLText(&ast.Param{}))
	require.Equal(t, "", exprSQLText(&ast.UnaryOp{Op: "-", Expr: unsup}))
	require.Equal(t, "", exprSQLText(&ast.BinaryOp{Op: "+", Left: unsup, Right: lit}))
	require.Equal(t, "", exprSQLText(&ast.ParenExpr{Expr: unsup}))
	require.Equal(t, "", exprSQLText(&ast.IsNullExpr{Expr: unsup}))
	require.Equal(t, "", exprSQLText(&ast.BetweenExpr{Expr: unsup, Lower: lit, Upper: lit}))
	require.Equal(t, "", exprSQLText(&ast.InListExpr{Expr: unsup}))
	require.Equal(t, "", exprSQLText(&ast.InListExpr{Expr: lit, Values: []ast.Expr{unsup}}))
	require.Equal(t, "", exprSQLText(&ast.LikeExpr{Expr: unsup, Pattern: lit}))
	require.Equal(t, "", exprSQLText(&ast.CollateExpr{Expr: unsup, Name: "NOCASE"}))
	require.Equal(t, "a MATCH b", exprSQLText(&ast.MatchExpr{Expr: &ast.ColumnRef{Column: "a"}, Pattern: &ast.ColumnRef{Column: "b"}}))
	require.Equal(t, "", exprSQLText(&ast.MatchExpr{Expr: unsup, Pattern: lit}))
	require.Equal(t, "", exprSQLText(&ast.FuncCall{Name: "abs", Args: []ast.Expr{unsup}}))
	require.Equal(t, "", exprSQLText(&ast.FuncCall{Name: "count", Filter: unsup}))
	require.NotEmpty(t, exprSQLText(&ast.FuncCall{
		Name: "sum",
		Args: []ast.Expr{&ast.ColumnRef{Column: "a"}},
		Over: &ast.OverClause{
			Base:        "w",
			PartitionBy: []ast.Expr{&ast.ColumnRef{Column: "a"}, &ast.ColumnRef{Column: "b"}},
			OrderBy:     []ast.OrderTerm{{Expr: &ast.ColumnRef{Column: "a"}}, {Expr: &ast.ColumnRef{Column: "b"}}},
		},
	}))
	require.Equal(t, "", exprSQLText(&ast.FuncCall{Name: "sum", Over: &ast.OverClause{PartitionBy: []ast.Expr{unsup}}}))
	require.Equal(t, "", exprSQLText(&ast.FuncCall{Name: "sum", Over: &ast.OverClause{OrderBy: []ast.OrderTerm{{Expr: unsup}}}}))

	// 5. Additional review gap tests: UPDATE FROM join errors, compound ORDER BY expr match,
	//    broken main/temp views, RIGHT/INNER join left error, nested USING errors, window in agg ORDER BY.
	cat.AddView(&View{Name: "bad_mv", Stmt: parseSelectOrQuery(t, "SELECT * FROM dropped_tbl")})
	cat.AddTempView(&View{Name: "bad_tv", Stmt: parseSelectOrQuery(t, "SELECT * FROM dropped_tbl")})
	_, err = AnalyzeQuery(parseSelectOrQuery(t, "SELECT a + 1 FROM t1 UNION SELECT c + 1 FROM t2 ORDER BY a + 1"), cat)
	require.NoError(t, err)
	for _, sql := range []string{
		"SELECT * FROM bad_mv",
		"SELECT * FROM bad_tv",
		"SELECT * FROM main.bad_mv",
		"SELECT * FROM temp.bad_tv",
		"SELECT * FROM missing RIGHT JOIN t1 ON 1 = 1",
		"SELECT * FROM missing JOIN t1 ON 1 = 1",
		"SELECT * FROM (t1 JOIN t2 USING (nope)) JOIN t1 AS t3 ON 1 = 1",
		"SELECT * FROM t1 AS t3 JOIN (t1 JOIN t2 USING (nope)) ON 1 = 1",
	} {
		_, err := AnalyzeQuery(parseSelectOrQuery(t, sql), cat)
		require.Error(t, err, sql)
	}
	_, err = AnalyzeUpdate(parseSelectOrQuery(t, "UPDATE t1 SET a = 1 FROM t2 AS x JOIN t2 AS y USING (nope)").(*ast.UpdateStmt), cat)
	require.Error(t, err)
	_, err = AnalyzeUpdate(parseSelectOrQuery(t, "UPDATE t1 SET a = 1 FROM t2 AS x JOIN t2 AS y ON nope = 1").(*ast.UpdateStmt), cat)
	require.Error(t, err)

	require.True(t, exprHasWindow(&ast.FuncCall{Name: "group_concat", OrderBy: []ast.OrderTerm{{Expr: win}}}))
	require.Equal(t, "", exprSQLText(&ast.RowExpr{Values: []ast.Expr{unsup}}))
	require.Equal(t, "", exprSQLText(&ast.LikeExpr{Expr: lit, Pattern: lit, Escape: unsup}))
	require.Equal(t, "", exprSQLText(&ast.IsDistinctFromExpr{Left: unsup, Right: lit}))
	require.Equal(t, "", exprSQLText(&ast.FuncCall{Name: "group_concat", OrderBy: []ast.OrderTerm{{Expr: unsup}}}))

	// Catalog loader edges: table constraint followed by comma, and EOF inside scanColumnConstraints.
	_, cols, err := ParseCreateTable("CREATE TABLE tc(CHECK(a > 0), a INT)")
	require.NoError(t, err)
	require.Len(t, cols, 1)
	_, _, err = ParseCreateTable("CREATE TABLE eof_tbl(a INT COLLATE NOCASE")
	require.Error(t, err)
}
