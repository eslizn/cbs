package driver_test

// Gap-closing battery tests (task 52) part 9: JSONB validity edge forms,
// date/time number parsing and modifiers, printf tails, WITHOUT ROWID FK
// cascades, ALTER rewrites over complex expressions, CTE shapes, window
// aggregates and deep trigger bodies.

import (
	"testing"
)

// TestBattery9_JsonbValidityEdges drives jsonb_valid/jsonb() over the
// malformed-but-parseable forms that exercise the JSONB validity walker.
func TestBattery9_JsonbValidityEdges(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT jsonb_valid(jsonb('0x1a'))",
		"SELECT jsonb_valid(jsonb('0x1A'))",
		"SELECT jsonb_valid(jsonb('-0x1A'))",
		"SELECT jsonb_valid(jsonb('0xFF'))",
		"SELECT jsonb_valid(jsonb('1.'))",
		"SELECT jsonb_valid(jsonb('.5'))",
		"SELECT jsonb_valid(jsonb('-5.'))",
		"SELECT jsonb_valid(jsonb('5.e3'))",
		"SELECT jsonb_valid(jsonb('1e-3'))",
		"SELECT jsonb_valid(jsonb('1e+3'))",
		"SELECT jsonb_valid(jsonb(' 1 '))",
		"SELECT jsonb_valid(jsonb('{a: 1}'))",
		"SELECT jsonb_valid(jsonb('{a:1,}'))",
		"SELECT jsonb_valid(jsonb('[1,2,3]'))",
		"SELECT jsonb_valid(jsonb('{\"a\":\"\\u0041\"}'))",
		"SELECT jsonb_valid(jsonb('\"\\uD83D\\uDE00\"'))",
		"SELECT jsonb_valid(jsonb('\"a\\\\nb\"'))",
		"SELECT jsonb_valid(jsonb('\"ctrl\\u0001\"'))",
		"SELECT jsonb_valid(jsonb('\"tab\\there\"'))",
		"SELECT jsonb_valid(jsonb('\"\\0\"'))",
		"SELECT jsonb_valid(jsonb('\"\\v\"'))",
		"SELECT jsonb_valid(jsonb('{\"a\":[1,{\"b\":2}],\"c\":true}'))",
		"SELECT jsonb_valid(jsonb('123456789012345678901234567890'))",
		"SELECT jsonb_valid(jsonb('-123456789012345678901234567890'))",
		"SELECT jsonb_valid(jsonb('9e999'))",
		"SELECT jsonb_valid(jsonb('-9e999'))",
		"SELECT jsonb_valid(jsonb('NaN'))",
		"SELECT jsonb_valid(jsonb('Infinity'))",
		"SELECT jsonb_valid(jsonb('+1'))",
		"SELECT jsonb_valid(jsonb('-0'))",
		"SELECT jsonb_valid(jsonb('2.0'))",
		"SELECT jsonb_valid(jsonb('1e2'))",
		"SELECT jsonb_valid(jsonb('\"simple\"'))",
		"SELECT jsonb_valid(jsonb('[[],{}]'))",
		"SELECT jsonb_valid(jsonb('{\"n\":null,\"t\":true,\"f\":false}'))",
		"SELECT jsonb_valid(jsonb('\"\\uD83D\"'))",
	)
	batteryScan(t, db,
		"SELECT json_extract('{\"a\":{\"b\":[1,2,{\"c\":3}]}}', '$.a.b[2].c')",
		"SELECT json_extract('{\"a\":[{\"b\":1},{\"b\":2}]}', '$[#-1].b')",
		"SELECT json_extract('{\"a\":[1,2,3]}', '$[#-1]')",
		"SELECT json_set('{}', '$.a[0].b', 1)",
		"SELECT json_insert('{}', '$.a', 1)",
		"SELECT json_remove('{\"a\":{\"b\":1}}', '$.a.b')",
		"SELECT json_replace('{\"a\":[1]}', '$[0]', 9)",
		"SELECT json_object('a', json('{\"b\":1}'), 'c', json('[1]'))",
		"SELECT json_array_length('[1,[2],{\"a\":3}]')",
		"SELECT json_type(jsonb('{\"a\":1}'), '$.a')",
		"SELECT json_quote(jsonb('{\"a\":1}'))",
	)
}

