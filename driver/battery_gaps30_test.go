package driver_test

// Gap-closing battery tests (task 52) part 30: external-sort spill,
// WITHOUT ROWID trigger/conflict/FK paths, window frame offsets,
// printf conversion corners, page-freeing on DROP and RETURNING forms.

import (
	"fmt"
	"testing"
)

// TestBattery30_ExternalSortSpill forces the Sort operator past its
// 2 MiB in-memory budget with a 3 MiB sort key so the temp-file sorter
// (initSorter / writeEmptySortDB / spill re-insert) runs end to end.
func TestBattery30_ExternalSortSpill(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, k TEXT)",
		"INSERT INTO t VALUES (1, 'a'), (2, 'b'), (3, printf('%3000000s','x'))",
	)
	batteryDrain(t, db,
		"SELECT id FROM t ORDER BY k",
		"SELECT id FROM t ORDER BY k DESC",
		"SELECT count(*) FROM (SELECT id FROM t ORDER BY k)",
		"SELECT id FROM t ORDER BY k LIMIT 2",
	)
	batteryVal(t, db, "SELECT id FROM t ORDER BY k LIMIT 1", int64(3))
}

// TestBattery30_WithoutRowIDTriggersConflicts drives BEFORE/AFTER
// triggers, RAISE(IGNORE), OR IGNORE/REPLACE and partial-index paths in
// the WITHOUT ROWID insert/update/delete execution.
func TestBattery30_WithoutRowIDTriggersConflicts(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE w(id INTEGER PRIMARY KEY, v TEXT, UNIQUE(v)) WITHOUT ROWID",
		"CREATE TABLE log(id INTEGER PRIMARY KEY AUTOINCREMENT, msg TEXT)",
		"CREATE TRIGGER w_bi BEFORE INSERT ON w BEGIN INSERT INTO log(msg) VALUES ('bi'); END",
		"CREATE TRIGGER w_ai AFTER INSERT ON w BEGIN INSERT INTO log(msg) VALUES ('ai'); END",
		"CREATE TRIGGER w_bu BEFORE UPDATE ON w BEGIN INSERT INTO log(msg) VALUES ('bu'); END",
		"CREATE TRIGGER w_au AFTER UPDATE ON w BEGIN INSERT INTO log(msg) VALUES ('au'); END",
		"CREATE TRIGGER w_bd BEFORE DELETE ON w BEGIN INSERT INTO log(msg) VALUES ('bd'); END",
		"CREATE TRIGGER w_ad AFTER DELETE ON w BEGIN INSERT INTO log(msg) VALUES ('ad'); END",
		"INSERT INTO w VALUES (1, 'a'), (2, 'b')",
		"UPDATE w SET v = 'B' WHERE id = 2",
		"DELETE FROM w WHERE id = 1",
	)
	batteryVal(t, db, "SELECT count(*) FROM w", int64(1))
	// PK conflict: OR IGNORE skips, OR REPLACE deletes then re-inserts.
	batteryOK(t, db,
		"INSERT OR IGNORE INTO w VALUES (1, 'a')",
		"INSERT OR REPLACE INTO w VALUES (2, 'B2')",
	)
	batteryVal(t, db, "SELECT v FROM w WHERE id = 2", "B2")
	// UNIQUE(v) conflict resolved by OR REPLACE (deleteWithoutRowIDRowsForReplace).
	batteryOK(t, db, "INSERT OR REPLACE INTO w VALUES (3, 'B2')")
	batteryVal(t, db, "SELECT count(*) FROM w WHERE id = 2", int64(0))
	// RAISE(IGNORE) in BEFORE INSERT skips the row.
	batteryOK(t, db,
		"CREATE TRIGGER w_ign BEFORE INSERT ON w WHEN NEW.id = 99 BEGIN SELECT RAISE(IGNORE); END",
		"INSERT INTO w VALUES (99, 'skip')",
	)
	batteryVal(t, db, "SELECT count(*) FROM w WHERE id = 99", int64(0))
	// RAISE(IGNORE) in BEFORE DELETE keeps the row.
	batteryOK(t, db,
		"CREATE TRIGGER w_igndel BEFORE DELETE ON w WHEN OLD.id = 98 BEGIN SELECT RAISE(IGNORE); END",
		"INSERT INTO w VALUES (98, 'keep')",
		"DELETE FROM w WHERE id = 98",
	)
	batteryVal(t, db, "SELECT count(*) FROM w WHERE id = 98", int64(1))
	// Partial index: rows excluded by the predicate skip index maintenance.
	batteryOK(t, db,
		"CREATE TABLE wp(id INTEGER PRIMARY KEY, v TEXT, n INTEGER) WITHOUT ROWID",
		"CREATE INDEX wp_part ON wp(v) WHERE n > 0",
		"INSERT INTO wp VALUES (1, 'a', 1), (2, NULL, 0), (3, 'c', -1)",
		"UPDATE wp SET v = 'A' WHERE id = 1",
		"DELETE FROM wp WHERE id = 3",
	)
	batteryVal(t, db, "SELECT count(*) FROM wp", int64(2))
	// DEFAULT expressions and generated columns in WITHOUT ROWID inserts.
	batteryOK(t, db,
		"CREATE TABLE wg(id INTEGER PRIMARY KEY, a INTEGER DEFAULT (1 + 1), b INTEGER GENERATED ALWAYS AS (a * 3) VIRTUAL) WITHOUT ROWID",
		"INSERT INTO wg(id) VALUES (10)",
	)
	batteryVal(t, db, "SELECT a || '|' || b FROM wg WHERE id = 10", "2|6")
}

