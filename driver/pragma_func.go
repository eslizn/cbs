package driver

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
	"time"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/vtab"
)

// Table-valued PRAGMA functions (SQLite's pragma_index_list('t'),
// pragma_table_info('t'), ...). GORM's Migrator.GetIndexes issues exactly
// this form, so the driver implements the family on top of the same row
// builders as the statement-form PRAGMA path.
//
// The modules are stateless singletons registered in vtab.TableFuncs; the
// statement's catalog is handed over at scan time through pragmaFuncTable
// (set by the planner from analyzer.Table.FuncCatalog).

type pragmaFuncModule struct {
	kind string // index_list, index_info, index_xinfo, table_info, ...
}

var pragmaFuncSchemas = map[string]*vtab.Schema{
	"pragma_index_list": {
		Names:    []string{"seq", "name", "unique", "origin", "partial"},
		Affinity: []string{"INTEGER", "", "INTEGER", "", "INTEGER"},
	},
	"pragma_index_info": {
		Names:    []string{"seqno", "cid", "name"},
		Affinity: []string{"INTEGER", "INTEGER", ""},
	},
	"pragma_index_xinfo": {
		Names:    []string{"seqno", "cid", "name", "desc", "coll", "key"},
		Affinity: []string{"INTEGER", "INTEGER", "", "INTEGER", "", "INTEGER"},
	},
	"pragma_table_info": {
		Names:    []string{"cid", "name", "type", "notnull", "dflt_value", "pk"},
		Affinity: []string{"INTEGER", "", "", "INTEGER", "", "INTEGER"},
	},
	"pragma_table_xinfo": {
		Names:    []string{"cid", "name", "type", "notnull", "dflt_value", "pk", "hidden"},
		Affinity: []string{"INTEGER", "", "", "INTEGER", "", "INTEGER", "INTEGER"},
	},
	"pragma_foreign_key_list": {
		Names:    []string{"id", "seq", "table", "from", "to", "on_update", "on_delete", "match"},
		Affinity: []string{"INTEGER", "INTEGER", "", "", "", "", "", ""},
	},
}

func init() {
	for name := range pragmaFuncSchemas {
		vtab.TableFuncs[name] = &pragmaFuncModule{kind: strings.TrimPrefix(name, "pragma_")}
	}
}

// pragmaFuncTable is implemented by pragmaFuncModule so the planner can
// pass the statement's catalog to the module: table-valued pragmas resolve
// their table/index arguments against the live schema.
type pragmaFuncTable interface {
	vtab.FuncTable
	OpenFuncIn(ctx context.Context, args []format.Value, cat *analyzer.Catalog) (vtab.Cursor, error)
}

func (m *pragmaFuncModule) Schema() *vtab.Schema {
	return pragmaFuncSchemas["pragma_"+m.kind]
}

// OpenFunc is the connection-free fallback (json_each-style). Pragma
// table functions need the catalog, so the driver path always goes through
// OpenFuncIn.
func (m *pragmaFuncModule) OpenFunc(ctx context.Context, args []format.Value) (vtab.Cursor, error) {
	return nil, fmt.Errorf("driver: PRAGMA %s table function requires a connection", m.kind)
}

func (m *pragmaFuncModule) OpenFuncIn(ctx context.Context, args []format.Value, cat *analyzer.Catalog) (vtab.Cursor, error) {
	if len(args) == 0 || args[0].Kind == format.ValueNull {
		return &pragmaRowsCursor{}, nil
	}
	name := string(args[0].Bytes)
	if name == "" {
		return &pragmaRowsCursor{}, nil
	}
	var rows [][]driver.Value
	switch m.kind {
	case "index_list":
		rows = pragmaIndexListRows(cat.Lookup(name))
	case "table_info":
		rows = pragmaTableInfoRows(cat.Lookup(name), false)
	case "table_xinfo":
		rows = pragmaTableInfoRows(cat.Lookup(name), true)
	case "foreign_key_list":
		rows = pragmaForeignKeyListRows(cat, cat.Lookup(name))
	case "index_info", "index_xinfo":
		rows = pragmaIndexInfoRows(cat, name, m.kind == "index_xinfo")
	}
	values := make([][]format.Value, 0, len(rows))
	for _, row := range rows {
		values = append(values, driverRowToFormat(row))
	}
	return &pragmaRowsCursor{rows: values}, nil
}

// pragmaRowsCursor iterates the materialized pragma rows.
type pragmaRowsCursor struct {
	rows [][]format.Value
	pos  int
}

func (c *pragmaRowsCursor) Next(ctx context.Context) (*vtab.Row, error) {
	if c.pos >= len(c.rows) {
		return nil, nil
	}
	c.pos++
	return &vtab.Row{RowID: int64(c.pos), Values: c.rows[c.pos-1]}, nil
}

func (c *pragmaRowsCursor) Close(ctx context.Context) error { return nil }

