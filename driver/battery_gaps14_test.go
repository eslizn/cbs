package driver_test

// Gap-closing battery tests (task 52) part 14: JSON/JSONB function
// families (JSON5 parsing forms, path shapes, mutation modes, aggregates,
// blob variants), datetime/strftime modifier tails, printf UTF-8 and
// round-trip paths, window frame forms, aggregate variants and CTE
// materialisation injection.

import (
	"testing"
)

func TestBattery14_JsonParseForms(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT json('{a:1}')",
		"SELECT json('{a:\"x\"}')",
		"SELECT json('{a:\"\\u0041\"}')",
		"SELECT json('{a:0x10}')",
		"SELECT json('+1')",
		"SELECT json('-0')",
		"SELECT json('1.')",
		"SELECT json('1e5')",
		"SELECT json('1E+5')",
		"SELECT json('-1.5e-3')",
		"SELECT json('123456789012345678901234567890')",
		"SELECT json('[1,2,3]')",
		"SELECT json('[[],{},[1,[2]]]')",
		"SELECT json('{\"a\":{\"b\":[true,false,null]}}')",
		"SELECT json('\"\\b\\f\\n\\r\\t\\\\\\/\"')",
		"SELECT json('\"\\ud83d\\ude00\"')",
		"SELECT json('\"\\u0000\"')",
		"SELECT json('true')",
		"SELECT json('false')",
		"SELECT json('null')",
		"SELECT json('{a:1,b:2,}')",
		"SELECT json('// comment\n1')",
		"SELECT json('/* c */ 1')",
		"SELECT json('NaN')",
		"SELECT json('-Infinity')",
	)
	batteryQErr(t, db, "SELECT json('01')", "malformed JSON")
	batteryQErr(t, db, "SELECT json('{\"a\":01}')", "malformed JSON")
	batteryQErr(t, db, "SELECT json('\"abc')", "malformed JSON")
	batteryQErr(t, db, "SELECT json('{')", "malformed JSON")
	batteryQErr(t, db, "SELECT json('tru')", "malformed JSON")
	batteryQErr(t, db, "SELECT json('[1 2]')", "malformed JSON")
}

func TestBattery14_JsonPathForms(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT json_extract('{\"a\":{\"b\":[1,2,3]}}', '$')",
		"SELECT json_extract('{\"a\":{\"b\":[1,2,3]}}', '$.a.b[0]')",
		"SELECT json_extract('{\"a\":{\"b\":[1,2,3]}}', '$.a.b[1]')",
		"SELECT json_extract('{\"a\":{\"b\":[1,2,3]}}', '$.a.b[#-1]')",
		"SELECT json_extract('{\"a\":{\"b\":[1,2,3]}}', '$.a.b[#]')",
		"SELECT json_extract('{\"a b\":1}', '$.a b')",
		"SELECT json_extract('{\"a.b\":1}', '$.\"a.b\"')",
		"SELECT json_extract('{\"a\\\"b\":1}', '$.\"a\\\"b\"')",
		"SELECT json_extract('{\"a\":1,\"b\":2}', '$.a', '$.b')",
		"SELECT json_extract('{\"a\":1,\"b\":2}', '$.x', '$.a')",
		"SELECT json_extract('[1,2,3]', '$[0]')",
		"SELECT json_extract('[1,2,3]', '$[2]')",
		"SELECT json_extract('[1,2,3]', '$[3]')",
		"SELECT json_extract('[1,2,3]', '$[#-2]')",
		"SELECT json_extract('{\"a\":[{\"b\":2}]}', '$.a[0].b')",
	)
	batteryQErr(t, db, "SELECT json_extract('{}', '$.a[')", "bad JSON path")
	batteryQErr(t, db, "SELECT json_extract('{}', '$.' )", "bad JSON path")
}

