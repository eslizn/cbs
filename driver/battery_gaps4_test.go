package driver_test

// Gap-closing battery tests (task 52) part 4: printf variants, scalar
// min/max, UPSERT EXCLUDED, ATTACH/DETACH, EXPLAIN, partial indexes on
// WITHOUT ROWID tables, generated-column edge checks, JSONB functions,
// datetime timezones, page-free deletes and deeper recursive-CTE shapes.

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBattery_PrintfVariants covers the remaining printf format branches.
func TestBattery_PrintfVariants(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, `SELECT printf('%Q', 'a"b')`, `'a"b'`)
	batteryVal(t, db, `SELECT printf('%q', 'x''y')`, "x''y")
	batteryVal(t, db, `SELECT printf('%f', 1e999)`, "Inf")
	batteryVal(t, db, `SELECT printf('%020.2f', 3.14159)`, "00000000000000003.14")
	batteryVal(t, db, `SELECT printf('%d', 3.7)`, "3")
	batteryVal(t, db, `SELECT printf('%c', 65)`, "6")
	batteryVal(t, db, `SELECT printf('%x', 255)`, "ff")
	batteryVal(t, db, `SELECT printf('%s', x'4142')`, "AB")
	batteryVal(t, db, `SELECT printf('%e', 1234.5)`, "1.234500e+03")
	batteryVal(t, db, `SELECT printf('%g', 0.0001)`, "0.0001")
	batteryVal(t, db, `SELECT printf('%-5s|', 'ab')`, "ab   |")
	batteryVal(t, db, `SELECT printf('%5.2s', 'abcdef')`, "   ab")
	batteryVal(t, db, `SELECT printf('%#x', 255)`, "0xff")
}

// TestBattery_ScalarMinMax covers the scalar min/max multi-arg form.
func TestBattery_ScalarMinMax(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT min(3, 1, 2)", int64(1))
	batteryVal(t, db, "SELECT max(3, 1, 2)", int64(3))
	batteryVal(t, db, "SELECT max('a', 'c')", "c")
	batteryVal(t, db, "SELECT min(NULL, 1)", nil)
	batteryVal(t, db, "SELECT max(1, 2, NULL)", nil)
	batteryVal(t, db, "SELECT min(2.5, 1)", int64(1))
}

// TestBattery_UpsertExcluded covers UPSERT ... DO UPDATE SET x = excluded.x.
func TestBattery_UpsertExcluded(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE up(id INTEGER PRIMARY KEY, v TEXT, n INTEGER)",
		"INSERT INTO up VALUES (1, 'a', 10)",
		"INSERT INTO up VALUES (1, 'b', 20) ON CONFLICT(id) DO UPDATE SET v = excluded.v, n = up.n + excluded.n",
	)
	batteryVal(t, db, "SELECT v FROM up WHERE id = 1", "b")
	batteryVal(t, db, "SELECT n FROM up WHERE id = 1", int64(30))
	batteryOK(t, db,
		"INSERT INTO up VALUES (2, 'c', 5) ON CONFLICT(id) DO UPDATE SET v = excluded.v",
		"INSERT INTO up VALUES (1, 'x', 1) ON CONFLICT(id) DO NOTHING",
	)
	batteryVal(t, db, "SELECT v FROM up WHERE id = 2", "c")
	batteryVal(t, db, "SELECT v FROM up WHERE id = 1", "b")
}

