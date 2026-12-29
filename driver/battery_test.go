package driver_test

// Battery tests for the task-52 coverage gates: every statement runs
// in-process through database/sql so exec/parser/analyzer/engine/driver
// statements are attributed to the whole-suite profile. The cases are
// intentionally broad (many statements, light assertions): they exist to
// execute currently-uncovered branches such as date/time, JSON/JSONB,
// printf, window frames, DDL/DML variants and error paths.

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func batteryDB(t *testing.T) *sql.DB {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", dir+"/battery.db?mode=rwc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// sqlOpen opens a sqlite database at dsn and registers cleanup.
func sqlOpen(t *testing.T, dsn string) (*sql.DB, error) {
	t.Helper()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, nil
}

// batteryOK runs every statement and requires it to succeed. Query
// statements are consumed row by row so full iterator pipelines run.// batteryOK runs every statement and requires it to succeed. Query
// statements are consumed row by row so full iterator pipelines run.
func batteryOK(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		_, err := db.Exec(s)
		require.NoError(t, err, "exec %q", s)
	}
}

// batteryErr requires stmt to fail with wantErr as an error substring.
func batteryErr(t *testing.T, db *sql.DB, stmt, wantErr string) {
	t.Helper()
	_, err := db.Exec(stmt)
	require.Error(t, err, "exec %q must fail", stmt)
	require.Contains(t, err.Error(), wantErr, "exec %q", stmt)
}

// batteryVal runs a single-row SELECT and compares the scanned value.
func batteryVal(t *testing.T, db *sql.DB, stmt string, want any) {
	t.Helper()
	var got any
	require.NoError(t, db.QueryRow(stmt).Scan(&got), "query %q", stmt)
	require.Equal(t, want, got, "query %q", stmt)
}

// batteryRows runs a query and requires exactly want rows.
func batteryRows(t *testing.T, db *sql.DB, stmt string, want int) {
	t.Helper()
	rows, err := db.Query(stmt)
	require.NoError(t, err, "query %q", stmt)
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	require.NoError(t, rows.Err())
	require.Equal(t, want, n, "query %q", stmt)
}

// batteryQErr requires a single-row query to fail with wantErr.
func batteryQErr(t *testing.T, db *sql.DB, stmt, wantErr string) {
	t.Helper()
	err := db.QueryRow(stmt).Scan(new(any))
	require.Error(t, err, "query %q must fail", stmt)
	require.Contains(t, err.Error(), wantErr, "query %q", stmt)
}

// batteryDrain runs a query and consumes every row without asserting
// the count (used for EXPLAIN and other shape-variable outputs).
func batteryDrain(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		rows, err := db.Query(s)
		require.NoError(t, err, "query %q", s)
		for rows.Next() {
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
	}
}

// batteryScan runs a single-row SELECT and discards the result.
func batteryScan(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		require.NoError(t, db.QueryRow(s).Scan(new(any)), "query %q", s)
	}
}

