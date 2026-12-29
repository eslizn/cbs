package driver_test

// Gap-closing battery tests (task 52) part 31: UPDATE expression binding
// corners, scalar min/max aggregates, JSON/JSONB breadth, join forms,
// UPSERT targets, EXPLAIN and misc scalar functions.

import (
	"testing"
)

// TestBattery31_UpdateExprBinding drives bindExprColumns across CASE,
// BETWEEN, IN, COLLATE and window-FILTER shapes inside UPDATE SET.
func TestBattery31_UpdateExprBinding(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT)",
		"INSERT INTO t VALUES (1, 1, 'x'), (2, 2, 'y'), (3, 3, 'z'), (4, 4, 'w')",
		"UPDATE t SET b = CASE WHEN a > 2 THEN 'big' ELSE 'small' END WHERE id = 1",
		"UPDATE t SET b = CASE a WHEN 2 THEN 'two' ELSE 'other' END WHERE id = 2",
		"UPDATE t SET b = b COLLATE NOCASE WHERE id = 3",
		"UPDATE t SET b = CASE WHEN a BETWEEN 2 AND 3 THEN 'mid' ELSE 'edge' END WHERE id = 4",
		"UPDATE t SET b = CASE WHEN a IN (1, 3) THEN 'odd' ELSE 'even' END WHERE id = 1",
	)
	batteryVal(t, db, "SELECT b FROM t WHERE id = 1", "odd")
	batteryScan(t, db, "SELECT b FROM t ORDER BY id")
}

// TestBattery31_ScalarMinMaxAggregates covers scalar min/max over grouped
// rows and window functions mixed with GROUP BY (compileOverAgg).
func TestBattery31_ScalarMinMaxAggregates(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(g TEXT, a INTEGER, b INTEGER)")
	batteryOK(t, db, "INSERT INTO t VALUES ('x', 1, 5), ('x', 2, 4), ('y', 3, 3), ('y', 4, 2)")
	batteryDrain(t, db,
		"SELECT g, min(a, b) FROM t GROUP BY g",
		"SELECT g, max(a, b) FROM t GROUP BY g",
		"SELECT g, min(a, b), max(a, b) FROM t GROUP BY g HAVING count(*) > 1",
		"SELECT g, a FROM t GROUP BY g ORDER BY g",
		"SELECT g, sum(a) FROM t GROUP BY g",
		"SELECT g, sum(a) OVER (PARTITION BY g ORDER BY b) FROM t GROUP BY g",
		"SELECT g, count(*) FROM t GROUP BY g ORDER BY g DESC LIMIT 1",
	)
	batteryDrain(t, db,
		"SELECT a FROM t GROUP BY g",
		"SELECT g, count(*) FROM t GROUP BY g",
		"SELECT sum(a) FROM t",
		"SELECT count(*) FROM t",
	)
}

