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
	"github.com/eslizn/cbs/vtab"
)

// AlterTableExec handles ALTER TABLE RENAME TO / RENAME COLUMN / ADD COLUMN /
// DROP COLUMN and the SQLite 3.53 ADD/DROP CONSTRAINT sub-commands.
//
// Dependent schema objects (indexes, views, triggers and foreign keys in
// other tables) are rewritten atomically inside the same statement
// transaction: their sqlite_schema rows are updated together with the table
// row, and the driver reloads the catalog from the rewritten SQL after
// commit.
type AlterTableExec struct {
	Tx         *pager.Tx
	Catalog    Catalog
	SchemaRoot pager.PageNo
	PageSize   uint32
	Reserved   uint32
	Stmt       *ast.AlterTableStmt
}

// schemaRow is one sqlite_schema row.
type schemaRow struct {
	rowID  int64
	values []format.Value
}

func (ae *AlterTableExec) Run(ctx context.Context) (ExecResult, error) {
	tbl := ae.Catalog.Lookup(ae.Stmt.Name)
	if tbl == nil {
		return ExecResult{}, fmt.Errorf("exec: table %q not found", ae.Stmt.Name)
	}
	if tbl.IsView {
		return ExecResult{}, fmt.Errorf("exec: cannot alter view %q", tbl.Name)
	}
	if tbl.Virtual {
		// ALTER TABLE ... RENAME TO on a virtual table: rename the
		// schema row; the module is notified via the Renamer callback.
		// Shadow tables (rtree _rowid/_node/_parent) are renamed along
		// with it, keeping their data trees in place.
		oldRow, rowID, err := ae.findSchemaRow(ctx, ae.Stmt.Name)
		if err != nil {
			return ExecResult{}, err
		}
		if oldRow == nil {
			return ExecResult{}, fmt.Errorf("exec: sqlite_schema row for table %q not found", ae.Stmt.Name)
		}
		newName := ae.Stmt.NewName
		if strings.EqualFold(newName, tbl.Name) {
			return ExecResult{SchemaChanged: true}, nil
		}
		if ae.Catalog.Lookup(newName) != nil || ae.Catalog.HasTempTable(newName) {
			return ExecResult{}, fmt.Errorf("exec: there is already another table or index with this name: %s", newName)
		}
		newValues := make([]format.Value, len(oldRow))
		copy(newValues, oldRow)
		newValues[1] = format.Value{Kind: format.ValueText, Bytes: []byte(newName)}
		newValues[2] = format.Value{Kind: format.ValueText, Bytes: []byte(newName)}
		if oldRow[4].Kind == format.ValueText {
			newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(rewriteCreateTableName(string(oldRow[4].Bytes), newName))}
		}
		if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
			return ExecResult{}, err
		}
		oldTblName := tbl.Name
		// Collect shadow names BEFORE renaming the module: ShadowTables()
		// derives the names from the current table name.
		var shadows []string
		if so, ok := tbl.VirtualTbl.(vtab.ShadowOwner); ok {
			shadows = so.ShadowTables()
		}
		ae.Catalog.RemoveTable(oldTblName)
		tbl.Name = newName
		ae.Catalog.AddTable(tbl)
		if rn, ok := tbl.VirtualTbl.(vtab.Renamer); ok {
			if err := rn.Rename(newName); err != nil {
				return ExecResult{}, err
			}
		}
		for _, sh := range shadows {
			if err := ae.renameShadowTable(ctx, sh, newName+strings.TrimPrefix(sh, oldTblName)); err != nil {
				return ExecResult{}, err
			}
		}
		return ExecResult{SchemaChanged: true}, nil
	}

	isTemp := ae.Catalog.HasTempTable(ae.Stmt.Name)
	var oldRow []format.Value
	var rowID int64
	if !isTemp {
		var err error
		oldRow, rowID, err = ae.findSchemaRow(ctx, ae.Stmt.Name)
		if err != nil {
			return ExecResult{}, err
		}
		if oldRow == nil {
			return ExecResult{}, fmt.Errorf("exec: sqlite_schema row for table %q not found", ae.Stmt.Name)
		}
	}

	switch ae.Stmt.Action {
	case ast.AlterRenameTo:
		return ae.alterRenameTo(ctx, tbl, oldRow, rowID, isTemp)
	case ast.AlterRenameColumn:
		return ae.alterRenameColumn(ctx, tbl, oldRow, rowID, isTemp)
	case ast.AlterDropColumn:
		return ae.alterDropColumn(ctx, tbl, oldRow, rowID, isTemp)
	case ast.AlterAddColumn:
		return ae.alterAddColumn(ctx, tbl, oldRow, rowID, isTemp)
	case ast.AlterAddConstraint:
		return ae.alterAddConstraint(ctx, tbl, oldRow, rowID, isTemp)
	case ast.AlterDropConstraint:
		return ae.alterDropConstraint(ctx, tbl, oldRow, rowID, isTemp)
	case ast.AlterSetNotNull:
		return ae.alterSetNotNull(ctx, tbl, oldRow, rowID, isTemp)
	case ast.AlterDropNotNull:
		return ae.alterDropNotNull(ctx, tbl, oldRow, rowID, isTemp)
	}
	return ExecResult{}, fmt.Errorf("exec: unknown ALTER TABLE action %d", ae.Stmt.Action)
}

// findSchemaRow locates the sqlite_schema row whose type is "table" and whose
// name matches tableName.
func (ae *AlterTableExec) findSchemaRow(ctx context.Context, tableName string) ([]format.Value, int64, error) {
	cur := btree.NewTableCursor(ae.Tx.AsReader(), ae.SchemaRoot)
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return nil, 0, err
	}
	defer cur.Close()
	for cur.Valid() {
		row, err := decodeRow(cur.Payload(), 5)
		if err != nil {
			return nil, 0, err
		}
		if row.Values[0].Kind == format.ValueText &&
			string(row.Values[0].Bytes) == "table" &&
			row.Values[1].Kind == format.ValueText &&
			strings.EqualFold(string(row.Values[1].Bytes), tableName) {
			values := make([]format.Value, len(row.Values))
			copy(values, row.Values)
			return values, cur.RowID(), nil
		}
		if err := cur.Next(ctx); err != nil {
			return nil, 0, err
		}
	}
	return nil, 0, nil
}

