// Package exec — DML / DDL operators.
//
// These operators differ from read-only iterators in that they execute
// once at Open() time, returning ExecResult directly rather than streaming
// rows. They are wired into the database/sql driver via Stmt.ExecContext.
package exec

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	valuecmp "github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/vtab"
)

// ExecResult carries the outcome of a DML / DDL statement.
type ExecResult struct {
	RowsAffected      int64
	LastInsertID      int64
	LastInsertIDValid bool
	// IndirectChanges counts trigger/FK side effects. SQLite excludes these
	// from changes() but includes them in total_changes().
	IndirectChanges int64
	// InsertedRowIDs contains the physical rowids successfully inserted by
	// this statement, in statement order. It lets RETURNING avoid inferring
	// rows from a contiguous rowid range.
	InsertedRowIDs []int64

	// SchemaChanged is set when a DDL statement modified sqlite_schema; the
	// driver layer reloads the catalog after a Tx that has SchemaChanged.
	SchemaChanged bool
}

// ---- Foreign Key Enforcement ----------------------------------------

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

		cur := btree.NewTableCursor(tx.AsReader(), pager.PageNo(table.RootPage))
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
			// options disabled here would skip checks; invoke the shared function
			// with immediate enforcement for a full final validation.
			if err := checkFKReferences(ctx, tx, cat, table, row.Values, FKOptions{Enabled: true, ForceImmediate: true}); err != nil {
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
		if !tableHasForeignKey(table) {
			// A table with no FK constraints can never produce a
			// violation. Skipping also avoids walking WITHOUT ROWID
			// tables, whose b-trees are index pages (and, like SQLite,
			// foreign_key_check only inspects FK-referencing tables).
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

		cur := btree.NewTableCursor(tx.AsReader(), pager.PageNo(table.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return nil, err
		}
		for cur.Valid() {
			row, err := decodeTableRow(cur.Payload(), table, cur.RowID())
			if err != nil {
				cur.Close()
				return nil, err
			}
			fkID := 0
			for _, fk := range table.Constraints {
				if fk.Kind != analyzer.ConstraintForeignKey {
					continue
				}
				key := make([]format.Value, len(fk.Cols))
				isNull := false
				for i, name := range fk.Cols {
					idx := colIndex(table, name)
					if idx < 0 || idx >= len(row.Values) {
						isNull = true
						break
					}
					key[i] = row.Values[idx]
					isNull = isNull || key[i].Kind == format.ValueNull
				}
				if isNull { // MATCH SIMPLE
					continue
				}
				parent := cat.Lookup(fk.FTable)
				if parent == nil {
					// SQLite: a constraint whose parent table is missing is
					// invisible to foreign_key_check (no error, no rows).
					fkID++
					continue
				}
				cols := foreignKeyParentColumns(parent, fk.FCols)
				found := false
				found, err = lookupParentRow(ctx, tx, parent, cols, key)
				if err != nil {
					cur.Close()
					return nil, err
				}
				if !found {
					violations = append(violations, ForeignKeyViolation{Table: table.Name, RowID: cur.RowID(), Parent: fk.FTable, FKID: fkID})
				}
				fkID++
			}

			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return nil, err
			}
		}
		cur.Close()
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
			return &analyzer.Index{RootPage: parent.RootPage, Unique: true}, true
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
		cur.KeySpecs = indexKeySpecs(parent, idx)
		if err := cur.SeekGE(ctx, keyVals); err != nil {
			return false, err
		}
		if !cur.Valid() {
			return false, nil
		}
		return btree.CompareRecordPrefix(cur.Key(), keyVals, cur.KeySpecs) == 0, nil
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
			allNull := true
			for i, pcol := range parentCols {
				colIdx := colIndex(table, pcol)
				if colIdx < 0 || colIdx >= len(rowVals) {
					return fmt.Errorf("exec: FK references unknown parent column %q", pcol)
				}
				parentKeyVals[i] = rowVals[colIdx]
				if rowVals[colIdx].Kind != format.ValueNull {
					allNull = false
				}
			}
			if allNull {
				continue
			}
			// Find matching child rows.
			switch fk.OnDelete {
			case ast.FKCascade:
				if err := cascadeDeleteFromChild(ctx, tx, otherTable, fk.Cols, parentKeyVals, table, parentCols, cat, pageSize, reserved, options); err != nil {
					return err
				}
			case ast.FKSetNull:
				if err := setNullInChild(ctx, tx, otherTable, fk.Cols, parentKeyVals, table, parentCols, pageSize, reserved); err != nil {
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
				if err := setNullInChild(ctx, tx, child, fk.Cols, oldKey, table, parentCols, pageSize, reserved); err != nil {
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
		for _, index := range child.Indexes {
			includes, err := indexIncludesRow(child, index, update.oldVals, nil)
			if err != nil {
				return err
			}
			if !includes {
				continue
			}
			if err := (&btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: indexKeySpecs(child, index)}).Delete(ctx, buildIndexKeyRecord(child, index, update.oldVals, update.rowID)); err != nil {
				return err
			}
		}
		if err := replaceChildRow(ctx, tx, child, update.rowID, update.oldVals, update.newVals, pageSize, reserved); err != nil {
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
			if err := (&btree.IndexInserter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, Unique: index.Unique, KeySpecs: indexKeySpecs(child, index)}).Insert(ctx, buildIndexKeyRecord(child, index, update.newVals, update.rowID)); err != nil {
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
			if err := (&btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: indexKeySpecs(child, index)}).Delete(ctx, buildIndexKeyRecord(child, index, m.vals, m.rowID)); err != nil {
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
func setNullInChild(ctx context.Context, tx *pager.Tx, child *analyzer.Table, fkCols []string, parentKeyVals []format.Value, parent *analyzer.Table, parentCols []string, pageSize, reserved uint32) error {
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
			if constraint := validateRowConstraints(ctx, tx, child, vals, "", rowID, nil); constraint.Err != nil {
				return constraint.Err
			}
			updates = append(updates, update{rowID: rowID, oldVals: oldVals, newVals: append([]format.Value(nil), vals...)})
		}
		return nil
	}); err != nil {
		return err
	}

	// Apply updates: delete old row, insert with same rowID and new payload.
	for _, u := range updates {
		for _, index := range child.Indexes {
			includes, err := indexIncludesRow(child, index, u.oldVals, nil)
			if err != nil {
				return err
			}
			if !includes {
				continue
			}
			deleter := &btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: indexKeySpecs(child, index)}
			if err := deleter.Delete(ctx, buildIndexKeyRecord(child, index, u.oldVals, u.rowID)); err != nil {
				return err
			}
		}
		if err := replaceChildRow(ctx, tx, child, u.rowID, u.oldVals, u.newVals, pageSize, reserved); err != nil {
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
			inserter := &btree.IndexInserter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, Unique: index.Unique, KeySpecs: indexKeySpecs(child, index)}
			if err := inserter.Insert(ctx, buildIndexKeyRecord(child, index, u.newVals, u.rowID)); err != nil {
				return err
			}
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
				if ordinal < 0 || child.Columns[ordinal].Default == nil {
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
			if err := checkFKReferences(ctx, tx, cat, child, vals, FKOptions{Enabled: options.Enabled, ForceImmediate: true}); err != nil {
				return err
			}
			updates = append(updates, update{rowID, oldVals, append([]format.Value(nil), vals...)})
		}
		return nil
	}); err != nil {
		return err
	}
	for _, update := range updates {
		for _, index := range child.Indexes {
			includes, err := indexIncludesRow(child, index, update.oldVals, nil)
			if err != nil {
				return err
			}
			if !includes {
				continue
			}
			if err := (&btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: indexKeySpecs(child, index)}).Delete(ctx, buildIndexKeyRecord(child, index, update.oldVals, update.rowID)); err != nil {
				return err
			}
		}
		if err := replaceChildRow(ctx, tx, child, update.rowID, update.oldVals, update.newVals, pageSize, reserved); err != nil {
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
			if err := (&btree.IndexInserter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, Unique: index.Unique, KeySpecs: indexKeySpecs(child, index)}).Insert(ctx, buildIndexKeyRecord(child, index, update.newVals, update.rowID)); err != nil {
				return err
			}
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
// preserving the rowid (rowid tables) or PRIMARY KEY (WITHOUT ROWID).
func replaceChildRow(ctx context.Context, tx *pager.Tx, child *analyzer.Table, rowID int64, oldVals, newVals []format.Value, pageSize, reserved uint32) error {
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
	if err := (&btree.Deleter{Tx: tx, RootPage: pager.PageNo(child.RootPage), PageSize: pageSize, Reserved: reserved}).Delete(ctx, rowID); err != nil {
		return err
	}
	return (&btree.SplittingInserter{Tx: tx, RootPage: pager.PageNo(child.RootPage), PageSize: pageSize, Reserved: reserved}).Insert(ctx, rowID, encodeTableRecord(child, newVals))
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

// Catalog is the minimal interface the exec layer needs from the
// analyzer.Catalog. We accept it as an interface so mid-statement DDL can
// still resolve subsequent DML against an updated view.
type Catalog interface {
	Lookup(name string) *analyzer.Table
	LookupView(name string) *analyzer.View
	Tables() []*analyzer.Table
	AddTable(t *analyzer.Table)
	AddTempTable(t *analyzer.Table)
	RemoveTable(name string)
	RemoveIndex(name string)
	RemoveView(name string)
	RemoveTrigger(name string)
	HasTempTable(name string) bool
	RemoveTempTable(name string)
	HasTempView(name string) bool
	AddTempView(v *analyzer.View)
	RemoveTempView(name string)
	AttachIndex(idx *analyzer.Index)
	AddTrigger(t *analyzer.TriggerInfo)
	TriggersFor(table string) []*analyzer.TriggerInfo
}

// catalogShim wraps an *analyzer.Catalog to satisfy the local Catalog
// interface.
type catalogShim struct{ *analyzer.Catalog }

// LookupView forwards to analyzer.Catalog.LookupView.
func (s catalogShim) LookupView(name string) *analyzer.View { return s.Catalog.LookupView(name) }

// RemoveTable forwards to analyzer.Catalog.RemoveTable.
func (s catalogShim) RemoveTable(name string)   { s.Catalog.RemoveTable(name) }
func (s catalogShim) RemoveIndex(name string)   { s.Catalog.RemoveIndex(name) }
func (s catalogShim) RemoveView(name string)    { s.Catalog.RemoveView(name) }
func (s catalogShim) RemoveTrigger(name string) { s.Catalog.RemoveTrigger(name) }

// AddTempTable forwards to analyzer.Catalog.AddTempTable.
// debug
func (s catalogShim) AddTempTable(t *analyzer.Table) { s.Catalog.AddTempTable(t) }

// RemoveTempTable forwards to analyzer.Catalog.RemoveTempTable.
func (s catalogShim) RemoveTempTable(name string) { s.Catalog.RemoveTempTable(name) }

// HasTempTable forwards to analyzer.Catalog.HasTempTable.
func (s catalogShim) HasTempTable(name string) bool { return s.Catalog.HasTempTable(name) }

// HasTempView forwards to analyzer.Catalog.HasTempView.
func (s catalogShim) HasTempView(name string) bool { return s.Catalog.HasTempView(name) }

// AddTempView forwards to analyzer.Catalog.AddTempView.
func (s catalogShim) AddTempView(v *analyzer.View) { s.Catalog.AddTempView(v) }

// RemoveTempView forwards to analyzer.Catalog.RemoveTempView.
func (s catalogShim) RemoveTempView(name string) { s.Catalog.RemoveTempView(name) }

// WrapCatalog adapts an analyzer.Catalog to exec.Catalog.
func WrapCatalog(c *analyzer.Catalog) Catalog { return catalogShim{c} }

// ---- INSERT --------------------------------------------------------------

// InsertExec inserts one or more rows.
type InsertExec struct {
	Tx       *pager.Tx
	Table    *analyzer.Table
	Catalog  Catalog // for FK reference checking
	Cols     []int   // column indices in Table.Columns the input rows assign to (len == row width)
	Rows     [][]Eval
	Params   *EvalContext
	PageSize uint32
	Reserved uint32
	// ConflictAction is the statement-level INSERT OR action. An empty value
	// lets each constraint's declared policy apply, defaulting to ABORT.
	ConflictAction string
	// ConflictHandler implements UPSERT on a detected uniqueness conflict.
	// Returning handled=true suppresses the normal conflict algorithm.
	ConflictHandler ConflictHandler
	FK              FKOptions
	// Triggers lists the table's triggers for this DML event (already
	// filtered by timing/event by the driver). TriggerTables holds the
	// ancestor tables of the statement chain (empty at top level);
	// RecursiveTriggers mirrors the recursive_triggers pragma; TriggerDepth
	// caps runaway recursion.
	Triggers          []*analyzer.TriggerInfo
	TriggerTables     []string
	RecursiveTriggers bool
	TriggerDepth      int
	InsertedRowIDs    []int64
}

// Open executes the insert. We use SplittingInserter so rows that cause
// leaf splits work correctly.
func (ie *InsertExec) Run(ctx context.Context) (ExecResult, error) {
	if ie.Tx == nil || ie.Table == nil {
		return ExecResult{}, errors.New("exec: nil tx or table")
	}
	if ie.Table.WithoutRowID {
		return ie.runWithoutRowID(ctx)
	}
	in := &btree.SplittingInserter{
		Tx:       ie.Tx,
		RootPage: pager.PageNo(ie.Table.RootPage),
		PageSize: ie.PageSize,
		Reserved: ie.Reserved,
	}

	// Allocate rowIDs. Fast path: when the table is empty (First() returns
	// no valid row), we know maxRowID=0 without a btree Last() scan. This
	// benefits auto-commit INSERT benchmarks where every statement starts
	// from an empty or near-empty table.
	maxRowID, err := ie.maxRowID(ctx)
	if err != nil {
		return ExecResult{}, err
	}
	var sequenceTable *analyzer.Table
	var sequence int64
	if ie.Table.AutoIncrement {
		sequenceTable = ie.Catalog.Lookup("sqlite_sequence")
		if sequenceTable == nil {
			return ExecResult{}, errors.New("exec: AUTOINCREMENT table without sqlite_sequence")
		}
		sequence, _, err = readSequence(ctx, ie.Tx, sequenceTable, ie.Table.Name)
		if err != nil {
			return ExecResult{}, err
		}
		if sequence > maxRowID {
			maxRowID = sequence
		}
	}

	// Pre-allocate reusable buffers for batch inserts.
	numCols := len(ie.Table.Columns)
	var values []format.Value // reused across rows
	hasFK := hasForeignKeyRefs(ie.Table)
	// Pre-build index inserters (reused across rows).
	idxInserters := make([]btree.IndexInserter, len(ie.Table.Indexes))
	for i, idx := range ie.Table.Indexes {
		uniqueCols := 0
		if idx.Unique {
			uniqueCols = len(idx.Columns)
		}
		idxInserters[i] = btree.IndexInserter{
			Tx:         ie.Tx,
			RootPage:   pager.PageNo(idx.RootPage),
			PageSize:   ie.PageSize,
			Reserved:   ie.Reserved,
			Unique:     idx.Unique,
			UniqueCols: uniqueCols,
			KeySpecs:   indexKeySpecs(ie.Table, idx),
		}
	}

	var affected int64
	var indirect int64
	var lastRowID int64
	var lastRowIDValid bool
	for _, row := range ie.Rows {
		// Reuse or allocate the values buffer.
		if cap(values) >= numCols {
			values = values[:numCols]
		} else {
			values = make([]format.Value, numCols)
		}
		// Reset to NULL.
		for i := range values {
			values[i] = format.Value{Kind: format.ValueNull}
		}
		var explicitRowID *format.Value
		for i, ev := range row {
			v, err := ev(nil, ie.Params)
			if err != nil {
				return ExecResult{}, err
			}
			colIdx := ie.Cols[i]
			if colIdx < 0 {
				copy := v
				explicitRowID = &copy
				continue
			}
			values[colIdx] = applyAffinity(v, ie.Table.Columns[colIdx].Affinity)
		}

		// Compute generated column values (overwrites user-provided values).
		if err := applyNotNullReplace(ie.Table, values, ie.ConflictAction, ie.Params); err != nil {
			return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
		}
		if err := computeGeneratedColumns(ie.Table, values, ie.Params); err != nil {
			return ExecResult{}, err
		}
		if err := validateStrictTable(ie.Table, values); err != nil {
			return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
		}

		alias := analyzer.RowIDAlias(ie.Table)
		if alias >= 0 && (explicitRowID == nil || values[alias].Kind != format.ValueNull) {
			aliasValue := values[alias]
			explicitRowID = &aliasValue
		}
		rowID, err := ie.chooseRowID(ctx, maxRowID, explicitRowID)
		if err != nil {
			return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
		}
		if rowID > maxRowID {
			maxRowID = rowID
		}
		if alias >= 0 {
			values[alias] = format.Value{Kind: format.ValueInt, Int: rowID}
		}

		rowIDConstraint := rowIDConflict(ctx, ie.Tx, ie.Table, rowID, nil, ie.ConflictAction)
		if rowIDConstraint.Err != nil {
			if ie.ConflictHandler != nil {
				changes, handled, handlerErr := ie.ConflictHandler(ctx, values, MutationConflict{
					Error: rowIDConstraint.Err, RowIDs: rowIDConstraint.ConflictingRowIDs,
				})
				if handlerErr != nil {
					return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, handlerErr
				}
				if handled {
					affected += changes
					continue
				}
			}
			switch rowIDConstraint.Err.Action {
			case ConflictIgnore:
				continue
			case ConflictReplace:
				if err := deleteRowsForReplace(ctx, ie.Tx, ie.Table, rowIDConstraint.ConflictingRowIDs, ie.PageSize, ie.Reserved, ie.Catalog, ie.FK); err != nil {
					return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
				}
			default:
				return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, rowIDConstraint.Err
			}
		}

		// BEFORE INSERT triggers fire before constraint checks; RAISE(IGNORE)
		// skips the row entirely.
		if len(ie.Triggers) > 0 && (ie.RecursiveTriggers || !containsFoldName(ie.TriggerTables, ie.Table.Name)) {
			before := selectTriggers(ie.Triggers, ast.TriggerBefore, ast.TriggerInsert, nil)
			if len(before) > 0 {
				changes, err := fireTriggers(ctx, ie.Tx, ie.Catalog, ie.Table, before,
					triggerRowRefs{newVals: values}, 0, ie.Params, ie.PageSize, ie.Reserved, ie.TriggerTables, ie.TriggerDepth, ie.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						// BEFORE-trigger RAISE(IGNORE) skips this row entirely.
						continue
					}
					return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
				}
				indirect += changes
			}
		}

		constraint := validateRowConstraints(ctx, ie.Tx, ie.Table, values, ie.ConflictAction, 0, ie.Params)
		if constraint.Err != nil {
			if ie.ConflictHandler != nil && (constraint.Err.Err.ExtendedCode == errs.ConstraintUnique ||
				constraint.Err.Err.ExtendedCode == errs.ConstraintPrimaryKey) {
				changes, handled, err := ie.ConflictHandler(ctx, values, MutationConflict{
					Error: constraint.Err, RowIDs: constraint.ConflictingRowIDs, Index: constraint.Index,
				})
				if err != nil {
					return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
				}
				if handled {
					affected += changes
					continue
				}
			}
			switch constraint.Err.Action {
			case ConflictIgnore:
				continue
			case ConflictReplace:
				if err := deleteRowsForReplace(ctx, ie.Tx, ie.Table, constraint.ConflictingRowIDs, ie.PageSize, ie.Reserved, ie.Catalog, ie.FK); err != nil {
					return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
				}
			default:
				return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, constraint.Err
			}
		}

		// check foreign key references before inserting (skip if no FKs).
		if hasFK {
			if err := checkFKReferences(ctx, ie.Tx, ie.Catalog, ie.Table, values, ie.FK); err != nil {
				return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
			}
		}

		payload := encodeTableRecord(ie.Table, values)
		if err := in.Insert(ctx, rowID, payload); err != nil {
			return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
		}
		ie.InsertedRowIDs = append(ie.InsertedRowIDs, rowID)
		// Maintain any secondary indexes on the table.
		for i := range ie.Table.Indexes {
			includes, err := indexIncludesRow(ie.Table, ie.Table.Indexes[i], values, ie.Params)
			if err != nil {
				return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
			}
			if !includes {
				continue
			}
			if err := idxInserters[i].Insert(ctx, buildIndexKeyRecord(ie.Table, ie.Table.Indexes[i], values, rowID)); err != nil {
				return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
			}
		}
		// execute AFTER INSERT triggers for this table.
		if len(ie.Triggers) > 0 && (ie.RecursiveTriggers || !containsFoldName(ie.TriggerTables, ie.Table.Name)) {
			after := selectTriggers(ie.Triggers, ast.TriggerAfter, ast.TriggerInsert, nil)
			if len(after) > 0 {
				changes, err := fireTriggers(ctx, ie.Tx, ie.Catalog, ie.Table, after,
					triggerRowRefs{newVals: values}, rowID, ie.Params, ie.PageSize, ie.Reserved, ie.TriggerTables, ie.TriggerDepth, ie.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						// AFTER-trigger RAISE(IGNORE) aborts the statement after
						// the current row has already been applied.
						affected++
						lastRowID = rowID
						lastRowIDValid = true
						return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect, InsertedRowIDs: ie.InsertedRowIDs}, nil
					}
					return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
				}
				indirect += changes
			}
		}
		affected++
		lastRowID = rowID
		lastRowIDValid = true
		if sequenceTable != nil && rowID > sequence {
			if err := writeSequence(ctx, ie.Tx, sequenceTable, ie.Table.Name, rowID, ie.PageSize, ie.Reserved); err != nil {
				return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
			}
			sequence = rowID
		}
	}
	return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect, InsertedRowIDs: ie.InsertedRowIDs}, nil
}

