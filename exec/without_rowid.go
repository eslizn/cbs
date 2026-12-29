package exec

import (
	"fmt"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

// withoutRowIDPrimaryKeyOrdinals returns PRIMARY KEY columns in declaration
// order for a WITHOUT ROWID table. SQLite stores those columns first in the
// index-btree record.
func withoutRowIDPrimaryKeyOrdinals(table *analyzer.Table) ([]int, error) {
	if table == nil {
		return nil, fmt.Errorf("exec: nil table")
	}
	var ordinals []int
	for i, column := range table.Columns {
		if column.PrimaryKey {
			ordinals = append(ordinals, i)
		}
	}
	for _, constraint := range table.Constraints {
		if constraint.Kind != analyzer.ConstraintPrimaryKey {
			continue
		}
		ordinals = ordinals[:0]
		keys := constraint.Keys
		if len(keys) == 0 {
			for _, name := range constraint.Cols {
				keys = append(keys, ast.IndexKey{Column: name})
			}
		}
		for _, key := range keys {
			ordinal := colIndex(table, key.Column)
			if ordinal < 0 {
				return nil, fmt.Errorf("exec: PRIMARY KEY column %q not found", key.Column)
			}
			ordinals = append(ordinals, ordinal)
		}
		break
	}
	if len(ordinals) == 0 {
		return nil, fmt.Errorf("PRIMARY KEY missing on table %s", table.Name)
	}
	return ordinals, nil
}

// withoutRowIDPayloadOrdinals returns non-PRIMARY-KEY columns in CREATE TABLE
// declaration order. They follow the PK columns in the WITHOUT ROWID record.
func withoutRowIDPayloadOrdinals(table *analyzer.Table, pkOrdinals []int) []int {
	isPK := make(map[int]struct{}, len(pkOrdinals))
	for _, ordinal := range pkOrdinals {
		isPK[ordinal] = struct{}{}
	}
	out := make([]int, 0, len(table.Columns)-len(pkOrdinals))
	for i := range table.Columns {
		if _, ok := isPK[i]; ok || !columnIsOnDisk(table.Columns[i]) {
			continue
		}
		out = append(out, i)
	}
	return out
}

func encodeWithoutRowIDRecord(table *analyzer.Table, values []format.Value) ([]byte, error) {
	pk, err := withoutRowIDPrimaryKeyOrdinals(table)
	if err != nil {
		return nil, err
	}
	payload := withoutRowIDPayloadOrdinals(table, pk)
	record := make([]format.Value, 0, len(pk)+len(payload))
	for _, ordinal := range pk {
		if ordinal < 0 || ordinal >= len(values) {
			record = append(record, format.Value{Kind: format.ValueNull})
			continue
		}
		record = append(record, values[ordinal])
	}
	for _, ordinal := range payload {
		if ordinal < 0 || ordinal >= len(values) {
			record = append(record, format.Value{Kind: format.ValueNull})
			continue
		}
		record = append(record, values[ordinal])
	}
	return format.EncodeRecord(record), nil
}

func decodeWithoutRowIDRecord(table *analyzer.Table, record format.Record) ([]format.Value, error) {
	pk, err := withoutRowIDPrimaryKeyOrdinals(table)
	if err != nil {
		return nil, err
	}
	payload := withoutRowIDPayloadOrdinals(table, pk)
	values := make([]format.Value, len(table.Columns))
	for i := range values {
		values[i] = format.Value{Kind: format.ValueNull}
	}
	field := 0
	for _, ordinal := range pk {
		if field < len(record.Values) {
			values[ordinal] = record.Values[field]
		}
		field++
	}
	for _, ordinal := range payload {
		if field < len(record.Values) {
			values[ordinal] = record.Values[field]
		}
		field++
	}
	if err := computeVirtualGeneratedColumns(table, values, nil); err != nil {
		return nil, err
	}
	return values, nil
}

func rejectWithoutRowIDNullPrimaryKey(table *analyzer.Table, values []format.Value) error {
	pk, err := withoutRowIDPrimaryKeyOrdinals(table)
	if err != nil {
		return err
	}
	for _, ordinal := range pk {
		if ordinal < 0 || ordinal >= len(values) || values[ordinal].Kind == format.ValueNull {
			name := "rowid"
			if ordinal >= 0 && ordinal < len(table.Columns) {
				name = table.Columns[ordinal].Name
			}
			return errs.New(errs.ConstraintNotNull,
				fmt.Sprintf("NOT NULL constraint failed: %s.%s", table.Name, name))
		}
	}
	return nil
}

func validateWithoutRowIDDefinition(statement *ast.CreateTableStmt) error {
	if statement == nil || !statement.WithoutRowid {
		return nil
	}
	if tableUsesAutoIncrement(statement) {
		return fmt.Errorf("AUTOINCREMENT not allowed on WITHOUT ROWID tables")
	}
	hasPK := false
	for _, column := range statement.Cols {
		if column.PrimaryKey {
			hasPK = true
			break
		}
	}
	if !hasPK {
		for _, constraint := range statement.Constraints {
			if constraint.Type == "PRIMARY KEY" || strings.EqualFold(constraint.Type, "PRIMARY KEY") {
				hasPK = true
				break
			}
		}
	}
	if !hasPK {
		return fmt.Errorf("PRIMARY KEY missing on table %s", statement.Name)
	}
	return nil
}

// buildSecondaryIndexKeyRecord builds a secondary-index payload. Rowid tables
// append the integer rowid; WITHOUT ROWID tables append the primary-key
// columns in PK order.
//
// When keys is non-nil, expression terms (Keys[i].Expr) are evaluated against
// rowValues; column terms use colOrdinals[i]. Expression ordinals are stored
// as -2 in the catalog to match SQLite's index_xinfo cid.
func buildSecondaryIndexKeyRecord(table *analyzer.Table, colOrdinals []int, keys []ast.IndexKey, rowValues []format.Value, rowID int64, evalContext *EvalContext) ([]byte, error) {
	n := len(colOrdinals)
	if len(keys) > n {
		n = len(keys)
	}
	key := make([]format.Value, 0, n+4)
	for i := 0; i < n; i++ {
		// Prefer column ordinals for simple keys. Expression keys (Column=="")
		// evaluate Keys[i].Expr; ColumnRef keys still carry Expr but must use
		// the stored column value so affinity/encoding matches SQLite.
		if i < len(keys) && keys[i].Column == "" && keys[i].Expr != nil {
			v, err := evalIndexKeyExpr(table, keys[i].Expr, rowValues, evalContext)
			if err != nil {
				return nil, err
			}
			key = append(key, v)
			continue
		}
		ci := -1
		if i < len(colOrdinals) {
			ci = colOrdinals[i]
		}
		if ci >= 0 && ci < len(rowValues) {
			key = append(key, rowValues[ci])
		} else {
			key = append(key, format.Value{Kind: format.ValueNull})
		}
	}
	if table != nil && table.WithoutRowID {
		pk, err := withoutRowIDPrimaryKeyOrdinals(table)
		if err != nil {
			return nil, err
		}
		for _, ordinal := range pk {
			if ordinal >= 0 && ordinal < len(rowValues) {
				key = append(key, rowValues[ordinal])
			} else {
				key = append(key, format.Value{Kind: format.ValueNull})
			}
		}
		return format.EncodeRecord(key), nil
	}
	key = append(key, format.Value{Kind: format.ValueInt, Int: rowID})
	return format.EncodeRecord(key), nil
}

func evalIndexKeyExpr(table *analyzer.Table, expression ast.Expr, rowValues []format.Value, evalContext *EvalContext) (format.Value, error) {
	if expression == nil {
		return format.Value{Kind: format.ValueNull}, nil
	}
	if err := resolveConstraintColumns(expression, table); err != nil {
		return format.Value{}, err
	}
	evaluator, err := Compile(expression)
	if err != nil {
		return format.Value{}, err
	}
	return evaluator(&Row{Values: rowValues}, evalContext)
}

// indexKeyValues returns the leading user-key values for an index entry.
func indexKeyValues(table *analyzer.Table, index *analyzer.Index, rowValues []format.Value, evalContext *EvalContext) ([]format.Value, error) {
	if index == nil {
		return nil, nil
	}
	n := len(index.Columns)
	if len(index.Keys) > n {
		n = len(index.Keys)
	}
	out := make([]format.Value, 0, n)
	for i := 0; i < n; i++ {
		if i < len(index.Keys) && index.Keys[i].Column == "" && index.Keys[i].Expr != nil {
			v, err := evalIndexKeyExpr(table, index.Keys[i].Expr, rowValues, evalContext)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			continue
		}
		if i >= len(index.Columns) {
			out = append(out, format.Value{Kind: format.ValueNull})
			continue
		}
		ci := index.Columns[i]
		if ci >= 0 && ci < len(rowValues) {
			out = append(out, rowValues[ci])
		} else {
			out = append(out, format.Value{Kind: format.ValueNull})
		}
	}
	return out, nil
}

// primaryKeyValues extracts WITHOUT ROWID PK values from a full row.
func primaryKeyValues(table *analyzer.Table, values []format.Value) ([]format.Value, error) {
	pk, err := withoutRowIDPrimaryKeyOrdinals(table)
	if err != nil {
		return nil, err
	}
	out := make([]format.Value, len(pk))
	for i, ordinal := range pk {
		if ordinal >= 0 && ordinal < len(values) {
			out[i] = values[ordinal]
		}
	}
	return out, nil
}