// TestBattery31_JsonBreadth drives JSON/JSONB set/remove/patch/extract
// forms plus JSON5 unquoted keys and the json_each/json_tree iterators.
func TestBattery31_JsonBreadth(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT json_set('{\"a\":1}', '$.a', 2)",
		"SELECT json_set('{\"a\":{\"b\":1}}', '$.a.b', 2, '$.c', 3)",
		"SELECT json_insert('{\"a\":1}', '$.a', 9, '$.b', 2)",
		"SELECT json_replace('{\"a\":1}', '$.a', 9, '$.b', 2)",
		"SELECT json_remove('{\"a\":1,\"b\":2}', '$.a', '$.b')",
		"SELECT json_patch('{\"a\":1}', '{\"b\":2}')",
		"SELECT json_extract('{\"a\":[1,2,{\"b\":3}]}', '$.a[2].b')",
		"SELECT json_type('{\"a\":1}', '$.a')",
		"SELECT json_type('5')",
		"SELECT json_valid('{bad')",
		"SELECT json_array_length('[\"a\",\"b\"]')",
		"SELECT json_quote('it''s')",
		"SELECT json('{\"a\": 1}')",
		"SELECT jsonb('{\"a\": 1}')",
		"SELECT json_array(1, 'x', NULL)",
		"SELECT json_object('a', 1, 'b', 'x')",
		"SELECT json_each.value FROM json_each('{\"a\":1,\"b\":2}')",
		"SELECT json_tree.value FROM json_tree('{\"a\":[1,2]}')",
		"SELECT json_extract('{\"a b\":1}', '$.\"a b\"')",
		"SELECT jsonb_extract(jsonb('{\"a\":1}'), '$.a')",
		"SELECT jsonb_set(jsonb('{\"a\":1}'), '$.a', jsonb('2'))",
		"SELECT jsonb_insert(jsonb('{\"a\":1}'), '$.a', jsonb('9'), '$.b', jsonb('2'))",
		"SELECT jsonb_replace(jsonb('{\"a\":1}'), '$.a', jsonb('9'))",
		"SELECT jsonb_remove(jsonb('{\"a\":1,\"b\":2}'), '$.a')",
		"SELECT jsonb_patch(jsonb('{\"a\":1}'), jsonb('{\"b\":2}'))",
		"SELECT jsonb_type(jsonb('{\"a\":1}'), '$.a')",
		"SELECT jsonb_array_length(jsonb('[1,2]'))",
		"SELECT jsonb_valid(jsonb('{\"a\":1}'))",

		"SELECT jsonb_array(1, 2)",
		"SELECT jsonb_object('a', 1)",
		"SELECT jsonb(json('{\"a\":1}'))",
		"SELECT json(jsonb('{\"a\":1}'))",
		"SELECT json_group_array(a) FROM (SELECT 1 AS a UNION ALL SELECT 2)",
		"SELECT json_group_object('k', a) FROM (SELECT 1 AS a UNION ALL SELECT 2)",
	)
	// JSON5 unquoted keys and escaped keys.
	batteryScan(t, db,
		"SELECT jsonb('{key: 1}')",
		"SELECT jsonb('{\\u0061: 2}')",
		"SELECT jsonb('{a: 1, b: [true, null, 0x1F]}')",
	)
}

// TestBattery31_JoinForms drives FULL/RIGHT/LEFT/CROSS/NATURAL joins and
// union set-ops through the exec join operators.
func TestBattery31_JoinForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE a(x INTEGER)",
		"CREATE TABLE b(x INTEGER)",
		"INSERT INTO a VALUES (1), (2), (2)",
		"INSERT INTO b VALUES (2), (3)",
	)
	batteryDrain(t, db,
		"SELECT * FROM a FULL OUTER JOIN b ON a.x = b.x",
		"SELECT * FROM a RIGHT JOIN b ON a.x = b.x",
		"SELECT * FROM a LEFT JOIN b ON a.x = b.x",
		"SELECT * FROM a CROSS JOIN b",
		"SELECT * FROM a, b WHERE a.x = b.x",
		"SELECT * FROM a NATURAL JOIN b",
		"SELECT * FROM a JOIN b USING (x)",
		"SELECT * FROM a LEFT JOIN b ON a.x = b.x WHERE b.x IS NULL",
		"SELECT a.x FROM a UNION SELECT x FROM b",
		"SELECT a.x FROM a UNION ALL SELECT x FROM b",
		"SELECT x FROM a INTERSECT SELECT x FROM b",
		"SELECT x FROM a EXCEPT SELECT x FROM b",
	)
	batteryVal(t, db, "SELECT count(*) FROM a FULL OUTER JOIN b ON a.x = b.x", int64(4))
}

// TestBattery31_UpsertTargets covers ON CONFLICT with unique indexes and
// upsert WHERE on the target row, plus rejecting partial unique indexes
// for unconditional conflict targets.
func TestBattery31_UpsertTargets(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT)",
		"CREATE UNIQUE INDEX t_a ON t(a)",
		"INSERT INTO t VALUES (1, 10, 'x'), (2, 20, 'y')",
		"INSERT INTO t VALUES (3, 10, 'z') ON CONFLICT(a) DO UPDATE SET b = excluded.b",
		"INSERT INTO t VALUES (4, 30, 'w') ON CONFLICT(id) DO UPDATE SET b = excluded.b WHERE t.b != excluded.b",
		"INSERT INTO t VALUES (5, 40, 'v') ON CONFLICT DO NOTHING",
	)
	batteryVal(t, db, "SELECT b FROM t WHERE a = 10", "z")
	batteryOK(t, db,
		"CREATE TABLE p(id INTEGER PRIMARY KEY, a INTEGER, b TEXT)",
		"CREATE UNIQUE INDEX p_a ON p(a) WHERE a > 0",
		"INSERT INTO p VALUES (1, 10, 'x')",
	)
	batteryErr(t, db, "INSERT INTO p VALUES (2, 10, 'z') ON CONFLICT(a) DO UPDATE SET b = excluded.b", "UNIQUE constraint failed")
	batteryOK(t, db,
		"CREATE TABLE u(id INTEGER PRIMARY KEY, v TEXT UNIQUE)",
		"INSERT INTO u VALUES (1, 'a')",
		"INSERT INTO u(id, v) VALUES (2, 'a') ON CONFLICT(v) DO UPDATE SET v = excluded.v || '!'",
	)
	batteryVal(t, db, "SELECT count(*) FROM u", int64(1))
}

