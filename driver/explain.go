package driver

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

// queryExplain implements EXPLAIN and EXPLAIN QUERY PLAN. CBS is a
// tree-walking interpreter, not a VDBE virtual machine, so the opcode
// listing is a stable, documented operator tree instead of bytecode: one
// row per operator with the SQLite-compatible column layout
// (addr, opcode, p1, p2, p3, p4, p5, comment). EXPLAIN QUERY PLAN returns
// the SQLite-compatible (id, parent, notused, detail) tree of the same
// operators, with parent links mirroring the operator nesting.
func (s *Stmt) queryExplain(ctx context.Context, st *ast.ExplainStmt, params []format.Value) (driver.Rows, error) {
	eval := exec.NewEvalContext(ctx, params, s.conn.runtime)
	root, err := s.explainInnerPlan(st.Statement, eval)
	if err != nil {
		return nil, err
	}
	if st.QueryPlan {
		cols := []string{"id", "parent", "notused", "detail"}
		if root == nil {
			return &multiRowRows{cols: cols}, nil
		}
		var (
			rows [][]driver.Value
			next int
		)
		var walk func(n *exec.PlanNode, parent int)
		walk = func(n *exec.PlanNode, parent int) {
			id := next
			next++
			detail := n.Op
			if n.Detail != "" {
				detail += " " + n.Detail
			}
			rows = append(rows, []driver.Value{int64(id), int64(parent), int64(0), detail})
			for _, child := range n.Children {
				walk(child, id)
			}
		}
		walk(root, -1)
		return &multiRowRows{cols: cols, rows: rows}, nil
	}
	// Opcode form: one row per operator.
	cols := []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}
	if root == nil {
		root = &exec.PlanNode{Op: "EXEC", Detail: explainStatementKind(st.Statement)}
	}
	var (
		rows [][]driver.Value
		addr int
	)
	var walk func(n *exec.PlanNode)
	walk = func(n *exec.PlanNode) {
		var p4 any
		if n.Detail != "" {
			p4 = n.Detail
		}
		rows = append(rows, []driver.Value{int64(addr), n.Op, int64(0), int64(0), int64(0), p4, int64(0), ""})
		addr++
		for _, child := range n.Children {
			walk(child)
		}
	}
	walk(root)
	return &multiRowRows{cols: cols, rows: rows}, nil
}

// explainInnerPlan builds the plan for the statement inside EXPLAIN
// without executing it, and describes it as an operator tree. Statements
// whose reference plan is empty (INSERT VALUES, DDL, PRAGMA, ANALYZE,
// VACUUM, ...) yield a nil tree: EXPLAIN QUERY PLAN then returns zero
// rows, matching the reference.
func (s *Stmt) explainInnerPlan(stmt ast.Stmt, eval *exec.EvalContext) (*exec.PlanNode, error) {
	switch inner := stmt.(type) {
	case *ast.SelectStmt:
		a, err := analyzer.Analyze(inner, s.catalog)
		if err != nil {
			return nil, err
		}
		if err := prepareExistsSubqueries(s.catalog, s.conn.pager, s.attached, a, eval); err != nil {
			return nil, err
		}
		it, err := buildPlan(s.conn.pager, s.attached, a, eval, nil)
		if err != nil {
			return nil, err
		}
		return exec.DescribePlan(it), nil
	case *ast.UnionStmt:
		unionA, err := analyzer.AnalyzeQuery(inner, s.catalog)
		if err != nil {
			return nil, err
		}
		if err := prepareExistsSubqueries(s.catalog, s.conn.pager, s.attached, unionA, eval); err != nil {
			return nil, err
		}
		it, err := buildPlan(s.conn.pager, s.attached, unionA, eval, nil)
		if err != nil {
			return nil, err
		}
		return exec.DescribePlan(it), nil
	case *ast.InsertStmt:
		if inner.Select != nil {
			dmlCat, err := s.queryCatalog(inner.With, inner.Select)
			if err != nil {
				return nil, err
			}
			a, err := analyzer.AnalyzeQuery(inner.Select, dmlCat)
			if err != nil {
				return nil, err
			}
			if err := prepareExistsSubqueries(dmlCat, s.conn.pager, s.attached, a, eval); err != nil {
				return nil, err
			}
			it, err := buildPlan(s.conn.pager, s.attached, a, eval, nil)
			if err != nil {
				return nil, err
			}
			return exec.DescribePlan(it), nil
		}
		// INSERT VALUES: the reference plan is empty.
		return nil, nil
	case *ast.UpdateStmt:
		if err := s.explainTargetExists(inner.Table); err != nil {
			return nil, err
		}
		name := inner.Table.Name
		if inner.Table.Schema != "" {
			name = inner.Table.Schema + "." + name
		}
		return &exec.PlanNode{Op: "SCAN", Detail: name}, nil
	case *ast.DeleteStmt:
		if err := s.explainTargetExists(inner.Table); err != nil {
			return nil, err
		}
		name := inner.Table.Name
		if inner.Table.Schema != "" {
			name = inner.Table.Schema + "." + name
		}
		return &exec.PlanNode{Op: "SCAN", Detail: name}, nil
	default:
		return nil, nil
	}
}

// explainTargetExists mirrors the reference's prepare-time error for
// EXPLAIN of DML against a missing table.
func (s *Stmt) explainTargetExists(ref *ast.TableRef) error {
	if ref.Schema == "" || strings.EqualFold(ref.Schema, "main") {
		if s.catalog.Lookup(ref.Name) != nil || s.catalog.LookupView(ref.Name) != nil {
			return nil
		}
		return fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, ref.Name)
	}
	adb, ok := s.conn.attached[strings.ToLower(ref.Schema)]
	if !ok || adb == nil || adb.catalog.Lookup(ref.Name) == nil {
		return fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, ref.Name)
	}
	return nil
}

// explainStatementKind names the statement for the single EXEC row emitted
// by the opcode form for statements without a scan plan.
func explainStatementKind(stmt ast.Stmt) string {
	switch t := stmt.(type) {
	case *ast.CreateTableStmt:
		return "CREATE TABLE " + t.Name
	case *ast.CreateIndexStmt:
		return "CREATE INDEX " + t.Name
	case *ast.DropTableStmt:
		return "DROP TABLE " + t.Name
	case *ast.DropIndexStmt:
		return "DROP INDEX " + t.Name
	case *ast.DropViewStmt:
		return "DROP VIEW " + t.Name
	case *ast.DropTriggerStmt:
		return "DROP TRIGGER " + t.Name
	case *ast.CreateViewStmt:
		return "CREATE VIEW " + t.Name
	case *ast.CreateTriggerStmt:
		return "CREATE TRIGGER " + t.Name
	case *ast.CreateVirtualTableStmt:
		return "CREATE VIRTUAL TABLE " + t.Name
	case *ast.AlterTableStmt:
		return "ALTER TABLE " + t.Name
	case *ast.AnalyzeStmt:
		return "ANALYZE"
	case *ast.ReindexStmt:
		return "REINDEX"
	case *ast.VacuumStmt:
		return "VACUUM"
	case *ast.PragmaStmt:
		return "PRAGMA " + t.Name
	case *ast.BeginStmt:
		return "BEGIN"
	case *ast.CommitStmt:
		return "COMMIT"
	case *ast.RollbackStmt:
		return "ROLLBACK"
	case *ast.SavepointStmt:
		return "SAVEPOINT"
	case *ast.AttachStmt:
		return "ATTACH DATABASE"
	case *ast.DetachStmt:
		return "DETACH DATABASE"
	default:
		return fmt.Sprintf("%T", stmt)
	}
}