// schemaRows returns every sqlite_schema row.
func (ae *AlterTableExec) schemaRows(ctx context.Context) ([]schemaRow, error) {
	cur := btree.NewTableCursor(ae.Tx.AsReader(), ae.SchemaRoot)
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return nil, err
	}
	defer cur.Close()
	var out []schemaRow
	for cur.Valid() {
		row, err := decodeRow(cur.Payload(), 5)
		if err != nil {
			return nil, err
		}
		values := make([]format.Value, len(row.Values))
		copy(values, row.Values)
		out = append(out, schemaRow{rowID: cur.RowID(), values: values})
		if err := cur.Next(ctx); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// renameShadowTable renames one shadow table's schema row (name,
// tbl_name and the CREATE TABLE SQL) and updates the in-memory catalog
// entry, keeping its b-tree root page so the data survives.
func (ae *AlterTableExec) renameShadowTable(ctx context.Context, oldName, newName string) error {
	shadow := ae.Catalog.Lookup(oldName)
	if shadow == nil {
		return nil
	}
	oldRow, rowID, err := ae.findSchemaRow(ctx, oldName)
	if err != nil {
		return err
	}
	if oldRow == nil {
		return nil
	}
	newValues := make([]format.Value, len(oldRow))
	copy(newValues, oldRow)
	newValues[1] = format.Value{Kind: format.ValueText, Bytes: []byte(newName)}
	newValues[2] = format.Value{Kind: format.ValueText, Bytes: []byte(newName)}
	if oldRow[4].Kind == format.ValueText {
		sql := string(oldRow[4].Bytes)
		// Rewrite the quoted table name in "CREATE TABLE "name"(...".
		if i := strings.Index(sql, "("); i >= 0 {
			quoted := `"` + strings.ReplaceAll(newName, `"`, `""`) + `"`
			sql = "CREATE TABLE " + quoted + sql[i:]
		} else {
			sql = rewriteCreateTableName(sql, newName)
		}
		newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(sql)}
	}
	if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
		return err
	}
	ae.Catalog.RemoveTable(oldName)
	shadow.Name = newName
	ae.Catalog.AddTable(shadow)
	return nil
}

// replaceSchemaRow deletes rowID and inserts the replacement values, keeping
// the same rowid (like SQLite's schema rewrite).
func (ae *AlterTableExec) replaceSchemaRow(ctx context.Context, rowID int64, values []format.Value) error {
	deleter := &btree.Deleter{
		Tx: ae.Tx, RootPage: ae.SchemaRoot,
		PageSize: ae.PageSize, Reserved: ae.Reserved,
	}
	if err := deleter.Delete(ctx, rowID); err != nil {
		return err
	}
	ins := &btree.SplittingInserter{
		Tx: ae.Tx, RootPage: ae.SchemaRoot,
		PageSize: ae.PageSize, Reserved: ae.Reserved,
	}
	return ins.Insert(ctx, rowID, encodeRecord(values))
}

func schemaRowType(row *schemaRow) string {
	if len(row.values) < 1 || row.values[0].Kind != format.ValueText {
		return ""
	}
	return strings.ToLower(string(row.values[0].Bytes))
}

func schemaRowName(row *schemaRow) string {
	if len(row.values) < 2 || row.values[1].Kind != format.ValueText {
		return ""
	}
	return string(row.values[1].Bytes)
}

func schemaRowTblName(row *schemaRow) string {
	if len(row.values) < 3 || row.values[2].Kind != format.ValueText {
		return ""
	}
	return string(row.values[2].Bytes)
}

func schemaRowSQL(row *schemaRow) string {
	if len(row.values) < 5 || row.values[4].Kind != format.ValueText {
		return ""
	}
	return string(row.values[4].Bytes)
}

func (ae *AlterTableExec) alterRenameTo(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64, isTemp bool) (ExecResult, error) {
	newName := ae.Stmt.NewName
	if strings.EqualFold(newName, tbl.Name) {
		return ExecResult{SchemaChanged: true}, nil // no-op rename
	}

	if isTemp {
		if ae.Catalog.HasTempTable(newName) {
			return ExecResult{}, fmt.Errorf("exec: there is already another table or index with this name: %s", newName)
		}
		oldName := tbl.Name
		ae.Catalog.RemoveTempTable(oldName)
		tbl.Name = newName
		for _, index := range tbl.Indexes {
			index.Table = newName
		}
		ae.Catalog.AddTempTable(tbl)
		return ExecResult{SchemaChanged: true}, nil
	}

	// The destination name must be unused by every persistent schema object
	// (SQLite: "there is already another table or index with this name").
	rows, err := ae.schemaRows(ctx)
	if err != nil {
		return ExecResult{}, err
	}
	for i := range rows {
		if rows[i].rowID != rowID && strings.EqualFold(schemaRowName(&rows[i]), newName) {
			return ExecResult{}, fmt.Errorf("exec: there is already another table or index with this name: %s", newName)
		}
	}
	if ae.Catalog.HasTempTable(newName) {
		return ExecResult{}, fmt.Errorf("exec: there is already another table or index with this name: %s", newName)
	}
	if v := ae.catalogViews(); v != nil {
		for _, view := range v {
			if strings.EqualFold(view.Name, newName) {
				return ExecResult{}, fmt.Errorf("exec: there is already another table or index with this name: %s", newName)
			}
		}
	}

	// Rewrite the table's own schema row.
	newValues := make([]format.Value, len(oldRow))
	copy(newValues, oldRow)
	newValues[1] = format.Value{Kind: format.ValueText, Bytes: []byte(newName)}
	newValues[2] = format.Value{Kind: format.ValueText, Bytes: []byte(newName)}
	if oldRow[4].Kind == format.ValueText {
		newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(rewriteCreateTableName(string(oldRow[4].Bytes), newName))}
	}

	// Rewrite dependent objects atomically.
	for i := range rows {
		if rows[i].rowID == rowID {
			continue
		}
		var rewritten []format.Value
		switch schemaRowType(&rows[i]) {
		case "index":
			if strings.EqualFold(schemaRowTblName(&rows[i]), tbl.Name) {
				rewritten = make([]format.Value, len(rows[i].values))
				copy(rewritten, rows[i].values)
				rewritten[2] = format.Value{Kind: format.ValueText, Bytes: []byte(newName)}
				if sql := schemaRowSQL(&rows[i]); sql != "" {
					rewritten[4] = format.Value{Kind: format.ValueText, Bytes: []byte(rewriteIndexTableName(sql, newName))}
				}
			}
		case "view", "trigger":
			if sql := schemaRowSQL(&rows[i]); sql != "" {
				rewrittenSQL := rewriteTableNameInSQL(sql, tbl.Name, newName)
				isOwnedTrigger := schemaRowType(&rows[i]) == "trigger" && strings.EqualFold(schemaRowTblName(&rows[i]), tbl.Name)
				if rewrittenSQL != sql || isOwnedTrigger {
					rewritten = make([]format.Value, len(rows[i].values))
					copy(rewritten, rows[i].values)
					rewritten[4] = format.Value{Kind: format.ValueText, Bytes: []byte(rewrittenSQL)}
					// Triggers are registered under their target table's
					// name (sqlite_schema.tbl_name), which must follow the
					// rename so the trigger keeps firing.
					if isOwnedTrigger {
						rewritten[2] = format.Value{Kind: format.ValueText, Bytes: []byte(newName)}
					}
				}
			}
		case "table":
			if sql := schemaRowSQL(&rows[i]); sql != "" {
				rewrittenSQL := rewriteTableNameInFKReferences(sql, tbl.Name, newName)
				if rewrittenSQL != sql {
					rewritten = make([]format.Value, len(rows[i].values))
					copy(rewritten, rows[i].values)
					rewritten[4] = format.Value{Kind: format.ValueText, Bytes: []byte(rewrittenSQL)}
				}
			}
		}
		if rewritten != nil {
			if err := ae.replaceSchemaRow(ctx, rows[i].rowID, rewritten); err != nil {
				return ExecResult{}, err
			}
		}
	}

	// AUTOINCREMENT continuity: sqlite_sequence keeps its row, renamed.
	if tbl.AutoIncrement {
		if err := ae.renameSequenceRow(ctx, tbl.Name, newName); err != nil {
			return ExecResult{}, err
		}
	}

	if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
		return ExecResult{}, err
	}

	// Update the in-memory catalog so statements in the same transaction see
	// the new name.
	oldName := tbl.Name
	ae.Catalog.RemoveTable(oldName)
	tbl.Name = newName
	tbl.SQL = string(newValues[4].Bytes)
	ae.Catalog.AddTable(tbl)
	for _, index := range tbl.Indexes {
		index.Table = newName
		if index.SQL != "" {
			index.SQL = rewriteIndexTableName(index.SQL, newName)
		}
	}
	if triggers := ae.catalogTriggers(); triggers != nil {
		for _, trigger := range triggers {
			if strings.EqualFold(trigger.Table, oldName) {
				trigger.Table = newName
			}
		}
	}
	return ExecResult{SchemaChanged: true}, nil
}

