package driver_test

// Gap-closing battery tests (task 52) part 27: precise scalar builtin
// branches (NULL/coercion/overflow) and printf format-specifier tails
// (truncated formats, NaN/Inf, %g transitions, alternate forms).

import (
	"testing"
)

func TestBattery27_BuiltinPrecise(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT upper(NULL)",
		"SELECT lower(NULL)",
		"SELECT trim('  x  ', ' ')",
		"SELECT ltrim('  x', ' ')",
		"SELECT rtrim('x  ', ' ')",
		"SELECT substring('hello', 2, 3)",
		"SELECT coalesce(1, NULL, 2)",
		"SELECT ifnull(NULL, 2)",
		"SELECT floor(3)",
		"SELECT ceil(4)",
		"SELECT ceiling(5)",
		"SELECT round(6)",
		"SELECT round(1.234, 1)",
		"SELECT trunc(6)",
		"SELECT log(2, 8)",
		"SELECT log(10, 100)",
		"SELECT log(1, 5)",
		"SELECT log(2, -1)",
		"SELECT pow(-1, 0.5)",
		"SELECT power(2, -1)",
		"SELECT atan2('x', 1)",
		"SELECT atan2(1, 'y')",
		"SELECT instr(x'4142', x'42')",
		"SELECT instr(x'4142', x'43')",
		"SELECT unhex('12zz', 'z')",
		"SELECT unhex('abc')",
		"SELECT unhex('a')",
		"SELECT unhex('1', 'x')",
		"SELECT iif(0, 'a', 'x')",
		"SELECT if(1, 'a', 'b')",
		"SELECT if(0, 'a', 'x')",
		"SELECT sign('abc')",
		"SELECT sign(x'00')",
		"SELECT sign(-5)",
		"SELECT sign(0.0)",
		"SELECT nullif('a', 'a')",
		"SELECT nullif('a', 'b')",
		"SELECT typeof(x'01')",
		"SELECT group_concat('a')",
		"SELECT group_concat('a', '-')",
		"SELECT last_insert_rowid()",
		"SELECT changes()",
		"SELECT total_changes()",
	)
	batteryOK(t, db, "CREATE TABLE t(a INTEGER, b TEXT)",
		"INSERT INTO t VALUES (1, 'x'), (2, 'y'), (3, 'z')")
	batteryScan(t, db,
		"SELECT sum(b) FROM (SELECT 1 AS b UNION ALL SELECT 2)",
		"SELECT total(b) FROM t",
		"SELECT avg(b) FROM (SELECT 1 AS b)",
		"SELECT count(*) FROM t",
		"SELECT count(b) FROM t",
		"SELECT min(a) FROM t",
		"SELECT max(a) FROM t",
		"SELECT group_concat(b, ',') FROM t",
		"SELECT string_agg(b, ',') FROM t",
	)
	batteryQErr(t, db, "SELECT abs(-9223372036854775808)", "integer overflow")
}

func TestBattery27_PrintfPrecise(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT printf('%12')",
		"SELECT printf('%.')",
		"SELECT printf('%.*')",
		"SELECT printf('%.5')",
		"SELECT printf('%.0g', 12345.678)",
		"SELECT printf('%g', 0.00001)",
		"SELECT printf('%g', 123456789012345678901234567890.0)",
		"SELECT printf('%#.0f', 0.4)",
		"SELECT printf('%#f', 1.0)",
		"SELECT printf('%.1f', -2.5)",
		"SELECT printf('%!.20f', 1.0)",
		"SELECT printf('%f', 1e308 * 1e308)",
		"SELECT printf('%05f', 1e308 * 1e308)",
		"SELECT printf('%f', -(1e308 * 1e308))",
		"SELECT printf('%+f', -(1e308 * 1e308))",
		"SELECT printf('%10.3e', 12345.678)",
		"SELECT printf('%E', 0.001)",
		"SELECT printf('%d', -7)",
		"SELECT printf('%u', -7)",
		"SELECT printf('%x', -7)",
		"SELECT printf('%o', -7)",
		"SELECT printf('%c', 0)",
		"SELECT printf('%c', 20000)",
		"SELECT printf('%q', 'a''b''c')",
		"SELECT printf('%w', 'it''s here')",
		"SELECT printf('%-8.2f|', 3.14159)",
		"SELECT printf('%08d', 42)",
		"SELECT printf('%+05d', 42)",
		"SELECT printf('% d', -42)",
	)
}
