// Gap-closing battery tests (task 53) part 41: WITHOUT ROWID conflict
// paths, AUTOINCREMENT sequence writes, INSERT OR REPLACE, CREATE TABLE
// AS SELECT + implicit auto-indexes, VACUUM INTO/REINDEX, ANALYZE on
// empty tables, EXISTS/IN subquery planning, window aggregates, vtab
// insert edges and PRAGMA query paths.

package driver_test

import (
	"testing"
)

// TestBattery41_WithoutRowIDConflict drives WITHOUT ROWID insert/update/
// delete through OR IGNORE / OR REPLACE / index maintenance / triggers /
// generated columns / defaults / STRICT.
func TestBattery41_WithoutRowIDConflict(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE w1(a INTEGER PRIMARY KEY, b TEXT NOT NULL DEFAULT 'd', c INTEGER GENERATED ALWAYS AS (a * 10) STORED) WITHOUT ROWID",
		"CREATE UNIQUE INDEX w1_b ON w1(b)",
		"INSERT INTO w1(a, b) VALUES (1, 'x')",
		"INSERT INTO w1(a) VALUES (2)",
		"INSERT INTO w1(a, b) VALUES (3, 'y'), (4, 'z')",
		"INSERT OR IGNORE INTO w1(a, b) VALUES (1, 'dup')",
		"INSERT OR REPLACE INTO w1(a, b) VALUES (4, 'z2')",
		"INSERT OR IGNORE INTO w1(a, b) VALUES (5, 'y')",
		"UPDATE w1 SET b = 'x2' WHERE a = 1",
		"UPDATE OR REPLACE w1 SET a = 6 WHERE b = 'z2'",
		"UPDATE OR IGNORE w1 SET b = 'y' WHERE a = 2",
		"DELETE FROM w1 WHERE a = 3",
	)
	batteryVal(t, db, "SELECT count(*) FROM w1", int64(3))
	batteryVal(t, db, "SELECT b FROM w1 WHERE a = 6", "z2")
	batteryVal(t, db, "SELECT c FROM w1 WHERE a = 6", int64(60))

	batteryOK(t, db,
		"CREATE TABLE wlog(id INTEGER PRIMARY KEY, ev TEXT) WITHOUT ROWID",
		"CREATE TRIGGER w_trg AFTER DELETE ON w1 BEGIN INSERT INTO wlog VALUES (1, 'd'); END",
		"CREATE TRIGGER w_ins AFTER INSERT ON w1 BEGIN INSERT INTO wlog VALUES (2, 'i'); END",
		"DELETE FROM w1 WHERE a = 2",
		"INSERT INTO w1(a, b) VALUES (7, 'w')",
	)
	batteryVal(t, db, "SELECT count(*) FROM wlog", int64(2))

	batteryOK(t, db,
		"CREATE TABLE wst(a INTEGER PRIMARY KEY, b TEXT) STRICT WITHOUT ROWID",
		"INSERT INTO wst VALUES (1, 'p')",
	)
	batteryErr(t, db, "INSERT INTO wst VALUES (2, x'01')", "cannot store")
	batteryErr(t, db, "UPDATE w1 SET c = 5 WHERE a = 1", "generated")
	batteryErr(t, db, "INSERT INTO w1(a, c) VALUES (8, 5)", "generated")
	batteryErr(t, db, "INSERT INTO w1(a, b) VALUES (NULL, 'n')", "NOT NULL constraint failed")
}