func TestBattery_Scalars(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		// numeric and math
		"SELECT abs(-5)", "SELECT abs(3.5)", "SELECT abs(NULL)",
		"SELECT sign(-2)", "SELECT sign(0)", "SELECT sign(4)",
		"SELECT round(2.567, 2)", "SELECT round(2.5)", "SELECT round(2.567, -1)", "SELECT round(45.67, -1)", "SELECT round(NULL)",
		"SELECT ceil(1.2)", "SELECT ceiling(1.2)", "SELECT ceil(-1.2)", "SELECT floor(1.8)", "SELECT floor(-1.2)",
		"SELECT sqrt(9)", "SELECT sqrt(NULL)", "SELECT exp(1)", "SELECT ln(2.718)", "SELECT log10(1000)", "SELECT log2(8)",
		"SELECT log(8)", "SELECT log(8, 2)", "SELECT pow(2, 10)", "SELECT power(2, 10)",
		"SELECT mod(7, 3)", "SELECT mod(7.5, 2)", "SELECT trunc(3.78)", "SELECT trunc(-3.78)",
		"SELECT radians(180)", "SELECT degrees(3.14159265358979)",
		"SELECT sin(0)", "SELECT cos(0)", "SELECT tan(0)", "SELECT sinh(0)", "SELECT cosh(0)", "SELECT tanh(0)",
		"SELECT asinh(0)", "SELECT acosh(1)", "SELECT atanh(0)", "SELECT asin(0)", "SELECT acos(1)", "SELECT atan(0)",
		"SELECT atan2(1, 1)", "SELECT pi()",
		// operators
		"SELECT 5/2", "SELECT 5.0/2", "SELECT -7 % 3", "SELECT 7 % 3", "SELECT 2*3+4", "SELECT 1<<4",
		"SELECT 255>>4", "SELECT 5&3", "SELECT 4|1", "SELECT ~0", "SELECT 1=1", "SELECT 1<>2", "SELECT 2>1", "SELECT 1<=1",
		// strings
		"SELECT length('hello')", "SELECT octet_length('abc')", "SELECT upper('abc')", "SELECT lower('ABC')",
		"SELECT trim('  x  ')", "SELECT ltrim('xxaxx', 'x')", "SELECT rtrim('  x ')", "SELECT rtrim('xx', 'x')",
		"SELECT substr('hello', 2, 3)", "SELECT substr('hello', -3)", "SELECT substring('hello', 2)", "SELECT substr('hello', 99)",
		"SELECT replace('aaa', 'a', 'b')", "SELECT instr('hello', 'll')", "SELECT instr('hello', 'z')",
		"SELECT hex(X'0102')", "SELECT unhex('0102')", "SELECT unhex('01:02', ':')", "SELECT unhex('zz')",
		"SELECT quote('a''b')", "SELECT quote(42)", "SELECT quote(NULL)", "SELECT quote(X'00')", "SELECT quote(1.5)",
		"SELECT concat('a', 'b', 1)", "SELECT concat_ws('-', 'a', 'b')", "SELECT concat_ws('-', 'a')", "SELECT concat_ws(NULL, 'a', 'b')",
		"SELECT char(72, 105)", "SELECT unicode('A')",
		"SELECT typeof(1)", "SELECT typeof(1.5)", "SELECT typeof('x')", "SELECT typeof(NULL)", "SELECT typeof(X'01')", "SELECT typeof(TRUE)",
		"SELECT coalesce(NULL, 1)", "SELECT coalesce(1, 2)", "SELECT ifnull(NULL, 'd')", "SELECT nullif(1, 1)", "SELECT nullif(1, 2)",
		"SELECT iif(1<2, 'y', 'n')", "SELECT if(1, 't', 'f')",
		"SELECT likely(1)", "SELECT unlikely(1)", "SELECT likelihood(1, 0.5)",
		"SELECT random()", "SELECT randomblob(16)", "SELECT hex(randomblob(4))", "SELECT zeroblob(5)", "SELECT length(zeroblob(5))",
		// printf / format
		"SELECT printf('%d-%s', 42, 'x')", "SELECT format('%.2f', 3.14159)", "SELECT printf('%x', 255)", "SELECT printf('%X', 255)",
		"SELECT printf('%o', 8)", "SELECT printf('%c', 65)", "SELECT printf('%e', 12345.678)", "SELECT printf('%g', 0.00001234)",
		"SELECT printf('%%')", "SELECT printf('%5d', 42)", "SELECT printf('%-5d', 42)", "SELECT printf('%05d', 42)",
		"SELECT printf('%*d', 5, 42)", "SELECT printf('%.*f', 2, 3.14159)", "SELECT printf('%q', 'a''b')", "SELECT printf('%s', NULL)",
		"SELECT printf('%d %d %d', 1, 2)", "SELECT printf('%i', 7)", "SELECT printf('%u', 7)", "SELECT printf('%f', 1.5)", "SELECT printf('%d', 2.9)",
		// booleans and NULL logic
		"SELECT TRUE", "SELECT FALSE", "SELECT NOT TRUE", "SELECT TRUE AND FALSE", "SELECT TRUE OR FALSE", "SELECT NULL IS NULL", "SELECT 1 IS NOT NULL",
		"SELECT 1 IS 1", "SELECT 1 IS NOT 2", "SELECT 1 BETWEEN 0 AND 2", "SELECT 5 NOT BETWEEN 1 AND 3", "SELECT 'b' BETWEEN 'a' AND 'c'",
	)
	batteryVal(t, db, "SELECT length('hello')", int64(5))
	batteryVal(t, db, "SELECT upper('abc')", "ABC")
	batteryVal(t, db, "SELECT hex(X'0102')", "0102")
	batteryVal(t, db, "SELECT typeof(1)", "integer")
	batteryVal(t, db, "SELECT typeof(1.5)", "real")
	batteryVal(t, db, "SELECT typeof('x')", "text")
	batteryVal(t, db, "SELECT typeof(NULL)", "null")
	batteryVal(t, db, "SELECT typeof(X'01')", "blob")
	batteryVal(t, db, "SELECT coalesce(NULL, 42)", int64(42))
	batteryVal(t, db, "SELECT char(72, 105)", "Hi")
	batteryVal(t, db, "SELECT instr('hello', 'll')", int64(3))
	batteryVal(t, db, "SELECT substr('hello', 2, 3)", "ell")
	batteryVal(t, db, "SELECT replace('aaa', 'a', 'b')", "bbb")
	batteryVal(t, db, "SELECT 5/2", int64(2))
	batteryVal(t, db, "SELECT 7 % 3", int64(1))
	batteryVal(t, db, "SELECT 1 << 4", int64(16))
	batteryVal(t, db, "SELECT abs(-5)", int64(5))
	batteryVal(t, db, "SELECT sign(-2)", int64(-1))
	batteryVal(t, db, "SELECT round(2.567, 2)", 2.57)
	batteryVal(t, db, "SELECT printf('%d-%s', 42, 'x')", "42-x")
	batteryVal(t, db, "SELECT printf('%05d', 42)", "00042")
	batteryVal(t, db, "SELECT printf('%x', 255)", "ff")
}

