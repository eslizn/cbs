package driver_test

// Gap-closing battery tests (task 52) part 38: virtual-table INSERT
// shapes, INSTEAD OF triggers on views, CBS container open/commit paths,
// ANALYZE/REINDEX, RETURNING/CTAS and ATTACH pragmas.

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// TestBattery38_VtabInsertPaths drives virtual-table INSERT variants:
// INSERT-SELECT with column subsets, FTS5 special commands and rtree
// rowid assignment.
func TestBattery38_VtabInsertPaths(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE src(id INTEGER, txt TEXT, extra TEXT)",
		"INSERT INTO src VALUES (1, 'alpha beta', 'x'), (2, 'gamma delta', 'y')",
		"CREATE VIRTUAL TABLE docs USING fts5(title, body)",
		"CREATE VIRTUAL TABLE rt USING rtree(id, x0, x1, y0, y1)",
	)
	// INSERT-SELECT: only title is supplied, body defaults to NULL.
	batteryOK(t, db, "INSERT INTO docs(title) SELECT txt FROM src")
	batteryVal(t, db, "SELECT count(*) FROM docs", int64(2))
	// INSERT-SELECT into rtree with explicit rowid column.
	batteryOK(t, db, "INSERT INTO rt(id, x0, x1, y0, y1) SELECT id, 0, 10, 0, 10 FROM src")
	batteryVal(t, db, "SELECT count(*) FROM rt", int64(2))
	// FTS5 special commands through INSERT-SELECT.
	batteryOK(t, db, "INSERT INTO docs(docs) SELECT 'rebuild' FROM src LIMIT 1")
	batteryOK(t, db, "INSERT INTO docs(docs) SELECT 'optimize'")
	batteryVal(t, db, "SELECT count(*) FROM docs", int64(2))
	// Rowid insert with NULL (module assigns rowid) and OR IGNORE.
	batteryOK(t, db, "INSERT OR IGNORE INTO rt VALUES (1, 5, 15, 5, 15)")
	batteryOK(t, db, "INSERT INTO rt VALUES (NULL, 20, 30, 20, 30)")
	batteryVal(t, db, "SELECT count(*) FROM rt", int64(3))
}

// TestBattery38_InsteadOfTriggers drives INSTEAD OF INSERT/UPDATE/DELETE
// on views, including multi-column SET and WHERE filtering.
func TestBattery38_InsteadOfTriggers(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE base(id INTEGER PRIMARY KEY, a TEXT, b TEXT)",
		"CREATE TABLE log(id INTEGER PRIMARY KEY AUTOINCREMENT, ev TEXT)",
		"CREATE VIEW v AS SELECT id, a, b FROM base",
		"CREATE TRIGGER iv INSTEAD OF INSERT ON v BEGIN INSERT INTO base VALUES (new.id, new.a, new.b); INSERT INTO log(ev) VALUES ('i'); END",
		"CREATE TRIGGER uv INSTEAD OF UPDATE ON v BEGIN UPDATE base SET a = new.a, b = new.b WHERE id = old.id; INSERT INTO log(ev) VALUES ('u'); END",
		"CREATE TRIGGER dv INSTEAD OF DELETE ON v BEGIN DELETE FROM base WHERE id = old.id; INSERT INTO log(ev) VALUES ('d'); END",
		"INSERT INTO v VALUES (1, 'x', 'y')",
	)
	batteryVal(t, db, "SELECT count(*) FROM base", int64(1))
	batteryVal(t, db, "SELECT count(*) FROM log", int64(1))
	batteryOK(t, db, "UPDATE v SET a = 'p', b = 'q' WHERE id = 1")
	batteryVal(t, db, "SELECT a FROM base", "p")
	batteryOK(t, db, "DELETE FROM v WHERE id = 1")
	batteryVal(t, db, "SELECT count(*) FROM base", int64(0))
	batteryVal(t, db, "SELECT count(*) FROM log", int64(3))
	batteryErr(t, db, "UPDATE v SET zzz = 1", "no column")
}