// TestBattery_AttachDetach covers ATTACH/DETACH on plain file databases.
func TestBattery_AttachDetach(t *testing.T) {
	db := batteryDB(t)
	aux := filepath.Join(t.TempDir(), "aux.db")
	other, err := sql.Open("sqlite", aux+"?mode=rwc")
	require.NoError(t, err)
	require.NoError(t, other.Ping())
	_, err = other.Exec("CREATE TABLE aux_t(id INTEGER PRIMARY KEY, v TEXT)")
	require.NoError(t, err)
	_, err = other.Exec("INSERT INTO aux_t VALUES (10, 'aux')")
	require.NoError(t, err)
	require.NoError(t, other.Close())

	batteryOK(t, db,
		"CREATE TABLE main_t(id INTEGER PRIMARY KEY, v TEXT)",
		"INSERT INTO main_t VALUES (1, 'main')",
		fmt.Sprintf("ATTACH DATABASE '%s' AS aux", aux),
	)
	batteryRows(t, db, "SELECT v FROM aux.aux_t", 1)
	batteryRows(t, db, "SELECT main_t.v, aux.aux_t.v FROM main_t, aux.aux_t", 1)
	batteryOK(t, db, "DETACH DATABASE aux")
	batteryErr(t, db, "SELECT * FROM aux.aux_t", "table not found")
}

// TestBattery_ExplainPaths covers EXPLAIN and EXPLAIN QUERY PLAN.
func TestBattery_ExplainPaths(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE ex(a INTEGER, b TEXT)",
		"INSERT INTO ex VALUES (1, 'x'), (2, 'y')",
	)
	batteryDrain(t, db,
		"EXPLAIN QUERY PLAN SELECT a FROM ex WHERE b = 'x'",
		"EXPLAIN SELECT a FROM ex",
		"EXPLAIN INSERT INTO ex VALUES (3, 'z')",
		"EXPLAIN QUERY PLAN SELECT a FROM ex ORDER BY a",
		"EXPLAIN QUERY PLAN SELECT ex.a FROM ex, ex AS e2 WHERE ex.a = e2.a",
	)
}

// TestBattery_PartialIndexWithoutRowID covers CREATE INDEX ... WHERE on a
// WITHOUT ROWID table (populating a partial index from existing rows).
func TestBattery_PartialIndexWithoutRowID(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE pwr(a TEXT PRIMARY KEY, b INTEGER, c TEXT) WITHOUT ROWID",
		"INSERT INTO pwr VALUES ('p', 1, 'x'), ('q', 5, 'y'), ('r', 2, 'z')",
		"CREATE INDEX pwr_b ON pwr(b) WHERE b > 2",
	)
	batteryRows(t, db, "SELECT a FROM pwr WHERE b > 2", 1)
	batteryOK(t, db,
		"CREATE INDEX pwr_c ON pwr(c) WHERE c != 'x'",
		"INSERT INTO pwr VALUES ('s', 3, 'w')",
	)
	batteryRows(t, db, "SELECT a FROM pwr WHERE c = 'w'", 1)
}

// TestBattery_GeneratedColumnEdges covers deterministic/hidden-rowid checks
// and generated dependencies during ALTER.
func TestBattery_GeneratedColumnEdges(t *testing.T) {
	db := batteryDB(t)
	batteryErr(t, db, "CREATE TABLE g1(a INTEGER, b AS (random()))", "non-deterministic")
	batteryErr(t, db, "CREATE TABLE g1(a INTEGER, b AS (now()))", "non-deterministic")
	batteryErr(t, db, "CREATE TABLE g2(a INTEGER, b AS (rowid) STORED)", "rowid")
	batteryOK(t, db,
		"CREATE TABLE g3(a INTEGER, b INTEGER AS (a + 1) STORED, c INTEGER AS (b * 2) VIRTUAL)",
		"INSERT INTO g3(a) VALUES (4)",
		"ALTER TABLE g3 RENAME COLUMN a TO a2",
		"INSERT INTO g3(a2) VALUES (5)",
	)
	batteryVal(t, db, "SELECT c FROM g3 WHERE a2 = 5", int64(12))
	batteryOK(t, db,
		"CREATE TABLE gwr(a TEXT PRIMARY KEY, b INTEGER, c TEXT) WITHOUT ROWID",
		"INSERT INTO gwr VALUES ('x', 1, 'one'), ('y', 2, 'two')",
		"ALTER TABLE gwr DROP COLUMN c",
		"INSERT INTO gwr(a, b) VALUES ('z', 3)",
	)
	batteryRows(t, db, "SELECT a FROM gwr", 3)
}