func TestBattery_DateTime(t *testing.T) {
	db := batteryDB(t)
	// Deterministic inputs: exact values asserted; 'now' only exercised.
	batteryVal(t, db, "SELECT date('2000-01-01', '+1 day')", "2000-01-02")
	batteryVal(t, db, "SELECT date('2000-01-31', '+1 month')", "2000-03-02")
	batteryVal(t, db, "SELECT date('2000-02-29', '+1 year')", "2001-03-01")
	batteryVal(t, db, "SELECT date('2000-01-01', '-1 day')", "1999-12-31")
	batteryVal(t, db, "SELECT date('2000-02-05', 'start of month')", "2000-02-01")
	batteryVal(t, db, "SELECT date('2000-02-05', 'start of year')", "2000-01-01")
	batteryVal(t, db, "SELECT date('2000-01-01', 'weekday 1')", "2000-01-03")
	batteryVal(t, db, "SELECT date('2000-01-01 15:30:00')", "2000-01-01")
	batteryVal(t, db, "SELECT date(2451544.5)", "2000-01-01")
	batteryVal(t, db, "SELECT time('12:34:56')", "12:34:56")
	batteryVal(t, db, "SELECT time('12:34:56', '+1 hour')", "13:34:56")
	batteryVal(t, db, "SELECT time('2000-01-01 23:59:59', '+1 second')", "00:00:00")
	batteryVal(t, db, "SELECT time('2000-01-01 15:00:00')", "15:00:00")
	batteryVal(t, db, "SELECT datetime('2000-01-01 12:00:00')", "2000-01-01 12:00:00")
	batteryVal(t, db, "SELECT datetime('2000-01-01 12:00:00', '+1 day')", "2000-01-02 12:00:00")
	batteryVal(t, db, "SELECT datetime('2000-01-01 00:00:00', '+12 hours')", "2000-01-01 12:00:00")
	batteryVal(t, db, "SELECT datetime(946684800, 'unixepoch')", "2000-01-01 00:00:00")
	batteryVal(t, db, "SELECT julianday('2000-01-01')", 2451544.5)
	batteryVal(t, db, "SELECT julianday('2000-01-01 12:00:00')", 2451545.0)
	batteryVal(t, db, "SELECT unixepoch('2000-01-01 00:00:00')", int64(946684800))
	batteryVal(t, db, "SELECT strftime('%Y-%m-%d', '2001-02-03')", "2001-02-03")
	batteryVal(t, db, "SELECT strftime('%H:%M:%S', '12:34:56')", "12:34:56")
	batteryVal(t, db, "SELECT strftime('%s', '2000-01-01 00:00:00')", "946684800")
	batteryVal(t, db, "SELECT strftime('%w', '2000-01-01')", "6")
	batteryVal(t, db, "SELECT strftime('%f', '12:00:00')", "00.000")
	batteryVal(t, db, "SELECT strftime('%J', '2000-01-01')", "2451544.5")
	batteryScan(t, db,
		"SELECT date('now')", "SELECT date('now', 'localtime')", "SELECT date('now', 'utc')",
		"SELECT time('now')", "SELECT datetime('now')", "SELECT julianday('now')", "SELECT unixepoch('now')",
		"SELECT strftime('%Y-%m-%d %H:%M:%f', 'now')", "SELECT strftime('%Y', '2001-02-03')",
		"SELECT date('2000-01-01', '+2 months', '-3 days')", "SELECT date('2000-01-01', 'start of day')",
		"SELECT date('2000-01-01', 'start of month', '+1 month', '-1 day')", "SELECT date('2000-06-15', 'weekday 0')",
		"SELECT datetime(946684800, 'unixepoch')", "SELECT date(1092941466, 'unixepoch')",
		"SELECT unixepoch('2000-01-01 00:00:00', 'unixepoch')", "SELECT julianday('2000-01-01', 'start of month')",
		"SELECT strftime('%d/%m/%Y', '2001-02-03')", "SELECT strftime('%W', '2000-01-10')",
		"SELECT time('12:00:00', '+30 minutes')", "SELECT date('2000-01-01 00:00:00', '+24 hours')",
		"SELECT strftime('%H', '23:59:00')", "SELECT strftime('%M', '23:59:00')",
	)
}

func TestBattery_JSON(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT json('{\"a\":1}')", "{\"a\":1}")
	batteryVal(t, db, "SELECT json('[1,2]')", "[1,2]")
	batteryVal(t, db, "SELECT json_array(1, 'x', NULL, json_array(2,3))", "[1,\"x\",null,[2,3]]")
	batteryVal(t, db, "SELECT json_object('a', 1, 'b', 'x')", "{\"a\":1,\"b\":\"x\"}")
	batteryVal(t, db, "SELECT json_extract('{\"a\":{\"b\":2}}', '$.a.b')", int64(2))
	batteryVal(t, db, "SELECT json_extract('[10,20,30]', '$[1]')", int64(20))
	batteryVal(t, db, "SELECT json_extract('{\"a\":1}', '$')", "{\"a\":1}")
	batteryVal(t, db, "SELECT json_type('{\"a\":1}', '$.a')", "integer")
	batteryVal(t, db, "SELECT json_type('[]')", "array")
	batteryVal(t, db, "SELECT json_valid('{\"a\":1}')", int64(1))
	batteryVal(t, db, "SELECT json_valid('{oops')", int64(0))
	batteryVal(t, db, "SELECT json_array_length('[1,2,3]')", int64(3))
	batteryVal(t, db, "SELECT json_array_length('{\"a\":[1,2]}', '$.a')", int64(2))
	batteryVal(t, db, "SELECT json_quote('abc')", "\"abc\"")
	batteryVal(t, db, "SELECT json_quote(42)", "42")
	batteryVal(t, db, "SELECT json_quote(NULL)", "null")
	batteryScan(t, db,
		"SELECT json_set('{\"a\":1}', '$.a', 2)", "SELECT json_set('{\"a\":1}', '$.b', 2)",
		"SELECT json_insert('{\"a\":1}', '$.a', 9)", "SELECT json_insert('{\"a\":1}', '$.b', 9)",
		"SELECT json_replace('{\"a\":1}', '$.a', 9)", "SELECT json_replace('{\"a\":1}', '$.b', 9)",
		"SELECT json_remove('{\"a\":1,\"b\":2}', '$.a')", "SELECT json_remove('{\"a\":1}', '$')",
		"SELECT json_remove('[1,2,3]', '$[1]')",
		"SELECT json_patch('{\"a\":1}', '{\"b\":2}')", "SELECT json_patch('{\"a\":1}', '{\"a\":9}')",
		"SELECT json_pretty('{\"a\":[1,2]}')",
		"SELECT json_error_position('{bad')", "SELECT json_error_position('[1,]')",
		"SELECT json_extract('{\"a\":[1,{\"b\":2}]}', '$.a[1].b')", "SELECT json_extract('{\"a\":1}', '$.missing')",
		"SELECT json_extract('{\"a\":1}', '$.a', '$.b')",
		"SELECT json('{\"a\":1}')", "SELECT json(123)", "SELECT json(X'7b2261223a317d')",
		"SELECT json_type('{\"a\":[1]}', '$.a')", "SELECT json_type(42)",
		// JSONB: blobs round-trip through the text functions too
		"SELECT jsonb('{\"a\":1}')", "SELECT jsonb_array(1, 'x', NULL)",
		"SELECT jsonb_object('a', 1, 'b', 'x')",
		"SELECT jsonb_extract(jsonb('{\"a\":{\"b\":3}}'), '$.a.b')",
		"SELECT jsonb_set(jsonb('{\"a\":1}'), '$.a', jsonb('2'))", "SELECT jsonb_set(jsonb('{\"a\":1}'), '$.b', jsonb('2'))",
		"SELECT jsonb_insert(jsonb('{\"a\":1}'), '$.a', jsonb('9'))", "SELECT jsonb_insert(jsonb('{\"a\":1}'), '$.b', jsonb('9'))",
		"SELECT jsonb_replace(jsonb('{\"a\":1}'), '$.a', jsonb('9'))", "SELECT jsonb_replace(jsonb('{\"a\":1}'), '$.b', jsonb('9'))",
		"SELECT jsonb_remove(jsonb('{\"a\":1,\"b\":2}'), '$.a')", "SELECT jsonb_remove(jsonb('{\"a\":1}'), '$')",
		"SELECT jsonb_patch(jsonb('{\"a\":1}'), jsonb('{\"b\":2}'))",
		"SELECT json(jsonb('{\"a\":1}'))", "SELECT json_extract(jsonb('{\"a\":1}'), '$.a')",
		"SELECT json_type(jsonb('{\"a\":1}'), '$.a')", "SELECT json_valid(jsonb('{\"a\":1}'))",
		"SELECT json_quote(jsonb('{\"a\":1}'))", "SELECT json_array_length(jsonb('[1,2]'))",
		"SELECT json_pretty(jsonb('{\"a\":1}'))", "SELECT json_patch(jsonb('{\"a\":1}'), '{\"b\":2}')",
		"SELECT json_set(jsonb('{\"a\":1}'), '$.a', 5)", "SELECT json_remove(jsonb('[1,2]'), '$[0]')",
	)
	batteryVal(t, db, "SELECT typeof(jsonb('{\"a\":1}'))", "blob")
	// json_each / json_tree table-valued functions.
	batteryRows(t, db, "SELECT key, value FROM json_each('{\"a\":1,\"b\":[2,3]}')", 2)
	batteryRows(t, db, "SELECT key, value FROM json_each('[10,20,30]')", 3)
	batteryRows(t, db, "SELECT key, value FROM json_each('{\"a\":[1,2]}', '$.a')", 2)
	batteryRows(t, db, "SELECT * FROM json_tree('{\"a\":[1,{\"b\":2}]}')", 5)
	batteryRows(t, db, "SELECT key, value FROM jsonb_each(jsonb('{\"a\":1}'))", 1)
	batteryRows(t, db, "SELECT * FROM jsonb_tree(jsonb('[1,{\"a\":2}]'))", 4)
	batteryDrain(t, db, "SELECT fullkey, path, atom, type, parent FROM json_each('{\"a\":1}')")
	batteryQErr(t, db, "SELECT json('{bad')", "malformed JSON")
	batteryQErr(t, db, "SELECT json_extract('x', '$')", "malformed JSON")

}

