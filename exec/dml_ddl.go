package exec

import (
	"context"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/sql/analyzer"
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
	AddView(v *analyzer.View)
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
func (s catalogShim) RemoveTable(name string) { s.Catalog.RemoveTable(name) }

func (s catalogShim) RemoveIndex(name string) { s.Catalog.RemoveIndex(name) }

func (s catalogShim) AddView(v *analyzer.View) { s.Catalog.AddView(v) }

func (s catalogShim) RemoveView(name string) { s.Catalog.RemoveView(name) }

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
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	type pendingMove struct {
		rowID   int64
		payload []byte
	}
	matched := make(map[uint32]bool, len(moves))
	var pending []pendingMove
	if err := func() error {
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
			if len(row.Values) >= 4 && row.Values[3].Kind == format.ValueInt {
				oldPgno := uint32(row.Values[3].Int)
				if newPgno, ok := moves[oldPgno]; ok {
					row.Values[3] = format.Value{Kind: format.ValueInt, Int: int64(newPgno)}
					pending = append(pending, pendingMove{
						rowID:   cur.RowID(),
						payload: encodeRecord(row.Values),
					})
					matched[oldPgno] = true
				}
			}
			if err := cur.Next(ctx); err != nil {
				return err
			}
		}
		return nil
	}(); err != nil {
		return err
	}
	for oldPgno, newPgno := range moves {
		if !matched[oldPgno] {
			return fmt.Errorf("exec: auto-vacuum moved root %d to %d but no schema row references it", oldPgno, newPgno)
		}
	}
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
	for _, p := range pending {
		if err := deleter.Delete(ctx, p.rowID); err != nil {
			return err
		}
		if err := in.Insert(ctx, p.rowID, p.payload); err != nil {
			return err
		}
	}
	if err := refreshLargestRootPage(ctx, tx, schemaRoot, pageSize, reserved); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	committed = true
	return nil
}

// BuildIndexKeyRecord is the exported wrapper for buildIndexKeyRecord
// (used by the driver's REINDEX).
func BuildIndexKeyRecord(tbl *analyzer.Table, idx *analyzer.Index, vals []format.Value, rowID int64) ([]byte, error) {
	return buildIndexKeyRecord(tbl, idx, vals, rowID, nil)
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

// DecodeWithoutRowIDRecord is the exported wrapper for decodeWithoutRowIDRecord.
func DecodeWithoutRowIDRecord(tbl *analyzer.Table, rec format.Record) ([]format.Value, error) {
	return decodeWithoutRowIDRecord(tbl, rec)
}

// WithoutRowIDKeySpecs is the exported wrapper for withoutRowIDKeySpecs.
func WithoutRowIDKeySpecs(tbl *analyzer.Table) []btree.KeySpec {
	return withoutRowIDKeySpecs(tbl)
}

// UniqueColsForIndex is the exported wrapper for uniqueColsForIndex.
func UniqueColsForIndex(idx *analyzer.Index) int {
	return uniqueColsForIndex(idx)
}