// TestBattery30_WithoutRowIDForeignKeys exercises FK actions with
// WITHOUT ROWID parents so runWithoutRowID delete/update paths fire
// onParentDelete/onParentUpdate and the cascade helpers.
func TestBattery30_WithoutRowIDForeignKeys(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "PRAGMA foreign_keys=ON")
	batteryOK(t, db,
		"CREATE TABLE p(id INTEGER PRIMARY KEY, v TEXT) WITHOUT ROWID",
		"CREATE TABLE c(id INTEGER PRIMARY KEY, pid INTEGER, v TEXT, FOREIGN KEY(pid) REFERENCES p(id) ON DELETE CASCADE ON UPDATE CASCADE)",
		"INSERT INTO p VALUES (1, 'p1'), (2, 'p2')",
		"INSERT INTO c VALUES (10, 1, 'c1'), (11, 2, 'c2')",
		"UPDATE p SET id = 100 WHERE id = 1",
		"DELETE FROM p WHERE id = 2",
	)
	batteryVal(t, db, "SELECT count(*) FROM c WHERE pid = 100", int64(1))
	batteryVal(t, db, "SELECT count(*) FROM c", int64(1))
	// WITHOUT ROWID REPLACE cascades the FK delete of the replaced row.
	batteryOK(t, db,
		"CREATE TABLE pw(id INTEGER PRIMARY KEY) WITHOUT ROWID",
		"CREATE TABLE cw(id INTEGER PRIMARY KEY, pid INTEGER, FOREIGN KEY(pid) REFERENCES pw(id) ON DELETE CASCADE) WITHOUT ROWID",
		"INSERT INTO pw VALUES (1)",
		"INSERT INTO cw VALUES (50, 1)",
		"INSERT OR REPLACE INTO pw VALUES (1)",
	)
	batteryVal(t, db, "SELECT count(*) FROM cw", int64(0))
	// SET NULL / SET DEFAULT actions.
	batteryOK(t, db,
		"CREATE TABLE p2(id INTEGER PRIMARY KEY, v TEXT) WITHOUT ROWID",
		"CREATE TABLE c2(id INTEGER PRIMARY KEY, pid INTEGER DEFAULT 7, v TEXT, FOREIGN KEY(pid) REFERENCES p2(id) ON DELETE SET NULL ON UPDATE SET DEFAULT) WITHOUT ROWID",
		"INSERT INTO p2 VALUES (1, 'x'), (7, 'seven'), (3, 'three')",
		"INSERT INTO c2 VALUES (20, 1, 'a'), (21, 3, 'b'), (22, 7, 'c')",
	)
	batteryErr(t, db, "INSERT INTO c2 VALUES (23, 99, 'bad')", "FOREIGN KEY")
	batteryOK(t, db,
		"UPDATE p2 SET id = 9 WHERE id = 1",
		"DELETE FROM p2 WHERE id = 3",
	)
	batteryVal(t, db, "SELECT pid FROM c2 WHERE id = 20", int64(7))
	batteryVal(t, db, "SELECT pid IS NULL FROM c2 WHERE id = 21", int64(1))
	// RESTRICT / NO ACTION errors.
	batteryOK(t, db,
		"CREATE TABLE pr(id INTEGER PRIMARY KEY) WITHOUT ROWID",
		"CREATE TABLE cr(id INTEGER PRIMARY KEY, pid INTEGER, FOREIGN KEY(pid) REFERENCES pr(id) ON DELETE RESTRICT) WITHOUT ROWID",
		"INSERT INTO pr VALUES (1)",
		"INSERT INTO cr VALUES (30, 1)",
	)
	batteryErr(t, db, "DELETE FROM pr WHERE id = 1", "FOREIGN KEY constraint failed")
	batteryErr(t, db, "UPDATE pr SET id = 5 WHERE id = 1", "FOREIGN KEY constraint failed")
}

