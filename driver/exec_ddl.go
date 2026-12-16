package driver

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/lexer"
	"github.com/eslizn/cbs/vfs"
	"github.com/eslizn/cbs/vfs/membuf"
	"github.com/eslizn/cbs/vfs/os"
	"github.com/eslizn/cbs/vtab"
)

func (s *Stmt) execCreateTable(ctx context.Context, st *ast.CreateTableStmt, params *exec.EvalContext) (driver.Result, error) {
	if err := s.conn.guardDDL(""); err != nil {
		return nil, err
	}
	// CREATE TABLE ... AS SELECT: resolve and run the SELECT before the
	// table exists (SQLite semantics: FROM sources resolve against the
	// pre-existing catalog, so a self-referential CTAS reads the old
	// table), then create the table and populate it inside one transaction.
	var ctasCols []analyzer.Column
	var ctasRows [][]exec.Eval
	if st.AsSelect != nil {
		// SQLite skips the SELECT entirely when IF NOT EXISTS finds the
		// table already present; mirror that before resolving anything.
		if st.IfNotExists && s.catalog.Lookup(st.Name) != nil {
			return &ExecResult{}, nil
		}
		dmlCat, err := s.dmlCatalog(st.AsSelect.With)
		if err != nil {
			return nil, err
		}
		analyzed, err := analyzer.Analyze(st.AsSelect, dmlCat)
		if err != nil {
			return nil, fmt.Errorf("create-table-as-select: %w", err)
		}
		readPgr := s.conn.activeReadPager()
		ctasCols = ctasColumns(analyzed)
		width := len(ctasCols)
		rowsVals, err := s.collectSelectRows(ctx, dmlCat, readPgr, analyzed, params)
		if err != nil {
			return nil, err
		}
		for _, vals := range rowsVals {
			evals := make([]exec.Eval, width)
			for j := 0; j < width; j++ {
				v := vals[j]
				evals[j] = func(*exec.Row, *exec.EvalContext) (format.Value, error) { return v, nil }
			}
			ctasRows = append(ctasRows, evals)
		}
	}

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		stmt := st
		if ctasCols != nil {
			// SQLite stores CTAS schema text as a regenerated plain
			// CREATE TABLE (no AS SELECT), so schema reload recreates
			// the table without re-running the SELECT.
			stmt = ctasCreateStmt(st, ctasCols)
		}
		ce := &exec.CreateTableExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: stmt,
		}
		r, err := ce.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		if ctasCols != nil {
			tbl := s.catalog.Lookup(st.Name)
			if tbl == nil {
				return nil, false, fmt.Errorf("exec: CTAS table %q not registered", st.Name)
			}
			colIdxs := make([]int, len(tbl.Columns))
			for i := range colIdxs {
				colIdxs[i] = i
			}
			ie := &exec.InsertExec{
				Tx: tx, Table: tbl, Catalog: exec.WrapCatalog(s.catalog),
				Cols: colIdxs, Rows: ctasRows, Params: params,
				PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
				FK: s.foreignKeyOptions(),
			}
			if _, err := ie.Run(ctx); err != nil {
				return nil, false, err
			}
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// ctasColumns derives the columns of CREATE TABLE ... AS SELECT from the
// analyzed SELECT. Names follow SQLite's sqlite3ColumnsFromExprList (AS
// aliases and bare column names win; duplicates get ":N" suffixes) and
// types follow createTableStmt's affinity mapping (BLOB columns have no
// declared type, INTEGER becomes "INT", NUMERIC becomes "NUM").
func ctasColumns(analyzed *analyzer.Analyzed) []analyzer.Column {
	names := analyzed.OutputNames
	var affs []analyzer.Affinity
	if analyzed.Union != nil {
		affs = analyzed.UnionAffinities
	} else {
		affs = make([]analyzer.Affinity, len(analyzed.OutputCols))
		for i, rc := range analyzed.OutputCols {
			affs[i] = ctasExprAffinity(rc.Expr)
		}
	}
	cols := make([]analyzer.Column, len(names))
	seen := make(map[string]bool, len(names))
	for i, name := range names {
		aff := analyzer.AffinityNone
		if i < len(affs) {
			aff = affs[i]
		}
		if aff == analyzer.AffinityNone {
			aff = analyzer.AffinityBlob
		}
		cols[i] = analyzer.Column{Name: ctasUniqueName(name, seen), DeclType: ctasTypeName(aff), Affinity: aff}
	}
	return cols
}

// ctasExprAffinity mirrors sqlite3ExprAffinity for CTAS typing: column
// references carry their column affinity, CAST uses the cast type, and
// everything else (literals, arithmetic, functions) has no affinity and
// falls back to BLOB, exactly like SQLite's CTAS default.
func ctasExprAffinity(e ast.Expr) analyzer.Affinity {
	switch v := e.(type) {
	case *ast.ColumnRef:
		if v.Resolved != nil {
			return analyzer.Affinity(v.Resolved.Affinity)
		}
	case *ast.CollateExpr:
		return ctasExprAffinity(v.Expr)
	case *ast.ParenExpr:
		return ctasExprAffinity(v.Expr)
	case *ast.FuncCall:
		if strings.EqualFold(v.Name, "CAST") && len(v.Args) >= 2 {
			if lit, ok := v.Args[1].(*ast.Literal); ok && lit.Kind == ast.LitString {
				return analyzer.AffinityForDeclType(lit.Str)
			}
		}
	}
	return analyzer.AffinityNone
}

// ctasTypeName maps a CTAS column affinity to the type name SQLite stores
// in the regenerated schema text (azType table in createTableStmt).
func ctasTypeName(aff analyzer.Affinity) string {
	switch aff {
	case analyzer.AffinityText:
		return "TEXT"
	case analyzer.AffinityInteger:
		return "INT"
	case analyzer.AffinityReal:
		return "REAL"
	case analyzer.AffinityNumeric:
		return "NUM"
	}
	return ""
}

// ctasUniqueName makes an output name unique, mimicking SQLite: repeated
// names get ":N" suffixes and a previous suffix is stripped first
// (x -> x:1 -> x:2), so renames stay deterministic.
func ctasUniqueName(name string, seen map[string]bool) string {
	candidate := name
	lower := strings.ToLower(candidate)
	for counter := 1; seen[lower]; counter++ {
		base := candidate
		if i := strings.LastIndexByte(base, ':'); i > 0 {
			j := i + 1
			for j < len(base) && base[j] >= '0' && base[j] <= '9' {
				j++
			}
			if j > i+1 && j == len(base) {
				base = base[:i]
			}
		}
		candidate = base + ":" + strconv.Itoa(counter)
		lower = strings.ToLower(candidate)
	}
	seen[lower] = true
	return candidate
}

// ctasCreateStmt rebuilds a CREATE TABLE statement from the CTAS-derived
// columns, producing the plain schema text SQLite stores for CTAS tables
// (affinity-mapped types, identifiers quoted like identPut).
func ctasCreateStmt(st *ast.CreateTableStmt, cols []analyzer.Column) *ast.CreateTableStmt {
	stmt := *st
	stmt.AsSelect = nil
	stmt.Cols = make([]ast.ColumnDef, len(cols))
	parts := make([]string, len(cols))
	for i, c := range cols {
		stmt.Cols[i] = ast.ColumnDef{Name: c.Name, Type: c.DeclType}
		def := ctasQuoteIdent(c.Name)
		if c.DeclType != "" {
			def += " " + c.DeclType
		}
		parts[i] = def
	}
	stmt.SQL = "CREATE TABLE " + ctasQuoteIdent(st.Name) + "(" + strings.Join(parts, ",") + ")"
	return &stmt
}

// ctasQuoteIdent quotes an identifier like SQLite's identPut: plain
// [A-Za-z_][A-Za-z0-9_]* names that are not keywords stay bare, everything
// else is double-quoted with embedded quotes doubled.
func ctasQuoteIdent(name string) string {
	if name == "" {
		return "\"\""
	}
	plain := true
	for i := 0; i < len(name); i++ {
		c := name[i]
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !alnum && c != '_' {
			plain = false
			break
		}
		if i == 0 && c >= '0' && c <= '9' {
			plain = false
			break
		}
	}
	if plain && !lexer.IsKeyword(strings.ToUpper(name)) {
		return name
	}
	return "\"" + strings.ReplaceAll(name, "\"", "\"\"") + "\""
}

func (s *Stmt) execDropTable(ctx context.Context, st *ast.DropTableStmt) (driver.Result, error) {
	if err := s.conn.guardDDL(st.Name); err != nil {
		return nil, err
	}
	if s.conn.Defensive() && s.conn.isShadowTable(st.Name) {
		return nil, errs.New(errs.Generic, fmt.Sprintf("table %s may not be dropped", st.Name))
	}
	// A virtual table owns shadow tables (FTS/RTree); DROP TABLE removes
	// their schema rows together with the virtual table's (SQLite
	// semantics). TEMP tables shadow regular ones and never own shadows.
	var shadows []string
	if !s.catalog.HasTempTable(st.Name) {
		if tbl := s.catalog.Lookup(st.Name); tbl != nil && tbl.Virtual && tbl.VirtualTbl != nil {
			if so, ok := tbl.VirtualTbl.(vtab.ShadowOwner); ok {
				shadows = so.ShadowTables()
			}
		}
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		de := &exec.DropTableExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: st, ShadowTables: shadows,
		}
		r, err := de.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execDropIndex(ctx context.Context, st *ast.DropIndexStmt) (driver.Result, error) {
	if err := s.conn.guardDDL(""); err != nil {
		return nil, err
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		de := &exec.DropIndexExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog), SchemaRoot: pager.PageNo(1),
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage), Stmt: st,
		}
		r, err := de.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execDropSchemaObject(ctx context.Context, objectType, name string, ifExists bool) (driver.Result, error) {
	if err := s.conn.guardDDL(""); err != nil {
		return nil, err
	}
	// TEMP views live only in the connection catalog; dropping one never
	// touches sqlite_schema.
	if objectType == "view" && s.catalog.HasTempView(name) {
		s.catalog.RemoveTempView(name)
		s.conn.schemaVersion++
		return &ExecResult{}, nil
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		de := &exec.DropSchemaObjectExec{Tx: tx, Catalog: exec.WrapCatalog(s.catalog), SchemaRoot: pager.PageNo(1),
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage), ObjectType: objectType, Name: name, IfExists: ifExists}
		r, err := de.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execCreateTrigger(ctx context.Context, st *ast.CreateTriggerStmt) (driver.Result, error) {
	if err := s.conn.guardDDL(st.Table); err != nil {
		return nil, err
	}
	if s.conn.Defensive() && s.conn.isShadowTable(st.Table) {
		return nil, errs.New(errs.Generic, "cannot create triggers on shadow tables")
	}
	tbl := s.catalog.Lookup(st.Table)
	view := s.catalog.LookupView(st.Table)
	if tbl == nil && view == nil {
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table)
	}
	if st.Timing == ast.TriggerInsteadOf && tbl != nil {
		return nil, fmt.Errorf("cannot create INSTEAD OF trigger on table: %s", st.Table)
	}
	if st.Timing != ast.TriggerInsteadOf && view != nil {
		return nil, fmt.Errorf("cannot create trigger on view: %s", st.Table)
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		te := &exec.CreateTriggerExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: st,
		}
		r, err := te.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execAlterTable(ctx context.Context, st *ast.AlterTableStmt) (driver.Result, error) {
	if err := s.conn.guardDDL(st.Name); err != nil {
		return nil, err
	}
	if s.conn.Defensive() && s.conn.isShadowTable(st.Name) {
		return nil, errs.New(errs.Generic, fmt.Sprintf("table %s may not be altered", st.Name))
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ae := &exec.AlterTableExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: st,
		}
		r, err := ae.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execCreateView(ctx context.Context, st *ast.CreateViewStmt) (driver.Result, error) {
	if err := s.conn.guardDDL(""); err != nil {
		return nil, err
	}
	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ve := &exec.CreateViewExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog), SchemaRoot: pager.PageNo(1),
			PageSize: s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: st,
		}
		r, err := ve.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Stmt) execCreateIndex(ctx context.Context, st *ast.CreateIndexStmt) (driver.Result, error) {
	if err := s.conn.guardDDL(st.Table); err != nil {
		return nil, err
	}
	if s.conn.Defensive() && s.conn.isShadowTable(st.Table) {
		return nil, errs.New(errs.Generic, fmt.Sprintf("table %s may not be indexed", st.Table))
	}
	tbl := s.catalog.Lookup(st.Table)
	if tbl == nil {
		return nil, fmt.Errorf("%w: %s", analyzer.ErrTableNotFound, st.Table)
	}
	// Resolve key terms: column names → ordinals; expression keys use cid=-2.
	colOrdinals := make([]int, 0, len(st.Keys))
	for _, key := range st.Keys {
		if key.Column == "" {
			if key.Expr == nil {
				return nil, fmt.Errorf("%w: empty index key", ErrUnsupported)
			}
			if countExprParams(key.Expr) != 0 {
				return nil, fmt.Errorf("parameters are prohibited in index expressions")
			}
			if !partialIndexPredicateIsDeterministic(key.Expr) {
				return nil, fmt.Errorf("non-deterministic functions are prohibited in index expressions")
			}
			if err := bindExprColumns(key.Expr, tbl); err != nil {
				return nil, err
			}
			colOrdinals = append(colOrdinals, -2)
			continue
		}
		idx := -1
		for i, c := range tbl.Columns {
			if equalFold(c.Name, key.Column) {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("%w: column %s.%s", analyzer.ErrColumnNotFound, tbl.Name, key.Column)
		}
		colOrdinals = append(colOrdinals, idx)
	}
	if st.Where != nil {
		if countExprParams(st.Where) != 0 {
			return nil, fmt.Errorf("parameters are prohibited in partial index WHERE clauses")
		}
		if !partialIndexPredicateIsDeterministic(st.Where) {
			return nil, fmt.Errorf("non-deterministic functions are prohibited in partial index WHERE clauses")
		}
		if _, err := s.compileWhereForTable(st.Where, tbl); err != nil {
			return nil, err
		}
	}

	res, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		ie := &exec.CreateIndexExec{
			Tx: tx, Catalog: exec.WrapCatalog(s.catalog),
			Table: tbl, ColOrdinals: colOrdinals, Keys: st.Keys,
			SchemaRoot: pager.PageNo(1),
			PageSize:   s.conn.hdr.PageSize, Reserved: uint32(s.conn.hdr.ReservedPerPage),
			Stmt: st,
		}
		r, err := ie.Run(ctx)
		if err != nil {
			return nil, false, err
		}
		return &ExecResult{}, r.SchemaChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// partialIndexPredicateIsDeterministic accepts only row-deterministic scalar
// expressions. ContextFn-backed functions (such as date/time) observe the
// statement clock and therefore cannot define stable index membership.
func partialIndexPredicateIsDeterministic(expression ast.Expr) bool {
	var walk func(ast.Expr) bool
	walk = func(expr ast.Expr) bool {
		switch node := expr.(type) {
		case nil, *ast.Literal, *ast.ColumnRef:
			return true
		case *ast.Param, *ast.SubqueryExpr, *ast.ExistsExpr, *ast.InSubqueryExpr, *ast.MatchExpr:
			return false
		case *ast.UnaryOp:
			return walk(node.Expr)
		case *ast.BinaryOp:
			return walk(node.Left) && walk(node.Right)
		case *ast.IsNullExpr:
			return walk(node.Expr)
		case *ast.IsDistinctFromExpr:
			return walk(node.Left) && walk(node.Right)
		case *ast.InListExpr:
			if !walk(node.Expr) {
				return false
			}
			for _, value := range node.Values {
				if !walk(value) {
					return false
				}
			}
			return true
		case *ast.BetweenExpr:
			return walk(node.Expr) && walk(node.Lower) && walk(node.Upper)
		case *ast.LikeExpr:
			return walk(node.Expr) && walk(node.Pattern) && walk(node.Escape)
		case *ast.ParenExpr:
			return walk(node.Expr)
		case *ast.CaseExpr:
			if !walk(node.CaseExpr) {
				return false
			}
			for _, branch := range node.Whens {
				if !walk(branch.When) || !walk(branch.Then) {
					return false
				}
			}
			return walk(node.Else)
		case *ast.FuncCall:
			if !exec.IsDeterministicScalar(node.Name) || node.Over != nil || node.Filter != nil {
				return false
			}
			for _, arg := range node.Args {
				if !walk(arg) {
					return false
				}
			}
			return true
		}
		return false
	}
	return walk(expression)
}

// execAttach handles ATTACH DATABASE. Opens the database file at the given
// path in read-write mode (creating it when missing, like SQLite), loads
// its catalog, and registers it as an attached database under the given
// schema name.
func (s *Stmt) execAttach(ctx context.Context, st *ast.AttachStmt) (driver.Result, error) {
	key := strings.ToLower(st.Name)
	// The main and temp schemas can never be attached, and re-attaching an
	// already-attached name is an error (SQLite reports it before opening
	// the file).
	if key == "main" {
		return nil, fmt.Errorf("database main is already in use")
	}
	if key == "temp" {
		return nil, fmt.Errorf("database temp is already in use")
	}
	s.conn.mu.Lock()
	_, already := s.conn.attached[key]
	s.conn.mu.Unlock()
	if already {
		return nil, fmt.Errorf("database %s is already in use", st.Name)
	}

	var (
		pgr         pager.Pager
		hdr         *format.DBHeader
		closeAll    func()
		displayPath = st.Path
	)
	if st.Path == "" || st.Path == ":memory:" {
		mf := membuf.NewRW(format.DefaultPageSize)
		hdr, _ = initEmptyDB(ctx, mf)
		wp, _ := pager.NewWithWAL(mf, int(hdr.PageSize), int(hdr.ReservedPerPage),
			pager.WriteOpts{DirectWrite: true})
		pgr = wp
		displayPath = ""
		closeAll = func() { _ = wp.Close(context.Background()); _ = mf.Close() }
	} else {
		// Open the database with RW mode to access WAL data, creating an empty
		// database when the file does not exist (SQLite's ATTACH creates the
		// file).
		v := osvfs.New("")
		f, err := v.Open(ctx, st.Path, vfs.OpenReadWrite|vfs.OpenCreate)
		if err != nil {
			return nil, fmt.Errorf("ATTACH: cannot open %q: %w", st.Path, err)
		}

		first := make([]byte, format.HeaderSize)
		n, err := f.ReadAt(ctx, first, 0)
		switch {
		case n == 0:
			// Missing, freshly created or empty file: SQLite's ATTACH
			// initialises it as an empty database.
			hdr, err = initEmptyDB(ctx, f)
			if err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("ATTACH: cannot initialise %q: %w", st.Path, err)
			}
		case err != nil || n < format.HeaderSize:
			// A non-empty file too small for a header is not a database.
			_ = f.Close()
			return nil, format.ErrNotASQLiteDB
		default:
			hdr, err = format.DecodeDBHeader(first)
			if err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("ATTACH: bad header in %q: %w", st.Path, err)
			}
		}

		// Try WAL-aware open so un-checkpointed data is visible.
		closeAll = func() { _ = f.Close() }
		walPath := st.Path + "-wal"
		if wf, walErr := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate); walErr == nil {
			if w, wErr := wal.Open(ctx, wf, int(hdr.PageSize)); wErr == nil {
				wp, _ := pager.NewWithWAL(f, int(hdr.PageSize), int(hdr.ReservedPerPage), pager.WriteOpts{WAL: w})
				pgr = wp
				closeAll = func() { _ = wp.Close(context.Background()); _ = w.Close(); _ = wf.Close() }
			} else {
				_ = wf.Close()
			}
		}
		if pgr == nil {
			pgr, _ = pager.New(f, hdr)
		}
	}

	adbCat, err := loadCatalog(ctx, pgr, hdr, s.conn.vtabShadowStore())
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("ATTACH: catalog load failed for %q: %w", st.Path, err)
	}

	// Register as attached database on the connection under the conn lock.
	s.conn.mu.Lock()
	if s.conn.attached == nil {
		s.conn.attached = make(map[string]*attachedDB)
	}
	attached := &attachedDB{
		pager:   pgr,
		catalog: adbCat,
		hdr:     hdr,
		closer:  closeAll,
		path:    displayPath,
		name:    st.Name,
	}
	s.conn.attached[key] = attached
	s.conn.attachOrder = append(s.conn.attachOrder, key)
	s.conn.runtime.Attach(key, attached)
	// Also register in the main catalog for query resolution.
	if s.conn.catalog != nil {
		if s.conn.catalog.AttachedDBs == nil {
			s.conn.catalog.AttachedDBs = make(map[string]*analyzer.Catalog)
		}
		s.conn.catalog.AttachedDBs[key] = adbCat
	}
	s.conn.schemaVersion++
	s.conn.mu.Unlock()

	// Mark all tables in the attached catalog with their source
	// database name so the planner can route pager access correctly.
	for _, tbl := range adbCat.Tables() {
		tbl.SourceDB = key
	}

	return &ExecResult{}, nil
}

// execDetach handles DETACH DATABASE. Closes the attached database and
// removes it from the connection.
func (s *Stmt) execDetach(ctx context.Context, st *ast.DetachStmt) (driver.Result, error) {
	key := strings.ToLower(st.Name)
	if key == "main" {
		return nil, fmt.Errorf("cannot detach database main")
	}
	if key == "temp" {
		return nil, fmt.Errorf("no such database: %s", st.Name)
	}
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	if s.conn.attached != nil {
		if adb, ok := s.conn.attached[key]; ok {
			adb.closer()
			delete(s.conn.attached, key)
			for i, name := range s.conn.attachOrder {
				if name == key {
					s.conn.attachOrder = append(s.conn.attachOrder[:i], s.conn.attachOrder[i+1:]...)
					break
				}
			}
			s.conn.runtime.Detach(key)
			// Also remove from the main catalog's attached DBs.
			if s.conn.catalog != nil && s.conn.catalog.AttachedDBs != nil {
				delete(s.conn.catalog.AttachedDBs, key)
			}
			s.conn.schemaVersion++
			return &ExecResult{}, nil
		}
	}
	return nil, fmt.Errorf("no such database: %s", st.Name)
}
