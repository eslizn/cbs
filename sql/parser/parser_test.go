package parser

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/sql/ast"
)

func parseOne(t *testing.T, src string) *ast.SelectStmt {
	t.Helper()
	stmts, err := Parse(src)
	require.NoError(t, err)
	require.Len(t, stmts, 1)
	s, ok := stmts[0].(*ast.SelectStmt)
	require.True(t, ok)
	return s
}

func TestParse_BareSelect1(t *testing.T) {
	s := parseOne(t, "SELECT 1")
	require.Len(t, s.Cols, 1)
	require.IsType(t, &ast.Literal{}, s.Cols[0].Expr)
	require.Nil(t, s.From)
	require.Nil(t, s.Where)
	require.Empty(t, s.OrderBy)
	require.Nil(t, s.Limit)
}

func TestParse_StarFromTable(t *testing.T) {
	s := parseOne(t, "SELECT * FROM t")
	require.Len(t, s.Cols, 1)
	require.True(t, s.Cols[0].Star)
	require.NotNil(t, s.From)
	require.Equal(t, "t", s.From.(*ast.TableRef).Name)
}

func TestParse_ColumnsAndAliases(t *testing.T) {
	s := parseOne(t, "SELECT a, b AS bb, c c2 FROM t")
	require.Len(t, s.Cols, 3)
	require.Equal(t, "", s.Cols[0].Alias)
	require.Equal(t, "bb", s.Cols[1].Alias)
	require.Equal(t, "c2", s.Cols[2].Alias)
}

func TestParse_WhereExpr(t *testing.T) {
	s := parseOne(t, "SELECT a FROM t WHERE a > 1 AND b < 10")
	require.NotNil(t, s.Where)
	root, ok := s.Where.(*ast.BinaryOp)
	require.True(t, ok)
	require.Equal(t, "AND", root.Op)
}

func TestParse_OrderBy(t *testing.T) {
	s := parseOne(t, "SELECT a FROM t ORDER BY a, b DESC, c ASC")
	require.Len(t, s.OrderBy, 3)
	require.False(t, s.OrderBy[0].Desc)
	require.True(t, s.OrderBy[1].Desc)
	require.False(t, s.OrderBy[2].Desc)
}

func TestParse_LimitOffset(t *testing.T) {
	s := parseOne(t, "SELECT a FROM t LIMIT 10 OFFSET 5")
	require.NotNil(t, s.Limit)
	require.NotNil(t, s.Offset)
}

func TestParse_TableSchemaQualified(t *testing.T) {
	s := parseOne(t, "SELECT a FROM main.t AS x")
	tr := s.From.(*ast.TableRef)
	require.Equal(t, "main", tr.Schema)
	require.Equal(t, "t", tr.Name)
	require.Equal(t, "x", tr.Alias)
}

func TestParse_TableValuedFunction(t *testing.T) {
	// Table-valued function with two arguments, plus a bare alias.
	s := parseOne(t, "SELECT * FROM json_each('x', '$') je")
	tr := s.From.(*ast.TableRef)
	require.Equal(t, "json_each", tr.Name)
	require.Equal(t, "je", tr.Alias)
	require.Len(t, tr.Args, 2)
	lit, ok := tr.Args[0].(*ast.Literal)
	require.True(t, ok)
	require.Equal(t, "x", lit.Str)
	require.IsType(t, &ast.Literal{}, tr.Args[1])

	// Single argument, AS alias.
	s = parseOne(t, "SELECT * FROM json_each('x') AS j")
	tr = s.From.(*ast.TableRef)
	require.Len(t, tr.Args, 1)
	require.Equal(t, "j", tr.Alias)

	// Zero arguments parse (module validity is checked at runtime).
	s = parseOne(t, "SELECT * FROM stub()")
	tr = s.From.(*ast.TableRef)
	require.NotNil(t, tr.Args)
	require.Empty(t, tr.Args)
}

