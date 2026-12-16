package parser

import (
	"fmt"

	"github.com/eslizn/cbs/sql/ast"
)

// Default SQLite 3.54.0 / 3.55.0 DoS-hardening limits.
// Exported vars allow tests to verify enforcement at lower thresholds.
var (
	MaxExprDepth    = 1000
	MaxCTEs         = 50000
	MaxTriggerSteps = 65000
)

// ValidateStmtLimits enforces SQLite 3.54.0 / 3.55.0 parser/AST limits on stmt:
//   - SQLITE_LIMIT_EXPR_DEPTH (counting nested expressions AND nested subqueries)
//   - SQLITE_LIMIT_CTES (total CTE definitions in a statement)
//   - SQLITE_LIMIT_TRIGGER_STEPS (statements inside a single trigger body)
func ValidateStmtLimits(stmt ast.Stmt) error {
	if stmt == nil {
		return nil
	}
	v := &limitValidator{
		maxExprDepth:    MaxExprDepth,
		maxCTEs:         MaxCTEs,
		maxTriggerSteps: MaxTriggerSteps,
	}
	v.walkStmt(stmt, 0)
	return v.err
}

type limitValidator struct {
	maxExprDepth    int
	maxCTEs         int
	maxTriggerSteps int
	cteCount        int
	err             error
}

// exprDepthError formats SQLite's exact SQLITE_LIMIT_EXPR_DEPTH diagnostic.
type exprDepthError int

func (limit exprDepthError) Error() string {
	return fmt.Sprintf("Expression tree is too large (maximum depth %d)", int(limit))
}

func (v *limitValidator) failExprDepth() {
	if v.err == nil {
		v.err = exprDepthError(v.maxExprDepth)
	}
}

func (v *limitValidator) checkExpr(e ast.Expr, baseDepth int) {
	if e == nil || v.err != nil {
		return
	}
	v.measureExpr(e, baseDepth)
}

func (v *limitValidator) measureExpr(e ast.Expr, depth int) int {
	if e == nil || v.err != nil {
		return depth
	}
	next := depth + 1
	if v.maxExprDepth > 0 && next > v.maxExprDepth {
		v.failExprDepth()
		return next
	}
	maxD := next
	update := func(d int) {
		if d > maxD {
			maxD = d
		}
	}
	switch n := e.(type) {
	case *ast.UnaryOp:
		update(v.measureExpr(n.Expr, next))
	case *ast.BinaryOp:
		update(v.measureExpr(n.Left, next))
		update(v.measureExpr(n.Right, next))
	case *ast.ParenExpr:
		update(v.measureExpr(n.Expr, next))
	case *ast.CollateExpr:
		update(v.measureExpr(n.Expr, next))
	case *ast.IsNullExpr:
		update(v.measureExpr(n.Expr, next))
	case *ast.IsDistinctFromExpr:
		update(v.measureExpr(n.Left, next))
		update(v.measureExpr(n.Right, next))
	case *ast.BetweenExpr:
		update(v.measureExpr(n.Expr, next))
		update(v.measureExpr(n.Lower, next))
		update(v.measureExpr(n.Upper, next))
	case *ast.LikeExpr:
		update(v.measureExpr(n.Expr, next))
		update(v.measureExpr(n.Pattern, next))
		update(v.measureExpr(n.Escape, next))
	case *ast.MatchExpr:
		update(v.measureExpr(n.Expr, next))
		update(v.measureExpr(n.Pattern, next))
	case *ast.InListExpr:
		update(v.measureExpr(n.Expr, next))
		for _, item := range n.Values {
			update(v.measureExpr(item, next))
		}
	case *ast.RowExpr:
		for _, item := range n.Values {
			update(v.measureExpr(item, next))
		}
	case *ast.FuncCall:
		for _, arg := range n.Args {
			update(v.measureExpr(arg, next))
		}
		for _, term := range n.OrderBy {
			update(v.measureExpr(term.Expr, next))
		}
		update(v.measureExpr(n.Filter, next))
		if n.Over != nil {
			for _, p := range n.Over.PartitionBy {
				update(v.measureExpr(p, next))
			}
			for _, term := range n.Over.OrderBy {
				update(v.measureExpr(term.Expr, next))
			}
		}
	case *ast.CaseExpr:
		update(v.measureExpr(n.CaseExpr, next))
		for _, w := range n.Whens {
			update(v.measureExpr(w.When, next))
			update(v.measureExpr(w.Then, next))
		}
		update(v.measureExpr(n.Else, next))
	case *ast.SubqueryExpr:
		// SQLite 3.55.0: SQLITE_LIMIT_EXPR_DEPTH counts nested subqueries.
		v.walkQuery(n.Query, next)
	case *ast.ExistsExpr:
		v.walkQuery(n.Query, next)
	case *ast.InSubqueryExpr:
		update(v.measureExpr(n.Expr, next))
		v.walkQuery(n.Query, next)
	}
	return maxD
}

func (v *limitValidator) walkWith(w *ast.WithClause, baseDepth int) {
	if w == nil || v.err != nil {
		return
	}
	for _, cte := range w.CTEs {
		v.cteCount++
		if v.maxCTEs > 0 && v.cteCount > v.maxCTEs {
			v.err = fmt.Errorf("too many CTEs")
			return
		}
		v.walkQuery(cte.Query, baseDepth+1)
		if cte.RecursiveQuery != nil {
			v.walkQuery(cte.RecursiveQuery, baseDepth+1)
		}
	}
}