// TestBattery_JsonbFunctions covers jsonb()/jsonb_extract()/json() and
// json_extract with exponents and escapes.
func TestBattery_JsonbFunctions(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, `SELECT json_extract('{"a":1.5e3}', '$.a')`, 1500.0)
	batteryVal(t, db, `SELECT json_extract('{"a":-2e-2}', '$.a')`, -0.02)
	batteryVal(t, db, `SELECT json_extract('{"s":"\u0041\u00e9"}', '$.s')`, "Aé")
	batteryVal(t, db, `SELECT json_type('1.5e3')`, "real")
	batteryDrain(t, db,
		`SELECT jsonb('{"a":[1,2]}')`,
		`SELECT jsonb_extract('{"a":[1,2]}', '$.a[1]')`,
		`SELECT json(jsonb('{"a":1}'))`,
		`SELECT jsonb_type('{"a":1}', '$.a')`,
		`SELECT jsonb_array_length('{"a":[1,2,3]}', '$.a')`,
		`SELECT jsonb_valid('{"a":1}')`,
		`SELECT jsonb_patch('{"a":1}', '{"b":2}')`,
	)
	batteryVal(t, db, `SELECT json_remove('{"a":1,"b":2}', '$.a')`, `{"b":2}`)
	batteryVal(t, db, `SELECT json_set('[1,2]', '$[#]', 3)`, "[1,2,3]")
	batteryVal(t, db, `SELECT json_set('[1,[2]]', '$[1][#]', 9)`, "[1,[2,9]]")
}

// TestBattery_DateTimeTimezone covers timezone suffixes and localtime.
func TestBattery_DateTimeTimezone(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT datetime('2020-01-01T12:00:00+05:00')", "2020-01-01 07:00:00")
	batteryVal(t, db, "SELECT datetime('2020-01-01T12:00:00Z')", "2020-01-01 12:00:00")
	batteryVal(t, db, "SELECT date('2020-01-01', 'localtime')", "2020-01-01")
	batteryVal(t, db, "SELECT strftime('%s', '2020-01-01 00:00:00')", "1577836800")
	batteryVal(t, db, "SELECT julianday('2020-01-01')", 2458849.5)
}

// TestBattery_DeletePageFree deletes most rows of a large table so leaf
// pages are freed and the page-collection path runs.
func TestBattery_DeletePageFree(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE df(id INTEGER PRIMARY KEY, v TEXT)")
	tx, err := db.Begin()
	require.NoError(t, err)
	stmt, err := tx.Prepare("INSERT INTO df(id, v) VALUES (?, ?)")
	require.NoError(t, err)
	for i := 1; i <= 20000; i++ {
		if _, err := stmt.Exec(i, fmt.Sprintf("val-%d", i)); err != nil {
			stmt.Close()
			tx.Rollback()
			t.Fatal(err)
		}
	}
	stmt.Close()
	require.NoError(t, tx.Commit())
	_, err = db.Exec("DELETE FROM df WHERE id <= 19000")
	require.NoError(t, err)
	batteryRows(t, db, "SELECT id FROM df", 1000)
}

// TestBattery_RecursiveCteDeep shapes exercises injectIntoPlan through
// Sort, HashAggregate, Limit, Distinct, UnionAll and NestedLoopJoin.
func TestBattery_RecursiveCteDeep(t *testing.T) {
	db := batteryDB(t)
	batteryRows(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 5) SELECT x FROM t ORDER BY x DESC LIMIT 2", 2)
	batteryVal(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 5) SELECT count(*) FROM t", int64(5))
	batteryVal(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 5) SELECT group_concat(x) FROM t", "1,2,3,4,5")
	batteryRows(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 5) SELECT DISTINCT x FROM t", 5)
	batteryRows(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 5) SELECT x FROM t, (SELECT 9 AS y)", 5)
	batteryRows(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 5) SELECT x FROM t UNION ALL SELECT 9", 6)
	batteryRows(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 5) SELECT x FROM t WHERE x > 2", 3)
}