func TestParse_PlainTableHasNilArgs(t *testing.T) {
	s := parseOne(t, "SELECT a FROM t")
	tr := s.From.(*ast.TableRef)
	require.Nil(t, tr.Args)
}

func TestParse_ColumnQualified(t *testing.T) {
	s := parseOne(t, "SELECT t.a FROM t")
	cr, ok := s.Cols[0].Expr.(*ast.ColumnRef)
	require.True(t, ok)
	require.Equal(t, "t", cr.Table)
	require.Equal(t, "a", cr.Column)
}

func TestParse_OperatorPrecedence_AndOr(t *testing.T) {
	// a OR b AND c  ===  a OR (b AND c)
	s := parseOne(t, "SELECT 1 WHERE a OR b AND c")
	root, ok := s.Where.(*ast.BinaryOp)
	require.True(t, ok)
	require.Equal(t, "OR", root.Op)
	right, ok := root.Right.(*ast.BinaryOp)
	require.True(t, ok)
	require.Equal(t, "AND", right.Op)
}

func TestParse_OperatorPrecedence_AddMul(t *testing.T) {
	// 1 + 2 * 3  ===  1 + (2 * 3)
	s := parseOne(t, "SELECT 1 + 2 * 3")
	expr, ok := s.Cols[0].Expr.(*ast.BinaryOp)
	require.True(t, ok)
	require.Equal(t, "+", expr.Op)
	right, ok := expr.Right.(*ast.BinaryOp)
	require.True(t, ok)
	require.Equal(t, "*", right.Op)
}

func TestParse_UnaryMinus(t *testing.T) {
	s := parseOne(t, "SELECT -1")
	un, ok := s.Cols[0].Expr.(*ast.UnaryOp)
	require.True(t, ok)
	require.Equal(t, "-", un.Op)
}

func TestParse_NotExpr(t *testing.T) {
	s := parseOne(t, "SELECT 1 WHERE NOT a")
	un, ok := s.Where.(*ast.UnaryOp)
	require.True(t, ok)
	require.Equal(t, "NOT", un.Op)
}

func TestParse_IsNull(t *testing.T) {
	s := parseOne(t, "SELECT 1 WHERE a IS NULL")
	isn, ok := s.Where.(*ast.IsNullExpr)
	require.True(t, ok)
	require.False(t, isn.Not)

	s = parseOne(t, "SELECT 1 WHERE a IS NOT NULL")
	isn = s.Where.(*ast.IsNullExpr)
	require.True(t, isn.Not)
}

func TestParse_InList(t *testing.T) {
	s := parseOne(t, "SELECT 1 WHERE a IN (1, 2, 3)")
	in, ok := s.Where.(*ast.InListExpr)
	require.True(t, ok)
	require.Len(t, in.Values, 3)
	require.False(t, in.Not)

	s = parseOne(t, "SELECT 1 WHERE a NOT IN (1, 2)")
	in = s.Where.(*ast.InListExpr)
	require.True(t, in.Not)
}

func TestParse_Like(t *testing.T) {
	s := parseOne(t, "SELECT 1 WHERE a LIKE 'foo%'")
	lk, ok := s.Where.(*ast.LikeExpr)
	require.True(t, ok)
	require.False(t, lk.Not)

	s = parseOne(t, "SELECT 1 WHERE a NOT LIKE 'foo%'")
	lk = s.Where.(*ast.LikeExpr)
	require.True(t, lk.Not)
}

func TestParse_Concat(t *testing.T) {
	s := parseOne(t, "SELECT 'a' || 'b'")
	bo, ok := s.Cols[0].Expr.(*ast.BinaryOp)
	require.True(t, ok)
	require.Equal(t, "||", bo.Op)
}