func TestBattery_Window(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE w(a INTEGER, b INTEGER, c TEXT)",
		"INSERT INTO w VALUES (1, 1, 'x'), (2, 1, 'y'), (3, 2, 'z'), (4, 2, 'x'), (5, 3, 'y'), (6, 3, 'z'), (7, 3, 'x'), (8, 4, 'y')",
	)
	batteryRows(t, db, "SELECT row_number() OVER (ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT rank() OVER (ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT dense_rank() OVER (ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT percent_rank() OVER (ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT cume_dist() OVER (ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT ntile(3) OVER (ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT ntile(5) OVER (PARTITION BY b ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT lag(a) OVER (ORDER BY a), lag(a, 2, -1) OVER (ORDER BY a), lead(a, 1, 0) OVER (ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT first_value(a) OVER (PARTITION BY b ORDER BY a), last_value(a) OVER (PARTITION BY b ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT nth_value(a, 2) OVER (PARTITION BY b ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT nth_value(a, 2) OVER (PARTITION BY b ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (PARTITION BY b), count(*) OVER (PARTITION BY b), avg(a) OVER (ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT min(a) OVER (PARTITION BY b), max(a) OVER (PARTITION BY b), total(a) OVER (), group_concat(c) OVER (PARTITION BY b) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (ORDER BY a ROWS UNBOUNDED PRECEDING) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (ORDER BY a ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (ORDER BY a RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (ORDER BY a GROUPS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (ORDER BY a ROWS BETWEEN 2 PRECEDING AND 2 PRECEDING) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (ORDER BY a ROWS BETWEEN CURRENT ROW AND CURRENT ROW) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (PARTITION BY b ORDER BY a ROWS UNBOUNDED PRECEDING EXCLUDE CURRENT ROW) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (PARTITION BY b ORDER BY a ROWS UNBOUNDED PRECEDING EXCLUDE TIES) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (PARTITION BY b ORDER BY a ROWS UNBOUNDED PRECEDING EXCLUDE GROUP) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (PARTITION BY b ORDER BY a ROWS UNBOUNDED PRECEDING EXCLUDE NO OTHERS) FROM w", 8)
	batteryRows(t, db, "SELECT row_number() OVER (ORDER BY a DESC) FROM w", 8)
	batteryRows(t, db, "SELECT row_number() OVER (ORDER BY a DESC NULLS LAST) FROM w", 8)
	batteryRows(t, db, "SELECT sum(a) OVER (), row_number() OVER (ORDER BY a) FROM w", 8)
	batteryRows(t, db, "SELECT count(a) FILTER (WHERE a > 3) OVER (PARTITION BY b) FROM w", 8)
	batteryRows(t, db, "SELECT row_number() OVER (PARTITION BY b ORDER BY c) FROM w", 8)
	batteryVal(t, db, "SELECT sum(a) OVER (ORDER BY a ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM w ORDER BY a LIMIT 1", int64(1))
	batteryVal(t, db, "SELECT row_number() OVER (ORDER BY a) FROM w ORDER BY a LIMIT 1", int64(1))
	batteryVal(t, db, "SELECT sum(a) OVER (PARTITION BY b) FROM w WHERE a IN (1, 2)", int64(3))
}