// renameSequenceRow renames the sqlite_sequence entry for an AUTOINCREMENT
// table after RENAME TO.
func (ae *AlterTableExec) renameSequenceRow(ctx context.Context, oldName, newName string) error {
	sequenceTable := ae.Catalog.Lookup("sqlite_sequence")
	if sequenceTable == nil {
		return nil
	}
	cur := btree.NewTableCursor(ae.Tx.AsReader(), pager.PageNo(sequenceTable.RootPage))
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return err
	}
	defer cur.Close()
	for cur.Valid() {
		row, err := decodeRow(cur.Payload(), 2)
		if err != nil {
			return err
		}
		if len(row.Values) > 0 && row.Values[0].Kind == format.ValueText &&
			strings.EqualFold(string(row.Values[0].Bytes), oldName) {
			seqRowID := cur.RowID()
			values := make([]format.Value, len(row.Values))
			copy(values, row.Values)
			values[0] = format.Value{Kind: format.ValueText, Bytes: []byte(newName)}
			cur.Close()
			seqRoot := pager.PageNo(sequenceTable.RootPage)
			if err := (&btree.Deleter{Tx: ae.Tx, RootPage: seqRoot, PageSize: ae.PageSize, Reserved: ae.Reserved}).Delete(ctx, seqRowID); err != nil {
				return err
			}
			return (&btree.SplittingInserter{Tx: ae.Tx, RootPage: seqRoot, PageSize: ae.PageSize, Reserved: ae.Reserved}).Insert(ctx, seqRowID, encodeRecord(values))
		}
		if err := cur.Next(ctx); err != nil {
			return err
		}
	}
	return nil
}

// catalogViews returns the analyzer view list when the wrapped catalog
// exposes it; nil otherwise.
func (ae *AlterTableExec) catalogViews() []*analyzer.View {
	if shim, ok := ae.Catalog.(catalogShim); ok {
		out := shim.Views()
		for _, v := range shim.TempViews {
			out = append(out, v)
		}
		return out
	}
	return nil
}

// catalogTriggers returns the analyzer trigger list when the wrapped catalog
// exposes it; nil otherwise.
func (ae *AlterTableExec) catalogTriggers() []*analyzer.TriggerInfo {
	if shim, ok := ae.Catalog.(catalogShim); ok {
		return shim.Triggers()
	}
	return nil
}

// isRowidAlias reports whether col is one of SQLite's special rowid alias
// names (ROWID, _ROWID_, OID) on a rowid table (SQLite 3.54.0+).
func isRowidAlias(tbl *analyzer.Table, col string) bool {
	if tbl == nil || tbl.WithoutRowID {
		return false
	}
	return strings.EqualFold(col, "rowid") || strings.EqualFold(col, "_rowid_") || strings.EqualFold(col, "oid")
}

func (ae *AlterTableExec) alterRenameColumn(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64, isTemp bool) (ExecResult, error) {
	oldName := ae.Stmt.RenameCol
	newName := ae.Stmt.RenameNewCol
	colIdx := -1
	for i, column := range tbl.Columns {
		if strings.EqualFold(column.Name, oldName) {
			colIdx = i
			break
		}
	}
	if colIdx < 0 {
		return ExecResult{}, fmt.Errorf("exec: no such column: %q", oldName)
	}
	if isRowidAlias(tbl, oldName) {
		return ExecResult{}, fmt.Errorf("exec: cannot rename from rowid alias: %s", oldName)
	}
	if isRowidAlias(tbl, newName) {
		return ExecResult{}, fmt.Errorf("exec: cannot rename to rowid alias: %s", newName)
	}
	if strings.EqualFold(oldName, newName) {
		return ExecResult{SchemaChanged: true}, nil // no-op rename
	}
	for i, column := range tbl.Columns {
		if i != colIdx && strings.EqualFold(column.Name, newName) {
			return ExecResult{}, fmt.Errorf("exec: duplicate column name: %s", newName)
		}
	}

	if !isTemp {
		// Rewrite the table's own SQL text.
		newValues := make([]format.Value, len(oldRow))
		copy(newValues, oldRow)
		if oldRow[4].Kind == format.ValueText {
			newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(rewriteColumnNameInTableSQL(string(oldRow[4].Bytes), oldName, newName))}
		}

		// Rewrite dependent objects: indexes on this table, views and triggers
		// referencing the column, and foreign keys in other tables referencing
		// it as the parent column.
		rows, err := ae.schemaRows(ctx)
		if err != nil {
			return ExecResult{}, err
		}
		// Pre-validate views and triggers for USING / NATURAL JOIN references
		// before modifying any schema rows (SQLite 3.55.0).
		for i := range rows {
			if rows[i].rowID == rowID {
				continue
			}
			rowType := schemaRowType(&rows[i])
			if rowType != "view" && rowType != "trigger" {
				continue
			}
			sql := schemaRowSQL(&rows[i])
			if sql == "" {
				continue
			}
			if err := checkRenameColumnInJoin(sql, rowType, schemaRowName(&rows[i]), tbl.Name, oldName, ae.Catalog); err != nil {
				return ExecResult{}, err
			}
		}
		for _, v := range ae.catalogViews() {
			if v != nil && v.SQL != "" {
				if err := checkRenameColumnInJoin(v.SQL, "view", v.Name, tbl.Name, oldName, ae.Catalog); err != nil {
					return ExecResult{}, err
				}
			}
		}
		for _, tr := range ae.catalogTriggers() {
			if tr != nil && tr.SQL != "" {
				if err := checkRenameColumnInJoin(tr.SQL, "trigger", tr.Name, tbl.Name, oldName, ae.Catalog); err != nil {
					return ExecResult{}, err
				}
			}
		}
		for i := range rows {
			if rows[i].rowID == rowID {
				continue
			}
			var rewritten []format.Value
			sql := schemaRowSQL(&rows[i])
			if sql == "" {
				continue
			}
			var rewrittenSQL string
			switch schemaRowType(&rows[i]) {
			case "index":
				if strings.EqualFold(schemaRowTblName(&rows[i]), tbl.Name) {
					rewrittenSQL = rewriteColumnNameInIndexSQL(sql, oldName, newName)
				}
			case "view", "trigger":
				rewrittenSQL = rewriteColumnNameInSchemaSQL(sql, tbl.Name, oldName, newName)
			case "table":
				rewrittenSQL = rewriteColumnNameInFKReferences(sql, tbl.Name, oldName, newName)
			}
			if rewrittenSQL != "" && rewrittenSQL != sql {
				rewritten = make([]format.Value, len(rows[i].values))
				copy(rewritten, rows[i].values)
				rewritten[4] = format.Value{Kind: format.ValueText, Bytes: []byte(rewrittenSQL)}
			}
			if rewritten != nil {
				if err := ae.replaceSchemaRow(ctx, rows[i].rowID, rewritten); err != nil {
					return ExecResult{}, err
				}
			}
		}

		if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
			return ExecResult{}, err
		}
		tbl.SQL = string(newValues[4].Bytes)
	}

	// In-memory catalog: column name and index SQLs.
	tbl.Columns[colIdx].Name = newName
	for _, index := range tbl.Indexes {
		if index.SQL != "" {
			index.SQL = rewriteColumnNameInIndexSQL(index.SQL, oldName, newName)
		}
	}
	return ExecResult{SchemaChanged: true}, nil
}

