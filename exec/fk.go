package exec

import (
	"context"
	"fmt"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	valuecmp "github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

// checkFKReferences verifies that foreign-key column values in the child row
// hasForeignKeyRefs returns true if the table has any FOREIGN KEY constraints.
func hasForeignKeyRefs(table *analyzer.Table) bool {
	for _, c := range table.Constraints {
		if c.Kind == analyzer.ConstraintForeignKey {
			return true
		}
	}
	return false
}

// indexIncludesRow reports whether values belong to index. A partial-index
// predicate follows WHERE semantics: only a true, non-NULL result is indexed.
// The predicate is persisted as AST and therefore rebound after catalog reload.
func indexIncludesRow(table *analyzer.Table, index *analyzer.Index, values []format.Value, evalContext *EvalContext) (bool, error) {
	if index.Where == nil {
		return true, nil
	}
	if evalContext == nil {
		evalContext = NewEvalContext(context.Background(), nil, nil)
	}
	if err := resolveConstraintColumns(index.Where, table); err != nil {
		return false, err
	}
	evaluator, err := Compile(index.Where)
	if err != nil {
		return false, err
	}
	value, err := evaluator(&Row{Values: values}, evalContext)
	if err != nil {
		return false, err
	}
	return value.Kind != format.ValueNull && isTruthy(value), nil
}

// FKOptions are connection-local foreign-key switches supplied by the driver.
// They are not schema properties and must never be persisted in sqlite_schema.
type FKOptions struct {
	Enabled        bool
	Deferred       bool // PRAGMA defer_foreign_keys for the current transaction
	ForceImmediate bool // internal: final validation at COMMIT
}

func fkIsDeferred(fk *analyzer.TableConstraint, options FKOptions) bool {
	return !options.ForceImmediate && (options.Deferred || (fk.Deferrable && fk.InitiallyDeferred))
}

func foreignKeyError() error {
	return errs.New(errs.ConstraintForeignKey, "FOREIGN KEY constraint failed")
}

// foreignKeyParentColumns resolves REFERENCES parent with no explicit column
// list to the parent's declared primary key, as SQLite specifies.
func foreignKeyParentColumns(parent *analyzer.Table, cols []string) []string {
	if len(cols) != 0 {
		return cols
	}
	for _, c := range parent.Columns {
		if c.PrimaryKey {
			return []string{c.Name}
		}
	}
	for _, c := range parent.Constraints {
		if c.Kind == analyzer.ConstraintPrimaryKey {
			if len(c.Cols) != 0 {
				return c.Cols
			}
			out := make([]string, 0, len(c.Keys))
			for _, key := range c.Keys {
				out = append(out, key.Column)
			}
			return out
		}
	}
	return nil
}

// foreignKeyParentKeyIsUnique reports whether cols name an exact parent
// PRIMARY KEY or UNIQUE key. SQLite rejects a foreign key mismatch at use time
// when the referenced columns are merely ordinary, non-unique columns.
func foreignKeyParentKeyIsUnique(parent *analyzer.Table, cols []string) bool {
	if len(cols) == 0 {
		return false
	}
	equal := func(indexes []int) bool {
		if len(indexes) != len(cols) {
			return false
		}
		for i, index := range indexes {
			if index < 0 || index >= len(parent.Columns) || !strings.EqualFold(parent.Columns[index].Name, cols[i]) {
				return false
			}
		}
		return true
	}
	usesDeclaredCollations := func(keys []ast.IndexKey) bool {
		for i, name := range cols {
			ordinal := colIndex(parent, name)
			if ordinal < 0 {
				return false
			}
			declared := strings.ToUpper(parent.Columns[ordinal].Collation)
			if declared == "" {
				declared = "BINARY"
			}
			actual := declared
			if i < len(keys) && keys[i].Collate != "" {
				actual = strings.ToUpper(keys[i].Collate)
			}
			if actual != declared {
				return false
			}
		}
		return true
	}
	for _, column := range parent.Columns {
		if len(cols) == 1 && strings.EqualFold(column.Name, cols[0]) && (column.PrimaryKey || column.Unique) {
			return true
		}
	}
	for _, constraint := range parent.Constraints {
		if constraint.Kind != analyzer.ConstraintPrimaryKey && constraint.Kind != analyzer.ConstraintUnique {
			continue
		}
		indexes := make([]int, 0, len(constraint.Keys)+len(constraint.Cols))
		for _, key := range constraint.Keys {
			indexes = append(indexes, colIndex(parent, key.Column))
		}
		if len(indexes) == 0 {
			for _, name := range constraint.Cols {
				indexes = append(indexes, colIndex(parent, name))
			}
		}
		if equal(indexes) && usesDeclaredCollations(constraint.Keys) {
			return true
		}
	}
	for _, index := range parent.Indexes {
		if index.Unique && index.Where == nil && equal(index.Columns) && usesDeclaredCollations(index.Keys) {
			return true
		}
	}
	return false
}

// reference existing rows in the parent table. Returns an error if a
// referenced row does not exist.
func checkFKReferences(ctx context.Context, tx *pager.Tx, cat Catalog, table *analyzer.Table, rowVals []format.Value, options FKOptions) error {
	for _, fk := range table.Constraints {
		if fk.Kind != analyzer.ConstraintForeignKey {
			continue
		}
		if !options.Enabled || fkIsDeferred(fk, options) {
			continue
		}
		// Build the key values from the child row.
		keyVals := make([]format.Value, len(fk.Cols))
		for i, colName := range fk.Cols {
			colIdx := colIndex(table, colName)
			if colIdx < 0 || colIdx >= len(rowVals) {
				return fmt.Errorf("exec: FK constraint references unknown column %q", colName)
			}
			keyVals[i] = rowVals[colIdx]
		}
		// MATCH SIMPLE (the only implemented match behavior) is satisfied when
		// any child key column is NULL. SQLite parses MATCH names but treats
		// unknown names as SIMPLE too.
		anyNull := false
		for _, v := range keyVals {
			anyNull = anyNull || v.Kind == format.ValueNull
		}
		if anyNull {
			continue
		}
		// Look up parent table.
		parent := cat.Lookup(fk.FTable)
		if parent == nil {
			return fmt.Errorf("exec: FK parent table %q not found", fk.FTable)
		}
		// Scan parent table for matching row.
		parentCols := foreignKeyParentColumns(parent, fk.FCols)
		if len(parentCols) != len(keyVals) {
			return fmt.Errorf("foreign key mismatch - %q referencing %q", table.Name, parent.Name)
		}
		if !foreignKeyParentKeyIsUnique(parent, parentCols) {
			return fmt.Errorf("foreign key mismatch - %q referencing %q", table.Name, parent.Name)
		}
		found, err := lookupParentRow(ctx, tx, parent, parentCols, keyVals)
		if err != nil {
			return err
		}
		if !found {
			return foreignKeyError()
		}
	}
	return nil
}

// ValidateForeignKeys checks every child row. The driver calls this before a
// transaction commit so deferred constraints (including cyclic inserts) have
// the same commit boundary as SQLite.
func ValidateForeignKeys(ctx context.Context, tx *pager.Tx, cat Catalog) error {
	for _, table := range cat.Tables() {
		if table.Virtual || table.RootPage == 0 || !hasForeignKeyRefs(table) {
			continue
		}
		if err := scanChildRows(ctx, tx, table, func(_ int64, vals []format.Value) error {
			return checkFKReferences(ctx, tx, cat, table, vals, FKOptions{Enabled: true, ForceImmediate: true})
		}); err != nil {
			return err
		}
	}
	return nil
}

// ForeignKeyViolation is one row returned by PRAGMA foreign_key_check.
// Parent is nil in the pragma output when the referenced table is absent.
type ForeignKeyViolation struct {
	Table  string
	RowID  int64
	Parent string
	FKID   int
}

// ForeignKeyViolations scans all declared child constraints without changing
// data or relying on the connection's foreign_keys switch. This mirrors
// SQLite's diagnostic pragma, which can inspect violations even when runtime
// enforcement was disabled during the writes that created them.
// tableHasForeignKey reports whether table declares at least one
// FOREIGN KEY constraint.
func tableHasForeignKey(table *analyzer.Table) bool {
	for _, c := range table.Constraints {
		if c.Kind == analyzer.ConstraintForeignKey {
			return true
		}
	}
	return false
}

func ForeignKeyViolations(ctx context.Context, tx *pager.Tx, cat Catalog, onlyTable string) ([]ForeignKeyViolation, error) {
	var violations []ForeignKeyViolation
	for _, table := range cat.Tables() {
		if onlyTable != "" && !strings.EqualFold(table.Name, onlyTable) {
			continue
		}
		if table.Virtual || table.RootPage == 0 || !tableHasForeignKey(table) {
			continue
		}
		// SQLite validates FK definitions before scanning rows: a mismatch
		// (missing/non-unique parent columns) is reported as an error even
		// when the child table is empty. Constraints whose parent table is
		// missing are invisible to foreign_key_check.
		for _, fk := range table.Constraints {
			if fk.Kind != analyzer.ConstraintForeignKey {
				continue
			}
			parent := cat.Lookup(fk.FTable)
			if parent == nil {
				continue
			}
			cols := foreignKeyParentColumns(parent, fk.FCols)
			if len(cols) != len(fk.Cols) || !foreignKeyParentKeyIsUnique(parent, cols) {
				return nil, fmt.Errorf("foreign key mismatch - %q referencing %q", table.Name, parent.Name)
			}
		}

		if err := scanChildRows(ctx, tx, table, func(rowID int64, vals []format.Value) error {
			fkID := 0
			for _, fk := range table.Constraints {
				if fk.Kind != analyzer.ConstraintForeignKey {
					continue
				}
				curFKID := fkID
				fkID++
				key := make([]format.Value, len(fk.Cols))
				isNull := false
				for i, name := range fk.Cols {
					idx := colIndex(table, name)
					if idx < 0 || idx >= len(vals) {
						isNull = true
						break
					}
					key[i] = vals[idx]
					isNull = isNull || key[i].Kind == format.ValueNull
				}
				if isNull { // MATCH SIMPLE
					continue
				}
				parent := cat.Lookup(fk.FTable)
				if parent == nil {
					// SQLite: a constraint whose parent table is missing is
					// invisible to foreign_key_check (no error, no rows).
					continue
				}
				cols := foreignKeyParentColumns(parent, fk.FCols)
				found, err := lookupParentRow(ctx, tx, parent, cols, key)
				if err != nil {
					return err
				}
				if !found {
					violations = append(violations, ForeignKeyViolation{Table: table.Name, RowID: rowID, Parent: fk.FTable, FKID: curFKID})
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return violations, nil
}

// withoutRowIDFKIndex returns the index whose key columns exactly match
// fkCols on a WITHOUT ROWID parent: the PRIMARY KEY main b-tree first,
// then any unique secondary index. The caller has already verified the
// columns name a unique key.
func withoutRowIDFKIndex(parent *analyzer.Table, fkCols []string) (*analyzer.Index, bool) {
	if ordinals, err := withoutRowIDPrimaryKeyOrdinals(parent); err == nil && len(ordinals) == len(fkCols) {
		names := make([]string, len(ordinals))
		for i, ord := range ordinals {
			if ord >= 0 && ord < len(parent.Columns) {
				names[i] = parent.Columns[ord].Name
			}
		}
		if equalFoldCols(names, fkCols) {
			return &analyzer.Index{RootPage: parent.RootPage, Unique: true, PrimaryKey: true}, true
		}
	}
	for _, idx := range parent.Indexes {
		if !idx.Unique {
			continue
		}
		names := make([]string, len(idx.Columns))
		ok := true
		for j, ord := range idx.Columns {
			if ord < 0 || ord >= len(parent.Columns) {
				ok = false
				break
			}
			names[j] = parent.Columns[ord].Name
		}
		if ok && equalFoldCols(names, fkCols) {
			return idx, true
		}
	}
	return nil, false
}

func equalFoldCols(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

// lookupParentRow scans the parent table for a row matching the given key
// columns and values. For single-integer FK references (the common case of
// `REFERENCES parent(id)` where id is an integer PK), uses direct rowID
// seek. Otherwise falls back to a full scan. WITHOUT ROWID parents are
// index b-trees and are answered by a direct prefix seek on the PK or a
// unique secondary index matching the FK columns.
func lookupParentRow(ctx context.Context, tx *pager.Tx, parent *analyzer.Table, parentCols []string, keyVals []format.Value) (bool, error) {
	if parent.WithoutRowID {
		idx, ok := withoutRowIDFKIndex(parent, parentCols)
		if !ok {
			return false, nil
		}
		cur := btree.NewIndexCursor(tx.AsReader(), pager.PageNo(idx.RootPage))
		defer cur.Close()
		if idx.PrimaryKey {
			cur.KeySpecs = withoutRowIDKeySpecs(parent)
		} else {
			cur.KeySpecs = indexKeySpecs(parent, idx)
		}
		probe := make([]format.Value, len(keyVals))
		for i, v := range keyVals {
			if i < len(parentCols) {
				if colIdx := colIndex(parent, parentCols[i]); colIdx >= 0 {
					v = valuecmp.ApplyAffinity(v, valuecmp.Affinity(parent.Columns[colIdx].Affinity))
				}
			}
			probe[i] = v
		}
		if err := cur.SeekGE(ctx, probe); err != nil {
			return false, err
		}
		if !cur.Valid() {
			return false, nil
		}
		return btree.CompareRecordPrefix(cur.Key(), probe, cur.KeySpecs) == 0, nil
	}
	cur := btree.NewTableCursor(tx.AsReader(), pager.PageNo(parent.RootPage))
	defer cur.Close()

	// Fast path: single-column FK with an integer key value. Try direct
	// rowID seek first — if the parent uses integer PK, this is O(log n).
	// If the parent doesn't use rowID-based PK, SeekRowID returns false
	// and we fall back to the full scan below.
	if len(parentCols) == 1 && len(keyVals) == 1 && keyVals[0].Kind == format.ValueInt {
		if err := cur.SeekRowID(ctx, keyVals[0].Int); err != nil {
			return false, err
		}
		if cur.Valid() {
			// Verify the row matches the FK column value (belt-and-suspenders
			// in case the parent doesn't actually use integer PK).
			row, err := decodeTableRow(cur.Payload(), parent, cur.RowID())
			if err == nil {
				colIdx := colIndex(parent, parentCols[0])
				if colIdx >= 0 && colIdx < len(row.Values) &&
					fkValueEqual(parent.Columns[colIdx], row.Values[colIdx], keyVals[0]) {
					return true, nil
				}
			}
		}
		// RowID seek didn't find a matching row — fall through to full scan.
	}

	// Full scan for composite FK or non-integer keys.
	if err := cur.First(ctx); err != nil {
		return false, err
	}
	for cur.Valid() {
		row, err := decodeTableRow(cur.Payload(), parent, cur.RowID())
		if err != nil {
			return false, err
		}
		match := true
		for i, pcol := range parentCols {
			colIdx := colIndex(parent, pcol)
			if colIdx < 0 || colIdx >= len(row.Values) {
				match = false
				break
			}
			if i < len(keyVals) && !fkValueEqual(parent.Columns[colIdx], row.Values[colIdx], keyVals[i]) {
				match = false
				break
			}
		}
		if match {
			return true, nil
		}
		if err := cur.Next(ctx); err != nil {
			return false, err
		}
	}
	return false, nil
}

// onParentDelete handles FK actions when a parent row is deleted.
// For each child table referencing this parent table:
//   - CASCADE: recursively delete child rows
//   - SET NULL: set FK columns to NULL
//   - RESTRICT/NO ACTION: return error if child rows exist
func onParentDelete(ctx context.Context, tx *pager.Tx, cat Catalog, table *analyzer.Table, rowVals []format.Value, pageSize, reserved uint32, options FKOptions) error {
	for _, otherTable := range cat.Tables() {
		for _, fk := range otherTable.Constraints {
			if fk.Kind != analyzer.ConstraintForeignKey {
				continue
			}
			if !strings.EqualFold(fk.FTable, table.Name) {
				continue
			}
			// Build parent key values from the deleted row.
			parentCols := foreignKeyParentColumns(table, fk.FCols)
			if len(parentCols) != len(fk.Cols) {
				return fmt.Errorf("foreign key mismatch - %q referencing %q", otherTable.Name, table.Name)
			}
			parentKeyVals := make([]format.Value, len(parentCols))
			anyNull := false
			for i, pcol := range parentCols {
				colIdx := colIndex(table, pcol)
				if colIdx < 0 || colIdx >= len(rowVals) {
					return fmt.Errorf("exec: FK references unknown parent column %q", pcol)
				}
				parentKeyVals[i] = rowVals[colIdx]
				if rowVals[colIdx].Kind == format.ValueNull {
					anyNull = true
				}
			}
			if anyNull {
				continue
			}
			// Find matching child rows.
			switch fk.OnDelete {
			case ast.FKCascade:
				if err := cascadeDeleteFromChild(ctx, tx, otherTable, fk.Cols, parentKeyVals, table, parentCols, cat, pageSize, reserved, options); err != nil {
					return err
				}
			case ast.FKSetNull:
				if err := setNullInChild(ctx, tx, otherTable, fk.Cols, parentKeyVals, table, parentCols, cat, pageSize, reserved, options); err != nil {
					return err
				}
			case ast.FKSetDefault:
				if err := setDefaultInChild(ctx, tx, otherTable, fk.Cols, parentKeyVals, table, parentCols, cat, pageSize, reserved, options); err != nil {
					return err
				}
			case ast.FKRestrict:
				if err := checkNoChildRows(ctx, tx, otherTable, fk.Cols, parentKeyVals, table, parentCols); err != nil {
					return fmt.Errorf("exec: FOREIGN KEY constraint failed on DELETE: %w", err)
				}
			case ast.FKNoAction:
				// NO ACTION observes the constraint timing. RESTRICT is always
				// immediate, even when the constraint or pragma is deferred.
				if !fkIsDeferred(fk, options) {
					if err := checkNoChildRows(ctx, tx, otherTable, fk.Cols, parentKeyVals, table, parentCols); err != nil {
						return fmt.Errorf("exec: FOREIGN KEY constraint failed on DELETE: %w", err)
					}
				}
			}
		}
	}
	return nil
}

// onParentUpdate applies ON UPDATE actions after the parent replacement has
// been written. The new parent key is therefore already visible to cascaded
// child rows in the same transaction.
func onParentUpdate(ctx context.Context, tx *pager.Tx, cat Catalog, table *analyzer.Table, oldVals, newVals []format.Value, pageSize, reserved uint32, options FKOptions) error {
	for _, child := range cat.Tables() {
		for _, fk := range child.Constraints {
			if fk.Kind != analyzer.ConstraintForeignKey || !strings.EqualFold(fk.FTable, table.Name) {
				continue
			}
			parentCols := foreignKeyParentColumns(table, fk.FCols)
			oldKey, newKey := make([]format.Value, len(parentCols)), make([]format.Value, len(parentCols))
			changed := false
			for i, name := range parentCols {
				ordinal := colIndex(table, name)
				if ordinal < 0 || ordinal >= len(oldVals) || ordinal >= len(newVals) {
					return fmt.Errorf("foreign key mismatch - %q referencing %q", child.Name, table.Name)
				}
				oldKey[i], newKey[i] = oldVals[ordinal], newVals[ordinal]
				changed = changed || !valueEqual(oldKey[i], newKey[i])
			}
			if !changed {
				continue
			}
			switch fk.OnUpdate {
			case ast.FKCascade:
				if err := rewriteChildForeignKeys(ctx, tx, child, fk.Cols, oldKey, newKey, table, parentCols, cat, pageSize, reserved, options); err != nil {
					return err
				}
			case ast.FKSetNull:
				if err := setNullInChild(ctx, tx, child, fk.Cols, oldKey, table, parentCols, cat, pageSize, reserved, options); err != nil {
					return err
				}
			case ast.FKSetDefault:
				if err := setDefaultInChild(ctx, tx, child, fk.Cols, oldKey, table, parentCols, cat, pageSize, reserved, options); err != nil {
					return err
				}
			case ast.FKRestrict:
				if err := checkNoChildRows(ctx, tx, child, fk.Cols, oldKey, table, parentCols); err != nil {
					return fmt.Errorf("exec: FOREIGN KEY constraint failed on UPDATE: %w", err)
				}
			case ast.FKNoAction:
				if !fkIsDeferred(fk, options) {
					if err := checkNoChildRows(ctx, tx, child, fk.Cols, oldKey, table, parentCols); err != nil {
						return fmt.Errorf("exec: FOREIGN KEY constraint failed on UPDATE: %w", err)
					}
				}
			}
		}
	}
	return nil
}

func uniqueColsForIndex(index *analyzer.Index) int {
	if !index.Unique {
		return 0
	}
	if len(index.Keys) > len(index.Columns) {
		return len(index.Keys)
	}
	return len(index.Columns)
}

func prepareChildFKUpdate(ctx context.Context, tx *pager.Tx, child *analyzer.Table, oldRowID int64, oldVals, newVals []format.Value) (int64, error) {
	if err := computeGeneratedColumns(child, newVals, nil); err != nil {
		return 0, err
	}
	if err := validateStrictTable(child, newVals); err != nil {
		return 0, err
	}
	if child.WithoutRowID {
		pkOrdinals, err := withoutRowIDPrimaryKeyOrdinals(child)
		if err != nil {
			return 0, err
		}
		if err := rejectWithoutRowIDNullPrimaryKey(child, newVals); err != nil {
			return 0, err
		}
		oldPK := make([]format.Value, len(pkOrdinals))
		for i, ordinal := range pkOrdinals {
			if ordinal >= 0 && ordinal < len(oldVals) {
				oldPK[i] = oldVals[ordinal]
			}
		}
		if constraint := validateRowConstraintsEx(ctx, tx, child, newVals, "", 0, oldPK, nil); constraint.Err != nil {
			return 0, constraint.Err
		}
		return 0, nil
	}
	newRowID := oldRowID
	if alias := analyzer.RowIDAlias(child); alias >= 0 {
		if newVals[alias].Kind != format.ValueInt {
			return 0, errs.New(errs.Mismatch, "datatype mismatch")
		}
		newRowID = newVals[alias].Int
		if rc := rowIDConflict(ctx, tx, child, newRowID, &oldRowID, ""); rc.Err != nil {
			return 0, rc.Err
		}
	}
	if constraint := validateRowConstraintsWithRowID(ctx, tx, child, newVals, "", oldRowID, nil, newRowID, nil); constraint.Err != nil {
		return 0, constraint.Err
	}
	return newRowID, nil
}

func rewriteChildForeignKeys(ctx context.Context, tx *pager.Tx, child *analyzer.Table, fkCols []string, oldKey, newKey []format.Value, parent *analyzer.Table, parentCols []string, cat Catalog, pageSize, reserved uint32, options FKOptions) error {
	type update struct {
		rowID            int64
		oldVals, newVals []format.Value
	}
	var updates []update
	if err := scanChildRows(ctx, tx, child, func(rowID int64, vals []format.Value) error {
		if fkColumnsMatch(child, fkCols, vals, oldKey, parent, parentCols) {
			oldVals := append([]format.Value(nil), vals...)
			for i, name := range fkCols {
				if ordinal := colIndex(child, name); ordinal >= 0 && i < len(newKey) {
					vals[ordinal] = applyAffinity(newKey[i], child.Columns[ordinal].Affinity)
				}
			}
			updates = append(updates, update{rowID, oldVals, append([]format.Value(nil), vals...)})
		}
		return nil
	}); err != nil {
		return err
	}
	for _, update := range updates {
		newRowID, err := prepareChildFKUpdate(ctx, tx, child, update.rowID, update.oldVals, update.newVals)
		if err != nil {
			return err
		}
		for _, index := range child.Indexes {
			includes, err := indexIncludesRow(child, index, update.oldVals, nil)
			if err != nil {
				return err
			}
			if !includes {
				continue
			}
			keyRec, err := buildIndexKeyRecord(child, index, update.oldVals, update.rowID, nil)
			if err != nil {
				return err
			}
			if err := (&btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: indexKeySpecs(child, index)}).Delete(ctx, keyRec); err != nil {
				return err
			}
		}
		if err := replaceChildRow(ctx, tx, child, update.rowID, newRowID, update.oldVals, update.newVals, pageSize, reserved); err != nil {
			return err
		}
		for _, index := range child.Indexes {
			includes, err := indexIncludesRow(child, index, update.newVals, nil)
			if err != nil {
				return err
			}
			if !includes {
				continue
			}
			keyRec, err := buildIndexKeyRecord(child, index, update.newVals, newRowID, nil)
			if err != nil {
				return err
			}
			if err := (&btree.IndexInserter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, Unique: index.Unique, UniqueCols: uniqueColsForIndex(index), KeySpecs: indexKeySpecs(child, index)}).Insert(ctx, keyRec); err != nil {
				return err
			}
		}
		if err := onParentUpdate(ctx, tx, cat, child, update.oldVals, update.newVals, pageSize, reserved, options); err != nil {
			return err
		}
	}
	return nil
}

// cascadeDeleteFromChild deletes all rows in childTable whose FK columns
// match the given parent key values. First collects matching rowIDs, then
// deletes them (to avoid cursor invalidation during scan).
func cascadeDeleteFromChild(ctx context.Context, tx *pager.Tx, child *analyzer.Table, fkCols []string, parentKeyVals []format.Value, parent *analyzer.Table, parentCols []string, cat Catalog, pageSize, reserved uint32, options FKOptions) error {
	// Collect matching rowIDs and their values.
	type match struct {
		rowID int64
		vals  []format.Value
	}
	var matches []match

	if err := scanChildRows(ctx, tx, child, func(rowID int64, vals []format.Value) error {
		if fkColumnsMatch(child, fkCols, vals, parentKeyVals, parent, parentCols) {
			copied := make([]format.Value, len(vals))
			copy(copied, vals)
			matches = append(matches, match{rowID: rowID, vals: copied})
		}
		return nil
	}); err != nil {
		return err
	}

	// Delete all matches (in reverse order to keep page positions stable).
	for i := len(matches) - 1; i >= 0; i-- {
		m := matches[i]
		// Recursively handle FK actions on this child row.
		if err := onParentDelete(ctx, tx, cat, child, m.vals, pageSize, reserved, options); err != nil {
			return err
		}
		for _, index := range child.Indexes {
			includes, err := indexIncludesRow(child, index, m.vals, nil)
			if err != nil {
				return err
			}
			if !includes {
				continue
			}
			keyRec, err := buildIndexKeyRecord(child, index, m.vals, m.rowID, nil)
			if err != nil {
				return err
			}
			if err := (&btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: indexKeySpecs(child, index)}).Delete(ctx, keyRec); err != nil {
				return err
			}
		}
		if err := deleteChildRow(ctx, tx, child, m.rowID, m.vals, pageSize, reserved); err != nil {
			return err
		}
	}
	return nil
}

// setNullInChild sets FK columns to NULL in child rows matching the parent key.
// Uses delete + re-insert (no in-place cell update).
func setNullInChild(ctx context.Context, tx *pager.Tx, child *analyzer.Table, fkCols []string, parentKeyVals []format.Value, parent *analyzer.Table, parentCols []string, cat Catalog, pageSize, reserved uint32, options FKOptions) error {
	// Collect matching rowIDs and updated payloads.
	type update struct {
		rowID   int64
		oldVals []format.Value
		newVals []format.Value
	}
	var updates []update

	if err := scanChildRows(ctx, tx, child, func(rowID int64, vals []format.Value) error {
		if fkColumnsMatch(child, fkCols, vals, parentKeyVals, parent, parentCols) {
			oldVals := append([]format.Value(nil), vals...)
			// Set FK column values to NULL.
			for _, colName := range fkCols {
				colIdx := colIndex(child, colName)
				if colIdx >= 0 && colIdx < len(vals) {
					vals[colIdx] = format.Value{Kind: format.ValueNull}
				}
			}
			updates = append(updates, update{rowID: rowID, oldVals: oldVals, newVals: append([]format.Value(nil), vals...)})
		}
		return nil
	}); err != nil {
		return err
	}

	// Apply updates: delete old row, insert with same rowID and new payload.
	for _, u := range updates {
		newRowID, err := prepareChildFKUpdate(ctx, tx, child, u.rowID, u.oldVals, u.newVals)
		if err != nil {
			return err
		}
		for _, index := range child.Indexes {
			includes, err := indexIncludesRow(child, index, u.oldVals, nil)
			if err != nil {
				return err
			}
			if !includes {
				continue
			}
			keyRec, err := buildIndexKeyRecord(child, index, u.oldVals, u.rowID, nil)
			if err != nil {
				return err
			}
			deleter := &btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: indexKeySpecs(child, index)}
			if err := deleter.Delete(ctx, keyRec); err != nil {
				return err
			}
		}
		if err := replaceChildRow(ctx, tx, child, u.rowID, newRowID, u.oldVals, u.newVals, pageSize, reserved); err != nil {
			return err
		}
		for _, index := range child.Indexes {
			includes, err := indexIncludesRow(child, index, u.newVals, nil)
			if err != nil {
				return err
			}
			if !includes {
				continue
			}
			keyRec, err := buildIndexKeyRecord(child, index, u.newVals, newRowID, nil)
			if err != nil {
				return err
			}
			inserter := &btree.IndexInserter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, Unique: index.Unique, UniqueCols: uniqueColsForIndex(index), KeySpecs: indexKeySpecs(child, index)}
			if err := inserter.Insert(ctx, keyRec); err != nil {
				return err
			}
		}
		if err := onParentUpdate(ctx, tx, cat, child, u.oldVals, u.newVals, pageSize, reserved, options); err != nil {
			return err
		}
	}
	return nil
}

// setDefaultInChild applies ON DELETE SET DEFAULT using the child columns'
// declared default expressions, retaining rowids and maintaining all indexes.
func setDefaultInChild(ctx context.Context, tx *pager.Tx, child *analyzer.Table, fkCols []string, parentKeyVals []format.Value, parent *analyzer.Table, parentCols []string, cat Catalog, pageSize, reserved uint32, options FKOptions) error {
	type update struct {
		rowID            int64
		oldVals, newVals []format.Value
	}
	var updates []update
	if err := scanChildRows(ctx, tx, child, func(rowID int64, vals []format.Value) error {
		if fkColumnsMatch(child, fkCols, vals, parentKeyVals, parent, parentCols) {
			oldVals := append([]format.Value(nil), vals...)
			for _, name := range fkCols {
				ordinal := colIndex(child, name)
				if child.Columns[ordinal].Default == nil {
					vals[ordinal] = format.Value{Kind: format.ValueNull}
					continue
				}
				eval, err := Compile(child.Columns[ordinal].Default)
				if err != nil {
					return err
				}
				value, err := eval(nil, NewEvalContext(ctx, nil, nil))
				if err != nil {
					return err
				}
				vals[ordinal] = applyAffinity(value, child.Columns[ordinal].Affinity)
			}
			updates = append(updates, update{rowID, oldVals, append([]format.Value(nil), vals...)})
		}
		return nil
	}); err != nil {
		return err
	}
	for _, update := range updates {
		newRowID, err := prepareChildFKUpdate(ctx, tx, child, update.rowID, update.oldVals, update.newVals)
		if err != nil {
			return err
		}
		if err := checkFKReferences(ctx, tx, cat, child, update.newVals, FKOptions{Enabled: options.Enabled, ForceImmediate: true}); err != nil {
			return err
		}
		for _, index := range child.Indexes {
			includes, err := indexIncludesRow(child, index, update.oldVals, nil)
			if err != nil {
				return err
			}
			if !includes {
				continue
			}
			keyRec, err := buildIndexKeyRecord(child, index, update.oldVals, update.rowID, nil)
			if err != nil {
				return err
			}
			if err := (&btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: indexKeySpecs(child, index)}).Delete(ctx, keyRec); err != nil {
				return err
			}
		}
		if err := replaceChildRow(ctx, tx, child, update.rowID, newRowID, update.oldVals, update.newVals, pageSize, reserved); err != nil {
			return err
		}
		for _, index := range child.Indexes {
			includes, err := indexIncludesRow(child, index, update.newVals, nil)
			if err != nil {
				return err
			}
			if !includes {
				continue
			}
			keyRec, err := buildIndexKeyRecord(child, index, update.newVals, newRowID, nil)
			if err != nil {
				return err
			}
			if err := (&btree.IndexInserter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, Unique: index.Unique, UniqueCols: uniqueColsForIndex(index), KeySpecs: indexKeySpecs(child, index)}).Insert(ctx, keyRec); err != nil {
				return err
			}
		}
		if err := onParentUpdate(ctx, tx, cat, child, update.oldVals, update.newVals, pageSize, reserved, options); err != nil {
			return err
		}
	}
	return nil
}

