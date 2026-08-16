package driver_test

// Gap-closing battery tests (task 52) part 8: WITH UPDATE/DELETE,
// parenthesised joins, FK action tails, WITHOUT ROWID replace, UPSERT
// through INSERT..SELECT, RETURNING, vtab INSERT-SELECT, PRAGMA
// unsupported errors and remaining exec/analyzer/parser branches.

import (
	"testing"
)

// TestBattery8_WithDmlAndJoins covers WITH UPDATE/DELETE, parenthesised
// join operands and window FILTER clauses.
func TestBattery8_WithDmlAndJoins(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT)",
		"INSERT INTO t VALUES (1, 10, 'x'), (2, 20, 'y'), (3, 30, 'z')",
		"CREATE TABLE p(id INTEGER PRIMARY KEY, v TEXT)",
		"INSERT INTO p VALUES (1, 'p1'), (2, 'p2'), (3, 'p3')",
		"CREATE TABLE q(id INTEGER PRIMARY KEY)",
		"INSERT INTO q VALUES (1), (2)",
		"WITH d AS (SELECT 2 AS x) DELETE FROM t WHERE id IN (SELECT x FROM d)",
		"WITH u AS (SELECT 1 AS x) UPDATE t SET a = a + 1 WHERE id = 1",
		"INSERT INTO t VALUES (4, 40, 'w'), (5, 50, 'v')",
		"UPDATE t SET a = 1 WHERE id = 1",
	)
	batteryDrain(t, db,
		"SELECT * FROM (t JOIN p ON t.id = p.id) AS tp ORDER BY tp.id",
		"SELECT * FROM t JOIN (SELECT id FROM p) AS sp ON t.id = sp.id ORDER BY t.id",
		"SELECT * FROM t LEFT JOIN p ON t.id = p.id WHERE p.id IS NULL",
		"SELECT * FROM (t JOIN p ON t.id = p.id) JOIN q ON t.id = q.id",
		"SELECT t.id, count(*) FROM t JOIN p ON t.id = p.id GROUP BY t.id HAVING count(*) > 0",
		"SELECT id, sum(a) FILTER (WHERE a > 10) OVER (ORDER BY id) FROM t",
		"SELECT id, sum(a) FILTER (WHERE a > 10) OVER w FROM t WINDOW w AS (ORDER BY id ROWS UNBOUNDED PRECEDING)",
		"SELECT id, a, lag(a, 1, 0) OVER (ORDER BY id) FROM t",
		"SELECT id, a, sum(a) OVER (ORDER BY id RANGE BETWEEN 5 PRECEDING AND 5 FOLLOWING) FROM t",
		"SELECT id, a, nth_value(a, 2) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM t",
	)
}

// TestBattery8_FkActionTails covers MATCH / NO ACTION / SET DEFAULT /
// DEFERRABLE tails and cascade rewrites through child indexes.
func TestBattery8_FkActionTails(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA foreign_keys = ON",
		"CREATE TABLE parent(id INTEGER PRIMARY KEY, k TEXT UNIQUE)",
		"CREATE TABLE child(id INTEGER PRIMARY KEY, pid INTEGER, note TEXT, FOREIGN KEY (pid) REFERENCES parent(id) ON DELETE SET NULL ON UPDATE CASCADE MATCH SIMPLE DEFERRABLE INITIALLY DEFERRED)",
		"CREATE INDEX child_pid ON child(pid)",
		"INSERT INTO parent VALUES (1, 'a'), (2, 'b')",
		"INSERT INTO child VALUES (10, 1, 'c1'), (11, 2, 'c2')",
		"UPDATE parent SET id = 100 WHERE id = 1",
		"DELETE FROM parent WHERE id = 100",
	)
	batteryVal(t, db, "SELECT pid FROM child WHERE id = 10", nil)
	batteryVal(t, db, "SELECT pid FROM child WHERE id = 11", int64(2))
	// NO ACTION / SET DEFAULT / RESTRICT variants.
	batteryOK(t, db,
		"CREATE TABLE p2(id INTEGER PRIMARY KEY)",
		"CREATE TABLE c2(id INTEGER PRIMARY KEY, pid INTEGER DEFAULT 8 REFERENCES p2(id) ON DELETE SET DEFAULT ON UPDATE NO ACTION NOT DEFERRABLE)",
		"INSERT INTO p2 VALUES (8), (9)",
		"INSERT INTO c2 VALUES (1, 9)",
		"DELETE FROM p2 WHERE id = 9",
	)
	batteryVal(t, db, "SELECT pid FROM c2 WHERE id = 1", int64(8))
	batteryOK(t, db,
		"CREATE TABLE p3(id INTEGER PRIMARY KEY)",
		"CREATE TABLE c3(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES p3(id) ON DELETE RESTRICT)",
		"INSERT INTO p3 VALUES (5)",
		"INSERT INTO c3 VALUES (7, 5)",
	)
	batteryErr(t, db, "DELETE FROM p3 WHERE id = 5", "FOREIGN KEY constraint failed")
}