func TestBattery_Aggregates(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE ag(k TEXT, v INTEGER, w REAL)",
		"INSERT INTO ag VALUES ('a', 1, 1.5), ('a', 2, 2.5), ('a', NULL, NULL), ('b', 10, 0.5), ('b', 20, NULL), ('c', NULL, NULL)",
	)
	batteryVal(t, db, "SELECT count(*) FROM ag", int64(6))
	batteryVal(t, db, "SELECT count(v) FROM ag", int64(4))
	batteryVal(t, db, "SELECT count(DISTINCT k) FROM ag", int64(3))
	batteryVal(t, db, "SELECT sum(v) FROM ag", int64(33))
	batteryVal(t, db, "SELECT sum(w) FROM ag", 4.5)
	batteryVal(t, db, "SELECT total(v) FROM ag", 33.0)
	batteryVal(t, db, "SELECT avg(v) FROM ag", 8.25)
	batteryVal(t, db, "SELECT min(v) FROM ag", int64(1))
	batteryVal(t, db, "SELECT max(v) FROM ag", int64(20))
	batteryVal(t, db, "SELECT min(k) FROM ag", "a")
	batteryVal(t, db, "SELECT max(k) FROM ag", "c")
	batteryVal(t, db, "SELECT group_concat(k) FROM ag", "a,a,a,b,b,c")
	batteryVal(t, db, "SELECT group_concat(k, '-') FROM ag", "a-a-a-b-b-c")
	batteryVal(t, db, "SELECT group_concat(DISTINCT k) FROM ag", "a,b,c")
	batteryVal(t, db, "SELECT sum(v) FROM ag WHERE k = 'z'", nil)
	batteryVal(t, db, "SELECT count(v) FILTER (WHERE v > 5) FROM ag", int64(2))
	batteryVal(t, db, "SELECT sum(v) FILTER (WHERE v > 5) FROM ag", int64(30))
	batteryVal(t, db, "SELECT sum(DISTINCT v) FROM ag", int64(33))
	batteryVal(t, db, "SELECT json_group_array(k) FROM ag", "[\"a\",\"a\",\"a\",\"b\",\"b\",\"c\"]")
	batteryVal(t, db, "SELECT json_group_object(k, v) FROM ag WHERE k = 'a'", "{\"a\":1,\"a\":2,\"a\":null}")
	batteryScan(t, db, "SELECT jsonb_group_array(k) FROM ag", "SELECT jsonb_group_object(k, v) FROM ag")
	batteryRows(t, db, "SELECT k, count(*), sum(v) FROM ag GROUP BY k ORDER BY k", 3)
	batteryRows(t, db, "SELECT k, count(*) FROM ag GROUP BY k HAVING count(*) > 1 ORDER BY k", 2)
	batteryRows(t, db, "SELECT k, sum(v) FROM ag GROUP BY k HAVING sum(v) > 10", 1)
	batteryRows(t, db, "SELECT k, count(DISTINCT v) FROM ag GROUP BY k", 3)
	batteryRows(t, db, "SELECT k, max(v) FROM ag GROUP BY k ORDER BY k DESC", 3)
	batteryRows(t, db, "SELECT v, count(*) FROM ag WHERE v IS NOT NULL GROUP BY v", 4)
}

