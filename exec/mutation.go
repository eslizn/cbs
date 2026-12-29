package exec

import (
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

// ConflictAction is SQLite's conflict-resolution algorithm. The empty SQL
// spelling is normalized to ABORT at the execution boundary.
type ConflictAction string

const (
	ConflictRollback ConflictAction = "ROLLBACK"
	ConflictAbort    ConflictAction = "ABORT"
	ConflictFail     ConflictAction = "FAIL"
	ConflictIgnore   ConflictAction = "IGNORE"
	ConflictReplace  ConflictAction = "REPLACE"
)

// NormalizeConflictAction exports normalizeConflictAction for packages
// that construct ConflictError values (the driver's virtual-table path).
func NormalizeConflictAction(statementAction, constraintAction string) ConflictAction {
	return normalizeConflictAction(statementAction, constraintAction)
}

func normalizeConflictAction(statementAction, constraintAction string) ConflictAction {
	if statementAction != "" {
		return ConflictAction(strings.ToUpper(statementAction))
	}
	if constraintAction != "" {
		return ConflictAction(strings.ToUpper(constraintAction))
	}
	return ConflictAbort
}

// ConflictError retains both the SQLite result code and the algorithm that
// controls whether the current row, statement, or transaction is rolled back.
type ConflictError struct {
	Action ConflictAction
	Err    *errs.Error
}

func (e *ConflictError) Error() string { return e.Err.Error() }
func (e *ConflictError) Unwrap() error { return e.Err }

func newConflictError(action ConflictAction, code errs.Code, message string) *ConflictError {
	effect := errs.TxStatementRolledBack
	if action == ConflictFail {
		effect = errs.TxUnchanged
	} else if action == ConflictRollback {
		effect = errs.TxTransactionRolledBack
	}
	return &ConflictError{Action: action, Err: errs.WithEffect(errs.New(code, message), effect)}
}

func ConflictDetails(err error) (*ConflictError, bool) {
	var conflict *ConflictError
	return conflict, errors.As(err, &conflict)
}

// rowConstraintResult is produced before any b-tree mutation for one row.
// ConflictingRowIDs are populated for UNIQUE/PRIMARY KEY conflicts so REPLACE
// can remove every row that violates a different uniqueness constraint.
type rowConstraintResult struct {
	Err               *ConflictError
	ConflictingRowIDs []int64
	ConflictingPKs    [][]format.Value
	Index             *analyzer.Index
}

// MutationConflict describes the concrete uniqueness conflict for an UPSERT
// handler. Values are still pre-mutation and RowIDs identify the existing
// rows selected by the conflict target.
type MutationConflict struct {
	Error  *ConflictError
	RowIDs []int64
	PKs    [][]format.Value
	Index  *analyzer.Index
}

type ConflictHandler func(context.Context, []format.Value, MutationConflict) (changes int64, handled bool, err error)

func validateRowConstraints(ctx context.Context, tx *pager.Tx, table *analyzer.Table, values []format.Value, statementAction string, excludeRowID int64, evalContext *EvalContext) rowConstraintResult {
	return validateRowConstraintsEx(ctx, tx, table, values, statementAction, excludeRowID, nil, evalContext)
}

func validateRowConstraintsEx(ctx context.Context, tx *pager.Tx, table *analyzer.Table, values []format.Value, statementAction string, excludeRowID int64, excludePK []format.Value, evalContext *EvalContext) rowConstraintResult {
	return validateRowConstraintsWithRowID(ctx, tx, table, values, statementAction, excludeRowID, excludePK, excludeRowID, evalContext)
}

func validateRowConstraintsWithRowID(ctx context.Context, tx *pager.Tx, table *analyzer.Table, values []format.Value, statementAction string, excludeRowID int64, excludePK []format.Value, currentRowID int64, evalContext *EvalContext) rowConstraintResult {
	ignoreChecks := false
	if evalContext != nil && evalContext.Runtime != nil {
		if value, ok := evalContext.Runtime.Pragma("ignore_check_constraints"); ok {
			ignoreChecks = value.Int != 0
		}
	}
	for i, column := range table.Columns {
		if i >= len(values) {
			break
		}
		// STRICT tables make every PRIMARY KEY column implicitly NOT NULL,
		// including columns named by a table-level composite PRIMARY KEY.
		primaryKey := column.PrimaryKey
		if table.Strict && !primaryKey {
			for _, constraint := range table.Constraints {
				if constraint.Kind != analyzer.ConstraintPrimaryKey {
					continue
				}
				for _, name := range constraint.Cols {
					if strings.EqualFold(name, column.Name) {
						primaryKey = true
						break
					}
				}
				if primaryKey {
					break
				}
			}
		}
		if (column.NotNull || (table.Strict && primaryKey)) && values[i].Kind == format.ValueNull {
			action := normalizeConflictAction(statementAction, column.NotNullConflict)
			return rowConstraintResult{Err: newConflictError(action, errs.ConstraintNotNull,
				fmt.Sprintf("NOT NULL constraint failed: %s.%s", table.Name, column.Name))}
		}
		if column.Check != nil && !ignoreChecks {
			ok, err := evaluateCheck(column.Check, table, values, currentRowID, evalContext)
			if err != nil {
				return rowConstraintResult{Err: newConflictError(ConflictAbort, errs.ConstraintCheck, err.Error())}
			}
			if !ok {
				return rowConstraintResult{Err: newConflictError(normalizeConflictAction(statementAction, ""), errs.ConstraintCheck,
					fmt.Sprintf("CHECK constraint failed: %s", column.Name))}
			}
		}
	}
	for _, constraint := range table.Constraints {
		if constraint.Kind != analyzer.ConstraintCheck || constraint.Expr == nil || ignoreChecks {
			continue
		}
		ok, err := evaluateCheck(constraint.Expr, table, values, currentRowID, evalContext)
		if err != nil {
			return rowConstraintResult{Err: newConflictError(ConflictAbort, errs.ConstraintCheck, err.Error())}
		}
		if !ok {
			name := constraint.Name
			if name == "" {
				name = table.Name
			}
			return rowConstraintResult{Err: newConflictError(normalizeConflictAction(statementAction, constraint.Conflict), errs.ConstraintCheck,
				fmt.Sprintf("CHECK constraint failed: %s", name))}
		}
	}

	conflicts := make(map[int64]struct{})
	var conflictingPKs [][]format.Value
	var firstIndex *analyzer.Index
	for _, index := range table.Indexes {
		if !index.Unique {
			continue
		}
		includes, err := indexIncludesRow(table, index, values, evalContext)
		if err != nil {
			return rowConstraintResult{Err: newConflictError(ConflictAbort, errs.ConstraintUnique, err.Error())}
		}
		if !includes {
			continue
		}
		keyValues, err := indexKeyValues(table, index, values, evalContext)
		if err != nil {
			return rowConstraintResult{Err: newConflictError(ConflictAbort, errs.ConstraintUnique, err.Error())}
		}
		hasNull := false
		for _, v := range keyValues {
			if v.Kind == format.ValueNull {
				hasNull = true
				break
			}
		}
		if hasNull {
			continue
		}
		if table.WithoutRowID {
			pks, err := findUniqueConflictsWithoutRowID(ctx, tx, table, index, keyValues, excludePK)
			if err != nil {
				return rowConstraintResult{Err: newConflictError(ConflictAbort, errs.ConstraintUnique, err.Error())}
			}
			if len(pks) > 0 && firstIndex == nil {
				firstIndex = index
			}
			for _, pk := range pks {
				dup := false
				for _, seen := range conflictingPKs {
					if len(seen) == len(pk) && compareValuesPrefix(seen, pk) == 0 {
						dup = true
						break
					}
				}
				if !dup {
					conflictingPKs = append(conflictingPKs, pk)
				}
			}
			continue
		}
		rowIDs, err := findUniqueConflicts(ctx, tx, table, index, keyValues, excludeRowID)
		if err != nil {
			return rowConstraintResult{Err: newConflictError(ConflictAbort, errs.ConstraintUnique, err.Error())}
		}
		if len(rowIDs) > 0 && firstIndex == nil {
			firstIndex = index
		}
		for _, rowID := range rowIDs {
			conflicts[rowID] = struct{}{}
		}
	}
	if len(conflicts) == 0 && len(conflictingPKs) == 0 {
		return rowConstraintResult{}
	}
	rowIDs := make([]int64, 0, len(conflicts))
	for rowID := range conflicts {
		rowIDs = append(rowIDs, rowID)
	}
	action := normalizeConflictAction(statementAction, firstIndex.Conflict)
	columns := make([]string, 0, len(firstIndex.Columns))
	for _, ordinal := range firstIndex.Columns {
		if ordinal >= 0 && ordinal < len(table.Columns) {
			columns = append(columns, table.Name+"."+table.Columns[ordinal].Name)
		}
	}
	code := errs.ConstraintUnique
	if firstIndex.PrimaryKey {
		code = errs.ConstraintPrimaryKey
	}
	return rowConstraintResult{
		Err:               newConflictError(action, code, "UNIQUE constraint failed: "+strings.Join(columns, ", ")),
		ConflictingRowIDs: rowIDs,
		ConflictingPKs:    conflictingPKs,
		Index:             firstIndex,
	}
}

// A CHECK succeeds for true or NULL and fails only for numeric false.
func evaluateCheck(expression ast.Expr, table *analyzer.Table, values []format.Value, currentRowID int64, evalContext *EvalContext) (bool, error) {
	if err := resolveConstraintColumns(expression, table); err != nil {
		return false, err
	}
	eval, err := Compile(expression)
	if err != nil {
		return false, err
	}
	evalVals := values
	if !table.WithoutRowID && len(values) == len(table.Columns) {
		evalVals = make([]format.Value, len(values)+1)
		copy(evalVals, values)
		evalVals[len(values)] = format.Value{Kind: format.ValueInt, Int: currentRowID}
	}
	result, err := eval(&Row{Values: evalVals}, evalContext)
	if err != nil {
		return false, err
	}
	return result.Kind == format.ValueNull || isTruthy(result), nil
}

// applyNotNullReplace implements SQLite's special NOT NULL ... ON CONFLICT
// REPLACE rule: use the column default, or fall back to ABORT when no non-NULL
// default exists.
func applyNotNullReplace(table *analyzer.Table, values []format.Value, statementAction string, evalContext *EvalContext) error {
	for i, column := range table.Columns {
		if i >= len(values) || !column.NotNull || values[i].Kind != format.ValueNull ||
			normalizeConflictAction(statementAction, column.NotNullConflict) != ConflictReplace {
			continue
		}
		if column.Default == nil {
			return newConflictError(ConflictAbort, errs.ConstraintNotNull,
				fmt.Sprintf("NOT NULL constraint failed: %s.%s", table.Name, column.Name))
		}
		evaluator, err := Compile(column.Default)
		if err != nil {
			return err
		}
		value, err := evaluator(nil, evalContext)
		if err != nil {
			return err
		}
		value = applyAffinity(value, column.Affinity)
		if value.Kind == format.ValueNull {
			return newConflictError(ConflictAbort, errs.ConstraintNotNull,
				fmt.Sprintf("NOT NULL constraint failed: %s.%s", table.Name, column.Name))
		}
		values[i] = value
	}
	return nil
}

func resolveConstraintColumns(expression ast.Expr, table *analyzer.Table) error {
	if expression == nil {
		return nil
	}
	switch node := expression.(type) {
	case *ast.ColumnRef:
		ordinal := colIndex(table, node.Column)
		if ordinal < 0 {
			if !table.WithoutRowID && isRowidAlias(table, node.Column) {
				node.Resolved = &ast.ResolvedColumn{ColIndex: -1, SlotIndex: len(table.Columns), Affinity: uint8(analyzer.AffinityInteger)}
				return nil
			}
			return fmt.Errorf("no such column: %s", node.Column)
		}
		node.Resolved = &ast.ResolvedColumn{ColIndex: ordinal, SlotIndex: ordinal, Affinity: uint8(table.Columns[ordinal].Affinity), Collation: table.Columns[ordinal].Collation}
	case *ast.BinaryOp:
		if err := resolveConstraintColumns(node.Left, table); err != nil {
			return err
		}
		return resolveConstraintColumns(node.Right, table)
	case *ast.BetweenExpr:
		if err := resolveConstraintColumns(node.Expr, table); err != nil {
			return err
		}
		if err := resolveConstraintColumns(node.Lower, table); err != nil {
			return err
		}
		return resolveConstraintColumns(node.Upper, table)
	case *ast.IsNullExpr:
		return resolveConstraintColumns(node.Expr, table)
	case *ast.IsDistinctFromExpr:
		if err := resolveConstraintColumns(node.Left, table); err != nil {
			return err
		}
		return resolveConstraintColumns(node.Right, table)
	case *ast.InListExpr:
		if err := resolveConstraintColumns(node.Expr, table); err != nil {
			return err
		}
		for _, item := range node.Values {
			if err := resolveConstraintColumns(item, table); err != nil {
				return err
			}
		}
		return nil
	case *ast.LikeExpr:
		if err := resolveConstraintColumns(node.Expr, table); err != nil {
			return err
		}
		if err := resolveConstraintColumns(node.Pattern, table); err != nil {
			return err
		}
		if node.Escape != nil {
			return resolveConstraintColumns(node.Escape, table)
		}
		return nil
	case *ast.CollateExpr:
		return resolveConstraintColumns(node.Expr, table)
	case *ast.RowExpr:
		for _, item := range node.Values {
			if err := resolveConstraintColumns(item, table); err != nil {
				return err
			}
		}
		return nil
	case *ast.MatchExpr:
		if err := resolveConstraintColumns(node.Expr, table); err != nil {
			return err
		}
		return resolveConstraintColumns(node.Pattern, table)
	case *ast.UnaryOp:
		return resolveConstraintColumns(node.Expr, table)
	case *ast.ParenExpr:
		return resolveConstraintColumns(node.Expr, table)
	case *ast.FuncCall:
		for _, arg := range node.Args {
			if err := resolveConstraintColumns(arg, table); err != nil {
				return err
			}
		}
		for _, term := range node.OrderBy {
			if err := resolveConstraintColumns(term.Expr, table); err != nil {
				return err
			}
		}
		if node.Filter != nil {
			if err := resolveConstraintColumns(node.Filter, table); err != nil {
				return err
			}
		}
	case *ast.CaseExpr:
		if err := resolveConstraintColumns(node.CaseExpr, table); err != nil {
			return err
		}
		for _, branch := range node.Whens {
			if err := resolveConstraintColumns(branch.When, table); err != nil {
				return err
			}
			if err := resolveConstraintColumns(branch.Then, table); err != nil {
				return err
			}
		}
		return resolveConstraintColumns(node.Else, table)
	}
	return nil
}

func findUniqueConflicts(ctx context.Context, tx *pager.Tx, table *analyzer.Table, index *analyzer.Index, keyValues []format.Value, excludeRowID int64) ([]int64, error) {
	cursor := btree.NewIndexCursor(tx.AsReader(), pager.PageNo(index.RootPage))
	cursor.KeySpecs = indexKeySpecs(table, index)
	defer cursor.Close()
	if err := cursor.SeekGE(ctx, keyValues); err != nil {
		return nil, err
	}
	var conflicts []int64
	for cursor.Valid() {
		rec := cursor.Key()
		if btree.CompareRecordPrefix(rec, keyValues, cursor.KeySpecs) != 0 {
			break
		}
		rowID := cursor.RowID()
		if rowID != excludeRowID {
			conflicts = append(conflicts, rowID)
		}
		if err := cursor.Next(ctx); err != nil {
			return nil, err
		}
	}
	return conflicts, nil
}

func findUniqueConflictsWithoutRowID(ctx context.Context, tx *pager.Tx, table *analyzer.Table, index *analyzer.Index, keyValues, excludePK []format.Value) ([][]format.Value, error) {
	root := index.RootPage
	isPK := index.PrimaryKey || root == table.RootPage
	if root == 0 && index.PrimaryKey {
		root = table.RootPage
	}
	pkOrdinals, err := withoutRowIDPrimaryKeyOrdinals(table)
	if err != nil {
		return nil, err
	}
	cursor := btree.NewIndexCursor(tx.AsReader(), pager.PageNo(root))
	if isPK {
		cursor.KeySpecs = withoutRowIDKeySpecs(table)
	} else {
		cursor.KeySpecs = indexKeySpecs(table, index)
	}
	defer cursor.Close()
	if err := cursor.SeekGE(ctx, keyValues); err != nil {
		return nil, err
	}
	var conflicts [][]format.Value
	nPK := len(pkOrdinals)
	for cursor.Valid() {
		rec := cursor.Key()
		if btree.CompareRecordPrefix(rec, keyValues, cursor.KeySpecs) != 0 {
			break
		}
		var pk []format.Value
		if isPK {
			if len(rec.Values) >= nPK {
				pk = rec.Values[:nPK]
			}
		} else if len(rec.Values) >= len(keyValues)+nPK {
			pk = rec.Values[len(keyValues) : len(keyValues)+nPK]
		}
		if len(pk) == nPK && !(len(excludePK) > 0 && len(pk) == len(excludePK) && compareValuesPrefix(pk, excludePK) == 0) {
			conflicts = append(conflicts, CloneValues(pk))
		}
		if err := cursor.Next(ctx); err != nil {
			return nil, err
		}
	}
	return conflicts, nil
}

func deleteRowsForReplace(ctx context.Context, tx *pager.Tx, table *analyzer.Table, rowIDs []int64, pageSize, reserved uint32, cat Catalog, options FKOptions) error {
	for _, rowID := range rowIDs {
		cursor := btree.NewTableCursor(tx.AsReader(), pager.PageNo(table.RootPage))
		if err := cursor.SeekRowID(ctx, rowID); err != nil {
			cursor.Close()
			return err
		}
		if !cursor.Valid() {
			cursor.Close()
			continue
		}
		row, err := decodeTableRow(cursor.Payload(), table, rowID)
		cursor.Close()
		if err != nil {
			return err
		}
		for _, index := range table.Indexes {
			includes, err := indexIncludesRow(table, index, row.Values, nil)
			if err != nil {
				return err
			}
			if !includes {
				continue
			}
			deleter := &btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(index.RootPage), PageSize: pageSize, Reserved: reserved, KeySpecs: indexKeySpecs(table, index)}
			keyRec, err := buildIndexKeyRecord(table, index, row.Values, rowID, nil)
			if err != nil {
				return err
			}
			if err := deleter.Delete(ctx, keyRec); err != nil {
				return err
			}
		}
		deleter := &btree.Deleter{Tx: tx, RootPage: pager.PageNo(table.RootPage), PageSize: pageSize, Reserved: reserved}
		if err := deleter.Delete(ctx, rowID); err != nil {
			return err
		}
		// REPLACE is DELETE+INSERT. Parent FK actions (CASCADE/SET NULL/RESTRICT/
		// NO ACTION) must observe the deleted row exactly as a plain DELETE would.
		if options.Enabled && cat != nil {
			if err := onParentDelete(ctx, tx, cat, table, row.Values, pageSize, reserved, options); err != nil {
				return err
			}
		}
	}
	return nil
}

