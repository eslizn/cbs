package analyzer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/parser"
)

func TestBatch3bSplitRecursiveCTE(t *testing.T) {
	// Non-recursive union, member 0 self-referencing, and INTERSECT/EXCEPT before recursive member.
	for _, sql := range []string{
		"SELECT 1 UNION SELECT 2",
		"SELECT * FROM r UNION SELECT 2",
		"SELECT 1 INTERSECT SELECT * FROM r",
		"SELECT 1 EXCEPT SELECT * FROM r",
	} {
		stmt, err := parser.Parse(sql)
		require.NoError(t, err, sql)
		u := stmt[0].(*ast.UnionStmt)
		_, _, _, ok := u.SplitRecursiveCTE("r")
		require.False(t, ok, sql)
	}

	// Multi-member anchor + multi-member recursive body (UNION + UNION ALL) + Join/Paren/Subquery self-refs.
	cases := []struct {
		sql string
		all bool
	}{
		{"SELECT 1 UNION ALL SELECT 2 UNION SELECT x+1 FROM r UNION ALL SELECT 9 FROM (r)", false},
		{"SELECT 1 UNION SELECT 2 UNION SELECT x+1 FROM (SELECT * FROM r) AS s", false},
		{"SELECT 1 UNION ALL SELECT a.x FROM (SELECT 1 AS x UNION ALL SELECT x FROM r) AS a JOIN t ON t.id = a.x ORDER BY 1 LIMIT 5 OFFSET 1", true},
		{"SELECT 1 UNION ALL SELECT * FROM t JOIN r ON t.id = r.id", true},
	}
	for _, tc := range cases {
		stmt, err := parser.Parse(tc.sql)
		require.NoError(t, err, tc.sql)
		u := stmt[0].(*ast.UnionStmt)
		anc, rest, all, ok := u.SplitRecursiveCTE("r")
		require.True(t, ok, tc.sql)
		require.NotNil(t, anc)
		require.NotNil(t, rest)
		require.Equal(t, tc.all, all, tc.sql)
	}
}

