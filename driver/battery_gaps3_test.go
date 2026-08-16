package driver_test

// Gap-closing battery tests (task 52) part 3: targeted branches identified
// from the coverage-gate profile — external sort spill, UPDATE...FROM,
// WITHOUT ROWID replace/delete, ALTER DROP COLUMN, row-value comparisons,
// aggregate ORDER BY, JSON paths/unicode, window JSON groups, recursive
// CTE plan injection, datetime modifiers and trigger expression kinds.

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBattery_ExternalSortSpill forces the Sort operator past its 2 MiB
// in-memory budget so rows flow through the external sorter.
func TestBattery_ExternalSortSpill(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE big(id INTEGER PRIMARY KEY, pad TEXT)")
	tx, err := db.Begin()
	require.NoError(t, err)
	stmt, err := tx.Prepare("INSERT INTO big(id, pad) VALUES (?, ?)")
	require.NoError(t, err)
	const n = 30000
	for i := 1; i <= n; i++ {
		pad := fmt.Sprintf("row-%05d-abcdefghijklmnopqrstuvwxyz", i)
		if _, err := stmt.Exec(i, pad); err != nil {
			stmt.Close()
			tx.Rollback()
			t.Fatal(err)
		}
	}
	stmt.Close()
	require.NoError(t, tx.Commit())
	batteryRows(t, db, "SELECT id FROM big ORDER BY id DESC", n)
	batteryRows(t, db, "SELECT id FROM big ORDER BY pad", n)
	batteryRows(t, db, "SELECT id FROM big ORDER BY id LIMIT 10 OFFSET 100", 10)
}

// TestBattery_UpdateFrom exercises UPDATE ... FROM (SQLite 3.33+).
func TestBattery_UpdateFrom(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE target(id INTEGER PRIMARY KEY, v TEXT, n INTEGER)",
		"CREATE TABLE src(id INTEGER PRIMARY KEY, v TEXT)",
		"INSERT INTO target VALUES (1, 'a', 10), (2, 'b', 20), (3, 'c', 30)",
		"INSERT INTO src VALUES (1, 'A'), (3, 'C')",
		"UPDATE target SET v = src.v FROM src WHERE target.id = src.id",
	)
	batteryVal(t, db, "SELECT v FROM target WHERE id = 1", "A")
	batteryVal(t, db, "SELECT v FROM target WHERE id = 2", "b")
	batteryVal(t, db, "SELECT v FROM target WHERE id = 3", "C")
	batteryOK(t, db,
		"UPDATE target SET n = n + 1 FROM src WHERE target.id = src.id",
	)
	batteryVal(t, db, "SELECT n FROM target WHERE id = 3", int64(31))
	// Multiple FROM tables.
	batteryOK(t, db,
		"CREATE TABLE src2(id INTEGER PRIMARY KEY, m INTEGER)",
		"INSERT INTO src2 VALUES (1, 100), (2, 200)",
		"UPDATE target SET n = n + src2.m FROM src, src2 WHERE target.id = src.id AND target.id = src2.id",
	)
	batteryVal(t, db, "SELECT n FROM target WHERE id = 1", int64(111))
	batteryVal(t, db, "SELECT n FROM target WHERE id = 2", int64(20))
}

// TestBattery_WithoutRowIDReplace covers WITHOUT ROWID PK delete and
// secondary-unique REPLACE delete paths.
func TestBattery_WithoutRowIDReplace(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wr(a TEXT PRIMARY KEY, b INTEGER, c TEXT) WITHOUT ROWID",
		"INSERT INTO wr VALUES ('x', 1, 'one'), ('y', 2, 'two')",
		"DELETE FROM wr WHERE a = 'x'",
	)
	batteryRows(t, db, "SELECT a FROM wr", 1)
	batteryOK(t, db,
		"INSERT OR REPLACE INTO wr VALUES ('y', 20, 'twenty')",
	)
	batteryVal(t, db, "SELECT b FROM wr WHERE a = 'y'", int64(20))
	// Secondary unique index REPLACE fallback.
	batteryOK(t, db,
		"CREATE TABLE wr2(a TEXT PRIMARY KEY, b INTEGER UNIQUE) WITHOUT ROWID",
		"INSERT INTO wr2 VALUES ('p', 10), ('q', 20)",
		"INSERT OR REPLACE INTO wr2 VALUES ('r', 10)",
	)
	batteryRows(t, db, "SELECT a FROM wr2", 2)
	batteryVal(t, db, "SELECT a FROM wr2 WHERE b = 10", "r")
}

