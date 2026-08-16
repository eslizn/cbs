// Package exec is the cbs query executor.
//
// Execution is tree-walking, not VDBE. Each node implements Iterator (Open
// / Next / Close); the rows flow up through Filter / Project / Sort /
// Limit on top of the leaf TableScan.
//
// Reference: docs/design/05-planner-executor.md
package exec

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/vtab"
)

// Runtime holds SQL-visible state owned by one physical database connection.
// It is deliberately independent from driver.Conn so exec remains reusable.
type Runtime struct {
	mu               sync.RWMutex
	lastInsertRowID  int64
	changes          int64
	totalChanges     int64
	pragmas          map[string]format.Value
	limits           map[string]int64
	functions        map[string]*ScalarSpec
	collations       map[string]CollationFunc
	attachments      map[string]any
	transaction      []string
	lastStatementErr error
}

type CollationFunc func(a, b []byte) int

func NewRuntime() *Runtime {
	return &Runtime{
		pragmas: make(map[string]format.Value), limits: make(map[string]int64),
		functions: make(map[string]*ScalarSpec), collations: make(map[string]CollationFunc),
		attachments: make(map[string]any),
	}
}

func (r *Runtime) LastInsertRowID() int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lastInsertRowID
}
func (r *Runtime) Changes() int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.changes
}
func (r *Runtime) TotalChanges() int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.totalChanges
}
func (r *Runtime) RecordStatement(changes int64, lastInsertRowID *int64) {
	r.RecordStatementOutcome(changes, changes, lastInsertRowID)
}
func (r *Runtime) RecordStatementOutcome(changes, totalDelta int64, lastInsertRowID *int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.changes = changes
	r.totalChanges += totalDelta
	if lastInsertRowID != nil {
		r.lastInsertRowID = *lastInsertRowID
	}
}
func (r *Runtime) RecordStatementFailure() {
	r.mu.Lock()
	r.changes = 0
	r.mu.Unlock()
}

func (r *Runtime) SetPragma(name string, v format.Value) {
	r.mu.Lock()
	r.pragmas[strings.ToLower(name)] = v
	r.mu.Unlock()
}
func (r *Runtime) Pragma(name string) (format.Value, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.pragmas[strings.ToLower(name)]
	return v, ok
}
func (r *Runtime) SetLimit(name string, v int64) {
	r.mu.Lock()
	r.limits[strings.ToLower(name)] = v
	r.mu.Unlock()
}
func (r *Runtime) Limit(name string) (int64, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.limits[strings.ToLower(name)]
	return v, ok
}
func (r *Runtime) RegisterScalar(spec *ScalarSpec) {
	r.mu.Lock()
	r.functions[strings.ToUpper(spec.Name)] = spec
	r.mu.Unlock()
}
func (r *Runtime) Scalar(name string) (*ScalarSpec, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	spec, ok := r.functions[strings.ToUpper(name)]
	return spec, ok
}
func (r *Runtime) RegisterCollation(name string, fn CollationFunc) {
	r.mu.Lock()
	r.collations[strings.ToUpper(name)] = fn
	r.mu.Unlock()
}
func (r *Runtime) Collation(name string) (CollationFunc, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	fn, ok := r.collations[strings.ToUpper(name)]
	return fn, ok
}
func (r *Runtime) Attach(name string, value any) {
	r.mu.Lock()
	r.attachments[strings.ToLower(name)] = value
	r.mu.Unlock()
}
func (r *Runtime) Detach(name string) {
	r.mu.Lock()
	delete(r.attachments, strings.ToLower(name))
	r.mu.Unlock()
}
func (r *Runtime) Attachment(name string) (any, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.attachments[strings.ToLower(name)]
	return v, ok
}
func (r *Runtime) PushTransaction(name string) {
	r.mu.Lock()
	r.transaction = append(r.transaction, name)
	r.mu.Unlock()
}
func (r *Runtime) PopTransaction() {
	r.mu.Lock()
	if len(r.transaction) > 0 {
		r.transaction = r.transaction[:len(r.transaction)-1]
	}
	r.mu.Unlock()
}
func (r *Runtime) StatementError() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lastStatementErr
}

// EvalContext carries bound values and connection/statement state through all
// expression evaluation paths.
type EvalContext struct {
	Context       context.Context
	Params        []format.Value
	Runtime       *Runtime
	StatementTime time.Time

	// MatchFTS holds the FTS5 MATCH state of each scanned source,
	// indexed by the analyzer source index. Registered by VtabScan at
	// open time; read by residual MATCH predicates and the FTS5
	// auxiliary functions (bm25/highlight/snippet).
	MatchFTS []*vtab.FTSMatchState

	// OuterRow is the current row of the enclosing query while a
	// correlated subquery evaluates (ResolvedColumn.Outer references).
	OuterRow *Row

	// outerRowStack saves previous OuterRow bindings for nested
	// correlated evaluations.
	outerRowStack []*Row
}

func NewEvalContext(ctx context.Context, params []format.Value, runtime *Runtime) *EvalContext {
	if ctx == nil {
		ctx = context.Background()
	}
	if runtime == nil {
		runtime = NewRuntime()
	}
	return &EvalContext{Context: ctx, Params: params, Runtime: runtime, StatementTime: time.Now()}
}

// Sentinel errors.
var (
	ErrEvalUnsupportedExpr = errors.New("exec: unsupported expression")
)

// Row carries one tuple. A Row returned by Iterator.Next, including its Values
// and byte-backed values, is valid only until the iterator's next Next call.
// Consumers that retain a row must clone it with CloneRow or RowArena.Clone.
type Row struct {
	Values []format.Value
	// RowID carries the source rowid of the row when the producing scan
	// knows it (FTS5 MATCH cursors, table scans). It survives CloneRow
	// and the sort spill so expression evaluation after buffering
	// operators can still identify the originating row.
	RowID int64
}

func CloneValue(value format.Value) format.Value {
	if value.Kind == format.ValueText || value.Kind == format.ValueBlob {
		value.Bytes = append([]byte(nil), value.Bytes...)
	}
	return value
}

func CloneValues(values []format.Value) []format.Value {
	cloned := make([]format.Value, len(values))
	for i, value := range values {
		cloned[i] = CloneValue(value)
	}
	return cloned
}

func CloneRow(row *Row) *Row {
	if row == nil {
		return nil
	}
	return &Row{Values: CloneValues(row.Values), RowID: row.RowID}
}

// RowArena groups retained row allocations and releases them together.
type RowArena struct {
	rows []*Row
}

func (a *RowArena) Clone(row *Row) *Row {
	cloned := CloneRow(row)
	a.rows = append(a.rows, cloned)
	return cloned
}

func (a *RowArena) Reset() { a.rows = a.rows[:0] }

// Schema describes the columns produced by an Iterator.
type Schema struct {
	Names []string
}

// Iterator is the tree-walking row source.
type Iterator interface {
	Open(ctx context.Context) error
	Next(ctx context.Context) (*Row, error) // returns (nil, nil) at EOF
	Close(ctx context.Context) error
	Schema() *Schema
}