func TestBatch3bAffinitiesCollationsAndRecursiveOrderBy(t *testing.T) {
	cat := NewCatalog()
	cat.AddTable(&Table{
		Name:     "t",
		RootPage: 2,
		Columns: []Column{
			{Name: "id", Affinity: AffinityInteger},
			{Name: "k", Affinity: AffinityText, Collation: "NOCASE"},
		},
	})
	cat.AddTable(&Table{
		Name:     "u",
		RootPage: 3,
		Columns: []Column{
			{Name: "id", Affinity: AffinityInteger},
			{Name: "k", Affinity: AffinityText, Collation: "NOCASE"},
		},
	})
	cat.AddTable(&Table{
		Name:     "v",
		RootPage: 4,
		Columns: []Column{
			{Name: "id", Affinity: AffinityInteger},
			{Name: "k", Affinity: AffinityText, Collation: "NOCASE"},
		},
	})

	// Union OutputAffinities / ColumnAffinities / OutputCollations.
	stmts, err := parser.Parse("SELECT (k COLLATE RTRIM), CAST(id AS TEXT), NULLIF(k, '') FROM t UNION SELECT k, k, k FROM u")
	require.NoError(t, err)
	ua, err := AnalyzeQuery(stmts[0].(ast.Query), cat)
	require.NoError(t, err)
	require.Equal(t, []Affinity{AffinityText, AffinityNone, AffinityNone}, OutputAffinities(ua))
	require.Equal(t, []Affinity{AffinityText, AffinityText, AffinityNone}, ColumnAffinities(ua))
	require.Equal(t, []string{"RTRIM", "", "NOCASE"}, OutputCollations(ua))
	require.Equal(t, AffinityText, exprColumnAffinity(&ast.CollateExpr{Expr: &ast.ColumnRef{Resolved: &ast.ResolvedColumn{Affinity: uint8(AffinityText)}}, Name: "NOCASE"}))
	require.Equal(t, AffinityText, exprColumnAffinity(&ast.ParenExpr{Expr: &ast.ColumnRef{Resolved: &ast.ResolvedColumn{Affinity: uint8(AffinityText)}}}))
	require.Equal(t, "NOCASE", exprCollation(&ast.ParenExpr{Expr: &ast.ColumnRef{Resolved: &ast.ResolvedColumn{Collation: "NOCASE"}}}))

	// Recursive CTE with valid ORDER BY, multi-member anchor ORDER BY, and invalid ORDER BY error.
	for _, sql := range []string{
		"WITH RECURSIVE r(n, s) AS (SELECT 1 AS n, 'a' AS s UNION SELECT 2, 'b' UNION ALL SELECT n+1, s FROM r WHERE n < 3 ORDER BY n) SELECT * FROM r",
		"WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n < 3 ORDER BY 1) SELECT * FROM r",
	} {
		stmts, err := parser.Parse(sql)
		require.NoError(t, err, sql)
		_, err = AnalyzeQuery(stmts[0].(ast.Query), cat)
		require.NoError(t, err, sql)
	}
	badStmts, err := parser.Parse("WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n < 3 ORDER BY 9) SELECT * FROM r")
	require.NoError(t, err)
	_, err = AnalyzeQuery(badStmts[0].(ast.Query), cat)
	require.Error(t, err)

	// Chained FULL OUTER JOIN ... USING propagates AltSlots and rejects missing column.
	fullStmts, err := parser.Parse("SELECT k FROM t FULL OUTER JOIN u USING(k) FULL OUTER JOIN v USING(k)")
	require.NoError(t, err)
	fa, err := AnalyzeQuery(fullStmts[0].(ast.Query), cat)
	require.NoError(t, err)
	cr := fa.OutputCols[0].Expr.(*ast.ColumnRef)
	require.NotNil(t, cr.Resolved)
	require.Equal(t, 1, cr.Resolved.SlotIndex)
	require.Equal(t, []int{4, 7}, cr.Resolved.AltSlots)

	// Right-nested FULL OUTER JOIN USING and parenthesized FULL OUTER JOIN USING.
	for _, sql := range []string{
		"SELECT k FROM t FULL OUTER JOIN (u FULL OUTER JOIN v USING(k)) USING(k)",
		"SELECT k FROM (t FULL OUTER JOIN u USING(k)) FULL OUTER JOIN v USING(k)",
	} {
		st, err := parser.Parse(sql)
		require.NoError(t, err, sql)
		a, err := AnalyzeQuery(st[0].(ast.Query), cat)
		require.NoError(t, err, sql)
		colRef := a.OutputCols[0].Expr.(*ast.ColumnRef)
		require.NotNil(t, colRef.Resolved)
		require.Len(t, colRef.Resolved.AltSlots, 2, sql)
	}

	// LEFT JOIN USING followed by INNER JOIN USING preserves left source in ON operand.
	leftInnerStmts, err := parser.Parse("SELECT k FROM t LEFT JOIN u USING(k) INNER JOIN v USING(k)")
	require.NoError(t, err)
	liA, err := AnalyzeQuery(leftInnerStmts[0].(ast.Query), cat)
	require.NoError(t, err)
	outerJoin := liA.JoinTree.(*ast.JoinExpr)
	onEq := outerJoin.On.(*ast.BinaryOp)
	require.Equal(t, 1, onEq.Left.(*ast.ColumnRef).Resolved.SlotIndex)

	// RIGHT JOIN USING swaps preserved/optional sides.
	rightStmts, err := parser.Parse("SELECT k FROM t RIGHT JOIN u USING(k)")
	require.NoError(t, err)
	_, err = AnalyzeQuery(rightStmts[0].(ast.Query), cat)
	require.NoError(t, err)

	// Also exercise parenthesized error propagation and missing right/left USING columns.
	for _, sql := range []string{
		"SELECT k FROM t FULL OUTER JOIN u USING(missing_col)",
		"SELECT k FROM (t FULL OUTER JOIN u USING(missing_col)) FULL OUTER JOIN v USING(k)",
		"SELECT k FROM t FULL OUTER JOIN (u FULL OUTER JOIN v USING(missing_col)) USING(k)",
		"SELECT * FROM (SELECT 1) AS s FULL OUTER JOIN u USING(missing_col)",
	} {
		st, err := parser.Parse(sql)
		require.NoError(t, err, sql)
		_, err = AnalyzeQuery(st[0].(ast.Query), cat)
		require.Error(t, err, sql)
	}

	// Direct expandUsing error paths (missing left and missing right column).
	rc := &resolveContext{
		sources:         []*Table{cat.Lookup("t"), cat.Lookup("u")},
		aliases:         []string{"t", "u"},
		offsets:         []int{0, 2},
		fromSources:     map[ast.FromItem][]int{},
		subtreeJoinCols: map[ast.FromItem]map[string]resolvedJoinCol{},
	}
	leftRef := &ast.TableRef{Name: "t"}
	rightRef := &ast.TableRef{Name: "u"}
	rc.fromSources[leftRef] = []int{0}
	rc.fromSources[rightRef] = []int{1}
	_, err = expandUsing(&ast.JoinExpr{Left: leftRef, Right: rightRef, Using: []string{"nope"}}, rc)
	require.Error(t, err)
	_, err = expandUsing(&ast.JoinExpr{Left: leftRef, Right: rightRef, Using: []string{"k"}}, rc)
	require.NoError(t, err)
	// Right side missing column: u without k.
	rc.sources[1] = &Table{Name: "u2", Columns: []Column{{Name: "other"}}}
	_, err = expandUsing(&ast.JoinExpr{Left: leftRef, Right: rightRef, Using: []string{"k"}}, rc)
	require.Error(t, err)
	// buildJoinColumnsNode missing optional column in FULL JOIN when presCols has k.
	cat.AddTable(&Table{Name: "no_k", RootPage: 5, Columns: []Column{{Name: "id", Affinity: AffinityInteger}}})
	badRightFull, err := parser.Parse("SELECT k FROM (t FULL OUTER JOIN u USING(k)) FULL OUTER JOIN no_k USING(k)")
	require.NoError(t, err)
	_, err = AnalyzeQuery(badRightFull[0].(ast.Query), cat)
	require.Error(t, err)
}
