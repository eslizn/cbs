// Package vtab defines the virtual table interface.
//
// Modules implement table-valued functions that appear as regular tables to
// the query engine. FTS (full-text search) and RTree (spatial index) are
// the built-in modules; custom modules can be registered via the Registry.
package vtab

import (
	"context"
	"errors"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// Module is a virtual table factory. Each registered module creates Table
// instances on demand when referenced in a CREATE VIRTUAL TABLE statement.
type Module interface {
	Create(args []string) (Table, error)
}

// Table is one virtual table instance. Created by Module.Create.
type Table interface {
	Schema() *Schema
	Open(ctx context.Context) (Cursor, error)
	// Insert adds a row. row has the same length as Schema().Names.
	Insert(ctx context.Context, row []format.Value) error
	// Delete removes the row with the given rowid.
	Delete(ctx context.Context, rowid int64) error
	// Update replaces the row identified by rowid with the new row.
	Update(ctx context.Context, rowid int64, row []format.Value) error
}

// Cursor iterates over the rows of a virtual table. A single Cursor
// corresponds to one full scan.
type Cursor interface {
	// Next returns the next row, or (nil, nil) at end of results.
	Next(ctx context.Context) (*Row, error)
	Close(ctx context.Context) error
}

// Schema describes a virtual table's column names and type affinities.
type Schema struct {
	Names    []string
	Affinity []string
}

// Row is one virtual table row.
type Row struct {
	RowID  int64
	Values []format.Value
}

// Constraint is one WHERE term offered to BestIndex: column op value.
type Constraint struct {
	Column int          // column index
	Op     string       // "=", "<", "<=", ">", ">=", "IS"
	Value  format.Value // bound value (zero Value when unbound)
	Bound  bool
}

// OrderTerm is one ORDER BY term offered to BestIndex.
type OrderTerm struct {
	Column int
	Desc   bool
}

// IndexInfo carries the query constraints/order to the module and the
// module's acceptance back to the planner.
type IndexInfo struct {
	Constraints []Constraint
	OrderBy     []OrderTerm
	// Matches holds the WHERE MATCH terms (FTS5) with their evaluated
	// pattern text, filled by the driver before BestIndex.
	Matches []MatchConstraint
	// Plan: the module marks which constraints/order terms it can use.
	Used      []bool
	OrderUsed []bool
	Cost      float64
	IdxNum    int
	IdxStr    string
	// MatchCol/MatchPattern: the accepted MATCH constraint (FTS5 fills
	// these in BestIndex; OpenWithConstraints consumes them).
	MatchCol     int
	MatchPattern string
	// MatchUsed is true when BestIndex accepted a MATCH constraint
	// (distinct from Used, which covers the column-op constraints).
	MatchUsed bool
}

// BestIndexer is implemented by modules that can consume query
// constraints or order (e.g. FTS MATCH, rtree bounding boxes).
type BestIndexer interface {
	BestIndex(info *IndexInfo) error
}

// ConstrainedOpener is implemented by modules whose cursor construction
// depends on the constraints accepted by BestIndex (e.g. an rtree scan
// pruned to a bounding box). The driver calls OpenWithConstraints after
// BestIndex accepted constraints; modules without it fall back to Open.
type ConstrainedOpener interface {
	OpenWithConstraints(ctx context.Context, info *IndexInfo) (Cursor, error)
}

// Transactioner is implemented by modules with transactional state.
type Transactioner interface {
	Begin() error
	Commit() error
	Rollback() error
}

// Renamer is implemented by modules that need to know their table was
// renamed (ALTER TABLE ... RENAME TO).
type Renamer interface {
	Rename(newName string) error
}

// ShadowOwner is implemented by modules with shadow tables (FTS/RTree);
// the listed names are dropped together with the virtual table.
type ShadowOwner interface {
	ShadowTables() []string
}

// ShadowDDLer is implemented by persistent modules whose shadow tables
// the driver must create inside the CREATE VIRTUAL TABLE transaction
// (rtree). The returned statements are executed verbatim.
type ShadowDDLer interface {
	ShadowDDL() []string
}

// ShadowStore is the transactional handle a persistent module uses to
// read and write its shadow tables. It is implemented by the driver
// connection and injected into modules that implement Storer.
type ShadowStore interface {
	// ReadHandle returns a pager facade that reflects the connection's
	// current transaction state (dirty pages included).
	ReadHandle() pager.Pager
	// ShadowRoot returns the btree root page of the named shadow table
	// when it exists in the connection catalog.
	ShadowRoot(name string) (int64, bool)
	// WithTx runs fn inside a write transaction. When the driver is
	// executing a statement, fn joins the statement's transaction (so
	// shadow-table writes are atomic with the statement); otherwise a
	// dedicated transaction is started and committed.
	WithTx(ctx context.Context, fn func(ctx context.Context, tx *pager.Tx) error) error
}

// ExternalContentResolver is optionally implemented by a ShadowStore to
// describe an external content table's physical layout (column positions and
// INTEGER PRIMARY KEY / content_rowid column) for FTS5 content='tbl' mode.
type ExternalContentResolver interface {
	ExternalContentLayout(tblName string, cols []string, rowidCol string) (root int64, colIdxs []int, rowidIdx int, ok bool)
}

// Storer is implemented by modules whose data persists through shadow
// tables (RTree, FTS5). The driver injects the connection store after
// module creation and on every catalog reload.
type Storer interface {
	SetStore(store ShadowStore)
}

// ShadowInitializer is implemented by modules that need to initialize
// their shadow tables inside the CREATE VIRTUAL TABLE statement
// transaction (for example, writing the root node).
type ShadowInitializer interface {
	InitShadow(ctx context.Context, tx *pager.Tx, pageSize int, reserved uint32) error
}

// RowIDInsertReturner is implemented by modules whose rowid is implicit
// (FTS5 has no id column): Insert receives the explicit rowid value
// (NULL when omitted) separately from the column values.
type RowIDInsertReturner interface {
	InsertReturningRowID(ctx context.Context, rowID format.Value, row []format.Value) (int64, error)
}

// CommandColumn is implemented by modules whose table exposes a hidden
// column named after the table itself (FTS5's special-command column).
type CommandColumn interface {
	CommandColumn() string
}

// CommandHandler is implemented by modules that accept commands through
// INSERT INTO t(t) VALUES('cmd') (FTS5: rebuild, integrity-check, ...).
// row holds the evaluated values in column-list order.
type CommandHandler interface {
	Command(ctx context.Context, row []format.Value) error
}

// RowIDReturner is implemented by modules whose Insert assigns a
// meaningful rowid (RTree's id column); the driver uses the returned
// value for last_insert_rowid().
type RowIDReturner interface {
	InsertReturningRowID(ctx context.Context, row []format.Value) (int64, error)
}

// HiddenColumner is implemented by tables that expose hidden columns
// after their declared columns (FTS5: the table-name column and rank).
// The driver appends them to the analyzer table; SELECT * and DML
// column lists exclude them.
type HiddenColumner interface {
	HiddenColumns() []string
}

// HiddenValueGetter is implemented by cursors whose table exposes hidden
// columns; VtabScan appends the returned values to each row.
type HiddenValueGetter interface {
	HiddenValues(ctx context.Context) ([]format.Value, error)
}

// MatchStateProvider is implemented by FTS5 MATCH cursors; VtabScan
// registers the state in EvalContext.MatchFTS so residual MATCH
// predicates and the auxiliary functions can find it.
type MatchStateProvider interface {
	MatchState() *FTSMatchState
}

// ConflictSetter is implemented by modules that need the statement's
// conflict action (INSERT OR REPLACE / OR IGNORE / ...) to decide how
// to handle constraint violations. The driver calls it before
// evaluating each statement's rows.
type ConflictSetter interface {
	SetConflictAction(action string)
}

// Savepointer is implemented by modules with caches that depend on
// transaction state. The driver notifies them on SAVEPOINT / RELEASE /
// ROLLBACK TO so they can invalidate in-memory state that the pager
// has reverted.
type Savepointer interface {
	Savepoint(kind, name string) error
}

// ErrRowIgnored is returned by a module's Insert to ask the driver to
// skip the row without failing the statement (INSERT OR IGNORE).
var ErrRowIgnored = errors.New("vtab: row ignored by conflict action")

// FuncTable is a table-valued function usable directly in FROM:
//
//	SELECT ... FROM name(arg1, arg2, ...)
//
// The module supplies the result schema and opens a scan with the
// evaluated argument values. json_each/json_tree/jsonb_each/jsonb_tree
// are the built-in table-valued functions (implemented in the exec
// package, which registers them here).
type FuncTable interface {
	Schema() *Schema
	// OpenFunc starts a scan for the given evaluated argument values.
	OpenFunc(ctx context.Context, args []format.Value) (Cursor, error)
}

// TableFuncs maps table-valued function names to their modules.
var TableFuncs = map[string]FuncTable{}

// Registry maps virtual table module names to their implementations.
// Modules registered here are discoverable via CREATE VIRTUAL TABLE.
var Registry = map[string]Module{
	"fts3":  &FTS5Module{legacy: true},
	"fts4":  &FTS5Module{legacy: true},
	"fts5":  new(FTS5Module),
	"rtree": new(RTreeModule),
}
