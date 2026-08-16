package driver_test

// Gap-closing battery tests (task 52) part 35: window/aggregate frame
// edges, scalar corner functions, WITHOUT ROWID conflict/trigger paths,
// vtab INSERT-SELECT defaults and PRAGMA read/write branches.

import (
	"testing"
)

// TestBattery35_WindowFrameEdges drives the remaining window frame
// branches: GROUPS multi-group walks, float LAG/LEAD offsets,
// NTILE/NTH_VALUE float arguments, mixed-int/float SUM and JSON window
// aggregates.
func TestBattery35_WindowFrameEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wf(g INTEGER, v REAL, k INTEGER)",
		"INSERT INTO wf VALUES (1, 1, 10), (1, 1, 20), (1, 2, 30), (2, 3, 40), (2, 4, 50), (2, 4, 60)",
	)
	batteryDrain(t, db,
		"SELECT sum(v) OVER (ORDER BY v GROUPS BETWEEN 2 PRECEDING AND 2 FOLLOWING) FROM wf",
		"SELECT sum(v) OVER (ORDER BY v GROUPS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM wf",
		"SELECT sum(v) OVER (ORDER BY v GROUPS BETWEEN CURRENT ROW AND 1 FOLLOWING) FROM wf",
		"SELECT sum(v) OVER (PARTITION BY g ORDER BY v ROWS BETWEEN CURRENT ROW AND 2 FOLLOWING EXCLUDE CURRENT ROW) FROM wf",
		"SELECT sum(v) OVER (ORDER BY v ROWS BETWEEN 2 PRECEDING AND CURRENT ROW EXCLUDE GROUP) FROM wf",
		"SELECT sum(v) OVER (ORDER BY v ROWS BETWEEN 2 PRECEDING AND CURRENT ROW EXCLUDE TIES) FROM wf",
		"SELECT cume_dist() OVER (ORDER BY v) FROM wf",
		"SELECT nth_value(v, 2.0) OVER (ORDER BY v) FROM wf",
		"SELECT ntile(3.0) OVER (ORDER BY v) FROM wf",
		"SELECT lag(v, 'x') OVER (ORDER BY v) FROM wf",
		"SELECT lead(v, 'x', -1) OVER (ORDER BY v) FROM wf",
		"SELECT sum(v) OVER (ORDER BY k ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM (SELECT 1 k, 1 v UNION ALL SELECT 2, 2.5 UNION ALL SELECT 3, NULL)",
		"SELECT avg(v) OVER (ORDER BY k ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM (SELECT 1 k, NULL v UNION ALL SELECT 2, 5)",
		"SELECT total(v) OVER (ORDER BY k) FROM (SELECT 1 k, NULL v UNION ALL SELECT 2, 1)",
		"SELECT json_group_array(v) OVER (ORDER BY k) FROM (SELECT 1 k, 'a' v UNION ALL SELECT 2, 'b')",
		"SELECT json_group_object(k, v) OVER (ORDER BY k) FROM (SELECT 1 k, 'a' v UNION ALL SELECT 2, 'b')",
		"SELECT jsonb_group_array(v) OVER (ORDER BY k) FROM (SELECT 1 k, 'a' v UNION ALL SELECT 2, 'b')",
		"SELECT jsonb_group_object(k, v) OVER (ORDER BY k) FROM (SELECT 1 k, 'a' v UNION ALL SELECT 2, 'b')",
	)
}

// TestBattery35_AggregateEdges drives aggregate finalize branches for
// empty inputs, int64 overflow promotion and JSON group functions.
func TestBattery35_AggregateEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE agg(v INTEGER)", "INSERT INTO agg VALUES (1), (2)")
	batteryScan(t, db,
		"SELECT avg(x) FROM (SELECT 9223372036854775807 AS x UNION ALL SELECT 1)",
		"SELECT total(v) FROM agg WHERE v = 0",
		"SELECT json_group_array(v) FROM agg WHERE v = 0",
		"SELECT json_group_object(v, v) FROM agg WHERE v = 0",
		"SELECT jsonb_group_array(v) FROM agg WHERE v = 0",
		"SELECT jsonb_group_object(v, v) FROM agg WHERE v = 0",
		"SELECT group_concat(v) FROM agg WHERE v = 0",
		"SELECT count(v) FROM agg WHERE v = 0",
		"SELECT sum(DISTINCT x) FROM (SELECT 1 x UNION ALL SELECT 1 UNION ALL SELECT 2)",
	)
}