// TestBattery31_ExplainForms drives EXPLAIN and EXPLAIN QUERY PLAN.
func TestBattery31_ExplainForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	batteryOK(t, db, "INSERT INTO t VALUES (1, 'x'), (2, 'y')")
	batteryDrain(t, db,
		"EXPLAIN SELECT * FROM t",
		"EXPLAIN QUERY PLAN SELECT * FROM t WHERE a = 1",
		"EXPLAIN SELECT * FROM t ORDER BY b",
		"EXPLAIN SELECT count(*) FROM t GROUP BY b",
		"EXPLAIN SELECT * FROM t JOIN t AS t2 ON t.a = t2.a",
		"EXPLAIN QUERY PLAN SELECT b, count(*) FROM t GROUP BY b HAVING count(*) > 1",
	)
}

// TestBattery31_MiscScalars covers a broad scalar-function sweep.
func TestBattery31_MiscScalars(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		"SELECT abs(-5), round(2.5), round(2.567, 2), ceil(1.2), floor(1.8)",
		"SELECT sign(-3), sign(0), sign(4)",
		"SELECT sqrt(16), exp(1), ln(1), log(100), log10(100), log(2, 8)",
		"SELECT pow(2, 10), mod(7, 3)",
		"SELECT pi()",
		"SELECT char(65, 66, 67)",
		"SELECT length('abc'), upper('abc'), lower('ABC')",
		"SELECT substr('hello', 2, 3), substr('hello', -3), instr('hello', 'll')",
		"SELECT replace('a-b-c', '-', '+'), trim('  x  '), ltrim('  x'), rtrim('x  ')",
		"SELECT 'x' LIKE 'x', 'abc' GLOB 'a*', 'a' || 'b'",
		"SELECT coalesce(NULL, NULL, 3), ifnull(NULL, 5), iif(1, 'a', 'b'), nullif(1, 1)",
		"SELECT typeof(1), typeof(1.5), typeof('x'), typeof(NULL), typeof(x''), typeof(json('{}'))",
		"SELECT quote('it''s'), quote(NULL), quote(1)",
		"SELECT hex(x'0102'), unhex('0102'), randomblob(4), zeroblob(3), length(zeroblob(3))",
		"SELECT cast(1.9 AS INTEGER), cast('12' AS INTEGER), cast(1 AS TEXT), cast(1 AS BLOB)",
		"SELECT 1 = 1, 1 != 2, 2 > 1, NULL IS NULL, 1 IS NOT NULL, 'a' < 'b'",
		"SELECT 1 + 2, 2 - 1, 3 * 4, 7 / 2, 7 % 2, -1, +2",
		"SELECT 1 << 3, 16 >> 2, 5 & 3, 5 | 2, ~0",
		"SELECT 'a' = 'a' COLLATE NOCASE, 'a' < 'B' COLLATE NOCASE",
		"SELECT CASE 1 WHEN 1 THEN 'one' END, CASE WHEN 0 THEN 'no' ELSE 'yes' END",
		"SELECT NULLIF(1, 2), coalesce(1, 2)",

		"SELECT random() IS NOT NULL",
		"SELECT likely(1), unlikely(0), likelihood(1, 0.5)",
		"SELECT min(3, 1, 2), max(3, 1, 2)",
		"SELECT sum(x) FROM (SELECT 1 AS x UNION ALL SELECT 2)",
		"SELECT group_concat(x, ',') FROM (SELECT 'a' AS x UNION ALL SELECT 'b')",
	)
}
