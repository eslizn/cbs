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
	"github.com/eslizn/cbs/vtab"
)

// prepareInsert pre-resolves column mappings and pre-compiles row expressions
// for an INSERT...VALUES statement. The cached data is reused across Exec calls
// to eliminate per-exec column resolution and expression compilation overhead.
func (s *Stmt) prepareInsert(st *ast.InsertStmt) {
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		return
	}
	// INSERT ... SELECT can't be cached (plan depends on runtime).
	if st.Select != nil {
		return
	}
	// UPSERT / OR REPLACE / OR IGNORE need special conflict handling
	// that the cached path doesn't support yet — skip caching.
	if st.Upsert != nil || st.ConflictAction != "" {
		return
	}

	cols, explicitCount, _, err := resolveInsertColumns(tbl, st)
	if err != nil {
		return // column resolution error → skip cache
	}
	rows := make([][]exec.Eval, len(st.Rows))
	for i, row := range st.Rows {
		if !st.DefaultValues && len(row) != explicitCount {
			return // arity mismatch → skip cache; runtime path reports it
		}
		evals := make([]exec.Eval, len(cols))
		nExprs := len(row)
		for j, e := range row {
			ev, err := exec.Compile(e)
			if err != nil {
				return // compilation error at prepare time → skip cache
			}
			evals[j] = ev
		}
		for j := nExprs; j < len(cols); j++ {
			// A missing value defaults even when the INSERT omitted its column
			// list (where cols contains every table column).
			if ci := cols[j]; ci >= 0 && ci < len(tbl.Columns) && tbl.Columns[ci].Default != nil {
				de, err := exec.Compile(tbl.Columns[ci].Default)
				if err != nil {
					return
				}
				evals[j] = de
			} else {
				evals[j] = nullEval
			}
		}
		rows[i] = evals
	}
	s.cachedInserts = append(s.cachedInserts, cachedInsert{
		tbl:      tbl,
		cols:     cols,
		rowExprs: rows,
		isValues: true,
	})
}

// resolveInsertColumns resolves the target column list and compiles default
// expressions for columns not specified in the INSERT. explicitCount is the
// number of explicitly targeted columns before appended DEFAULT columns.
// Returns an error for unknown column names (matching the non-cached execInsert path).
func resolveInsertColumns(tbl *analyzer.Table, st *ast.InsertStmt) (cols []int, explicitCount int, defaults map[int]exec.Eval, err error) {
	if len(st.Cols) == 0 {
		cols = make([]int, len(tbl.Columns))
		for i := range tbl.Columns {
			cols[i] = i
		}
	} else {
		hasCmdCol := false
		if tbl.Virtual && tbl.VirtualTbl != nil {
			if cc, ok := tbl.VirtualTbl.(vtab.CommandColumn); ok {
				cmdName := cc.CommandColumn()
				for _, name := range st.Cols {
					if equalFold(cmdName, name) {
						hasCmdCol = true
						break
					}
				}
			}
		}
		cols = make([]int, 0, len(st.Cols))
		for _, name := range st.Cols {
			idx := -1
			for i, c := range tbl.Columns {
				if equalFold(c.Name, name) {
					idx = i
					break
				}
			}
			if idx < 0 && analyzer.HasRowID(tbl) {
				switch strings.ToLower(name) {
				case "rowid", "oid", "_rowid_":
					idx = -2 // converted to the executor's hidden-rowid sentinel below
				}
			}
			if idx < 0 {
				// FTS5 special-command column: the table's own name
				// (INSERT INTO t(t) VALUES('rebuild')).
				if tbl.Virtual && tbl.VirtualTbl != nil {
					if cc, ok := tbl.VirtualTbl.(vtab.CommandColumn); ok && equalFold(cc.CommandColumn(), name) {
						cols = append(cols, cmdColSentinel)
						continue
					}
				}
				if idx == -2 {
					cols = append(cols, -1)
					continue
				}
				// Hidden columns (rank) are read-only on normal INSERTs,
				// but carry the argument for FTS5 commands such as
				// INSERT INTO t(t, rank) VALUES('merge', 16).
				for _, hc := range tbl.HiddenColumns {
					if equalFold(hc.Name, name) {
						if hasCmdCol {
							cols = append(cols, cmdArgSentinel)
							goto nextCol
						}
						return nil, 0, nil, fmt.Errorf("table %s may not be modified", tbl.Name)
					}
				}
				return nil, 0, nil, fmt.Errorf("%w: column %s.%s", analyzer.ErrColumnNotFound, tbl.Name, name)
			}
			cols = append(cols, idx)
		nextCol:
		}
	}
	explicitCount = len(cols)
	defaults = make(map[int]exec.Eval)
	for i, col := range tbl.Columns {
		if col.Default == nil {
			continue
		}
		found := false
		for _, ci := range cols {
			if ci == i {
				found = true
				break
			}
		}
		if found {
			continue
		}
		// Add DEFAULT column to the column list so the evals include it.
		ev, compileErr := exec.Compile(col.Default)
		if compileErr == nil {
			cols = append(cols, i)
			defaults[i] = ev
		}
	}
	return cols, explicitCount, defaults, nil
}

