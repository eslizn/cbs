package exec

import (
	"context"
	"fmt"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	sqlparser "github.com/eslizn/cbs/sql/parser"
)

// MaxSchemaObjects mirrors SQLite 3.54.0's SQLITE_LIMIT_SCHEMA (default 10M).
// Exported so tests can verify enforcement at smaller thresholds.
var MaxSchemaObjects = 10000000

// CreateTableExec handles CREATE TABLE. It:
//
//  1. Allocates a new empty LeafTable root page.
//  2. Inserts a sqlite_schema row describing the new table.
//  3. Updates the in-memory catalog so the same Tx can DML against it.
//
// Note: schema-cookie bumping (page-1 header field) is deferred; readers in the
// same connection see the new table via the catalog update, but external
// processes need a reload signal we don't provide yet.
type CreateTableExec struct {
	Tx         *pager.Tx
	Catalog    Catalog
	SchemaRoot pager.PageNo // root page of sqlite_schema (typically 1)
	PageSize   uint32
	Reserved   uint32
	Stmt       *ast.CreateTableStmt
}

func (ce *CreateTableExec) Run(ctx context.Context) (ExecResult, error) {
	if err := validateStrictDefinition(ce.Stmt); err != nil {
		return ExecResult{}, err
	}
	if err := validateGeneratedDefinition(ce.Stmt); err != nil {
		return ExecResult{}, err
	}
	if err := validateWithoutRowIDDefinition(ce.Stmt); err != nil {
		return ExecResult{}, err
	}
	// TEMP tables have their own namespace (sqlite_temp_master isolation).
	// They can shadow regular tables with the same name, and vice-versa.
	if ce.Stmt.Temp {
		// Check only the TEMP namespace — regular tables with the same
		// name are allowed (they get shadowed).
		if ce.Catalog.HasTempTable(ce.Stmt.Name) {
			if ce.Stmt.IfNotExists {
				return ExecResult{}, nil
			}
			return ExecResult{}, fmt.Errorf("exec: temporary table %q already exists", ce.Stmt.Name)
		}
	} else {
		// Regular schema objects share one sqlite_schema name namespace.
		schema := btree.NewTableCursor(ce.Tx.AsReader(), ce.SchemaRoot)
		if err := schema.First(ctx); err != nil {
			schema.Close()
			return ExecResult{}, err
		}
		schemaCount := 0
		for schema.Valid() {
			schemaCount++
			row, err := decodeRow(schema.Payload(), 5)
			if err != nil {
				schema.Close()
				return ExecResult{}, err
			}
			if len(row.Values) >= 2 && row.Values[0].Kind == format.ValueText && row.Values[1].Kind == format.ValueText &&
				strings.EqualFold(string(row.Values[1].Bytes), ce.Stmt.Name) {
				schema.Close()
				if strings.EqualFold(string(row.Values[0].Bytes), "table") && ce.Stmt.IfNotExists {
					return ExecResult{}, nil
				}
				return ExecResult{}, fmt.Errorf("exec: object %q already exists", ce.Stmt.Name)
			}
			if err := schema.Next(ctx); err != nil {
				schema.Close()
				return ExecResult{}, err
			}
		}
		schema.Close()
		if MaxSchemaObjects > 0 && schemaCount >= MaxSchemaObjects {
			return ExecResult{}, fmt.Errorf("too many schema objects")
		}
	}
	// SQLite creates sqlite_sequence lazily, when the first non-TEMP table
	// declares INTEGER PRIMARY KEY AUTOINCREMENT. Create it through the same
	// DDL path so its schema entry and root page are transactionally atomic
	// with the user table creation.
	if !ce.Stmt.Temp && tableUsesAutoIncrement(ce.Stmt) && ce.Catalog.Lookup("sqlite_sequence") == nil {
		sequence := &ast.CreateTableStmt{
			Name: "sqlite_sequence", SQL: "CREATE TABLE sqlite_sequence(name,seq)",
			Cols: []ast.ColumnDef{{Name: "name"}, {Name: "seq"}},
		}
		if _, err := (&CreateTableExec{Tx: ce.Tx, Catalog: ce.Catalog, SchemaRoot: ce.SchemaRoot, PageSize: ce.PageSize, Reserved: ce.Reserved, Stmt: sequence}).Run(ctx); err != nil {
			return ExecResult{}, err
		}
	}

	// Allocate a fresh page for the new table's root b-tree. WITHOUT ROWID
	// tables are stored as index b-trees keyed by the declared primary key.
	rootPgno, rawRoot, err := ce.Tx.Allocate(ctx)
	if err != nil {
		return ExecResult{}, err
	}
	leafType := format.LeafTable
	if ce.Stmt.WithoutRowid {
		leafType = format.LeafIndex
	}
	if _, err := format.NewLeafPage(leafType, rawRoot, uint32(rootPgno)); err != nil {
		return ExecResult{}, err
	}
	if err := ce.Tx.PtrmapSet(ctx, rootPgno, pager.PtrmapRootPage, 0); err != nil {
		return ExecResult{}, err
	}

	// Build catalog.Table.
	cols := make([]analyzer.Column, len(ce.Stmt.Cols))
	for i, c := range ce.Stmt.Cols {
		affinity := analyzer.AffinityForDeclType(c.Type)
		// STRICT ANY has no affinity. Unlike ordinary columns with the same
		// spelling it preserves the input storage class (for example '0001'
		// remains TEXT rather than becoming INTEGER).
		if ce.Stmt.Strict && strings.EqualFold(strings.TrimSpace(c.Type), "ANY") {
			affinity = analyzer.AffinityNone
		}
		cols[i] = analyzer.Column{
			Name: c.Name, DeclType: c.Type,
			Affinity: affinity, Collation: c.Collation,
			Default: c.Default, PrimaryKey: c.PrimaryKey, PrimaryKeyDesc: c.PrimaryKeyDesc,
			PrimaryKeyConflict: c.PrimaryKeyConflict,
			NotNull:            c.NotNull, NotNullConflict: c.NotNullConflict,
			Unique: c.Unique, UniqueConflict: c.UniqueConflict, Check: c.Check,
			CheckName:     c.CheckName,
			AutoIncrement: c.AutoIncrement,
			Generated:     c.Generated, GeneratedStored: c.GeneratedStored,
		}
	}
	table := &analyzer.Table{
		Name: ce.Stmt.Name, SQL: ce.Stmt.SQL,
		Columns:      cols,
		RootPage:     uint32(rootPgno),
		WithoutRowID: ce.Stmt.WithoutRowid, Strict: ce.Stmt.Strict,
		AutoIncrement: tableUsesAutoIncrement(ce.Stmt),
	}
	// Load FK constraints from column-level REFERENCES and table-level
	// FOREIGN KEY clauses.
	for _, tc := range ce.Stmt.Constraints {
		constraint := &analyzer.TableConstraint{
			Name: tc.Name, Keys: tc.Keys, Conflict: tc.Conflict, Expr: tc.Expr,
			Cols: tc.Cols, FTable: tc.RefTbl, FCols: tc.RefCols,
			OnDelete: tc.OnDelete, OnUpdate: tc.OnUpdate, Match: tc.Match,
			Deferrable: tc.Deferrable, InitiallyDeferred: tc.InitiallyDeferred,
		}
		switch tc.Type {
		case "FOREIGN KEY":
			constraint.Kind = analyzer.ConstraintForeignKey
		case "CHECK":
			constraint.Kind = analyzer.ConstraintCheck
		case "PRIMARY KEY":
			constraint.Kind = analyzer.ConstraintPrimaryKey
		case "UNIQUE":
			constraint.Kind = analyzer.ConstraintUnique
		default:
			continue
		}
		table.Constraints = append(table.Constraints, constraint)
	}
	for _, cd := range ce.Stmt.Cols {
		if cd.RefTbl == "" {
			continue
		}
		table.Constraints = append(table.Constraints, &analyzer.TableConstraint{
			Kind:     analyzer.ConstraintForeignKey,
			Cols:     []string{cd.Name},
			FTable:   cd.RefTbl,
			FCols:    cd.RefCols,
			OnDelete: cd.OnDelete,
			OnUpdate: cd.OnUpdate,
			Match:    cd.Match, Deferrable: cd.Deferrable, InitiallyDeferred: cd.InitiallyDeferred,
		})
	}

	if ce.Stmt.Temp {
		// TEMP tables are connection-scoped — stored in-memory only,
		// not persisted to sqlite_schema. Cleaned up on connection close.
		ce.Catalog.AddTempTable(table)
	} else {
		// Insert sqlite_schema row: (type='table', name, tbl_name=name,
		// rootpage, sql).
		values := []format.Value{
			{Kind: format.ValueText, Bytes: []byte("table")},
			{Kind: format.ValueText, Bytes: []byte(ce.Stmt.Name)},
			{Kind: format.ValueText, Bytes: []byte(ce.Stmt.Name)},
			{Kind: format.ValueInt, Int: int64(rootPgno)},
			{Kind: format.ValueText, Bytes: []byte(ce.Stmt.SQL)},
		}
		payload := encodeRecord(values)

		in := &btree.SplittingInserter{
			Tx:       ce.Tx,
			RootPage: ce.SchemaRoot,
			PageSize: ce.PageSize,
			Reserved: ce.Reserved,
		}
		// Schema rowID: max(existing)+1.
		maxRow := int64(0)
		{
			cur := btree.NewTableCursor(ce.Tx.AsReader(), ce.SchemaRoot)
			if err := cur.First(ctx); err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			for cur.Valid() {
				if cur.RowID() > maxRow {
					maxRow = cur.RowID()
				}
				if err := cur.Next(ctx); err != nil {
					cur.Close()
					return ExecResult{}, err
				}
			}
			cur.Close()
		}

		if err := in.Insert(ctx, maxRow+1, payload); err != nil {
			return ExecResult{}, err
		}

		ce.Catalog.AddTable(table)
	}

	// SQLite backs every non-rowid PRIMARY KEY and UNIQUE constraint with an
	// unnamed index.  Keep these as schema rows with a NULL SQL column, just as
	// SQLite does, so reload can reconstruct them from the CREATE TABLE AST.
	for ordinal, spec := range autoIndexSpecs(table) {
		idxName := fmt.Sprintf("sqlite_autoindex_%s_%d", ce.Stmt.Name, ordinal+1)
		if err := ce.createAutoIndex(ctx, table, spec, idxName); err != nil {
			return ExecResult{}, err
		}
	}

	if !ce.Stmt.Temp {
		_ = refreshLargestRootPage(ctx, ce.Tx, ce.SchemaRoot, ce.PageSize, ce.Reserved)
	}
	return ExecResult{SchemaChanged: true}, nil
}