func decodeTableRow(payload []byte, table *analyzer.Table, rowID int64) (*Row, error) {
	return decodeTableRowInto(payload, table, rowID, nil, nil, nil, nil)
}

// decodeTableRowInto decodes a table record while reusing the supplied
// buffers. The returned row, its Values slice, and byte-backed values follow
// the Iterator ownership contract: callers that retain them must clone.
//
// The nil-buffer form is kept through decodeTableRow for mutation paths that
// need an independently owned row. Scans pass reusable buffers here so
// ordinary SELECTs avoid allocating a record, mapped table row, and Row for
// every tuple.
func decodeTableRowInto(payload []byte, table *analyzer.Table, rowID int64, decodedValues *[]format.Value, serialTypes *[]format.SerialType, mappedValues *[]format.Value, row *Row) (*Row, error) {
	onDisk := 0
	for _, column := range table.Columns {
		if columnIsOnDisk(column) {
			onDisk++
		}
	}
	decoded, _, err := format.DecodeRecordInto(payload, decodedValues, serialTypes)
	if err != nil {
		return nil, err
	}
	var values []format.Value
	if mappedValues == nil {
		values = make([]format.Value, len(table.Columns))
	} else {
		if cap(*mappedValues) >= len(table.Columns) {
			values = (*mappedValues)[:len(table.Columns)]
		} else {
			values = make([]format.Value, len(table.Columns))
		}
	}
	field := 0
	for i, column := range table.Columns {
		if !columnIsOnDisk(column) {
			values[i] = format.Value{Kind: format.ValueNull}
			continue
		}
		if field < len(decoded.Values) {
			values[i] = decoded.Values[field]
		} else {
			values[i] = format.Value{Kind: format.ValueNull}
		}
		field++
	}
	alias := analyzer.RowIDAlias(table)
	if alias >= 0 && alias < len(values) {
		values[alias] = format.Value{Kind: format.ValueInt, Int: rowID}
	}
	if err := computeVirtualGeneratedColumns(table, values, nil); err != nil {
		return nil, err
	}
	if decodedValues != nil {
		*decodedValues = decoded.Values
	}
	if mappedValues != nil {
		*mappedValues = values
	}
	if row == nil {
		row = &Row{}
	}
	row.Values = values
	row.RowID = rowID
	return row, nil
}