// TestBattery38_CBSContainerEdges drives the CBS fs container open path:
// create/insert, savepoint RELEASE commit (WAL drain), VACUUM, reopen and
// read-only modes plus a db-not-found error.
func TestBattery38_CBSContainerEdges(t *testing.T) {
	dir := t.TempDir()
	dsn := cbsDSN(dir, "rwc", "app.db")
	db, err := sqlOpen(t, dsn)
	require.NoError(t, err)
	batteryOK(t, db,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)",
		"INSERT INTO t VALUES (1, 'one'), (2, 'two')",
		"SAVEPOINT sp",
		"INSERT INTO t VALUES (3, 'three')",
		"RELEASE sp",
	)
	batteryVal(t, db, "SELECT count(*) FROM t", int64(3))
	require.NoError(t, db.Close())

	// Reopen and confirm persistence.
	db2, err := sqlOpen(t, dsn)
	require.NoError(t, err)
	batteryVal(t, db2, "SELECT count(*) FROM t", int64(3))
	require.NoError(t, db2.Close())

	// Read-only open of the built container.
	ro, err := sqlOpen(t, cbsDSN(dir, "ro", "app.db"))
	require.NoError(t, err)
	batteryVal(t, ro, "SELECT count(*) FROM t", int64(3))
	batteryErr(t, ro, "INSERT INTO t VALUES (4, 'x')", "read-only")
	require.NoError(t, ro.Close())

	// Unknown db name in the manifest.
	bad, err := sqlOpen(t, cbsDSN(dir, "ro", "nope.db"))
	require.NoError(t, err)
	batteryErr(t, bad, "SELECT 1", "not in container")
	require.NoError(t, bad.Close())
}

// TestBattery38_AnalyzeReindex drives ANALYZE and REINDEX statement
// forms against tables, indexes and columns.
func TestBattery38_AnalyzeReindex(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER, b TEXT)",
		"CREATE INDEX idx ON t(b)",
		"CREATE TABLE u(c INTEGER)",
		"INSERT INTO t VALUES (1, 'x'), (2, 'y')",
		"INSERT INTO u VALUES (10), (20)",
	)
	batteryOK(t, db,
		"ANALYZE",
		"ANALYZE t",
		"ANALYZE idx",
		"REINDEX",
		"REINDEX t",
		"REINDEX idx",
	)
	batteryDrain(t, db, "SELECT * FROM t WHERE b = 'x'")
}

// TestBattery38_ReturningCtas drives RETURNING clauses and CREATE TABLE
// AS SELECT forms.
func TestBattery38_ReturningCtas(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)",
		"INSERT INTO t VALUES (1, 'a'), (2, 'b')",
	)
	batteryDrain(t, db,
		"INSERT INTO t VALUES (3, 'c') RETURNING id, v",
		"UPDATE t SET v = 'z' WHERE id = 1 RETURNING id, v",
		"DELETE FROM t WHERE id = 2 RETURNING id",
	)
	batteryOK(t, db,
		"CREATE TABLE cp AS SELECT id, v FROM t",
		"CREATE TABLE cp2 AS SELECT * FROM t WHERE id > 0",
	)
	batteryVal(t, db, "SELECT count(*) FROM cp", int64(2))
	batteryVal(t, db, "SELECT count(*) FROM cp2", int64(2))
}

// TestBattery38_AttachPragmas drives ATTACH/DETACH and database-list
// pragmas against an auxiliary database.
func TestBattery38_AttachPragmas(t *testing.T) {
	db := batteryDB(t)
	dir := t.TempDir()
	aux := filepath.ToSlash(filepath.Join(dir, "aux.db"))
	auxDB, err := sqlOpen(t, aux+"?mode=rwc")
	require.NoError(t, err)
	batteryOK(t, auxDB, "CREATE TABLE u(b INTEGER)", "INSERT INTO u VALUES (1)")
	require.NoError(t, auxDB.Close())
	batteryOK(t, db, "ATTACH DATABASE '"+aux+"' AS aux")
	batteryDrain(t, db, "PRAGMA database_list")
	batteryVal(t, db, "SELECT count(*) FROM aux.u", int64(1))
	batteryOK(t, db, "DETACH DATABASE aux")
}