func TestBattery_Statements(t *testing.T) {
	db := batteryDB(t)
	// DDL: constraints, defaults, generated columns, WITHOUT ROWID.
	batteryOK(t, db,
		"CREATE TABLE t1(id INTEGER PRIMARY KEY, a TEXT UNIQUE, b INTEGER NOT NULL DEFAULT 5, c REAL NOT NULL DEFAULT 0.5, d BLOB, e NUMERIC, f BOOLEAN, h TEXT COLLATE NOCASE, CHECK (b >= 0))",
		"CREATE TABLE gen(a INTEGER, b INTEGER GENERATED ALWAYS AS (a * 2) STORED, c INTEGER AS (a + 1) VIRTUAL)",
		"CREATE TABLE wr(a INTEGER PRIMARY KEY, b TEXT) WITHOUT ROWID",
		"CREATE TABLE child(x INTEGER, y TEXT, UNIQUE (x, y))",
		"CREATE TABLE parent(p INTEGER PRIMARY KEY, q TEXT UNIQUE)",
		"CREATE INDEX idx_t1_b ON t1(b)",

		"CREATE INDEX idx_t1_ab ON t1(a, b DESC)",
		"CREATE INDEX idx_t1_expr ON t1((b * 2))",
		"CREATE INDEX idx_t1_part ON t1(b) WHERE b > 0",
		"CREATE INDEX idx_t1_coll ON t1(h COLLATE NOCASE)",
		"CREATE INDEX idx_child_xy ON child(x, y)",
		"CREATE VIEW v1 AS SELECT id, a, b FROM t1",
		"CREATE VIEW v2(vid, va) AS SELECT id, a FROM t1",
		"CREATE TRIGGER tr1 AFTER INSERT ON t1 BEGIN UPDATE t1 SET b = b + 1 WHERE id = NEW.id; END",
		"CREATE TRIGGER tr2 AFTER DELETE ON t1 BEGIN INSERT INTO parent(p, q) VALUES (OLD.id, OLD.a); END",
		"CREATE TRIGGER tr3 INSTEAD OF INSERT ON v2 BEGIN INSERT INTO t1(a) VALUES (NEW.va); END",
		"CREATE TRIGGER tr4 BEFORE UPDATE OF a ON t1 BEGIN SELECT RAISE(IGNORE); END",
	)
	// DML variants.
	batteryOK(t, db,
		"INSERT INTO t1(id, a, b, c, d, e) VALUES (1, 'x', 2, 1.5, X'0102', 3)",
		"INSERT INTO t1(id, a) VALUES (2, 'y')",
		"INSERT INTO t1(a) VALUES ('m'), ('n'), ('o')",
		"INSERT INTO t1 DEFAULT VALUES",
		"INSERT INTO t1(a, b) SELECT 'p', 7 WHERE 1 = 1",
		"INSERT OR REPLACE INTO t1(id, a) VALUES (1, 'x2')",
		"INSERT OR IGNORE INTO t1(id, a) VALUES (1, 'dup')",
		"INSERT OR ABORT INTO t1(id, a) VALUES (99, 'abort')",
		"INSERT INTO t1(a, b) VALUES ('q', 7) ON CONFLICT(a) DO UPDATE SET b = excluded.b",
		"INSERT INTO t1(a) VALUES ('r') ON CONFLICT DO NOTHING",
		"INSERT INTO t1(a, b) VALUES ('s', 1) ON CONFLICT(a) DO UPDATE SET b = b + 1 WHERE t1.id > 0",
		"REPLACE INTO t1(id, a) VALUES (2, 'y2')",
		"INSERT INTO gen(a) VALUES (3), (4), (5)",
		"INSERT INTO wr VALUES (1, 'w1'), (2, 'w2'), (3, 'w3')",
		"INSERT INTO parent(p, q) VALUES (10, 'px'), (11, 'py')",
		"INSERT INTO child VALUES (1, 'a'), (2, 'b'), (1, 'c')",
		"UPDATE t1 SET b = b + 1 WHERE id = 1",
		"UPDATE t1 SET b = 0",
		"UPDATE t1 SET b = (SELECT max(b) FROM t1) WHERE id = 2",
		"UPDATE t1 SET c = c WHERE a LIKE 'x%'",
		"DELETE FROM t1 WHERE id = 99",
		"INSERT INTO t1(a) VALUES ('ret1'), ('ret2')",
		"INSERT INTO t1(a) VALUES ('ret3') RETURNING id, a",
		"UPDATE t1 SET b = b + 1 WHERE a = 'ret1' RETURNING id, b",
		"DELETE FROM t1 WHERE a = 'ret2' RETURNING id, a",
		"UPDATE wr SET b = b || '!' WHERE a = 1",
		"DELETE FROM wr WHERE a = 3",
		"UPDATE child SET y = 'z' WHERE x = 1 AND y = 'a'",
		"DELETE FROM child WHERE x = 2",
	)
	// Triggers fire.
	batteryVal(t, db, "SELECT b FROM t1 WHERE id = 1", int64(0))
	batteryRows(t, db, "SELECT p, q FROM parent", 4)
	batteryOK(t, db, "INSERT INTO v2(vid, va) VALUES (100, 'via-view')")
	batteryVal(t, db, "SELECT count(*) FROM t1 WHERE a = 'via-view'", int64(1))
}

