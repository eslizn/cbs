package driver_test

// Gap-closing battery tests (task 52): scalar edges verified against the
// reference SQLite build (see internal/conformance probes).

import (
	"database/sql"
	"testing"
)

// TestBattery_PrintfEdge sweeps the printf format machinery: exotic
// specifiers, flags, widths, precision, star-width and float edge cases.
func TestBattery_PrintfEdge(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT printf('%n', 1)", "")
	batteryVal(t, db, "SELECT printf('%r', 3)", "3rd")
	batteryVal(t, db, "SELECT printf('%p', 5)", "5")
	batteryVal(t, db, "SELECT printf('%w', 'a b')", "a b")
	batteryVal(t, db, "SELECT printf('%z', 'x')", "x")
	batteryVal(t, db, "SELECT printf('%+d', 42)", "+42")
	batteryVal(t, db, "SELECT printf('% d', 42)", " 42")
	batteryVal(t, db, "SELECT printf('%#x', 255)", "0xff")
	batteryVal(t, db, "SELECT printf('%#o', 8)", "010")
	batteryVal(t, db, "SELECT printf('%,d', 1234567)", "1,234,567")
	batteryVal(t, db, "SELECT printf('%ld', 42)", "42")
	batteryVal(t, db, "SELECT printf('%E', 12345.678)", "1.234568E+04")
	batteryVal(t, db, "SELECT printf('%G', 0.00001234)", "1.234E-05")
	batteryVal(t, db, "SELECT printf('%e', 0)", "0.000000e+00")
	batteryVal(t, db, "SELECT printf('%f', -0.0)", "0.000000")
	batteryVal(t, db, "SELECT printf('%f', 1e-308)", "0.000000")
	batteryVal(t, db, "SELECT printf('%.0f', 2.5)", "3")
	batteryVal(t, db, "SELECT printf('%.0f', 3.5)", "4")
	batteryVal(t, db, "SELECT printf('%.17f', 1.0/3.0)", "0.33333333333333330")
	batteryVal(t, db, "SELECT printf('%g', 1e100)", "1e+100")
	batteryVal(t, db, "SELECT printf('%g', 1e-5)", "1e-05")
	batteryVal(t, db, "SELECT printf('%g', 123456789.0)", "1.23457e+08")
	batteryVal(t, db, "SELECT printf('%g', 100000.0)", "100000")
	batteryVal(t, db, "SELECT printf('%g', 0.0001)", "0.0001")
	batteryVal(t, db, "SELECT printf('%g', 0.00001)", "1e-05")
	batteryVal(t, db, "SELECT printf('%q', NULL)", "(NULL)")
	batteryVal(t, db, "SELECT printf('%Q', X'00')", "''")
	batteryVal(t, db, "SELECT printf('%c', 0)", "0")
	batteryVal(t, db, "SELECT printf('%s', X'00')", "")
	batteryVal(t, db, "SELECT printf('%5.2s', 'abcdef')", "   ab")
	batteryVal(t, db, "SELECT printf('%-8.3s|', 'abcdef')", "abc     |")
	batteryVal(t, db, "SELECT printf('%08.2f', -3.14159)", "-0003.14")
	batteryVal(t, db, "SELECT printf('%+08.2f', 3.14159)", "+0003.14")
	batteryVal(t, db, "SELECT printf('%#.0f', 3.0)", "3.")
	batteryVal(t, db, "SELECT printf('%.0e', 12345.678)", "1e+04")
	batteryVal(t, db, "SELECT printf('%0*d', 8, 42)", "00000042")
	batteryVal(t, db, "SELECT printf('%-*s|', 6, 'ab')", "ab    |")
	batteryVal(t, db, "SELECT printf('%u', -1)", "18446744073709551615")
	batteryVal(t, db, "SELECT printf('%x', -1)", "ffffffffffffffff")
	batteryScan(t, db, "SELECT printf('%f', 1e308)")
	batteryVal(t, db, "SELECT format('%d-%s', 42, 'x')", "42-x")
	batteryErr(t, db, "SELECT printf('%!q', 'x')", "")
}