// validateStrictDefinition enforces the deliberately small declared-type set
// that SQLite permits on STRICT tables. Rejecting unsupported names at CREATE
// time is essential: accepting VARCHAR and failing all later inserts leaves a
// schema that official SQLite would never create.
func validateStrictDefinition(statement *ast.CreateTableStmt) error {
	if statement == nil || !statement.Strict {
		return nil
	}
	for _, column := range statement.Cols {
		if err := validateStrictColumnType(column.Name, column.Type); err != nil {
			return err
		}
	}
	return nil
}

func validateStrictColumnType(colName, declType string) error {
	switch strings.ToUpper(strings.TrimSpace(declType)) {
	case "INT", "INTEGER", "REAL", "TEXT", "BLOB", "ANY":
		return nil
	default:
		return errs.New(errs.ConstraintDataType, fmt.Sprintf("unknown datatype for %s: %s", colName, declType))
	}
}

type autoIndexSpec struct {
	columns    []int
	keys       []ast.IndexKey
	conflict   string
	primaryKey bool
}

func tableUsesAutoIncrement(statement *ast.CreateTableStmt) bool {
	for _, column := range statement.Cols {
		if column.AutoIncrement {
			return true
		}
	}
	return false
}

// validateGeneratedDefinition rejects generated-column cycles before any page
// or sqlite_schema mutation. This keeps invalid schemas from being persisted
// and makes the write-time dependency evaluator a defensive backstop only.
func validateGeneratedDefinition(statement *ast.CreateTableStmt) error {
	if statement == nil {
		return nil
	}
	columns := make(map[string]int, len(statement.Cols))
	for i, column := range statement.Cols {
		if column.Generated != nil && column.Default != nil {
			return fmt.Errorf("generated column %s cannot have a DEFAULT value", column.Name)
		}
		if column.Generated != nil && column.PrimaryKey {
			return fmt.Errorf("generated column %s cannot be part of the PRIMARY KEY", column.Name)
		}
		columns[strings.ToLower(column.Name)] = i
	}
	for _, constraint := range statement.Constraints {
		if constraint.Type != "PRIMARY KEY" {
			continue
		}
		keys := constraint.Keys
		if len(keys) == 0 {
			for _, name := range constraint.Cols {
				keys = append(keys, ast.IndexKey{Column: name})
			}
		}
		for _, key := range keys {
			if index, ok := columns[strings.ToLower(key.Column)]; ok && statement.Cols[index].Generated != nil {
				return fmt.Errorf("generated column %s cannot be part of the PRIMARY KEY", key.Column)
			}
		}
	}
	for _, column := range statement.Cols {
		if column.Generated != nil && generatedExprUsesHiddenRowID(column.Generated) {
			return fmt.Errorf("generated column %s cannot reference rowid", column.Name)
		}
		if column.Generated != nil && !generatedExprIsDeterministic(column.Generated) {
			return fmt.Errorf("non-deterministic functions are prohibited in generated columns")
		}
	}
	definition := &analyzer.Table{Columns: make([]analyzer.Column, len(statement.Cols))}
	for i, column := range statement.Cols {
		definition.Columns[i] = analyzer.Column{
			Name: column.Name, Affinity: analyzer.AffinityForDeclType(column.Type), Collation: column.Collation,
		}
	}
	for _, column := range statement.Cols {
		if column.Generated != nil {
			if err := resolveConstraintColumns(column.Generated, definition); err != nil {
				return fmt.Errorf("generated column %s: %w", column.Name, err)
			}
		}
	}
	state := make([]uint8, len(statement.Cols))
	chainDepth := make([]int, len(statement.Cols))
	var visit func(int) (int, error)
	visit = func(i int) (int, error) {
		if statement.Cols[i].Generated == nil {
			return 0, nil
		}
		if state[i] == 1 {
			return 0, fmt.Errorf("generated column cycle involving %s", statement.Cols[i].Name)
		}
		if state[i] == 2 {
			return chainDepth[i], nil
		}
		state[i] = 1
		maxDep := 0
		for dependency := range generatedDependenciesByName(statement.Cols[i].Generated, columns) {
			d, err := visit(dependency)
			if err != nil {
				return 0, err
			}
			if d > maxDep {
				maxDep = d
			}
		}
		total := 1 + maxDep
		if sqlparser.MaxExprDepth > 0 && total > sqlparser.MaxExprDepth {
			return 0, fmt.Errorf("generated columns nested too deep")
		}
		chainDepth[i] = total
		state[i] = 2
		return total, nil
	}
	for i := range statement.Cols {
		if _, err := visit(i); err != nil {
			return err
		}
	}
	return nil
}