// driverRowToFormat converts one database/sql driver row into format.Value.
func driverRowToFormat(row []driver.Value) []format.Value {
	out := make([]format.Value, len(row))
	for i, v := range row {
		switch x := v.(type) {
		case nil:
			out[i] = format.Value{Kind: format.ValueNull}
		case int64:
			out[i] = format.Value{Kind: format.ValueInt, Int: x}
		case float64:
			out[i] = format.Value{Kind: format.ValueFloat, Float: x}
		case bool:
			out[i] = format.Value{Kind: format.ValueInt, Int: boolToInt64(x)}
		case string:
			out[i] = format.Value{Kind: format.ValueText, Bytes: []byte(x)}
		case []byte:
			out[i] = format.Value{Kind: format.ValueBlob, Bytes: x}
		case time.Time:
			out[i] = format.Value{Kind: format.ValueText, Bytes: []byte(x.Format(time.RFC3339Nano))}
		default:
			out[i] = format.Value{Kind: format.ValueText, Bytes: []byte(fmt.Sprint(x))}
		}
	}
	return out
}

// pragmaTableInfoRows builds the PRAGMA table_info / table_xinfo rows for a
// table (nil table yields the empty result SQLite returns for a missing
// name).
func pragmaTableInfoRows(table *analyzer.Table, xinfo bool) [][]driver.Value {
	if table == nil {
		return nil
	}
	primaryKeyOrdinals := tablePrimaryKeyOrdinals(table)
	rows := make([][]driver.Value, 0, len(table.Columns))
	for i, column := range table.Columns {
		pk := primaryKeyOrdinals[i]
		notNull := column.NotNull
		// WITHOUT ROWID primary-key columns are implicitly NOT NULL
		// (SQLite reports notnull=1 for them).
		if table.WithoutRowID && pk > 0 {
			notNull = true
		}
		entry := []driver.Value{int64(i), column.Name, column.DeclType, boolToInt64(notNull), defaultValueSQL(column.Default), pk}
		if xinfo {
			hidden := int64(0)
			if column.Generated != nil {
				hidden = 2
				if column.GeneratedStored {
					hidden = 3
				}
			}
			entry = append(entry, hidden)
		}
		rows = append(rows, entry)
	}
	return rows
}

// pragmaIndexListRows builds the PRAGMA index_list rows for a table.
func pragmaIndexListRows(table *analyzer.Table) [][]driver.Value {
	rows := make([][]driver.Value, 0)
	if table == nil {
		return rows
	}
	// SQLite exposes the most recently created index first, including
	// implicit indexes that predate later explicit ones.
	for i := len(table.Indexes) - 1; i >= 0; i-- {
		index := table.Indexes[i]
		origin := index.Origin
		if origin == "" {
			origin = "c"
		}
		partial := int64(0)
		if index.Where != nil {
			partial = 1
		}
		rows = append(rows, []driver.Value{int64(len(rows)), index.Name, boolToInt64(index.Unique), origin, partial})
	}
	// WITHOUT ROWID tables always declare a primary key and expose its
	// autoindex after explicit indexes with sequential seq numbering.
	if table.WithoutRowID {
		rows = append(rows, []driver.Value{int64(len(rows)), "sqlite_autoindex_" + table.Name + "_1", int64(1), "pk", int64(0)})
	}
	return rows
}

// pragmaForeignKeyListRows builds the PRAGMA foreign_key_list rows for a
// table.
func pragmaForeignKeyListRows(cat *analyzer.Catalog, table *analyzer.Table) [][]driver.Value {
	rows := make([][]driver.Value, 0)
	if table == nil {
		return rows
	}
	fkID := 0
	for _, constraint := range table.Constraints {
		if constraint.Kind != analyzer.ConstraintForeignKey {
			continue
		}
		parentColumns := constraint.FCols
		if len(parentColumns) == 0 && cat != nil {
			parent := cat.Lookup(constraint.FTable)
			if parent != nil {
				ordinals := tablePrimaryKeyOrdinals(parent)
				for pos := 1; pos <= len(ordinals); pos++ {
					for i, ordinal := range ordinals {
						if int(ordinal) == pos && i < len(parent.Columns) {
							parentColumns = append(parentColumns, parent.Columns[i].Name)
							break
						}
					}
				}
			}
		}
		for seq, from := range constraint.Cols {
			to := ""
			if seq < len(parentColumns) {
				to = parentColumns[seq]
			}
			// SQLite accepts MATCH names but implements MATCH SIMPLE for
			// all of them, and foreign_key_list reports that effective
			// mode as NONE (including explicit MATCH SIMPLE).
			match := "NONE"
			rows = append(rows, []driver.Value{int64(fkID), int64(seq), constraint.FTable, from, to, fkActionName(constraint.OnUpdate), fkActionName(constraint.OnDelete), match})
		}
		fkID++
	}
	return rows
}