// TestBattery_StrftimeFormats covers every strftime conversion plus the
// date/time modifier families.
func TestBattery_StrftimeFormats(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT strftime('%d', '2001-02-03 04:05:06')", "03")
	batteryVal(t, db, "SELECT strftime('%e', '2001-02-03 04:05:06')", " 3")
	batteryVal(t, db, "SELECT strftime('%F', '2001-02-03 04:05:06')", "2001-02-03")
	batteryVal(t, db, "SELECT strftime('%G', '2001-02-03 04:05:06')", "2001")
	batteryVal(t, db, "SELECT strftime('%g', '2001-02-03 04:05:06')", "01")
	batteryVal(t, db, "SELECT strftime('%H', '2001-02-03 04:05:06')", "04")
	batteryVal(t, db, "SELECT strftime('%I', '2001-02-03 04:05:06')", "04")
	batteryVal(t, db, "SELECT strftime('%j', '2001-02-03 04:05:06')", "034")
	batteryVal(t, db, "SELECT strftime('%k', '2001-02-03 04:05:06')", " 4")
	batteryVal(t, db, "SELECT strftime('%l', '2001-02-03 04:05:06')", " 4")
	batteryVal(t, db, "SELECT strftime('%m', '2001-02-03 04:05:06')", "02")
	batteryVal(t, db, "SELECT strftime('%M', '2001-02-03 04:05:06')", "05")
	batteryVal(t, db, "SELECT strftime('%p', '2001-02-03 04:05:06')", "AM")
	batteryVal(t, db, "SELECT strftime('%P', '2001-02-03 04:05:06')", "am")
	batteryVal(t, db, "SELECT strftime('%R', '2001-02-03 04:05:06')", "04:05")
	batteryVal(t, db, "SELECT strftime('%S', '2001-02-03 04:05:06')", "06")
	batteryVal(t, db, "SELECT strftime('%T', '2001-02-03 04:05:06')", "04:05:06")
	batteryVal(t, db, "SELECT strftime('%u', '2001-02-03 04:05:06')", "6")
	batteryVal(t, db, "SELECT strftime('%U', '2001-02-03 04:05:06')", "04")
	batteryVal(t, db, "SELECT strftime('%V', '2001-02-03 04:05:06')", "05")
	batteryVal(t, db, "SELECT strftime('%w', '2001-02-03 04:05:06')", "6")
	batteryVal(t, db, "SELECT strftime('%W', '2001-02-03 04:05:06')", "05")
	batteryVal(t, db, "SELECT strftime('%Y', '2001-02-03 04:05:06')", "2001")
	batteryVal(t, db, "SELECT strftime('%s', '2001-02-03 04:05:06')", "981173106")
	batteryVal(t, db, "SELECT strftime('%%', '2001-02-03 04:05:06')", "%")
	batteryVal(t, db, "SELECT strftime('%I', '13:00:00')", "01")
	batteryVal(t, db, "SELECT strftime('%l', '13:00:00')", " 1")
	batteryVal(t, db, "SELECT strftime('%p', '13:00:00')", "PM")
	batteryVal(t, db, "SELECT strftime('%P', '13:00:00')", "pm")
	batteryVal(t, db, "SELECT strftime('%V', '2000-01-01')", "52")
	batteryVal(t, db, "SELECT strftime('%G', '2000-01-01')", "1999")
	batteryVal(t, db, "SELECT strftime('%W', '2000-01-01')", "00")
	batteryVal(t, db, "SELECT strftime('%j', '2000-01-01')", "001")
	batteryVal(t, db, "SELECT strftime('%U', '2000-01-01')", "00")
	batteryVal(t, db, "SELECT strftime('%d', '2000-01-01')", "01")
	batteryVal(t, db, "SELECT strftime('%e', '2000-01-01')", " 1")
	batteryVal(t, db, "SELECT strftime('%w', '2000-01-01')", "6")
	batteryVal(t, db, "SELECT strftime('%f', '12:00:00.123456')", "00.123")
	// Formats the reference resolves to NULL on a UTC date-only value.
	batteryScan(t, db,
		"SELECT strftime('%a', '2001-02-03 04:05:06')",
		"SELECT strftime('%A', '2001-02-03 04:05:06')",
		"SELECT strftime('%b', '2001-02-03 04:05:06')",
		"SELECT strftime('%B', '2001-02-03 04:05:06')",
		"SELECT strftime('%c', '2001-02-03 04:05:06')",
		"SELECT strftime('%z', '2001-02-03 04:05:06')",
		"SELECT strftime('%Z', '2001-02-03 04:05:06')",
	)
	// Modifier families and lenient parsing.
	batteryVal(t, db, "SELECT datetime('2000-01-01', '+1.5 days')", "2000-01-02 12:00:00")
	batteryVal(t, db, "SELECT date('2000-01-01', '-0.5 days')", "1999-12-31")
	batteryVal(t, db, "SELECT date('2000-01-01', 'weekday 7')", nil)
	batteryVal(t, db, "SELECT date('2000-01-01', 'unixepoch')", nil)
	batteryVal(t, db, "SELECT date('2000-01-01', 'julianday')", nil)
	batteryVal(t, db, "SELECT date('2000-01-01', 'auto')", "2000-01-01")
	batteryVal(t, db, "SELECT date('2000-01-01', 'subsec')", "2000-01-01")
	batteryVal(t, db, "SELECT date('2000-01-01', 'subsecond')", "2000-01-01")
	batteryVal(t, db, "SELECT datetime('2000-01-01', '+1000000000 days')", nil)
	batteryVal(t, db, "SELECT date('2000-02-30')", "2000-03-01")
	batteryVal(t, db, "SELECT date('2000-13-01')", nil)
	batteryVal(t, db, "SELECT date('2000-00-00')", nil)
	batteryVal(t, db, "SELECT datetime('2000-01-01 25:00:00')", nil)
	batteryVal(t, db, "SELECT date('0000-01-01')", "0000-01-01")
	batteryVal(t, db, "SELECT date('9999-12-31')", "9999-12-31")
	batteryVal(t, db, "SELECT datetime('2000-01-01 12:34:56.789')", "2000-01-01 12:34:56")
	batteryVal(t, db, "SELECT strftime('%H:%M:%f', '2000-01-01 12:34:56.789')", "12:34:56.789")
	batteryVal(t, db, "SELECT unixepoch('2000-01-01 00:00:00.5')", int64(946684800))
	batteryVal(t, db, "SELECT unixepoch('2000-01-01 00:00:00.5', 'subsec')", 946684800.5)
	batteryVal(t, db, "SELECT unixepoch('2000-01-01 00:00:00', 'unixepoch')", nil)
	batteryScan(t, db,
		"SELECT date('2000-01-01', 'localtime')",
		"SELECT datetime('2000-01-01 00:00:00', 'utc')",
		"SELECT time('2000-01-01 00:00:00', 'utc')",
		"SELECT julianday('0000-01-01')",
	)
}