// nullEval always returns NULL.
var nullEval = func(*exec.Row, *exec.EvalContext) (format.Value, error) {
	return format.Value{Kind: format.ValueNull}, nil
}

// cmdColSentinel marks the FTS5 special-command column (the table's own
// name) in an INSERT column list.
const cmdColSentinel = -3

// cmdArgSentinel marks an FTS5 hidden command-parameter column (e.g. rank)
// paired with cmdColSentinel in INSERT INTO t(t, rank) VALUES('merge', n).
const cmdArgSentinel = -4

// lookupCachedInsert finds a pre-compiled INSERT cache entry for tbl.
// Returns nil if no cache entry matches.
func (s *Stmt) lookupCachedInsert(tbl *analyzer.Table) *cachedInsert {
	for i := range s.cachedInserts {
		if s.cachedInserts[i].tbl == tbl {
			return &s.cachedInserts[i]
		}
	}
	return nil
}

// execCachedInsert executes a pre-compiled INSERT using the cached column
// mapping and expression evaluations. This skips column resolution and
// expression compilation entirely, saving ~2µs per exec.
func (s *Stmt) execCachedInsert(ctx context.Context, ci *cachedInsert, params *exec.EvalContext, onReturning func(int64, []format.Value)) (driver.Result, error) {
	if err := rejectGeneratedAssignments(ci.tbl, ci.cols); err != nil {
		return nil, err
	}
	// Reuse pre-compiled evals; they capture param positions and just need
	// the current params for evaluation.
	rows := ci.rowExprs

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ie := &exec.InsertExec{
			Tx: tx, Table: ci.tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s}, Cols: ci.cols, Rows: rows,
			Params:   params,
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Triggers:          s.conn.triggersFor(ci.tbl.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
			ConflictAction:    "",
			FK:                s.foreignKeyOptions(),
			OnReturning:       onReturning,
		}
		r, err := ie.Run(ctx)
		if err != nil {
			return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges}, false, err
		}
		return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges, insertedRowIDs: append([]int64(nil), r.InsertedRowIDs...)}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// dmlCatalog returns the catalog augmented with the statement's WITH
// CTEs (or the base catalog when there is no WITH prefix).
func (s *Stmt) dmlCatalog(w *ast.WithClause) (*analyzer.Catalog, error) {
	if w == nil {
		return s.catalog, nil
	}
	return analyzer.ProcessWithClause(w, s.catalog)
}

func queryWithClause(q ast.Query) *ast.WithClause {
	if u, ok := q.(*ast.UnionStmt); ok {
		return u.With
	}
	if s, ok := q.(*ast.SelectStmt); ok {
		return s.With
	}
	return nil
}

func (s *Stmt) queryCatalog(outerWith *ast.WithClause, q ast.Query) (*analyzer.Catalog, error) {
	cat, err := s.dmlCatalog(outerWith)
	if err != nil {
		return nil, err
	}
	if innerWith := queryWithClause(q); innerWith != nil {
		return analyzer.ProcessWithClause(innerWith, cat)
	}
	return cat, nil
}

func (s *Stmt) execInsert(ctx context.Context, st *ast.InsertStmt, params *exec.EvalContext) (driver.Result, error) {
	return s.execInsertCollect(ctx, st, params, nil)
}

