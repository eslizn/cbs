package driver_test

// Gap-closing battery tests (task 52) part 19: aggregate overflow and
// float promotion, exponent casts, GLOB char classes, JSONB payload
// sizing, WITHOUT ROWID update conflicts and recursive CTE shapes.

import (
	"strings"
	"testing"
)

func TestBattery19_AggregateOverflowPromote(t *testing.T) {
	db := batteryDB(t)
	batteryQErr(t, db, "SELECT sum(v) FROM (SELECT 9223372036854775807 v UNION ALL SELECT 1)", "integer overflow")
	batteryScan(t, db,
		"SELECT sum(v) FROM (SELECT 1.5 v UNION ALL SELECT 2.25)",
		"SELECT avg(v) FROM (SELECT 9223372036854775807 v UNION ALL SELECT 1)",
		"SELECT total(v) FROM (SELECT 9223372036854775807 v UNION ALL SELECT 1)",
		"SELECT sum(v) FROM (SELECT NULL v UNION ALL SELECT NULL)",
		"SELECT avg(v) FROM (SELECT 1.5 v)",
	)
}

func TestBattery19_CastExponent(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT CAST('123e4' AS REAL)",
		"SELECT CAST('1.5e-2' AS REAL)",
		"SELECT CAST('abc' AS REAL)",
		"SELECT CAST('.5e1' AS REAL)",
		"SELECT CAST('1.' AS REAL)",
	)
}

func TestBattery19_GlobCharClass(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT 'b' GLOB '[a-z]'",
		"SELECT 'm' GLOB '[a-fm-z]'",
		"SELECT 'z' GLOB '[!a-m]'",
		"SELECT 'x' GLOB '[^a-m]'",
		"SELECT 'c' GLOB '[a-c]'",
		"SELECT 'a' GLOB '[a-a]'",
		"SELECT 'b' GLOB '[!b]'",
		"SELECT 'q' GLOB '[a-mn-z]'",
	)
}

func TestBattery19_JsonbLongPayload(t *testing.T) {
	db := batteryDB(t)
	long := strings.Repeat("x", 300)
	batteryScan(t, db,
		`SELECT jsonb(json_object('k', '`+long+`'))`,
		"SELECT jsonb_array_length(jsonb('[1,2,3]'))",
		`SELECT jsonb(json_array('`+long+`', 1, 2))`,
	)
}

func TestBattery19_JsonbPatchMerge(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT jsonb_patch(jsonb('{}'), jsonb('{\"a\": {\"b\": 1}}'))",
		"SELECT jsonb_patch(jsonb('{\"a\": 1}'), jsonb('{\"a\": null}'))",
		"SELECT jsonb_patch(jsonb('{\"a\": {\"b\": 1}}'), jsonb('{\"a\": {\"c\": 2}}'))",
		"SELECT jsonb_patch(jsonb('{\"a\": [1]}'), jsonb('{\"b\": [2]}'))",
	)
}

func TestBattery19_WithoutRowidUpdateConflict(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wuc(a INTEGER PRIMARY KEY, b TEXT) WITHOUT ROWID",
		"INSERT INTO wuc VALUES (1, 'x'), (2, 'y')",
	)
	batteryErr(t, db, "UPDATE wuc SET a = 2 WHERE a = 1", "UNIQUE constraint failed")
}

func TestBattery19_RecursiveCteShapes(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 4) SELECT * FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION SELECT x + 1 FROM c WHERE x < 3) SELECT * FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 3) SELECT * FROM c WHERE x > 1",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 3) SELECT sum(x) FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 4) SELECT * FROM c ORDER BY x DESC LIMIT 2",
	)
}