// TestBattery8_WithoutRowIDDml covers INSERT OR REPLACE, UPDATE, DELETE
// and RETURNING on WITHOUT ROWID tables plus a generated column.
func TestBattery8_WithoutRowIDDml(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wr(a TEXT, b INTEGER, c TEXT GENERATED ALWAYS AS (b * 2) STORED, PRIMARY KEY (a)) WITHOUT ROWID",
		"INSERT INTO wr(a, b) VALUES ('x', 1), ('y', 2)",
		"INSERT OR REPLACE INTO wr(a, b) VALUES ('y', 20)",
		"UPDATE wr SET b = b + 5 WHERE a = 'x'",
		"DELETE FROM wr WHERE a = 'x'",
		"INSERT INTO wr(a, b) VALUES ('z', 3) RETURNING a",
	)
	batteryDrain(t, db,
		"SELECT a, b, c FROM wr ORDER BY a",
	)
	batteryVal(t, db, "SELECT b || ':' || c FROM wr WHERE a = 'y'", "20:40")
	batteryVal(t, db, "SELECT count(*) FROM wr", int64(2))
}

// TestBattery8_UpsertSelectReturning covers INSERT..SELECT with UPSERT,
// RETURNING on all DML and conflict targets with WHERE clauses.
func TestBattery8_UpsertSelectReturning(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT)",
		"INSERT INTO t VALUES (1, 10, 'x'), (2, 20, 'y')",
		"CREATE TABLE src(id INTEGER PRIMARY KEY, a INTEGER, b TEXT)",
		"INSERT INTO src VALUES (2, 200, 'Y'), (3, 30, 'z')",
		"INSERT INTO t SELECT id, a, b FROM src ON CONFLICT(id) DO UPDATE SET a = excluded.a, b = excluded.b",
		"INSERT INTO t VALUES (4, 40, 'w') ON CONFLICT(id) DO UPDATE SET a = 999 WHERE t.a < 50",
		"UPDATE t SET b = upper(b) WHERE id = 1 RETURNING id, b",
		"DELETE FROM t WHERE id = 4 RETURNING id",
		"INSERT INTO t(id, a) VALUES (5, 50) RETURNING id, a",
		"INSERT INTO t SELECT 6, 60, 'u' ON CONFLICT(id) DO NOTHING",
	)
	batteryVal(t, db, "SELECT count(*) FROM t", int64(5))
	batteryVal(t, db, "SELECT a FROM t WHERE id = 2", int64(200))
}

