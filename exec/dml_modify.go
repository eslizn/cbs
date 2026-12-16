package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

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
	var indirect int64
	for _, v := range victims {
		// BEFORE DELETE triggers see OLD only; RAISE(IGNORE) keeps the row.
		if len(de.Triggers) > 0 && (de.RecursiveTriggers || !containsFoldName(de.TriggerTables, de.Table.Name)) {
			before := selectTriggers(de.Triggers, ast.TriggerBefore, ast.TriggerDelete, nil)
			if len(before) > 0 {
				changes, err := fireTriggers(ctx, de.Tx, de.Catalog, de.Table, before,
					triggerRowRefs{oldVals: v.vals, oldRowID: v.rowID, hasOldRowID: true}, v.rowID, de.Params, de.PageSize, de.Reserved, de.FK, de.TriggerTables, de.TriggerDepth, de.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						// BEFORE-trigger RAISE(IGNORE) keeps this row and the
						// statement continues with the next victim.
						continue
					}
					return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
				}
				indirect += changes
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
					triggerRowRefs{oldVals: v.vals, oldRowID: v.rowID, hasOldRowID: true}, v.rowID, de.Params, de.PageSize, de.Reserved, de.FK, de.TriggerTables, de.TriggerDepth, de.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, nil
					}
					return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
				}
				indirect += changes
			}
		}
	}
	return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, nil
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
	var indirect int64
	for _, vals := range victims {
		// BEFORE DELETE triggers see OLD only; RAISE(IGNORE) keeps the row.
		if len(de.Triggers) > 0 && (de.RecursiveTriggers || !containsFoldName(de.TriggerTables, de.Table.Name)) {
			before := selectTriggers(de.Triggers, ast.TriggerBefore, ast.TriggerDelete, nil)
			if len(before) > 0 {
				changes, err := fireTriggers(ctx, de.Tx, de.Catalog, de.Table, before,
					triggerRowRefs{oldVals: vals}, 0, de.Params, de.PageSize, de.Reserved, de.FK, de.TriggerTables, de.TriggerDepth, de.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						continue
					}
					return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
				}
				indirect += changes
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
					triggerRowRefs{oldVals: vals}, 0, de.Params, de.PageSize, de.Reserved, de.FK, de.TriggerTables, de.TriggerDepth, de.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, nil
					}
					return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
				}
				indirect += changes
			}
		}
	}
	return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, nil
}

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
	var indirect int64
	for _, w := range work {
		rowIDConstraint := rowIDConflict(ctx, ue.Tx, ue.Table, w.newRowID, &w.rowID, ue.ConflictAction)
		if rowIDConstraint.Err != nil {
			switch rowIDConstraint.Err.Action {
			case ConflictIgnore:
				continue
			case ConflictReplace:
				if err := deleteRowsForReplace(ctx, ue.Tx, ue.Table, rowIDConstraint.ConflictingRowIDs, ue.PageSize, ue.Reserved, ue.Catalog, ue.FK); err != nil {
					return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
				}
			default:
				return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, rowIDConstraint.Err
			}
		}
		constraint := validateRowConstraints(ctx, ue.Tx, ue.Table, w.newVals, ue.ConflictAction, w.rowID, ue.Params)
		if constraint.Err != nil {
			switch constraint.Err.Action {
			case ConflictIgnore:
				continue
			case ConflictReplace:
				if err := deleteRowsForReplace(ctx, ue.Tx, ue.Table, constraint.ConflictingRowIDs, ue.PageSize, ue.Reserved, ue.Catalog, ue.FK); err != nil {
					return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
				}
			default:
				return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, constraint.Err
			}
		}
		if hasForeignKeyRefs(ue.Table) {
			if err := checkFKReferences(ctx, ue.Tx, ue.Catalog, ue.Table, w.newVals, ue.FK); err != nil {
				return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
			}
		}
		// BEFORE UPDATE triggers fire before the row is written;
		// RAISE(IGNORE) skips the row entirely.
		if len(ue.Triggers) > 0 && (ue.RecursiveTriggers || !containsFoldName(ue.TriggerTables, ue.Table.Name)) {
			before := selectTriggers(ue.Triggers, ast.TriggerBefore, ast.TriggerUpdate, ue.updateColumnNames())
			if len(before) > 0 {
				changes, err := fireTriggers(ctx, ue.Tx, ue.Catalog, ue.Table, before,
					triggerRowRefs{oldVals: w.oldVals, newVals: w.newVals, oldRowID: w.rowID, newRowID: w.newRowID, hasOldRowID: true, hasNewRowID: true}, w.newRowID, ue.Params, ue.PageSize, ue.Reserved, ue.FK, ue.TriggerTables, ue.TriggerDepth, ue.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						continue
					}
					return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
				}
				indirect += changes
			}
		}
		// Precompute secondary-index changes so indexes (especially expression
		// indexes) whose indexed value and partial-index membership did not
		// change are skipped without modifying their B-Trees (SQLite 3.54.0+).
		type idxPlan struct {
			idx       *analyzer.Index
			delOld    bool
			insNew    bool
			oldKeyRec []byte
			newKeyRec []byte
		}
		var idxPlans []idxPlan
		if len(ue.Table.Indexes) > 0 {
			idxPlans = make([]idxPlan, 0, len(ue.Table.Indexes))
			for _, idx := range ue.Table.Indexes {
				oldInc, err := indexIncludesRow(ue.Table, idx, w.oldVals, ue.Params)
				if err != nil {
					return ExecResult{}, err
				}
				newInc, err := indexIncludesRow(ue.Table, idx, w.newVals, ue.Params)
				if err != nil {
					return ExecResult{}, err
				}
				if !oldInc && !newInc {
					continue
				}
				var oldKey, newKey []byte
				if oldInc {
					oldKey = buildIndexKeyRecord(ue.Table, idx, w.oldVals, w.rowID)
				}
				if newInc {
					newKey = buildIndexKeyRecord(ue.Table, idx, w.newVals, w.newRowID)
				}
				if oldInc && newInc && bytes.Equal(oldKey, newKey) {
					continue // unchanged index key (including unchanged expression index value)
				}
				idxPlans = append(idxPlans, idxPlan{
					idx: idx, delOld: oldInc, insNew: newInc, oldKeyRec: oldKey, newKeyRec: newKey,
				})
			}
		}
		// Remove old secondary-index entries that changed.
		for _, p := range idxPlans {
			if !p.delOld {
				continue
			}
			id := &btree.IndexDeleter{
				Tx:       ue.Tx,
				RootPage: pager.PageNo(p.idx.RootPage),
				PageSize: ue.PageSize,
				Reserved: ue.Reserved,
				KeySpecs: indexKeySpecs(ue.Table, p.idx),
			}
			if err := id.Delete(ctx, p.oldKeyRec); err != nil {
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
		// Insert new secondary-index entries that changed.
		for _, p := range idxPlans {
			if !p.insNew {
				continue
			}
			ii := &btree.IndexInserter{
				Tx:         ue.Tx,
				RootPage:   pager.PageNo(p.idx.RootPage),
				PageSize:   ue.PageSize,
				Reserved:   ue.Reserved,
				Unique:     p.idx.Unique,
				UniqueCols: uniqueColsForIndex(p.idx),
				KeySpecs:   indexKeySpecs(ue.Table, p.idx),
			}
			if err := ii.Insert(ctx, p.newKeyRec); err != nil {
				return ExecResult{}, err
			}
		}
		if ue.FK.Enabled && ue.Catalog != nil {
			if err := onParentUpdate(ctx, ue.Tx, ue.Catalog, ue.Table, w.oldVals, w.newVals, ue.PageSize, ue.Reserved, ue.FK); err != nil {
				return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
			}
		}
		updated++
		// AFTER UPDATE triggers.
		if len(ue.Triggers) > 0 && (ue.RecursiveTriggers || !containsFoldName(ue.TriggerTables, ue.Table.Name)) {
			after := selectTriggers(ue.Triggers, ast.TriggerAfter, ast.TriggerUpdate, ue.updateColumnNames())
			if len(after) > 0 {
				changes, err := fireTriggers(ctx, ue.Tx, ue.Catalog, ue.Table, after,
					triggerRowRefs{oldVals: w.oldVals, newVals: w.newVals, oldRowID: w.rowID, newRowID: w.newRowID, hasOldRowID: true, hasNewRowID: true}, w.newRowID, ue.Params, ue.PageSize, ue.Reserved, ue.FK, ue.TriggerTables, ue.TriggerDepth, ue.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, nil
					}
					return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
				}
				indirect += changes
			}
		}
	}
	return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, nil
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
	seen := make(map[int64]struct{})
	alias := analyzer.RowIDAlias(ue.Table)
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
		origRowID := int64(0)
		if ue.TargetRowIDSlot >= 0 && ue.TargetRowIDSlot < len(joined.Values) {
			rv := joined.Values[ue.TargetRowIDSlot]
			if rv.Kind == format.ValueInt {
				origRowID = rv.Int
			}
		}
		if _, dup := seen[origRowID]; dup {
			continue
		}
		seen[origRowID] = struct{}{}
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
		newRowID := origRowID
		if alias >= 0 {
			if newVals[alias].Kind != format.ValueInt {
				return ExecResult{}, errs.New(errs.Mismatch, "datatype mismatch")
			}
			newRowID = newVals[alias].Int
		}
		work = append(work, updateWorkItem{rowID: origRowID, newRowID: newRowID, oldVals: oldVals, newVals: newVals})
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
	var indirect int64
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
			case ConflictReplace:
				if err := deleteWithoutRowIDRowsForReplace(ctx, ue.Tx, ue.Table, constraint, ue.PageSize, ue.Reserved, ue.Catalog, ue.FK); err != nil {
					return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
				}
			default:
				return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, constraint.Err
			}
		}
		if hasForeignKeyRefs(ue.Table) {
			if err := checkFKReferences(ctx, ue.Tx, ue.Catalog, ue.Table, w.newVals, ue.FK); err != nil {
				return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
			}
		}
		// BEFORE UPDATE triggers fire before the row is written;
		// RAISE(IGNORE) skips the row entirely.
		if len(ue.Triggers) > 0 && (ue.RecursiveTriggers || !containsFoldName(ue.TriggerTables, ue.Table.Name)) {
			before := selectTriggers(ue.Triggers, ast.TriggerBefore, ast.TriggerUpdate, ue.updateColumnNames())
			if len(before) > 0 {
				changes, err := fireTriggers(ctx, ue.Tx, ue.Catalog, ue.Table, before,
					triggerRowRefs{oldVals: w.oldVals, newVals: w.newVals}, 0, ue.Params, ue.PageSize, ue.Reserved, ue.FK, ue.TriggerTables, ue.TriggerDepth, ue.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						continue
					}
					return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
				}
				indirect += changes
			}
		}
		type wrIdxPlan struct {
			idx       *analyzer.Index
			delOld    bool
			insNew    bool
			oldKeyRec []byte
			newKeyRec []byte
		}
		var idxPlans []wrIdxPlan
		if len(ue.Table.Indexes) > 0 {
			idxPlans = make([]wrIdxPlan, 0, len(ue.Table.Indexes))
			for _, idx := range ue.Table.Indexes {
				oldInc, err := indexIncludesRow(ue.Table, idx, w.oldVals, ue.Params)
				if err != nil {
					return ExecResult{}, err
				}
				newInc, err := indexIncludesRow(ue.Table, idx, w.newVals, ue.Params)
				if err != nil {
					return ExecResult{}, err
				}
				if !oldInc && !newInc {
					continue
				}
				var oldKey, newKey []byte
				if oldInc {
					oldKey = buildIndexKeyRecord(ue.Table, idx, w.oldVals, 0)
				}
				if newInc {
					newKey = buildIndexKeyRecord(ue.Table, idx, w.newVals, 0)
				}
				if oldInc && newInc && bytes.Equal(oldKey, newKey) {
					continue
				}
				idxPlans = append(idxPlans, wrIdxPlan{
					idx: idx, delOld: oldInc, insNew: newInc, oldKeyRec: oldKey, newKeyRec: newKey,
				})
			}
		}
		for _, p := range idxPlans {
			if !p.delOld {
				continue
			}
			if err := (&btree.IndexDeleter{Tx: ue.Tx, RootPage: pager.PageNo(p.idx.RootPage), PageSize: ue.PageSize, Reserved: ue.Reserved, KeySpecs: indexKeySpecs(ue.Table, p.idx)}).
				Delete(ctx, p.oldKeyRec); err != nil {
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
		restoreDeletedSecondaryIndexes := func() error {
			for _, p := range idxPlans {
				if !p.delOld {
					continue
				}
				ii := &btree.IndexInserter{
					Tx: ue.Tx, RootPage: pager.PageNo(p.idx.RootPage),
					PageSize: ue.PageSize, Reserved: ue.Reserved,
					Unique: p.idx.Unique, UniqueCols: uniqueColsForIndex(p.idx),
					KeySpecs: indexKeySpecs(ue.Table, p.idx),
				}
				if err := ii.Insert(ctx, p.oldKeyRec); err != nil {
					return err
				}
			}
			return nil
		}
		insertChangedSecondaryIndexes := func() error {
			for _, p := range idxPlans {
				if !p.insNew {
					continue
				}
				ii := &btree.IndexInserter{
					Tx: ue.Tx, RootPage: pager.PageNo(p.idx.RootPage),
					PageSize: ue.PageSize, Reserved: ue.Reserved,
					Unique: p.idx.Unique, UniqueCols: uniqueColsForIndex(p.idx),
					KeySpecs: indexKeySpecs(ue.Table, p.idx),
				}
				if err := ii.Insert(ctx, p.newKeyRec); err != nil {
					return err
				}
			}
			return nil
		}
		if err := primary.Insert(ctx, newPayload); err != nil {
			if errors.Is(err, btree.ErrIndexUniqueViolation) {
				conflictErr := newConflictError(
					normalizeConflictAction(ue.ConflictAction, ""),
					errs.ConstraintPrimaryKey,
					fmt.Sprintf("UNIQUE constraint failed: %s", withoutRowIDConflictName(ue.Table, pkOrdinals)),
				)
				switch conflictErr.Action {
				case ConflictIgnore:
					// Re-insert the deleted original row and indexes since this update is ignored.
					if err := primary.Insert(ctx, oldPayload); err != nil {
						return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
					}
					if err := restoreDeletedSecondaryIndexes(); err != nil {
						return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
					}
					continue
				case ConflictReplace:
					if err := deleteWithoutRowIDByPrimaryKey(ctx, ue.Tx, ue.Table, w.newVals, ue.PageSize, ue.Reserved, ue.Catalog, ue.FK); err != nil {
						return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
					}
					if err := primary.Insert(ctx, newPayload); err != nil {
						return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
					}
				default:
					return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, conflictErr
				}
			} else {
				return ExecResult{}, err
			}
		}
		if err := insertChangedSecondaryIndexes(); err != nil {
			return ExecResult{}, err
		}
		if ue.FK.Enabled && ue.Catalog != nil {
			if err := onParentUpdate(ctx, ue.Tx, ue.Catalog, ue.Table, w.oldVals, w.newVals, ue.PageSize, ue.Reserved, ue.FK); err != nil {
				return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
			}
		}
		updated++
		// AFTER UPDATE triggers.
		if len(ue.Triggers) > 0 && (ue.RecursiveTriggers || !containsFoldName(ue.TriggerTables, ue.Table.Name)) {
			after := selectTriggers(ue.Triggers, ast.TriggerAfter, ast.TriggerUpdate, ue.updateColumnNames())
			if len(after) > 0 {
				changes, err := fireTriggers(ctx, ue.Tx, ue.Catalog, ue.Table, after,
					triggerRowRefs{oldVals: w.oldVals, newVals: w.newVals}, 0, ue.Params, ue.PageSize, ue.Reserved, ue.FK, ue.TriggerTables, ue.TriggerDepth, ue.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
						return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, nil
					}
					return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, err
				}
				indirect += changes
			}
		}
	}
	return ExecResult{RowsAffected: updated, IndirectChanges: indirect}, nil
}
