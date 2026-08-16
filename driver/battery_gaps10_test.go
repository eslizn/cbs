package driver_test

// Gap-closing battery tests (task 52) part 10: UPSERT excluded-value
// substitution over every expression node, printf/datetime tails, JSON
// path quoting, WITHOUT ROWID full scans and window/aggregate edges.

import (
	"testing"
)

// TestBattery10_UpsertExprSubstitution drives UPSERT DO UPDATE SET through
// BinaryOp, UnaryOp, Paren, FuncCall, InList, IsNull, Like, Case and
// IS DISTINCT FROM expressions referencing excluded.*.
func TestBattery10_UpsertExprSubstitution(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE u(a INTEGER PRIMARY KEY, b INTEGER, c INTEGER, d INTEGER, e INTEGER, f TEXT, g INTEGER)",
		"INSERT INTO u VALUES (1, 10, 100, 1000, 10000, 'x', 0)",
		"INSERT INTO u(a, b) VALUES (1, 1) ON CONFLICT(a) DO UPDATE SET b = excluded.b + 1",
		"INSERT INTO u(a, c) VALUES (1, 2) ON CONFLICT(a) DO UPDATE SET c = abs(excluded.c)",
		"INSERT INTO u(a, d) VALUES (1, 3) ON CONFLICT(a) DO UPDATE SET d = CASE WHEN excluded.d > 0 THEN excluded.d ELSE 0 END",
		"INSERT INTO u(a, e) VALUES (1, 4) ON CONFLICT(a) DO UPDATE SET e = excluded.e IN (1, 2)",
		"INSERT INTO u(a, f) VALUES (1, 'y') ON CONFLICT(a) DO UPDATE SET f = excluded.f LIKE 'y%'",
		"INSERT INTO u(a, g) VALUES (1, 5) ON CONFLICT(a) DO UPDATE SET g = excluded.g IS NULL",
		"INSERT INTO u(a, b) VALUES (1, 6) ON CONFLICT(a) DO UPDATE SET b = (excluded.b)",
		"INSERT INTO u(a, b) VALUES (1, 7) ON CONFLICT(a) DO UPDATE SET b = -excluded.b",
		"INSERT INTO u(a, b) VALUES (1, 8) ON CONFLICT(a) DO UPDATE SET b = excluded.b IS DISTINCT FROM 9",
		"INSERT INTO u(a, b) VALUES (1, 9) ON CONFLICT(a) DO UPDATE SET b = excluded.b WHERE excluded.b > 5",
	)
	batteryVal(t, db, "SELECT b FROM u WHERE a = 1", int64(9))
	batteryVal(t, db, "SELECT c FROM u WHERE a = 1", int64(2))
	batteryVal(t, db, "SELECT d FROM u WHERE a = 1", int64(3))
	batteryVal(t, db, "SELECT e FROM u WHERE a = 1", int64(0))
	batteryVal(t, db, "SELECT f FROM u WHERE a = 1", "1")
	batteryVal(t, db, "SELECT g FROM u WHERE a = 1", int64(0))
}

// TestBattery10_PrintfTails covers the alternate quoting, UTF-8 prefix
// truncation, numeric-prefix and float round-trip paths of printf.
func TestBattery10_PrintfTails(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT printf('%Q', char(9))",
		"SELECT printf('%q', char(9))",
		"SELECT printf('%Q', 'a''b')",
		"SELECT printf('%q', 'it''s')",
		"SELECT printf('%.2s', char(128))",
		"SELECT printf('%.1s', char(195, 164))",
		"SELECT printf('%d', '12.5')",
		"SELECT printf('%d', '1e3')",
		"SELECT printf('%d', '1e')",
		"SELECT printf('%d', '999999999999999999999999')",
		"SELECT printf('%d', '1.5.6')",
		"SELECT printf('%d', 'abc')",
		"SELECT printf('%.17g', 49.47)",
		"SELECT printf('%.17g', 0.1)",
	)
}

