package driver

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

// insteadOfTriggers returns the INSTEAD OF triggers for the given view and
// event.
func insteadOfTriggers(catalog *analyzer.Catalog, viewName string, event ast.TriggerEvent) []*analyzer.TriggerInfo {
	var out []*analyzer.TriggerInfo
	for _, t := range catalog.TriggersFor(viewName) {
		if t.Stmt != nil && t.Stmt.Timing == ast.TriggerInsteadOf && t.Stmt.Event == event {
			out = append(out, t)
		}
	}
	return out
}

// viewOutputColumns returns the synthetic output columns of a view, honoring
// a declared column list (CREATE VIEW v(a, b)) over the inferred names.
func viewOutputColumns(view *analyzer.View, viewAnalyzed *analyzer.Analyzed) []analyzer.Column {
	cols := make([]analyzer.Column, len(viewAnalyzed.OutputNames))
	for i, name := range viewAnalyzed.OutputNames {
		if i < len(view.Columns) && view.Columns[i] != "" {
			name = view.Columns[i]
		}
		cols[i] = analyzer.Column{Name: name, Affinity: analyzer.AffinityNone}
	}
	return cols
}

// viewTable analyzes a view definition and builds the synthetic table and
// analyzed select used to materialize view rows for INSTEAD OF triggers.
func (s *Stmt) viewTable(view *analyzer.View) (*analyzer.Table, *analyzer.Analyzed, error) {
	viewAnalyzed, err := analyzer.AnalyzeQuery(view.Stmt, s.catalog)
	if err != nil {
		return nil, nil, err
	}
	cols := viewOutputColumns(view, viewAnalyzed)
	return &analyzer.Table{Name: view.Name, Columns: cols}, viewAnalyzed, nil
}