// TestBattery9_DateTimeNumberTails covers the date/time numeric input
// parser and modifier words.
func TestBattery9_DateTimeNumberTails(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT datetime('2024-01-15 12:30:45.123')",
		"SELECT datetime('2024-01-15 12:30:45.123456')",
		"SELECT datetime('2024-01-15T12:30:45')",
		"SELECT datetime('2024-01-15t12:30:45')",
		"SELECT datetime('2024-01-15 12:30:45+02:00')",
		"SELECT datetime('2024-01-15 12:30:45-05:30')",
		"SELECT datetime('2024-01-15 12:30:45Z')",
		"SELECT datetime('now')",
		"SELECT date('now')",
		"SELECT time('now')",
		"SELECT julianday('now')",
		"SELECT datetime('2024-01-15 12:30:45', 'ceiling')",
		"SELECT datetime('2024-01-15 12:30:45', 'floor')",
		"SELECT datetime('2024-01-15 12:30:45', 'julianday')",
		"SELECT datetime(2450324.5, 'julianday')",
		"SELECT datetime('2024-01-15 12:30:45', 'auto')",
		"SELECT strftime('%Y-%m-%d %H:%M:%S', '2024-01-15 12:30:45', 'unixepoch')",
		"SELECT strftime('%s', '2024-01-15 12:30:45', 'utc')",
		"SELECT unixepoch('2024-01-15 12:30:45.5', 'subsec')",
		"SELECT datetime('2024-01-15', 'startofday')",
		"SELECT datetime('2024-01-15', 'startofmonth')",
		"SELECT datetime('2024-01-15', 'startofyear')",
		"SELECT datetime('2024-01-15', 'weekday 0')",
		"SELECT datetime('2024-01-15', '+0 days')",
		"SELECT datetime('2024-01-15', '1 day')",
		"SELECT datetime('2024-01-15', '-1.5 days')",
		"SELECT datetime('2024-01-15', '+12 hours')",
		"SELECT datetime('2024-01-15', '+30 minutes')",
		"SELECT datetime('2024-01-15', '+45 seconds')",
		"SELECT datetime('2024-01-15', '+100 milliseconds')",
		"SELECT datetime('2024-01-15', '+500 microseconds')",
		"SELECT time('12:30:45.999')",
		"SELECT time('12:30')",
		"SELECT strftime('%f', '2024-01-15 12:30:45')",
		"SELECT strftime('%H:%M:%S', '2024-01-15 12:30:45')",
		"SELECT date('2024-02-29', '+1 year')",
		"SELECT date('2024-01-31', '+1 month')",
		"SELECT datetime('2024-03-31', '-1 month')",
		"SELECT datetime('2024-01-31', '+1 month')",
	)
}