// TestBattery35_ScalarCorners drives scalar builtin corner branches:
// COALESCE/IFNULL/IIF/IF fallthroughs, REPLACE empty needle, POWER nulls,
// ROUND clamps, TRIM null trim-set and SUBSTR non-integer arguments.
func TestBattery35_ScalarCorners(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT coalesce(NULL, NULL, NULL)",
		"SELECT ifnull(1, 2)",
		"SELECT ifnull(NULL, 2)",
		"SELECT iif(0, 1, 2)",
		"SELECT iif(1, 2)",
		"SELECT iif(0, 1, 0, 2, 3)",
		"SELECT iif(0, 1)",
		"SELECT IF(0, 1, 0, 2, 3)",
		"SELECT IF(1, 2)",
		"SELECT replace('abc', '', 'x')",
		"SELECT power(NULL, 2)",
		"SELECT power(2, NULL)",
		"SELECT power('abc', 2)",
		"SELECT pow(NULL, 2)",
		"SELECT round(1.5, 40)",
		"SELECT round(1.5, -3)",
		"SELECT round('abc')",
		"SELECT round(1e20)",
		"SELECT round(1.2345678901234567, 20)",
		"SELECT trim(' x ', NULL)",
		"SELECT ltrim(' x ', NULL)",
		"SELECT rtrim(' x ', NULL)",
		"SELECT substr('abcdef', NULL)",
		"SELECT substr('abcdef', 2, NULL)",
		"SELECT substr('abcdef', 2.5)",
		"SELECT substr('abcdef', 1, 2.5)",
		"SELECT substr('abcdef', -100)",
		"SELECT substr('abcdef', 1, 100)",
		"SELECT substr('abcdef', 100, 10)",
		"SELECT substr('abcdef', -2, 1)",
	)
}

// TestBattery35_WithoutRowIDOps drives WITHOUT ROWID child FK checks,
// OR IGNORE conflict resolution, and trigger RAISE(IGNORE) on DELETE.
func TestBattery35_WithoutRowIDOps(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA foreign_keys = ON",
		"CREATE TABLE wr(a TEXT PRIMARY KEY, b INTEGER) WITHOUT ROWID",
		"CREATE UNIQUE INDEX wr_b ON wr(b)",
		"INSERT INTO wr VALUES ('x', 1), ('y', 2)",
		"CREATE TABLE wr_child(c TEXT PRIMARY KEY, a TEXT REFERENCES wr(a)) WITHOUT ROWID",
		"INSERT INTO wr_child VALUES ('c1', 'x')",
		"CREATE TRIGGER wr_ign BEFORE DELETE ON wr BEGIN SELECT RAISE(IGNORE); END",
	)
	// OR IGNORE swallows the secondary-unique collision on update.
	batteryOK(t, db, "UPDATE OR IGNORE wr SET b = 2 WHERE a = 'x'")
	batteryVal(t, db, "SELECT count(*) FROM wr", int64(2))
	// FK violation on a WITHOUT ROWID child update propagates.
	batteryErr(t, db, "UPDATE wr_child SET a = 'z' WHERE c = 'c1'", "FOREIGN KEY")
	// DELETE is blocked by the RAISE(IGNORE) trigger.
	batteryOK(t, db, "DELETE FROM wr WHERE a = 'x'")
	batteryVal(t, db, "SELECT count(*) FROM wr", int64(2))
	// Generated + NOT NULL corners on WITHOUT ROWID.
	batteryOK(t, db,
		"CREATE TABLE wrg(a INTEGER PRIMARY KEY, b INTEGER NOT NULL DEFAULT 5, c INTEGER AS (b * 2) VIRTUAL) WITHOUT ROWID",
		"INSERT INTO wrg(a) VALUES (1)",
		"UPDATE wrg SET b = 7 WHERE a = 1",
	)
	batteryErr(t, db, "UPDATE wrg SET b = NULL WHERE a = 1", "NOT NULL")
	batteryErr(t, db, "INSERT INTO wrg(a, b, c) VALUES (3, 1, 99)", "generated")
}