// columnIsPrimaryKey reports whether column ordinal i is part of the primary
// key (rowid alias, column-level PRIMARY KEY, or table-level composite PK).
func columnIsPrimaryKey(table *analyzer.Table, i int) bool {
	if i < 0 || i >= len(table.Columns) {
		return false
	}
	if table.Columns[i].PrimaryKey {
		return true
	}
	for _, constraint := range table.Constraints {
		if constraint.Kind != analyzer.ConstraintPrimaryKey {
			continue
		}
		keys := constraint.Keys
		if len(keys) == 0 {
			for _, name := range constraint.Cols {
				keys = append(keys, ast.IndexKey{Column: name})
			}
		}
		for _, key := range keys {
			if strings.EqualFold(key.Column, table.Columns[i].Name) {
				return true
			}
		}
	}
	return false
}

// columnIsUnique reports whether column ordinal i carries a UNIQUE constraint
// (column-level or table-level).
func columnIsUnique(table *analyzer.Table, i int) bool {
	if i < 0 || i >= len(table.Columns) {
		return false
	}
	if table.Columns[i].Unique {
		return true
	}
	for _, constraint := range table.Constraints {
		if constraint.Kind != analyzer.ConstraintUnique {
			continue
		}
		keys := constraint.Keys
		if len(keys) == 0 {
			for _, name := range constraint.Cols {
				keys = append(keys, ast.IndexKey{Column: name})
			}
		}
		for _, key := range keys {
			if strings.EqualFold(key.Column, table.Columns[i].Name) {
				return true
			}
		}
	}
	return false
}

// indexReferencesColumn reports whether an index references column ordinal i
// (as a key column or through its partial-index WHERE predicate).
func indexReferencesColumn(index *analyzer.Index, i int, table *analyzer.Table) bool {
	for _, ordinal := range index.Columns {
		if ordinal == i {
			return true
		}
	}
	if i >= 0 && i < len(table.Columns) {
		colName := table.Columns[i].Name
		for _, key := range index.Keys {
			if key.Expr != nil && exprReferencesColumn(key.Expr, colName) {
				return true
			}
		}
		if index.Where != nil {
			return exprReferencesColumn(index.Where, colName)
		}
	}
	return false
}

