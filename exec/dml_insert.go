package exec

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	valuecmp "github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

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
	OnReturning       func(rowID int64, values []format.Value)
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

	// Allocate rowIDs lazily: INSERT statements that supply explicit rowIDs
	// (and do not use AUTOINCREMENT) never need the TableCursor.Last() scan.
	var maxRowID int64
	var maxRowIDLoaded bool
	ensureMaxRowID := func() error {
		if maxRowIDLoaded {
			return nil
		}
		v, err := ie.maxRowID(ctx)
		if err != nil {
			return err
		}
		maxRowID = v
		maxRowIDLoaded = true
		return nil
	}
	var sequenceTable *analyzer.Table
	var sequence int64
	if ie.Table.AutoIncrement {
		if err := ensureMaxRowID(); err != nil {
			return ExecResult{}, err
		}
		sequenceTable = ie.Catalog.Lookup("sqlite_sequence")
		if sequenceTable == nil {
			return ExecResult{}, errors.New("exec: AUTOINCREMENT table without sqlite_sequence")
		}
		var err error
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
	alias := analyzer.RowIDAlias(ie.Table)
	hasColConstraints := false
	for _, col := range ie.Table.Columns {
		if col.NotNull || col.Unique || col.Check != nil {
			hasColConstraints = true
			break
		}
	}
	aliasPKConflict := ""
	if alias >= 0 {
		aliasPKConflict = ie.Table.Columns[alias].PrimaryKeyConflict
	}
	// When the table has no triggers, FKs, constraints, or custom conflict
	// handling, SplittingInserter.Insert already checks for duplicate rowIDs
	// before mutating the leaf, avoiding a separate TableCursor.SeekRowID scan.
	deferRowIDCheck := len(ie.Triggers) == 0 && !hasFK && !ie.Table.Strict && !hasColConstraints &&
		len(ie.Table.Constraints) == 0 && len(ie.Table.Indexes) == 0 &&
		ie.ConflictHandler == nil && ie.ConflictAction == "" && aliasPKConflict == ""

	// Pre-build index inserters (reused across rows).
	idxInserters := make([]btree.IndexInserter, len(ie.Table.Indexes))
	for i, idx := range ie.Table.Indexes {
		idxInserters[i] = btree.IndexInserter{
			Tx:         ie.Tx,
			RootPage:   pager.PageNo(idx.RootPage),
			PageSize:   ie.PageSize,
			Reserved:   ie.Reserved,
			Unique:     idx.Unique,
			UniqueCols: uniqueColsForIndex(idx),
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

		if alias >= 0 && (explicitRowID == nil || values[alias].Kind != format.ValueNull) {
			aliasValue := values[alias]
			explicitRowID = &aliasValue
		}
		if explicitRowID == nil || explicitRowID.Kind == format.ValueNull {
			if err := ensureMaxRowID(); err != nil {
				return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
			}
		}
		rowID, err := ie.chooseRowID(ctx, maxRowID, explicitRowID)
		if err != nil {
			return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
		}
		if maxRowIDLoaded && rowID > maxRowID {
			maxRowID = rowID
		}
		if alias >= 0 {
			values[alias] = format.Value{Kind: format.ValueInt, Int: rowID}
		}

		var (
			rowIDConstraint rowConstraintResult
			constraint      rowConstraintResult
		)
		if deferRowIDCheck {
			goto insertRow
		}
		rowIDConstraint = rowIDConflict(ctx, ie.Tx, ie.Table, rowID, nil, ie.ConflictAction)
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
					triggerRowRefs{newVals: values, newRowID: rowID, hasNewRowID: true}, rowID, ie.Params, ie.PageSize, ie.Reserved, ie.FK, ie.TriggerTables, ie.TriggerDepth, ie.RecursiveTriggers)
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

		constraint = validateRowConstraintsWithRowID(ctx, ie.Tx, ie.Table, values, ie.ConflictAction, 0, nil, rowID, ie.Params)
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

	insertRow:
		payload := encodeTableRecord(ie.Table, values)
		if err := in.Insert(ctx, rowID, payload); err != nil {
			if deferRowIDCheck && errors.Is(err, btree.ErrUniqueViolation) {
				err = newRowIDConflictResult(ie.Table, rowID, ie.ConflictAction).Err
			}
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
			keyRec, err := buildIndexKeyRecord(ie.Table, ie.Table.Indexes[i], values, rowID, ie.Params)
			if err != nil {
				return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
			}
			if err := idxInserters[i].Insert(ctx, keyRec); err != nil {
				return ExecResult{RowsAffected: affected, LastInsertID: lastRowID, LastInsertIDValid: lastRowIDValid, IndirectChanges: indirect}, err
			}
		}
		if ie.OnReturning != nil {
			ie.OnReturning(rowID, CloneValues(values))
		}
		// execute AFTER INSERT triggers for this table.
		if len(ie.Triggers) > 0 && (ie.RecursiveTriggers || !containsFoldName(ie.TriggerTables, ie.Table.Name)) {
			after := selectTriggers(ie.Triggers, ast.TriggerAfter, ast.TriggerInsert, nil)
			if len(after) > 0 {
				changes, err := fireTriggers(ctx, ie.Tx, ie.Catalog, ie.Table, after,
					triggerRowRefs{newVals: values, newRowID: rowID, hasNewRowID: true}, rowID, ie.Params, ie.PageSize, ie.Reserved, ie.FK, ie.TriggerTables, ie.TriggerDepth, ie.RecursiveTriggers)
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
	assigned := make([]bool, numCols)
	for _, ci := range ie.Cols {
		if ci >= 0 && ci < numCols {
			assigned[ci] = true
		}
	}
	hasFK := hasForeignKeyRefs(ie.Table)
	idxInserters := make([]btree.IndexInserter, len(ie.Table.Indexes))
	for i, idx := range ie.Table.Indexes {
		idxInserters[i] = btree.IndexInserter{
			Tx:         ie.Tx,
			RootPage:   pager.PageNo(idx.RootPage),
			PageSize:   ie.PageSize,
			Reserved:   ie.Reserved,
			Unique:     idx.Unique,
			UniqueCols: uniqueColsForIndex(idx),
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
		if err := applyMissingDefaults(ie.Table, values, assigned, ie.Params); err != nil {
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
					triggerRowRefs{newVals: values}, 0, ie.Params, ie.PageSize, ie.Reserved, ie.FK, ie.TriggerTables, ie.TriggerDepth, ie.RecursiveTriggers)
				if err != nil {
					if errors.Is(err, errTriggerIgnore) {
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
					Error: constraint.Err, PKs: constraint.ConflictingPKs, Index: constraint.Index,
				})
				if err != nil {
					return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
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
				if ie.ConflictHandler != nil {
					pk := make([]format.Value, len(pkOrdinals))
					for i, ord := range pkOrdinals {
						if ord >= 0 && ord < len(values) {
							pk[i] = values[ord]
						}
					}
					changes, handled, handlerErr := ie.ConflictHandler(ctx, values, MutationConflict{
						Error: conflictErr,
						PKs:   [][]format.Value{pk},
						Index: &analyzer.Index{PrimaryKey: true, Columns: pkOrdinals},
					})
					if handlerErr != nil {
						return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, handlerErr
					}
					if handled {
						affected += changes
						continue
					}
				}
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
			keyRec, err := buildIndexKeyRecord(ie.Table, ie.Table.Indexes[i], values, 0, ie.Params)
			if err != nil {
				return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
			}
			if err := idxInserters[i].Insert(ctx, keyRec); err != nil {
				return ExecResult{RowsAffected: affected, IndirectChanges: indirect}, err
			}
		}
		if ie.OnReturning != nil {
			ie.OnReturning(0, CloneValues(values))
		}
		if len(ie.Triggers) > 0 && (ie.RecursiveTriggers || !containsFoldName(ie.TriggerTables, ie.Table.Name)) {
			after := selectTriggers(ie.Triggers, ast.TriggerAfter, ast.TriggerInsert, nil)
			if len(after) > 0 {
				changes, err := fireTriggers(ctx, ie.Tx, ie.Catalog, ie.Table, after,
					triggerRowRefs{newVals: values}, 0, ie.Params, ie.PageSize, ie.Reserved, ie.FK, ie.TriggerTables, ie.TriggerDepth, ie.RecursiveTriggers)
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
	pk, err := primaryKeyValues(table, values)
	if err != nil {
		return err
	}
	return deleteWithoutRowIDByPKValues(ctx, tx, table, pk, pageSize, reserved, cat, options)
}

func deleteWithoutRowIDByPKValues(ctx context.Context, tx *pager.Tx, table *analyzer.Table, pk []format.Value, pageSize, reserved uint32, cat Catalog, options FKOptions) error {
	// Load the existing row (same PK, possibly different payload columns) so
	// secondary indexes and FK actions observe the on-disk values.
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
		keyRec, err := buildIndexKeyRecord(table, index, existing, 0, nil)
		if err != nil {
			return err
		}
		if err := (&btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: indexKeySpecs(table, index)}).
			Delete(ctx, keyRec); err != nil {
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
	return nil
}

func deleteWithoutRowIDRowsForReplace(ctx context.Context, tx *pager.Tx, table *analyzer.Table, constraint rowConstraintResult, pageSize, reserved uint32, cat Catalog, options FKOptions) error {
	for _, pk := range constraint.ConflictingPKs {
		if err := deleteWithoutRowIDByPKValues(ctx, tx, table, pk, pageSize, reserved, cat, options); err != nil {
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

// isNullLiteral reports whether expr is the NULL literal.
func isNullLiteral(expr ast.Expr) bool {
	lit, ok := expr.(*ast.Literal)
	return ok && lit.Kind == ast.LitNull
}

// applyMissingDefaults fills unassigned slots with column DEFAULT expressions,
// leaving explicitly provided NULL values untouched.
func applyMissingDefaults(table *analyzer.Table, values []format.Value, assigned []bool, evalContext *EvalContext) error {
	for i, column := range table.Columns {
		if i >= len(values) || (i < len(assigned) && assigned[i]) || column.Default == nil || column.Generated != nil {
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
	hasGenerated := false
	for i := range tbl.Columns {
		if tbl.Columns[i].Generated != nil {
			hasGenerated = true
			break
		}
	}
	if !hasGenerated {
		return nil
	}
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
	walkExpr(expression, func(node ast.Expr) {
		if ref, ok := node.(*ast.ColumnRef); ok {
			if index := colIndex(table, ref.Column); index >= 0 {
				deps[index] = struct{}{}
			}
		}
	})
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
