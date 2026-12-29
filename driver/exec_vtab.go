package driver

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	sqlparser "github.com/eslizn/cbs/sql/parser"
	"github.com/eslizn/cbs/vtab"
)

func (s *Stmt) execCreateVirtualTable(ctx context.Context, st *ast.CreateVirtualTableStmt) (driver.Result, error) {
	if err := s.conn.guardDDL(st.Name); err != nil {
		return nil, err
	}
	if queryOnly, _ := s.conn.runtime.Pragma("query_only"); queryOnly.Int != 0 {
		return nil, errs.New(errs.ReadOnly, "attempt to write a readonly database")
	}
	if s.catalog.Lookup(st.Name) != nil {
		return nil, fmt.Errorf("table %s already exists", st.Name)
	}
	mod, ok := vtab.Registry[strings.ToLower(st.Module)]
	if !ok {
		return nil, fmt.Errorf("vtab: unknown module %q", st.Module)
	}
	args := append([]string{st.Name}, st.Args...)
	tbl, err := mod.Create(args)
	if err != nil {
		// Module errors surface verbatim so their text matches the
		// reference (SQLite reports the module's pzErr unchanged).
		return nil, err
	}
	// Persistent modules (RTree, FTS5) get the connection's shadow-table
	// store so their data survives through the shadow tables.
	if storer, ok := tbl.(vtab.Storer); ok {
		storer.SetStore(s.conn.vtabShadowStore())
	}
	// Prepare the virtual table catalog entry (added inside withTx so a failed
	// or read-only transaction cannot leak it into s.catalog).
	sch := tbl.Schema()
	cols := make([]analyzer.Column, len(sch.Names))
	for i, name := range sch.Names {
		aff := analyzer.AffinityText
		if i < len(sch.Affinity) {
			switch strings.ToUpper(sch.Affinity[i]) {
			case "INTEGER":
				aff = analyzer.AffinityInteger
			case "REAL":
				aff = analyzer.AffinityReal
			case "BLOB":
				aff = analyzer.AffinityBlob
			}
		}
		cols[i] = analyzer.Column{Name: name, Affinity: aff}
	}
	at := &analyzer.Table{
		Name:          st.Name,
		Columns:       cols,
		HiddenColumns: vtabHiddenColumns(tbl),
		Virtual:       true,
		VirtualTbl:    tbl,
		VirtualMod:    strings.ToLower(st.Module),
	}

	// Persist the schema row so the virtual table survives reopen.
	// SQLite stores the CREATE VIRTUAL TABLE statement in sqlite_schema
	// with rootpage 0.
	sqlText := "CREATE VIRTUAL TABLE " + quoteIdent(st.Name) + " USING " + st.Module
	if len(st.Args) > 0 {
		sqlText += "(" + strings.Join(st.Args, ", ") + ")"
	}
	_, err = s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		// The virtual table's schema row first (SQLite writes it before
		// xCreate runs), then the shadow tables, then module shadow
		// initialization — all in one transaction.
		values := []format.Value{
			{Kind: format.ValueText, Bytes: []byte("table")},
			{Kind: format.ValueText, Bytes: []byte(st.Name)},
			{Kind: format.ValueText, Bytes: []byte(st.Name)},
			{Kind: format.ValueInt, Int: 0},
			{Kind: format.ValueText, Bytes: []byte(sqlText)},
		}
		payload := exec.EncodeRecord(values)
		in := &btree.SplittingInserter{
			Tx:       tx,
			RootPage: pager.PageNo(1),
			PageSize: s.conn.hdr.PageSize,
			Reserved: uint32(s.conn.hdr.ReservedPerPage),
		}
		if err := in.Insert(ctx, schemaNextRowID(ctx, tx), payload); err != nil {
			return nil, false, err
		}
		s.catalog.AddTable(at)
		if err := s.createShadowTables(ctx, tx, st.Name, tbl); err != nil {
			return nil, false, err
		}
		return &ExecResult{}, true, nil
	})
	if err != nil {
		return nil, err
	}
	return &ExecResult{}, nil
}