func (s *Stmt) execInsertCollect(ctx context.Context, st *ast.InsertStmt, params *exec.EvalContext, onReturning func(int64, []format.Value)) (driver.Result, error) {
	defer s.conn.beginWriteTable(st.Table.Name)()
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		if view := s.catalog.LookupView(st.Table.Name); view != nil {
			return s.execInsteadOfInsert(ctx, st, view, params)
		}
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	// Virtual table insert: evaluate each row and route through the
	// module.
	if tbl.Virtual {
		if vt, ok := tbl.VirtualTbl.(vtab.Table); ok && vt != nil {
			return s.execVtabInsert(ctx, st, tbl, vt, params)
		}
	}

	// Fast path: reuse pre-compiled INSERT from Prepare cache.
	if ci := s.lookupCachedInsert(tbl); ci != nil && ci.isValues {
		return s.execCachedInsert(ctx, ci, params, onReturning)
	}

	// Resolve column list (shared with cached prepareInsert path).
	colIdxs, explicitCount, defaults, err := resolveInsertColumns(tbl, st)
	if err != nil {
		return nil, err
	}
	if err := rejectGeneratedAssignments(tbl, colIdxs); err != nil {
		return nil, err
	}
	// ON CONFLICT target columns must exist (SQLite reports this at
	// prepare time, not as a constraint violation).
	if st.Upsert != nil {
		for _, tc := range st.Upsert.Columns {
			found := false
			for _, c := range tbl.Columns {
				if strings.EqualFold(c.Name, tc) {
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("%w: %s", analyzer.ErrColumnNotFound, tc)
			}
		}
	}

	// INSERT ... SELECT form.
	if st.Select != nil {
		dmlCat, err := s.queryCatalog(st.With, st.Select)
		if err != nil {
			return nil, err
		}
		selAnalyzed, err := analyzer.AnalyzeQuery(st.Select, dmlCat)
		if err != nil {
			return nil, fmt.Errorf("insert-select: %w", err)
		}
		if len(selAnalyzed.OutputNames) != explicitCount {
			return nil, fmt.Errorf("%d values for %d columns", len(selAnalyzed.OutputNames), explicitCount)
		}
		readPgr := s.conn.activeReadPager()
		rowsVals, err := s.collectSelectRows(ctx, dmlCat, readPgr, selAnalyzed, params)
		if err != nil {
			return nil, err
		}
		var allRowEvals [][]exec.Eval
		for _, vals := range rowsVals {
			evals := make([]exec.Eval, len(colIdxs))
			n := len(vals)
			for j := 0; j < n; j++ {
				v := vals[j]
				evals[j] = func(*exec.Row, *exec.EvalContext) (format.Value, error) { return v, nil }
			}
			// fill remaining with pre-compiled defaults from resolveInsertColumns.
			for j := n; j < len(colIdxs); j++ {
				evals[j] = defaults[colIdxs[j]]
			}
			allRowEvals = append(allRowEvals, evals)
		}

		res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
			ie := &exec.InsertExec{
				Tx: tx, Table: tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s}, Cols: colIdxs, Rows: allRowEvals,
				Params:   params,
				PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
				Triggers:          s.conn.triggersFor(tbl.Name),
				RecursiveTriggers: s.recursiveTriggersEnabled(),
				ConflictAction:    st.ConflictAction,
				ConflictHandler:   s.upsertConflictHandler(st, tbl, tx, params, onReturning),
				FK:                s.foreignKeyOptions(),
				OnReturning:       onReturning,
			}
			r, err := ie.Run(ctx)
			if err != nil {
				return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges}, false, err
			}
			return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges, insertedRowIDs: append([]int64(nil), r.InsertedRowIDs...)}, false, nil
		})
		if err != nil {
			return res, err
		}
		return res, nil
	}

	rowEvals := make([][]exec.Eval, len(st.Rows))
	for i, row := range st.Rows {
		if !st.DefaultValues && len(row) != explicitCount {
			return nil, fmt.Errorf("%d values for %d columns", len(row), explicitCount)
		}
		evals := make([]exec.Eval, len(colIdxs))
		nExprs := len(row)
		for j, e := range row {
			ev, err := exec.Compile(e)
			if err != nil {
				return nil, err
			}
			evals[j] = ev
		}
		// fill remaining positions with default values.
		for j := nExprs; j < len(colIdxs); j++ {
			ci := colIdxs[j]
			if ci >= 0 && ci < len(tbl.Columns) && tbl.Columns[ci].Default != nil {
				ev, err := exec.Compile(tbl.Columns[ci].Default)
				if err != nil {
					evals[j] = nullEval
				} else {
					evals[j] = ev
				}
			} else {
				evals[j] = nullEval
			}
		}
		rowEvals[i] = evals
	}

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ie := &exec.InsertExec{
			Tx: tx, Table: tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s}, Cols: colIdxs, Rows: rowEvals,
			Params:   params,
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Triggers:          s.conn.triggersFor(tbl.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
			ConflictAction:    st.ConflictAction,
			ConflictHandler:   s.upsertConflictHandler(st, tbl, tx, params, onReturning),
			FK:                s.foreignKeyOptions(),
			OnReturning:       onReturning,
		}
		r, err := ie.Run(ctx)
		if err != nil {
			return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges}, false, err
		}
		return &ExecResult{rowsAffected: r.RowsAffected, lastInsertID: r.LastInsertID, lastInsertValid: r.LastInsertIDValid, indirectChanges: r.IndirectChanges, insertedRowIDs: append([]int64(nil), r.InsertedRowIDs...)}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

