package driver_test

// Gap-closing battery tests (task 52) part 33: pragma value/transaction
// branches, ANALYZE table shapes and index introspection.

import (
	"testing"
)

// TestBattery33_PragmaValueBranches covers wal_checkpoint on a
// rollback-journal database, auto_vacuum inside a transaction and
// incremental_vacuum with an explicit limit.
func TestBattery33_PragmaValueBranches(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	batteryOK(t, db, "INSERT INTO t VALUES (1, 'x'), (2, 'y'), (3, 'z')")
	// rollback-journal checkpoint reports log=-1, checkpointed=-1.
	batteryDrain(t, db, "PRAGMA wal_checkpoint", "PRAGMA wal_checkpoint(1)")
	// auto_vacuum read through the open transaction.
	batteryOK(t, db, "BEGIN")
	batteryDrain(t, db, "PRAGMA auto_vacuum")
	batteryOK(t, db, "COMMIT")
	// incremental_vacuum with a limit after freeing pages.
	batteryOK(t, db, "PRAGMA auto_vacuum=2")
	batteryOK(t, db, "CREATE TABLE big(a INTEGER PRIMARY KEY, b BLOB)")
	for i := 1; i <= 30; i++ {
		batteryOK(t, db, "INSERT INTO big VALUES (?, zeroblob(3000))")
	}
	batteryOK(t, db, "DELETE FROM big WHERE a % 2 = 0")
	batteryDrain(t, db, "PRAGMA incremental_vacuum(5)", "PRAGMA freelist_count")
	batteryVal(t, db, "SELECT count(*) FROM big", int64(15))
}

// TestBattery33_AnalyzeShapes covers ANALYZE on tables without indexes,
// empty tables and the qualified schema form.
func TestBattery33_AnalyzeShapes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE plain(a, b)",
		"CREATE TABLE empty(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE INDEX t_b ON t(b)",
		"INSERT INTO plain VALUES (1, 'x'), (2, 'y')",
		"INSERT INTO t VALUES (1, 'x'), (2, 'y'), (3, 'z')",
		"ANALYZE",
		"ANALYZE plain",
		"ANALYZE empty",
		"ANALYZE main.t",
		"ANALYZE t_b",
	)
	batteryDrain(t, db, "SELECT * FROM sqlite_stat1")
}

// TestBattery33_IndexIntrospection covers index_list/index_info/index_xinfo
// on WITHOUT ROWID autoindexes, collated and expression indexes.
func TestBattery33_IndexIntrospection(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE w(id INTEGER, v TEXT UNIQUE COLLATE NOCASE, n INTEGER, PRIMARY KEY(id, n)) WITHOUT ROWID",
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT COLLATE NOCASE)",
		"CREATE INDEX t_expr ON t(lower(b))",
		"CREATE INDEX t_b ON t(b)",
	)
	batteryDrain(t, db,
		"PRAGMA index_list(w)",
		"PRAGMA index_info(sqlite_autoindex_w_1)",
		"PRAGMA index_xinfo(sqlite_autoindex_w_1)",
		"PRAGMA index_info(t_expr)",
		"PRAGMA index_xinfo(t_expr)",
		"PRAGMA index_xinfo(t_b)",
		"PRAGMA index_list(missing)",
		"PRAGMA index_info(missing)",
	)
}

// TestBattery33_FKComposite covers composite-PK parents and FK targets
// backed by a UNIQUE index (foreignKeyParentKeyIsUnique / lookupParentRow).
func TestBattery33_FKComposite(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "PRAGMA foreign_keys=ON")
	batteryOK(t, db,
		"CREATE TABLE p(a INTEGER, b INTEGER, PRIMARY KEY(a, b))",
		"CREATE TABLE c(id INTEGER PRIMARY KEY, x INTEGER, y INTEGER, FOREIGN KEY(x, y) REFERENCES p(a, b) ON DELETE CASCADE)",
		"INSERT INTO p VALUES (1, 2), (3, 4)",
		"INSERT INTO c VALUES (10, 1, 2), (11, 3, 4)",
		"DELETE FROM p WHERE a = 1",
	)
	batteryVal(t, db, "SELECT count(*) FROM c", int64(1))
	batteryVal(t, db, "SELECT count(*) FROM c WHERE x = 3", int64(1))
	// FK target on a UNIQUE index.
	batteryOK(t, db,
		"CREATE TABLE u(id INTEGER PRIMARY KEY, code TEXT UNIQUE)",
		"CREATE TABLE cu(id INTEGER PRIMARY KEY, code TEXT, FOREIGN KEY(code) REFERENCES u(code) ON DELETE SET NULL)",
		"INSERT INTO u VALUES (1, 'A'), (2, 'B')",
		"INSERT INTO cu VALUES (20, 'A'), (21, 'B')",
		"DELETE FROM u WHERE code = 'A'",
	)
	batteryVal(t, db, "SELECT code IS NULL FROM cu WHERE id = 20", int64(1))
	batteryVal(t, db, "SELECT count(*) FROM cu WHERE id = 21", int64(1))
}