// TestBattery41_InsertReplaceAutoincrement drives INSERT OR REPLACE
// (deleteRowsForReplace), ON CONFLICT DO UPDATE upserts and AUTOINCREMENT
// sqlite_sequence maintenance.
func TestBattery41_InsertReplaceAutoincrement(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t2(a INTEGER PRIMARY KEY, b TEXT, c INTEGER GENERATED ALWAYS AS (a * 2) STORED)",
		"INSERT INTO t2(a, b) VALUES (1, 'x'), (2, 'y')",
		"INSERT OR REPLACE INTO t2(a, b) VALUES (2, 'z')",
		"INSERT INTO t2(a, b) VALUES (1, 'x') ON CONFLICT(a) DO UPDATE SET b = 'u'",
		"INSERT INTO t2(a, b) VALUES (3, 'q') ON CONFLICT(a) DO UPDATE SET b = excluded.b",
		"CREATE UNIQUE INDEX t2_b ON t2(b)",
		"INSERT OR REPLACE INTO t2(a, b) VALUES (4, 'q')",
		"INSERT OR IGNORE INTO t2(a, b) VALUES (5, 'u')",
	)
	batteryVal(t, db, "SELECT count(*) FROM t2", int64(3))
	batteryVal(t, db, "SELECT b FROM t2 WHERE a = 1", "u")
	batteryVal(t, db, "SELECT c FROM t2 WHERE a = 2", int64(4))

	batteryOK(t, db,
		"CREATE TABLE ai(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT)",
		"INSERT INTO ai(v) VALUES ('a'), ('b')",
		"INSERT INTO ai(id, v) VALUES (100, 'c')",
		"DELETE FROM ai WHERE id = 100",
		"INSERT INTO ai(v) VALUES ('d')",
	)
	batteryVal(t, db, "SELECT seq FROM sqlite_sequence WHERE name = 'ai'", int64(101))
	batteryVal(t, db, "SELECT count(*) FROM ai", int64(3))

	batteryOK(t, db,
		"CREATE TABLE gd(a INTEGER PRIMARY KEY, b TEXT DEFAULT 'dv', c INTEGER GENERATED ALWAYS AS (length(b)) STORED)",
		"INSERT INTO gd(a) VALUES (1)",
		"INSERT INTO gd(b) VALUES ('hello')",
		"UPDATE gd SET b = 'world' WHERE a = 2",
	)
	batteryVal(t, db, "SELECT c FROM gd WHERE a = 2", int64(5))
	batteryVal(t, db, "SELECT c FROM gd WHERE a = 1", int64(2))
}

// TestBattery41_CreateTableVariants covers CREATE TABLE IF NOT EXISTS on
// an existing table, CREATE TABLE AS SELECT row copying and implicit
// auto-indexes (createAutoIndex) for table constraints.
func TestBattery41_CreateTableVariants(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE src(a INTEGER, b TEXT)",
		"INSERT INTO src VALUES (1, 'x'), (2, 'y'), (3, 'z')",
		"CREATE TABLE ct AS SELECT a, b FROM src",
		"CREATE TABLE IF NOT EXISTS ct(a INTEGER)",
		"CREATE TABLE ct2(a INTEGER, b TEXT, UNIQUE(b))",
		"INSERT INTO ct2 SELECT a, b FROM src",
	)
	batteryVal(t, db, "SELECT count(*) FROM ct", int64(3))
	batteryVal(t, db, "SELECT count(*) FROM ct2", int64(3))
	batteryErr(t, db, "INSERT INTO ct2(b) VALUES ('x')", "UNIQUE constraint failed")
}

// TestBattery41_AnalyzeEmptyTables drives ANALYZE over empty tables and
// empty indexes (tableRowCount / indexStatString edge branches).
func TestBattery41_AnalyzeEmptyTables(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE full_t(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE INDEX full_b ON full_t(b)",
		"INSERT INTO full_t VALUES (1, 'a'), (2, 'bb'), (3, 'ccc')",
		"CREATE TABLE empty_t(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE INDEX empty_b ON empty_t(b)",
		"CREATE TABLE wr_t(a INTEGER PRIMARY KEY, b TEXT) WITHOUT ROWID",
		"CREATE INDEX wr_b ON wr_t(b)",
		"INSERT INTO wr_t VALUES (1, 'w')",
		"ANALYZE",
		"ANALYZE full_t",
		"ANALYZE full_b",
	)
	batteryVal(t, db, "SELECT count(*) FROM sqlite_stat1", int64(3))
}

// TestBattery41_ExistsInSubquery drives EXISTS / IN subqueries in WHERE,
// HAVING and expression positions (walkPrepareExists / subquery planning).
func TestBattery41_ExistsInSubquery(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE p(a INTEGER, b TEXT)",
		"INSERT INTO p VALUES (1, 'x'), (2, 'y'), (3, 'z')",
		"CREATE TABLE c(a INTEGER, p_id INTEGER)",
		"INSERT INTO c VALUES (1, 1), (2, 1), (3, 3)",
	)
	batteryVal(t, db, "SELECT count(*) FROM p WHERE EXISTS (SELECT 1 FROM c WHERE c.p_id = p.a)", int64(2))
	batteryVal(t, db, "SELECT count(*) FROM p WHERE NOT EXISTS (SELECT 1 FROM c WHERE c.p_id = p.a)", int64(1))
	batteryVal(t, db, "SELECT count(*) FROM p WHERE a IN (SELECT p_id FROM c)", int64(2))
	batteryVal(t, db, "SELECT count(*) FROM p WHERE a NOT IN (SELECT p_id FROM c)", int64(1))
	batteryVal(t, db, "SELECT count(*) FROM p WHERE a IN (1, 2)", int64(2))
	batteryVal(t, db, "SELECT count(*) FROM p WHERE a IN (SELECT p_id FROM c WHERE p_id > 1)", int64(1))
	batteryVal(t, db, "SELECT count(*) FROM (SELECT sum(a) AS s FROM p WHERE EXISTS (SELECT 1 FROM c) GROUP BY b HAVING EXISTS (SELECT 1 FROM c LIMIT 1))", int64(3))
	batteryVal(t, db, "SELECT (SELECT max(a) FROM p) + 1", int64(4))
}