// generatedExprIsDeterministic excludes constructs whose value can vary across
// statements. A generated value is stored in the table record, so it must be
// reproducible when SQLite rebuilds indexes or reopens the schema.
func generatedExprIsDeterministic(expression ast.Expr) bool {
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
		case *ast.CollateExpr:
			return walk(node.Expr)
		case *ast.RowExpr:
			for _, item := range node.Values {
				if !walk(item) {
					return false
				}
			}
			return true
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
			if !IsDeterministicScalar(node.Name) || node.Over != nil || node.Filter != nil {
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

func generatedExprUsesHiddenRowID(expression ast.Expr) bool {
	found := false
	walkExpr(expression, func(node ast.Expr) {
		if ref, ok := node.(*ast.ColumnRef); ok {
			switch strings.ToLower(ref.Column) {
			case "rowid", "_rowid_", "oid":
				found = true
			}
		}
	})
	return found
}

func generatedDependenciesByName(expression ast.Expr, columns map[string]int) map[int]struct{} {
	deps := make(map[int]struct{})
	walkExpr(expression, func(node ast.Expr) {
		if ref, ok := node.(*ast.ColumnRef); ok {
			if index, ok := columns[strings.ToLower(ref.Column)]; ok {
				deps[index] = struct{}{}
			}
		}
	})
	return deps
}

// autoIndexSpecs returns implicit indexes in SQLite's constraint order:
// column constraints first, then table constraints. INTEGER PRIMARY KEY rowid
// aliases do not have a separate index. WITHOUT ROWID primary keys are the
// table's own index b-tree, so they are also omitted here (pragma index_list
// synthesizes them from the table root).
func autoIndexSpecs(table *analyzer.Table) []autoIndexSpec {
	var specs []autoIndexSpec
	rowIDAlias := analyzer.RowIDAlias(table)
	for i, column := range table.Columns {
		if column.PrimaryKey && i != rowIDAlias && !table.WithoutRowID {
			specs = append(specs, autoIndexSpec{
				columns:    []int{i},
				keys:       []ast.IndexKey{{Column: column.Name, Desc: column.PrimaryKeyDesc, Collate: column.Collation}},
				conflict:   column.PrimaryKeyConflict,
				primaryKey: true,
			})
		}
		// PRIMARY KEY and UNIQUE on the same column are redundant. SQLite uses
		// the primary-key index for enforcement instead of allocating another.
		if column.Unique && !column.PrimaryKey {
			specs = append(specs, autoIndexSpec{
				columns:  []int{i},
				keys:     []ast.IndexKey{{Column: column.Name, Collate: column.Collation}},
				conflict: column.UniqueConflict,
			})
		}
	}
	for _, constraint := range table.Constraints {
		if constraint.Kind != analyzer.ConstraintPrimaryKey && constraint.Kind != analyzer.ConstraintUnique {
			continue
		}
		if constraint.Kind == analyzer.ConstraintPrimaryKey && table.WithoutRowID {
			continue
		}
		columns := make([]int, 0, len(constraint.Keys))
		keys := constraint.Keys
		if len(keys) == 0 {
			for _, name := range constraint.Cols {
				keys = append(keys, ast.IndexKey{Column: name})
			}
		}
		for _, key := range keys {
			ordinal := colIndex(table, key.Column)
			if ordinal < 0 {
				continue
			}
			columns = append(columns, ordinal)
		}
		if len(columns) == 0 {
			continue
		}
		// A table-level INTEGER PRIMARY KEY on one column aliases rowid too.
		if constraint.Kind == analyzer.ConstraintPrimaryKey && len(columns) == 1 && columns[0] == rowIDAlias {
			continue
		}
		specs = append(specs, autoIndexSpec{columns: columns, keys: keys, conflict: constraint.Conflict, primaryKey: constraint.Kind == analyzer.ConstraintPrimaryKey})
	}
	return specs
}

// createAutoIndex creates an implicit unique index for a table constraint.
func (ce *CreateTableExec) createAutoIndex(ctx context.Context, table *analyzer.Table, spec autoIndexSpec, idxName string) error {
	rootPgno, rawRoot, err := ce.Tx.Allocate(ctx)
	if err != nil {
		return err
	}
	if _, err := format.NewLeafPage(format.LeafIndex, rawRoot, uint32(rootPgno)); err != nil {
		return err
	}
	if err := ce.Tx.PtrmapSet(ctx, rootPgno, pager.PtrmapRootPage, 0); err != nil {
		return err
	}

	// Populate the index from existing table rows.
	uniqueCols := len(spec.columns)
	inserter := &btree.IndexInserter{
		Tx:         ce.Tx,
		RootPage:   rootPgno,
		PageSize:   ce.PageSize,
		Reserved:   ce.Reserved,
		Unique:     true,
		UniqueCols: uniqueCols,
		KeySpecs:   indexKeySpecsFromColumns(table, spec.columns, spec.keys),
	}
	if table.WithoutRowID {
		idxCur := btree.NewIndexCursor(ce.Tx.AsReader(), pager.PageNo(table.RootPage))
		if err := idxCur.First(ctx); err != nil {
			idxCur.Close()
			return err
		}
		for idxCur.Valid() {
			rowVals, err := decodeWithoutRowIDRecord(table, idxCur.Key())
			if err != nil {
				idxCur.Close()
				return err
			}
			keyRec, err := buildIndexKeyRecordCols(table, spec.columns, spec.keys, rowVals, 0, nil)
			if err != nil {
				idxCur.Close()
				return err
			}
			if err := inserter.Insert(ctx, keyRec); err != nil {
				idxCur.Close()
				return err
			}
			if err := idxCur.Next(ctx); err != nil {
				idxCur.Close()
				return err
			}
		}
		idxCur.Close()
	} else {
		cur := btree.NewTableCursor(ce.Tx.AsReader(), pager.PageNo(table.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return err
		}
		for cur.Valid() {
			row, err := decodeTableRow(cur.Payload(), table, cur.RowID())
			if err != nil {
				cur.Close()
				return err
			}
			keyRec, err := buildIndexKeyRecordCols(table, spec.columns, spec.keys, row.Values, cur.RowID(), nil)
			if err != nil {
				cur.Close()
				return err
			}
			if err := inserter.Insert(ctx, keyRec); err != nil {
				cur.Close()
				return err
			}
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return err
			}
		}
		cur.Close()
	}

	// TEMP tables live in memory only; never persist their implicit indexes into sqlite_schema.
	if !ce.Stmt.Temp {
		// SQLite stores NULL in sqlite_schema.sql for implicit indexes.
		values := []format.Value{
			{Kind: format.ValueText, Bytes: []byte("index")},
			{Kind: format.ValueText, Bytes: []byte(idxName)},
			{Kind: format.ValueText, Bytes: []byte(table.Name)},
			{Kind: format.ValueInt, Int: int64(rootPgno)},
			{Kind: format.ValueNull},
		}
		payload := encodeRecord(values)
		schemaInserter := &btree.SplittingInserter{
			Tx:       ce.Tx,
			RootPage: ce.SchemaRoot,
			PageSize: ce.PageSize,
			Reserved: ce.Reserved,
		}
		maxRow := int64(0)
		sc := btree.NewTableCursor(ce.Tx.AsReader(), ce.SchemaRoot)
		if sc.First(ctx) == nil {
			for sc.Valid() {
				if sc.RowID() > maxRow {
					maxRow = sc.RowID()
				}
				if err := sc.Next(ctx); err != nil {
					sc.Close()
					return err
				}
			}
		}
		sc.Close()
		if err := schemaInserter.Insert(ctx, maxRow+1, payload); err != nil {
			return err
		}
	}

	// Attach to the in-memory catalog.
	ce.Catalog.AttachIndex(&analyzer.Index{
		Name:       idxName,
		Table:      table.Name,
		Columns:    spec.columns,
		RootPage:   uint32(rootPgno),
		Unique:     true,
		PrimaryKey: spec.primaryKey,
		Origin: func() string {
			if spec.primaryKey {
				return "pk"
			}
			return "u"
		}(),
		Conflict: spec.conflict,
		Keys:     spec.keys,
	})
	return nil
}

// DropTableExec deletes a table's sqlite_schema row.
//
// Limitation: the table's data pages remain allocated (they leak from
// the active set until VACUUM, which we don't implement yet).
type DropTableExec struct {
	Tx         *pager.Tx
	Catalog    Catalog
	SchemaRoot pager.PageNo
	PageSize   uint32
	Reserved   uint32
	Stmt       *ast.DropTableStmt
	// ShadowTables lists shadow-table names owned by a virtual table;
	// their schema rows (and trees) are dropped together with it.
	ShadowTables []string
}

func (de *DropTableExec) Run(ctx context.Context) (ExecResult, error) {
	// TEMP tables shadow regular tables — if a TEMP table with this name
	// exists, drop it instead of the regular table (SQLite semantics).
	if de.Catalog.HasTempTable(de.Stmt.Name) {
		if tbl := de.Catalog.Lookup(de.Stmt.Name); tbl != nil {
			if tbl.RootPage != 0 {
				if err := freeTreePages(ctx, de.Tx, pager.PageNo(tbl.RootPage)); err != nil {
					return ExecResult{}, err
				}
			}
			for _, idx := range tbl.Indexes {
				if idx.RootPage != 0 {
					if err := freeTreePages(ctx, de.Tx, pager.PageNo(idx.RootPage)); err != nil {
						return ExecResult{}, err
					}
				}
			}
		}
		de.Catalog.RemoveTempTable(de.Stmt.Name)
		return ExecResult{SchemaChanged: true}, nil
	}

	if de.Catalog.Lookup(de.Stmt.Name) == nil {
		// IF EXISTS applies only when no schema object bears this name. A
		// same-name view, trigger, or index is still a type mismatch.
		cur := btree.NewTableCursor(de.Tx.AsReader(), de.SchemaRoot)
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return ExecResult{}, err
		}
		for cur.Valid() {
			row, err := decodeRow(cur.Payload(), 5)
			if err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			if len(row.Values) >= 2 && row.Values[1].Kind == format.ValueText && strings.EqualFold(string(row.Values[1].Bytes), de.Stmt.Name) {
				cur.Close()
				return ExecResult{}, fmt.Errorf("use DROP %s to delete %s %q", strings.ToUpper(string(row.Values[0].Bytes)), strings.ToLower(string(row.Values[0].Bytes)), de.Stmt.Name)
			}
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return ExecResult{}, err
			}
		}
		cur.Close()
		if de.Stmt.IfExists {
			return ExecResult{}, nil
		}
		return ExecResult{}, fmt.Errorf("exec: table %q not found", de.Stmt.Name)
	}

	// Remove the table and schema objects owned by it. Keeping an index or
	// trigger row after its table is gone makes a later catalog reload diverge
	// from SQLite's DROP TABLE behavior.
	cur := btree.NewTableCursor(de.Tx.AsReader(), de.SchemaRoot)
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return ExecResult{}, err
	}
	deleter := &btree.Deleter{
		Tx:       de.Tx,
		RootPage: de.SchemaRoot,
		PageSize: de.PageSize,
		Reserved: de.Reserved,
	}
	var rowIDs []int64
	var treeRoots []pager.PageNo
	owned := make(map[string]bool, len(de.ShadowTables)+1)
	owned[strings.ToLower(de.Stmt.Name)] = true
	for _, sh := range de.ShadowTables {
		owned[strings.ToLower(sh)] = true
	}
	for cur.Valid() {
		row, err := decodeRow(cur.Payload(), 5)
		if err != nil {
			return ExecResult{}, err
		}
		if len(row.Values) >= 3 && row.Values[0].Kind == format.ValueText && row.Values[2].Kind == format.ValueText &&
			owned[strings.ToLower(string(row.Values[2].Bytes))] {
			switch strings.ToLower(string(row.Values[0].Bytes)) {
			case "table", "index":
				if len(row.Values) >= 4 && row.Values[3].Kind == format.ValueInt && row.Values[3].Int != 0 {
					treeRoots = append(treeRoots, pager.PageNo(row.Values[3].Int))
				}
				fallthrough
			case "trigger":
				rowIDs = append(rowIDs, cur.RowID())
			}
		}
		if err := cur.Next(ctx); err != nil {
			return ExecResult{}, err
		}
	}
	for _, rowID := range rowIDs {
		if err := deleter.Delete(ctx, rowID); err != nil {
			return ExecResult{}, err
		}
	}

	// Remove AUTOINCREMENT sequence row for the dropped table if present.
	if seqTbl := de.Catalog.Lookup("sqlite_sequence"); seqTbl != nil && !strings.EqualFold(de.Stmt.Name, "sqlite_sequence") {
		_, seqRowID, err := readSequence(ctx, de.Tx, seqTbl, de.Stmt.Name)
		if err != nil {
			return ExecResult{}, err
		}
		if seqRowID != 0 {
			if err := (&btree.Deleter{Tx: de.Tx, RootPage: pager.PageNo(seqTbl.RootPage), PageSize: de.PageSize, Reserved: de.Reserved}).Delete(ctx, seqRowID); err != nil {
				return ExecResult{}, err
			}
		}
	}

	// Return the dropped trees' pages to the freelist (SQLite's DROP
	// TABLE reclaims them for reuse).
	for _, root := range treeRoots {
		if err := freeTreePages(ctx, de.Tx, root); err != nil {
			return ExecResult{}, err
		}
	}

	if err := refreshLargestRootPage(ctx, de.Tx, de.SchemaRoot, de.PageSize, de.Reserved); err != nil {
		return ExecResult{}, err
	}
	for _, tr := range de.Catalog.TriggersFor(de.Stmt.Name) {
		de.Catalog.RemoveTrigger(tr.Name)
	}
	for _, sh := range de.ShadowTables {
		for _, tr := range de.Catalog.TriggersFor(sh) {
			de.Catalog.RemoveTrigger(tr.Name)
		}
		de.Catalog.RemoveTable(sh)
	}
	de.Catalog.RemoveTable(de.Stmt.Name)
	return ExecResult{SchemaChanged: true}, nil
}