// checkNoChildRows returns an error if any child rows reference the parent key.
func checkNoChildRows(ctx context.Context, tx *pager.Tx, child *analyzer.Table, fkCols []string, parentKeyVals []format.Value, parent *analyzer.Table, parentCols []string) error {
	return scanChildRows(ctx, tx, child, func(_ int64, vals []format.Value) error {
		if fkColumnsMatch(child, fkCols, vals, parentKeyVals, parent, parentCols) {
			return fmt.Errorf("child rows exist in %q referencing this row", child.Name)
		}
		return nil
	})
}

// scanChildRows visits every row of childTable. rowid tables are scanned
// with a TableCursor; WITHOUT ROWID child tables use an IndexCursor over
// the PRIMARY KEY b-tree. rowID is 0 for WITHOUT ROWID tables.
func scanChildRows(ctx context.Context, tx *pager.Tx, child *analyzer.Table, visit func(rowID int64, vals []format.Value) error) error {
	if child.WithoutRowID {
		cur := btree.NewIndexCursor(tx.AsReader(), pager.PageNo(child.RootPage))
		defer cur.Close()
		cur.KeySpecs = withoutRowIDKeySpecs(child)
		if err := cur.First(ctx); err != nil {
			return err
		}
		for cur.Valid() {
			vals, err := decodeWithoutRowIDRecord(child, cur.Key())
			if err != nil {
				return err
			}
			if err := visit(0, vals); err != nil {
				return err
			}
			if err := cur.Next(ctx); err != nil {
				return err
			}
		}
		return nil
	}
	cur := btree.NewTableCursor(tx.AsReader(), pager.PageNo(child.RootPage))
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return err
	}
	for cur.Valid() {
		row, err := decodeTableRow(cur.Payload(), child, cur.RowID())
		if err != nil {
			return err
		}
		if err := visit(cur.RowID(), row.Values); err != nil {
			return err
		}
		if err := cur.Next(ctx); err != nil {
			return err
		}
	}
	return nil
}