// TestBattery41_WindowOverAgg drives window functions whose OVER clauses
// carry aggregates and partition/order shapes (compileOverAgg edges).
func TestBattery41_WindowOverAgg(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE s(g TEXT, v INTEGER)",
		"INSERT INTO s VALUES ('a', 1), ('a', 2), ('b', 3), ('b', 4), ('b', 5)",
	)
	batteryVal(t, db, "SELECT count(*) FROM (SELECT g, sum(v) OVER (PARTITION BY g ORDER BY v) FROM s)", int64(5))
	batteryVal(t, db, "SELECT max(v) FROM (SELECT g, v, row_number() OVER (PARTITION BY g ORDER BY v) rn FROM s)", int64(5))
	batteryVal(t, db, "SELECT count(DISTINCT g) FROM (SELECT g, sum(v) OVER (ORDER BY v ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM s)", int64(2))
}

// TestBattery41_VtabInsertEdges covers INSERT INTO FTS via SELECT,
// defaults, explicit rowid and command handling.
func TestBattery41_VtabInsertEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE docs USING fts5(title, body)",
		"CREATE TABLE src(t TEXT, b TEXT)",
		"INSERT INTO src VALUES ('one', 'first'), ('two', 'second')",
		"INSERT INTO docs(title, body) SELECT t, b FROM src",
		"INSERT INTO docs(title, body) SELECT t, b FROM src WHERE t = 'one'",
		"INSERT INTO docs(rowid, title, body) VALUES (50, 'r', 'row')",
		"INSERT INTO docs(rowid, title, body) VALUES (60, 'r2', 'row2')",
		"INSERT INTO docs(docs) VALUES ('optimize')",
	)
	batteryVal(t, db, "SELECT count(*) FROM docs", int64(5))
	batteryVal(t, db, "SELECT title FROM docs WHERE rowid = 50", "r")
}

// TestBattery41_PragmaQueryPaths covers PRAGMA query forms and read-only
// error paths in the driver's QueryContext.
func TestBattery41_PragmaQueryPaths(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE pr(a INTEGER, b TEXT, UNIQUE(b))",
		"CREATE INDEX pr_a ON pr(a)",
		"INSERT INTO pr VALUES (1, 'x'), (2, 'y')",
		"PRAGMA user_version = 42",
	)
	batteryVal(t, db, "PRAGMA user_version", int64(42))
	batteryVal(t, db, "PRAGMA application_id", int64(0))
	batteryRows(t, db, "PRAGMA page_count", 1)
	batteryVal(t, db, "PRAGMA page_size", int64(4096))
	batteryVal(t, db, "PRAGMA encoding", "UTF-8")
	batteryRows(t, db, "PRAGMA index_list(pr)", 2)
	batteryRows(t, db, "PRAGMA table_info(pr)", 2)
	batteryRows(t, db, "PRAGMA table_xinfo(pr)", 2)
	batteryRows(t, db, "PRAGMA index_info(pr_a)", 1)
	batteryRows(t, db, "PRAGMA foreign_key_list(pr)", 0)
	batteryOK(t, db, "PRAGMA incremental_vacuum")
	batteryErr(t, db, "PRAGMA page_count = 10", "unsupported")
	batteryErr(t, db, "PRAGMA encoding = 'UTF-16le'", "unsupported")
}

// TestBattery41_QueryPipelineForms drives query shapes that build more
// complex iterator pipelines (values scans, LIMIT/OFFSET, CTE scans).
func TestBattery41_QueryPipelineForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE q(a INTEGER, b TEXT)",
		"INSERT INTO q VALUES (1, 'x'), (2, 'y'), (3, 'z')",
	)
	batteryVal(t, db, "SELECT column1 FROM (VALUES (7), (8), (9)) ORDER BY 1 LIMIT 1", int64(7))
	batteryVal(t, db, "SELECT count(*) FROM (SELECT a FROM q LIMIT 2 OFFSET 1)", int64(2))
	batteryVal(t, db, "SELECT a FROM q WHERE a IN (2, 3) ORDER BY a LIMIT 1 OFFSET 1", int64(3))
	batteryVal(t, db, "WITH c(x) AS (SELECT a FROM q) SELECT sum(x) FROM c", int64(6))
}
