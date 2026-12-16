package parser

import (
	"fmt"
	"strings"
	"testing"

	"github.com/eslizn/cbs/sql/ast"
)

func TestValidateStmtLimits_AllASTBranches(t *testing.T) {
	if err := ValidateStmtLimits(nil); err != nil {
		t.Fatalf("ValidateStmtLimits(nil) = %v", err)
	}

	// Cover every expression, FROM, query, WITH, and statement walker branch.
	stmts := []string{
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 2)
		 SELECT -x, (x + 1), x COLLATE NOCASE, x IS NULL, x IS DISTINCT FROM 1,
		        x BETWEEN 0 AND 2, 'a' LIKE 'a%' ESCAPE '\',
		        x IN (1, 2), (x, 1) = (1, 1),
		        count(x ORDER BY x) FILTER (WHERE x > 0) OVER (PARTITION BY x ORDER BY x),
		        CASE x WHEN 1 THEN 10 ELSE 20 END,
		        (SELECT 1), EXISTS (SELECT 1), x IN (SELECT 1)
		 FROM (SELECT 1 AS x) s JOIN (t1 JOIN t2 ON t1.a = t2.a) ON s.x = t1.a
		 JOIN generate_series(1, 2) g ON g.value = s.x
		 WHERE x > 0 GROUP BY x HAVING count(*) > 0 ORDER BY x LIMIT 5 OFFSET 0`,
		`SELECT 1 UNION SELECT 2 ORDER BY 1 LIMIT 1 OFFSET 0`,
		`INSERT INTO t(a) VALUES (1) ON CONFLICT(a) DO UPDATE SET a = excluded.a WHERE a > 0 RETURNING a`,
		`INSERT INTO t SELECT 1`,
		`UPDATE t SET a = 1 FROM s WHERE t.a = s.a RETURNING a`,
		`DELETE FROM t WHERE a = 1 RETURNING a`,
		`CREATE TABLE t(a INT DEFAULT 1 CHECK (a > 0), b INT GENERATED ALWAYS AS (a + 1), CHECK (a < 10))`,
		`CREATE TABLE t2 AS SELECT 1`,
		`CREATE INDEX idx ON t(a + 1) WHERE a > 0`,
		`CREATE VIEW v AS SELECT 1`,
		`CREATE TRIGGER tr AFTER INSERT ON t WHEN NEW.a > 0 BEGIN SELECT 1; END`,
		`ALTER TABLE t ADD COLUMN c INT DEFAULT 0 CHECK (c >= 0)`,
		`EXPLAIN SELECT 1`,
		`SELECT a FROM t WHERE a MATCH 'foo'`,
	}
	for _, sql := range stmts {
		if _, err := Parse(sql); err != nil {
			t.Fatalf("Parse(%q) failed: %v", sql, err)
		}
	}

	// Direct AST checks for optional fields not always produced by standard SQLite syntax
	// (e.g. UPDATE/DELETE ORDER BY + LIMIT, nil query/with/from/stmt, error short-circuit).
	uStmt := &ast.UpdateStmt{
		OrderBy: []ast.OrderTerm{{Expr: &ast.Literal{Kind: ast.LitInt, Int: 1}}},
		Limit:   &ast.LimitClause{N: &ast.Literal{Kind: ast.LitInt, Int: 1}},
	}
	dStmt := &ast.DeleteStmt{
		OrderBy: []ast.OrderTerm{{Expr: &ast.Literal{Kind: ast.LitInt, Int: 1}}},
		Limit:   &ast.LimitClause{N: &ast.Literal{Kind: ast.LitInt, Int: 1}},
	}
	if err := ValidateStmtLimits(uStmt); err != nil {
		t.Fatalf("UpdateStmt: %v", err)
	}
	if err := ValidateStmtLimits(dStmt); err != nil {
		t.Fatalf("DeleteStmt: %v", err)
	}

	// Exceeding MaxExprDepth via expression tree, subquery, and walkQuery baseDepth.
	prevDepth := MaxExprDepth
	MaxExprDepth = 3
	t.Cleanup(func() { MaxExprDepth = prevDepth })

	if _, err := Parse(`SELECT ((((1))))`); err == nil || !strings.Contains(err.Error(), "Expression tree is too large (maximum depth 3)") {
		t.Fatalf("expected depth error for nested parens, got %v", err)
	}
	if _, err := Parse(`SELECT * FROM (SELECT * FROM (SELECT * FROM (SELECT * FROM (SELECT 1))))`); err == nil {
		t.Fatalf("expected depth error for nested FROM subqueries")
	}
	// Trigger parseQuery recursion cap (MaxExprDepth*2 + 64).
	deepFrom := "SELECT 1"
	for i := 0; i < 80; i++ {
		deepFrom = "SELECT * FROM (" + deepFrom + ")"
	}
	if _, err := Parse(deepFrom); err == nil || !strings.Contains(err.Error(), "Expression tree is too large") {
		t.Fatalf("expected parseQuery depth error, got %v", err)
	}
	// Trigger parsePrefix recursion cap (MaxExprDepth + 64).
	deepExpr := strings.Repeat("(", 80) + "1" + strings.Repeat(")", 80)
	if _, err := Parse("SELECT " + deepExpr); err == nil || !strings.Contains(err.Error(), "Expression tree is too large") {
		t.Fatalf("expected parsePrefix depth error, got %v", err)
	}

	// Exceeding MaxCTEs.
	MaxExprDepth = prevDepth
	prevCTEs := MaxCTEs
	MaxCTEs = 2
	t.Cleanup(func() { MaxCTEs = prevCTEs })
	if _, err := Parse(`WITH a AS (SELECT 1), b AS (SELECT 2), c AS (SELECT 3) SELECT * FROM c`); err == nil {
		t.Fatalf("expected too many CTEs error")
	}

	// Exceeding MaxTriggerSteps.
	prevTrig := MaxTriggerSteps
	MaxTriggerSteps = 1
	t.Cleanup(func() { MaxTriggerSteps = prevTrig })
	if _, err := Parse(`CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT 1; SELECT 2; END`); err == nil {
		t.Fatalf("expected too many statements in trigger error")
	}

	// Direct limitValidator short-circuit paths (v.err != nil).
	v := &limitValidator{maxExprDepth: 1, err: fmt.Errorf("preset")}
	v.failExprDepth()
	v.checkExpr(&ast.Literal{Kind: ast.LitInt, Int: 1}, 0)
	v.measureExpr(&ast.Literal{Kind: ast.LitInt, Int: 1}, 0)
	v.walkWith(&ast.WithClause{}, 0)
	v.walkFrom(&ast.TableRef{Name: "t"}, 0)
	v.walkQuery(&ast.SelectStmt{}, 0)
	v.walkStmt(&ast.SelectStmt{}, 0)
	if !strings.Contains(v.err.Error(), "preset") {
		t.Fatalf("unexpected err: %v", v.err)
	}
}