// TestBattery8_VtabInsertSelect drives INSERT..SELECT into rtree and
// FTS5 virtual tables (the driver's execVtabInsert path).
func TestBattery8_VtabInsertSelect(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE boxes(id INTEGER PRIMARY KEY, x1 REAL, x2 REAL, y1 REAL, y2 REAL)",
		"INSERT INTO boxes VALUES (1, 0, 10, 0, 10), (2, 5, 15, 5, 15), (3, -5, 5, -5, 5)",
		"CREATE VIRTUAL TABLE rt USING rtree(id, x1, x2, y1, y2)",
		"INSERT INTO rt SELECT id, x1, x2, y1, y2 FROM boxes",
		"INSERT INTO rt VALUES (10, 1.5, 2.5, 3.5, 4.5)",
		"CREATE VIRTUAL TABLE ft USING fts5(title, body)",
		"INSERT INTO ft(title, body) SELECT 'doc-' || id, 'content ' || id FROM boxes",
		"INSERT INTO ft VALUES ('hello world', 'fts body')",
		"CREATE TABLE log(id INTEGER PRIMARY KEY)",
		"CREATE TRIGGER rt_trg AFTER INSERT ON rt BEGIN INSERT INTO log VALUES (new.id); END",
		"INSERT INTO rt VALUES (11, 1.0, 2.0, 3.0, 4.0)",
	)
	batteryDrain(t, db,
		"SELECT id FROM rt WHERE x1 >= 0 AND x2 <= 20 ORDER BY id",
		"SELECT rowid FROM ft WHERE ft MATCH 'content' ORDER BY rowid",
		"SELECT count(*) FROM log",
	)
}

// TestBattery8_PragmaUnsupportedAndModes locks the unsupported-PRAGMA
// error path and remaining supported modes.
func TestBattery8_PragmaUnsupportedAndModes(t *testing.T) {
	db := batteryDB(t)
	batteryErr(t, db, "PRAGMA temp_store = MEMORY", "PRAGMA temp_store")
	batteryErr(t, db, "PRAGMA mmap_size = 1000", "PRAGMA mmap_size")
	batteryErr(t, db, "PRAGMA threads = 2", "PRAGMA threads")
	batteryErr(t, db, "PRAGMA encoding = 'UTF-8'", "PRAGMA encoding")
	batteryErr(t, db, "PRAGMA shrink_memory", "PRAGMA shrink_memory")
	batteryErr(t, db, "PRAGMA foreign_key_check", "PRAGMA foreign_key_check")
	batteryErr(t, db, "PRAGMA integrity_check", "PRAGMA integrity_check")
	batteryErr(t, db, "PRAGMA bogus_pragma = 1", "PRAGMA bogus_pragma")
	batteryOK(t, db,
		"PRAGMA case_sensitive_like = 1",
		"PRAGMA defer_foreign_keys = ON",
		"PRAGMA query_only = 0",
		"PRAGMA locking_mode = EXCLUSIVE",
		"PRAGMA secure_delete = OFF",
		"PRAGMA synchronous = FULL",
		"PRAGMA cache_size = 100",
		"PRAGMA journal_size_limit = 1000",
		"PRAGMA optimize",
		"PRAGMA max_page_count = 1000",
		"PRAGMA busy_timeout = 50",
	)
	batteryDrain(t, db,
		"PRAGMA user_version",
		"PRAGMA auto_vacuum",
		"PRAGMA journal_mode",
		"PRAGMA synchronous",
		"PRAGMA cache_size",
		"PRAGMA busy_timeout",
	)
}

// TestBattery8_TriggerRaiseCovers RAISE action variants and WHEN guards.
func TestBattery8_TriggerRaise(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER)",
		"INSERT INTO t VALUES (1, 10), (2, 20)",
		"CREATE TABLE log(id INTEGER PRIMARY KEY, msg TEXT)",
		"CREATE TRIGGER trg_ign BEFORE INSERT ON t WHEN new.a > 100 BEGIN SELECT RAISE(IGNORE); END",
		"INSERT INTO t VALUES (3, 200)",
		"INSERT INTO t VALUES (4, 40)",
		"CREATE TRIGGER trg_abort BEFORE UPDATE ON t WHEN old.a = 20 BEGIN SELECT RAISE(ABORT, 'no update'); END",
		"CREATE TRIGGER trg_fail BEFORE DELETE ON t WHEN old.id = 1 BEGIN SELECT RAISE(FAIL, 'no delete'); END",
		"CREATE TRIGGER trg_rollback BEFORE UPDATE OF a ON t WHEN new.a < 0 BEGIN SELECT RAISE(ROLLBACK, 'negative'); END",
	)
	batteryErr(t, db, "UPDATE t SET a = 99 WHERE id = 2", "no update")
	batteryErr(t, db, "DELETE FROM t WHERE id = 1", "no delete")
	batteryErr(t, db, "UPDATE t SET a = -5 WHERE id = 4", "negative")
	batteryVal(t, db, "SELECT count(*) FROM t WHERE id = 3", int64(0))
	batteryVal(t, db, "SELECT count(*) FROM t", int64(3))
}

