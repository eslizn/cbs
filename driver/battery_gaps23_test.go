package driver_test

// Gap-closing battery tests (task 52) part 23: prepared-statement param
// counting across expression shapes, partial-index predicates, ANALYZE on
// WITHOUT ROWID and composite indexes, PRAGMA variants and savepoint
// forms.

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBattery23_ParamCountExprShapes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE pc(a INTEGER, b TEXT, c REAL)",
		"INSERT INTO pc VALUES (1, 'x', 1.5), (2, 'y', 2.5)",
	)
	queries := []string{
		"INSERT INTO pc VALUES (?1, ?2, ?3)",
		"INSERT INTO pc(a) VALUES (?1)",
		"INSERT INTO pc SELECT ?1, ?2, ?3",
		"UPDATE pc SET b = CASE WHEN ?1 > 0 THEN ?2 ELSE ?3 END WHERE a IN (?4, ?5)",
		"UPDATE pc SET b = ?1 WHERE a LIKE ?2",
		"UPDATE pc SET b = ?1 WHERE a BETWEEN ?2 AND ?3",
		"DELETE FROM pc WHERE a = ?1 AND b IS NOT ?2",
		"DELETE FROM pc WHERE b LIKE ?1 ESCAPE ?2",
		"EXPLAIN SELECT ?1, ?2 FROM pc",
		"EXPLAIN QUERY PLAN SELECT * FROM pc WHERE a = ?1",
		"EXPLAIN INSERT INTO pc VALUES (?1)",
		"EXPLAIN UPDATE pc SET b = ?1",
		"EXPLAIN DELETE FROM pc WHERE a = ?1",
	}
	for _, q := range queries {
		stmt, err := db.Prepare(q)
		require.NoError(t, err, "prepare %q", q)
		stmt.Close()
	}
}

func TestBattery23_PartialIndexPredicates(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE pi(a INTEGER, b TEXT, c REAL)")
	batteryOK(t, db,
		"CREATE INDEX pi1 ON pi(a) WHERE a > 0",
		"CREATE INDEX pi2 ON pi(b) WHERE b IS NULL",
		"CREATE INDEX pi3 ON pi(a) WHERE a IN (1, 2)",
		"CREATE INDEX pi4 ON pi(a) WHERE a BETWEEN 1 AND 10",
		"CREATE INDEX pi5 ON pi(b) WHERE b LIKE 'x%'",
		"CREATE INDEX pi6 ON pi(a) WHERE (a) > 0",
		"CREATE INDEX pi7 ON pi(a) WHERE CASE WHEN a > 0 THEN 1 END",
		"CREATE INDEX pi8 ON pi(a) WHERE abs(a) > 0",
		"CREATE INDEX pi9 ON pi(a) WHERE a + 1 > 0",
		"CREATE INDEX pi10 ON pi(a) WHERE lower(b) = 'x'",
	)
	// Non-deterministic / subquery / match predicates are rejected by SQLite
	// for partial indexes.
	batteryErr(t, db, "CREATE INDEX pi11 ON pi(a) WHERE random() > 0", "")
	batteryErr(t, db, "CREATE INDEX pi12 ON pi(a) WHERE a IN (SELECT a FROM pi)", "")
	batteryErr(t, db, "CREATE INDEX pi13 ON pi(a) WHERE a = (SELECT a FROM pi)", "")
	batteryErr(t, db, "CREATE INDEX pi14 ON pi(a) WHERE EXISTS (SELECT 1 FROM pi)", "")
	batteryErr(t, db, "CREATE INDEX pi15 ON pi(a) WHERE a IS NOT DISTINCT FROM ?1", "")
}

func TestBattery23_AnalyzeWithoutRowidAndComposite(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wr(a INTEGER, b TEXT, PRIMARY KEY (a, b)) WITHOUT ROWID",
		"CREATE INDEX wr_b ON wr(b)",
		"INSERT INTO wr VALUES (1, 'x'), (2, 'x'), (3, 'y')",
		"CREATE TABLE rt2(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)",
		"CREATE INDEX rt2_bc ON rt2(b, c)",
		"INSERT INTO rt2 VALUES (1, 'x', 10), (2, 'y', 20), (3, 'x', 10)",
		"ANALYZE",
	)
}

func TestBattery23_PragmaVariants(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	batteryDrain(t, db,
		"PRAGMA application_id",
		"PRAGMA schema_version",
		"PRAGMA recursive_triggers",
		"PRAGMA defer_foreign_keys",
		"PRAGMA auto_vacuum",
		"PRAGMA incremental_vacuum",
		"PRAGMA temp_store",
		"PRAGMA mmap_size",
		"PRAGMA soft_heap_limit",
		"PRAGMA hard_heap_limit",
		"PRAGMA threads",
		"PRAGMA trusted_schema",
		"PRAGMA legacy_file_format",
		"PRAGMA writable_schema",
		"PRAGMA query_only",
		"PRAGMA case_sensitive_like",
		"PRAGMA encoding",
		"PRAGMA collation_list",
		"PRAGMA foreign_key_list(t)",
		"PRAGMA index_info(0)",
		"PRAGMA index_xinfo(0)",
	)
	batteryOK(t, db,
		"PRAGMA application_id = 12345",
		"PRAGMA schema_version = 7",
		"PRAGMA recursive_triggers = ON",
		"PRAGMA case_sensitive_like = ON",
	)
}

func TestBattery23_SavepointForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE sp(a INTEGER)")
	batteryOK(t, db,
		"BEGIN",
		"INSERT INTO sp VALUES (0)",
		"SAVEPOINT s1",
		"INSERT INTO sp VALUES (1)",
		"SAVEPOINT s2",
		"INSERT INTO sp VALUES (2)",
		"RELEASE s2",
		"ROLLBACK TO s1",
		"RELEASE s1",
		"COMMIT",
	)
	batteryVal(t, db, "SELECT count(*) FROM sp", int64(1))
	batteryOK(t, db,
		"SAVEPOINT s3",
		"INSERT INTO sp VALUES (3)",
		"ROLLBACK TO s3",
		"RELEASE s3",
	)
	batteryVal(t, db, "SELECT count(*) FROM sp", int64(1))
	batteryOK(t, db, "BEGIN", "SAVEPOINT inner", "ROLLBACK TO inner", "RELEASE inner", "COMMIT")
	batteryErr(t, db, "RELEASE nonexistent", "")
	batteryErr(t, db, "ROLLBACK TO nonexistent", "")
}