// TestBattery_JSONEdge covers JSON/JSONB lenient parsing, path semantics
// and error positions (reference-verified).
func TestBattery_JSONEdge(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT json('NaN')", "null")
	batteryVal(t, db, "SELECT json('Infinity')", "9e999")
	batteryVal(t, db, "SELECT json('-Infinity')", "-9e999")
	batteryVal(t, db, "SELECT json('[1,2,]')", "[1,2]")
	batteryVal(t, db, "SELECT json('{\"a\":1,}')", "{\"a\":1}")
	batteryVal(t, db, "SELECT json(' 1 ')", "1")
	batteryVal(t, db, "SELECT json_extract('{\"a\":{\"b\":[1,2,{\"c\":3}]}}', '$.a.b[2].c')", int64(3))
	batteryVal(t, db, "SELECT json_extract('[1,2,3]', '$[#-1]')", int64(3))
	batteryVal(t, db, "SELECT json_extract('[1,2,3]', '$[#]')", nil)
	batteryVal(t, db, "SELECT json_extract('{\"a\":1}', '$[0]')", nil)
	batteryVal(t, db, "SELECT json_set('{\"a\":1}', '$', 5)", "5")
	batteryVal(t, db, "SELECT json_set('[1,2]', '$[5]', 9)", "[1,2]")
	batteryVal(t, db, "SELECT json_insert('{\"a\":1}', '$.a.b', 9)", "{\"a\":1}")
	batteryVal(t, db, "SELECT json_remove('{\"a\":{\"b\":2}}', '$.a.b', '$.missing')", "{\"a\":{}}")
	batteryVal(t, db, "SELECT json_remove('[1,[2,3],4]', '$[1][0]')", "[1,[3],4]")
	batteryVal(t, db, "SELECT json_array_length('{}')", int64(0))
	batteryVal(t, db, "SELECT json_type('{\"a\":[1]}', '$.x')", nil)
	batteryVal(t, db, "SELECT json_error_position('{\"a\":1}')", int64(0))
	batteryVal(t, db, "SELECT json_error_position('')", int64(1))
	batteryVal(t, db, "SELECT json_error_position('tru')", int64(1))
	batteryQErr(t, db, "SELECT json_extract('{\"a\":1}', '')", "bad JSON path")
	batteryQErr(t, db, "SELECT json_quote(X'0102')", "JSON cannot hold BLOB values")
	batteryQErr(t, db, "SELECT jsonb('[.0, 0x10, +1, 01]')", "malformed JSON")
	batteryQErr(t, db, "SELECT json('{\"a\":}')", "malformed JSON")
	batteryQErr(t, db, "SELECT json('{\"a\" 1}')", "malformed JSON")
	batteryQErr(t, db, "SELECT json('\"\\u12\"')", "malformed JSON")
	batteryQErr(t, db, "SELECT json('\"\\uZZZZ\"')", "malformed JSON")
	batteryScan(t, db,
		"SELECT json('\"\\ud800\"')",
		"SELECT json('\"tab\\t\"')",
		"SELECT jsonb('\"\\x41\"')",
		"SELECT jsonb('{\"a\":1,\"a\":2}')",
		"SELECT jsonb_extract(jsonb('{\"a\":{\"b\":[1,2]}}'), '$.a.b[1]')",
		"SELECT jsonb_extract(jsonb('{\"a\":1}'), '$.x')",
		"SELECT jsonb_insert(jsonb('[1,2]'), '$[1]', jsonb('9'))",
		"SELECT jsonb_remove(jsonb('[1,[2,3],4]'), '$[1]')",
		"SELECT jsonb_set(jsonb('{\"a\":1}'), '$', jsonb('5'))",
		"SELECT jsonb_object('a', jsonb_array(1,2))",
		"SELECT jsonb_group_array(v) FROM (SELECT 1 v UNION ALL SELECT 2)",
		"SELECT jsonb_group_object(k, v) FROM (SELECT 'a' k, 1 v UNION ALL SELECT 'a', 2)",
		"SELECT json_object('a', json_array(1, 2), 'b', json_object('c', 3))",
		"SELECT json_extract('{\"a\":{\"b\":2}}', '$.a.b', '$')",
		"SELECT json_type('{\"a\":[1]}', '$.a[0]')",
	)
	batteryRows(t, db, "SELECT key, value FROM json_each('{\"a\":[1,2]}', '$.a')", 2)
	batteryRows(t, db, "SELECT fullkey FROM json_tree('{\"a\":[1,{\"b\":2}]}', '$')", 5)
}