// TestBattery35_VtabEdges drives virtual-table INSERT ... SELECT with
// missing columns, ignored rows and rtree insert conflicts.
func TestBattery35_VtabEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE src(id INTEGER, txt TEXT, extra TEXT)",
		"INSERT INTO src VALUES (1, 'alpha beta', 'x'), (2, 'gamma delta', 'y')",
		"CREATE VIRTUAL TABLE docs USING fts5(title, body)",
		"CREATE VIRTUAL TABLE rt USING rtree(id, x0, x1, y0, y1)",
	)
	// INSERT-SELECT provides only title; body is default-filled.
	batteryOK(t, db, "INSERT INTO docs(title) SELECT txt FROM src")
	batteryVal(t, db, "SELECT count(*) FROM docs", int64(2))
	// Duplicate rtree id is ignored.
	batteryOK(t, db,
		"INSERT OR IGNORE INTO rt VALUES (1, 0, 10, 0, 10)",
		"INSERT OR IGNORE INTO rt VALUES (1, 5, 15, 5, 15)",
	)
	batteryVal(t, db, "SELECT count(*) FROM rt", int64(1))
	batteryOK(t, db,
		"INSERT INTO docs(docs) VALUES('optimize')",
		"INSERT INTO docs(docs) VALUES('integrity-check')",
	)
}

// TestBattery35_PragmaEdges drives the remaining PRAGMA read/write
// branches: secure_delete assignment, freelist_count with free pages and
// incremental_vacuum on a rollback-journal database.
func TestBattery35_PragmaEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE pt(a INTEGER PRIMARY KEY, b TEXT)",
		"INSERT INTO pt VALUES (1, 'one'), (2, 'two'), (3, 'three')",
		"DELETE FROM pt WHERE a = 2",
	)
	batteryDrain(t, db,
		"PRAGMA secure_delete = ON",
		"PRAGMA secure_delete = fast",
		"PRAGMA secure_delete",
		"PRAGMA secure_delete = 1",
		"PRAGMA secure_delete = 0",
		"PRAGMA freelist_count",
		"PRAGMA incremental_vacuum",
		"PRAGMA page_count",
	)
}

// TestBattery35_AlterRenameEdges drives ALTER TABLE RENAME through
// schema-qualified, quoted and temp trigger/view references.
func TestBattery35_AlterRenameEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE orig(a INTEGER, b TEXT)",
		"CREATE TABLE other(c INTEGER)",
		"INSERT INTO orig VALUES (1, 'x')",
		"CREATE VIEW v_orig AS SELECT a, b FROM orig",
		"CREATE TRIGGER tr_orig AFTER INSERT ON orig BEGIN INSERT INTO other(c) SELECT a FROM orig; END",
		"CREATE TEMP VIEW tv_orig AS SELECT * FROM orig",
		"CREATE TRIGGER tr2 AFTER DELETE ON orig BEGIN SELECT 1; END",
		"ALTER TABLE orig RENAME TO renamed",
	)
	batteryDrain(t, db, "SELECT * FROM renamed", "SELECT * FROM v_orig")
	batteryOK(t, db, "INSERT INTO renamed VALUES (2, 'y')")
	batteryDrain(t, db, "SELECT * FROM other")
}

// TestBattery35_JSONEdits drives json_replace/json_insert dispatcher
// branches and JSON5 object/array separators.
func TestBattery35_JSONEdits(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT json_replace('{\"a\":1}', '$.a', 2)",
		"SELECT json_insert('{\"a\":1}', '$.b', 2)",
		"SELECT json_set('{\"a\":1}', '$.a', 2)",
		"SELECT json_remove('{\"a\":1}', '$.a')",
		"SELECT jsonb_replace('{\"a\":1}', '$.a', 2)",
		"SELECT jsonb_insert('{\"a\":1}', '$.b', 2)",
		"SELECT json('{a: 1 , b: [1 , 2]}')",
	)
}