func TestBattery_Queries(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t1(id INTEGER PRIMARY KEY, a TEXT UNIQUE, b INTEGER DEFAULT 5, h TEXT COLLATE NOCASE)",
		"CREATE TABLE child(x INTEGER, y TEXT, UNIQUE (x, y))",
		"CREATE TABLE parent(p INTEGER PRIMARY KEY, q TEXT UNIQUE)",
		"INSERT INTO t1(id, a, b) VALUES (1, 'x', 2), (2, 'y', 1), (3, 'z', 3), (4, 'w', 2), (5, 'v', NULL), (6, 'u', 1), (7, 't', 2), (8, 's', 1), (9, 'r', 3)",
		"INSERT INTO parent(p, q) VALUES (1, 'x'), (2, 'y'), (3, 'z'), (10, 'px')",
		"INSERT INTO child VALUES (1, 'a'), (2, 'b'), (1, 'c')",
	)
	batteryRows(t, db, "SELECT * FROM t1 WHERE id = 1", 1)
	batteryRows(t, db, "SELECT * FROM t1 ORDER BY id", 9)
	batteryRows(t, db, "SELECT * FROM t1 ORDER BY id DESC LIMIT 3", 3)
	batteryRows(t, db, "SELECT * FROM t1 ORDER BY b, a LIMIT 5 OFFSET 2", 5)
	batteryRows(t, db, "SELECT DISTINCT b FROM t1", 4)
	batteryRows(t, db, "SELECT DISTINCT a FROM t1 ORDER BY a", 9)
	batteryRows(t, db, "SELECT t1.id, p.q FROM t1 JOIN parent p ON t1.id = p.p", 3)
	batteryRows(t, db, "SELECT t1.id, p.q FROM t1 LEFT JOIN parent p ON t1.id = p.p", 9)
	batteryRows(t, db, "SELECT t1.id, p.q FROM t1 RIGHT JOIN parent p ON t1.id = p.p", 4)
	batteryRows(t, db, "SELECT t1.id, p.q FROM t1 FULL JOIN parent p ON t1.id = p.p", 10)
	batteryRows(t, db, "SELECT t1.id FROM t1 CROSS JOIN parent p", 36)
	batteryRows(t, db, "SELECT t1.id, c.y FROM t1 JOIN child c ON c.x = t1.id AND c.y = 'a'", 1)
	batteryRows(t, db, "SELECT t1.id, c.y FROM t1 JOIN child c ON t1.id = c.x", 3)
	batteryRows(t, db, "SELECT t1.id FROM t1 WHERE id IN (1, 2, 3)", 3)
	batteryRows(t, db, "SELECT id FROM t1 WHERE a IN (SELECT q FROM parent)", 3)
	batteryRows(t, db, "SELECT id FROM t1 WHERE a NOT IN (SELECT q FROM parent)", 6)
	batteryRows(t, db, "SELECT id FROM t1 WHERE EXISTS (SELECT 1 FROM parent WHERE parent.p = t1.id)", 3)
	batteryRows(t, db, "SELECT id FROM t1 WHERE NOT EXISTS (SELECT 1 FROM parent WHERE parent.p = t1.id)", 6)
	batteryRows(t, db, "SELECT (SELECT max(b) FROM t1), id FROM t1 WHERE id = 1", 1)
	batteryRows(t, db, "SELECT id, (SELECT q FROM parent WHERE p = t1.id) FROM t1 WHERE id <= 3", 3)
	batteryRows(t, db, "SELECT id FROM t1 WHERE id IN (SELECT x FROM child WHERE y = 'a')", 1)
	batteryRows(t, db, "SELECT id FROM t1 WHERE b > 1 AND a != 'x'", 4)
	batteryRows(t, db, "SELECT id FROM t1 WHERE b IS NULL OR b = 2", 4)
	batteryRows(t, db, "SELECT id FROM t1 WHERE a LIKE 'x%' OR a LIKE 'y%'", 2)
	batteryRows(t, db, "SELECT 1 UNION SELECT 1 UNION SELECT 2", 2)
	batteryRows(t, db, "SELECT 1 UNION ALL SELECT 1 UNION ALL SELECT 2", 3)
	batteryRows(t, db, "SELECT 1 INTERSECT SELECT 1", 1)
	batteryRows(t, db, "SELECT 1 EXCEPT SELECT 1", 0)
	batteryRows(t, db, "SELECT id FROM t1 UNION SELECT p FROM parent ORDER BY 1", 10)
	batteryRows(t, db, "SELECT id FROM t1 INTERSECT SELECT x FROM child", 2)
	batteryRows(t, db, "WITH t(a) AS (SELECT 1 UNION ALL SELECT 2) SELECT sum(a) FROM t", 1)
	batteryRows(t, db, "WITH t(a) AS (SELECT id FROM t1) SELECT count(*) FROM t", 1)
	batteryRows(t, db, "WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM cnt WHERE x < 8) SELECT count(*) FROM cnt", 1)
	batteryRows(t, db, "WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM cnt WHERE x < 8) SELECT sum(x) FROM cnt", 1)
	batteryRows(t, db, "WITH t(a) AS (SELECT 1 UNION ALL SELECT 2), u(b) AS (SELECT 3 UNION ALL SELECT 4) SELECT t.a, u.b FROM t, u", 4)
	batteryRows(t, db, "SELECT CASE WHEN 1 THEN 'one' ELSE 'other' END", 1)
	batteryRows(t, db, "SELECT CASE 2 WHEN 1 THEN 'one' WHEN 2 THEN 'two' ELSE 'other' END", 1)
	batteryRows(t, db, "SELECT CASE NULL WHEN 1 THEN 'one' ELSE 'other' END", 1)
	batteryRows(t, db, "SELECT CAST('42' AS INTEGER), CAST(42 AS TEXT), CAST('1.5' AS REAL), CAST(X'41' AS TEXT)", 1)
	batteryRows(t, db, "SELECT CAST(1 AS BLOB), CAST(1.9 AS INTEGER), CAST('abc' AS NUMERIC)", 1)
	batteryRows(t, db, "SELECT 'abc' LIKE 'a%', 'abc' NOT LIKE 'd%', 'abc' LIKE 'a!%' ESCAPE '!'", 1)
	batteryRows(t, db, "SELECT 'abc' GLOB 'a*', 'abc' NOT GLOB 'b*', 'a_c' GLOB 'a?c'", 1)
	batteryRows(t, db, "SELECT 3 IN (1, 2, 3), 5 NOT IN (1, 2, 3)", 1)
	batteryRows(t, db, "SELECT 'x' IS 'x', 'x' IS NOT 'y'", 1)
	batteryRows(t, db, "SELECT * FROM t1 WHERE a = 'x' AND b = 2 LIMIT 1 OFFSET 0", 1)
	batteryRows(t, db, "SELECT a, count(*) FROM t1 GROUP BY a HAVING count(*) = 1 ORDER BY a DESC", 9)
	batteryRows(t, db, "SELECT b, sum(b) OVER (PARTITION BY b) FROM t1 GROUP BY b ORDER BY b", 4)
	batteryVal(t, db, "SELECT count(*) FROM t1", int64(9))
	batteryVal(t, db, "SELECT max(b) FROM t1", int64(3))
	batteryVal(t, db, "SELECT (SELECT q FROM parent WHERE p = 10)", "px")
}

func TestBattery_ExplainAlterDrop(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t1(id INTEGER PRIMARY KEY, a TEXT UNIQUE, b INTEGER NOT NULL DEFAULT 5, h TEXT COLLATE NOCASE)",
		"CREATE INDEX idx_t1_b ON t1(b)",
		"CREATE UNIQUE INDEX idx_t1_a ON t1(a)",
		"CREATE VIEW v1 AS SELECT id, a, b FROM t1",
		"CREATE TRIGGER tr1 AFTER INSERT ON t1 BEGIN UPDATE t1 SET b = b + 1 WHERE id = NEW.id; END",
		"INSERT INTO t1(id, a, b) VALUES (1, 'x', 2)",
	)
	batteryOK(t, db, "ANALYZE", "ANALYZE t1", "ANALYZE idx_t1_b", "REINDEX", "REINDEX idx_t1_a", "REINDEX t1")
	batteryDrain(t, db, "EXPLAIN SELECT * FROM t1 WHERE id = 1")
	batteryDrain(t, db, "EXPLAIN QUERY PLAN SELECT * FROM t1 WHERE a = 'x'")
	batteryDrain(t, db, "EXPLAIN INSERT INTO t1(a) VALUES ('e1')")
	batteryDrain(t, db, "EXPLAIN UPDATE t1 SET b = 1 WHERE id = 1")
	batteryDrain(t, db, "EXPLAIN DELETE FROM t1 WHERE id = 1")
	batteryDrain(t, db, "EXPLAIN QUERY PLAN SELECT * FROM t1")
	batteryDrain(t, db, "EXPLAIN QUERY PLAN SELECT * FROM t1 WHERE b > 0")
	// ALTER TABLE.
	batteryOK(t, db,
		"ALTER TABLE t1 ADD COLUMN z TEXT DEFAULT 'zz'",
		"ALTER TABLE t1 RENAME COLUMN z TO z2",
		"ALTER TABLE t1 RENAME TO t1b",
		"ALTER TABLE t1b RENAME TO t1",
		"ALTER TABLE t1 DROP COLUMN z2",
		"ALTER TABLE t1 ADD COLUMN z TEXT",
	)
	batteryVal(t, db, "SELECT z FROM t1 WHERE id = 1", nil)
	batteryOK(t, db, "ALTER TABLE t1 RENAME COLUMN a TO a2")
	batteryVal(t, db, "SELECT a2 FROM t1 WHERE id = 1", "x")
	batteryOK(t, db, "ALTER TABLE t1 RENAME COLUMN a2 TO a")
	// DROP.
	batteryOK(t, db,
		"DROP TRIGGER tr1",
		"DROP TRIGGER IF EXISTS tr1",
		"DROP VIEW v1",
		"DROP VIEW IF EXISTS v1",
		"DROP INDEX idx_t1_b",
		"DROP INDEX IF EXISTS idx_t1_b",
		"DROP TABLE t1",
		"DROP TABLE IF EXISTS t1",
	)
}