// TestBattery30_WindowFrameOffsets drives RANGE/GROUPS frame offsets and
// aggregate-over-frame function variants (FILTER, separators, JSON).
func TestBattery30_WindowFrameOffsets(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE wf(g TEXT, v INTEGER, o REAL, s TEXT)")
	batteryOK(t, db, "INSERT INTO wf VALUES ('a', 1, 1.0, 'x'), ('a', 2, 2.0, 'y'), ('a', 3, 3.0, 'z'), ('b', 4, 1.0, 'w'), ('b', 5, 4.0, 'v')")
	batteryDrain(t, db,
		"SELECT sum(v) OVER (ORDER BY o ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT sum(v) OVER (ORDER BY o RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT sum(v) OVER (ORDER BY o GROUPS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT sum(v) OVER (PARTITION BY g ORDER BY o ROWS BETWEEN 2 PRECEDING AND CURRENT ROW) FROM wf",
		"SELECT sum(v) OVER (PARTITION BY g ORDER BY o ROWS BETWEEN CURRENT ROW AND 2 FOLLOWING) FROM wf",
		"SELECT group_concat(s, '|') OVER (PARTITION BY g ORDER BY o ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM wf",
		"SELECT json_group_array(v) OVER (PARTITION BY g ORDER BY o ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM wf",
		"SELECT json_group_object(s, v) OVER (PARTITION BY g ORDER BY o ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM wf",
		"SELECT sum(v) FILTER (WHERE v > 1) OVER (PARTITION BY g ORDER BY o) FROM wf",
		"SELECT avg(v) OVER (ORDER BY o ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT total(v) OVER (ORDER BY o ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT min(v) OVER (ORDER BY o ROWS BETWEEN 2 PRECEDING AND CURRENT ROW) FROM wf",
		"SELECT max(v) OVER (ORDER BY o ROWS BETWEEN CURRENT ROW AND 2 FOLLOWING) FROM wf",
		"SELECT count(*) OVER (ORDER BY o RANGE BETWEEN 1 PRECEDING AND CURRENT ROW) FROM wf",
	)
	batteryDrain(t, db,
		"SELECT row_number() OVER (PARTITION BY g ORDER BY o ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT nth_value(s, 2) OVER (PARTITION BY g ORDER BY o ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM wf",
		"SELECT lag(v, 2, 0) OVER (PARTITION BY g ORDER BY o) FROM wf",
		"SELECT lead(v, 1, -1) OVER (PARTITION BY g ORDER BY o) FROM wf",
		"SELECT ntile(3) OVER (PARTITION BY g ORDER BY o) FROM wf",
	)
}