// TestBattery8_AlterWithFkAndCheck covers ALTER ADD COLUMN with FK,
// table-level constraints and index maintenance during rewrites.
func TestBattery8_AlterWithFkAndCheck(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA foreign_keys = ON",
		"CREATE TABLE parent(id INTEGER PRIMARY KEY)",
		"INSERT INTO parent VALUES (1)",
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, CONSTRAINT ck CHECK (b <> 'bad'))",
		"CREATE INDEX t_b ON t(b)",
		"INSERT INTO t VALUES (1, 'ok')",
		"ALTER TABLE t ADD COLUMN pid INTEGER REFERENCES parent(id)",
		"ALTER TABLE t RENAME COLUMN b TO b2",
		"ALTER TABLE t ADD COLUMN extra TEXT DEFAULT 'e'",
		"ALTER TABLE t DROP COLUMN extra",
		"UPDATE t SET pid = 1 WHERE a = 1",
		"INSERT INTO t VALUES (2, 'x', 1)",
	)
	batteryErr(t, db, "INSERT INTO t VALUES (3, 'bad', 1)", "CHECK constraint failed")
	batteryVal(t, db, "SELECT b2 || ':' || pid FROM t WHERE a = 1", "ok:1")
	batteryVal(t, db, "SELECT count(*) FROM t", int64(2))
}

// TestBattery8_ExprOperatorTails sweeps remaining expression operators
// and row-value forms through query execution.
func TestBattery8_ExprOperatorTails(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER, b INTEGER, c TEXT)",
		"INSERT INTO t VALUES (1, 2, 'x'), (3, 4, 'y'), (NULL, 5, 'z')",
	)
	batteryDrain(t, db,
		"SELECT * FROM t WHERE (a, b) = (1, 2)",
		"SELECT * FROM t WHERE (a, b) IS NULL",
		"SELECT * FROM t WHERE (a, b) IS NOT NULL",
		"SELECT * FROM t WHERE a IS DISTINCT FROM b",
		"SELECT * FROM t WHERE a IS NOT DISTINCT FROM NULL",
		"SELECT * FROM t WHERE c LIKE 'x%' ESCAPE '\\'",
		"SELECT * FROM t WHERE c GLOB 'x*'",
		"SELECT * FROM t WHERE c BETWEEN 'a' AND 'z'",
		"SELECT * FROM t WHERE a IN (1, 3) AND b NOT IN (2, 4)",
		"SELECT CASE WHEN a IS NULL THEN 'null' WHEN b > 3 THEN 'big' ELSE 'small' END FROM t",
		"SELECT coalesce(a, 0) + coalesce(b, 0) FROM t",
		"SELECT printf('%d', a) FROM t",
		"SELECT abs(-a) FROM t WHERE a IS NOT NULL",
		"SELECT a = b, a <> b, a < b, a <= b, a > b, a >= b FROM t",
		"SELECT ~a, a << 1, a >> 1, a & 1, a | 2 FROM t WHERE a IS NOT NULL",
		"SELECT typeof(a), typeof(b), typeof(c) FROM t",
		"SELECT quote(a), quote(c) FROM t",
		"SELECT hex(a), unhex('4142') FROM t WHERE a = 1",
		"SELECT min(a, b), max(a, b) FROM t",
	)
}