func (ie *InsertExec) runWithoutRowID(ctx context.Context) (ExecResult, error) {
	pkOrdinals, err := withoutRowIDPrimaryKeyOrdinals(ie.Table)
	if err != nil {
		return ExecResult{}, err
	}
	primary := &btree.IndexInserter{
		Tx:         ie.Tx,
		RootPage:   pager.PageNo(ie.Table.RootPage),
		PageSize:   ie.PageSize,
		Reserved:   ie.Reserved,
		Unique:     true,
		UniqueCols: len(pkOrdinals),
		KeySpecs:   withoutRowIDKeySpecs(ie.Table),
	}
	numCols := len(ie.Table.Columns)
	hasFK := hasForeignKeyRefs(ie.Table)
	idxInserters := make([]btree.IndexInserter, len(ie.Table.Indexes))
	for i, idx := range ie.Table.Indexes {
		uniqueCols := 0
		if idx.Unique {
			uniqueCols = len(idx.Columns)
		}
		idxInserters[i] = btree.IndexInserter{
			Tx:         ie.Tx,
			RootPage:   pager.PageNo(idx.RootPage),
			PageSize:   ie.PageSize,
			Reserved:   ie.Reserved,
			Unique:     idx.Unique,
			UniqueCols: uniqueCols,
			KeySpecs:   indexKeySpecs(ie.Table, idx),
		}
	}

	var affected int64
	var indirect int64
	var values []format.Value
	for _, row := range ie.Rows {
		if cap(values) >= numCols {
			values = values[:numCols]
		} else {
			values = make([]format.Value, numCols)
		}
		for i := range values {
			values[i] = format.Value{Kind: format.ValueNull}
		}
		for i, ev := range row {
			v, err := ev(nil, ie.Params)
			if err != nil {
				return ExecResult{}, err
			}
			colIdx := ie.Cols[i]
			if colIdx < 0 {
				continue // WITHOUT ROWID has no hidden rowid slot
			}
			values[colIdx] = applyAffinity(v, ie.Table.Columns[colIdx].Affinity)
		}
		if err := applyDefaults(ie.Table, values, ie.Params); err != nil {
			return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
		}
		if err := applyNotNullReplace(ie.Table, values, ie.ConflictAction, ie.Params); err != nil {
			return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
		}
		if err := computeGeneratedColumns(ie.Table, values, ie.Params); err != nil {
			return ExecResult{}, err
		}
		if err := validateStrictTable(ie.Table, values); err != nil {
			return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
		}
		if err := rejectWithoutRowIDNullPrimaryKey(ie.Table, values); err != nil {
			return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
		}

		// BEFORE INSERT triggers fire before constraint checks; RAISE(IGNORE)
		// skips the row entirely.
		if len(ie.Triggers) > 0 && (ie.RecursiveTriggers || !containsFoldName(ie.TriggerTables, ie.Table.Name)) {
			before := selectTriggers(ie.Triggers, ast.TriggerBefore, ast.TriggerInsert, nil)
			if len(before) > 0 {
				changes, err := fireTriggers(ctx, ie.Tx, ie.Catalog, ie.Table, before,
					triggerRowRefs{newVals: values}, 0, ie.Params, ie.PageSize, ie.Reserved, ie.TriggerTables, ie.TriggerDepth, ie.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						// The WITHOUT ROWID row is already stored; stop the
						// statement while preserving that row's change count.
						affected++
						return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, nil
					}
					return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
				}
				indirect += changes
			}
		}

		constraint := validateRowConstraints(ctx, ie.Tx, ie.Table, values, ie.ConflictAction, 0, ie.Params)
		if constraint.Err != nil {
			switch constraint.Err.Action {
			case ConflictIgnore:
				continue
			case ConflictReplace:
				if err := deleteWithoutRowIDRowsForReplace(ctx, ie.Tx, ie.Table, constraint, ie.PageSize, ie.Reserved, ie.Catalog, ie.FK); err != nil {
					return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
				}
			default:
				return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, constraint.Err
			}
		}

		payload, err := encodeWithoutRowIDRecord(ie.Table, values)
		if err != nil {
			return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
		}
		if err := primary.Insert(ctx, payload); err != nil {
			if errors.Is(err, btree.ErrIndexUniqueViolation) {
				action := normalizeConflictAction(ie.ConflictAction, "")
				conflictErr := newConflictError(action, errs.ConstraintPrimaryKey,
					fmt.Sprintf("UNIQUE constraint failed: %s", withoutRowIDConflictName(ie.Table, pkOrdinals)))
				switch conflictErr.Action {
				case ConflictIgnore:
					continue
				case ConflictReplace:
					if err := deleteWithoutRowIDByPrimaryKey(ctx, ie.Tx, ie.Table, values, ie.PageSize, ie.Reserved, ie.Catalog, ie.FK); err != nil {
						return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
					}
					if err := primary.Insert(ctx, payload); err != nil {
						return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
					}
				default:
					return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, conflictErr
				}
			} else {
				return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
			}
		}

		if hasFK {
			if err := checkFKReferences(ctx, ie.Tx, ie.Catalog, ie.Table, values, ie.FK); err != nil {
				return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
			}
		}
		for i := range ie.Table.Indexes {
			includes, err := indexIncludesRow(ie.Table, ie.Table.Indexes[i], values, ie.Params)
			if err != nil {
				return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
			}
			if !includes {
				continue
			}
			if err := idxInserters[i].Insert(ctx, buildIndexKeyRecord(ie.Table, ie.Table.Indexes[i], values, 0)); err != nil {
				return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
			}
		}
		if len(ie.Triggers) > 0 && (ie.RecursiveTriggers || !containsFoldName(ie.TriggerTables, ie.Table.Name)) {
			after := selectTriggers(ie.Triggers, ast.TriggerAfter, ast.TriggerInsert, nil)
			if len(after) > 0 {
				changes, err := fireTriggers(ctx, ie.Tx, ie.Catalog, ie.Table, after,
					triggerRowRefs{newVals: values}, 0, ie.Params, ie.PageSize, ie.Reserved, ie.TriggerTables, ie.TriggerDepth, ie.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						// The WITHOUT ROWID row is already stored; stop the
						// statement while preserving that row's change count.
						affected++
						return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, nil
					}
					return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
				}
				indirect += changes
			}
		}
		affected++
	}
	return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, nil
}