// createShadowTables builds the module's shadow tables and runs its
// shadow initialization inside the CREATE VIRTUAL TABLE transaction.
// Only modules that declare their shadow DDL (currently rtree) get
// persisted shadows; in-memory modules (the FTS prototype) are left
// alone until their own persistence task.
func (s *Stmt) createShadowTables(ctx context.Context, tx *pager.Tx, name string, tbl vtab.Table) error {
	ddlProvider, ok := tbl.(vtab.ShadowDDLer)
	if !ok {
		return nil
	}
	for _, ddl := range ddlProvider.ShadowDDL() {
		stmts, err := sqlparser.Parse(ddl)
		if err != nil || len(stmts) != 1 {
			return fmt.Errorf("vtab: %s: invalid shadow DDL %q: %w", name, ddl, err)
		}
		cst, ok := stmts[0].(*ast.CreateTableStmt)
		if !ok {
			return fmt.Errorf("vtab: %s: shadow DDL is not CREATE TABLE", name)
		}
		ce := &exec.CreateTableExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: cst,
		}
		if _, err := ce.Run(ctx); err != nil {
			return err
		}
	}
	if si, ok := tbl.(vtab.ShadowInitializer); ok {
		if err := si.InitShadow(ctx, tx, int(s.conn.hdr.PageSize), uint32(s.conn.hdr.ReservedPerPage)); err != nil {
			return err
		}
	}
	return nil
}

// schemaNextRowID returns max(sqlite_schema rowid)+1.
func schemaNextRowID(ctx context.Context, tx *pager.Tx) int64 {
	maxRow := int64(0)
	cur := btree.NewTableCursor(tx.AsReader(), pager.PageNo(1))
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return 1
	}
	for cur.Valid() {
		if cur.RowID() > maxRow {
			maxRow = cur.RowID()
		}
		if err := cur.Next(ctx); err != nil {
			break
		}
	}
	return maxRow + 1
}

// execVtabInsert routes INSERT through a virtual table module. Row
// values are evaluated like a normal insert (defaults filled), then
// passed to Table.Insert. The module assigns the rowid. Modules with an
// implicit rowid (FTS5) receive the explicit rowid value (NULL when
// omitted) via RowIDInsertReturner; rowid-keyed modules (RTree) keep
// the rowid as their first column.
func (s *Stmt) execVtabInsert(ctx context.Context, st *ast.InsertStmt, tbl *analyzer.Table, vt vtab.Table, params *exec.EvalContext) (driver.Result, error) {
	colIdxs, explicitCount, _, err := resolveInsertColumns(tbl, st)
	if err != nil {
		return nil, err
	}
	// Build the list of value evals for each row (VALUES or SELECT).
	type vtabRow struct {
		evals   []exec.Eval // user columns in column order
		rowID   exec.Eval   // explicit rowid eval (nil when omitted)
		cmdEval exec.Eval   // FTS5 special-command value (nil unless set)
		cmdArg  exec.Eval   // FTS5 hidden command-argument value (e.g. rank)
	}
	var rows []vtabRow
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
		for _, vals := range rowsVals {
			vr := vtabRow{evals: make([]exec.Eval, len(tbl.Columns))}
			n := len(vals)
			for j := 0; j < len(colIdxs); j++ {
				ci := colIdxs[j]
				v := format.Value{Kind: format.ValueNull}
				if j < n {
					v = vals[j]
				}
				switch {
				case ci == cmdColSentinel:
					vv := v
					vr.cmdEval = func(*exec.Row, *exec.EvalContext) (format.Value, error) { return vv, nil }
				case ci == cmdArgSentinel:
					vv := v
					vr.cmdArg = func(*exec.Row, *exec.EvalContext) (format.Value, error) { return vv, nil }
				case ci < 0:
					vv := v
					vr.rowID = func(*exec.Row, *exec.EvalContext) (format.Value, error) { return vv, nil }
				case ci < len(vr.evals):
					vv := v
					vr.evals[ci] = func(*exec.Row, *exec.EvalContext) (format.Value, error) { return vv, nil }
				}
			}
			rows = append(rows, vr)
		}
	} else {
		for _, row := range st.Rows {
			if !st.DefaultValues && len(row) != explicitCount {
				return nil, fmt.Errorf("%d values for %d columns", len(row), explicitCount)
			}
			vr := vtabRow{evals: make([]exec.Eval, len(tbl.Columns))}
			for j, e := range row {
				ci := colIdxs[j]
				ev, err := exec.Compile(e)
				if err != nil {
					return nil, err
				}
				switch {
				case ci == cmdColSentinel:
					vr.cmdEval = ev
				case ci == cmdArgSentinel:
					vr.cmdArg = ev
				case ci < 0:
					vr.rowID = ev
				default:
					vr.evals[ci] = ev
				}
			}
			for j := len(row); j < len(colIdxs); j++ {
				ci := colIdxs[j]
				if ci < len(tbl.Columns) && tbl.Columns[ci].Default != nil {
					ev, err := exec.Compile(tbl.Columns[ci].Default)
					if err != nil {
						vr.evals[ci] = nullEval
					} else {
						vr.evals[ci] = ev
					}
				} else {
					vr.evals[ci] = nullEval
				}
			}
			rows = append(rows, vr)
		}
	}
	lastInsertID := int64(0)
	inserted := 0
	// The whole statement runs in one write transaction so shadow-table
	// writes are atomic with the statement (a failing row rolls back the
	// rows before it, matching SQLite).
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		if cs, ok := vt.(vtab.ConflictSetter); ok {
			cs.SetConflictAction(st.ConflictAction)
		}
		for _, vr := range rows {
			// FTS5 special command (INSERT INTO t(t) VALUES('cmd')):
			// the evaluated values in column-list order go to the
			// module's command handler instead of inserting a row.
			if vr.cmdEval != nil {
				cmdRow := make([]format.Value, len(colIdxs))
				for j, ci := range colIdxs {
					var ev exec.Eval
					switch {
					case ci == cmdColSentinel:
						ev = vr.cmdEval
					case ci == cmdArgSentinel:
						ev = vr.cmdArg
					case ci < 0:
						ev = vr.rowID
					default:
						ev = vr.evals[ci]
					}
					v, err := ev(nil, params)
					if err != nil {
						return nil, false, err
					}
					cmdRow[j] = v
				}
				ch, ok := vt.(vtab.CommandHandler)
				if !ok {
					return nil, false, fmt.Errorf("vtab: %s: special command not supported", tbl.Name)
				}
				if err := ch.Command(ctx, cmdRow); err != nil {
					return nil, false, wrapVtabConstraint(err, st.ConflictAction)
				}
				continue
			}
			full := make([]format.Value, len(tbl.Columns))
			for j, ev := range vr.evals {
				if ev == nil {
					full[j] = format.Value{Kind: format.ValueNull}
					continue
				}
				v, err := ev(nil, params)
				if err != nil {
					return nil, false, err
				}
				full[j] = v
			}
			var rowID int64
			if ri, ok := vt.(vtab.RowIDInsertReturner); ok {
				var rowIDVal format.Value = format.Value{Kind: format.ValueNull}
				if vr.rowID != nil {
					v, err := vr.rowID(nil, params)
					if err != nil {
						return nil, false, err
					}
					rowIDVal = v
				}
				id, err := ri.InsertReturningRowID(ctx, rowIDVal, full)
				if err != nil {
					if errors.Is(err, vtab.ErrRowIgnored) {
						continue
					}
					return &ExecResult{rowsAffected: int64(inserted), lastInsertID: lastInsertID, lastInsertValid: inserted > 0}, false, wrapVtabConstraint(err, st.ConflictAction)
				}
				rowID = id
			} else if rr, ok := vt.(vtab.RowIDReturner); ok {
				id, err := rr.InsertReturningRowID(ctx, full)
				if err != nil {
					if errors.Is(err, vtab.ErrRowIgnored) {
						continue
					}
					return &ExecResult{rowsAffected: int64(inserted), lastInsertID: lastInsertID, lastInsertValid: inserted > 0}, false, wrapVtabConstraint(err, st.ConflictAction)
				}
				rowID = id
			} else {
				if err := vt.Insert(ctx, full); err != nil {
					if errors.Is(err, vtab.ErrRowIgnored) {
						continue
					}
					return &ExecResult{rowsAffected: int64(inserted), lastInsertID: lastInsertID, lastInsertValid: inserted > 0}, false, wrapVtabConstraint(err, st.ConflictAction)
				}
			}
			inserted++
			lastInsertID = rowID
		}
		return &ExecResult{rowsAffected: int64(inserted), lastInsertID: lastInsertID, lastInsertValid: inserted > 0}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// wrapVtabConstraint turns a module constraint error into an
