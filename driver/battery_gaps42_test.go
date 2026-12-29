// Gap-closing battery tests (task 53 continuation) part 42: custom vtab
// lifecycle through database/sql, WITHOUT ROWID REINDEX/ANALYZE edges,
// window-frame boundaries, JSON set/remove paths, trigger SELECT/RAISE
// bodies and assorted driver DDL/DML edges.
package driver_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/vtab"
)

// memTable42 is an in-memory vtab.Table with an implicit rowid, a
// special-command column and a command handler. Registering it in
// vtab.Registry exercises the driver's execVtabInsert/Update/Delete
// routing that built-in modules (fts5, rtree) do not reach.
type memModule42 struct{}

type memTable42 struct {
	mu       sync.Mutex
	name     string
	rows     []memRow42
	cmds     []string
	conflict string
}

type memRow42 struct {
	id int64
	a  int64
	b  string
}

func (memModule42) Create(args []string) (vtab.Table, error) {
	name := "memtab42"
	if len(args) > 0 {
		name = args[0]
	}
	return &memTable42{name: name}, nil
}

func (t *memTable42) Schema() *vtab.Schema {
	return &vtab.Schema{Names: []string{"a", "b"}, Affinity: []string{"INTEGER", "TEXT"}}
}

func (t *memTable42) CommandColumn() string { return t.name }

func (t *memTable42) Command(_ context.Context, row []format.Value) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, v := range row {
		t.cmds = append(t.cmds, string(v.Bytes))
	}
	return nil
}

func (t *memTable42) SetConflictAction(action string) {
	t.mu.Lock()
	t.conflict = action
	t.mu.Unlock()
}

func (t *memTable42) Insert(_ context.Context, row []format.Value) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rows = append(t.rows, memRow42{id: int64(len(t.rows) + 1), a: row[0].Int, b: string(row[1].Bytes)})
	return nil
}

func (t *memTable42) HiddenColumns() []string { return []string{t.name} }

func (t *memTable42) Open(context.Context) (vtab.Cursor, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return &memCursor42{rows: append([]memRow42(nil), t.rows...)}, nil
}

func (t *memTable42) InsertReturningRowID(_ context.Context, rowID format.Value, row []format.Value) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	id := int64(len(t.rows) + 1)
	if rowID.Kind == format.ValueInt {
		id = rowID.Int
	}
	rowv := memRow42{id: id}
	if len(row) > 0 && row[0].Kind == format.ValueInt {
		rowv.a = row[0].Int
	}
	if len(row) > 1 && row[1].Kind == format.ValueText {
		rowv.b = string(row[1].Bytes)
	}
	t.rows = append(t.rows, rowv)
	return id, nil
}

func (t *memTable42) Update(_ context.Context, rowid int64, row []format.Value) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.rows {
		if t.rows[i].id == rowid {
			if len(row) > 0 && row[0].Kind == format.ValueInt {
				t.rows[i].a = row[0].Int
			}
			if len(row) > 1 && row[1].Kind == format.ValueText {
				t.rows[i].b = string(row[1].Bytes)
			}
			return nil
		}
	}
	return vtab.ErrRowIgnored
}

func (t *memTable42) Delete(_ context.Context, rowid int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.rows {
		if t.rows[i].id == rowid {
			t.rows = append(t.rows[:i], t.rows[i+1:]...)
			return nil
		}
	}
	return vtab.ErrRowIgnored
}

type memCursor42 struct {
	rows []memRow42
	idx  int
}

func (c *memCursor42) Next(context.Context) (*vtab.Row, error) {
	if c.idx >= len(c.rows) {
		return nil, nil
	}
	r := c.rows[c.idx]
	c.idx++
	return &vtab.Row{RowID: r.id, Values: []format.Value{
		{Kind: format.ValueInt, Int: r.a},
		{Kind: format.ValueText, Bytes: []byte(r.b)},
	}}, nil
}

func (c *memCursor42) Close(context.Context) error { return nil }

// TestBattery42_CustomVtabLifecycle drives INSERT (VALUES/SELECT/rowid/
// command), SELECT scan, UPDATE and DELETE through the driver's vtab.Table
// routing (execVtabInsert/execVtabUpdate/execVtabDelete and VtabScan).
func TestBattery42_CustomVtabLifecycle(t *testing.T) {
	vtab.Registry["memtab42"] = memModule42{}
	t.Cleanup(func() { delete(vtab.Registry, "memtab42") })
	db := batteryDB(t)
	db.SetMaxOpenConns(1)

	batteryOK(t, db,
		"CREATE VIRTUAL TABLE vt USING memtab42(a, b)",
		"INSERT INTO vt(a, b) VALUES (1, 'one'), (2, 'two')",
		"INSERT INTO vt SELECT 3, 'three'",
		"INSERT INTO vt(rowid, a, b) VALUES (50, 4, 'four')",
		"INSERT INTO vt(vt) VALUES ('rebuild')",
		"INSERT OR REPLACE INTO vt(a, b) VALUES (7, 'seven')",
		"INSERT OR REPLACE INTO vt(vt) VALUES ('optimize')",
	)
	batteryVal(t, db, "SELECT count(*) FROM vt", int64(5))
	batteryVal(t, db, "SELECT a FROM vt WHERE rowid = 50", int64(4))
	batteryVal(t, db, "SELECT b FROM vt WHERE a = 3", "three")
	batteryVal(t, db, "SELECT a FROM vt WHERE b = 'seven'", int64(7))
	batteryOK(t, db,
		"UPDATE vt SET b = 'two!' WHERE a = 2",
		"DELETE FROM vt WHERE a = 1",
	)
	batteryVal(t, db, "SELECT count(*) FROM vt", int64(4))
	batteryVal(t, db, "SELECT b FROM vt WHERE a = 2", "two!")
}