func TestParse_Parens(t *testing.T) {
	s := parseOne(t, "SELECT (1 + 2) * 3")
	root, ok := s.Cols[0].Expr.(*ast.BinaryOp)
	require.True(t, ok)
	require.Equal(t, "*", root.Op)
	pe, ok := root.Left.(*ast.ParenExpr)
	require.True(t, ok)
	add, ok := pe.Expr.(*ast.BinaryOp)
	require.True(t, ok)
	require.Equal(t, "+", add.Op)
}

func TestParse_Params(t *testing.T) {
	s := parseOne(t, "SELECT ?, ?, :name, $val")
	require.Len(t, s.Cols, 4)
	require.IsType(t, &ast.Param{}, s.Cols[0].Expr)
	q1 := s.Cols[0].Expr.(*ast.Param)
	q2 := s.Cols[1].Expr.(*ast.Param)
	require.Equal(t, 1, q1.Index)
	require.Equal(t, 2, q2.Index)
	named := s.Cols[2].Expr.(*ast.Param)
	require.Equal(t, ":name", named.Name)
}

func TestParse_BlobLiteral(t *testing.T) {
	s := parseOne(t, "SELECT X'AABB'")
	lit, ok := s.Cols[0].Expr.(*ast.Literal)
	require.True(t, ok)
	require.Equal(t, ast.LitBlob, lit.Kind)
	require.Equal(t, "\xaa\xbb", lit.Str)
}

func TestParse_BoolLiterals(t *testing.T) {
	s := parseOne(t, "SELECT TRUE, FALSE, NULL")
	require.Equal(t, ast.LitTrue, s.Cols[0].Expr.(*ast.Literal).Kind)
	require.Equal(t, ast.LitFalse, s.Cols[1].Expr.(*ast.Literal).Kind)
	require.Equal(t, ast.LitNull, s.Cols[2].Expr.(*ast.Literal).Kind)
}

func TestParse_MultipleStatements(t *testing.T) {
	stmts, err := Parse("SELECT 1; SELECT 2; SELECT 3")
	require.NoError(t, err)
	require.Len(t, stmts, 3)
}

func TestParse_TrailingSemicolon(t *testing.T) {
	stmts, err := Parse("SELECT 1;")
	require.NoError(t, err)
	require.Len(t, stmts, 1)
}

func TestParse_EmptyInput(t *testing.T) {
	stmts, err := Parse("")
	require.NoError(t, err)
	require.Empty(t, stmts)

	stmts, err = Parse(";;;")
	require.NoError(t, err)
	require.Empty(t, stmts)
}

func TestParse_Errors(t *testing.T) {
	cases := []string{
		"FROM t",                // missing SELECT
		"SELECT a FROM",         // table name missing
		"SELECT a FROM t WHERE", // expression missing
		"SELECT a FROM t ORDER", // BY missing
		"SELECT (1 + 2",         // unmatched paren
		"SELECT 1 IS",           // expected NULL
		"SELECT 1 IN",           // missing list
	}
	for _, c := range cases {
		_, err := Parse(c)
		require.Error(t, err, "src=%q", c)
	}
}

func FuzzParser(f *testing.F) {
	f.Add("SELECT 1")
	f.Add("SELECT * FROM t WHERE a > ?")
	f.Add("SELECT a, b FROM t ORDER BY a DESC LIMIT 10")
	f.Add("SELECT a IN (1, 2, 3)")
	f.Add("SELECT COUNT(*) FROM t")
	f.Add("SELECT k, SUM(v) FROM t GROUP BY k HAVING SUM(v) > 10")
	f.Fuzz(func(t *testing.T, src string) {
		_, _ = Parse(src) // must not panic
	})
}