// TestBattery_ExprForms covers expression evaluation branches: pattern
// matching, CASE, CAST, subqueries and comparison semantics.
func TestBattery_ExprForms(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT 'hello' LIKE 'h%'", int64(1))
	batteryVal(t, db, "SELECT 'hello' LIKE 'H%'", int64(1))
	batteryVal(t, db, "SELECT 'hello' LIKE 'H%' COLLATE NOCASE", int64(1))
	batteryVal(t, db, "SELECT 'abc' LIKE 'a_c'", int64(1))
	batteryVal(t, db, "SELECT 'abc' GLOB 'a*'", int64(1))
	batteryVal(t, db, "SELECT 'abc' GLOB 'a?c'", int64(1))
	batteryVal(t, db, "SELECT 'abc' GLOB 'a[bc]c'", int64(1))
	batteryVal(t, db, "SELECT 'a%b' LIKE 'a\\%b' ESCAPE '\\'", int64(1))
	batteryVal(t, db, "SELECT 5 LIKE '5'", int64(1))
	batteryVal(t, db, "SELECT NULL LIKE 'x'", nil)
	batteryVal(t, db, "SELECT CASE WHEN 1 THEN 'y' ELSE 'n' END", "y")
	batteryVal(t, db, "SELECT CASE 2 WHEN 1 THEN 'one' WHEN 2 THEN 'two' ELSE 'other' END", "two")
	batteryVal(t, db, "SELECT CASE WHEN NULL THEN 1 ELSE 2 END", int64(2))
	batteryVal(t, db, "SELECT CAST('12.5' AS INTEGER)", int64(12))
	batteryVal(t, db, "SELECT CAST('12.5' AS REAL)", 12.5)
	batteryVal(t, db, "SELECT CAST('12.5' AS TEXT)", "12.5")
	batteryVal(t, db, "SELECT CAST(42 AS BLOB)", []byte("42"))
	batteryVal(t, db, "SELECT CAST('x' AS NUMERIC)", int64(0))
	batteryVal(t, db, "SELECT CAST('1e3' AS INTEGER)", int64(1))
	batteryVal(t, db, "SELECT CAST(X'31' AS INTEGER)", int64(1))
	batteryVal(t, db, "SELECT 1 IN (1, 2, 3)", int64(1))
	batteryVal(t, db, "SELECT 5 IN (1, 2, 3)", int64(0))
	batteryVal(t, db, "SELECT 5 NOT IN (1, 2, 3)", int64(1))
	batteryVal(t, db, "SELECT 5 IN (SELECT 5)", int64(1))
	batteryVal(t, db, "SELECT NULL IN (1, 2)", nil)
	batteryVal(t, db, "SELECT 1 IN (NULL, 1)", int64(1))
	batteryVal(t, db, "SELECT EXISTS (SELECT 1)", int64(1))
	batteryVal(t, db, "SELECT NOT EXISTS (SELECT 1 WHERE 0)", int64(1))
	batteryVal(t, db, "SELECT (SELECT 42) + 1", int64(43))
	batteryVal(t, db, "SELECT (SELECT max(v) FROM (SELECT 1 v UNION ALL SELECT 2))", int64(2))
	batteryVal(t, db, "SELECT 1 IS 1", int64(1))
	batteryVal(t, db, "SELECT 1 IS NOT 1", int64(0))
	batteryVal(t, db, "SELECT NULL IS NULL", int64(1))
	batteryVal(t, db, "SELECT 1 IS DISTINCT FROM 2", int64(1))
	batteryVal(t, db, "SELECT 1 IS NOT DISTINCT FROM 1", int64(1))
	batteryVal(t, db, "SELECT 'a' || 'b' || 1", "ab1")
	batteryVal(t, db, "SELECT 1 = '1'", int64(0))
	batteryVal(t, db, "SELECT 1 = 1.0", int64(1))
	batteryVal(t, db, "SELECT 'a' < 'b'", int64(1))
	batteryVal(t, db, "SELECT 2 BETWEEN 1 AND 3", int64(1))
	batteryVal(t, db, "SELECT 2 BETWEEN 3 AND 1", int64(0))
	batteryVal(t, db, "SELECT ~5", int64(-6))
	batteryVal(t, db, "SELECT -(-5)", int64(5))
	batteryVal(t, db, "SELECT +5", int64(5))
	batteryVal(t, db, "SELECT 5 IS 5.0", int64(1))
	batteryVal(t, db, "SELECT 5 = 5.0", int64(1))
	batteryVal(t, db, "SELECT 5 < 5.0", int64(0))
	batteryVal(t, db, "SELECT '5' < 5", int64(0))
	batteryVal(t, db, "SELECT x'01' < x'02'", int64(1))
	batteryVal(t, db, "SELECT NULL < 1", nil)
	batteryVal(t, db, "SELECT 1 < NULL", nil)
}

var _ = sql.ErrNoRows // keep database/sql import when helpers change