func withoutRowIDConflictName(table *analyzer.Table, pkOrdinals []int) string {
	parts := make([]string, 0, len(pkOrdinals))
	for _, ordinal := range pkOrdinals {
		parts = append(parts, table.Name+"."+table.Columns[ordinal].Name)
	}
	return strings.Join(parts, ", ")
}

func deleteWithoutRowIDByPrimaryKey(ctx context.Context, tx *pager.Tx, table *analyzer.Table, values []format.Value, pageSize, reserved uint32, cat Catalog, options FKOptions) error {
	payload, err := encodeWithoutRowIDRecord(table, values)
	if err != nil {
		return err
	}
	// Load the existing row (same PK, possibly different payload columns) so
	// secondary indexes and FK actions observe the on-disk values.
	pk, err := primaryKeyValues(table, values)
	if err != nil {
		return err
	}
	cur := btree.NewIndexCursor(tx.AsReader(), pager.PageNo(table.RootPage))
	cur.KeySpecs = withoutRowIDKeySpecs(table)
	defer cur.Close()
	if err := cur.SeekGE(ctx, pk); err != nil {
		return err
	}
	if !cur.Valid() || btree.CompareRecordPrefix(cur.Key(), pk, cur.KeySpecs) != 0 {
		return nil
	}
	existing, err := decodeWithoutRowIDRecord(table, cur.Key())
	if err != nil {
		return err
	}
	existingPayload, err := encodeWithoutRowIDRecord(table, existing)
	if err != nil {
		return err
	}
	for _, index := range table.Indexes {
		includes, err := indexIncludesRow(table, index, existing, nil)
		if err != nil {
			return err
		}
		if !includes {
			continue
		}
		if err := (&btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: indexKeySpecs(table, index)}).
			Delete(ctx, buildIndexKeyRecord(table, index, existing, 0)); err != nil {
			return err
		}
	}
	if err := (&btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(table.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: withoutRowIDKeySpecs(table)}).
		Delete(ctx, existingPayload); err != nil {
		return err
	}
	if options.Enabled && cat != nil {
		if err := onParentDelete(ctx, tx, cat, table, existing, pageSize, reserved, options); err != nil {
			return err
		}
	}
	_ = payload
	return nil
}

func deleteWithoutRowIDRowsForReplace(ctx context.Context, tx *pager.Tx, table *analyzer.Table, constraint rowConstraintResult, pageSize, reserved uint32, cat Catalog, options FKOptions) error {
	// Unique secondary-index REPLACE on WITHOUT ROWID currently falls back to
	// scanning by the conflicting index key material already encoded in the
	// constraint path for rowid tables. WITHOUT ROWID unique REPLACE is
	// handled via deleteWithoutRowIDByPrimaryKey for PK conflicts; secondary
	// unique REPLACE deletes by locating matching PK suffixes from the index.
	if constraint.Index == nil {
		return nil
	}
	cur := btree.NewIndexCursor(tx.AsReader(), pager.PageNo(constraint.Index.RootPage))
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return err
	}
	pkLen := 0
	if pk, err := withoutRowIDPrimaryKeyOrdinals(table); err == nil {
		pkLen = len(pk)
	}
	for cur.Valid() {
		key := cur.Key().Values
		if len(key) < pkLen {
			if err := cur.Next(ctx); err != nil {
				return err
			}
			continue
		}
		// Reconstruct a synthetic row for PK deletion by reading the main table.
		pkVals := key[len(key)-pkLen:]
		main := btree.NewIndexCursor(tx.AsReader(), pager.PageNo(table.RootPage))
		main.KeySpecs = withoutRowIDKeySpecs(table)
		if err := main.SeekGE(ctx, pkVals); err != nil {
			main.Close()
			return err
		}
		if main.Valid() && btree.CompareRecordPrefix(main.Key(), pkVals, main.KeySpecs) == 0 {
			existing, err := decodeWithoutRowIDRecord(table, main.Key())
			main.Close()
			if err != nil {
				return err
			}
			if err := deleteWithoutRowIDByPrimaryKey(ctx, tx, table, existing, pageSize, reserved, cat, options); err != nil {
				return err
			}
			return nil
		}
		main.Close()
		if err := cur.Next(ctx); err != nil {
			return err
		}
	}
	return nil
}

func compareValuesPrefix(values, prefix []format.Value) int {
	n := len(prefix)
	if len(values) < n {
		n = len(values)
	}
	for i := 0; i < n; i++ {
		if cmp := compareValues(values[i], prefix[i]); cmp != 0 {
			return cmp
		}
	}
	switch {
	case len(values) < len(prefix):
		return -1
	case len(values) > len(prefix):
		// Prefix match: treat as equal for SeekGE-style probes.
		return 0
	default:
		return 0
	}
}

// applyDefaults fills NULL slots with column DEFAULT expressions.
// isNullLiteral reports whether expr is the NULL literal.
func isNullLiteral(expr ast.Expr) bool {
	lit, ok := expr.(*ast.Literal)
	return ok && lit.Kind == ast.LitNull
}

func applyDefaults(table *analyzer.Table, values []format.Value, evalContext *EvalContext) error {
	for i, column := range table.Columns {
		if i >= len(values) || values[i].Kind != format.ValueNull || column.Default == nil || column.Generated != nil {
			continue
		}
		if err := resolveConstraintColumns(column.Default, table); err != nil {
			return err
		}
		ev, err := Compile(column.Default)
		if err != nil {
			return err
		}
		v, err := ev(&Row{Values: values}, evalContext)
		if err != nil {
			return err
		}
		values[i] = applyAffinity(v, column.Affinity)
	}
	return nil
}

// readSequence returns the high-water rowid stored for a table in the
// SQLite-compatible sqlite_sequence system table.
func readSequence(ctx context.Context, tx *pager.Tx, sequenceTable *analyzer.Table, name string) (int64, int64, error) {
	cur := btree.NewTableCursor(tx.AsReader(), pager.PageNo(sequenceTable.RootPage))
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return 0, 0, err
	}
	for cur.Valid() {
		row, err := decodeTableRow(cur.Payload(), sequenceTable, cur.RowID())
		if err != nil {
			return 0, 0, err
		}
		if len(row.Values) >= 2 && row.Values[0].Kind == format.ValueText && strings.EqualFold(string(row.Values[0].Bytes), name) {
			if row.Values[1].Kind == format.ValueInt {
				return row.Values[1].Int, cur.RowID(), nil
			}
			return 0, cur.RowID(), nil
		}
		if err := cur.Next(ctx); err != nil {
			return 0, 0, err
		}
	}
	return 0, 0, nil
}

func writeSequence(ctx context.Context, tx *pager.Tx, sequenceTable *analyzer.Table, name string, sequence int64, pageSize, reserved uint32) error {
	_, existingRowID, err := readSequence(ctx, tx, sequenceTable, name)
	if err != nil {
		return err
	}
	rowID := existingRowID
	if rowID != 0 {
		if err := (&btree.Deleter{Tx: tx, RootPage: pager.PageNo(sequenceTable.RootPage), PageSize: pageSize, Reserved: reserved}).Delete(ctx, rowID); err != nil {
			return err
		}
	} else {
		rowID, err = (&InsertExec{Tx: tx, Table: sequenceTable}).maxRowID(ctx)
		if err != nil {
			return err
		}
		rowID++
	}
	payload := encodeTableRecord(sequenceTable, []format.Value{{Kind: format.ValueText, Bytes: []byte(name)}, {Kind: format.ValueInt, Int: sequence}})
	return (&btree.SplittingInserter{Tx: tx, RootPage: pager.PageNo(sequenceTable.RootPage), PageSize: pageSize, Reserved: reserved}).Insert(ctx, rowID, payload)
}

func (ie *InsertExec) maxRowID(ctx context.Context) (int64, error) {
	cur := btree.NewTableCursor(ie.Tx.AsReader(), pager.PageNo(ie.Table.RootPage))
	defer cur.Close()
	if err := cur.Last(ctx); err != nil {
		return 0, err
	}
	if !cur.Valid() {
		return 0, nil
	}
	return cur.RowID(), nil
}

func (ie *InsertExec) chooseRowID(ctx context.Context, maxRowID int64, explicit *format.Value) (int64, error) {
	if explicit != nil && explicit.Kind != format.ValueNull {
		if explicit.Kind != format.ValueInt {
			return 0, errs.New(errs.Mismatch, "datatype mismatch")
		}
		return explicit.Int, nil
	}
	if maxRowID < 1 {
		return 1, nil
	}
	if maxRowID < math.MaxInt64 {
		return maxRowID + 1, nil
	}
	// AUTOINCREMENT must never reuse a previously issued rowid. Unlike a
	// plain rowid table it therefore cannot fall back to random probing once
	// sqlite_sequence reaches INT64_MAX.
	if ie.Table.AutoIncrement {
		return 0, errs.New(errs.Full, "database or disk is full")
	}
	for range 100 {
		candidate := rand.Int63()
		if candidate == 0 {
			continue
		}
		cursor := btree.NewTableCursor(ie.Tx.AsReader(), pager.PageNo(ie.Table.RootPage))
		err := cursor.SeekRowID(ctx, candidate)
		available := err == nil && !cursor.Valid()
		cursor.Close()
		if err != nil {
			return 0, err
		}
		if available {
			return candidate, nil
		}
	}
	return 0, errs.New(errs.Full, "database or disk is full")
}

// encodeRecord forwards to format.EncodeRecord. Kept as a small shim so
// callers in this file don't need format.EncodeRecord at every site;
// removing the wrapper is a stylistic call we can revisit later.
// EncodeRecord serializes values into a record payload; exported for the
// driver's schema-row writes.
func EncodeRecord(values []format.Value) []byte {
	return encodeRecord(values)
}

func encodeRecord(values []format.Value) []byte {
	return format.EncodeRecord(values)
}

// applyAffinity coerces v to the column's declared affinity (SQLite-style
// type affinity from datatype3 §3).
func applyAffinity(v format.Value, a analyzer.Affinity) format.Value {
	return valuecmp.ApplyAffinity(v, valuecmp.Affinity(a))
}

// computeGeneratedColumns evaluates GENERATED ALWAYS AS expressions for
// columns where Column.Generated is not nil, overwriting any user-provided
// value. Both VIRTUAL and STORED columns are computed; callers that persist
// rows must omit VIRTUAL columns via encodeTableRecord.
func computeGeneratedColumns(tbl *analyzer.Table, values []format.Value, evalContext *EvalContext) error {
	return computeGeneratedColumnsFiltered(tbl, values, evalContext, false)
}

// computeVirtualGeneratedColumns recomputes only VIRTUAL generated columns.
// STORED values are taken from the on-disk record and must not be overwritten
// on read.
func computeVirtualGeneratedColumns(tbl *analyzer.Table, values []format.Value, evalContext *EvalContext) error {
	return computeGeneratedColumnsFiltered(tbl, values, evalContext, true)
}

func computeGeneratedColumnsFiltered(tbl *analyzer.Table, values []format.Value, evalContext *EvalContext, virtualOnly bool) error {
	state := make([]uint8, len(tbl.Columns)) // 0=unseen, 1=visiting, 2=done
	var compute func(int) error
	compute = func(i int) error {
		if i < 0 || i >= len(tbl.Columns) || tbl.Columns[i].Generated == nil {
			return nil
		}
		if virtualOnly && tbl.Columns[i].GeneratedStored {
			return nil
		}
		if state[i] == 1 {
			return fmt.Errorf("generated column cycle involving %s", tbl.Columns[i].Name)
		}
		if state[i] == 2 {
			return nil
		}
		state[i] = 1
		for dependency := range generatedDependencies(tbl.Columns[i].Generated, tbl) {
			if err := compute(dependency); err != nil {
				return err
			}
		}
		if err := resolveConstraintColumns(tbl.Columns[i].Generated, tbl); err != nil {
			return fmt.Errorf("generated column %s: %w", tbl.Columns[i].Name, err)
		}
		ev, err := Compile(tbl.Columns[i].Generated)
		if err != nil {
			return fmt.Errorf("generated column %s: %w", tbl.Columns[i].Name, err)
		}
		v, err := ev(&Row{Values: values}, evalContext)
		if err != nil {
			return fmt.Errorf("generated column %s: %w", tbl.Columns[i].Name, err)
		}
		values[i] = applyAffinity(v, tbl.Columns[i].Affinity)
		state[i] = 2
		return nil
	}
	for i := range tbl.Columns {
		if err := compute(i); err != nil {
			return err
		}
	}
	return nil
}