func TestBattery14_JsonMutation(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT json_set('{}', '$.a', 1)",
		"SELECT json_set('{\"a\":1}', '$.a.b', 2)",
		"SELECT json_set('{\"a\":1}', '$', 5)",
		"SELECT json_set('[1,2]', '$[0]', 9)",
		"SELECT json_set('[1,2]', '$[2]', 3)",
		"SELECT json_set('{\"a\":[1,2]}', '$.a[0]', 9)",
		"SELECT json_insert('{}', '$.a', 1)",
		"SELECT json_insert('{\"a\":1}', '$.a', 2)",
		"SELECT json_insert('[1,2]', '$[0]', 9)",
		"SELECT json_replace('{\"a\":1}', '$.a', 2)",
		"SELECT json_replace('{\"a\":1}', '$.b', 2)",
		"SELECT json_replace('{}', '$', 5)",
		"SELECT json_remove('{\"a\":1,\"b\":2}', '$.a')",
		"SELECT json_remove('{\"a\":1,\"b\":2}', '$')",
		"SELECT json_remove('[1,2,3]', '$[0]')",
		"SELECT json_remove('[1,2,3]', '$[1]')",
		"SELECT json_patch('{\"a\":1}', '{\"b\":2}')",
		"SELECT json_patch('{\"a\":1}', '{\"a\":null}')",
		"SELECT json_patch('{\"a\":{\"b\":1}}', '{\"a\":{\"c\":2}}')",
		"SELECT json_patch('[1,2]', '[3]')",
	)
	batteryQErr(t, db, "SELECT json_object('a')", "even number of arguments")
	batteryQErr(t, db, "SELECT json_object(1, 2)", "labels must be TEXT")
}

func TestBattery14_JsonScalars(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT json_type('1')",
		"SELECT json_type('1.5')",
		"SELECT json_type('\"x\"')",
		"SELECT json_type('true')",
		"SELECT json_type('null')",
		"SELECT json_type('[1]')",
		"SELECT json_type('{\"a\":1}')",
		"SELECT json_type('{\"a\":[1]}', '$.a[0]')",
		"SELECT json_array_length('[1,2,3]')",
		"SELECT json_array_length('[]')",
		"SELECT json_array_length('{\"a\":[1,2]}', '$.a')",
		"SELECT json_valid('1')",
		"SELECT json_valid('{')",
		"SELECT json_valid('1', 1)",
		"SELECT json_valid('1', 15)",
		"SELECT json_quote('a\"b')",
		"SELECT json_quote(1)",
		"SELECT json_quote(1.5)",
		"SELECT json_quote('x')",
		"SELECT json_pretty('{\"a\":1}')",
		"SELECT json_pretty('[1,{\"a\":2}]', '  ')",
		"SELECT json_pretty('[1,{\"a\":2}]', '\\t')",
		"SELECT json_error_position('{\"a\":1}')",
		"SELECT json_error_position('tru')",
		"SELECT json_error_position('')",
	)
	batteryQErr(t, db, "SELECT json_valid('1', 16)", "must be between 1 and 15")
}

func TestBattery14_JsonAggregates(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT json_group_array(v) FROM (SELECT 1 v UNION ALL SELECT 2 UNION ALL SELECT 3)",
		"SELECT json_group_array(DISTINCT v) FROM (SELECT 1 v UNION ALL SELECT 1 UNION ALL SELECT 2)",
		"SELECT json_group_array(v ORDER BY v DESC) FROM (SELECT 1 v UNION ALL SELECT 2)",
		"SELECT json_group_object(k, v) FROM (SELECT 'a' k, 1 v UNION ALL SELECT 'b', 2)",
		"SELECT json_group_object(k, v ORDER BY k DESC) FROM (SELECT 'a' k, 1 v UNION ALL SELECT 'b', 2)",
		"SELECT jsonb_group_array(v) FROM (SELECT 1 v UNION ALL SELECT 2)",
		"SELECT jsonb_group_object(k, v) FROM (SELECT 'a' k, 1 v UNION ALL SELECT 'a', 2)",
	)
}