func (ae *AlterTableExec) alterDropColumn(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64, isTemp bool) (ExecResult, error) {
	colName := ae.Stmt.RenameCol
	colIdx := -1
	for i, column := range tbl.Columns {
		if strings.EqualFold(column.Name, colName) {
			colIdx = i
			break
		}
	}
	if colIdx < 0 {
		return ExecResult{}, fmt.Errorf("exec: no such column: %q", colName)
	}
	if isRowidAlias(tbl, colName) {
		return ExecResult{}, fmt.Errorf("exec: cannot drop rowid alias: %s", colName)
	}
	if len(tbl.Columns) <= 1 {
		return ExecResult{}, fmt.Errorf("exec: cannot drop column %q: no other columns exist", colName)
	}

	// SQLite's DROP COLUMN dependency rules (probed against 3.53.4).
	if columnIsPrimaryKey(tbl, colIdx) {
		return ExecResult{}, fmt.Errorf("exec: cannot drop PRIMARY KEY column: %q", colName)
	}
	if columnIsUnique(tbl, colIdx) {
		return ExecResult{}, fmt.Errorf("exec: cannot drop UNIQUE column: %q", colName)
	}
	for _, index := range tbl.Indexes {
		if indexReferencesColumn(index, colIdx, tbl) {
			return ExecResult{}, fmt.Errorf("exec: error in index %s after drop column: no such column: %s", index.Name, colName)
		}
	}
	for _, constraint := range tbl.Constraints {
		if constraint.Kind == analyzer.ConstraintCheck && exprReferencesColumn(constraint.Expr, colName) {
			return ExecResult{}, fmt.Errorf("exec: error in table %s after drop column: no such column: %s", tbl.Name, colName)
		}
	}
	for i, column := range tbl.Columns {
		if i != colIdx && column.Check != nil && exprReferencesColumn(column.Check, colName) {
			return ExecResult{}, fmt.Errorf("exec: error in table %s after drop column: no such column: %s", tbl.Name, colName)
		}
		if i != colIdx && column.Generated != nil && exprReferencesColumn(column.Generated, colName) {
			return ExecResult{}, fmt.Errorf("exec: error in table %s after drop column: no such column: %s", tbl.Name, colName)
		}
	}
	for _, constraint := range tbl.Constraints {
		if constraint.Kind != analyzer.ConstraintForeignKey {
			continue
		}
		for _, local := range constraint.Cols {
			if strings.EqualFold(local, colName) {
				if len(constraint.Cols) > 1 {
					return ExecResult{}, fmt.Errorf("exec: error in table %s after drop column: unknown column %q in foreign key definition", tbl.Name, colName)
				}
				// Single-column FK: the constraint is dropped with the column.
			}
		}
	}
	if !isTemp {
		// Views referencing the column block the drop.
		rows, err := ae.schemaRows(ctx)
		if err != nil {
			return ExecResult{}, err
		}
		for i := range rows {
			if rows[i].rowID == rowID || schemaRowType(&rows[i]) != "view" {
				continue
			}
			if sql := schemaRowSQL(&rows[i]); sql != "" && schemaSQLReferencesTable(sql, tbl.Name) && schemaSQLReferencesColumn(sql, colName) {
				return ExecResult{}, fmt.Errorf("exec: error in view %s after drop column: no such column: %s", schemaRowName(&rows[i]), colName)
			}
		}
	}

	// Physical rebuild: rows without the dropped column, into a new root.
	newCols := make([]analyzer.Column, 0, len(tbl.Columns)-1)
	keepIdxs := make([]int, 0, len(tbl.Columns)-1)
	for i, column := range tbl.Columns {
		if i != colIdx {
			keepIdxs = append(keepIdxs, i)
			newCols = append(newCols, column)
		}
	}
	oldRoot := pager.PageNo(tbl.RootPage)
	var newRoot pager.PageNo
	var err error
	if tbl.WithoutRowID {
		newRoot, err = ae.rebuildWithoutRowID(ctx, tbl, keepIdxs, newCols)
		if err != nil {
			return ExecResult{}, err
		}
	} else {
		newRoot, err = ae.rebuildRowidTable(ctx, tbl, keepIdxs, newCols)
		if err != nil {
			return ExecResult{}, err
		}
	}

	if isTemp {
		if err := freeTreePages(ctx, ae.Tx, oldRoot); err != nil {
			return ExecResult{}, err
		}
	} else {
		// Rewrite the table SQL text and schema row.
		newValues := make([]format.Value, len(oldRow))
		copy(newValues, oldRow)
		if oldRow[4].Kind == format.ValueText {
			newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(stripColumnDefinition(string(oldRow[4].Bytes), colName))}
		}
		newValues[3] = format.Value{Kind: format.ValueInt, Int: int64(newRoot)}
		if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
			return ExecResult{}, err
		}
		if err := ae.finishRootSwap(ctx, oldRoot); err != nil {
			return ExecResult{}, err
		}
		tbl.SQL = string(newValues[4].Bytes)
	}

	// In-memory catalog: columns, constraints, root page, and index ordinals.
	tbl.Columns = newCols
	keptConstraints := tbl.Constraints[:0]
	for _, constraint := range tbl.Constraints {
		if constraint.Kind == analyzer.ConstraintForeignKey && len(constraint.Cols) == 1 && strings.EqualFold(constraint.Cols[0], colName) {
			continue
		}
		keptConstraints = append(keptConstraints, constraint)
	}
	tbl.Constraints = keptConstraints
	tbl.RootPage = uint32(newRoot)
	for _, index := range tbl.Indexes {
		for k, ordinal := range index.Columns {
			if ordinal > colIdx {
				index.Columns[k] = ordinal - 1
			}
		}
	}
	return ExecResult{SchemaChanged: true}, nil
}