// TestBattery_AlterDropColumnGaps covers ALTER TABLE DROP COLUMN paths that
// rewrite column lists: generated columns, FK children and WITH ORDINALS.
func TestBattery_AlterDropColumnGaps(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE gen3(a INTEGER, b INTEGER AS (a * 2) STORED, c TEXT)",
		"INSERT INTO gen3(a, c) VALUES (3, 'x'), (5, 'y')",
		"ALTER TABLE gen3 DROP COLUMN b",
		"INSERT INTO gen3(a, c) VALUES (7, 'z')",
	)
	batteryRows(t, db, "SELECT a FROM gen3", 3)
	// DROP a generated column that depends on another, then check inserts.
	batteryOK(t, db,
		"CREATE TABLE gen4(a INTEGER, b INTEGER AS (a + 1) VIRTUAL, c INTEGER AS (b * 2) VIRTUAL)",
		"INSERT INTO gen4(a) VALUES (1)",
		"ALTER TABLE gen4 DROP COLUMN c",
		"INSERT INTO gen4(a) VALUES (2)",
	)
	batteryVal(t, db, "SELECT b FROM gen4 WHERE a = 2", int64(3))
	// DROP COLUMN on a table referenced by an FK child triggers a child rewrite.
	batteryOK(t, db,
		"PRAGMA foreign_keys=ON",
		"CREATE TABLE fkp(id INTEGER PRIMARY KEY, keep TEXT, dropme INTEGER)",
		"INSERT INTO fkp VALUES (1, 'k', 9)",
		"CREATE TABLE fkc(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES fkp(id), extra TEXT)",
		"ALTER TABLE fkp DROP COLUMN dropme",
		"INSERT INTO fkc VALUES (10, 1, 'e')",
	)
	batteryVal(t, db, "SELECT keep FROM fkp WHERE id = 1", "k")
}

// TestBattery_RowValueComparisons exercises row-value expression forms.
func TestBattery_RowValueComparisons(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT (1, 2) = (1, 2)", int64(1))
	batteryVal(t, db, "SELECT (1, 2) = (1, 3)", int64(0))
	batteryVal(t, db, "SELECT (1, 2) < (1, 3)", int64(1))
	batteryVal(t, db, "SELECT (1, 2) <= (1, 2)", int64(1))
	batteryVal(t, db, "SELECT (2, 1) > (1, 9)", int64(1))
	batteryVal(t, db, "SELECT (1, 2) >= (1, 3)", int64(0))
	batteryVal(t, db, "SELECT (1, 2) <> (1, 3)", int64(1))
	batteryVal(t, db, "SELECT (1, NULL) IS (1, NULL)", int64(1))
	batteryVal(t, db, "SELECT (1, NULL) IS (1, 2)", int64(0))
	batteryVal(t, db, "SELECT (1, NULL) < (1, 2)", nil)
	batteryOK(t, db,
		"CREATE TABLE rv(a INTEGER, b INTEGER)",
		"INSERT INTO rv VALUES (1, 2), (2, 1), (1, 3)",
	)
	batteryRows(t, db, "SELECT a FROM rv WHERE (a, b) = (1, 2)", 1)
	batteryRows(t, db, "SELECT a FROM rv WHERE (a, b) IN ((1, 2), (2, 1))", 2)
}

// TestBattery_GroupConcatOrderBy covers group_concat with ORDER BY keys and
// DISTINCT aggregation with ordered concat.
func TestBattery_GroupConcatOrderBy(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE gc(k INTEGER, v TEXT, ord INTEGER)",
		"INSERT INTO gc VALUES (1, 'b', 2), (1, 'a', 1), (1, 'c', 3), (2, 'z', 1), (2, 'y', 2)",
	)
	batteryVal(t, db, "SELECT group_concat(v ORDER BY ord) FROM gc WHERE k = 1", "a,b,c")
	batteryVal(t, db, "SELECT group_concat(v ORDER BY ord DESC, ',') FROM gc WHERE k = 2", "y,z")
	batteryVal(t, db, "SELECT group_concat(DISTINCT v ORDER BY ord) FROM gc", "a,z,b,y,c")
	batteryVal(t, db, "SELECT group_concat(v, '|') FROM gc WHERE k = 2", "z|y")
}