// execInsteadOfViewUpdate handles UPDATE on a view carrying an INSTEAD OF
// UPDATE trigger: the affected view rows are materialized through the view
// query with the DML WHERE applied, and the trigger program runs per row
// with OLD and NEW images.
func (s *Stmt) execInsteadOfViewUpdate(ctx context.Context, st *ast.UpdateStmt, view *analyzer.View, params *exec.EvalContext) (driver.Result, error) {
	triggers := insteadOfTriggers(s.catalog, view.Name, ast.TriggerUpdate)
	if len(triggers) == 0 {
		return nil, fmt.Errorf("cannot modify %s because it is a view", view.Name)
	}
	viewTable, _, err := s.viewTable(view)
	if err != nil {
		return nil, err
	}
	// Compile the SET assignments against the view's output columns.
	type setEval struct {
		col int
		ev  exec.Eval
	}
	var sets []setEval
	for _, us := range st.Sets {
		idx := -1
		for i, c := range viewTable.Columns {
			if equalFold(c.Name, us.Column) {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("table %s has no column named %s", view.Name, us.Column)
		}
		if err := bindExprColumns(us.Value, viewTable); err != nil {
			return nil, err
		}
		ev, err := exec.Compile(us.Value)
		if err != nil {
			return nil, err
		}
		sets = append(sets, setEval{col: idx, ev: ev})
	}

	// Materialize all view rows and apply the DML WHERE in the driver loop
	// (evaluated against the view's output columns).
	viewAnalyzed, err := analyzer.AnalyzeQuery(view.Stmt, s.catalog)
	if err != nil {
		return nil, err
	}
	where, err := s.prepareDMLWhere(st.With, st.Where, viewTable, s.conn.activeReadPager(), params)
	if err != nil {
		return nil, err
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		it, err := s.openPlan(ctx, s.catalog, tx.AsReader(), viewAnalyzed, params)
		if err != nil {
			return nil, false, err
		}
		defer it.Close(context.Background())
		var affected, indirect int64
		for {
			row, err := it.Next(ctx)
			if err != nil {
				return nil, false, err
			}
			if row == nil {
				break // iterator EOF
			}
			if where != nil {
				v, err := where(row, params)
				if err != nil {
					return nil, false, err
				}
				if v.Kind == format.ValueNull || (v.Kind == format.ValueInt && v.Int == 0) || (v.Kind == format.ValueFloat && v.Float == 0) {
					continue
				}
			}
			oldVals := exec.CloneValues(row.Values)
			newVals := exec.CloneValues(oldVals)
			for _, se := range sets {
				v, err := se.ev(&exec.Row{Values: oldVals}, params)
				if err != nil {
					return nil, false, err
				}
				newVals[se.col] = v
			}
			changes, err := exec.FireInsteadOf(ctx, tx, exec.WrapCatalog(s.catalog), viewTable,
				triggers, oldVals, newVals, params,
				s.conn.hdr.PageSize, uint32(s.conn.hdr.ReservedPerPage), s.foreignKeyOptions(), nil, 0, s.recursiveTriggersEnabled())
			if err != nil {
				return nil, false, err
			}
			affected++
			indirect += changes
		}
		return &ExecResult{rowsAffected: affected, indirectChanges: indirect}, false, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// execInsteadOfViewDelete handles DELETE on a view carrying an INSTEAD OF
// DELETE trigger.
func (s *Stmt) execInsteadOfViewDelete(ctx context.Context, st *ast.DeleteStmt, view *analyzer.View, params *exec.EvalContext) (driver.Result, error) {
	triggers := insteadOfTriggers(s.catalog, view.Name, ast.TriggerDelete)
	if len(triggers) == 0 {
		return nil, fmt.Errorf("cannot modify %s because it is a view", view.Name)
	}
	viewTable, _, err := s.viewTable(view)
	if err != nil {
		return nil, err
	}
	viewAnalyzed, err := analyzer.AnalyzeQuery(view.Stmt, s.catalog)
	if err != nil {
		return nil, err
	}
	where, err := s.prepareDMLWhere(st.With, st.Where, viewTable, s.conn.activeReadPager(), params)
	if err != nil {
		return nil, err
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		it, err := s.openPlan(ctx, s.catalog, tx.AsReader(), viewAnalyzed, params)
		if err != nil {
			return nil, false, err
		}
		defer it.Close(context.Background())
		var affected, indirect int64
		for {
			row, err := it.Next(ctx)
			if err != nil {
				return nil, false, err
			}
			if row == nil {
				break // iterator EOF
			}
			if where != nil {
				v, err := where(row, params)
				if err != nil {
					return nil, false, err
				}
				if v.Kind == format.ValueNull || (v.Kind == format.ValueInt && v.Int == 0) || (v.Kind == format.ValueFloat && v.Float == 0) {
					continue
				}
			}
			oldVals := exec.CloneValues(row.Values)
			changes, err := exec.FireInsteadOf(ctx, tx, exec.WrapCatalog(s.catalog), viewTable,
				triggers, oldVals, nil, params,
				s.conn.hdr.PageSize, uint32(s.conn.hdr.ReservedPerPage), s.foreignKeyOptions(), nil, 0, s.recursiveTriggersEnabled())
			if err != nil {
				return nil, false, err
			}
			affected++
			indirect += changes
		}
		return &ExecResult{rowsAffected: affected, indirectChanges: indirect}, false, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// execInsteadOfInsert handles INSERT INTO view when the view carries an
// INSTEAD OF INSERT trigger: the trigger program runs with the NEW row and
// performs the real DML itself (SQLite view semantics).
func (s *Stmt) execInsteadOfInsert(ctx context.Context, st *ast.InsertStmt, view *analyzer.View, params *exec.EvalContext) (driver.Result, error) {
	if st.Select != nil {
		return nil, fmt.Errorf("INSERT INTO view ... SELECT is not supported by INSTEAD OF triggers")
	}
	triggers := insteadOfTriggers(s.catalog, view.Name, ast.TriggerInsert)
	if len(triggers) == 0 {
		return nil, fmt.Errorf("cannot modify %s because it is a view", view.Name)
	}
	viewAnalyzed, err := analyzer.AnalyzeQuery(view.Stmt, s.catalog)
	if err != nil {
		return nil, err
	}
	cols := viewOutputColumns(view, viewAnalyzed)
	viewTable := &analyzer.Table{Name: view.Name, Columns: cols}
	colIdxs := make([]int, 0, len(cols))
	if len(st.Cols) == 0 {
		for i := range cols {
			colIdxs = append(colIdxs, i)
		}
	} else {
		for _, name := range st.Cols {
			found := false
			for i, c := range cols {
				if strings.EqualFold(c.Name, name) {
					colIdxs = append(colIdxs, i)
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("table %s has no column named %s", view.Name, name)
			}
		}
	}
	rowsVals := make([][]format.Value, len(st.Rows))
	for i, row := range st.Rows {
		newVals := make([]format.Value, len(cols))
		for k := range newVals {
			newVals[k] = format.Value{Kind: format.ValueNull}
		}
		for j, expr := range row {
			if j >= len(colIdxs) {
				return nil, fmt.Errorf("INSERT has %d values but the view has %d columns", len(row), len(colIdxs))
			}
			evaluator, err := exec.Compile(expr)
			if err != nil {
				return nil, err
			}
			v, err := evaluator(nil, params)
			if err != nil {
				return nil, err
			}
			newVals[colIdxs[j]] = v
		}
		rowsVals[i] = newVals
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		var indirect int64
		for _, newVals := range rowsVals {
			changes, err := exec.FireInsteadOf(ctx, tx, exec.WrapCatalog(s.catalog), viewTable,
				triggers, nil, newVals, params,
				s.conn.hdr.PageSize, uint32(s.conn.hdr.ReservedPerPage), s.foreignKeyOptions(), nil, 0, s.recursiveTriggersEnabled())
			if err != nil {
				return nil, false, err
			}
			indirect += changes
		}
		return &ExecResult{rowsAffected: int64(len(rowsVals)), indirectChanges: indirect}, false, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