// TestBattery9_WithoutRowIDFk drives WITHOUT ROWID tables through FK
// cascades and REPLACE with secondary unique indexes.
func TestBattery9_WithoutRowIDFk(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA foreign_keys = ON",
		"CREATE TABLE par(k TEXT PRIMARY KEY, v INTEGER) WITHOUT ROWID",
		"CREATE TABLE ch(k TEXT PRIMARY KEY, pk TEXT REFERENCES par(k) ON DELETE CASCADE ON UPDATE CASCADE) WITHOUT ROWID",
		"CREATE INDEX ch_pk ON ch(pk)",
		"INSERT INTO par VALUES ('a', 1), ('b', 2)",
		"INSERT INTO ch VALUES ('c1', 'a'), ('c2', 'b')",
		"UPDATE par SET k = 'A' WHERE k = 'a'",
		"DELETE FROM par WHERE k = 'b'",
	)
	batteryRows(t, db, "SELECT k FROM ch", 1)
	batteryVal(t, db, "SELECT k FROM ch", "c1")
	batteryOK(t, db,
		"CREATE TABLE wr(a TEXT PRIMARY KEY, b INTEGER UNIQUE) WITHOUT ROWID",
		"INSERT INTO wr VALUES ('p', 10), ('q', 20)",
		"INSERT OR REPLACE INTO wr VALUES ('r', 10)",
		"UPDATE wr SET b = 30 WHERE a = 'q'",
	)
	batteryVal(t, db, "SELECT a FROM wr WHERE b = 10", "r")
	batteryVal(t, db, "SELECT count(*) FROM wr", int64(2))

	// ON DELETE SET NULL / SET DEFAULT / RESTRICT with WITHOUT ROWID
	// children (covers the FK action scan/replace helpers).
	batteryOK(t, db,
		"CREATE TABLE p2(k TEXT PRIMARY KEY) WITHOUT ROWID",
		"CREATE TABLE s1(k TEXT PRIMARY KEY, fk TEXT REFERENCES p2(k) ON DELETE SET NULL) WITHOUT ROWID",
		"CREATE TABLE s2(k TEXT PRIMARY KEY, fk TEXT DEFAULT 'dflt' REFERENCES p2(k) ON DELETE SET DEFAULT) WITHOUT ROWID",
		"CREATE TABLE s3(k TEXT PRIMARY KEY, fk TEXT REFERENCES p2(k) ON DELETE RESTRICT) WITHOUT ROWID",
		"INSERT INTO p2 VALUES ('x'), ('y'), ('dflt')",
		"INSERT INTO s1 VALUES ('a', 'x'), ('b', 'y')",
		"INSERT INTO s2 VALUES ('c', 'x')",
		"INSERT INTO s3 VALUES ('e', 'y')",
		"DELETE FROM p2 WHERE k = 'x'",
	)
	batteryVal(t, db, "SELECT fk FROM s1 WHERE k = 'a'", nil)
	batteryVal(t, db, "SELECT fk FROM s2 WHERE k = 'c'", "dflt")
	batteryErr(t, db, "DELETE FROM p2 WHERE k = 'y'", "FOREIGN KEY constraint failed")
	batteryVal(t, db, "SELECT fk FROM s3 WHERE k = 'e'", "y")

	// WITHOUT ROWID child without an index on the FK column (full-scan
	// cascade path).
	batteryOK(t, db,
		"CREATE TABLE p3(k TEXT PRIMARY KEY) WITHOUT ROWID",
		"CREATE TABLE s4(k TEXT PRIMARY KEY, fk TEXT REFERENCES p3(k) ON DELETE CASCADE) WITHOUT ROWID",
		"INSERT INTO p3 VALUES ('m'), ('n')",
		"INSERT INTO s4 VALUES ('u', 'm'), ('v', 'n')",
		"DELETE FROM p3 WHERE k = 'm'",
	)
	batteryVal(t, db, "SELECT count(*) FROM s4", int64(1))
	batteryVal(t, db, "SELECT k FROM s4", "v")
}

// TestBattery9_AlterComplexExpressions rewrites columns referenced inside
// generated columns, CHECK constraints, triggers and views.
func TestBattery9_AlterComplexExpressions(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER, b INTEGER, c INTEGER GENERATED ALWAYS AS (a + b) STORED)",
		"CREATE TABLE log(id INTEGER, msg TEXT)",
		"CREATE TRIGGER tg AFTER INSERT ON t BEGIN INSERT INTO log VALUES (NEW.c, 'c=' || NEW.a); END",
		"CREATE VIEW v AS SELECT a + b AS s, c FROM t",
		"INSERT INTO t(a, b) VALUES (1, 2)",
		"ALTER TABLE t RENAME COLUMN a TO a2",
		"ALTER TABLE t RENAME COLUMN b TO b2",
		"INSERT INTO t(a2, b2) VALUES (3, 4)",
		"ALTER TABLE t ADD COLUMN d INTEGER DEFAULT (a2 * 2)",
	)
	batteryDrain(t, db, "SELECT * FROM v")
	batteryVal(t, db, "SELECT c FROM t WHERE a2 = 3", int64(7))
	batteryVal(t, db, "SELECT msg FROM log WHERE id = 7", "c=3")
	// ALTER with CHECK and partial index surviving.
	batteryOK(t, db,
		"CREATE TABLE chk(a INTEGER, b INTEGER, CHECK (b > 0))",
		"CREATE INDEX chk_part ON chk(b) WHERE b > 10",
		"INSERT INTO chk VALUES (1, 5)",
		"ALTER TABLE chk RENAME COLUMN b TO b2",
		"INSERT INTO chk VALUES (2, 20)",
	)
	batteryVal(t, db, "SELECT b2 FROM chk WHERE a = 2", int64(20))
	batteryErr(t, db, "INSERT INTO chk VALUES (3, -1)", "CHECK constraint failed")
}

