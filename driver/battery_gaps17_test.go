package driver_test

// Gap-closing battery tests (task 52) part 17: printf alternate-form
// quoting (%q/%Q with control characters and backslashes), numeric
// date/time parsing, JSONB scalar edges, json_each scalar roots and
// window-function shapes.

import (
	"testing"
)

func TestBattery17_PrintfQuoteControl(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT printf('%q', char(1))",
		"SELECT printf('%q', char(9) || 'a')",
		"SELECT printf('%q', 'a\\\\b')",
		"SELECT printf('%q', 'x' || char(31))",
		"SELECT printf('%Q', char(1))",
		"SELECT printf('%Q', char(10) || '\\\\')",
		"SELECT printf('%Q', 'plain')",
		"SELECT printf('%q', '')",
		"SELECT printf('%q', NULL)",
		"SELECT printf('%Q', 'x' || char(0))",
		"SELECT printf('%#x', 255)",
		"SELECT printf('%#o', 8)",
		"SELECT printf('%#X', 255)",
		"SELECT printf('%#b', 5)",
		"SELECT printf('%#u', 5)",
		"SELECT printf('%#.0f', 3.0)",
		"SELECT printf('%-#10.2f|', 3.14)",
		"SELECT printf('%+d', 42)",
		"SELECT printf('% d', 42)",
		"SELECT printf('%05d', 42)",
		"SELECT printf('%!.2s', '中é')",
		"SELECT printf('%!.1s', '中文')",
		"SELECT printf('%!.4s', 'a中bé')",
		"SELECT printf('%!5.2s|', '中')",
		"SELECT printf('%!q', '中' || char(1))",
		"SELECT printf('%!Q', 'é' || char(10) || '\\')",
		"SELECT printf('%!.3s', char(0xc3) || 'x')",
		"SELECT printf('%!.2s', char(0x80) || 'ab')",
		"SELECT printf('%!.2s', 'x' || char(0xe4))",
		"SELECT printf('%#q', 'a\\b' || char(1))",
		"SELECT printf('%#q', 'x' || char(31) || '\\\\')",
		"SELECT printf('%#Q', 'é\\n\\\\')",
		"SELECT printf('%#Q', 'a' || char(0) || char(9))",
		"SELECT printf('%#w', 'a b')",
		"SELECT printf('%c', 233)",
		"SELECT printf('%c', 20013)",
		"SELECT printf('%c', 128512)",
		"SELECT printf('%c', -65)",
		"SELECT printf('%c', 0)",
		"SELECT printf('%,.0f', 1234567.0)",
		"SELECT printf('%,.2f', 1234.5678)",
		"SELECT printf('%!.17g', 49.47)",
		"SELECT printf('%g', 49.47)",
		"SELECT printf('%!.17g', 0.1)",
		"SELECT printf('%!.17g', 1.0/3.0)",
		"SELECT printf('%!.17g', 7.94)",
		"SELECT printf('%!.17g', 31.76)",
		"SELECT printf('%!.17g', 127.03)",
		"SELECT printf('%!.17g', 0.99)",
		"SELECT printf('%!.17g', 2.97)",
		"SELECT printf('%!.17g', 47.56)",
		"SELECT printf('%!.17g', 190.24)",
		"SELECT printf('%!.17g', 1.07)",
		"SELECT printf('%!.17g', 3.21)",
		"SELECT printf('%!.17g', 12.84)",
		"SELECT printf('%!.17g', 51.37)",
		"SELECT printf('%!.17g', 205.48)",
	)
}

func TestBattery17_DatetimeNumeric(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT datetime('1.5')",
		"SELECT datetime('1.5e2')",
		"SELECT datetime('2451545.5')",
		"SELECT datetime(2451545.5)",
		"SELECT datetime(1e9)",
		"SELECT datetime(-1)",
		"SELECT date(0)",
		"SELECT date('1234.5')",
		"SELECT strftime('%s', '2001-02-03 04:05:06')",
		"SELECT julianday('2001-02-03 04:05:06')",
		"SELECT unixepoch('2001-02-03 04:05:06')",
		"SELECT time('12:34:56')",
		"SELECT datetime('2001-02-03T04:05:06Z')",
	)
}

func TestBattery17_JsonbScalarEdges(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT jsonb(json_object('a', char(1)))",
		"SELECT jsonb(json_object('a', 'x' || char(31)))",
		"SELECT jsonb(json_object('k', 'v\\\\w'))",
		"SELECT jsonb_extract(jsonb('[1, [2, 3]]'), '$[1][0]')",
		"SELECT jsonb_extract(jsonb('{\"a\": {\"b\": 2}}'), '$.a.b')",
		"SELECT jsonb_array_length(jsonb('[]'))",
		"SELECT jsonb_array_length(jsonb('[1, 2]'))",
		"SELECT jsonb_type(jsonb('1'))",
		"SELECT jsonb_type(jsonb('\"s\"'))",
		"SELECT jsonb_valid(jsonb('{}'))",
		"SELECT jsonb_insert(jsonb('[1]'), '$[1]', jsonb('2'))",
		"SELECT jsonb_set(jsonb('{\"a\": 1}'), '$.b', jsonb('2'))",
		"SELECT jsonb_remove(jsonb('[1, 2, 3]'), '$[1]')",
		"SELECT jsonb_patch(jsonb('{\"a\": 1}'), jsonb('{\"b\": 2}'))",
		"SELECT jsonb(jsonb('[1, 2]'))",
		"SELECT jsonb_replace(jsonb('[1, 2]'), '$[0]', jsonb('9'))",
	)
	batteryDrain(t, db,
		"SELECT * FROM json_each(1)",
		"SELECT * FROM json_each('\"str\"')",
		"SELECT * FROM json_each('null')",
		"SELECT * FROM json_tree(1)",
		"SELECT * FROM json_tree('[1, {\"a\": 2}]')",
	)
}

func TestBattery17_WindowShapes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE w(a INTEGER, b INTEGER)")
	batteryOK(t, db, "INSERT INTO w VALUES (1, 10), (2, 20), (3, 30), (4, 40)")
	batteryDrain(t, db,
		"SELECT row_number() OVER (ORDER BY a), sum(b) OVER (PARTITION BY a % 2) FROM w",
		"SELECT rank() OVER (ORDER BY b DESC), dense_rank() OVER (ORDER BY b) FROM w",
		"SELECT lead(a) OVER (ORDER BY a), lag(a) OVER (ORDER BY a) FROM w",
		"SELECT first_value(a) OVER (ORDER BY a), last_value(a) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM w",
		"SELECT ntile(2) OVER (ORDER BY a), cume_dist() OVER (ORDER BY a) FROM w",
		"SELECT sum(a) OVER (ORDER BY a ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM w",
		"SELECT avg(b) OVER (PARTITION BY a % 2 ORDER BY a RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM w",
		"SELECT count(*) OVER (), max(b) OVER (ORDER BY a DESC) FROM w",
	)
}