// TestBattery42_ConflictActions drives OR FAIL / OR ROLLBACK / OR ABORT
// conflicts on implicit and explicit transactions (withTx conflict paths).
func TestBattery42_ConflictActions(t *testing.T) {
	db := batteryDB(t)
	db.SetMaxOpenConns(1)
	batteryOK(t, db,
		"CREATE TABLE u(a INTEGER UNIQUE)",
		"INSERT INTO u VALUES (1)",
	)
	// Implicit tx: FAIL and ROLLBACK conflicts still report the error.
	batteryErr(t, db, "INSERT OR FAIL INTO u VALUES (1)", "UNIQUE constraint failed")
	batteryVal(t, db, "SELECT count(*) FROM u", int64(1))
	batteryErr(t, db, "INSERT OR ROLLBACK INTO u VALUES (1)", "UNIQUE constraint failed")
	batteryVal(t, db, "SELECT count(*) FROM u", int64(1))
	// Explicit tx: OR FAIL keeps the transaction usable.
	batteryOK(t, db, "BEGIN")
	batteryErr(t, db, "INSERT OR FAIL INTO u VALUES (1)", "UNIQUE constraint failed")
	batteryOK(t, db, "INSERT INTO u VALUES (2)")
	batteryOK(t, db, "COMMIT")
	batteryVal(t, db, "SELECT count(*) FROM u", int64(2))
	// Explicit tx: OR ABORT keeps the transaction usable.
	batteryOK(t, db, "BEGIN")
	batteryErr(t, db, "INSERT OR ABORT INTO u VALUES (1)", "UNIQUE constraint failed")
	batteryOK(t, db, "INSERT INTO u VALUES (3)")
	batteryOK(t, db, "COMMIT")
	batteryVal(t, db, "SELECT count(*) FROM u", int64(3))
	// Explicit tx: OR ROLLBACK aborts the whole transaction.
	batteryOK(t, db, "BEGIN")
	batteryErr(t, db, "INSERT OR ROLLBACK INTO u VALUES (1)", "UNIQUE constraint failed")
	batteryErr(t, db, "COMMIT", "")
	batteryVal(t, db, "SELECT count(*) FROM u", int64(3))
}

// TestBattery42_WithoutRowIDReindexAnalyze drives REINDEX and ANALYZE on
// WITHOUT ROWID tables (rebuildIndex and indexStatString branches that
// rowid-table tests do not reach).
func TestBattery42_WithoutRowIDReindexAnalyze(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE w(a INTEGER PRIMARY KEY, b TEXT, c INTEGER) WITHOUT ROWID",
		"INSERT INTO w VALUES (1, 'p', 10), (2, 'q', 20), (3, 'r', 30)",
		"CREATE INDEX w_b ON w(b)",
		"CREATE INDEX w_c ON w(c)",
		"REINDEX w",
		"REINDEX w_b",
		"REINDEX w_c",
		"ANALYZE w",
		"ANALYZE w_b",
	)
	batteryVal(t, db, "SELECT a FROM w WHERE b = 'q'", int64(2))
	batteryVal(t, db, "SELECT count(*) FROM sqlite_stat1 WHERE tbl = 'w'", int64(2))
	batteryVal(t, db, "SELECT count(*) FROM w", int64(3))
}

// TestBattery42_WindowEdgeFrames drives window functions whose OVER
// clauses exercise offset defaults, frame trimming and RANGE bounds.
func TestBattery42_WindowEdgeFrames(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE w(g TEXT, v INTEGER)",
		"INSERT INTO w VALUES ('a', 1), ('a', 2), ('a', 3), ('b', 4), ('b', 5)",
	)
	batteryDrain(t, db,
		"SELECT lag(v, 2, -1) OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT lead(v, 2) OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT lag(v, 1, 9) OVER (ORDER BY v) FROM w",
		"SELECT first_value(v) OVER (PARTITION BY g ORDER BY v ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM w",
		"SELECT last_value(v) OVER (PARTITION BY g ORDER BY v ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM w",
		"SELECT nth_value(v, 3) OVER (PARTITION BY g ORDER BY v ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM w",
		"SELECT ntile(2.5) OVER (ORDER BY v) FROM w",
		"SELECT sum(v) OVER (ORDER BY v RANGE BETWEEN 2 PRECEDING AND 3 FOLLOWING) FROM w",
	)
	batteryVal(t, db, "SELECT sum(v) FROM (SELECT v, lag(v, 2, -1) OVER (PARTITION BY g ORDER BY v) AS l FROM w)", int64(15))
}

