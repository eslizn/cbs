package driver_test

// Gap-closing battery tests (task 52) part 11: JSON multi-path/pretty/
// error-position, generated-column expression shapes, ALTER on WITHOUT
// ROWID tables, rowid expressions, DDL/DML variants and RETURNING.

import (
	"testing"
)

func TestBattery11_JsonEdges(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		"SELECT json_extract('{\"a\":1,\"b\":2}', '$.a', '$.b')",
		"SELECT jsonb_extract(jsonb('{\"a\":1,\"b\":2}'), '$.a', '$.b')",
		"SELECT json_extract('{\"a\":1}', '$.a', '$.zzz')",
		"SELECT json_extract('{\"a\":1}', NULL)",
		"SELECT json_error_position(x'0102')",
		"SELECT json_extract('\"\\v\"', '$')",
		"SELECT json_extract('\"\\0\"', '$')",
		"SELECT json_extract('\"\\x41\"', '$')",
		"SELECT json_extract('\"\\u0041\"', '$')",
		"SELECT json_extract('\"\\uD83D\\uDE00\"', '$')",
		"SELECT json_set('{}', '$.a', 1, '$.b', 2)",
		"SELECT jsonb_set(jsonb('{}'), '$.a', jsonb('1'), '$.b', jsonb('2'))",
		"SELECT json_remove('{\"a\":1,\"b\":2}', '$.a', '$.b')",
		"SELECT jsonb_remove(jsonb('{\"a\":1,\"b\":2}'), '$.a', '$.b')",
		"SELECT json_type(json('{\"a\":1}'), '$.a')",
		"SELECT json_array_length(json('[[1,2]]'), '$[0]')",
		"SELECT json_type('{\"a\":1}', '$.zzz')",
		"SELECT json_patch('{\"a\":1}', '{\"b\":2}')",
		"SELECT jsonb_patch(jsonb('{\"a\":1}'), jsonb('{\"b\":2}'))",
		"SELECT json_type('1')",
		"SELECT json_array_length('[1,2,3]', '$')",
	)
}

func TestBattery11_GeneratedAndAlterEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE gc(a INTEGER, b INTEGER, c INTEGER GENERATED ALWAYS AS (CASE WHEN a > 0 THEN a ELSE b END) VIRTUAL)",
		"CREATE TABLE gc2(a INTEGER, b INTEGER, c INTEGER GENERATED ALWAYS AS (a BETWEEN 1 AND 5) VIRTUAL)",
		"CREATE TABLE gc3(a TEXT, b TEXT, c INTEGER GENERATED ALWAYS AS (a LIKE 'x%') VIRTUAL)",
		"CREATE TABLE gc4(a INTEGER, c INTEGER GENERATED ALWAYS AS (a IN (1,2,3)) VIRTUAL)",
		"CREATE TABLE gc5(a INTEGER, c INTEGER GENERATED ALWAYS AS (a IS NULL) VIRTUAL)",
		"CREATE TABLE gc6(a INTEGER, b INTEGER, c INTEGER GENERATED ALWAYS AS (a IS DISTINCT FROM b) VIRTUAL)",
		"INSERT INTO gc(a, b) VALUES (1, 2), (0, 5)",
		"INSERT INTO gc2(a, b) VALUES (3, 0)",
		"INSERT INTO gc3(a, b) VALUES ('x1', 'q')",
		"INSERT INTO gc4(a) VALUES (2)",
		"INSERT INTO gc5(a) VALUES (NULL)",
		"INSERT INTO gc6(a, b) VALUES (1, 2), (NULL, NULL)",
		"CREATE TABLE wr(a TEXT PRIMARY KEY, b INTEGER) WITHOUT ROWID",
		"INSERT INTO wr VALUES ('p', 1), ('q', 2)",
		"ALTER TABLE wr ADD CONSTRAINT chk CHECK (b > 0)",
		"ALTER TABLE wr RENAME COLUMN b TO b2",
		"CREATE TABLE dc(a INTEGER, b INTEGER, c INTEGER)",
		"INSERT INTO dc VALUES (1, 2, 3), (4, 5, 6)",
		"CREATE INDEX dc_b ON dc(b)",
		"DROP INDEX dc_b",
		"ALTER TABLE dc DROP COLUMN b",
		"CREATE TABLE dc2(a INTEGER, b TEXT DEFAULT 'x', c REAL)",
		"ALTER TABLE dc2 DROP COLUMN a",
		"CREATE TABLE ul(a INTEGER, b INTEGER, UNIQUE(a, b))",
		"CREATE TABLE ul2(a INTEGER, b INTEGER, PRIMARY KEY(a, b)) WITHOUT ROWID",
		"CREATE INDEX ul2_b ON ul2(b) WHERE b > 0",
		"INSERT INTO ul VALUES (1, 2), (3, 4)",
		"INSERT INTO ul2 VALUES (1, 2), (3, 4)",
	)
	batteryDrain(t, db,
		"SELECT c FROM gc",
		"SELECT c FROM gc2",
		"SELECT c FROM gc3",
		"SELECT c FROM gc4",
		"SELECT c FROM gc5",
		"SELECT c FROM gc6",
	)
	batteryErr(t, db,
		"CREATE TABLE gcbad(a INTEGER, c INTEGER GENERATED ALWAYS AS (abs(random())) VIRTUAL)",
		"non-deterministic")
}