func generatedDependencies(expression ast.Expr, table *analyzer.Table) map[int]struct{} {
	deps := make(map[int]struct{})
	var walk func(ast.Expr)
	walk = func(expr ast.Expr) {
		switch node := expr.(type) {
		case *ast.ColumnRef:
			if index := colIndex(table, node.Column); index >= 0 {
				deps[index] = struct{}{}
			}
		case *ast.BinaryOp:
			walk(node.Left)
			walk(node.Right)
		case *ast.UnaryOp:
			walk(node.Expr)
		case *ast.IsNullExpr:
			walk(node.Expr)
		case *ast.IsDistinctFromExpr:
			walk(node.Left)
			walk(node.Right)
		case *ast.InListExpr:
			walk(node.Expr)
			for _, value := range node.Values {
				walk(value)
			}
		case *ast.BetweenExpr:
			walk(node.Expr)
			walk(node.Lower)
			walk(node.Upper)
		case *ast.LikeExpr:
			walk(node.Expr)
			walk(node.Pattern)
		case *ast.ParenExpr:
			walk(node.Expr)
		case *ast.FuncCall:
			for _, arg := range node.Args {
				walk(arg)
			}
		}
	}
	walk(expression)
	return deps
}

// validateStrictTable enforces SQLite STRICT storage classes after affinity
// and generated-column evaluation have completed.
func validateStrictTable(table *analyzer.Table, values []format.Value) error {
	if !table.Strict {
		return nil
	}
	for i, column := range table.Columns {
		if i >= len(values) || values[i].Kind == format.ValueNull {
			continue
		}
		decl := strings.ToUpper(strings.TrimSpace(column.DeclType))
		ok := decl == "ANY"
		switch decl {
		case "INT", "INTEGER":
			ok = values[i].Kind == format.ValueInt
		case "REAL":
			ok = values[i].Kind == format.ValueInt || values[i].Kind == format.ValueFloat
		case "TEXT":
			ok = values[i].Kind == format.ValueText
		case "BLOB":
			ok = values[i].Kind == format.ValueBlob
		}
		if !ok {
			return errs.New(errs.ConstraintDataType, fmt.Sprintf("cannot store %v value in %s column %s.%s", values[i].Kind, decl, table.Name, column.Name))
		}
	}
	return nil
}

// ---- DELETE --------------------------------------------------------------

// DeleteExec deletes rows from a table.
type DeleteExec struct {
	Tx       *pager.Tx
	Table    *analyzer.Table
	Catalog  Catalog // for FK cascade/set-null on parent delete
	Where    Eval    // nil => delete all
	Params   *EvalContext
	PageSize uint32
	Reserved uint32
	FK       FKOptions
	// Triggers for DELETE events (filtered by the driver); TriggerTables
	// holds the ancestor tables of the statement chain; RecursiveTriggers
	// mirrors the recursive_triggers pragma; TriggerDepth caps runaway
	// recursion.
	Triggers          []*analyzer.TriggerInfo
	TriggerTables     []string
	RecursiveTriggers bool
	TriggerDepth      int
}

func (de *DeleteExec) Run(ctx context.Context) (ExecResult, error) {
	if de.Tx == nil || de.Table == nil {
		return ExecResult{}, errors.New("exec: nil tx or table")
	}
	if de.Table.WithoutRowID {
		return de.runWithoutRowID(ctx)
	}
	deleter := &btree.Deleter{
		Tx:       de.Tx,
		RootPage: pager.PageNo(de.Table.RootPage),
		PageSize: de.PageSize,
		Reserved: de.Reserved,
	}

	// Snapshot the (rowID, oldValues) pairs to delete first; mutating the
	// cursor during iteration is unsafe. oldValues are needed to remove
	// the corresponding entries from any secondary indexes.
	cur := btree.NewTableCursor(de.Tx.AsReader(), pager.PageNo(de.Table.RootPage))
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return ExecResult{}, err
	}
	type victim struct {
		rowID int64
		vals  []format.Value
	}
	var victims []victim
	// Parent-side FK actions need the deleted row's key values even when this
	// table has neither a secondary index nor a WHERE predicate.
	needOldVals := len(de.Table.Indexes) > 0 || de.Where != nil || len(de.Triggers) > 0 || (de.FK.Enabled && de.Catalog != nil)
	for cur.Valid() {
		matches := true
		var row *Row
		if needOldVals {
			r, err := decodeTableRow(cur.Payload(), de.Table, cur.RowID())
			if err != nil {
				return ExecResult{}, err
			}
			row = r
			if de.Where != nil {
				v, err := de.Where(row, de.Params)
				if err != nil {
					return ExecResult{}, err
				}
				matches = (v.Kind != format.ValueNull) && isTruthy(v)
			}
		}
		if matches {
			var vals []format.Value
			if row != nil {
				vals = append([]format.Value(nil), row.Values...)
			}
			victims = append(victims, victim{rowID: cur.RowID(), vals: vals})
		}
		if err := cur.Next(ctx); err != nil {
			return ExecResult{}, err
		}
	}

	var affected int64
	for _, v := range victims {
		// BEFORE DELETE triggers see OLD only; RAISE(IGNORE) keeps the row.
		if len(de.Triggers) > 0 && (de.RecursiveTriggers || !containsFoldName(de.TriggerTables, de.Table.Name)) {
			before := selectTriggers(de.Triggers, ast.TriggerBefore, ast.TriggerDelete, nil)
			if len(before) > 0 {
				changes, err := fireTriggers(ctx, de.Tx, de.Catalog, de.Table, before,
					triggerRowRefs{oldVals: v.vals}, v.rowID, de.Params, de.PageSize, de.Reserved, de.TriggerTables, de.TriggerDepth, de.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						// BEFORE-trigger RAISE(IGNORE) keeps this row and the
						// statement continues with the next victim.
						continue
					}
					return ExecResult{}, err
				}
				_ = changes
			}
		}
		// Remove secondary-index entries first (they reference oldVals).
		for _, idx := range de.Table.Indexes {
			includes, err := indexIncludesRow(de.Table, idx, v.vals, de.Params)
			if err != nil {
				return ExecResult{}, err
			}
			if !includes {
				continue
			}
			id := &btree.IndexDeleter{
				Tx:       de.Tx,
				RootPage: pager.PageNo(idx.RootPage),
				PageSize: de.PageSize,
				Reserved: de.Reserved,
				KeySpecs: indexKeySpecs(de.Table, idx),
			}
			if err := id.Delete(ctx, buildIndexKeyRecord(de.Table, idx, v.vals, v.rowID)); err != nil {
				return ExecResult{}, err
			}
		}
		if err := deleter.Delete(ctx, v.rowID); err != nil {
			return ExecResult{}, err
		}
		// handle FK actions on parent delete (CASCADE, SET NULL, RESTRICT).
		if de.FK.Enabled && v.vals != nil && de.Catalog != nil {
			if err := onParentDelete(ctx, de.Tx, de.Catalog, de.Table, v.vals, de.PageSize, de.Reserved, de.FK); err != nil {
				return ExecResult{}, err
			}
		}
		affected++
		// AFTER DELETE triggers.
		if len(de.Triggers) > 0 && (de.RecursiveTriggers || !containsFoldName(de.TriggerTables, de.Table.Name)) {
			after := selectTriggers(de.Triggers, ast.TriggerAfter, ast.TriggerDelete, nil)
			if len(after) > 0 {
				changes, err := fireTriggers(ctx, de.Tx, de.Catalog, de.Table, after,
					triggerRowRefs{oldVals: v.vals}, v.rowID, de.Params, de.PageSize, de.Reserved, de.TriggerTables, de.TriggerDepth, de.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						return ExecResult{RowsAffected: affected}, nil
					}
					return ExecResult{}, err
				}
				_ = changes
			}
		}
	}
	return ExecResult{RowsAffected: affected}, nil
}

func (de *DeleteExec) runWithoutRowID(ctx context.Context) (ExecResult, error) {
	cur := btree.NewIndexCursor(de.Tx.AsReader(), pager.PageNo(de.Table.RootPage))
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return ExecResult{}, err
	}
	var victims [][]format.Value
	for cur.Valid() {
		vals, err := decodeWithoutRowIDRecord(de.Table, cur.Key())
		if err != nil {
			return ExecResult{}, err
		}
		matches := true
		if de.Where != nil {
			v, err := de.Where(&Row{Values: vals}, de.Params)
			if err != nil {
				return ExecResult{}, err
			}
			matches = v.Kind != format.ValueNull && isTruthy(v)
		}
		if matches {
			victims = append(victims, append([]format.Value(nil), vals...))
		}
		if err := cur.Next(ctx); err != nil {
			return ExecResult{}, err
		}
	}
	var affected int64
	for _, vals := range victims {
		// BEFORE DELETE triggers see OLD only; RAISE(IGNORE) keeps the row.
		if len(de.Triggers) > 0 && (de.RecursiveTriggers || !containsFoldName(de.TriggerTables, de.Table.Name)) {
			before := selectTriggers(de.Triggers, ast.TriggerBefore, ast.TriggerDelete, nil)
			if len(before) > 0 {
				changes, err := fireTriggers(ctx, de.Tx, de.Catalog, de.Table, before,
					triggerRowRefs{oldVals: vals}, 0, de.Params, de.PageSize, de.Reserved, de.TriggerTables, de.TriggerDepth, de.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						continue
					}
					return ExecResult{}, err
				}
				_ = changes
			}
		}
		for _, idx := range de.Table.Indexes {
			includes, err := indexIncludesRow(de.Table, idx, vals, de.Params)
			if err != nil {
				return ExecResult{}, err
			}
			if !includes {
				continue
			}
			if err := (&btree.IndexDeleter{Tx: de.Tx, RootPage: pager.PageNo(idx.RootPage), PageSize: de.PageSize, Reserved: de.Reserved, KeySpecs: indexKeySpecs(de.Table, idx)}).
				Delete(ctx, buildIndexKeyRecord(de.Table, idx, vals, 0)); err != nil {
				return ExecResult{}, err
			}
		}
		payload, err := encodeWithoutRowIDRecord(de.Table, vals)
		if err != nil {
			return ExecResult{}, err
		}
		if err := (&btree.IndexDeleter{Tx: de.Tx, RootPage: pager.PageNo(de.Table.RootPage), PageSize: de.PageSize, Reserved: de.Reserved, KeySpecs: withoutRowIDKeySpecs(de.Table)}).
			Delete(ctx, payload); err != nil {
			return ExecResult{}, err
		}
		if de.FK.Enabled && de.Catalog != nil {
			if err := onParentDelete(ctx, de.Tx, de.Catalog, de.Table, vals, de.PageSize, de.Reserved, de.FK); err != nil {
				return ExecResult{}, err
			}
		}
		affected++
		// AFTER DELETE triggers.
		if len(de.Triggers) > 0 && (de.RecursiveTriggers || !containsFoldName(de.TriggerTables, de.Table.Name)) {
			after := selectTriggers(de.Triggers, ast.TriggerAfter, ast.TriggerDelete, nil)
			if len(after) > 0 {
				changes, err := fireTriggers(ctx, de.Tx, de.Catalog, de.Table, after,
					triggerRowRefs{oldVals: vals}, 0, de.Params, de.PageSize, de.Reserved, de.TriggerTables, de.TriggerDepth, de.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						return ExecResult{RowsAffected: affected}, nil
					}
					return ExecResult{}, err
				}
				_ = changes
			}
		}
	}
	return ExecResult{RowsAffected: affected}, nil
}

// ---- UPDATE --------------------------------------------------------------

// UpdateExec mutates rows: Implements as delete-then-insert (rowID
// preserved). Performance is not the priority here; correctness is.
type UpdateExec struct {
	Tx             *pager.Tx
	Table          *analyzer.Table
	Catalog        Catalog     // for FK reference checking
	Sets           []UpdateSet // (colIdx, evalNewValue)
	Where          Eval
	Params         *EvalContext
	PageSize       uint32
	Reserved       uint32
	ConflictAction string
	// RowIDs restricts the update to a preselected set (used by UPSERT).
	// Empty means all rows accepted by Where.
	RowIDs map[int64]struct{}
	// UPDATE ... FROM support: Join yields joined rows laid out as
	// [target cols..., target rowid, from cols...]. When non-nil, RunJoin
	// is used instead of the table cursor.
	Join            Iterator
	TargetOffset    int // slot where the target's columns start
	TargetRowIDSlot int // slot of the target's rowid in the joined row
	FK              FKOptions
	// Triggers for UPDATE events (filtered by the driver); TriggerTables
	// holds the ancestor tables of the statement chain; RecursiveTriggers
	// mirrors the recursive_triggers pragma; TriggerDepth caps runaway
	// recursion.
	Triggers          []*analyzer.TriggerInfo
	TriggerTables     []string
	RecursiveTriggers bool
	TriggerDepth      int
}

// UpdateSet pairs a column ordinal with its new-value evaluator.
type UpdateSet struct {
	ColIdx int
	Eval   Eval
}