// allOrdinals returns [0, n).
func allOrdinals(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// rebuildRowidTable copies all rows of a rowid table into a freshly allocated
// root, keeping only the columns in keepIdxs (old ordinals), re-encoded
// against the new column list.
func (ae *AlterTableExec) rebuildRowidTable(ctx context.Context, tbl *analyzer.Table, keepIdxs []int, newCols []analyzer.Column) (pager.PageNo, error) {
	return ae.rebuildRowidTableFn(ctx, tbl, newCols, keepIdxs, nil)
}

// rebuildRowidTableFn is rebuildRowidTable with an optional per-row transform
// applied after column selection.
func (ae *AlterTableExec) rebuildRowidTableFn(ctx context.Context, tbl *analyzer.Table, newCols []analyzer.Column, keepIdxs []int, transform func(int64, []format.Value) ([]format.Value, error)) (pager.PageNo, error) {
	newRoot, rawRoot, err := ae.Tx.Allocate(ctx)
	if err != nil {
		return 0, err
	}
	if _, err := format.NewLeafPage(format.LeafTable, rawRoot, uint32(newRoot)); err != nil {
		return 0, err
	}
	if err := ae.Tx.PtrmapSet(ctx, newRoot, pager.PtrmapRootPage, 0); err != nil {
		return 0, err
	}
	inserter := &btree.SplittingInserter{
		Tx: ae.Tx, RootPage: newRoot,
		PageSize: ae.PageSize, Reserved: ae.Reserved,
	}
	oldCur := btree.NewTableCursor(ae.Tx.AsReader(), pager.PageNo(tbl.RootPage))
	if err := oldCur.First(ctx); err != nil {
		oldCur.Close()
		return 0, err
	}
	for oldCur.Valid() {
		row, err := decodeTableRow(oldCur.Payload(), tbl, oldCur.RowID())
		if err != nil {
			oldCur.Close()
			return 0, err
		}
		newRow := make([]format.Value, len(keepIdxs))
		for newI, oldI := range keepIdxs {
			if oldI >= 0 && oldI < len(row.Values) {
				newRow[newI] = row.Values[oldI]
			} else {
				newRow[newI] = format.Value{Kind: format.ValueNull}
			}
		}
		if transform != nil {
			newRow, err = transform(oldCur.RowID(), newRow)
			if err != nil {
				oldCur.Close()
				return 0, err
			}
		}
		newTbl := &analyzer.Table{Name: tbl.Name, Columns: newCols}
		payload := encodeTableRecord(newTbl, newRow)
		if err := inserter.Insert(ctx, oldCur.RowID(), payload); err != nil {
			oldCur.Close()
			return 0, err
		}
		if err := oldCur.Next(ctx); err != nil {
			oldCur.Close()
			return 0, err
		}
	}
	oldCur.Close()
	return newRoot, nil
}

// rebuildWithoutRowID copies all rows of a WITHOUT ROWID table into a freshly
// allocated index-btree root, keeping only the columns in keepIdxs.
func (ae *AlterTableExec) rebuildWithoutRowID(ctx context.Context, tbl *analyzer.Table, keepIdxs []int, newCols []analyzer.Column) (pager.PageNo, error) {
	return ae.rebuildWithoutRowIDFn(ctx, tbl, keepIdxs, newCols, nil)
}

// rebuildWithoutRowIDFn is rebuildWithoutRowID with an optional per-row
// transform applied after column selection.
func (ae *AlterTableExec) rebuildWithoutRowIDFn(ctx context.Context, tbl *analyzer.Table, keepIdxs []int, newCols []analyzer.Column, transform func([]format.Value) ([]format.Value, error)) (pager.PageNo, error) {
	newTbl := &analyzer.Table{
		Name: tbl.Name, Columns: newCols, WithoutRowID: true, Strict: tbl.Strict,
		Constraints: tbl.Constraints, // table-level PRIMARY KEY lives here
	}
	newRoot, rawRoot, err := ae.Tx.Allocate(ctx)
	if err != nil {
		return 0, err
	}
	if _, err := format.NewLeafPage(format.LeafIndex, rawRoot, uint32(newRoot)); err != nil {
		return 0, err
	}
	if err := ae.Tx.PtrmapSet(ctx, newRoot, pager.PtrmapRootPage, 0); err != nil {
		return 0, err
	}
	pkOrdinals, err := withoutRowIDPrimaryKeyOrdinals(newTbl)
	if err != nil {
		return 0, err
	}
	inserter := &btree.IndexInserter{
		Tx:         ae.Tx,
		RootPage:   newRoot,
		PageSize:   ae.PageSize,
		Reserved:   ae.Reserved,
		Unique:     true,
		UniqueCols: len(pkOrdinals),
		KeySpecs:   withoutRowIDKeySpecs(newTbl),
	}
	oldCur := btree.NewIndexCursor(ae.Tx.AsReader(), pager.PageNo(tbl.RootPage))
	if err := oldCur.First(ctx); err != nil {
		oldCur.Close()
		return 0, err
	}
	for oldCur.Valid() {
		values, err := decodeWithoutRowIDRecord(tbl, oldCur.Key())
		if err != nil {
			oldCur.Close()
			return 0, err
		}
		newValues := make([]format.Value, len(keepIdxs))
		for newI, oldI := range keepIdxs {
			if oldI < len(values) {
				newValues[newI] = values[oldI]
			} else {
				newValues[newI] = format.Value{Kind: format.ValueNull}
			}
		}
		if transform != nil {
			newValues, err = transform(newValues)
			if err != nil {
				oldCur.Close()
				return 0, err
			}
		}
		record, err := encodeWithoutRowIDRecord(newTbl, newValues)
		if err != nil {
			oldCur.Close()
			return 0, err
		}
		if err := inserter.Insert(ctx, record); err != nil {
			oldCur.Close()
			return 0, err
		}
		if err := oldCur.Next(ctx); err != nil {
			oldCur.Close()
			return 0, err
		}
	}
	oldCur.Close()
	return newRoot, nil
}

func (ae *AlterTableExec) alterAddColumn(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64, isTemp bool) (ExecResult, error) {
	newCol := ae.Stmt.NewCol
	for _, column := range tbl.Columns {
		if strings.EqualFold(column.Name, newCol.Name) {
			return ExecResult{}, fmt.Errorf("exec: duplicate column name: %s", newCol.Name)
		}
	}
	if tbl.Strict {
		if err := validateStrictColumnType(newCol.Name, newCol.Type); err != nil {
			return ExecResult{}, err
		}
	}
	if newCol.PrimaryKey {
		return ExecResult{}, fmt.Errorf("exec: Cannot add a PRIMARY KEY column")
	}
	if newCol.Unique {
		return ExecResult{}, fmt.Errorf("exec: Cannot add a UNIQUE column")
	}
	if isRowidAlias(tbl, newCol.Name) {
		return ExecResult{}, fmt.Errorf("exec: cannot add rowid alias: %s", newCol.Name)
	}
	if newCol.NotNull && (newCol.Default == nil || isNullLiteral(newCol.Default)) {
		return ExecResult{}, fmt.Errorf("exec: Cannot add a NOT NULL column with default value NULL")
	}
	if newCol.Generated != nil {
		if newCol.GeneratedStored {
			return ExecResult{}, fmt.Errorf("cannot add a STORED column")
		}
		synth := &ast.CreateTableStmt{
			Name:         tbl.Name,
			WithoutRowid: tbl.WithoutRowID,
			Strict:       tbl.Strict,
			Cols:         make([]ast.ColumnDef, 0, len(tbl.Columns)+1),
		}
		for _, c := range tbl.Columns {
			synth.Cols = append(synth.Cols, ast.ColumnDef{
				Name: c.Name, Type: c.DeclType, Collation: c.Collation,
				Default: c.Default, PrimaryKey: c.PrimaryKey,
				Generated: c.Generated, GeneratedStored: c.GeneratedStored,
			})
		}
		synth.Cols = append(synth.Cols, *newCol)
		if err := validateGeneratedDefinition(synth); err != nil {
			return ExecResult{}, err
		}
	}
	colAffinity := analyzer.AffinityForDeclType(newCol.Type)
	if tbl.Strict && strings.EqualFold(strings.TrimSpace(newCol.Type), "ANY") {
		colAffinity = analyzer.AffinityNone
	}

	// Build the candidate table shape so both backfill and CHECK validation
	// resolve column names (including the newly added column).
	newTbl := &analyzer.Table{
		Name: tbl.Name, WithoutRowID: tbl.WithoutRowID, Strict: tbl.Strict,
		Constraints: tbl.Constraints,
		Columns: append(append([]analyzer.Column(nil), tbl.Columns...), analyzer.Column{
			Name: newCol.Name, DeclType: newCol.Type,
			Affinity: colAffinity, Collation: newCol.Collation,
			Generated: newCol.Generated, GeneratedStored: newCol.GeneratedStored,
		}),
	}
	if newCol.Check != nil {
		if err := resolveConstraintColumns(newCol.Check, newTbl); err != nil {
			return ExecResult{}, err
		}
	}

	evalContext := NewEvalContext(ctx, nil, nil)
	needBackfill := newCol.Generated == nil
	oldRoot := pager.PageNo(tbl.RootPage)
	var newRoot pager.PageNo
	if needBackfill {
		var evaluator Eval
		if newCol.Default != nil {
			if err := resolveConstraintColumns(newCol.Default, newTbl); err != nil {
				return ExecResult{}, err
			}
			var err error
			evaluator, err = Compile(newCol.Default)
			if err != nil {
				return ExecResult{}, err
			}
		}
		backfill := func(rID int64, values []format.Value) ([]format.Value, error) {
			out := make([]format.Value, len(values)+1)
			copy(out, values)
			out[len(values)] = format.Value{Kind: format.ValueNull}
			if evaluator != nil {
				row := &Row{Values: out}
				value, err := evaluator(row, evalContext)
				if err != nil {
					return nil, err
				}
				out[len(values)] = applyAffinity(value, colAffinity)
			}
			if err := validateStrictTable(newTbl, out); err != nil {
				return nil, err
			}
			if newCol.Check != nil {
				ok, err := evaluateCheck(newCol.Check, newTbl, out, rID, evalContext)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, errs.New(errs.ConstraintCheck, fmt.Sprintf("CHECK constraint failed: %s", newCol.Name))
				}
			}
			return out, nil
		}
		var err error
		if tbl.WithoutRowID {
			newRoot, err = ae.rebuildWithoutRowIDFn(ctx, tbl, allOrdinals(len(tbl.Columns)), newTbl.Columns, func(v []format.Value) ([]format.Value, error) {
				return backfill(0, v)
			})
		} else {
			newRoot, err = ae.rebuildRowidTableFn(ctx, tbl, newTbl.Columns, allOrdinals(len(tbl.Columns)), backfill)
		}
		if err != nil {
			return ExecResult{}, err
		}
	} else if newCol.Check != nil {
		genEval, err := Compile(newCol.Generated)
		if err != nil {
			return ExecResult{}, err
		}
		validate := func(rID int64, values []format.Value) error {
			out := make([]format.Value, len(values)+1)
			copy(out, values)
			out[len(values)] = format.Value{Kind: format.ValueNull}
			val, err := genEval(&Row{Values: out}, evalContext)
			if err != nil {
				return err
			}
			out[len(values)] = applyAffinity(val, colAffinity)
			ok, err := evaluateCheck(newCol.Check, newTbl, out, rID, evalContext)
			if err != nil {
				return err
			}
			if !ok {
				return errs.New(errs.ConstraintCheck, fmt.Sprintf("CHECK constraint failed: %s", newCol.Name))
			}
			return nil
		}
		if tbl.WithoutRowID {
			err = ae.visitRowsWithoutRowID(ctx, tbl, func(v []format.Value) error { return validate(0, v) })
		} else {
			err = ae.visitRowsRowid(ctx, tbl, validate)
		}
		if err != nil {
			return ExecResult{}, err
		}
	}

	if isTemp {
		if newRoot != 0 {
			if err := freeTreePages(ctx, ae.Tx, oldRoot); err != nil {
				return ExecResult{}, err
			}
			tbl.RootPage = uint32(newRoot)
		}
	} else {
		// SQLite appends the column definition to the CREATE TABLE text.
		newValues := make([]format.Value, len(oldRow))
		copy(newValues, oldRow)
		if oldRow[4].Kind == format.ValueText {
			defText := strings.TrimSpace(newCol.Raw)
			if defText == "" {
				defText = newCol.Name
				if newCol.Type != "" {
					defText += " " + newCol.Type
				}
			}
			if defText != "" && defText[0] != '"' && defText[0] != '`' && defText[0] != '[' {
				switch strings.ToUpper(newCol.Name) {
				case "CHECK", "UNIQUE", "PRIMARY", "FOREIGN", "CONSTRAINT":
					if len(defText) >= len(newCol.Name) && strings.EqualFold(defText[:len(newCol.Name)], newCol.Name) {
						defText = quoteName(newCol.Name) + defText[len(newCol.Name):]
					}
				}
			}
			oldSQL := strings.TrimSpace(string(oldRow[4].Bytes))
			// The column list closes at the last ')' (tables may carry trailing
			// keywords like WITHOUT ROWID / STRICT after it).
			if closeIdx := strings.LastIndex(oldSQL, ")"); closeIdx >= 0 {
				oldSQL = strings.TrimRight(oldSQL[:closeIdx], " \t\n\r") + ", " + defText + oldSQL[closeIdx:]
				newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(oldSQL)}
			}
		}
		if newRoot != 0 {
			newValues[3] = format.Value{Kind: format.ValueInt, Int: int64(newRoot)}
		}
		if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
			return ExecResult{}, err
		}
		if newRoot != 0 {
			if err := ae.finishRootSwap(ctx, oldRoot); err != nil {
				return ExecResult{}, err
			}
			tbl.RootPage = uint32(newRoot)
		}
		tbl.SQL = string(newValues[4].Bytes)
	}

	// In-memory catalog.
	tbl.Columns = append(tbl.Columns, analyzer.Column{
		Name: newCol.Name, DeclType: newCol.Type,
		Affinity:  colAffinity,
		Collation: newCol.Collation, Default: newCol.Default,
		NotNull: newCol.NotNull, NotNullConflict: newCol.NotNullConflict,
		Check: newCol.Check, CheckName: newCol.CheckName,
		Generated: newCol.Generated, GeneratedStored: newCol.GeneratedStored,
	})
	if newCol.RefTbl != "" {
		tbl.Constraints = append(tbl.Constraints, &analyzer.TableConstraint{
			Kind: analyzer.ConstraintForeignKey, Cols: []string{newCol.Name},
			FTable: newCol.RefTbl, FCols: newCol.RefCols,
			OnDelete: newCol.OnDelete, OnUpdate: newCol.OnUpdate,
			Match: newCol.Match, Deferrable: newCol.Deferrable, InitiallyDeferred: newCol.InitiallyDeferred,
		})
	}
	return ExecResult{SchemaChanged: true}, nil
}