// TestBattery30_PrintfCorners covers the printf conversion and flag
// matrix, including quote/escape, UTF-8, ordinals, sizes and failures.
func TestBattery30_PrintfCorners(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		"SELECT printf('%d', 42)",
		"SELECT printf('%5d', 42)",
		"SELECT printf('%-5d|', 42)",
		"SELECT printf('%05d', 42)",
		"SELECT printf('%+d', 42)",
		"SELECT printf('% d', 42)",
		"SELECT printf('%,d', 1234567)",
		"SELECT printf('%x', 255)",
		"SELECT printf('%X', 255)",
		"SELECT printf('%o', 8)",
		"SELECT printf('%u', -1)",
		"SELECT printf('%#x', 255)",
		"SELECT printf('%#o', 8)",
		"SELECT printf('%c', 65)",
		"SELECT printf('%s', 'hello')",
		"SELECT printf('%10s', 'hi')",
		"SELECT printf('%-10s|', 'hi')",
		"SELECT printf('%.3s', 'hello')",
		"SELECT printf('%*s', 5, 'a')",
		"SELECT printf('%-*s|', 5, 'a')",
		"SELECT printf('%*.*f', 8, 2, 3.14159)",
		"SELECT printf('%f', 3.14)",
		"SELECT printf('%e', 3.14)",
		"SELECT printf('%g', 3.14)",
		"SELECT printf('%G', 3.14)",
		"SELECT printf('%#g', 3.0)",
		"SELECT printf('%.0f', 3.7)",
		"SELECT printf('%08.2f', 3.14159)",
		"SELECT printf('%q', 'it''s')",
		"SELECT printf('%Q', 'it''s')",
		"SELECT printf('%w', char(233))",
		"SELECT printf('%p', 1)",
		"SELECT printf('%R', 21)",
		"SELECT printf('%%', 1)",
		"SELECT printf('a%b', 1)",
		"SELECT printf('')",
		"SELECT printf('%s', NULL)",
		"SELECT printf('%q', NULL)",
		"SELECT printf('%Q', NULL)",
		"SELECT printf('%!f', 1.0)",
		"SELECT printf('%!.2f', 1.0)",
		"SELECT printf('%1$d', 42)",
	)
}

// TestBattery30_DropFreesPages exercises collectTreePages/freeTreePages
// on multi-page tables and indexes with overflow payloads.
func TestBattery30_DropFreesPages(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE big(a INTEGER PRIMARY KEY, b BLOB)",
		"CREATE TABLE idx_t(a INTEGER PRIMARY KEY, v TEXT)",
		"CREATE INDEX idx_v ON idx_t(v)",
	)
	for i := 1; i <= 50; i++ {
		batteryOK(t, db, fmt.Sprintf("INSERT INTO big VALUES (%d, zeroblob(4000))", i))
	}
	for i := 1; i <= 200; i++ {
		batteryOK(t, db, fmt.Sprintf("INSERT INTO idx_t VALUES (%d, 'v%03d')", i, i))
	}
	batteryOK(t, db,
		"DROP TABLE big",
		"DROP INDEX idx_v",
	)
	batteryDrain(t, db, "PRAGMA freelist_count", "PRAGMA page_count")
}

// TestBattery30_ReturningForms covers RETURNING * and alias resolution
// across INSERT/UPDATE/DELETE.
func TestBattery30_ReturningForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE rt(id INTEGER PRIMARY KEY, a TEXT, b INTEGER)",
		"INSERT INTO rt VALUES (1, 'x', 10), (2, 'y', 20)",
		"INSERT INTO rt VALUES (3, 'z', 30) RETURNING *",
		"INSERT INTO rt VALUES (4, 'w', 40) RETURNING id, a AS name, b * 2 AS doubled",
		"UPDATE rt SET b = b + 1 WHERE id = 1 RETURNING *",
		"DELETE FROM rt WHERE id = 2 RETURNING *",
	)
	batteryDrain(t, db, "SELECT * FROM rt ORDER BY id")
}