// TestBattery_JsonUnicodeAndPaths covers JSON5 whitespace/comment parsing and
// json_set/json_remove from-end and append paths.
func TestBattery_JsonUnicodeAndPaths(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT json_extract('{a: 1, /* c */ b: 2}', '$.b')", int64(2))
	batteryVal(t, db, "SELECT json_extract('{a: [1, 2, 3,]}', '$.a[2]')", int64(3))
	batteryVal(t, db, "SELECT json_extract('{\"a\": 1, // line\n \"b\": 2}', '$.b')", int64(2))
	batteryVal(t, db, `SELECT json_set('[1,2,3]', '$[#-1]', 9)`, "[1,2,9]")
	batteryVal(t, db, `SELECT json_set('[]', '$[#]', 7)`, "[7]")
	batteryVal(t, db, `SELECT json_remove('[1,2,3]', '$[#-1]')`, "[1,2]")
	batteryVal(t, db, `SELECT json_set('[1,2]', '$[#]', json_object('k', 1))`, `[1,2,{"k":1}]`)
}

// TestBattery_WindowJsonGroups covers json_group_array/json_group_object
// as window functions.
func TestBattery_WindowJsonGroups(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE wj(x INTEGER, y TEXT)")
	batteryOK(t, db, "INSERT INTO wj VALUES (1, 'a'), (2, 'b'), (3, 'c')")
	batteryVal(t, db, "SELECT json_group_array(x) OVER () FROM wj", "[1,2,3]")
	batteryVal(t, db, "SELECT json_group_object(y, x) OVER () FROM wj", `{"a":1,"b":2,"c":3}`)
}

// TestBattery_RecursiveCtePlanInjection exercises injectIntoPlan through
// several operator shapes in recursive CTEs.
func TestBattery_RecursiveCtePlanInjection(t *testing.T) {
	db := batteryDB(t)
	batteryRows(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 4) SELECT x FROM t ORDER BY x", 4)
	batteryVal(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 4) SELECT sum(x) FROM t", int64(10))
	batteryVal(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 4) SELECT count(DISTINCT x) FROM t", int64(4))
	batteryRows(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 4) SELECT x FROM t LIMIT 2", 2)
	batteryRows(t, db, "WITH RECURSIVE t(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM t WHERE x < 4) SELECT x FROM t UNION ALL SELECT 9", 5)
}

// TestBattery_DateTimeModifiers covers the +/- YYYY-MM-DD modifier form.
func TestBattery_DateTimeModifiers(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT date('2020-01-31', '+0001-02-03')", "2021-04-03")
	batteryVal(t, db, "SELECT date('2020-06-15', '-0001-01-01')", "2019-05-14")
	batteryVal(t, db, "SELECT datetime('2020-01-01 12:00:00', '+0001-00-00 02:00:00')", "2021-01-01 14:00:00")
}

// TestBattery_TriggerExprKinds covers trigger body expression cloning for
// CASE, IN-list, IS NULL, IS DISTINCT FROM, BETWEEN and LIKE.
func TestBattery_TriggerExprKinds(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE te_src(a INTEGER, b TEXT)",
		"CREATE TABLE te_log(x INTEGER, y TEXT)",
		"CREATE TRIGGER te_trg AFTER INSERT ON te_src WHEN NEW.a BETWEEN 1 AND 10 AND NEW.b LIKE 'x%' AND NEW.a IN (1,2,3) AND NEW.a IS NOT NULL AND NEW.a IS DISTINCT FROM 5 AND CASE WHEN NEW.a = 2 THEN 1 ELSE 0 END BEGIN INSERT INTO te_log VALUES (NEW.a, upper(NEW.b)); END",
		"INSERT INTO te_src VALUES (2, 'xy')",
		"INSERT INTO te_src VALUES (4, 'no')",
	)
	batteryRows(t, db, "SELECT x FROM te_log", 1)
	batteryVal(t, db, "SELECT y FROM te_log", "XY")
}

// TestBattery_WithoutRowIDAutoIndex creates a WITHOUT ROWID table with a
// UNIQUE constraint so createAutoIndex populates an implicit index from an
// existing WITHOUT ROWID table.
func TestBattery_WithoutRowIDAutoIndex(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wri(a TEXT PRIMARY KEY, b INTEGER UNIQUE) WITHOUT ROWID",
		"INSERT INTO wri VALUES ('p', 1), ('q', 2)",
		"INSERT INTO wri VALUES ('r', 3)",
	)
	batteryVal(t, db, "SELECT b FROM wri WHERE a = 'q'", int64(2))
	batteryErr(t, db, "INSERT INTO wri VALUES ('s', 1)", "UNIQUE")
}