// containsFoldName reports whether names contains name, case-insensitively.
func containsFoldName(names []string, name string) bool {
	for _, n := range names {
		if strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// updateColumnNames returns the SET target column names (for UPDATE OF
// trigger filtering).
func (ue *UpdateExec) updateColumnNames() []string {
	names := make([]string, 0, len(ue.Sets))
	for _, s := range ue.Sets {
		if s.ColIdx >= 0 && s.ColIdx < len(ue.Table.Columns) {
			names = append(names, ue.Table.Columns[s.ColIdx].Name)
		}
	}
	return names
}

func (ue *UpdateExec) Run(ctx context.Context) (ExecResult, error) {
	if ue.Tx == nil || ue.Table == nil {
		return ExecResult{}, errors.New("exec: nil tx or table")
	}
	if ue.Table.WithoutRowID {
		return ue.runWithoutRowID(ctx)
	}

	// Snapshot all matching (rowID, oldRow, newRow) tuples. oldRow is
	// needed to remove obsolete secondary-index entries.
	cur := btree.NewTableCursor(ue.Tx.AsReader(), pager.PageNo(ue.Table.RootPage))
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return ExecResult{}, err
	}
	var work []updateWorkItem
	for cur.Valid() {
		row, err := decodeTableRow(cur.Payload(), ue.Table, cur.RowID())
		if err != nil {
			cur.Close()
			return ExecResult{}, err
		}
		matches := true
		if len(ue.RowIDs) > 0 {
			_, matches = ue.RowIDs[cur.RowID()]
		}
		if matches && ue.Where != nil {
			v, err := ue.Where(row, ue.Params)
			if err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			matches = (v.Kind != format.ValueNull) && isTruthy(v)
		}
		if matches {
			oldVals := CloneValues(row.Values)
			newVals := CloneValues(row.Values)
			for _, s := range ue.Sets {
				nv, err := s.Eval(row, ue.Params)
				if err != nil {
					cur.Close()
					return ExecResult{}, err
				}
				newVals[s.ColIdx] = applyAffinity(nv, ue.Table.Columns[s.ColIdx].Affinity)
			}

			// Compute generated column values (overwrites user-provided values).
			if err := applyNotNullReplace(ue.Table, newVals, ue.ConflictAction, ue.Params); err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			if err := computeGeneratedColumns(ue.Table, newVals, ue.Params); err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			if err := validateStrictTable(ue.Table, newVals); err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			newRowID := cur.RowID()
			if alias := analyzer.RowIDAlias(ue.Table); alias >= 0 {
				if newVals[alias].Kind != format.ValueInt {
					cur.Close()
					return ExecResult{}, errs.New(errs.Mismatch, "datatype mismatch")
				}
				newRowID = newVals[alias].Int
			}
			work = append(work, updateWorkItem{rowID: cur.RowID(), newRowID: newRowID, oldVals: oldVals, newVals: newVals})
		}
		if err := cur.Next(ctx); err != nil {
			cur.Close()
			return ExecResult{}, err
		}
	}
	cur.Close()

	return ue.applyWork(ctx, work)
}

// updateWorkItem is one row to write back in an UPDATE.
type updateWorkItem struct {
	rowID    int64
	newRowID int64
	oldVals  []format.Value
	newVals  []format.Value
}

// applyWork writes the collected update tuples back to the table,
// maintaining secondary indexes, constraints, FK and triggers.
func (ue *UpdateExec) applyWork(ctx context.Context, work []updateWorkItem) (ExecResult, error) {
	deleter := &btree.Deleter{
		Tx:       ue.Tx,
		RootPage: pager.PageNo(ue.Table.RootPage),
		PageSize: ue.PageSize,
		Reserved: ue.Reserved,
	}
	inserter := &btree.SplittingInserter{
		Tx:       ue.Tx,
		RootPage: pager.PageNo(ue.Table.RootPage),
		PageSize: ue.PageSize,
		Reserved: ue.Reserved,
	}
	var updated int64
	for _, w := range work {
		rowIDConstraint := rowIDConflict(ctx, ue.Tx, ue.Table, w.newRowID, &w.rowID, ue.ConflictAction)
		if rowIDConstraint.Err != nil {
			switch rowIDConstraint.Err.Action {
			case ConflictIgnore:
				continue
			case ConflictReplace:
				if err := deleteRowsForReplace(ctx, ue.Tx, ue.Table, rowIDConstraint.ConflictingRowIDs, ue.PageSize, ue.Reserved, ue.Catalog, ue.FK); err != nil {
					return ExecResult{RowsAffected: updated}, err
				}
			default:
				return ExecResult{RowsAffected: updated}, rowIDConstraint.Err
			}
		}
		constraint := validateRowConstraints(ctx, ue.Tx, ue.Table, w.newVals, ue.ConflictAction, w.rowID, ue.Params)
		if constraint.Err != nil {
			switch constraint.Err.Action {
			case ConflictIgnore:
				continue
			case ConflictReplace:
				if err := deleteRowsForReplace(ctx, ue.Tx, ue.Table, constraint.ConflictingRowIDs, ue.PageSize, ue.Reserved, ue.Catalog, ue.FK); err != nil {
					return ExecResult{}, err
				}
			default:
				return ExecResult{RowsAffected: updated}, constraint.Err
			}
		}
		if hasForeignKeyRefs(ue.Table) {
			if err := checkFKReferences(ctx, ue.Tx, ue.Catalog, ue.Table, w.newVals, ue.FK); err != nil {
				return ExecResult{RowsAffected: updated}, err
			}
		}
		// BEFORE UPDATE triggers fire before the row is written;
		// RAISE(IGNORE) skips the row entirely.
		if len(ue.Triggers) > 0 && (ue.RecursiveTriggers || !containsFoldName(ue.TriggerTables, ue.Table.Name)) {
			before := selectTriggers(ue.Triggers, ast.TriggerBefore, ast.TriggerUpdate, ue.updateColumnNames())
			if len(before) > 0 {
				changes, err := fireTriggers(ctx, ue.Tx, ue.Catalog, ue.Table, before,
					triggerRowRefs{oldVals: w.oldVals, newVals: w.newVals}, w.newRowID, ue.Params, ue.PageSize, ue.Reserved, ue.TriggerTables, ue.TriggerDepth, ue.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						continue
					}
					return ExecResult{RowsAffected: updated}, err
				}
				_ = changes
			}
		}
		// Remove old secondary-index entries.
		for _, idx := range ue.Table.Indexes {
			includes, err := indexIncludesRow(ue.Table, idx, w.oldVals, ue.Params)
			if err != nil {
				return ExecResult{}, err
			}
			if !includes {
				continue
			}
			id := &btree.IndexDeleter{
				Tx:       ue.Tx,
				RootPage: pager.PageNo(idx.RootPage),
				PageSize: ue.PageSize,
				Reserved: ue.Reserved,
				KeySpecs: indexKeySpecs(ue.Table, idx),
			}
			if err := id.Delete(ctx, buildIndexKeyRecord(ue.Table, idx, w.oldVals, w.rowID)); err != nil {
				return ExecResult{}, err
			}
		}
		if err := deleter.Delete(ctx, w.rowID); err != nil {
			return ExecResult{}, err
		}
		payload := encodeTableRecord(ue.Table, w.newVals)
		if err := inserter.Insert(ctx, w.newRowID, payload); err != nil {
			return ExecResult{}, err
		}
		// Insert new secondary-index entries.
		for _, idx := range ue.Table.Indexes {
			includes, err := indexIncludesRow(ue.Table, idx, w.newVals, ue.Params)
			if err != nil {
				return ExecResult{}, err
			}
			if !includes {
				continue
			}
			ii := &btree.IndexInserter{
				Tx:       ue.Tx,
				RootPage: pager.PageNo(idx.RootPage),
				PageSize: ue.PageSize,
				Reserved: ue.Reserved,
				Unique:   idx.Unique,
				KeySpecs: indexKeySpecs(ue.Table, idx),
			}
			if err := ii.Insert(ctx, buildIndexKeyRecord(ue.Table, idx, w.newVals, w.newRowID)); err != nil {
				return ExecResult{}, err
			}
		}
		if ue.FK.Enabled && ue.Catalog != nil {
			if err := onParentUpdate(ctx, ue.Tx, ue.Catalog, ue.Table, w.oldVals, w.newVals, ue.PageSize, ue.Reserved, ue.FK); err != nil {
				return ExecResult{RowsAffected: updated}, err
			}
		}
		updated++
		// AFTER UPDATE triggers.
		if len(ue.Triggers) > 0 && (ue.RecursiveTriggers || !containsFoldName(ue.TriggerTables, ue.Table.Name)) {
			after := selectTriggers(ue.Triggers, ast.TriggerAfter, ast.TriggerUpdate, ue.updateColumnNames())
			if len(after) > 0 {
				changes, err := fireTriggers(ctx, ue.Tx, ue.Catalog, ue.Table, after,
					triggerRowRefs{oldVals: w.oldVals, newVals: w.newVals}, w.newRowID, ue.Params, ue.PageSize, ue.Reserved, ue.TriggerTables, ue.TriggerDepth, ue.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						return ExecResult{RowsAffected: updated}, nil
					}
					return ExecResult{RowsAffected: updated}, err
				}
				updated += changes
			}
		}
	}
	return ExecResult{RowsAffected: updated}, nil
}

// RunJoin executes UPDATE ... FROM: it streams the joined rows, filters
// by Where, computes the new target values from Sets (evaluated against
// the full joined row), and writes them back with applyWork.
func (ue *UpdateExec) RunJoin(ctx context.Context) (ExecResult, error) {
	if ue.Tx == nil || ue.Table == nil || ue.Join == nil {
		return ExecResult{}, errors.New("exec: nil tx, table or join")
	}
	if err := ue.Join.Open(ctx); err != nil {
		return ExecResult{}, err
	}
	defer ue.Join.Close(ctx)
	var work []updateWorkItem
	for {
		joined, err := ue.Join.Next(ctx)
		if err != nil {
			return ExecResult{}, err
		}
		if joined == nil {
			break
		}
		matches := true
		if ue.Where != nil {
			v, err := ue.Where(joined, ue.Params)
			if err != nil {
				return ExecResult{}, err
			}
			matches = (v.Kind != format.ValueNull) && isTruthy(v)
		}
		if !matches {
			continue
		}
		oldVals := CloneValues(joined.Values[ue.TargetOffset : ue.TargetOffset+len(ue.Table.Columns)])
		newVals := CloneValues(oldVals)
		for _, s := range ue.Sets {
			nv, err := s.Eval(joined, ue.Params)
			if err != nil {
				return ExecResult{}, err
			}
			newVals[s.ColIdx] = applyAffinity(nv, ue.Table.Columns[s.ColIdx].Affinity)
		}
		if err := applyNotNullReplace(ue.Table, newVals, ue.ConflictAction, ue.Params); err != nil {
			return ExecResult{}, err
		}
		if err := computeGeneratedColumns(ue.Table, newVals, ue.Params); err != nil {
			return ExecResult{}, err
		}
		if err := validateStrictTable(ue.Table, newVals); err != nil {
			return ExecResult{}, err
		}
		newRowID := int64(0)
		if ue.TargetRowIDSlot >= 0 && ue.TargetRowIDSlot < len(joined.Values) {
			rv := joined.Values[ue.TargetRowIDSlot]
			if rv.Kind == format.ValueInt {
				newRowID = rv.Int
			}
		}
		work = append(work, updateWorkItem{rowID: newRowID, newRowID: newRowID, oldVals: oldVals, newVals: newVals})
	}
	return ue.applyWork(ctx, work)
}

func (ue *UpdateExec) runWithoutRowID(ctx context.Context) (ExecResult, error) {
	cur := btree.NewIndexCursor(ue.Tx.AsReader(), pager.PageNo(ue.Table.RootPage))
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return ExecResult{}, err
	}
	type todo struct {
		oldVals []format.Value
		newVals []format.Value
	}
	var work []todo
	for cur.Valid() {
		rowVals, err := decodeWithoutRowIDRecord(ue.Table, cur.Key())
		if err != nil {
			cur.Close()
			return ExecResult{}, err
		}
		row := &Row{Values: rowVals}
		matches := true
		if ue.Where != nil {
			v, err := ue.Where(row, ue.Params)
			if err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			matches = v.Kind != format.ValueNull && isTruthy(v)
		}
		if matches {
			oldVals := CloneValues(rowVals)
			newVals := CloneValues(rowVals)
			for _, s := range ue.Sets {
				nv, err := s.Eval(row, ue.Params)
				if err != nil {
					cur.Close()
					return ExecResult{}, err
				}
				newVals[s.ColIdx] = applyAffinity(nv, ue.Table.Columns[s.ColIdx].Affinity)
			}
			if err := applyNotNullReplace(ue.Table, newVals, ue.ConflictAction, ue.Params); err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			if err := computeGeneratedColumns(ue.Table, newVals, ue.Params); err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			if err := validateStrictTable(ue.Table, newVals); err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			if err := rejectWithoutRowIDNullPrimaryKey(ue.Table, newVals); err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			work = append(work, todo{oldVals: oldVals, newVals: newVals})
		}
		if err := cur.Next(ctx); err != nil {
			cur.Close()
			return ExecResult{}, err
		}
	}
	cur.Close()

	pkOrdinals, err := withoutRowIDPrimaryKeyOrdinals(ue.Table)
	if err != nil {
		return ExecResult{}, err
	}
	primary := &btree.IndexInserter{
		Tx:         ue.Tx,
		RootPage:   pager.PageNo(ue.Table.RootPage),
		PageSize:   ue.PageSize,
		Reserved:   ue.Reserved,
		Unique:     true,
		UniqueCols: len(pkOrdinals),
		KeySpecs:   withoutRowIDKeySpecs(ue.Table),
	}
	var updated int64
	for _, w := range work {
		oldPK, err := primaryKeyValues(ue.Table, w.oldVals)
		if err != nil {
			return ExecResult{}, err
		}
		constraint := validateRowConstraintsEx(ctx, ue.Tx, ue.Table, w.newVals, ue.ConflictAction, 0, oldPK, ue.Params)
		if constraint.Err != nil {
			switch constraint.Err.Action {
			case ConflictIgnore:
				continue
			default:
				return ExecResult{RowsAffected: updated}, constraint.Err
			}
		}
		if hasForeignKeyRefs(ue.Table) {
			if err := checkFKReferences(ctx, ue.Tx, ue.Catalog, ue.Table, w.newVals, ue.FK); err != nil {
				return ExecResult{RowsAffected: updated}, err
			}
		}
		for _, idx := range ue.Table.Indexes {
			includes, err := indexIncludesRow(ue.Table, idx, w.oldVals, ue.Params)
			if err != nil {
				return ExecResult{}, err
			}
			if !includes {
				continue
			}
			if err := (&btree.IndexDeleter{Tx: ue.Tx, RootPage: pager.PageNo(idx.RootPage), PageSize: ue.PageSize, Reserved: ue.Reserved, KeySpecs: indexKeySpecs(ue.Table, idx)}).
				Delete(ctx, buildIndexKeyRecord(ue.Table, idx, w.oldVals, 0)); err != nil {
				return ExecResult{}, err
			}
		}
		oldPayload, err := encodeWithoutRowIDRecord(ue.Table, w.oldVals)
		if err != nil {
			return ExecResult{}, err
		}
		if err := (&btree.IndexDeleter{Tx: ue.Tx, RootPage: pager.PageNo(ue.Table.RootPage), PageSize: ue.PageSize, Reserved: ue.Reserved, KeySpecs: withoutRowIDKeySpecs(ue.Table)}).
			Delete(ctx, oldPayload); err != nil {
			return ExecResult{}, err
		}
		newPayload, err := encodeWithoutRowIDRecord(ue.Table, w.newVals)
		if err != nil {
			return ExecResult{}, err
		}
		if err := primary.Insert(ctx, newPayload); err != nil {
			if errors.Is(err, btree.ErrIndexUniqueViolation) {
				return ExecResult{RowsAffected: updated}, newConflictError(
					normalizeConflictAction(ue.ConflictAction, ""),
					errs.ConstraintPrimaryKey,
					fmt.Sprintf("UNIQUE constraint failed: %s", withoutRowIDConflictName(ue.Table, pkOrdinals)),
				)
			}
			return ExecResult{}, err
		}
		for _, idx := range ue.Table.Indexes {
			includes, err := indexIncludesRow(ue.Table, idx, w.newVals, ue.Params)
			if err != nil {
				return ExecResult{}, err
			}
			if !includes {
				continue
			}
			uniqueCols := 0
			if idx.Unique {
				uniqueCols = len(idx.Columns)
			}
			ii := &btree.IndexInserter{
				Tx: ue.Tx, RootPage: pager.PageNo(idx.RootPage),
				PageSize: ue.PageSize, Reserved: ue.Reserved,
				Unique: idx.Unique, UniqueCols: uniqueCols,
				KeySpecs: indexKeySpecs(ue.Table, idx),
			}
			if err := ii.Insert(ctx, buildIndexKeyRecord(ue.Table, idx, w.newVals, 0)); err != nil {
				return ExecResult{}, err
			}
		}
		if ue.FK.Enabled && ue.Catalog != nil {
			if err := onParentUpdate(ctx, ue.Tx, ue.Catalog, ue.Table, w.oldVals, w.newVals, ue.PageSize, ue.Reserved, ue.FK); err != nil {
				return ExecResult{RowsAffected: updated}, err
			}
		}
		updated++
		// AFTER UPDATE triggers.
		if len(ue.Triggers) > 0 && (ue.RecursiveTriggers || !containsFoldName(ue.TriggerTables, ue.Table.Name)) {
			after := selectTriggers(ue.Triggers, ast.TriggerAfter, ast.TriggerUpdate, ue.updateColumnNames())
			if len(after) > 0 {
				changes, err := fireTriggers(ctx, ue.Tx, ue.Catalog, ue.Table, after,
					triggerRowRefs{oldVals: w.oldVals, newVals: w.newVals}, 0, ue.Params, ue.PageSize, ue.Reserved, ue.TriggerTables, ue.TriggerDepth, ue.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						return ExecResult{RowsAffected: updated}, nil
					}
					return ExecResult{RowsAffected: updated}, err
				}
				updated += changes
			}
		}
	}
	return ExecResult{RowsAffected: updated}, nil
}