// DropSchemaObjectExec removes a view or trigger schema entry. These objects
// have rootpage=0, so removing their metadata is the entire on-disk action.
type DropSchemaObjectExec struct {
	Tx         *pager.Tx
	Catalog    Catalog
	SchemaRoot pager.PageNo
	PageSize   uint32
	Reserved   uint32
	ObjectType string // "view" or "trigger"
	Name       string
	IfExists   bool
}

func (de *DropSchemaObjectExec) Run(ctx context.Context) (ExecResult, error) {
	var rowID int64
	var sameNameType string
	cur := btree.NewTableCursor(de.Tx.AsReader(), de.SchemaRoot)
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return ExecResult{}, err
	}
	for cur.Valid() {
		row, err := decodeTableRow(cur.Payload(), &analyzer.Table{Columns: []analyzer.Column{{}, {}, {}, {}, {}}}, cur.RowID())
		if err != nil {
			cur.Close()
			return ExecResult{}, err
		}
		if len(row.Values) >= 2 && row.Values[0].Kind == format.ValueText && row.Values[1].Kind == format.ValueText &&
			strings.EqualFold(string(row.Values[0].Bytes), de.ObjectType) && strings.EqualFold(string(row.Values[1].Bytes), de.Name) {
			rowID = cur.RowID()
			break
		}
		if len(row.Values) >= 2 && row.Values[0].Kind == format.ValueText && row.Values[1].Kind == format.ValueText && strings.EqualFold(string(row.Values[1].Bytes), de.Name) {
			sameNameType = string(row.Values[0].Bytes)
		}
		if err := cur.Next(ctx); err != nil {
			cur.Close()
			return ExecResult{}, err
		}
	}
	cur.Close()
	if rowID == 0 {
		if sameNameType != "" {
			return ExecResult{}, fmt.Errorf("use DROP %s to delete %s %q", strings.ToUpper(sameNameType), strings.ToLower(sameNameType), de.Name)
		}
		if de.IfExists {
			return ExecResult{}, nil
		}
		return ExecResult{}, fmt.Errorf("no such %s: %s", de.ObjectType, de.Name)
	}
	if err := (&btree.Deleter{Tx: de.Tx, RootPage: de.SchemaRoot, PageSize: de.PageSize, Reserved: de.Reserved}).Delete(ctx, rowID); err != nil {
		return ExecResult{}, err
	}
	if de.ObjectType == "view" {
		de.Catalog.RemoveView(de.Name)
	} else {
		de.Catalog.RemoveTrigger(de.Name)
	}
	return ExecResult{SchemaChanged: true}, nil
}