// TestBattery10_DateTimeTails2 covers numeric date/time inputs and
// strftime/timezone modifier edges.
func TestBattery10_DateTimeTails2(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT datetime(0)",
		"SELECT datetime(1.5)",
		"SELECT datetime(-1)",
		"SELECT datetime(1700000000)",
		"SELECT datetime('2024-01-15 12:30:45', '+1 day', '-1 day')",
		"SELECT strftime('%J', '2024-01-15')",
		"SELECT strftime('%W', '2024-01-15')",
		"SELECT strftime('%G', '2024-01-15')",
		"SELECT strftime('%g', '2024-01-15')",
		"SELECT strftime('%V', '2024-01-15')",
		"SELECT strftime('%s', '2024-01-15')",
		"SELECT time('now', 'localtime')",
		"SELECT datetime('now', 'utc')",
	)
}

// TestBattery10_JsonPathTails covers quoted keys, append indexes, validity
// flags and error positions.
func TestBattery10_JsonPathTails(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT json_extract('{\"a.b\":1}', '$.\"a.b\"')",
		"SELECT json_extract('[1,2]', '$[#]')",
		"SELECT json_extract('{\"a\":1}', '$.a[0]')",
		"SELECT json_extract('{\"a\":[1,2]}', '$')",
		"SELECT json_valid('{\"a\":1}', 2)",
		"SELECT json_valid('{a:1}', 4)",
		"SELECT json_valid('{a:1}', 8)",
		"SELECT json_valid('{\"a\":1}', NULL)",
		"SELECT json_valid('x', 1)",
		"SELECT jsonb_valid(jsonb('{\"a\":1}'), 4)",
		"SELECT jsonb_valid(jsonb('[1,2]'), 8)",
		"SELECT json_error_position('{\"a\":}')",
		"SELECT json_error_position(jsonb('{\"a\":1}'))",
		"SELECT json_quote(char(9, 10, 13))",
	)
	batteryQErr(t, db, "SELECT json_valid('{}', 16)", "FLAGS")
	batteryQErr(t, db, "SELECT json_valid('{}', 0)", "FLAGS")
	batteryQErr(t, db, "SELECT json_extract('{\"a\":1}', '$.')", "bad JSON path")
}

// TestBattery10_ExecTails covers WITHOUT ROWID full scans, aggregates,
// ordered-group aggregates and window frame variants.
func TestBattery10_ExecTails(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wr(a TEXT PRIMARY KEY, b INTEGER UNIQUE, c TEXT) WITHOUT ROWID",
		"INSERT INTO wr VALUES ('p', 10, 'x'), ('q', 20, 'y'), ('r', 30, 'z')",
		"CREATE TABLE g(k TEXT, v INTEGER)",
		"INSERT INTO g VALUES ('a', 1), ('b', 2), ('a', 3), ('b', 4)",
	)
	batteryDrain(t, db,
		"SELECT * FROM wr",
		"SELECT a, b, c FROM wr ORDER BY a",
		"SELECT count(*), sum(v), avg(v), min(v), max(v), total(v) FROM g",
		"SELECT k, group_concat(v, '-') FROM g GROUP BY k",
		"SELECT k, json_group_array(v) FROM g GROUP BY k",
		"SELECT k, json_group_object(k, v) FROM g GROUP BY k",
		"SELECT count(*) FILTER (WHERE v > 2) FROM g",
		"SELECT sum(v) FILTER (WHERE v > 1) FROM g",
		"SELECT v, sum(v) OVER (ORDER BY v ROWS BETWEEN CURRENT ROW AND 2 FOLLOWING) FROM g",
		"SELECT v, sum(v) OVER (ORDER BY v RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM g",
		"SELECT row_number() OVER () FROM g",
		"SELECT rank() OVER (ORDER BY v) FROM g",
		"SELECT dense_rank() OVER (ORDER BY v) FROM g",
		"SELECT ntile(2) OVER (ORDER BY v) FROM g",
		"SELECT first_value(v) OVER (ORDER BY v) FROM g",
		"SELECT last_value(v) OVER (ORDER BY v ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM g",
		"SELECT v, lag(v) OVER (ORDER BY v) FROM g",
		"SELECT v, lead(v) OVER (ORDER BY v) FROM g",
		"SELECT v, nth_value(v, 2) OVER (ORDER BY v) FROM g",
	)
}