func TestBattery14_JsonbSweep(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT jsonb('1')",
		"SELECT jsonb('\"x\"')",
		"SELECT jsonb('null')",
		"SELECT jsonb('[1,2,3]')",
		"SELECT jsonb('{\"a\":1}')",
		"SELECT jsonb('{\"a b\":[1,2]}')",
		"SELECT json(jsonb('{\"a\":1}'))",
		"SELECT json_extract(jsonb('{\"a\":1,\"b\":2}'), '$.a', '$.b')",
		"SELECT json_extract(jsonb('{\"a\":1}'), '$.a')",
		"SELECT jsonb_extract(jsonb('{\"a b\":[1,2]}'), '$.\"a b\"[0]')",
		"SELECT jsonb_extract(jsonb('{\"a\":[1,2]}'), '$.a[#-1]')",
		"SELECT jsonb_extract(jsonb('{\"a\":[1,2]}'), '$.a[#]')",
		"SELECT jsonb_extract(jsonb('{\"a\":1,\"b\":2}'), '$.a', '$.b')",
		"SELECT jsonb_set(jsonb('{\"a\":1}'), '$.a', jsonb('2'))",
		"SELECT jsonb_set(jsonb('{}'), '$.a.b', jsonb('1'))",
		"SELECT jsonb_replace(jsonb('{\"a\":1}'), '$.a', jsonb('2'))",
		"SELECT jsonb_replace(jsonb('{\"a\":1}'), '$.b', jsonb('2'))",
		"SELECT jsonb_insert(jsonb('{\"a\":1}'), '$.b', jsonb('2'))",
		"SELECT jsonb_insert(jsonb('{\"a\":1}'), '$.a', jsonb('2'))",
		"SELECT jsonb_remove(jsonb('{\"a\":1,\"b\":2}'), '$.a')",
		"SELECT jsonb_remove(jsonb('[1,2,3]'), '$[0]')",
		"SELECT jsonb_patch(jsonb('{\"a\":1}'), jsonb('{\"b\":2}'))",
		"SELECT jsonb_array(1, 2, 3)",
		"SELECT jsonb_object('a', 1, 'b', 2)",
		"SELECT jsonb_type(jsonb('1'))",
		"SELECT jsonb_type(jsonb('{\"a\":[1]}'), '$.a')",
		"SELECT jsonb_array_length(jsonb('[1,2]'))",
		"SELECT jsonb_array_length(jsonb('{\"a\":[1,2]}'), '$.a')",
		"SELECT jsonb_valid(jsonb('1'))",
		"SELECT jsonb_valid('{')",
		"SELECT json_quote(jsonb('\"x\"'))",
		"SELECT json_pretty(jsonb('{\"a\":1}'))",
		"SELECT json_pretty(jsonb('[1,2]'), '  ')",
	)
}

func TestBattery14_DatetimeTails(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT date('2000-01-01', 'start of year')",
		"SELECT date('2000-06-15', 'start of month')",
		"SELECT date('2000-06-15', 'start of day')",
		"SELECT date('2000-06-15', 'weekday 1')",
		"SELECT date('2000-06-15', '+1 month', '-1 day')",
		"SELECT datetime('2000-01-01 12:34:56', 'unixepoch')",
		"SELECT datetime('2000-01-01', 'localtime')",
		"SELECT datetime('2000-01-01', 'utc')",
		"SELECT datetime('now', 'subsec')",
		"SELECT datetime('2000-01-01 12:34:56.789', 'auto')",
		"SELECT strftime('%Y-%m-%d %H:%M:%f', '2000-01-01 12:34:56.789')",
		"SELECT strftime('%s', '2000-01-01 00:00:00')",
		"SELECT strftime('%j', '2000-06-15')",
		"SELECT strftime('%w', '2000-06-15')",
		"SELECT strftime('%W', '2000-06-15')",
		"SELECT strftime('%V', '2000-06-15')",
		"SELECT strftime('%G', '2000-06-15')",
		"SELECT strftime('%g', '2000-06-15')",
		"SELECT strftime('%u', '2000-06-15')",
		"SELECT julianday('2000-01-01 12:00:00')",
		"SELECT unixepoch('2000-01-01 00:00:00')",
		"SELECT unixepoch('2000-01-01 00:00:00.123', 'subsec')",
		"SELECT time('2000-01-01 12:34:56', '+1 hour')",
		"SELECT date('2000-02-29', '+1 year')",
		"SELECT datetime('2000-01-01', '+2.5 hours')",
	)
}

func TestBattery14_PrintfTails2(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT printf('%.*s', 5, 'héllo wörld')",
		"SELECT printf('%.17g', 49.47)",
		"SELECT printf('%.17g', 49.46)",
		"SELECT printf('%.17g', 0.1)",
		"SELECT printf('%b', 5)",
		"SELECT printf('%B', 5)",
		"SELECT printf('%#x', 0)",
		"SELECT printf('%#X', 255)",
		"SELECT printf('%o', 8)",
		"SELECT printf('%#o', 0)",
		"SELECT printf('%q', 'a''b')",
		"SELECT printf('%q', char(9))",
		"SELECT printf('%q', 'line\\nbreak')",
		"SELECT printf('%.0d', 42)",
		"SELECT printf('%-5d', 42)",
		"SELECT printf('%5d', 42)",
		"SELECT printf('%08d', -42)",
	)
}

