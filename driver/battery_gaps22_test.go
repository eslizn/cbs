package driver_test

// Gap-closing battery tests (task 52) part 22: subsecond date/time output,
// large JSONB payload length encodings, row-value IN forms, date number
// parsing and JSONB set/remove path edges.

import (
	"strings"
	"testing"
)

func TestBattery22_DatetimeSubsec(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT time('2020-01-01 12:34:56', 'subsec')",
		"SELECT time('2020-01-01 12:34:56.789', 'subsec')",
		"SELECT datetime('2020-01-01 12:34:56.789', 'subsec')",
		"SELECT date('2020-01-01 12:34:56.789', 'subsec')",
		"SELECT unixepoch('2020-01-01 12:34:56.789', 'subsec')",
		"SELECT strftime('%s', '2020-01-01 12:34:56.789', 'subsec')",
		"SELECT strftime('%Y-%m-%d %H:%M:%f', '2020-01-01 12:34:56.789')",
	)
}

func TestBattery22_JsonbLongPayload(t *testing.T) {
	db := batteryDB(t)
	long := strings.Repeat("y", 70000)
	batteryScan(t, db,
		`SELECT jsonb(json_array('`+long+`'))`,
		`SELECT jsonb(json_object('k', '`+long+`'))`,
		`SELECT jsonb_set(jsonb('{"a":1}'), '$.b', jsonb('"`+long+`"'))`,
		`SELECT jsonb_insert(jsonb('{"a":1}'), '$.c', jsonb('"`+long+`"'))`,
		`SELECT jsonb_remove(jsonb('{"a":1,"b":2}'), '$.a')`,
		`SELECT json_extract(jsonb('{"a":1}'), '$.a')`,
		`SELECT jsonb(json_array(json_array('`+long+`', '`+long+`')))`,
	)
}

func TestBattery22_RowInForms(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT (1, 2) IN ((1, 2), (3, 4))",
		"SELECT (1, 2) IN ((1, NULL))",
		"SELECT (1, NULL) IN ((1, 2))",
		"SELECT (1, 2) NOT IN ((1, NULL))",
		"SELECT (1, 2) IN ((9, 9))",
	)
}

func TestBattery22_DatetimeNumeric(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT datetime('1092941466')",
		"SELECT datetime('2451545.0')",
		"SELECT date('1092941466')",
		"SELECT datetime('1092941466.5')",
		"SELECT datetime('1092941466', '+1 day')",
		"SELECT julianday(1092941466)",
		"SELECT datetime('0.0')",
		"SELECT datetime('-210866760000')",
		"SELECT datetime('253402300799')",
		"SELECT datetime('253402300800')",
	)
}

func TestBattery22_JsonbSetRemoveEdges(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT jsonb_set(jsonb('[1,2,3]'), '$[1]', jsonb('9'))",
		"SELECT jsonb_set(jsonb('[1,2,3]'), '$[5]', jsonb('9'))",
		"SELECT jsonb_set(jsonb('{\"a\":{\"b\":1}}'), '$.a.c', jsonb('2'))",
		"SELECT jsonb_insert(jsonb('[1,2,3]'), '$[1]', jsonb('9'))",
		"SELECT jsonb_insert(jsonb('[1,2,3]'), '$[5]', jsonb('9'))",
		"SELECT jsonb_remove(jsonb('[1,2,3]'), '$[1]')",
		"SELECT jsonb_remove(jsonb('{\"a\":1}'), '$.missing')",
		"SELECT json_remove(jsonb('{\"a\":{\"b\":1}}'), '$.a.b')",
		"SELECT jsonb_set(jsonb('{}'), '$', jsonb('[1]'))",
		"SELECT jsonb_set(jsonb('{\"a\":1}'), '$.a', jsonb('null'))",
	)
	batteryQErr(t, db, "SELECT jsonb_set(jsonb('[1,2,3]'), '$[5]', jsonb('9'), true)", "odd number of arguments")
}