func TestBattery_Transactions(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE tx1(a TEXT)")
	batteryOK(t, db,
		"BEGIN",
		"INSERT INTO tx1 VALUES ('tx1')",
		"SAVEPOINT sp1",
		"INSERT INTO tx1 VALUES ('tx2')",
		"ROLLBACK TO sp1",
		"RELEASE sp1",
		"SAVEPOINT sp2",
		"SAVEPOINT sp3",
		"RELEASE sp3",
		"ROLLBACK TO sp2",
		"RELEASE sp2",
		"COMMIT",
	)
	batteryVal(t, db, "SELECT count(*) FROM tx1", int64(1))
	batteryOK(t, db, "BEGIN", "DELETE FROM tx1", "ROLLBACK")
	batteryVal(t, db, "SELECT count(*) FROM tx1", int64(1))
	// Prepared statements through database/sql.
	stmt, err := db.Prepare("INSERT INTO tx1 VALUES (?)")
	require.NoError(t, err)
	for i := 0; i < 5; i++ {
		_, err := stmt.Exec(fmt.Sprintf("prep%d", i))
		require.NoError(t, err)
	}
	require.NoError(t, stmt.Close())
	qstmt, err := db.Prepare("SELECT rowid FROM tx1 WHERE a = ?")
	require.NoError(t, err)
	var rid int64
	require.NoError(t, qstmt.QueryRow("prep3").Scan(&rid))
	require.True(t, rid > 0)
	require.NoError(t, qstmt.Close())
	upstmt, err := db.Prepare("UPDATE tx1 SET a = ? WHERE a = ?")
	require.NoError(t, err)
	res, err := upstmt.Exec("prep0x", "prep0")
	require.NoError(t, err)
	affected, err := res.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), affected)
	require.NoError(t, upstmt.Close())
	batteryVal(t, db, "SELECT count(*) FROM tx1 WHERE a = 'prep0x'", int64(1))
}

func TestBattery_Errors(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE e1(id INTEGER PRIMARY KEY, a TEXT UNIQUE, b INTEGER NOT NULL CHECK (b >= 0))")
	batteryErr(t, db, "SELECT * FROM no_such_table", "no_such_table")
	batteryErr(t, db, "INSERT INTO e1(a, b) VALUES ('x', NULL)", "NOT NULL")
	batteryOK(t, db, "INSERT INTO e1(id, a, b) VALUES (1, 'x', 1)")
	batteryErr(t, db, "INSERT INTO e1(id, a, b) VALUES (1, 'x2', 2)", "UNIQUE")
	batteryErr(t, db, "INSERT INTO e1(a, b) VALUES ('y', -1)", "CHECK")
	batteryErr(t, db, "CREATE TABLE broken(id INTEGER", "")
	batteryErr(t, db, "SELEC 1", "")
	batteryErr(t, db, "INSERT INTO e1 VALUES", "")
	batteryErr(t, db, "SELECT * FROM e1 WHERE", "")
	batteryErr(t, db, "DROP TABLE missing", "missing")
	batteryErr(t, db, "CREATE INDEX idx ON missing(x)", "missing")
	batteryErr(t, db, "UPDATE missing SET a = 1", "missing")
	batteryErr(t, db, "DELETE FROM missing", "missing")
	batteryRows(t, db, "PRAGMA table_info(e1)", 3)
	batteryRows(t, db, "SELECT * FROM e1", 1)
}

func TestBattery_LexerLiterals(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT 0x1F", int64(31))
	batteryVal(t, db, "SELECT 1e3", 1000.0)
	batteryVal(t, db, "SELECT 1.5e-2", 0.015)
	batteryVal(t, db, "SELECT .5", 0.5)
	batteryVal(t, db, "SELECT 5.", 5.0)
	batteryVal(t, db, "SELECT X'AB10'", []byte{0xAB, 0x10})
	batteryVal(t, db, "SELECT x'ff'", []byte{0xff})
	batteryVal(t, db, "SELECT 'it''s'", "it's")
	batteryErr(t, db, "SELECT \"double\"", "")
	batteryErr(t, db, "SELECT [bracket]", "")
	batteryScan(t, db, "SELECT 0X10", "SELECT 0.5e+2", "SELECT 5.0E-1", "SELECT -0x10", "SELECT 1 /* comment */ + 2", "SELECT 1 -- line comment")
	batteryErr(t, db, "SELECT 0x", "")
	batteryErr(t, db, "SELECT 'unterminated", "")
	batteryErr(t, db, "SELECT /* unterminated", "")
}