// ---- DDL: CREATE / DROP TABLE -------------------------------------------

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
		for schema.Valid() {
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

	if err := refreshLargestRootPage(ctx, ce.Tx, ce.SchemaRoot, ce.PageSize, ce.Reserved); err != nil {
		return ExecResult{}, err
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
		switch strings.ToUpper(strings.TrimSpace(column.Type)) {
		case "INT", "INTEGER", "REAL", "TEXT", "BLOB", "ANY":
		default:
			return errs.New(errs.ConstraintDataType, fmt.Sprintf("unknown datatype for %s: %s", column.Name, column.Type))
		}
	}
	return nil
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
	var visit func(int) error
	visit = func(i int) error {
		if statement.Cols[i].Generated == nil {
			return nil
		}
		if state[i] == 1 {
			return fmt.Errorf("generated column cycle involving %s", statement.Cols[i].Name)
		}
		if state[i] == 2 {
			return nil
		}
		state[i] = 1
		for dependency := range generatedDependenciesByName(statement.Cols[i].Generated, columns) {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		state[i] = 2
		return nil
	}
	for i := range statement.Cols {
		if err := visit(i); err != nil {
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
	var walk func(ast.Expr) bool
	walk = func(expr ast.Expr) bool {
		switch node := expr.(type) {
		case *ast.ColumnRef:
			switch strings.ToLower(node.Column) {
			case "rowid", "_rowid_", "oid":
				return true
			}
		case *ast.BinaryOp:
			return walk(node.Left) || walk(node.Right)
		case *ast.UnaryOp:
			return walk(node.Expr)
		case *ast.IsNullExpr:
			return walk(node.Expr)
		case *ast.IsDistinctFromExpr:
			return walk(node.Left) || walk(node.Right)
		case *ast.InListExpr:
			if walk(node.Expr) {
				return true
			}
			for _, value := range node.Values {
				if walk(value) {
					return true
				}
			}
		case *ast.BetweenExpr:
			return walk(node.Expr) || walk(node.Lower) || walk(node.Upper)
		case *ast.LikeExpr:
			return walk(node.Expr) || walk(node.Pattern)
		case *ast.ParenExpr:
			return walk(node.Expr)
		case *ast.FuncCall:
			for _, arg := range node.Args {
				if walk(arg) {
					return true
				}
			}
		}
		return false
	}
	return walk(expression)
}

func generatedDependenciesByName(expression ast.Expr, columns map[string]int) map[int]struct{} {
	deps := make(map[int]struct{})
	var walk func(ast.Expr)
	walk = func(expr ast.Expr) {
		switch node := expr.(type) {
		case *ast.ColumnRef:
			if index, ok := columns[strings.ToLower(node.Column)]; ok {
				deps[index] = struct{}{}
			}
		case *ast.BinaryOp:
			walk(node.Left)
			walk(node.Right)
		case *ast.UnaryOp:
			walk(node.Expr)
		case *ast.IsNullExpr:
			walk(node.Expr)
		case *ast.IsDistinctFromExpr:
			walk(node.Left)
			walk(node.Right)
		case *ast.InListExpr:
			walk(node.Expr)
			for _, value := range node.Values {
				walk(value)
			}
		case *ast.BetweenExpr:
			walk(node.Expr)
			walk(node.Lower)
			walk(node.Upper)
		case *ast.LikeExpr:
			walk(node.Expr)
			walk(node.Pattern)
		case *ast.ParenExpr:
			walk(node.Expr)
		case *ast.FuncCall:
			for _, arg := range node.Args {
				walk(arg)
			}
		}
	}
	walk(expression)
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
			if err := inserter.Insert(ctx, buildIndexKeyRecordCols(table, spec.columns, spec.keys, rowVals, 0)); err != nil {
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
			if err := inserter.Insert(ctx, buildIndexKeyRecordCols(table, spec.columns, spec.keys, row.Values, cur.RowID())); err != nil {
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
	de.Catalog.RemoveTable(de.Stmt.Name)
	return ExecResult{SchemaChanged: true}, nil
}

// DropIndexExec removes an explicit CREATE INDEX definition. As with DROP
// TABLE, its b-tree root remains reclaimable by a future VACUUM; removing the
// sqlite_schema row and catalog entry makes it unreachable immediately.
type DropIndexExec struct {
	Tx         *pager.Tx
	Catalog    Catalog
	SchemaRoot pager.PageNo
	PageSize   uint32
	Reserved   uint32
	Stmt       *ast.DropIndexStmt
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

func (de *DropIndexExec) Run(ctx context.Context) (ExecResult, error) {
	if de.Tx == nil || de.Stmt == nil {
		return ExecResult{}, errors.New("exec: nil tx or DROP INDEX statement")
	}
	var found *analyzer.Index
	for _, table := range de.Catalog.Tables() {
		for _, index := range table.Indexes {
			if strings.EqualFold(index.Name, de.Stmt.Name) {
				found = index
				break
			}
		}
		if found != nil {
			break
		}
	}
	if found == nil {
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
		return ExecResult{}, fmt.Errorf("exec: index %q not found", de.Stmt.Name)
	}
	if found.Origin != "" && found.Origin != "c" {
		return ExecResult{}, fmt.Errorf("exec: cannot drop implicit index %q", de.Stmt.Name)
	}

	cur := btree.NewTableCursor(de.Tx.AsReader(), de.SchemaRoot)
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return ExecResult{}, err
	}
	var rowID int64
	for cur.Valid() {
		row, err := decodeRow(cur.Payload(), 5)
		if err != nil {
			return ExecResult{}, err
		}
		if row.Values[0].Kind == format.ValueText && strings.EqualFold(string(row.Values[0].Bytes), "index") &&
			row.Values[1].Kind == format.ValueText && strings.EqualFold(string(row.Values[1].Bytes), de.Stmt.Name) {
			rowID = cur.RowID()
			break
		}
		if err := cur.Next(ctx); err != nil {
			return ExecResult{}, err
		}
	}
	if rowID == 0 {
		return ExecResult{}, fmt.Errorf("exec: sqlite_schema row for index %q not found", de.Stmt.Name)
	}
	if err := (&btree.Deleter{Tx: de.Tx, RootPage: de.SchemaRoot, PageSize: de.PageSize, Reserved: de.Reserved}).Delete(ctx, rowID); err != nil {
		return ExecResult{}, err
	}
	// Reclaim the index tree's pages through the freelist.
	if err := freeTreePages(ctx, de.Tx, pager.PageNo(found.RootPage)); err != nil {
		return ExecResult{}, err
	}
	if err := refreshLargestRootPage(ctx, de.Tx, de.SchemaRoot, de.PageSize, de.Reserved); err != nil {
		return ExecResult{}, err
	}
	de.Catalog.RemoveIndex(found.Name)
	return ExecResult{SchemaChanged: true}, nil
}

// ---- DDL: CREATE INDEX --------------------------------------------------

// CreateIndexExec handles CREATE INDEX. It:
//
//  1. Verifies the target table exists and there is no existing index of
//     the same name.
//  2. Allocates a new empty LeafIndex root page.
//  3. Full-scans the table, inserting one index record per row.
//  4. Inserts a sqlite_schema row describing the new index.
//  5. Attaches the analyzer.Index to the in-memory catalog so subsequent
//     DML in the same connection maintains it.
//
// UNIQUE flag is honoured both while backfilling the new b-tree and during
// later mutation validation through the attached analyzer.Index metadata.
type CreateIndexExec struct {
	Tx          *pager.Tx
	Catalog     Catalog
	Table       *analyzer.Table
	ColOrdinals []int
	Keys        []ast.IndexKey
	SchemaRoot  pager.PageNo
	PageSize    uint32
	Reserved    uint32
	Stmt        *ast.CreateIndexStmt
}

func (ce *CreateIndexExec) Run(ctx context.Context) (ExecResult, error) {
	if ce.Tx == nil || ce.Table == nil {
		return ExecResult{}, errors.New("exec: nil tx or table")
	}

	// sqlite_schema owns a single namespace for tables, indexes, views and
	// triggers. Check it directly rather than only the in-memory index list.
	schema := btree.NewTableCursor(ce.Tx.AsReader(), ce.SchemaRoot)
	if err := schema.First(ctx); err != nil {
		schema.Close()
		return ExecResult{}, err
	}
	for schema.Valid() {
		row, err := decodeRow(schema.Payload(), 5)
		if err != nil {
			schema.Close()
			return ExecResult{}, err
		}
		if len(row.Values) >= 2 && row.Values[0].Kind == format.ValueText && row.Values[1].Kind == format.ValueText &&
			strings.EqualFold(string(row.Values[1].Bytes), ce.Stmt.Name) {
			schema.Close()
			if strings.EqualFold(string(row.Values[0].Bytes), "index") && ce.Stmt.IfNotExists {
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

	// Allocate a fresh LeafIndex root.
	rootPgno, rawRoot, err := ce.Tx.Allocate(ctx)
	if err != nil {
		return ExecResult{}, err
	}
	if _, err := format.NewLeafPage(format.LeafIndex, rawRoot, uint32(rootPgno)); err != nil {
		return ExecResult{}, err
	}
	if err := ce.Tx.PtrmapSet(ctx, rootPgno, pager.PtrmapRootPage, 0); err != nil {
		return ExecResult{}, err
	}

	// Full-scan the table and populate the index.
	uniqueCols := 0
	if ce.Stmt.Unique {
		uniqueCols = len(ce.ColOrdinals)
	}
	inserter := &btree.IndexInserter{
		Tx:         ce.Tx,
		RootPage:   rootPgno,
		PageSize:   ce.PageSize,
		Reserved:   ce.Reserved,
		Unique:     ce.Stmt.Unique,
		UniqueCols: uniqueCols,
		KeySpecs:   indexKeySpecsFromColumns(ce.Table, ce.ColOrdinals, ce.Keys),
	}
	if ce.Table.WithoutRowID {
		idxCur := btree.NewIndexCursor(ce.Tx.AsReader(), pager.PageNo(ce.Table.RootPage))
		if err := idxCur.First(ctx); err != nil {
			idxCur.Close()
			return ExecResult{}, err
		}
		for idxCur.Valid() {
			rowVals, err := decodeWithoutRowIDRecord(ce.Table, idxCur.Key())
			if err != nil {
				idxCur.Close()
				return ExecResult{}, err
			}
			includes, err := indexIncludesRow(ce.Table, &analyzer.Index{Where: ce.Stmt.Where}, rowVals, nil)
			if err != nil {
				idxCur.Close()
				return ExecResult{}, err
			}
			if includes {
				if err := inserter.Insert(ctx, buildIndexKeyRecordCols(ce.Table, ce.ColOrdinals, ce.Keys, rowVals, 0)); err != nil {
					idxCur.Close()
					return ExecResult{}, err
				}
			}
			if err := idxCur.Next(ctx); err != nil {
				idxCur.Close()
				return ExecResult{}, err
			}
		}
		idxCur.Close()
	} else {
		cur := btree.NewTableCursor(ce.Tx.AsReader(), pager.PageNo(ce.Table.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return ExecResult{}, err
		}
		for cur.Valid() {
			row, err := decodeTableRow(cur.Payload(), ce.Table, cur.RowID())
			if err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			includes, err := indexIncludesRow(ce.Table, &analyzer.Index{Where: ce.Stmt.Where}, row.Values, nil)
			if err != nil {
				cur.Close()
				return ExecResult{}, err
			}
			if includes {
				err := inserter.Insert(ctx, buildIndexKeyRecordCols(ce.Table, ce.ColOrdinals, ce.Keys, row.Values, cur.RowID()))
				if err != nil {
					cur.Close()
					return ExecResult{}, err
				}
			}
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return ExecResult{}, err
			}
		}
		cur.Close()
	}

	// Insert sqlite_schema row: (type='index', name, tbl_name=table,
	// rootpage, sql).
	values := []format.Value{
		{Kind: format.ValueText, Bytes: []byte("index")},
		{Kind: format.ValueText, Bytes: []byte(ce.Stmt.Name)},
		{Kind: format.ValueText, Bytes: []byte(ce.Stmt.Table)},
		{Kind: format.ValueInt, Int: int64(rootPgno)},
		{Kind: format.ValueText, Bytes: []byte(ce.Stmt.SQL)},
	}
	payload := encodeRecord(values)
	schemaInserter := &btree.SplittingInserter{
		Tx:       ce.Tx,
		RootPage: ce.SchemaRoot,
		PageSize: ce.PageSize,
		Reserved: ce.Reserved,
	}
	maxRow := int64(0)
	{
		sc := btree.NewTableCursor(ce.Tx.AsReader(), ce.SchemaRoot)
		if err := sc.First(ctx); err != nil {
			sc.Close()
			return ExecResult{}, err
		}
		for sc.Valid() {
			if sc.RowID() > maxRow {
				maxRow = sc.RowID()
			}
			if err := sc.Next(ctx); err != nil {
				sc.Close()
				return ExecResult{}, err
			}
		}
		sc.Close()
	}
	if err := schemaInserter.Insert(ctx, maxRow+1, payload); err != nil {
		return ExecResult{}, err
	}

	// Register on the in-memory catalog.
	ce.Catalog.AttachIndex(&analyzer.Index{
		Name:     ce.Stmt.Name,
		Table:    ce.Table.Name,
		Columns:  append([]int(nil), ce.ColOrdinals...),
		Keys:     append([]ast.IndexKey(nil), ce.Keys...),
		Where:    ce.Stmt.Where,
		RootPage: uint32(rootPgno),
		Unique:   ce.Stmt.Unique,
	})
	if err := refreshLargestRootPage(ctx, ce.Tx, ce.SchemaRoot, ce.PageSize, ce.Reserved); err != nil {
		return ExecResult{}, err
	}
	return ExecResult{SchemaChanged: true}, nil
}

// buildIndexKeyRecord constructs the SQLite record payload for a
// secondary-index entry: indexed columns / expressions followed by the rowid
// (rowid tables) or the WITHOUT ROWID primary-key suffix.
func buildIndexKeyRecord(table *analyzer.Table, index *analyzer.Index, rowValues []format.Value, rowID int64) []byte {
	if index == nil {
		return format.EncodeRecord(nil)
	}
	payload, err := buildSecondaryIndexKeyRecord(table, index.Columns, index.Keys, rowValues, rowID, nil)
	if err != nil {
		return format.EncodeRecord(nil)
	}
	return payload
}

// buildIndexKeyRecordCols is used when only column ordinals are available
// (autoindex creation before an analyzer.Index exists).
func buildIndexKeyRecordCols(table *analyzer.Table, colOrdinals []int, keys []ast.IndexKey, rowValues []format.Value, rowID int64) []byte {
	payload, err := buildSecondaryIndexKeyRecord(table, colOrdinals, keys, rowValues, rowID, nil)
	if err != nil {
		return format.EncodeRecord(nil)
	}
	return payload
}

// ---- DDL: CREATE TRIGGER ------------------------------------------------

// CreateTriggerExec inserts a row into sqlite_schema for a CREATE TRIGGER
// statement. Only AFTER INSERT triggers are currently supported.
type CreateTriggerExec struct {
	Tx         *pager.Tx
	Catalog    Catalog
	SchemaRoot pager.PageNo
	PageSize   uint32
	Reserved   uint32
	Stmt       *ast.CreateTriggerStmt
}

func (te *CreateTriggerExec) Run(ctx context.Context) (ExecResult, error) {
	// Simplified sql text; the parser doesn't provide sourceSlice for triggers.
	values := []format.Value{
		{Kind: format.ValueText, Bytes: []byte("trigger")},
		{Kind: format.ValueText, Bytes: []byte(te.Stmt.Name)},
		{Kind: format.ValueText, Bytes: []byte(te.Stmt.Table)},
		{Kind: format.ValueInt, Int: 0},
		{Kind: format.ValueText, Bytes: []byte(te.Stmt.SQL)},
	}
	payload := encodeRecord(values)

	maxRow := int64(0)
	sc := btree.NewTableCursor(te.Tx.AsReader(), te.SchemaRoot)
	if err := sc.First(ctx); err != nil {
		sc.Close()
		return ExecResult{}, err
	}
	for sc.Valid() {
		row, err := decodeRow(sc.Payload(), 5)
		if err != nil {
			sc.Close()
			return ExecResult{}, err
		}
		if len(row.Values) >= 2 && row.Values[0].Kind == format.ValueText && row.Values[1].Kind == format.ValueText && strings.EqualFold(string(row.Values[1].Bytes), te.Stmt.Name) {
			sc.Close()
			if strings.EqualFold(string(row.Values[0].Bytes), "trigger") && te.Stmt.IfNotExists {
				return ExecResult{}, nil
			}
			return ExecResult{}, fmt.Errorf("exec: object %q already exists", te.Stmt.Name)
		}
		if sc.RowID() > maxRow {
			maxRow = sc.RowID()
		}
		if err := sc.Next(ctx); err != nil {
			sc.Close()
			return ExecResult{}, err
		}
	}
	sc.Close()

	ins := &btree.SplittingInserter{
		Tx: te.Tx, RootPage: te.SchemaRoot,
		PageSize: te.PageSize, Reserved: te.Reserved,
	}
	if err := ins.Insert(ctx, maxRow+1, payload); err != nil {
		return ExecResult{}, err
	}
	// Register trigger in-memory so subsequent INSERTs in the same tx see it.
	te.Catalog.AddTrigger(&analyzer.TriggerInfo{
		Name:  te.Stmt.Name,
		Table: te.Stmt.Table,
		Stmt:  te.Stmt,
	})
	return ExecResult{SchemaChanged: true}, nil
}

// ---- DDL: CREATE VIEW ---------------------------------------------------

// CreateViewExec inserts a row into sqlite_schema for a CREATE VIEW
// statement.
type CreateViewExec struct {
	Tx         *pager.Tx
	Catalog    Catalog
	SchemaRoot pager.PageNo
	PageSize   uint32
	Reserved   uint32
	Stmt       *ast.CreateViewStmt
}

func (ve *CreateViewExec) Run(ctx context.Context) (ExecResult, error) {
	// TEMP views are connection-scoped: they live in the catalog only and
	// are never persisted to sqlite_schema (SQLite temp-schema semantics).
	if ve.Stmt.Temp {
		if ve.Catalog.HasTempView(ve.Stmt.Name) {
			if ve.Stmt.IfNotExists {
				return ExecResult{}, nil
			}
			return ExecResult{}, fmt.Errorf("exec: object %q already exists", ve.Stmt.Name)
		}
		ve.Catalog.AddTempView(&analyzer.View{
			Name:    ve.Stmt.Name,
			Columns: ve.Stmt.Columns,
			SQL:     ve.Stmt.SQL,
			Stmt:    ve.Stmt.Query,
		})
		return ExecResult{SchemaChanged: true}, nil
	}
	values := []format.Value{
		{Kind: format.ValueText, Bytes: []byte("view")},
		{Kind: format.ValueText, Bytes: []byte(ve.Stmt.Name)},
		{Kind: format.ValueText, Bytes: []byte(ve.Stmt.Name)},
		{Kind: format.ValueInt, Int: 0}, // rootpage 0 for views
		{Kind: format.ValueText, Bytes: []byte(ve.Stmt.SQL)},
	}
	payload := encodeRecord(values)

	maxRow := int64(0)
	sc := btree.NewTableCursor(ve.Tx.AsReader(), ve.SchemaRoot)
	if err := sc.First(ctx); err != nil {
		sc.Close()
		return ExecResult{}, err
	}
	for sc.Valid() {
		row, err := decodeRow(sc.Payload(), 5)
		if err != nil {
			sc.Close()
			return ExecResult{}, err
		}
		if len(row.Values) >= 2 && row.Values[0].Kind == format.ValueText && row.Values[1].Kind == format.ValueText && strings.EqualFold(string(row.Values[1].Bytes), ve.Stmt.Name) {
			sc.Close()
			if strings.EqualFold(string(row.Values[0].Bytes), "view") && ve.Stmt.IfNotExists {
				return ExecResult{}, nil
			}
			return ExecResult{}, fmt.Errorf("exec: object %q already exists", ve.Stmt.Name)
		}
		if sc.RowID() > maxRow {
			maxRow = sc.RowID()
		}
		if err := sc.Next(ctx); err != nil {
			sc.Close()
			return ExecResult{}, err
		}
	}
	sc.Close()

	ins := &btree.SplittingInserter{
		Tx: ve.Tx, RootPage: ve.SchemaRoot,
		PageSize: ve.PageSize, Reserved: ve.Reserved,
	}
	if err := ins.Insert(ctx, maxRow+1, payload); err != nil {
		return ExecResult{}, err
	}
	return ExecResult{SchemaChanged: true}, nil
}

// ---- DDL: ALTER TABLE ---------------------------------------------------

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

	oldRow, rowID, err := ae.findSchemaRow(ctx, ae.Stmt.Name)
	if err != nil {
		return ExecResult{}, err
	}
	if oldRow == nil {
		return ExecResult{}, fmt.Errorf("exec: sqlite_schema row for table %q not found", ae.Stmt.Name)
	}

	switch ae.Stmt.Action {
	case ast.AlterRenameTo:
		return ae.alterRenameTo(ctx, tbl, oldRow, rowID)
	case ast.AlterRenameColumn:
		return ae.alterRenameColumn(ctx, tbl, oldRow, rowID)
	case ast.AlterDropColumn:
		return ae.alterDropColumn(ctx, tbl, oldRow, rowID)
	case ast.AlterAddColumn:
		return ae.alterAddColumn(ctx, tbl, oldRow, rowID)
	case ast.AlterAddConstraint:
		return ae.alterAddConstraint(ctx, tbl, oldRow, rowID)
	case ast.AlterDropConstraint:
		return ae.alterDropConstraint(ctx, tbl, oldRow, rowID)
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

func (ae *AlterTableExec) alterRenameTo(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64) (ExecResult, error) {
	newName := ae.Stmt.NewName
	if strings.EqualFold(newName, tbl.Name) {
		return ExecResult{SchemaChanged: true}, nil // no-op rename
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
				if rewrittenSQL != sql || (schemaRowType(&rows[i]) == "trigger" && strings.EqualFold(schemaRowTblName(&rows[i]), tbl.Name)) {
					rewritten = make([]format.Value, len(rows[i].values))
					copy(rewritten, rows[i].values)
					rewritten[4] = format.Value{Kind: format.ValueText, Bytes: []byte(rewrittenSQL)}
					// Triggers are registered under their target table's
					// name (sqlite_schema.tbl_name), which must follow the
					// rename so the trigger keeps firing.
					if schemaRowType(&rows[i]) == "trigger" {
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
	ae.Catalog.RemoveTable(tbl.Name)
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
			if strings.EqualFold(trigger.Table, tbl.Name) {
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
			values := make([]format.Value, len(row.Values))
			copy(values, row.Values)
			values[0] = format.Value{Kind: format.ValueText, Bytes: []byte(newName)}
			return ae.replaceSchemaRow(ctx, cur.RowID(), values)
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
		return shim.Views()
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

func (ae *AlterTableExec) alterRenameColumn(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64) (ExecResult, error) {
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
	if strings.EqualFold(oldName, newName) {
		return ExecResult{SchemaChanged: true}, nil // no-op rename
	}
	for i, column := range tbl.Columns {
		if i != colIdx && strings.EqualFold(column.Name, newName) {
			return ExecResult{}, fmt.Errorf("exec: duplicate column name: %s", newName)
		}
	}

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

	// In-memory catalog: column name, table SQL and index SQLs.
	tbl.Columns[colIdx].Name = newName
	tbl.SQL = string(newValues[4].Bytes)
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
	if i >= 0 && i < len(table.Columns) && index.Where != nil {
		return exprReferencesColumn(index.Where, table.Columns[i].Name)
	}
	return false
}

func (ae *AlterTableExec) alterDropColumn(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64) (ExecResult, error) {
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

	// Physical rebuild: rows without the dropped column, into a new root.
	newCols := make([]analyzer.Column, 0, len(tbl.Columns)-1)
	keepIdxs := make([]int, 0, len(tbl.Columns)-1)
	for i, column := range tbl.Columns {
		if i != colIdx {
			keepIdxs = append(keepIdxs, i)
			newCols = append(newCols, column)
		}
	}
	var newRoot pager.PageNo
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

	// In-memory catalog: columns, root page, SQL and index ordinals. Index
	// data is keyed by column values, so surviving indexes need only their
	// ordinal mapping updated (the driver reload resolves names on restart).
	tbl.Columns = newCols
	tbl.RootPage = uint32(newRoot)
	tbl.SQL = string(newValues[4].Bytes)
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
func (ae *AlterTableExec) rebuildRowidTableFn(ctx context.Context, tbl *analyzer.Table, newCols []analyzer.Column, keepIdxs []int, transform func([]format.Value) ([]format.Value, error)) (pager.PageNo, error) {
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
			newRow, err = transform(newRow)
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

func (ae *AlterTableExec) alterAddColumn(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64) (ExecResult, error) {
	newCol := ae.Stmt.NewCol
	for _, column := range tbl.Columns {
		if strings.EqualFold(column.Name, newCol.Name) {
			return ExecResult{}, fmt.Errorf("exec: duplicate column name: %s", newCol.Name)
		}
	}
	if newCol.PrimaryKey {
		return ExecResult{}, fmt.Errorf("exec: Cannot add a PRIMARY KEY column")
	}
	if newCol.Unique {
		return ExecResult{}, fmt.Errorf("exec: Cannot add a UNIQUE column")
	}
	if newCol.NotNull && (newCol.Default == nil || isNullLiteral(newCol.Default)) {
		return ExecResult{}, fmt.Errorf("exec: Cannot add a NOT NULL column with default value NULL")
	}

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
		oldSQL := strings.TrimSpace(string(oldRow[4].Bytes))
		// The column list closes at the last ')' (tables may carry trailing
		// keywords like WITHOUT ROWID / STRICT after it).
		if closeIdx := strings.LastIndex(oldSQL, ")"); closeIdx >= 0 {
			oldSQL = strings.TrimRight(oldSQL[:closeIdx], " \t\n\r") + ", " + defText + oldSQL[closeIdx:]
			newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(oldSQL)}
		}
	}

	// Backfill existing rows so reads observe SQLite's ADD COLUMN default
	// semantics without touching the hot read path. VIRTUAL generated
	// columns are never stored; STORED generated columns are backfilled with
	// their computed values. The table is rebuilt into a fresh root so the
	// append is atomic with the schema change.
	needBackfill := newCol.Generated == nil || newCol.GeneratedStored
	var newRoot pager.PageNo
	if needBackfill {
		evalContext := NewEvalContext(ctx, nil, nil)
		// The rewritten table includes the new column so WITHOUT ROWID
		// record encoding keeps the appended value.
		newTbl := &analyzer.Table{
			Name: tbl.Name, WithoutRowID: tbl.WithoutRowID, Strict: tbl.Strict,
			Columns: append(append([]analyzer.Column(nil), tbl.Columns...), analyzer.Column{
				Name: newCol.Name, DeclType: newCol.Type,
				Affinity: analyzer.AffinityForDeclType(newCol.Type),
			}),
		}
		backfill := func(values []format.Value) ([]format.Value, error) {
			out := make([]format.Value, len(values)+1)
			copy(out, values)
			out[len(values)] = format.Value{Kind: format.ValueNull}
			// Evaluate the default (or generated expression) for this row.
			expr := newCol.Generated
			if expr == nil {
				expr = newCol.Default
			}
			if expr == nil {
				return out, nil
			}
			row := &Row{Values: out}
			if err := resolveConstraintColumns(expr, newTbl); err != nil {
				return nil, err
			}
			evaluator, err := Compile(expr)
			if err != nil {
				return nil, err
			}
			value, err := evaluator(row, evalContext)
			if err != nil {
				return nil, err
			}
			out[len(values)] = applyAffinity(value, analyzer.AffinityForDeclType(newCol.Type))
			return out, nil
		}
		var err error
		if tbl.WithoutRowID {
			newRoot, err = ae.rebuildWithoutRowIDFn(ctx, tbl, allOrdinals(len(tbl.Columns)), newTbl.Columns, backfill)
		} else {
			newRoot, err = ae.rebuildRowidTableFn(ctx, tbl, newTbl.Columns, allOrdinals(len(tbl.Columns)), backfill)
		}
		if err != nil {
			return ExecResult{}, err
		}
	}

	if newRoot != 0 {
		newValues[3] = format.Value{Kind: format.ValueInt, Int: int64(newRoot)}
	}

	if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
		return ExecResult{}, err
	}

	// In-memory catalog.
	tbl.Columns = append(tbl.Columns, analyzer.Column{
		Name: newCol.Name, DeclType: newCol.Type,
		Affinity:  analyzer.AffinityForDeclType(newCol.Type),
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
	tbl.SQL = string(newValues[4].Bytes)
	return ExecResult{SchemaChanged: true}, nil
}

func (ae *AlterTableExec) alterAddConstraint(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64) (ExecResult, error) {
	name := ae.Stmt.ConstraintName
	for _, constraint := range tbl.Constraints {
		if strings.EqualFold(constraint.Name, name) {
			return ExecResult{}, fmt.Errorf("exec: constraint %s already exists", name)
		}
	}
	// The CHECK expression must reference only existing columns.
	if err := resolveConstraintColumns(ae.Stmt.CheckExpr, tbl); err != nil {
		return ExecResult{}, err
	}
	// Existing rows must satisfy the new constraint (SQLite validates the
	// whole table before committing the ALTER).
	evalContext := NewEvalContext(ctx, nil, nil)
	validate := func(values []format.Value) error {
		ok, err := evaluateCheck(ae.Stmt.CheckExpr, tbl, values, evalContext)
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
		err = ae.visitRowsWithoutRowID(ctx, tbl, validate)
	} else {
		err = ae.visitRowsRowid(ctx, tbl, validate)
	}
	if err != nil {
		return ExecResult{}, err
	}

	// Append the constraint clause to the CREATE TABLE text.
	newValues := make([]format.Value, len(oldRow))
	copy(newValues, oldRow)
	if oldRow[4].Kind == format.ValueText {
		oldSQL := strings.TrimSpace(string(oldRow[4].Bytes))
		if closeIdx := strings.LastIndex(oldSQL, ")"); closeIdx >= 0 {
			clause := fmt.Sprintf("CONSTRAINT %s CHECK (%s)", name, ae.Stmt.CheckRaw)
			oldSQL = strings.TrimRight(oldSQL[:closeIdx], " \t\n\r") + ", " + clause + oldSQL[closeIdx:]
			newValues[4] = format.Value{Kind: format.ValueText, Bytes: []byte(oldSQL)}
		}
	}
	if err := ae.replaceSchemaRow(ctx, rowID, newValues); err != nil {
		return ExecResult{}, err
	}
	tbl.Constraints = append(tbl.Constraints, &analyzer.TableConstraint{
		Name: name, Kind: analyzer.ConstraintCheck, Expr: ae.Stmt.CheckExpr,
	})
	tbl.SQL = string(newValues[4].Bytes)
	return ExecResult{SchemaChanged: true}, nil
}

func (ae *AlterTableExec) alterDropConstraint(ctx context.Context, tbl *analyzer.Table, oldRow []format.Value, rowID int64) (ExecResult, error) {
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
	if foundTable >= 0 {
		tbl.Constraints = append(tbl.Constraints[:foundTable], tbl.Constraints[foundTable+1:]...)
	} else {
		tbl.Columns[foundColumn].Check = nil
		tbl.Columns[foundColumn].CheckName = ""
	}
	tbl.SQL = string(newValues[4].Bytes)
	return ExecResult{SchemaChanged: true}, nil
}

// visitRowsRowid iterates every row of a rowid table, calling fn per row.
func (ae *AlterTableExec) visitRowsRowid(ctx context.Context, tbl *analyzer.Table, fn func([]format.Value) error) error {
	cur := btree.NewTableCursor(ae.Tx.AsReader(), pager.PageNo(tbl.RootPage))
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return err
	}
	defer cur.Close()
	for cur.Valid() {
		rec, _, err := format.DecodeRecord(cur.Payload())
		if err != nil {
			return err
		}
		if err := fn(rec.Values); err != nil {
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

func decodeRow(payload []byte, numCols int) (*Row, error) {
	rec, _, err := format.DecodeRecord(payload)
	if err != nil {
		return nil, err
	}
	values := rec.Values
	if len(values) < numCols {
		padded := make([]format.Value, numCols)
		copy(padded, values)
		for i := len(values); i < numCols; i++ {
			padded[i] = format.Value{Kind: format.ValueNull}
		}
		values = padded
	} else if len(values) > numCols {
		values = values[:numCols]
	}
	return &Row{Values: values}, nil
}
func parseInt(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// refreshLargestRootPage rewrites the page-1 header's largest-root-page
// field (offset 52-55) to the maximum rootpage currently present in
// sqlite_schema. SQLite maintains this field only in auto-vacuum
// databases (where it is also how the auto-vacuum flag is detected after
// the first table exists); elsewhere it stays zero.
func refreshLargestRootPage(ctx context.Context, tx *pager.Tx, schemaRoot pager.PageNo, pageSize, reserved uint32) error {
	page1, err := tx.DirtyPage(ctx, 1)
	if err != nil {
		return err
	}
	if binary.BigEndian.Uint32(page1[52:56]) == 0 {
		return nil // not an auto-vacuum database
	}
	maxRoot := uint32(1)
	// The auto-vacuum flag shares this field; even with no tables left the
	// mode value (1 full / 2 incremental) must survive so a reopen still
	// detects auto-vacuum (SQLite's decrement stops at the flag value).
	if binary.BigEndian.Uint32(page1[64:68]) != 0 {
		maxRoot = 2
	}
	cur := btree.NewTableCursor(tx.AsReader(), schemaRoot)
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		return err
	}
	for cur.Valid() {
		row, err := decodeRow(cur.Payload(), 5)
		if err != nil {
			return err
		}
		if len(row.Values) >= 4 && row.Values[0].Kind == format.ValueText &&
			(strings.EqualFold(string(row.Values[0].Bytes), "table") || strings.EqualFold(string(row.Values[0].Bytes), "index")) &&
			row.Values[3].Kind == format.ValueInt {
			root := uint32(row.Values[3].Int)
			if root > maxRoot {
				maxRoot = root
			}
		}
		if err := cur.Next(ctx); err != nil {
			return err
		}
	}
	binary.BigEndian.PutUint32(page1[52:56], maxRoot)
	return nil
}

// FixRootPageMoves rewrites sqlite_schema.rootpage after auto-vacuum
// relocated root pages: every row whose rootpage equals an old page number
// gets the new page number. Runs in its own transaction (the original one
// is already committed). Returns nil when there is nothing to fix.
func FixRootPageMoves(ctx context.Context, wp *pager.WriteablePager, schemaRoot pager.PageNo, pageSize, reserved uint32, moves map[uint32]uint32) error {
	if len(moves) == 0 {
		return nil
	}
	tx, err := wp.Begin(ctx, pager.TxWrite)
	if err != nil {
		return err
	}
	for oldPgno, newPgno := range moves {
		cur := btree.NewTableCursor(tx.AsReader(), schemaRoot)
		if err := cur.First(ctx); err != nil {
			cur.Close()
			_ = tx.Rollback()
			return err
		}
		found := false
		for cur.Valid() {
			row, err := decodeRow(cur.Payload(), 5)
			if err != nil {
				cur.Close()
				_ = tx.Rollback()
				return err
			}
			if len(row.Values) >= 4 && row.Values[3].Kind == format.ValueInt && uint32(row.Values[3].Int) == oldPgno {
				rowID := cur.RowID()
				row.Values[3] = format.Value{Kind: format.ValueInt, Int: int64(newPgno)}
				payload := encodeRecord(row.Values)
				in := &btree.SplittingInserter{
					Tx:       tx,
					RootPage: schemaRoot,
					PageSize: pageSize,
					Reserved: reserved,
				}
				deleter := &btree.Deleter{
					Tx:       tx,
					RootPage: schemaRoot,
					PageSize: pageSize,
					Reserved: reserved,
				}
				if err := deleter.Delete(ctx, rowID); err != nil {
					cur.Close()
					_ = tx.Rollback()
					return err
				}
				if err := in.Insert(ctx, rowID, payload); err != nil {
					cur.Close()
					_ = tx.Rollback()
					return err
				}
				found = true
				break
			}
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				_ = tx.Rollback()
				return err
			}
		}
		cur.Close()
		if !found {
			_ = tx.Rollback()
			return fmt.Errorf("exec: auto-vacuum moved root %d to %d but no schema row references it", oldPgno, newPgno)
		}
	}
	if err := refreshLargestRootPage(ctx, tx, schemaRoot, pageSize, reserved); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit(ctx)
}

// BuildIndexKeyRecord is the exported wrapper for buildIndexKeyRecord
// (used by the driver's REINDEX).
func BuildIndexKeyRecord(tbl *analyzer.Table, idx *analyzer.Index, vals []format.Value, rowID int64) []byte {
	return buildIndexKeyRecord(tbl, idx, vals, rowID)
}

// IndexKeySpecs is the exported wrapper for indexKeySpecs.
func IndexKeySpecs(tbl *analyzer.Table, idx *analyzer.Index) []btree.KeySpec {
	return indexKeySpecs(tbl, idx)
}

// IndexIncludesRow is the exported wrapper for indexIncludesRow.
func IndexIncludesRow(tbl *analyzer.Table, idx *analyzer.Index, vals []format.Value, params *EvalContext) (bool, error) {
	return indexIncludesRow(tbl, idx, vals, params)
}

// DecodeTableRow is the exported wrapper for decodeTableRow.
func DecodeTableRow(payload []byte, tbl *analyzer.Table, rowID int64) (*Row, error) {
	return decodeTableRow(payload, tbl, rowID)
}
