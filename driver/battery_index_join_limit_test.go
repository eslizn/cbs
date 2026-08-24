package driver_test

import "testing"

// TestSmallLimitUsesIndexedInnerJoin covers the bounded inner-index join plan
// selected for literal LIMIT queries.
func TestSmallLimitUsesIndexedInnerJoin(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE outer_rows(id INTEGER PRIMARY KEY, k INTEGER)",
		"CREATE TABLE inner_rows(id INTEGER PRIMARY KEY, k INTEGER, value TEXT)",
		"CREATE INDEX inner_rows_k ON inner_rows(k)",
		"INSERT INTO outer_rows VALUES (1, 10), (2, 20)",
		"INSERT INTO inner_rows VALUES (1, 10, 'match'), (2, 20, 'other')",
	)
	batteryVal(t, db, "SELECT inner_rows.value FROM outer_rows JOIN inner_rows ON outer_rows.k = inner_rows.k LIMIT 1", "match")
}