// columnIsOnDisk reports whether a column occupies a slot in the on-disk
// SQLite record. VIRTUAL generated columns are omitted; STORED generated
// columns and ordinary columns are persisted in declaration order.
func columnIsOnDisk(column analyzer.Column) bool {
	return column.Generated == nil || column.GeneratedStored
}

func encodeTableRecord(table *analyzer.Table, values []format.Value) []byte {
	alias := analyzer.RowIDAlias(table)
	stored := make([]format.Value, 0, len(table.Columns))
	for i, column := range table.Columns {
		if !columnIsOnDisk(column) {
			continue
		}
		var value format.Value
		if i < len(values) {
			value = values[i]
		}
		if i == alias {
			value = format.Value{Kind: format.ValueNull}
		}
		stored = append(stored, value)
	}
	return encodeRecord(stored)
}

func rowIDConflict(ctx context.Context, tx *pager.Tx, table *analyzer.Table, rowID int64, excludeRowID *int64, statementAction string) rowConstraintResult {
	if excludeRowID != nil && rowID == *excludeRowID {
		return rowConstraintResult{}
	}
	cursor := btree.NewTableCursor(tx.AsReader(), pager.PageNo(table.RootPage))
	defer cursor.Close()
	if err := cursor.SeekRowID(ctx, rowID); err != nil {
		return rowConstraintResult{Err: newConflictError(ConflictAbort, errs.ConstraintRowID, err.Error())}
	}
	if !cursor.Valid() {
		return rowConstraintResult{}
	}
	return newRowIDConflictResult(table, rowID, statementAction)
}

func newRowIDConflictResult(table *analyzer.Table, rowID int64, statementAction string) rowConstraintResult {
	alias := analyzer.RowIDAlias(table)
	name := "rowid"
	declaredAction := ""
	code := errs.ConstraintRowID
	if alias >= 0 {
		name = table.Columns[alias].Name
		declaredAction = table.Columns[alias].PrimaryKeyConflict
		code = errs.ConstraintPrimaryKey
	}
	action := normalizeConflictAction(statementAction, declaredAction)
	return rowConstraintResult{
		Err:               newConflictError(action, code, fmt.Sprintf("UNIQUE constraint failed: %s.%s", table.Name, name)),
		ConflictingRowIDs: []int64{rowID},
	}
}