func (v *limitValidator) walkFrom(item ast.FromItem, baseDepth int) {
	if item == nil || v.err != nil {
		return
	}
	switch n := item.(type) {
	case *ast.TableRef:
		for _, arg := range n.Args {
			v.checkExpr(arg, baseDepth)
		}
	case *ast.SubqueryRef:
		v.walkQuery(n.Query, baseDepth+1)
	case *ast.ParenJoinRef:
		v.walkFrom(n.Inner, baseDepth)
	case *ast.JoinExpr:
		v.walkFrom(n.Left, baseDepth)
		v.walkFrom(n.Right, baseDepth)
		v.checkExpr(n.On, baseDepth)
	}
}

func (v *limitValidator) walkQuery(q ast.Query, baseDepth int) {
	if q == nil || v.err != nil {
		return
	}
	if v.maxExprDepth > 0 && baseDepth > v.maxExprDepth {
		v.failExprDepth()
		return
	}
	switch s := q.(type) {
	case *ast.SelectStmt:
		v.walkWith(s.With, baseDepth)
		for _, c := range s.Cols {
			v.checkExpr(c.Expr, baseDepth)
		}
		v.walkFrom(s.From, baseDepth)
		v.checkExpr(s.Where, baseDepth)
		for _, g := range s.GroupBy {
			v.checkExpr(g, baseDepth)
		}
		v.checkExpr(s.Having, baseDepth)
		for _, o := range s.OrderBy {
			v.checkExpr(o.Expr, baseDepth)
		}
		v.checkExpr(s.Limit, baseDepth)
		v.checkExpr(s.Offset, baseDepth)
	case *ast.UnionStmt:
		v.walkWith(s.With, baseDepth)
		if s.Left != nil {
			v.walkQuery(s.Left, baseDepth)
		}
		if s.Right != nil {
			v.walkQuery(s.Right, baseDepth)
		}
		for _, o := range s.OrderBy {
			v.checkExpr(o.Expr, baseDepth)
		}
		v.checkExpr(s.Limit, baseDepth)
		v.checkExpr(s.Offset, baseDepth)
	}
}

func (v *limitValidator) walkStmt(stmt ast.Stmt, baseDepth int) {
	if stmt == nil || v.err != nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.SelectStmt:
		v.walkQuery(s, baseDepth)
	case *ast.UnionStmt:
		v.walkQuery(s, baseDepth)
	case *ast.InsertStmt:
		v.walkWith(s.With, baseDepth)
		for _, row := range s.Rows {
			for _, e := range row {
				v.checkExpr(e, baseDepth)
			}
		}
		if s.Select != nil {
			v.walkQuery(s.Select, baseDepth)
		}
		if s.Upsert != nil {
			for _, set := range s.Upsert.Sets {
				v.checkExpr(set.Expr, baseDepth)
			}
			v.checkExpr(s.Upsert.Where, baseDepth)
		}
		for _, rc := range s.Returning {
			v.checkExpr(rc.Expr, baseDepth)
		}
	case *ast.UpdateStmt:
		v.walkWith(s.With, baseDepth)
		for _, set := range s.Sets {
			v.checkExpr(set.Value, baseDepth)
		}
		v.walkFrom(s.From, baseDepth)
		v.checkExpr(s.Where, baseDepth)
		for _, o := range s.OrderBy {
			v.checkExpr(o.Expr, baseDepth)
		}
		if s.Limit != nil {
			v.checkExpr(s.Limit.N, baseDepth)
		}
		for _, rc := range s.Returning {
			v.checkExpr(rc.Expr, baseDepth)
		}
	case *ast.DeleteStmt:
		v.walkWith(s.With, baseDepth)
		v.checkExpr(s.Where, baseDepth)
		for _, o := range s.OrderBy {
			v.checkExpr(o.Expr, baseDepth)
		}
		if s.Limit != nil {
			v.checkExpr(s.Limit.N, baseDepth)
		}
		for _, rc := range s.Returning {
			v.checkExpr(rc.Expr, baseDepth)
		}
	case *ast.CreateTableStmt:
		for _, col := range s.Cols {
			v.checkExpr(col.Default, baseDepth)
			v.checkExpr(col.Check, baseDepth)
			v.checkExpr(col.Generated, baseDepth)
		}
		for _, c := range s.Constraints {
			v.checkExpr(c.Expr, baseDepth)
		}
		if s.AsSelect != nil {
			v.walkQuery(s.AsSelect, baseDepth)
		}
	case *ast.CreateIndexStmt:
		for _, k := range s.Keys {
			v.checkExpr(k.Expr, baseDepth)
		}
		v.checkExpr(s.Where, baseDepth)
	case *ast.CreateViewStmt:
		v.walkQuery(s.Query, baseDepth)
	case *ast.CreateTriggerStmt:
		if v.maxTriggerSteps > 0 && len(s.Bodies) > v.maxTriggerSteps {
			v.err = fmt.Errorf("too many statements in trigger")
			return
		}
		v.checkExpr(s.When, baseDepth)
		for _, body := range s.Bodies {
			v.walkStmt(body, baseDepth)
		}
	case *ast.AlterTableStmt:
		if s.NewCol != nil {
			v.checkExpr(s.NewCol.Default, baseDepth)
			v.checkExpr(s.NewCol.Check, baseDepth)
			v.checkExpr(s.NewCol.Generated, baseDepth)
		}
	case *ast.ExplainStmt:
		v.walkStmt(s.Statement, baseDepth)
	}
}