// replaceChildRow deletes the old row and re-inserts the updated values,
// preserving the rowid (rowid tables) or PRIMARY KEY (WITHOUT ROWID) unless
// an INTEGER PRIMARY KEY alias update changed newRowID.
func replaceChildRow(ctx context.Context, tx *pager.Tx, child *analyzer.Table, oldRowID, newRowID int64, oldVals, newVals []format.Value, pageSize, reserved uint32) error {
	if child.WithoutRowID {
		oldPayload, err := encodeWithoutRowIDRecord(child, oldVals)
		if err != nil {
			return err
		}
		newPayload, err := encodeWithoutRowIDRecord(child, newVals)
		if err != nil {
			return err
		}
		if err := (&btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(child.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: withoutRowIDKeySpecs(child)}).Delete(ctx, oldPayload); err != nil {
			return err
		}
		pk, err := withoutRowIDPrimaryKeyOrdinals(child)
		if err != nil {
			return err
		}
		return (&btree.IndexInserter{Tx: tx, RootPage: pager.PageNo(child.RootPage), PageSize: pageSize, Reserved: reserved, Unique: true, UniqueCols: len(pk), KeySpecs: withoutRowIDKeySpecs(child)}).Insert(ctx, newPayload)
	}
	if err := (&btree.Deleter{Tx: tx, RootPage: pager.PageNo(child.RootPage), PageSize: pageSize, Reserved: reserved}).Delete(ctx, oldRowID); err != nil {
		return err
	}
	return (&btree.SplittingInserter{Tx: tx, RootPage: pager.PageNo(child.RootPage), PageSize: pageSize, Reserved: reserved}).Insert(ctx, newRowID, encodeTableRecord(child, newVals))
}