func TestParseSelect_GroupByHaving(t *testing.T) {
	cases := []struct {
		src       string
		nGroup    int
		hasHaving bool
	}{
		{"SELECT a FROM t GROUP BY a", 1, false},
		{"SELECT a, b FROM t GROUP BY a, b", 2, false},
		{"SELECT a FROM t GROUP BY a HAVING a > 5", 1, true},
		{"SELECT a FROM t WHERE a > 0 GROUP BY a HAVING a < 100 ORDER BY a", 1, true},
	}
	for _, c := range cases {
		stmts, err := Parse(c.src)
		require.NoError(t, err, "src=%q", c.src)
		s := stmts[0].(*ast.SelectStmt)
		require.Len(t, s.GroupBy, c.nGroup, "src=%q", c.src)
		if c.hasHaving {
			require.NotNil(t, s.Having, "src=%q", c.src)
		} else {
			require.Nil(t, s.Having, "src=%q", c.src)
		}
	}
}

func TestParseSelect_FuncCall(t *testing.T) {
	stmts, err := Parse("SELECT COUNT(*), SUM(a), AVG(b), MIN(c), MAX(d), COUNT(DISTINCT e) FROM t")
	require.NoError(t, err)
	s := stmts[0].(*ast.SelectStmt)
	require.Len(t, s.Cols, 6)
	for i, exp := range []struct {
		name     string
		star     bool
		distinct bool
		nargs    int
	}{
		{"COUNT", true, false, 0},
		{"SUM", false, false, 1},
		{"AVG", false, false, 1},
		{"MIN", false, false, 1},
		{"MAX", false, false, 1},
		{"COUNT", false, true, 1},
	} {
		fc, ok := s.Cols[i].Expr.(*ast.FuncCall)
		require.True(t, ok, "col %d", i)
		require.Equal(t, exp.name, fc.Name)
		require.Equal(t, exp.star, fc.Star)
		require.Equal(t, exp.distinct, fc.Distinct)
		require.Len(t, fc.Args, exp.nargs)
	}
}

// M4.7 · JOIN parsing tests.

func TestParse_InnerJoin(t *testing.T) {
	s := parseOne(t, "SELECT u.id, o.amount FROM users u JOIN orders o ON u.id = o.uid")
	je, ok := s.From.(*ast.JoinExpr)
	require.True(t, ok, "From should be *ast.JoinExpr")
	require.Equal(t, ast.JoinInner, je.Type)
	left, ok := je.Left.(*ast.TableRef)
	require.True(t, ok)
	require.Equal(t, "users", left.Name)
	require.Equal(t, "u", left.Alias)
	right := je.Right.(*ast.TableRef)
	require.Equal(t, "orders", right.Name)
	require.Equal(t, "o", right.Alias)
	require.NotNil(t, je.On)
}

func TestParse_LeftOuterJoin(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a LEFT OUTER JOIN b ON a.id = b.aid")
	je := s.From.(*ast.JoinExpr)
	require.Equal(t, ast.JoinLeft, je.Type)
}

func TestParse_LeftJoinNoOuter(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a LEFT JOIN b ON a.id = b.aid")
	je := s.From.(*ast.JoinExpr)
	require.Equal(t, ast.JoinLeft, je.Type)
}

func TestParse_ThreeTableJoinLeftAssociative(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a JOIN b ON a.id=b.aid JOIN c ON b.id=c.bid")
	// Should be Join(Join(a,b), c).
	outer, ok := s.From.(*ast.JoinExpr)
	require.True(t, ok)
	require.Equal(t, "c", outer.Right.(*ast.TableRef).Name)
	inner, ok := outer.Left.(*ast.JoinExpr)
	require.True(t, ok)
	require.Equal(t, "b", inner.Right.(*ast.TableRef).Name)
	leaf, ok := inner.Left.(*ast.TableRef)
	require.True(t, ok)
	require.Equal(t, "a", leaf.Name)
}

func TestParse_InnerJoinExplicit(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a INNER JOIN b ON a.id=b.aid")
	je := s.From.(*ast.JoinExpr)
	require.Equal(t, ast.JoinInner, je.Type)
}

