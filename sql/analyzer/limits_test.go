package analyzer

import (
	"testing"

	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/parser"
)

func TestQueryCTECostAndProcessWithClauseLimits(t *testing.T) {
	cat := NewCatalog()
	cat.AddTable(&Table{
		Name: "t1",
		Columns: []Column{
			{Name: "a", Affinity: AffinityInteger},
			{Name: "b", Affinity: AffinityInteger},
		},
	})
	cat.AddTable(&Table{
		Name:    "cte_mock",
		cteCost: 10,
		Columns: []Column{{Name: "x", Affinity: AffinityInteger}},
	})

	// Nil / non-positive limit guard.
	if got := queryCTECost(nil, cat, 100); got != 0 {
		t.Fatalf("queryCTECost(nil) = %d, want 0", got)
	}
	if got := queryCTECost(&ast.SelectStmt{}, cat, 0); got != 0 {
		t.Fatalf("queryCTECost(limit=0) = %d, want 0", got)
	}

	// Cover every FROM, Expr, and Query branch inside queryCTECost.
	sql := `SELECT -x, (x + 1), x COLLATE NOCASE, x IS NULL, x IS DISTINCT FROM 1,
	               x BETWEEN 0 AND 2, 'a' LIKE 'a%' ESCAPE '\',
	               x IN (1, 2), (x, 1) = (1, 1),
	               count(x) FILTER (WHERE x > 0),
	               CASE x WHEN 1 THEN 10 ELSE 20 END,
	               (SELECT x FROM cte_mock ORDER BY x),
	               EXISTS (SELECT x FROM cte_mock),
	               x IN (SELECT x FROM cte_mock)
	        FROM (SELECT x FROM cte_mock ORDER BY x) s
	        JOIN (cte_mock m1 JOIN t1 ON m1.x = t1.a) ON s.x = m1.x
	        JOIN generate_series(1, (SELECT x FROM cte_mock)) g ON g.value = s.x
	        WHERE x MATCH 'abc'
	        GROUP BY x HAVING count(*) > 0
	        UNION ALL
	        SELECT 1,2,3,4,5,6,7,8,9,10,11,12,13,14 FROM cte_mock`
	stmts, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	q := stmts[0].(ast.Query)
	cost := queryCTECost(q, cat, 1000)
	if cost < 70 {
		t.Fatalf("queryCTECost = %d, want >= 70", cost)
	}
	// Cap at limit + 1 when limit is exceeded.
	if capped := queryCTECost(q, cat, 15); capped != 16 {
		t.Fatalf("queryCTECost capped = %d, want 16", capped)
	}
	// Early return in walkQuery when cost already exceeds limit.
	uWithNil := &ast.UnionStmt{
		Left:  &ast.UnionStmt{Right: &ast.SelectStmt{From: &ast.TableRef{Name: "cte_mock"}}},
		Right: &ast.SelectStmt{From: &ast.TableRef{Name: "cte_mock"}},
	}
	if capped := queryCTECost(uWithNil, cat, 5); capped != 6 {
		t.Fatalf("queryCTECost union capped = %d, want 6", capped)
	}

	// processWithClause direct MaxCTEs limit check.
	prev := MaxCTEs
	MaxCTEs = 1
	t.Cleanup(func() { MaxCTEs = prev })
	w := &ast.WithClause{
		CTEs: []ast.CTE{
			{Name: "a", Query: &ast.SelectStmt{Cols: []ast.ResultCol{{Expr: &ast.Literal{Kind: ast.LitInt, Int: 1}}}}},
			{Name: "b", Query: &ast.SelectStmt{Cols: []ast.ResultCol{{Expr: &ast.Literal{Kind: ast.LitInt, Int: 2}}}}},
		},
	}
	if _, err := processWithClause(w, cat); err == nil {
		t.Fatalf("expected too many CTEs error from processWithClause")
	}
}