func (ae *AlterTableExec) alterAddConstraint(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64, isTemp bool) (ExecResult, error) {
	name := ae.Stmt.ConstraintName
	if name != "" {
		for _, constraint := range tbl.Constraints {
			if strings.EqualFold(constraint.Name, name) {
				return ExecResult{}, fmt.Errorf("exec: constraint %s already exists", name)
			}
		}
	}
	// The CHECK expression must reference only existing columns.
	if err := resolveConstraintColumns(ae.Stmt.CheckExpr, tbl); err != nil {
		return ExecResult{}, err
	}
	// Existing rows must satisfy the new constraint (SQLite validates the
	// whole table before committing the ALTER).
	evalContext := NewEvalContext(ctx, nil, nil)
	validate := func(rID int64, values []format.Value) error {
		ok, err := evaluateCheck(ae.Stmt.CheckExpr, tbl, values, rID, evalContext)
		if err != nil {
			return err
		}
		if !ok {
			return errs.New(errs.Constraint, "constraint failed")
		}
		return nil
	}
	var err error
	if tbl.WithoutRowID {
		err = ae.visitRowsWithoutRowID(ctx, tbl, func(v []format.Value) error { return validate(0, v) })
	} else {
		err = ae.visitRowsRowid(ctx, tbl, validate)
	}
	if err != nil {
		return ExecResult{}, err
	}

	if !isTemp {
		// Append the constraint clause to the CREATE TABLE text.
		newValues := make([]format.Value, len(oldRow))
		copy(newValues, oldRow)
		if oldRow[4].Kind == format.ValueText {
			oldSQL := strings.TrimSpace(string(oldRow[4].Bytes))
			if closeIdx := strings.LastIndex(oldSQL, ")"); closeIdx >= 0 {
				var clause string
				if name != "" {
					clause = fmt.Sprintf("CONSTRAINT %s CHECK (%s)", name, ae.Stmt.CheckRaw)
				} else {
					clause = fmt.Sprintf("CHECK (%s)", ae.Stmt.CheckRaw)
				}
				if ae.Stmt.Conflict != "" {
					clause += " ON CONFLICT " + strings.ToUpper(ae.Stmt.Conflict)
				}
				oldSQL = strings.TrimRight(oldSQL[:closeIdx], " \t\n\r") + ", " + clause + oldSQL[closeIdx:]
				newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(oldSQL)}
			}
		}
		if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
			return ExecResult{}, err
		}
		tbl.SQL = string(newValues[4].Bytes)
	}
	tbl.Constraints = append(tbl.Constraints, &analyzer.TableConstraint{
		Name: name, Kind: analyzer.ConstraintCheck, Expr: ae.Stmt.CheckExpr, Conflict: ae.Stmt.Conflict,
	})
	return ExecResult{SchemaChanged: true}, nil
}

