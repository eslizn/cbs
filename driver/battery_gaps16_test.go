package driver_test

// Gap-closing battery tests (task 52) part 16: WITHOUT ROWID scans,
// index rebuilds over populated tables, ALTER COLUMN expression walks,
// JOIN padding, recursive CTE shapes, JSON/JSONB scalar edges and
// printf %q/%Q alternate-form quoting.

import (
	"testing"
)

func TestBattery16_WithoutRowidAndIndexRebuild(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wr(a INTEGER PRIMARY KEY, b TEXT, c INTEGER) WITHOUT ROWID",
		"CREATE TABLE reg(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)",
		"INSERT INTO wr VALUES (1, 'x', NULL), (2, 'y', 5), (3, 'z', NULL)",
		"INSERT INTO reg VALUES (1, 'x', NULL), (2, 'y', 5), (3, 'z', NULL)",
	)
	batteryDrain(t, db,
		"SELECT * FROM wr ORDER BY a",
		"SELECT * FROM reg ORDER BY a",
		"SELECT count(*) FROM wr",
		"SELECT b FROM wr WHERE a = 1",
		"SELECT a FROM wr WHERE b = 'x'",
	)
	batteryOK(t, db,
		"CREATE INDEX wr_b ON wr(b)",
		"CREATE INDEX reg_b ON reg(b)",
		"CREATE INDEX wr_c ON wr(c)",
		"CREATE INDEX reg_ab ON reg(a, b)",
	)
	batteryDrain(t, db,
		"SELECT * FROM wr WHERE b = 'x'",
		"SELECT * FROM reg WHERE b = 'x'",
		"SELECT a FROM wr WHERE c > 0",
		"SELECT a FROM reg WHERE a + b = 1",
	)
}

func TestBattery16_AlterColumnExpressionWalks(t *testing.T) {
	db := batteryDB(t)
	// CHECK, generated column and partial-index expressions referencing the
	// dropped column force exprReferencesColumn to walk every AST node kind.
	batteryOK(t, db,
		"CREATE TABLE t(a, b, c, CHECK (b + 1 = 2 AND -b > 0 AND abs(b) > 0 AND CASE WHEN b > 0 THEN 1 ELSE 0 END = 1 AND b IN (1, 2) AND b IS NULL AND b IS NOT DISTINCT FROM 1 AND b BETWEEN 1 AND 5 AND b LIKE 'x%' AND (b > 0)))",
		"CREATE TABLE g(a, b, c GENERATED ALWAYS AS (b * 2 + 1) STORED)",
		"CREATE TABLE p(a, b, c)",
		"CREATE INDEX p_ix ON p(c) WHERE b > 0",
	)
	batteryErr(t, db, "ALTER TABLE t DROP COLUMN b", "")
	batteryErr(t, db, "ALTER TABLE g DROP COLUMN b", "")
	batteryErr(t, db, "ALTER TABLE p DROP COLUMN b", "")
}

func TestBattery16_DropRenameColumnVariants(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE sc(a, bcol, c, d)",
		"INSERT INTO sc VALUES (1, 2, 3, 4)",
	)
	batteryOK(t, db, "ALTER TABLE sc DROP COLUMN a")
	batteryOK(t, db, "ALTER TABLE sc DROP COLUMN c")
	batteryOK(t, db, "ALTER TABLE sc RENAME COLUMN bcol TO b")
	batteryDrain(t, db, "SELECT * FROM sc")
}