func TestBattery14_WindowAndAggTails(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE w(a INTEGER, b INTEGER, c TEXT)",
		"INSERT INTO w VALUES (1, 10, 'x'), (1, 20, 'y'), (2, 30, 'z'), (2, 40, 'w')",
	)
	batteryDrain(t, db,
		"SELECT a, ROW_NUMBER() OVER (PARTITION BY a ORDER BY b) FROM w",
		"SELECT a, RANK() OVER (PARTITION BY a ORDER BY b) FROM w",
		"SELECT a, DENSE_RANK() OVER (ORDER BY b) FROM w",
		"SELECT a, PERCENT_RANK() OVER (ORDER BY b) FROM w",
		"SELECT a, CUME_DIST() OVER (ORDER BY b) FROM w",
		"SELECT a, NTILE(2) OVER (ORDER BY b) FROM w",
		"SELECT a, LAG(b) OVER (ORDER BY b) FROM w",
		"SELECT a, LAG(b, 1, 0) OVER (ORDER BY b) FROM w",
		"SELECT a, LEAD(b) OVER (ORDER BY b) FROM w",
		"SELECT a, FIRST_VALUE(b) OVER (PARTITION BY a ORDER BY b) FROM w",
		"SELECT a, LAST_VALUE(b) OVER (PARTITION BY a ORDER BY b ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM w",
		"SELECT a, NTH_VALUE(b, 2) OVER (PARTITION BY a ORDER BY b) FROM w",
		"SELECT a, SUM(b) OVER (PARTITION BY a ORDER BY b ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM w",
		"SELECT a, SUM(b) OVER (PARTITION BY a ORDER BY b RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM w",
		"SELECT a, SUM(b) OVER (ORDER BY b GROUPS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM w",
		"SELECT a, SUM(b) OVER (PARTITION BY a) FROM w",
		"SELECT a, GROUP_CONCAT(c) OVER (PARTITION BY a) FROM w",
		"SELECT a, GROUP_CONCAT(c ORDER BY c) FROM w GROUP BY a",
		"SELECT a, COUNT(*) FILTER (WHERE b > 15) FROM w GROUP BY a",
		"SELECT a, SUM(b) FILTER (WHERE b < 35) FROM w GROUP BY a",
		"SELECT a, TOTAL(b), AVG(b), MIN(b), MAX(b), COUNT(b) FROM w GROUP BY a",
	)
}

func TestBattery14_CteAndFkEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA foreign_keys=ON",
		"CREATE TABLE p(id INTEGER PRIMARY KEY, u INTEGER UNIQUE)",
		"INSERT INTO p VALUES (1, 10), (2, 20)",
		"CREATE TABLE p2(id INTEGER, u INTEGER, UNIQUE(id, u))",
		"INSERT INTO p2 VALUES (1, 10), (2, 20)",
		"CREATE TABLE c1(a INTEGER, FOREIGN KEY (a) REFERENCES p(u))",
		"CREATE TABLE c2(a INTEGER, b INTEGER, FOREIGN KEY (a, b) REFERENCES p2(id, u))",
		"INSERT INTO c1 VALUES (10)",
		"INSERT INTO c2 VALUES (1, 10)",
	)
	batteryDrain(t, db,
		"WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM cnt WHERE x < 4) SELECT * FROM cnt",
		"WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM cnt WHERE x < 4) SELECT c.x FROM cnt c JOIN cnt d ON c.x = d.x",
		"WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM cnt WHERE x < 4) SELECT x FROM cnt WHERE x > 1 LIMIT 2",
		"WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM cnt WHERE x < 4) SELECT DISTINCT x FROM cnt",
	)
	batteryErr(t, db, "INSERT INTO c1 VALUES (99)", "FOREIGN KEY constraint failed")
	batteryErr(t, db, "INSERT INTO c2 VALUES (9, 99)", "FOREIGN KEY constraint failed")
}
