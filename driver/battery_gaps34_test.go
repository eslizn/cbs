package driver_test

// Gap-closing battery tests (task 52) part 34: index introspection with
// COLLATE/expression/WITHOUT ROWID shapes, parameter type conversion and
// aggregate queries containing EXISTS / IN subqueries.

import (
	"testing"
)

// TestBattery34_PragmaIndexShapes drives index_info/index_xinfo against
// collated, descending, partial and expression indexes, plus WITHOUT
// ROWID secondary-index primary-key suffixes.
func TestBattery34_PragmaIndexShapes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE parent(id INTEGER PRIMARY KEY, x INTEGER, y INTEGER)",
		"CREATE UNIQUE INDEX ux ON parent(x COLLATE BINARY DESC) WHERE x > 0",
		"CREATE INDEX ix ON parent(x, y DESC)",
		"CREATE INDEX ix2 ON parent(lower(x))",
		"CREATE INDEX ix3 ON parent(x + 1)",
		"CREATE TABLE w(a TEXT, b INTEGER, c TEXT UNIQUE, PRIMARY KEY(a, b)) WITHOUT ROWID",
		"CREATE INDEX w_b ON w(b)",
	)
	batteryDrain(t, db,
		"PRAGMA index_info(ux)",
		"PRAGMA index_xinfo(ux)",
		"PRAGMA index_xinfo(ix)",
		"PRAGMA index_info(ix2)",
		"PRAGMA index_xinfo(ix2)",
		"PRAGMA index_info(ix3)",
		"PRAGMA index_xinfo(ix3)",
		"PRAGMA index_list(w)",
		"PRAGMA index_info(w_b)",
		"PRAGMA index_xinfo(w_b)",
		"PRAGMA index_xinfo(sqlite_autoindex_w_1)",
	)
}

// TestBattery34_ParamTypes covers convertGoValue bool/unsupported branches
// and parameter counting in UNION / CTE / OFFSET queries.
func TestBattery34_ParamTypes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER, b TEXT, c REAL)",
		"INSERT INTO t VALUES (1, 'x', 1.5), (2, 'y', 2.5)",
	)
	// bool parameter.
	if _, err := db.Exec("INSERT INTO t(a, b, c) VALUES (?, ?, ?)", 3, "z", true); err != nil {
		t.Fatalf("bool param: %v", err)
	}
	// unsupported parameter type fails cleanly.
	if _, err := db.Exec("INSERT INTO t(a) VALUES (?)", struct{ X int }{1}); err == nil {
		t.Fatal("struct param must fail")
	}
	// Parameter counting across compound/CTE/LIMIT shapes.
	batteryDrain(t, db,
		"SELECT a FROM t WHERE a = ? UNION ALL SELECT a FROM t WHERE a = ?",
		"SELECT a FROM t WHERE a = ? UNION SELECT a FROM t WHERE a = ?",
		"WITH c(x) AS (SELECT a FROM t WHERE a = ?) SELECT * FROM c",
		"SELECT a FROM t WHERE a = ? ORDER BY a LIMIT ?",
		"SELECT a FROM t WHERE a = ? ORDER BY a LIMIT ? OFFSET ?",
		"SELECT a FROM t WHERE a IN (SELECT a FROM t WHERE a = ?)",
		"SELECT a FROM t WHERE a = ? INTERSECT SELECT a FROM t WHERE a = ?",
	)
}

// TestBattery34_AggregateSubqueries drives compileOverAgg with EXISTS and
// IN subqueries inside aggregate queries (HAVING and projection).
func TestBattery34_AggregateSubqueries(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(g TEXT, v INTEGER)",
		"CREATE TABLE u(id INTEGER)",
		"INSERT INTO t VALUES ('a', 1), ('a', 2), ('b', 3)",
		"INSERT INTO u VALUES (1), (2)",
	)
	batteryDrain(t, db,
		"SELECT g, sum(v) FROM t GROUP BY g HAVING EXISTS (SELECT 1 FROM u WHERE u.id = 1)",
		"SELECT g, 1 IN (SELECT id FROM u) FROM t GROUP BY g",
		"SELECT g, sum(v) FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.id = t.v) GROUP BY g",
		"SELECT g, count(*) FROM t GROUP BY g HAVING count(*) > 0 AND NOT EXISTS (SELECT 1 FROM u WHERE u.id < 0)",
	)
	batteryVal(t, db, "SELECT count(*) FROM (SELECT g FROM t GROUP BY g HAVING EXISTS (SELECT 1 FROM u WHERE u.id = 1))", int64(2))
}

// TestBattery34_UnionParams covers countWalkQuery compound order/limit.
func TestBattery34_UnionParams(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(a INTEGER)")
	batteryOK(t, db, "INSERT INTO t VALUES (1), (2), (3)")
	batteryDrain(t, db,
		"SELECT a FROM t UNION ALL SELECT a FROM t ORDER BY a LIMIT ?",
		"SELECT a FROM t UNION SELECT a FROM t ORDER BY a DESC LIMIT ? OFFSET ?",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < ?) SELECT x FROM c",
	)
}