func (s *Stmt) openPlan(ctx context.Context, cat *analyzer.Catalog, readPgr pager.Pager, analyzed *analyzer.Analyzed, params *exec.EvalContext) (exec.Iterator, error) {
	if err := prepareExistsSubqueries(cat, readPgr, s.attached, analyzed, params); err != nil {
		return nil, err
	}
	plan, err := buildPlan(readPgr, s.attached, analyzed, params, nil)
	if err != nil {
		return nil, err
	}
	if err := plan.Open(ctx); err != nil {
		_ = plan.Close(context.Background())
		return nil, err
	}
	return plan, nil
}

func (s *Stmt) collectSelectRows(ctx context.Context, cat *analyzer.Catalog, readPgr pager.Pager, analyzed *analyzer.Analyzed, params *exec.EvalContext) ([][]format.Value, error) {
	plan, err := s.openPlan(ctx, cat, readPgr, analyzed, params)
	if err != nil {
		return nil, err
	}
	defer plan.Close(context.Background())
	var out [][]format.Value
	for {
		r, err := plan.Next(ctx)
		if err != nil {
			return nil, err
		}
		if r == nil {
			return out, nil
		}
		out = append(out, exec.CloneValues(r.Values))
	}
}

// prepareDmlSubqueries plans scalar/EXISTS/IN subqueries inside UPDATE
// SET and WHERE expressions.
func (s *Stmt) prepareDmlSubqueries(st *ast.UpdateStmt, cat *analyzer.Catalog, params *exec.EvalContext) error {
	readPgr := s.conn.activeReadPager()
	for _, us := range st.Sets {
		if err := walkPrepareExists(us.Value, cat, readPgr, s.attached, params, nil); err != nil {
			return err
		}
	}
	if st.Where != nil {
		return walkPrepareExists(st.Where, cat, readPgr, s.attached, params, nil)
	}
	return nil
}