// TestBattery9_CteAndAggTails covers CTE column aliases, multiple
// recursive references and distinct/ordered aggregates.
func TestBattery9_CteAndAggTails(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		"WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM cnt WHERE x < 5) SELECT sum(x) FROM cnt",
		"WITH RECURSIVE fib(a, b) AS (SELECT 0, 1 UNION ALL SELECT b, a + b FROM fib WHERE b < 100) SELECT count(*) FROM fib",
		"WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM t WHERE x < 3) SELECT * FROM t AS t1 JOIN t AS t2 ON t1.x = t2.x",
		"WITH cte(a, b) AS (SELECT 1, 2) SELECT a + b FROM cte",
		"SELECT count(DISTINCT a) FROM (SELECT 1 AS a UNION ALL SELECT 1 UNION ALL SELECT 2)",
		"SELECT group_concat(DISTINCT a) FROM (SELECT 1 AS a UNION ALL SELECT 2 UNION ALL SELECT 1)",
		"SELECT sum(a) FILTER (WHERE a > 1) FROM (SELECT 1 AS a UNION ALL SELECT 2)",
		"SELECT a, sum(a) OVER (PARTITION BY a ORDER BY a ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM (SELECT 1 AS a UNION ALL SELECT 1 UNION ALL SELECT 2)",
		"SELECT count(*) FILTER (WHERE x % 2 = 0) OVER (ORDER BY x ROWS UNBOUNDED PRECEDING) FROM (SELECT 1 AS x UNION ALL SELECT 2 UNION ALL SELECT 3)",
	)
	batteryOK(t, db,
		"CREATE TABLE g(k TEXT, v INTEGER)",
		"INSERT INTO g VALUES ('a', 1), ('b', 2), ('a', 3)",
		"CREATE INDEX g_k ON g(k)",
	)
	batteryDrain(t, db,
		"SELECT k, sum(v) FROM g GROUP BY k ORDER BY k",
		"SELECT k, sum(v) FILTER (WHERE v > 1) FROM g GROUP BY k",
		"SELECT k, count(*) FROM g GROUP BY k HAVING count(*) > 1",
		"SELECT sum(v) OVER (ORDER BY k) FROM g",
		"SELECT k, row_number() OVER (PARTITION BY k ORDER BY v) FROM g",
	)
}

// TestBattery9_ExprRowsAndSubqueries covers row values in INSERT/SET,
// scalar subqueries in expressions and IN-list corners.
func TestBattery9_ExprRowsAndSubqueries(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER, b INTEGER)",
		"INSERT INTO t(a, b) VALUES (1, 2), (3, 4), (5, 6)",
		"CREATE TABLE lookup(x INTEGER)",
		"INSERT INTO lookup VALUES (2), (4)",
	)
	batteryDrain(t, db,
		"SELECT * FROM t WHERE a IN (SELECT x FROM lookup)",
		"SELECT * FROM t WHERE a NOT IN (SELECT x FROM lookup)",
		"SELECT * FROM t WHERE EXISTS (SELECT 1 FROM lookup WHERE lookup.x = t.b)",
		"SELECT a, (SELECT max(x) FROM lookup) FROM t",
		"SELECT a, CASE WHEN a IN (1, 3) THEN 'odd' ELSE 'even' END FROM t",
		"SELECT * FROM t WHERE a = (SELECT x FROM lookup WHERE x = 2)",
		"SELECT * FROM t WHERE (SELECT max(x) FROM lookup) > 1",
	)
}