// pragmaIndexInfoRows builds the PRAGMA index_info / index_xinfo rows for
// an index found by name anywhere in the catalog.
func pragmaIndexInfoRows(cat *analyzer.Catalog, name string, xinfo bool) [][]driver.Value {
	var index *analyzer.Index
	if cat == nil {
		return make([][]driver.Value, 0)
	}
	for _, table := range cat.Tables() {
		for _, candidate := range table.Indexes {
			if strings.EqualFold(candidate.Name, name) {
				index = candidate
				break
			}
		}
		if index != nil {
			break
		}
		// WITHOUT ROWID tables expose their primary-key autoindex.
		if table.WithoutRowID && strings.EqualFold(name, "sqlite_autoindex_"+table.Name+"_1") {
			ordinals := tablePrimaryKeyOrdinals(table)
			cols := make([]int, 0, len(ordinals))
			// PK ordinal 1 first, then 2, ...
			for pos := 1; pos <= len(ordinals); pos++ {
				for i, ordinal := range ordinals {
					if int(ordinal) == pos {
						cols = append(cols, i)
					}
				}
			}
			index = &analyzer.Index{Name: name, Table: table.Name, Columns: cols, Unique: true, Origin: "pk"}
			break
		}
	}
	if !xinfo {
		rows := make([][]driver.Value, 0)
		if index != nil {
			table := cat.Lookup(index.Table)
			for seq, ordinal := range index.Columns {
				if seq < len(index.Keys) && index.Keys[seq].Column == "" && index.Keys[seq].Expr != nil {
					rows = append(rows, []driver.Value{int64(seq), int64(-2), nil})
					continue
				}
				if table != nil && ordinal >= 0 && ordinal < len(table.Columns) {
					rows = append(rows, []driver.Value{int64(seq), int64(ordinal), table.Columns[ordinal].Name})
				}
			}
		}
		return rows
	}
	rows := make([][]driver.Value, 0)
	if index != nil {
		table := cat.Lookup(index.Table)
		for seq, ordinal := range index.Columns {
			desc, collate := int64(0), "BINARY"
			var name any
			if table != nil && ordinal >= 0 && ordinal < len(table.Columns) {
				name = table.Columns[ordinal].Name
				collate = table.Columns[ordinal].Collation
			}
			if seq < len(index.Keys) {
				if index.Keys[seq].Desc {
					desc = 1
				}
				if index.Keys[seq].Collate != "" {
					collate = index.Keys[seq].Collate
				}
				if index.Keys[seq].Expr != nil && index.Keys[seq].Column == "" {
					ordinal = -2
					name = nil
				}
			}
			if collate == "" {
				collate = "BINARY"
			}
			if ordinal < 0 && name == nil && !(seq < len(index.Keys) && index.Keys[seq].Column == "" && index.Keys[seq].Expr != nil) {
				continue
			}
			cid := int64(ordinal)
			if seq < len(index.Keys) && index.Keys[seq].Column == "" && index.Keys[seq].Expr != nil {
				cid = -2
			}
			rows = append(rows, []driver.Value{int64(seq), cid, name, desc, collate, int64(1)})
		}
		// Rowid tables append the rowid as an auxiliary (non-key) field
		// to every secondary index record. SQLite exposes that physical
		// suffix through index_xinfo with cid=-1 and key=0.
		// WITHOUT ROWID tables append the primary-key columns instead.
		if table != nil && !table.WithoutRowID {
			rows = append(rows, []driver.Value{int64(len(index.Columns)), int64(-1), nil, int64(0), "BINARY", int64(0)})
		}
		if table != nil && table.WithoutRowID && index.Origin != "pk" {
			pkOrdinals := make([]int, 0)
			for i, column := range table.Columns {
				if column.PrimaryKey {
					pkOrdinals = append(pkOrdinals, i)
				}
			}
			for _, constraint := range table.Constraints {
				if constraint.Kind != analyzer.ConstraintPrimaryKey {
					continue
				}
				pkOrdinals = pkOrdinals[:0]
				keys := constraint.Keys
				if len(keys) == 0 {
					for _, name := range constraint.Cols {
						keys = append(keys, ast.IndexKey{Column: name})
					}
				}
				for _, key := range keys {
					for i, column := range table.Columns {
						if strings.EqualFold(column.Name, key.Column) {
							pkOrdinals = append(pkOrdinals, i)
							break
						}
					}
				}
				break
			}
			seq := len(index.Columns)
			for _, ordinal := range pkOrdinals {
				if ordinal < 0 || ordinal >= len(table.Columns) {
					continue
				}
				collate := table.Columns[ordinal].Collation
				if collate == "" {
					collate = "BINARY"
				}
				rows = append(rows, []driver.Value{int64(seq), int64(ordinal), table.Columns[ordinal].Name, int64(0), collate, int64(0)})
				seq++
			}
		}
	}
	return rows
}