func TestParse_JoinRejects(t *testing.T) {
	cases := []struct {
		src, wantErrSubstr string
	}{
		{"SELECT * FROM a JOIN b ON", "expected"},
		{"SELECT * FROM a JOIN b USING (", "expected"},
	}
	for _, c := range cases {
		_, err := Parse(c.src)
		require.Error(t, err, "src=%q", c.src)
		require.Contains(t, err.Error(), c.wantErrSubstr, "src=%q", c.src)
	}
}

// A JOIN without ON or USING behaves as a CROSS JOIN (predicate TRUE).
func TestParse_JoinWithoutOn(t *testing.T) {
	for _, src := range []string{
		"SELECT * FROM a JOIN b",
		"SELECT * FROM a INNER JOIN b",
		"SELECT * FROM a LEFT JOIN b",
		"SELECT * FROM a RIGHT JOIN b",
		"SELECT * FROM a FULL JOIN b",
	} {
		s := parseOne(t, src)
		je, ok := s.From.(*ast.JoinExpr)
		require.True(t, ok, "src=%q", src)
		require.NotNil(t, je.On, "src=%q", src)
		lit, ok := je.On.(*ast.Literal)
		require.True(t, ok && lit.Kind == ast.LitTrue, "src=%q", src)
	}
}

// SQLite allows unaliased derived tables; their columns are reachable
// unqualified.
func TestParse_UnaliasedSubqueryInFrom(t *testing.T) {
	s := parseOne(t, "SELECT * FROM (SELECT 1 AS n)")
	sr, ok := s.From.(*ast.SubqueryRef)
	require.True(t, ok)
	require.Empty(t, sr.Alias)
}

func TestParse_JoinUsing(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a JOIN b USING (id)")
	je := s.From.(*ast.JoinExpr)
	require.Equal(t, ast.JoinInner, je.Type)
	require.Nil(t, je.On)
	require.Equal(t, []string{"id"}, je.Using)
}

func TestParse_JoinUsingMultiCol(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a JOIN b USING (x, y)")
	je := s.From.(*ast.JoinExpr)
	require.Equal(t, []string{"x", "y"}, je.Using)
}

func TestParse_JoinUsingLeftAlias(t *testing.T) {
	// bb is an alias on the RIGHT table; USING doesn't build ON at parse
	// time any more, but the join AST still carries the column list.
	s := parseOne(t, "SELECT * FROM a JOIN b AS bb USING (id)")
	je := s.From.(*ast.JoinExpr)
	require.Equal(t, []string{"id"}, je.Using)
	require.Equal(t, "bb", je.Right.(*ast.TableRef).Alias)
}

func TestParse_RightJoin(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a RIGHT JOIN b ON a.id = b.aid")
	je := s.From.(*ast.JoinExpr)
	require.Equal(t, ast.JoinRight, je.Type)
	require.Equal(t, "a", je.Left.(*ast.TableRef).Name)
	require.Equal(t, "b", je.Right.(*ast.TableRef).Name)
	require.NotNil(t, je.On)
}

func TestParse_RightOuterJoin(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a RIGHT OUTER JOIN b ON a.id = b.aid")
	je := s.From.(*ast.JoinExpr)
	require.Equal(t, ast.JoinRight, je.Type)
}

func TestParse_FullJoin(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a FULL JOIN b ON a.id = b.aid")
	je := s.From.(*ast.JoinExpr)
	require.Equal(t, ast.JoinFull, je.Type)
	require.NotNil(t, je.On)
}

func TestParse_FullOuterJoin(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a FULL OUTER JOIN b ON a.id = b.aid")
	je := s.From.(*ast.JoinExpr)
	require.Equal(t, ast.JoinFull, je.Type)
}

func TestParse_WithCte(t *testing.T) {
	s := parseOne(t, "WITH c AS (SELECT 1) SELECT * FROM c")
	require.NotNil(t, s.With)
	require.Len(t, s.With.CTEs, 1)
	require.Equal(t, "c", s.With.CTEs[0].Name)
}