// exec.ConflictError carrying the statement's conflict action, so withTx
// applies the correct statement/transaction effect. Other errors pass
// through unchanged.
func wrapVtabConstraint(err error, action string) error {
	var se *errs.Error
	if errors.As(err, &se) {
		return &exec.ConflictError{Action: exec.NormalizeConflictAction(action, ""), Err: se}
	}
	return err
}

// execVtabUpdate routes UPDATE through a virtual table module: scan the
// cursor, collect matching target rows, close the cursor, and apply updates
// without mutating shadow B-trees mid-scan.
func (s *Stmt) execVtabUpdate(ctx context.Context, st *ast.UpdateStmt, tbl *analyzer.Table, vt vtab.Table, params *exec.EvalContext) (driver.Result, error) {
	if st.From != nil {
		return nil, fmt.Errorf("%w: UPDATE ... FROM on virtual tables", ErrUnsupported)
	}
	sets := make([]exec.UpdateSet, len(st.Sets))
	for i, set := range st.Sets {
		ci := -1
		for j, c := range tbl.Columns {
			if strings.EqualFold(c.Name, set.Column) {
				ci = j
				break
			}
		}
		if ci < 0 {
			return nil, fmt.Errorf("%w: %s", analyzer.ErrColumnNotFound, set.Column)
		}
		if err := bindExprColumns(set.Value, tbl); err != nil {
			return nil, err
		}
		ev, err := exec.Compile(set.Value)
		if err != nil {
			return nil, err
		}
		sets[i] = exec.UpdateSet{ColIdx: ci, Eval: ev}
	}
	var whereEval exec.Eval
	if st.Where != nil {
		if err := bindExprColumns(st.Where, tbl); err != nil {
			return nil, err
		}
		var err error
		whereEval, err = exec.Compile(st.Where)
		if err != nil {
			return nil, err
		}
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		if cs, ok := vt.(vtab.ConflictSetter); ok {
			cs.SetConflictAction(st.ConflictAction)
		}
		cur, err := vt.Open(ctx)
		if err != nil {
			return nil, false, err
		}
		type pendingUpdate struct {
			rowID  int64
			newRow []format.Value
		}
		var pending []pendingUpdate
		for {
			r, err := cur.Next(ctx)
			if err != nil {
				_ = cur.Close(context.Background())
				return nil, false, err
			}
			if r == nil {
				break
			}
			row := padVtabRow(tbl, r)
			if whereEval != nil {
				v, err := whereEval(row, params)
				if err != nil {
					_ = cur.Close(context.Background())
					return nil, false, err
				}
				if v.Kind == format.ValueNull || !exec.IsTruthy(v) {
					continue
				}
			}
			newRow := exec.CloneValues(row.Values[:len(tbl.Columns)])
			for _, set := range sets {
				v, err := set.Eval(row, params)
				if err != nil {
					_ = cur.Close(context.Background())
					return nil, false, err
				}
				if set.ColIdx < len(newRow) {
					newRow[set.ColIdx] = v
				}
			}
			pending = append(pending, pendingUpdate{rowID: r.RowID, newRow: newRow})
		}
		if err := cur.Close(context.Background()); err != nil {
			return nil, false, err
		}
		updated := int64(0)
		for _, p := range pending {
			if err := vt.Update(ctx, p.rowID, p.newRow); err != nil {
				if errors.Is(err, vtab.ErrRowIgnored) {
					continue
				}
				return &ExecResult{rowsAffected: updated}, false, wrapVtabConstraint(err, st.ConflictAction)
			}
			updated++
		}
		return &ExecResult{rowsAffected: updated}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// execVtabDelete routes DELETE through a virtual table module: collect matching
// rowIDs, close the cursor, and apply deletes without mutating shadow B-trees mid-scan.
func (s *Stmt) execVtabDelete(ctx context.Context, st *ast.DeleteStmt, tbl *analyzer.Table, vt vtab.Table, params *exec.EvalContext) (driver.Result, error) {
	var whereEval exec.Eval
	if st.Where != nil {
		if err := bindExprColumns(st.Where, tbl); err != nil {
			return nil, err
		}
		var err error
		whereEval, err = exec.Compile(st.Where)
		if err != nil {
			return nil, err
		}
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		if cs, ok := vt.(vtab.ConflictSetter); ok {
			cs.SetConflictAction("")
		}
		cur, err := vt.Open(ctx)
		if err != nil {
			return nil, false, err
		}
		var rowIDs []int64
		for {
			r, err := cur.Next(ctx)
			if err != nil {
				_ = cur.Close(context.Background())
				return nil, false, err
			}
			if r == nil {
				break
			}
			row := padVtabRow(tbl, r)
			if whereEval != nil {
				v, err := whereEval(row, params)
				if err != nil {
					_ = cur.Close(context.Background())
					return nil, false, err
				}
				if v.Kind == format.ValueNull || !exec.IsTruthy(v) {
					continue
				}
			}
			rowIDs = append(rowIDs, r.RowID)
		}
		if err := cur.Close(context.Background()); err != nil {
			return nil, false, err
		}
		deleted := int64(0)
		for _, rid := range rowIDs {
			if err := vt.Delete(ctx, rid); err != nil {
				return &ExecResult{rowsAffected: deleted}, false, wrapVtabConstraint(err, "")
			}
			deleted++
		}
		return &ExecResult{rowsAffected: deleted}, false, nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// padVtabRow lays a vtab cursor row out like a table row: declared
// columns followed by the hidden rowid slot, with missing columns as
// NULL.
func padVtabRow(tbl *analyzer.Table, r *vtab.Row) *exec.Row {
	values := make([]format.Value, 0, len(tbl.Columns)+1)
	for i := 0; i < len(tbl.Columns); i++ {
		if i < len(r.Values) {
			values = append(values, r.Values[i])
		} else {
			values = append(values, format.Value{Kind: format.ValueNull})
		}
	}
	values = append(values, format.Value{Kind: format.ValueInt, Int: r.RowID})
	return &exec.Row{Values: values}
}
