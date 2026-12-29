package exec

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	sqlparser "github.com/eslizn/cbs/sql/parser"
)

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
	if MaxSchemaObjects > 0 && schemaCount >= MaxSchemaObjects {
		return ExecResult{}, fmt.Errorf("too many schema objects")
	}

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
				keyRec, err := buildIndexKeyRecordCols(ce.Table, ce.ColOrdinals, ce.Keys, rowVals, 0, nil)
				if err != nil {
					idxCur.Close()
					return ExecResult{}, err
				}
				if err := inserter.Insert(ctx, keyRec); err != nil {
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
				keyRec, err := buildIndexKeyRecordCols(ce.Table, ce.ColOrdinals, ce.Keys, row.Values, cur.RowID(), nil)
				if err != nil {
					cur.Close()
					return ExecResult{}, err
				}
				err = inserter.Insert(ctx, keyRec)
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
func buildIndexKeyRecord(table *analyzer.Table, index *analyzer.Index, rowValues []format.Value, rowID int64, evalContext *EvalContext) ([]byte, error) {
	if index == nil {
		return format.EncodeRecord(nil), nil
	}
	return buildSecondaryIndexKeyRecord(table, index.Columns, index.Keys, rowValues, rowID, evalContext)
}

// buildIndexKeyRecordCols is used when only column ordinals are available
// (autoindex creation before an analyzer.Index exists).
func buildIndexKeyRecordCols(table *analyzer.Table, colOrdinals []int, keys []ast.IndexKey, rowValues []format.Value, rowID int64, evalContext *EvalContext) ([]byte, error) {
	return buildSecondaryIndexKeyRecord(table, colOrdinals, keys, rowValues, rowID, evalContext)
}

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
	if sqlparser.MaxTriggerSteps > 0 && len(te.Stmt.Bodies) > sqlparser.MaxTriggerSteps {
		return ExecResult{}, fmt.Errorf("too many statements in trigger")
	}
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
	schemaCount := 0
	sc := btree.NewTableCursor(te.Tx.AsReader(), te.SchemaRoot)
	if err := sc.First(ctx); err != nil {
		sc.Close()
		return ExecResult{}, err
	}
	for sc.Valid() {
		schemaCount++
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
	if MaxSchemaObjects > 0 && schemaCount >= MaxSchemaObjects {
		return ExecResult{}, fmt.Errorf("too many schema objects")
	}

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
	schemaCount := 0
	sc := btree.NewTableCursor(ve.Tx.AsReader(), ve.SchemaRoot)
	if err := sc.First(ctx); err != nil {
		sc.Close()
		return ExecResult{}, err
	}
	for sc.Valid() {
		schemaCount++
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
	if MaxSchemaObjects > 0 && schemaCount >= MaxSchemaObjects {
		return ExecResult{}, fmt.Errorf("too many schema objects")
	}

	ins := &btree.SplittingInserter{
		Tx: ve.Tx, RootPage: ve.SchemaRoot,
		PageSize: ve.PageSize, Reserved: ve.Reserved,
	}
	if err := ins.Insert(ctx, maxRow+1, payload); err != nil {
		return ExecResult{}, err
	}
	ve.Catalog.AddView(&analyzer.View{
		Name:    ve.Stmt.Name,
		Columns: ve.Stmt.Columns,
		SQL:     ve.Stmt.SQL,
		Stmt:    ve.Stmt.Query,
	})
	return ExecResult{SchemaChanged: true}, nil
}