func TestParse_WithCte_Multi(t *testing.T) {
	s := parseOne(t, "WITH a AS (SELECT 1), b AS (SELECT * FROM a) SELECT * FROM b")
	require.Len(t, s.With.CTEs, 2)
	require.Equal(t, "a", s.With.CTEs[0].Name)
	require.Equal(t, "b", s.With.CTEs[1].Name)
}

func TestParse_WithCte_Columns(t *testing.T) {
	s := parseOne(t, "WITH c(x, y) AS (SELECT 1, 2) SELECT x, y FROM c")
	require.Len(t, s.With.CTEs, 1)
	require.Equal(t, []string{"x", "y"}, s.With.CTEs[0].Columns)
}

func TestParse_WithCte_RecursiveAccepted(t *testing.T) {
	s := parseOne(t, "WITH RECURSIVE c AS (SELECT 1) SELECT * FROM c")
	require.NotNil(t, s.With)
	require.True(t, s.With.Recursive)
}

func TestParse_NaturalJoin(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a NATURAL JOIN b")
	je := s.From.(*ast.JoinExpr)
	require.True(t, je.Natural)
	require.Nil(t, je.On)
}

func TestParse_NaturalLeftJoin(t *testing.T) {
	s := parseOne(t, "SELECT * FROM a NATURAL LEFT JOIN b")
	je := s.From.(*ast.JoinExpr)
	require.True(t, je.Natural)
	require.Equal(t, ast.JoinLeft, je.Type)
}

func TestParse_CompoundChain(t *testing.T) {
	stmts, err := Parse("SELECT 1 UNION SELECT 2 INTERSECT SELECT 3 EXCEPT SELECT 4 ORDER BY 1 DESC LIMIT 2 OFFSET 1")
	require.NoError(t, err)
	require.Len(t, stmts, 1)
	u, ok := stmts[0].(*ast.UnionStmt)
	require.True(t, ok)
	members, ops := u.Members()
	require.Len(t, members, 4)
	require.Equal(t, []string{"UNION", "INTERSECT", "EXCEPT"}, ops)
	require.Len(t, u.OrderBy, 1)
	require.True(t, u.OrderBy[0].Desc)
	require.NotNil(t, u.Limit)
	require.NotNil(t, u.Offset)
}

func TestParse_CompoundUnionAll(t *testing.T) {
	stmts, err := Parse("SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3")
	require.NoError(t, err)
	u := stmts[0].(*ast.UnionStmt)
	_, ops := u.Members()
	require.Equal(t, []string{"UNION ALL", "UNION ALL"}, ops)
}

func TestParse_CompoundSubquery(t *testing.T) {
	// A compound inside a FROM subquery; the trailing ORDER BY belongs
	// to the OUTER select.
	s := parseOne(t, "SELECT * FROM (SELECT 1 UNION SELECT 2) ORDER BY 1")
	require.Len(t, s.OrderBy, 1)
}

func TestParse_CteCompoundBody(t *testing.T) {
	stmts, err := Parse("WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM cnt WHERE x < 3) SELECT x FROM cnt")
	require.NoError(t, err)
	s := stmts[0].(*ast.SelectStmt)
	require.Len(t, s.With.CTEs, 1)
	cte := s.With.CTEs[0]
	require.NotNil(t, cte.RecursiveQuery)
	require.True(t, cte.RecursiveAll)

	// Non-recursive WITH keeps the whole compound body.
	stmts, err = Parse("WITH x AS (SELECT 1 UNION SELECT 2) SELECT * FROM x")
	require.NoError(t, err)
	s = stmts[0].(*ast.SelectStmt)
	require.Nil(t, s.With.CTEs[0].RecursiveQuery)
	_, ok := s.With.CTEs[0].Query.(*ast.UnionStmt)
	require.True(t, ok)
}