// execUpdateFromCollect executes UPDATE ... FROM: the target table is joined
// with the FROM sources and SET/WHERE are evaluated over the joined rows.
func (s *Stmt) execUpdateFromCollect(ctx context.Context, st *ast.UpdateStmt, tbl *analyzer.Table, params *exec.EvalContext, onReturning func(int64, []format.Value)) (driver.Result, error) {
	dmlCat, err := s.dmlCatalog(st.With)
	if err != nil {
		return nil, err
	}
	ua, err := analyzer.AnalyzeUpdate(st, dmlCat)
	if err != nil {
		return nil, fmt.Errorf("update-from: %w", err)
	}
	readPgr := s.conn.activeReadPager()
	for _, src := range ua.Sources {
		if src.CTEAnalyzed != nil {
			if err := prepareExistsSubqueries(dmlCat, readPgr, s.attached, src.CTEAnalyzed, params); err != nil {
				return nil, err
			}
		}
		if src.CTERecursiveAnalyzed != nil {
			if err := prepareExistsSubqueries(dmlCat, readPgr, s.attached, src.CTERecursiveAnalyzed, params); err != nil {
				return nil, err
			}
		}
	}
	outer := &analyzer.OuterScope{Sources: ua.Sources, Aliases: ua.Aliases, Offsets: ua.ColumnOffsets}
	if err := walkJoinOnExists(ua.JoinTree, dmlCat, readPgr, s.attached, params, outer); err != nil {
		return nil, err
	}
	for _, us := range st.Sets {
		if err := walkPrepareExists(us.Value, dmlCat, readPgr, s.attached, params, outer); err != nil {
			return nil, err
		}
	}
	if st.Where != nil {
		if err := walkPrepareExists(st.Where, dmlCat, readPgr, s.attached, params, outer); err != nil {
			return nil, err
		}
	}
	cteScans, err := buildCteScans(readPgr, s.attached, ua.Sources, params, nil)
	if err != nil {
		return nil, err
	}
	idx := 0
	joinIt, err := buildFromItem(readPgr, s.attached, ua.JoinTree, ua.Sources, ua.ColumnOffsets, &idx, params, cteScans, false, nil)
	if err != nil {
		return nil, err
	}
	rowidSlot := -1
	if analyzer.HasRowID(tbl) {
		rowidSlot = ua.TargetOffset + ua.TargetWidth
	}
	sets := make([]exec.UpdateSet, len(st.Sets))
	for i, us := range st.Sets {
		ordinal := -1
		for j, c := range tbl.Columns {
			if strings.EqualFold(c.Name, us.Column) {
				ordinal = j
				break
			}
		}
		if ordinal < 0 {
			return nil, fmt.Errorf("%w: column %s", analyzer.ErrColumnNotFound, us.Column)
		}
		if tbl.Columns[ordinal].Generated != nil {
			return nil, fmt.Errorf("cannot UPDATE generated column %s", us.Column)
		}
		ev, err := exec.Compile(us.Value)
		if err != nil {
			return nil, err
		}
		sets[i] = exec.UpdateSet{ColIdx: ordinal, Eval: ev}
	}
	var where exec.Eval
	if st.Where != nil {
		var err error
		where, err = exec.Compile(st.Where)
		if err != nil {
			return nil, err
		}
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ue := &exec.UpdateExec{
			Tx: tx, Table: tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s},
			Sets: sets, Where: where, Params: params,
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			ConflictAction:    st.ConflictAction,
			FK:                s.foreignKeyOptions(),
			Triggers:          s.conn.triggersFor(tbl.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
			Join:              joinIt,
			TargetOffset:      ua.TargetOffset,
			TargetRowIDSlot:   rowidSlot,
			OnReturning:       onReturning,
		}
		r, err := ue.RunJoin(ctx)
		if err != nil {
			return &ExecResult{rowsAffected: r.RowsAffected, indirectChanges: r.IndirectChanges}, false, err
		}
		return &ExecResult{rowsAffected: r.RowsAffected, indirectChanges: r.IndirectChanges}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

func (s *Stmt) execUpdate(ctx context.Context, st *ast.UpdateStmt, params *exec.EvalContext) (driver.Result, error) {
	return s.execUpdateCollect(ctx, st, params, nil)
}

func (s *Stmt) execUpdateCollect(ctx context.Context, st *ast.UpdateStmt, params *exec.EvalContext, onReturning func(int64, []format.Value)) (driver.Result, error) {
	defer s.conn.beginWriteTable(st.Table.Name)()
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		if view := s.catalog.LookupView(st.Table.Name); view != nil {
			return s.execInsteadOfViewUpdate(ctx, st, view, params)
		}
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	if tbl.Virtual {
		if vt, ok := tbl.VirtualTbl.(vtab.Table); ok && vt != nil {
			return s.execVtabUpdate(ctx, st, tbl, vt, params)
		}
	}
	if st.From != nil {
		return s.execUpdateFromCollect(ctx, st, tbl, params, onReturning)
	}

	// Bind column references in WHERE and SET RHS first, plan any
	// scalar/EXISTS/IN subqueries inside them, and only then compile.
	if st.Where != nil {
		if err := bindExprColumns(st.Where, tbl); err != nil {
			return nil, err
		}
	}
	sets := make([]exec.UpdateSet, len(st.Sets))
	for i, us := range st.Sets {
		idx := -1
		for j, c := range tbl.Columns {
			if equalFold(c.Name, us.Column) {
				idx = j
				break
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("%w: column %s", analyzer.ErrColumnNotFound, us.Column)
		}
		if tbl.Columns[idx].Generated != nil {
			return nil, fmt.Errorf("cannot UPDATE generated column %s", us.Column)
		}
		// SET RHS: bind any column refs to the table.
		if err := bindExprColumns(us.Value, tbl); err != nil {
			return nil, err
		}
		sets[i] = exec.UpdateSet{ColIdx: idx}
	}
	// Plan scalar/EXISTS/IN subqueries inside SET/WHERE, then compile.
	dmlCat, err := s.dmlCatalog(st.With)
	if err != nil {
		return nil, err
	}
	if err := s.prepareDmlSubqueries(st, dmlCat, params); err != nil {
		return nil, err
	}
	var sels exec.Eval
	if st.Where != nil {
		sels, err = exec.Compile(st.Where)
		if err != nil {
			return nil, err
		}
	}
	for i, us := range st.Sets {
		ev, err := exec.Compile(us.Value)
		if err != nil {
			return nil, err
		}
		sets[i].Eval = ev
	}

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ue := &exec.UpdateExec{
			Tx: tx, Table: tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s}, Sets: sets, Where: sels, Params: params,
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			ConflictAction:    st.ConflictAction,
			FK:                s.foreignKeyOptions(),
			Triggers:          s.conn.triggersFor(tbl.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
			OnReturning:       onReturning,
		}
		r, err := ue.Run(ctx)
		if err != nil {
			return &ExecResult{rowsAffected: r.RowsAffected, indirectChanges: r.IndirectChanges}, false, err
		}
		return &ExecResult{rowsAffected: r.RowsAffected, indirectChanges: r.IndirectChanges}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// rejectGeneratedAssignments prevents direct writes to GENERATED ALWAYS
// columns. Their values are computed by the executor only when base columns
// change; silently overwriting an explicit user value is not SQLite behavior.
func rejectGeneratedAssignments(table *analyzer.Table, columns []int) error {
	for _, index := range columns {
		if index >= 0 && index < len(table.Columns) && table.Columns[index].Generated != nil {
			return fmt.Errorf("cannot INSERT into generated column %s", table.Columns[index].Name)
		}
	}
	return nil
}

func (s *Stmt) execDelete(ctx context.Context, st *ast.DeleteStmt, params *exec.EvalContext) (driver.Result, error) {
	return s.execDeleteCollect(ctx, st, params, nil)
}

func (s *Stmt) execDeleteCollect(ctx context.Context, st *ast.DeleteStmt, params *exec.EvalContext, onReturning func(int64, []format.Value)) (driver.Result, error) {
	defer s.conn.beginWriteTable(st.Table.Name)()
	tbl := s.catalog.Lookup(st.Table.Name)
	if tbl == nil {
		if view := s.catalog.LookupView(st.Table.Name); view != nil {
			return s.execInsteadOfViewDelete(ctx, st, view, params)
		}
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table.Name)
	}
	if tbl.Virtual {
		if vt, ok := tbl.VirtualTbl.(vtab.Table); ok && vt != nil {
			return s.execVtabDelete(ctx, st, tbl, vt, params)
		}
	}
	if st.Where != nil {
		if err := bindExprColumns(st.Where, tbl); err != nil {
			return nil, err
		}
		dmlCat, err := s.dmlCatalog(st.With)
		if err != nil {
			return nil, err
		}
		if err := walkPrepareExists(st.Where, dmlCat, s.conn.activeReadPager(), s.attached, params, nil); err != nil {
			return nil, err
		}
	}
	var wherEval exec.Eval
	if st.Where != nil {
		var err error
		wherEval, err = exec.Compile(st.Where)
		if err != nil {
			return nil, err
		}
	}

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		de := &exec.DeleteExec{
			Tx: tx, Table: tbl, Catalog: triggerCatalog{exec.WrapCatalog(s.catalog), s}, Where: wherEval, Params: params,
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			FK:                s.foreignKeyOptions(),
			Triggers:          s.conn.triggersFor(tbl.Name),
			RecursiveTriggers: s.recursiveTriggersEnabled(),
			OnReturning:       onReturning,
		}
		r, err := de.Run(ctx)
		if err != nil {
			return &ExecResult{rowsAffected: r.RowsAffected, indirectChanges: r.IndirectChanges}, false, err
		}
		return &ExecResult{rowsAffected: r.RowsAffected, indirectChanges: r.IndirectChanges}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// compileWhereForTable binds ColumnRef.Resolved against tbl and compiles
// the (optional) WHERE clause.
func (s *Stmt) compileWhereForTable(where ast.Expr, tbl *analyzer.Table) (exec.Eval, error) {
	if where == nil {
		return nil, nil
	}
	if err := bindExprColumns(where, tbl); err != nil {
		return nil, err
	}
	return exec.Compile(where)
}

// bindExprColumns walks an expression tree and binds any ColumnRef to tbl.
// Used for DML (UPDATE/DELETE) WHERE / SET RHS where the analyzer's
// general path isn't a great fit (we don't go through Analyze for DML in
// we bind directly).
func bindExprColumns(e ast.Expr, tbl *analyzer.Table) error {
	if e == nil {
		return nil
	}
	switch v := e.(type) {
	case *ast.Literal, *ast.Param:
		return nil
	case *ast.ColumnRef:
		idx := -1
		for i, c := range tbl.Columns {
			if equalFold(c.Name, v.Column) {
				idx = i
				break
			}
		}
		if idx < 0 {
			if analyzer.HasRowID(tbl) {
				switch strings.ToLower(v.Column) {
				case "rowid", "oid", "_rowid_":
					// Hidden rowid slot: SlotIndex = len(Columns).
					v.Resolved = &ast.ResolvedColumn{
						TableIndex: 0, ColIndex: -1, SlotIndex: len(tbl.Columns),
						Name: v.Column, Affinity: uint8(analyzer.AffinityInteger),
					}
					return nil
				}
			}
			return fmt.Errorf("%w: %s", analyzer.ErrColumnNotFound, v.Column)
		}
		v.Resolved = &ast.ResolvedColumn{
			TableIndex: 0, ColIndex: idx, SlotIndex: idx, Name: tbl.Columns[idx].Name,
			Affinity: uint8(tbl.Columns[idx].Affinity), Collation: tbl.Columns[idx].Collation,
		}
		return nil
	case *ast.UnaryOp:
		return bindExprColumns(v.Expr, tbl)
	case *ast.IsDistinctFromExpr:
		if err := bindExprColumns(v.Left, tbl); err != nil {
			return err
		}
		return bindExprColumns(v.Right, tbl)
	case *ast.BinaryOp:
		if err := bindExprColumns(v.Left, tbl); err != nil {
			return err
		}
		return bindExprColumns(v.Right, tbl)
	case *ast.FuncCall:
		for _, a := range v.Args {
			if err := bindExprColumns(a, tbl); err != nil {
				return err
			}
		}
		if v.Filter != nil {
			if err := bindExprColumns(v.Filter, tbl); err != nil {
				return err
			}
		}
		return nil
	case *ast.CaseExpr:
		if v.CaseExpr != nil {
			if err := bindExprColumns(v.CaseExpr, tbl); err != nil {
				return err
			}
		}
		for i := range v.Whens {
			if err := bindExprColumns(v.Whens[i].When, tbl); err != nil {
				return err
			}
			if err := bindExprColumns(v.Whens[i].Then, tbl); err != nil {
				return err
			}
		}
		return bindExprColumns(v.Else, tbl)
	case *ast.IsNullExpr:
		return bindExprColumns(v.Expr, tbl)
	case *ast.InListExpr:
		if err := bindExprColumns(v.Expr, tbl); err != nil {
			return err
		}
		for _, x := range v.Values {
			if err := bindExprColumns(x, tbl); err != nil {
				return err
			}
		}
		return nil
	case *ast.BetweenExpr:
		if err := bindExprColumns(v.Expr, tbl); err != nil {
			return err
		}
		if err := bindExprColumns(v.Lower, tbl); err != nil {
			return err
		}
		return bindExprColumns(v.Upper, tbl)
	case *ast.LikeExpr:
		if err := bindExprColumns(v.Expr, tbl); err != nil {
			return err
		}
		if err := bindExprColumns(v.Pattern, tbl); err != nil {
			return err
		}
		return bindExprColumns(v.Escape, tbl)
	case *ast.ParenExpr:
		return bindExprColumns(v.Expr, tbl)
	case *ast.InSubqueryExpr:
		// Bind the IN operand; the subquery body is analyzed separately.
		return bindExprColumns(v.Expr, tbl)
	case *ast.ExistsExpr:
		return nil
	case *ast.SubqueryExpr:
		return nil
	case *ast.CollateExpr:
		return bindExprColumns(v.Expr, tbl)
	case *ast.MatchExpr:
		if err := bindExprColumns(v.Expr, tbl); err != nil {
			return err
		}
		return bindExprColumns(v.Pattern, tbl)
	case *ast.RowExpr:
		for _, x := range v.Values {
			if err := bindExprColumns(x, tbl); err != nil {
				return err
			}
		}
		return nil
	}
	return nil
}