// TestBattery42_JSONSetRemovePaths drives nested json_set/json_remove/
// json_patch paths (object/array walk recursion).
func TestBattery42_JSONSetRemovePaths(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT json_set('{\"a\":1}', '$.b', 2)", `{"a":1,"b":2}`)
	batteryVal(t, db, "SELECT json_set('{\"a\":{\"b\":1}}', '$.a.c', 3)", `{"a":{"b":1,"c":3}}`)
	batteryVal(t, db, "SELECT json_set('[1,2,3]', '$[1]', 9)", `[1,9,3]`)
	batteryVal(t, db, "SELECT json_set('[1,[2,3]]', '$[1][0]', 9)", `[1,[9,3]]`)
	batteryVal(t, db, "SELECT json_remove('{\"a\":1,\"b\":2}', '$.a')", `{"b":2}`)
	batteryVal(t, db, "SELECT json_remove('[1,2,3]', '$[0]')", `[2,3]`)
	batteryVal(t, db, "SELECT json_remove('{\"a\":{\"b\":1,\"c\":2}}', '$.a.b')", `{"a":{"c":2}}`)
	batteryVal(t, db, "SELECT json_remove('{\"a\":[1,{\"b\":2}]}', '$.a[1].b')", `{"a":[1,{}]}`)
	batteryVal(t, db, "SELECT json_patch('{\"a\":1}', '{\"b\":2}')", `{"a":1,"b":2}`)
}

// TestBattery42_TriggerSelectRaise drives trigger bodies whose statement
// is a bare SELECT (with and without FROM) and RAISE actions.
func TestBattery42_TriggerSelectRaise(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t1(a INTEGER, b TEXT)",
		"CREATE TABLE log(x TEXT)",
		"CREATE TRIGGER trg_sel AFTER INSERT ON t1 BEGIN SELECT count(*) FROM t1; END",
		"CREATE TRIGGER trg_lit BEFORE INSERT ON t1 WHEN NEW.a = 5 BEGIN SELECT 1; END",
		"CREATE TRIGGER trg_raise BEFORE INSERT ON t1 WHEN NEW.a > 10 BEGIN SELECT RAISE(ABORT, 'too big'); END",
		"CREATE TRIGGER trg_ignore BEFORE INSERT ON t1 WHEN NEW.b = 'skip' BEGIN SELECT RAISE(IGNORE); END",
		"INSERT INTO t1 VALUES (1, 'x'), (5, 'y')",
	)
	batteryErr(t, db, "INSERT INTO t1 VALUES (11, 'z')", "too big")
	batteryOK(t, db, "INSERT INTO t1 VALUES (2, 'skip'), (3, 'keep')")
	batteryVal(t, db, "SELECT count(*) FROM t1", int64(3))
	batteryVal(t, db, "SELECT b FROM t1 WHERE a = 1", "x")
	batteryVal(t, db, "SELECT b FROM t1 WHERE a = 3", "keep")
}

// TestBattery42_DriverMiscEdges drives small driver-only branches: CTAS
// IF NOT EXISTS no-op, DETACH of main/temp, PRAGMA synchronous modes and
// VACUUM INTO a container holding a view and a trigger.
func TestBattery42_DriverMiscEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE src(a INTEGER, b TEXT)",
		"INSERT INTO src VALUES (1, 'x'), (2, 'y')",
		"CREATE TABLE ct AS SELECT a, b FROM src",
		"CREATE TABLE IF NOT EXISTS ct AS SELECT a, b FROM src",
		"PRAGMA synchronous = OFF",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA synchronous = FULL",
		"PRAGMA synchronous = 2",
	)
	batteryErr(t, db, "DETACH DATABASE main", "cannot detach database main")
	batteryErr(t, db, "DETACH DATABASE temp", "no such database")

	dir := t.TempDir()
	mainPath := filepath.Join(dir, "misc-main.db")
	mdb, err := sqlOpen(t, mainPath+"?mode=rwc")
	require.NoError(t, err)
	target := filepath.Join(dir, "misc-into.db")
	batteryOK(t, mdb,
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)",
		"INSERT INTO t VALUES (1, 'x')",
		"CREATE VIEW v AS SELECT a, b FROM t",
		"CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT count(*) FROM t; END",
		"VACUUM INTO '"+target+"'",
	)
	batteryVal(t, mdb, "SELECT count(*) FROM t", int64(1))
}
