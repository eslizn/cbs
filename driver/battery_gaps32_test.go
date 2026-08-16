package driver_test

// Gap-closing battery tests (task 52) part 32: IndexLookup paths,
// PRAGMA read forms, distinct aggregates, row-value comparisons,
// IN-subqueries and scalar edge cases.

import (
	"testing"
)

// TestBattery32_IndexLookupPaths drives rowid and WITHOUT ROWID secondary
// index lookups, including miss paths and rowid projection.
func TestBattery32_IndexLookupPaths(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b INTEGER, c TEXT)",
		"CREATE INDEX t_b ON t(b)",
		"INSERT INTO t VALUES (1, 10, 'x'), (2, 20, 'y'), (3, 30, 'z')",
		"CREATE TABLE w(id INTEGER PRIMARY KEY, v TEXT, n INTEGER) WITHOUT ROWID",
		"CREATE INDEX w_v ON w(v)",
		"INSERT INTO w VALUES (10, 'a', 1), (20, 'b', 2)",
	)
	batteryDrain(t, db,
		"SELECT * FROM t WHERE b = 20",
		"SELECT * FROM t WHERE b = 999",
		"SELECT a, b FROM t WHERE b = 10",
		"SELECT rowid, a, b FROM t WHERE b = 20",
		"SELECT rowid FROM t WHERE b = 30",
		"SELECT * FROM w WHERE v = 'a'",
		"SELECT * FROM w WHERE v = 'zzz'",
		"SELECT id, v FROM w WHERE v = 'b'",
	)
	batteryVal(t, db, "SELECT c FROM t WHERE b = 20", "y")
	batteryVal(t, db, "SELECT n FROM w WHERE v = 'a'", int64(1))
}

// TestBattery32_PragmaQueryForms covers the PRAGMA read-side branches in
// the driver, including WITHOUT ROWID tables, expression and collated
// indexes, table_list and database_list.
func TestBattery32_PragmaQueryForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT COLLATE NOCASE, c INTEGER)",
		"CREATE INDEX t_b ON t(b)",
		"CREATE INDEX t_expr ON t(lower(b))",
		"CREATE TABLE w(id INTEGER, v TEXT UNIQUE, n INTEGER, PRIMARY KEY(id, n)) WITHOUT ROWID",
		"CREATE TABLE plain(x, y)",
		"CREATE VIEW v AS SELECT a, b FROM t",
	)
	batteryDrain(t, db,
		"PRAGMA table_xinfo(w)",
		"PRAGMA table_xinfo(t)",
		"PRAGMA table_info(plain)",
		"PRAGMA index_info(t_expr)",
		"PRAGMA index_list(w)",
		"PRAGMA index_list(t)",
		"PRAGMA index_xinfo(t_b)",
		"PRAGMA index_xinfo(t_expr)",
		"PRAGMA table_list",
		"PRAGMA database_list",
		"PRAGMA index_list(v)",
	)
}

// TestBattery32_DistinctAggregates covers DISTINCT forms of sum/avg/total/
// group_concat/json_group_array in the HashAggregate open loop.
func TestBattery32_DistinctAggregates(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(a INTEGER, g TEXT)")
	batteryOK(t, db, "INSERT INTO t VALUES (1, 'x'), (2, 'x'), (2, 'y'), (3, 'y'), (NULL, 'z')")
	batteryDrain(t, db,
		"SELECT sum(DISTINCT a) FROM t",
		"SELECT avg(DISTINCT a) FROM t",
		"SELECT total(DISTINCT a) FROM t",
		"SELECT group_concat(DISTINCT a) FROM t",
		"SELECT json_group_array(DISTINCT a) FROM t",
		"SELECT count(DISTINCT a) FROM t",
		"SELECT g, count(DISTINCT a), sum(DISTINCT a) FROM t GROUP BY g",
	)
	batteryVal(t, db, "SELECT count(DISTINCT a) FROM t", int64(3))
}

// TestBattery32_RowValues covers row-value comparison operators and
// IN-lists with row elements.
func TestBattery32_RowValues(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		"SELECT (1, 2) = (1, 2)",
		"SELECT (1, 2) = (1, 3)",
		"SELECT (1, 2) < (1, 3)",
		"SELECT (1, 2) <= (2, 1)",
		"SELECT (1, 2) > (0, 9)",
		"SELECT (1, 2) IS (1, 2)",
		"SELECT (1, 2) IS NOT (1, 3)",
		"SELECT (1, NULL) IS (1, NULL)",
		"SELECT (1, NULL) = (1, NULL)",
		"SELECT (1, 2) IN ((1, 2), (3, 4))",
		"SELECT (1, 2) IN ((9, 9))",
		"SELECT (1, 2) NOT IN ((1, 3))",
		"SELECT (a, b) FROM (SELECT 1 a, 2 b) WHERE (a, b) = (1, 2)",
	)
	batteryVal(t, db, "SELECT (1, 2) = (1, 2)", int64(1))
	batteryVal(t, db, "SELECT (1, 2) IS (1, 2)", int64(1))
}

// TestBattery32_InSubqueries covers expr IN (SELECT ...) and NOT IN with
// NULL and empty-set semantics.
func TestBattery32_InSubqueries(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(a INTEGER)")
	batteryOK(t, db, "INSERT INTO t VALUES (1), (2), (NULL)")
	batteryDrain(t, db,
		"SELECT a IN (SELECT a FROM t) FROM t",
		"SELECT a NOT IN (SELECT a FROM t) FROM t",
		"SELECT a IN (SELECT a FROM t WHERE a > 10) FROM t",
		"SELECT NULL IN (SELECT a FROM t) FROM t",
		"SELECT 1 IN (SELECT a FROM t WHERE a > 10)",
		"SELECT 1 NOT IN (SELECT a FROM t WHERE a > 10)",
		"SELECT 1 IN (SELECT a FROM t WHERE a = 2)",
	)
	batteryVal(t, db, "SELECT count(*) FROM t WHERE a IN (SELECT a FROM t WHERE a = 2)", int64(1))
}

// TestBattery32_ScalarEdges covers coalesce/ifnull/replace/log/ceil edge
// branches in the builtins table.
func TestBattery32_ScalarEdges(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		"SELECT coalesce(NULL, NULL)",
		"SELECT ifnull(1, 5)",
		"SELECT replace('abc', '', 'x')",
		"SELECT replace(x'0102', x'', x'ff')",
		"SELECT replace(x'0102', x'01', x'ff')",
		"SELECT ceil(NULL), floor(NULL), sqrt(NULL), ln(NULL), log(NULL), exp(NULL)",
		"SELECT log(0), log(-1), log(1, 2), log(0, 2), log(2, 0)",
		"SELECT sqrt(-1), ln(0), log10(-1)",
		"SELECT concat_ws(NULL, 'a', 'b')",
		"SELECT concat(NULL, 'a', NULL, 'b')",
		"SELECT ceil('abc'), floor('xyz')",
		"SELECT log('abc')",
	)
	batteryVal(t, db, "SELECT ifnull(1, 5)", int64(1))
	batteryVal(t, db, "SELECT replace('abc', '', 'x')", "abc")
}