// deleteChildRow removes one child row, using the PK record for WITHOUT
// ROWID tables.
func deleteChildRow(ctx context.Context, tx *pager.Tx, child *analyzer.Table, rowID int64, vals []format.Value, pageSize, reserved uint32) error {
	if child.WithoutRowID {
		payload, err := encodeWithoutRowIDRecord(child, vals)
		if err != nil {
			return err
		}
		return (&btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(child.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: withoutRowIDKeySpecs(child)}).Delete(ctx, payload)
	}
	return (&btree.Deleter{Tx: tx, RootPage: pager.PageNo(child.RootPage), PageSize: pageSize, Reserved: reserved}).Delete(ctx, rowID)
}

// fkColumnsMatch checks whether the FK column values in the child row match
// the expected parent key values.
func fkColumnsMatch(child *analyzer.Table, fkCols []string, childVals, parentKeyVals []format.Value, parent *analyzer.Table, parentCols []string) bool {
	for i, colName := range fkCols {
		colIdx := colIndex(child, colName)
		if colIdx < 0 || colIdx >= len(childVals) {
			return false
		}
		if i >= len(parentKeyVals) {
			return false
		}
		if parent != nil && i < len(parentCols) {
			if parentIdx := colIndex(parent, parentCols[i]); parentIdx >= 0 {
				if !fkValueEqual(parent.Columns[parentIdx], parentKeyVals[i], childVals[colIdx]) {
					return false
				}
				continue
			}
		}
		if !valueEqual(childVals[colIdx], parentKeyVals[i]) {
			return false
		}
	}
	return true
}

// colIndex returns the 0-based index of a named column in the table, or -1.
func colIndex(table *analyzer.Table, name string) int {
	for i, c := range table.Columns {
		if strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

// valueEqual compares values using SQLite's default BINARY collation.
func valueEqual(a, b format.Value) bool {
	return valuecmp.Compare(a, b) == 0
}

// fkValueEqual uses the parent key's affinity and collation, as SQLite does
// for foreign-key comparison (child affinity/collation do not participate).
func fkValueEqual(parent analyzer.Column, parentValue, childValue format.Value) bool {
	childValue = valuecmp.ApplyAffinity(childValue, valuecmp.Affinity(parent.Affinity))
	collation := valuecmp.Binary
	switch strings.ToUpper(parent.Collation) {
	case "NOCASE":
		collation = valuecmp.NoCase
	case "RTRIM":
		collation = valuecmp.RTrim
	}
	return valuecmp.CompareCollated(parentValue, childValue, collation) == 0
}
