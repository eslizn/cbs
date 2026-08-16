package driver_test

// Gap-closing battery tests (task 52) part 25: vtab commands and
// insert-select rowid forms, EXPLAIN variants, window-over-aggregate
// expression shapes, ATTACH/DETACH error paths, instead-of triggers and
// FTS5 aux functions.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBattery25_VtabCommands(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE src(id INTEGER PRIMARY KEY, title TEXT, body TEXT)",
		"INSERT INTO src VALUES (1, 'alpha', 'beta gamma'), (2, 'delta', 'epsilon zeta')",
		"CREATE VIRTUAL TABLE ft USING fts5(title, body)",
		"INSERT INTO ft(title, body) SELECT title, body FROM src",
		"INSERT INTO ft(rowid, title, body) SELECT id + 100, title, body FROM src",
	)
	batteryOK(t, db,
		"INSERT INTO ft(ft) VALUES('optimize')",
		"INSERT INTO ft(ft) VALUES('integrity-check')",
		"INSERT INTO ft(ft) VALUES('rebuild')",
	)
	batteryVal(t, db, "SELECT count(*) FROM ft", int64(4))
	batteryDrain(t, db,
		"SELECT rowid, title FROM ft WHERE ft MATCH 'alpha OR delta' ORDER BY rowid",
		"SELECT rowid, bm25(ft) FROM ft ORDER BY rowid",
		"SELECT rowid, highlight(ft, 0, '[', ']') FROM ft WHERE ft MATCH 'beta'",
		"SELECT rowid, snippet(ft, 1, '<', '>', '...', 8) FROM ft WHERE ft MATCH 'gamma'",
	)
}

func TestBattery25_ExplainVariants(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE INDEX t_b ON t(b)",
		"INSERT INTO t VALUES (1, 'x'), (2, 'y')",
		"CREATE TABLE u(c INTEGER, d INTEGER)",
		"INSERT INTO u VALUES (10, 100), (20, 200)",
	)
	batteryDrain(t, db,
		"EXPLAIN SELECT * FROM t",
		"EXPLAIN QUERY PLAN SELECT * FROM t WHERE b = 'x'",
		"EXPLAIN QUERY PLAN SELECT * FROM t UNION ALL SELECT * FROM t",
		"EXPLAIN QUERY PLAN SELECT * FROM t INTERSECT SELECT * FROM t",
		"EXPLAIN QUERY PLAN SELECT * FROM t EXCEPT SELECT * FROM t",
		"EXPLAIN QUERY PLAN INSERT INTO t SELECT a, b FROM t",
		"EXPLAIN QUERY PLAN INSERT INTO t VALUES (3, 'z')",
		"EXPLAIN QUERY PLAN UPDATE t SET b = 'q' WHERE a = 1",
		"EXPLAIN QUERY PLAN DELETE FROM t WHERE a = 1",
		"EXPLAIN QUERY PLAN SELECT t.a, u.c FROM t JOIN u ON t.a = u.c",
		"EXPLAIN QUERY PLAN SELECT t.a FROM t LEFT JOIN u ON t.a = u.c WHERE u.c IS NULL",
		"EXPLAIN QUERY PLAN SELECT * FROM (SELECT a FROM t)",
		"EXPLAIN QUERY PLAN WITH x AS (SELECT a FROM t) SELECT * FROM x",
		"EXPLAIN UPDATE t SET b = 'q'",
		"EXPLAIN DELETE FROM t",
		"EXPLAIN INSERT INTO t SELECT a, b FROM t",
		"EXPLAIN CREATE TABLE z(q INTEGER)",
	)
}

func TestBattery25_OverAggShapes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER, b INTEGER, c TEXT)",
		"INSERT INTO t VALUES (1, 10, 'x'), (2, 20, 'y'), (1, 30, 'z'), (NULL, 40, 'w'), (2, NULL, 'v')",
	)
	batteryDrain(t, db,
		"SELECT sum(b) FROM t GROUP BY a HAVING (sum(b) > 0)",
		"SELECT a, min(b, 5) FROM t GROUP BY a",
		"SELECT a, max(b, 5) FROM t GROUP BY a ORDER BY min(b, 5)",
		"SELECT a FROM t GROUP BY a HAVING min(b, 0) IS NULL",
		"SELECT a, count(*) FROM t GROUP BY a HAVING count(*) >= 1 ORDER BY count(*) DESC",
		"SELECT a, sum(b) OVER (PARTITION BY a ORDER BY b) FROM t",
		"SELECT a, b, row_number() OVER (PARTITION BY a ORDER BY b) FROM t",
		"SELECT a, rank() OVER (ORDER BY b) FROM t",
		"SELECT a, b, lag(b) OVER (ORDER BY a) FROM t",
		"SELECT a, b, lead(b, 2) OVER (ORDER BY a) FROM t",
	)
}

func TestBattery25_AttachDetachErrors(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(a INTEGER)")
	batteryErr(t, db, "ATTACH DATABASE ':memory:' AS main", "main is already")
	batteryErr(t, db, "ATTACH DATABASE ':memory:' AS temp", "temp is already")
	aux := filepath.Join(t.TempDir(), "aux3.db")
	batteryOK(t, db, "ATTACH DATABASE '"+aux+"' AS aux3")
	batteryErr(t, db, "ATTACH DATABASE '"+aux+"' AS aux3", "already in use")
	// A non-empty file too small for a header is not a database.
	small := filepath.Join(t.TempDir(), "small.db")
	require.NoError(t, os.WriteFile(small, []byte("not a database"), 0o644))
	batteryErr(t, db, "ATTACH DATABASE '"+small+"' AS bad", "")
	batteryErr(t, db, "DETACH DATABASE missing", "")
	batteryOK(t, db, "DETACH DATABASE aux3")
}

func TestBattery25_InsteadOfTriggers(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE base(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE VIEW v AS SELECT a, b FROM base",
		"CREATE TRIGGER trg_ins INSTEAD OF INSERT ON v BEGIN INSERT INTO base VALUES (new.a, new.b); END",
		"CREATE TRIGGER trg_upd INSTEAD OF UPDATE ON v BEGIN UPDATE base SET b = new.b WHERE a = old.a; END",
		"CREATE TRIGGER trg_del INSTEAD OF DELETE ON v BEGIN DELETE FROM base WHERE a = old.a; END",
		"INSERT INTO v VALUES (1, 'one')",
		"INSERT INTO v VALUES (2, 'two')",
		"UPDATE v SET b = 'ONE' WHERE a = 1",
		"DELETE FROM v WHERE a = 2",
	)
	batteryVal(t, db, "SELECT count(*) FROM base", int64(1))
	batteryVal(t, db, "SELECT b FROM base WHERE a = 1", "ONE")
}

func TestBattery25_AnalyzeAndReindex(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER, b TEXT, c REAL)",
		"CREATE INDEX t_b ON t(b)",
		"CREATE INDEX t_ab ON t(a, b)",
		"INSERT INTO t VALUES (1, 'x', 1.5), (2, 'y', 2.5), (3, 'x', 3.5)",
		"ANALYZE",
		"ANALYZE t",
		"ANALYZE t_b",
		"REINDEX",
		"REINDEX t",
	)
}