func (ae *AlterTableExec) alterSetNotNull(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64, isTemp bool) (ExecResult, error) {
	colIdx := -1
	for i, c := range tbl.Columns {
		if strings.EqualFold(c.Name, ae.Stmt.AlterCol) {
			colIdx = i
			break
		}
	}
	if colIdx < 0 {
		return ExecResult{}, fmt.Errorf("no such column: %s", ae.Stmt.AlterCol)
	}
	col := &tbl.Columns[colIdx]
	validate := func(_ int64, values []format.Value) error {
		if colIdx >= len(values) || values[colIdx].Kind == format.ValueNull {
			return errs.New(errs.Constraint, "constraint failed")
		}
		return nil
	}
	var err error
	if tbl.WithoutRowID {
		err = ae.visitRowsWithoutRowID(ctx, tbl, func(v []format.Value) error { return validate(0, v) })
	} else {
		err = ae.visitRowsRowid(ctx, tbl, validate)
	}
	if err != nil {
		return ExecResult{}, err
	}

	if !isTemp {
		newValues := make([]format.Value, len(oldRow))
		copy(newValues, oldRow)
		if oldRow[4].Kind == format.ValueText {
			newSQL := setColumnNotNullInSQL(string(oldRow[4].Bytes), col.Name, ae.Stmt.Conflict)
			newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(newSQL)}
		}
		if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
			return ExecResult{}, err
		}
		tbl.SQL = string(newValues[4].Bytes)
	}
	col.NotNull = true
	col.NotNullConflict = strings.ToUpper(ae.Stmt.Conflict)
	return ExecResult{SchemaChanged: true}, nil
}

func (ae *AlterTableExec) alterDropNotNull(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64, isTemp bool) (ExecResult, error) {
	colIdx := -1
	for i, c := range tbl.Columns {
		if strings.EqualFold(c.Name, ae.Stmt.AlterCol) {
			colIdx = i
			break
		}
	}
	if colIdx < 0 {
		return ExecResult{}, fmt.Errorf("no such column: %s", ae.Stmt.AlterCol)
	}
	col := &tbl.Columns[colIdx]
	if !isTemp && oldRow[4].Kind == format.ValueText {
		if newSQL, changed := stripColumnNotNullFromSQL(string(oldRow[4].Bytes), col.Name); changed {
			newValues := make([]format.Value, len(oldRow))
			copy(newValues, oldRow)
			newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(newSQL)}
			if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
				return ExecResult{}, err
			}
			tbl.SQL = newSQL
		}
	}
	col.NotNull = tbl.WithoutRowID && col.PrimaryKey
	col.NotNullConflict = ""
	return ExecResult{SchemaChanged: true}, nil
}

func (ae *AlterTableExec) alterDropConstraint(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64, isTemp bool) (ExecResult, error) {
	name := ae.Stmt.ConstraintName
	// Locate the named constraint: table-level first, then column-level.
	foundTable := -1
	for i, constraint := range tbl.Constraints {
		if strings.EqualFold(constraint.Name, name) {
			foundTable = i
			break
		}
	}
	foundColumn := -1
	if foundTable < 0 {
		for i, column := range tbl.Columns {
			if column.Check != nil && strings.EqualFold(column.CheckName, name) {
				foundColumn = i
				break
			}
		}
	}
	if foundTable < 0 && foundColumn < 0 {
		return ExecResult{}, fmt.Errorf("exec: no such constraint: %s", name)
	}

	if !isTemp {
		newValues := make([]format.Value, len(oldRow))
		copy(newValues, oldRow)
		if oldRow[4].Kind == format.ValueText {
			var newSQL string
			if foundTable >= 0 {
				newSQL = stripConstraintFromSQL(string(oldRow[4].Bytes), name)
			} else {
				newSQL = stripColumnConstraintFromSQL(string(oldRow[4].Bytes), tbl.Columns[foundColumn].Name, name)
			}
			newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(newSQL)}
		}
		if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
			return ExecResult{}, err
		}
		tbl.SQL = string(newValues[4].Bytes)
	}
	if foundTable >= 0 {
		tbl.Constraints = append(tbl.Constraints[:foundTable], tbl.Constraints[foundTable+1:]...)
	} else {
		tbl.Columns[foundColumn].Check = nil
		tbl.Columns[foundColumn].CheckName = ""
	}
	return ExecResult{SchemaChanged: true}, nil
}

// visitRowsRowid iterates every row of a rowid table, calling fn per row.
func (ae *AlterTableExec) visitRowsRowid(ctx context.Context, tbl *analyzer.Table, fn func(int64, []format.Value) error) error {
	cur := btree.NewTableCursor(ae.Tx.AsReader(), pager.PageNo(tbl.RootPage))
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return err
	}
	defer cur.Close()
	for cur.Valid() {
		row, err := decodeTableRow(cur.Payload(), tbl, cur.RowID())
		if err != nil {
			return err
		}
		if err := fn(cur.RowID(), row.Values); err != nil {
			return err
		}
		if err := cur.Next(ctx); err != nil {
			return err
		}
	}
	return nil
}

// visitRowsWithoutRowID iterates every row of a WITHOUT ROWID table.
func (ae *AlterTableExec) visitRowsWithoutRowID(ctx context.Context, tbl *analyzer.Table, fn func([]format.Value) error) error {
	cur := btree.NewIndexCursor(ae.Tx.AsReader(), pager.PageNo(tbl.RootPage))
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return err
	}
	defer cur.Close()
	for cur.Valid() {
		values, err := decodeWithoutRowIDRecord(tbl, cur.Key())
		if err != nil {
			return err
		}
		if err := fn(values); err != nil {
			return err
		}
		if err := cur.Next(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (ae *AlterTableExec) finishRootSwap(ctx context.Context, oldRoot pager.PageNo) error {
	if err := freeTreePages(ctx, ae.Tx, oldRoot); err != nil {
		return err
	}
	return refreshLargestRootPage(ctx, ae.Tx, ae.SchemaRoot, ae.PageSize, ae.Reserved)
}