func TestBattery11_ExprAndRowidEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE ul(a INTEGER, b INTEGER, UNIQUE(a, b))",
		"INSERT INTO ul VALUES (1, 2), (3, 4)",
	)
	batteryDrain(t, db,
		"SELECT rowid FROM ul WHERE rowid = 1",
		"SELECT rowid FROM ul WHERE rowid > 0 AND b = 2",
		"SELECT rowid FROM ul WHERE rowid IN (1, 2)",
		"SELECT rowid FROM ul WHERE rowid IS NOT NULL",
		"SELECT rowid FROM ul WHERE rowid BETWEEN 1 AND 2",
		"SELECT rowid FROM ul WHERE rowid IS DISTINCT FROM 0",
		"SELECT rowid FROM ul WHERE NOT (rowid = 5)",
		"SELECT rowid FROM ul WHERE (rowid) = 1",
		"SELECT a FROM ul WHERE a = 1 COLLATE BINARY",
		"SELECT 'abc' GLOB 'a*'",
		"SELECT 'abc' LIKE 'A%' ESCAPE '\\'",
		"SELECT 1 IS NOT DISTINCT FROM 1",
		"SELECT CAST('12' AS INTEGER), CAST(1.9 AS INTEGER), CAST('x' AS REAL)",
		"SELECT 1 = 1 AND 2 = 2 OR 3 = 3",
		"SELECT NOT (1 = 2)",
		"SELECT CASE 2 WHEN 1 THEN 'a' WHEN 2 THEN 'b' END",
		"SELECT CASE WHEN NULL THEN 1 ELSE 2 END",
		"SELECT 5 BETWEEN 3 AND 7, 5 NOT BETWEEN 1 AND 2",
		"SELECT 3 IN (1, 2, 3), 3 NOT IN (1, 2)",
		"SELECT NULL IN (1, 2), 1 IN (1, NULL)",
		"SELECT x'01' = x'01', 1.5 = 1.5",
	)
}

func TestBattery11_DmlVariants(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)",
		"INSERT INTO t VALUES (1, 'x', 1.5), (2, 'y', 2.5), (3, 'z', 3.5)",
		"UPDATE t SET b = upper(b) WHERE a < 3",
		"DELETE FROM t WHERE a = 3",
		"INSERT INTO t VALUES (4, 'w', 4.5) RETURNING a, b",
		"UPDATE t SET c = c * 2 RETURNING a",
		"DELETE FROM t WHERE a = 4 RETURNING b",
		"CREATE VIEW v AS SELECT a, b FROM t WHERE a > 1",
		"DROP VIEW v",
		"CREATE TRIGGER tr AFTER UPDATE ON t BEGIN SELECT 1; END",
		"DROP TRIGGER tr",
		"DROP TABLE IF EXISTS dc",
		"CREATE TABLE w2(a INTEGER PRIMARY KEY, b INTEGER UNIQUE) WITHOUT ROWID",
		"INSERT INTO w2 VALUES (1, 10), (2, 20)",
		"INSERT OR REPLACE INTO w2 VALUES (3, 10)",
		"INSERT INTO w2 VALUES (4, 40) ON CONFLICT(a) DO NOTHING",
	)
	batteryVal(t, db, "SELECT count(*) FROM w2", int64(3))
}
