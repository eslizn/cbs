package driver_test

// Gap-closing battery tests (task 52) part 15: auto-vacuum page
// relocation through incremental_vacuum / VACUUM with overflow payloads,
// plus additional JSONB mutation/aggregate forms.

import (
	"testing"
)

func TestBattery15_AutovacuumRelocate(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA auto_vacuum=2",
		"CREATE TABLE big(a INTEGER PRIMARY KEY, b BLOB)",
		"CREATE TABLE small(a INTEGER PRIMARY KEY, b TEXT)",
	)
	for i := 1; i <= 40; i++ {
		batteryOK(t, db, "INSERT INTO big VALUES (?, zeroblob(6000))")
	}
	for i := 1; i <= 10; i++ {
		batteryOK(t, db, "INSERT INTO small VALUES (?, 'payload-payload-payload')")
	}
	batteryOK(t, db,
		"DELETE FROM big WHERE a % 2 = 0",
		"DELETE FROM small WHERE a > 5",
		"PRAGMA incremental_vacuum",
	)
	batteryDrain(t, db,
		"SELECT count(*), length(b) FROM big GROUP BY length(b)",
		"SELECT count(*) FROM small",
		"PRAGMA freelist_count",
		"PRAGMA page_count",
	)
	batteryOK(t, db, "VACUUM")
	batteryDrain(t, db,
		"SELECT count(*), length(b) FROM big GROUP BY length(b)",
		"SELECT count(*) FROM small",
		"PRAGMA freelist_count",
	)
}

func TestBattery15_JsonbMore(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT jsonb(jsonb('[1,2]'))",
		"SELECT jsonb('[1,2]') = jsonb('[1,2]')",
		"SELECT jsonb_extract(jsonb('{\"a\":[{\"b\":2}]}'), '$.a[0].b')",
		"SELECT jsonb_extract(jsonb('{\"a b\":1}'), '$.\"a b\"')",
		"SELECT jsonb_set(jsonb('{\"a\":[1,2]}'), '$.a[#]', jsonb('3'))",
		"SELECT jsonb_remove(jsonb('{\"a\":{\"b\":2}}'), '$.a.b')",
		"SELECT jsonb_remove(jsonb('{\"a\":1}'), '$')",
		"SELECT jsonb_insert(jsonb('{}'), '$.a.b', jsonb('1'))",
		"SELECT jsonb_replace(jsonb('[1,2]'), '$[0]', jsonb('9'))",
		"SELECT jsonb_patch(jsonb('{\"a\":{\"b\":1}}'), jsonb('{\"a\":{\"c\":2}}'))",
		"SELECT jsonb_array_length(jsonb('[1,2,3]'))",
		"SELECT jsonb_valid(jsonb('{\"a\":1}'), 1)",
		"SELECT jsonb_object('a', jsonb_array(1, 2), 'b', jsonb_object('c', 3))",
		"SELECT jsonb_group_array(jsonb(v)) FROM (SELECT 1 v UNION ALL SELECT 2)",
		"SELECT jsonb_group_object(k, jsonb(v)) FROM (SELECT 'a' k, 1 v UNION ALL SELECT 'b', 2)",
	)
}
