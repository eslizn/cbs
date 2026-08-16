package driver_test

// Gap-closing battery tests (task 52) part 2: DDL/PRAGMA, index-heavy
// DML, FTS5, RTree and join/CTE pipelines.

import (
	"fmt"
	"strings"
	"testing"
)

// TestBattery_DDLExtended sweeps DDL variants, FK actions, generated
// columns, triggers and PRAGMA statements.
func TestBattery_DDLExtended(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE strict_t(a INTEGER PRIMARY KEY, b TEXT NOT NULL) STRICT",
		"CREATE TABLE fk_parent(id INTEGER PRIMARY KEY, name TEXT)",
		"CREATE TABLE fk_child(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES fk_parent(id) ON DELETE CASCADE ON UPDATE SET NULL)",
		"CREATE TABLE fk_restrict(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES fk_parent(id) ON DELETE RESTRICT)",
		"CREATE TABLE gen2(a INTEGER, b TEXT DEFAULT (upper('x')), c INTEGER GENERATED ALWAYS AS (a + 1) STORED, d INTEGER AS (a * 2) VIRTUAL)",
		"CREATE TABLE multi_pk(a INTEGER, b INTEGER, c TEXT, PRIMARY KEY (a, b)) WITHOUT ROWID",
		"CREATE TABLE def_t(a INTEGER DEFAULT 1, b TEXT DEFAULT 'x', c REAL DEFAULT 0.5, d BLOB DEFAULT X'00')",
		"CREATE TABLE log_t(id INTEGER, msg TEXT)",
		"PRAGMA foreign_keys=ON",
	)
	batteryOK(t, db,
		"INSERT INTO fk_parent VALUES (1, 'p1'), (2, 'p2'), (3, 'p3')",
		"INSERT INTO fk_child VALUES (10, 1), (11, 2)",
		"INSERT INTO fk_restrict VALUES (20, 3)",
		"UPDATE fk_parent SET id = 30 WHERE id = 2",
		"DELETE FROM fk_parent WHERE id = 1",
		"INSERT INTO gen2(a) VALUES (5)",
		"INSERT INTO multi_pk VALUES (1, 2, 'x'), (1, 3, 'y'), (2, 1, 'z')",
		"INSERT INTO def_t DEFAULT VALUES",
	)
	batteryVal(t, db, "SELECT count(*) FROM fk_child", int64(1))
	batteryVal(t, db, "SELECT pid FROM fk_child WHERE id = 11", nil)
	batteryVal(t, db, "SELECT b FROM gen2", "X")
	batteryVal(t, db, "SELECT c FROM gen2", int64(6))
	batteryVal(t, db, "SELECT d FROM gen2", int64(10))
	batteryRows(t, db, "SELECT a, b, c FROM def_t", 1)
	batteryRows(t, db, "SELECT a, b FROM multi_pk ORDER BY a, b", 3)
	batteryErr(t, db, "INSERT INTO fk_child VALUES (12, 999)", "FOREIGN KEY")
	batteryErr(t, db, "DELETE FROM fk_parent WHERE id = 3", "FOREIGN KEY")
	batteryErr(t, db, "INSERT INTO multi_pk VALUES (1, 2, 'dup')", "UNIQUE")
	batteryErr(t, db, "INSERT INTO strict_t(a, b) VALUES (1, NULL)", "NOT NULL")
	// PRAGMA sweep.
	batteryRows(t, db, "PRAGMA table_info(fk_parent)", 2)
	batteryDrain(t, db,
		"PRAGMA table_xinfo(strict_t)",
		"PRAGMA index_list(fk_child)",
		"PRAGMA index_info(sqlite_autoindex_multi_pk_1)",
		"PRAGMA index_xinfo(sqlite_autoindex_multi_pk_1)",
		"PRAGMA foreign_key_list(fk_child)",
		"PRAGMA foreign_key_check",
		"PRAGMA integrity_check",
		"PRAGMA quick_check",
		"PRAGMA collation_list",
		"PRAGMA function_list",
		"PRAGMA module_list",
		"PRAGMA database_list",
		"PRAGMA user_version",
		"PRAGMA schema_version",
		"PRAGMA journal_mode",
		"PRAGMA page_size",
		"PRAGMA cache_size",
		"PRAGMA synchronous",
		"PRAGMA temp_store",
		"PRAGMA recursive_triggers",
		"PRAGMA foreign_keys",
		"PRAGMA auto_vacuum",
		"PRAGMA freelist_count",
		"PRAGMA page_count",
	)
	batteryOK(t, db, "PRAGMA user_version = 42")
	batteryVal(t, db, "PRAGMA user_version", int64(42))
	// Trigger variants.
	batteryOK(t, db,
		"CREATE TRIGGER trg_before BEFORE INSERT ON strict_t BEGIN INSERT INTO log_t VALUES (NEW.a, 'before'); END",
		"CREATE TRIGGER trg_after AFTER UPDATE OF b ON strict_t BEGIN INSERT INTO log_t VALUES (NEW.a, 'after-update'); END",
		"CREATE TRIGGER trg_when BEFORE DELETE ON strict_t WHEN OLD.a > 0 BEGIN INSERT INTO log_t VALUES (OLD.a, 'del'); END",
		"CREATE TRIGGER trg_fail BEFORE UPDATE ON strict_t WHEN NEW.b = 'fail' BEGIN SELECT RAISE(ABORT, 'boom'); END",
		"INSERT INTO strict_t VALUES (1, 'x')",
		"UPDATE strict_t SET b = 'y' WHERE a = 1",
		"DELETE FROM strict_t WHERE a = 1",
	)
	batteryOK(t, db, "UPDATE strict_t SET b = 'fail' WHERE a = 1") // no matching row: BEFORE trigger does not fire (reference-verified)
	batteryVal(t, db, "SELECT count(*) FROM log_t", int64(3))
	// INSTEAD OF UPDATE/DELETE triggers on views.
	batteryOK(t, db,
		"CREATE VIEW vw AS SELECT id, name FROM fk_parent",
		"CREATE TRIGGER trg_io_u INSTEAD OF UPDATE ON vw BEGIN UPDATE fk_parent SET name = NEW.name WHERE id = OLD.id; END",
		"CREATE TRIGGER trg_io_d INSTEAD OF DELETE ON vw BEGIN DELETE FROM fk_parent WHERE id = OLD.id; END",
		"UPDATE vw SET name = 'renamed' WHERE id = 30",
		"DELETE FROM vw WHERE id = 30",
	)
	batteryVal(t, db, "SELECT count(*) FROM fk_parent", int64(1))
	// ALTER TABLE extensions and CTAS.
	batteryOK(t, db,
		"ALTER TABLE def_t DROP COLUMN d",
		"ALTER TABLE gen2 ADD COLUMN e INTEGER NOT NULL DEFAULT 7",
		"ALTER TABLE fk_child ADD COLUMN extra TEXT",
		"ALTER TABLE multi_pk RENAME TO multi_pk2",
		"CREATE TABLE ctas AS SELECT a, b FROM multi_pk2",
		"CREATE TEMP TABLE tmp1(x INTEGER)",
		"INSERT INTO tmp1 VALUES (1), (2)",
		"VACUUM",
	)
	batteryVal(t, db, "SELECT count(*) FROM ctas", int64(3))
	batteryVal(t, db, "SELECT count(*) FROM tmp1", int64(2))
	batteryVal(t, db, "SELECT e FROM gen2", int64(7))
}

// TestBattery_IndexStress drives unique/partial/expression/DESC indexes
// through enough rows to force B-Tree splits, plus index-maintained
// UPDATE/DELETE/INSERT-SELECT paths.
func TestBattery_IndexStress(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE items(id INTEGER PRIMARY KEY AUTOINCREMENT, grp TEXT, val INTEGER, note TEXT)",
		"CREATE UNIQUE INDEX idx_val ON items(val)",
		"CREATE INDEX idx_grp ON items(grp DESC)",
		"CREATE INDEX idx_expr ON items((val * 2))",
		"CREATE INDEX idx_part ON items(val) WHERE val > 100",
		"CREATE INDEX idx_note ON items(note COLLATE NOCASE)",
	)
	var b strings.Builder
	b.WriteString("INSERT INTO items(grp, val, note) VALUES ")
	for i := 1; i <= 400; i++ {
		if i > 1 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, "('g%d', %d, 'note%d')", i%9, i, i%7)
	}
	batteryOK(t, db, b.String())
	batteryOK(t, db,
		"UPDATE items SET val = val + 10000 WHERE id % 3 = 0",
		"DELETE FROM items WHERE id % 4 = 0",
		"INSERT INTO items(grp, val, note) SELECT grp, val + 30000, note FROM items WHERE id % 2 = 0",
	)
	batteryErr(t, db, "INSERT INTO items(grp, val, note) VALUES ('g0', 1, 'dup')", "UNIQUE")
	batteryVal(t, db, "SELECT count(*) FROM items", int64(400))
	batteryVal(t, db, "SELECT count(*) FROM items WHERE val > 10000", int64(200))
	batteryOK(t, db, "DROP INDEX idx_part", "REINDEX")
	batteryVal(t, db, "SELECT count(*) FROM items WHERE note = 'note3'", int64(57))
	// WITHOUT ROWID with a composite PK and a secondary index.
	batteryOK(t, db,
		"CREATE TABLE wr3(k1 INTEGER, k2 TEXT, v REAL, PRIMARY KEY (k1, k2)) WITHOUT ROWID",
		"CREATE INDEX idx_wr3_v ON wr3(v)",
		"CREATE UNIQUE INDEX idx_wr3_k2 ON wr3(k2)",
	)
	var w strings.Builder
	w.WriteString("INSERT INTO wr3 VALUES ")
	for i := 1; i <= 200; i++ {
		if i > 1 {
			w.WriteString(",")
		}
		fmt.Fprintf(&w, "(%d, 'k%d', %d.5)", i, i, i)
	}
	batteryOK(t, db, w.String())
	batteryOK(t, db,
		"UPDATE wr3 SET v = v + 1000.0 WHERE k1 % 5 = 0",
		"DELETE FROM wr3 WHERE k1 % 7 = 0",
	)
	batteryVal(t, db, "SELECT count(*) FROM wr3", int64(172))
	batteryErr(t, db, "INSERT INTO wr3 VALUES (1, 'k1', 1.0)", "UNIQUE")
}

// TestBattery_FTS5 covers FTS5 DDL, MATCH query grammar, auxiliary
// functions and maintenance commands.
func TestBattery_FTS5(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE docs USING fts5(title, body, tokenize='porter')",
		"CREATE VIRTUAL TABLE docs2 USING fts5(a, b)",
		"INSERT INTO docs(rowid, title, body) VALUES (1, 'first', 'the quick brown fox')",
		"INSERT INTO docs(rowid, title, body) VALUES (2, 'second', 'jumps over lazy dog')",
		"INSERT INTO docs(rowid, title, body) VALUES (3, 'third', 'quick brown dog')",
		"INSERT INTO docs2(rowid, a, b) VALUES (1, 'alpha beta', 'gamma delta')",
	)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'quick'", 2)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'quick AND dog'", 1)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'quick OR fox'", 2)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'quick NOT fox'", 1)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'title:first'", 1)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH '\"quick brown\"'", 2)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'quick NEAR fox'", 0)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'qu*'", 2)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH '^first'", 1)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'jumping'", 1)
	batteryRows(t, db, "SELECT rowid FROM docs2 WHERE docs2 MATCH 'gamma'", 1)
	batteryDrain(t, db,
		"SELECT highlight(docs, 1, '[', ']') FROM docs WHERE docs MATCH 'quick'",
		"SELECT snippet(docs, 1, '<', '>', '...', 6) FROM docs WHERE docs MATCH 'quick'",
		"SELECT bm25(docs) FROM docs WHERE docs MATCH 'quick'",
		"SELECT rank FROM docs WHERE docs MATCH 'quick' ORDER BY rank",
		"SELECT title, highlight(docs, 0, '[', ']') FROM docs WHERE docs MATCH 'title:first'",
	)
	batteryOK(t, db,
		"UPDATE docs SET body = 'the quick red fox' WHERE rowid = 1",
		"DELETE FROM docs WHERE rowid = 2",
		"INSERT INTO docs(docs) VALUES ('optimize')",
		"INSERT INTO docs(docs) VALUES ('integrity-check')",
	)
	batteryErr(t, db, "INSERT INTO docs(docs) VALUES ('merge=2')", "")
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'lazy'", 0)
	batteryVal(t, db, "SELECT count(*) FROM docs", int64(2))
}

// TestBattery_RTree covers RTree DDL, box queries, updates, deletes and
// the 3D variant.
func TestBattery_RTree(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE rt USING rtree(id, x0, x1, y0, y1)",
		"CREATE VIRTUAL TABLE rt3 USING rtree(id, x0, x1, y0, y1, z0, z1)",
		"INSERT INTO rt VALUES (1, 0.0, 10.0, 0.0, 10.0), (2, 5.0, 15.0, 5.0, 15.0), (3, -10.0, -5.0, 20.0, 30.0), (4, NULL, NULL, NULL, NULL)",
		"INSERT INTO rt3 VALUES (1, 0, 1, 0, 1, 0, 1), (2, 5, 6, 5, 6, 5, 6)",
	)
	batteryRows(t, db, "SELECT id FROM rt WHERE x0 >= 0 AND x1 <= 10", 2)
	batteryRows(t, db, "SELECT id FROM rt WHERE x0 BETWEEN 4 AND 6", 1)
	batteryRows(t, db, "SELECT id FROM rt WHERE id = 2", 1)
	batteryRows(t, db, "SELECT id FROM rt WHERE x0 IS NULL", 0)
	batteryRows(t, db, "SELECT id FROM rt3 WHERE z0 >= 0", 2)
	batteryOK(t, db,
		"UPDATE rt SET x1 = 20.0 WHERE id = 1",
		"DELETE FROM rt WHERE id = 3",
	)
	batteryVal(t, db, "SELECT count(*) FROM rt", int64(3))
	batteryRows(t, db, "SELECT id FROM rt WHERE x0 >= 0 AND x1 <= 10 ORDER BY id", 1)
}

// TestBattery_JoinsAndCTE covers join shapes, correlated subqueries,
// compound queries, CTEs and SELECT forms.
func TestBattery_JoinsAndCTE(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE jl(a INTEGER, b TEXT)",
		"CREATE TABLE jr(c INTEGER, d TEXT)",
		"INSERT INTO jl VALUES (1, 'l1'), (2, 'l2'), (3, 'l3')",
		"INSERT INTO jr VALUES (2, 'r2'), (3, 'r3'), (4, 'r4')",
	)
	batteryRows(t, db, "SELECT * FROM jl JOIN jr ON jl.a = jr.c", 2)
	batteryRows(t, db, "SELECT * FROM jl LEFT JOIN jr ON jl.a = jr.c", 3)
	batteryRows(t, db, "SELECT * FROM jl RIGHT JOIN jr ON jl.a = jr.c", 3)
	batteryRows(t, db, "SELECT * FROM jl FULL JOIN jr ON jl.a = jr.c", 4)
	batteryRows(t, db, "SELECT * FROM jl CROSS JOIN jr", 9)
	batteryRows(t, db, "SELECT * FROM jl NATURAL JOIN jr", 9)
	batteryErr(t, db, "SELECT * FROM jl JOIN jr USING (c)", "")
	batteryVal(t, db, "SELECT (SELECT d FROM jr WHERE c = jl.a) FROM jl WHERE a = 2", "r2")
	batteryRows(t, db, "SELECT a FROM jl WHERE a IN (SELECT c FROM jr)", 2)
	batteryRows(t, db, "SELECT a FROM jl WHERE EXISTS (SELECT 1 FROM jr WHERE jr.c = jl.a)", 2)
	batteryRows(t, db, "SELECT a, (SELECT count(*) FROM jr) FROM jl", 3)
	batteryRows(t, db, "SELECT a FROM jl UNION SELECT c FROM jr", 4)
	batteryRows(t, db, "SELECT a FROM jl UNION ALL SELECT c FROM jr", 6)
	batteryRows(t, db, "SELECT a FROM jl INTERSECT SELECT c FROM jr", 2)
	batteryRows(t, db, "SELECT a FROM jl EXCEPT SELECT c FROM jr", 1)
	batteryRows(t, db, "SELECT a FROM jl UNION SELECT c FROM jr ORDER BY 1 LIMIT 3", 3)
	batteryRows(t, db, "WITH cte AS (SELECT a FROM jl) SELECT * FROM cte", 3)
	batteryVal(t, db, "WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM cnt WHERE x < 5) SELECT count(*) FROM cnt", int64(5))
	batteryVal(t, db, "WITH c(a, b) AS (SELECT 1, 2) SELECT a + b FROM c", int64(3))
	batteryRows(t, db, "SELECT DISTINCT b FROM jl ORDER BY b", 3)
	batteryRows(t, db, "SELECT a FROM jl ORDER BY a DESC LIMIT 2 OFFSET 1", 2)
	batteryRows(t, db, "SELECT a, count(*) FROM jl GROUP BY a HAVING count(*) >= 1", 3)
	batteryRows(t, db, "SELECT * FROM (SELECT a FROM jl) AS s WHERE a > 1", 2)
	batteryRows(t, db, "SELECT * FROM (VALUES (1, 'a'), (2, 'b'))", 2)
	batteryVal(t, db, "SELECT column2 FROM (VALUES (1, 'a'), (2, 'b')) WHERE column1 = 2", "b")
	batteryVal(t, db, "SELECT v.column1 FROM (VALUES (1, 'a'), (2, 'b')) AS v ORDER BY 1 DESC LIMIT 1", int64(2))
	batteryVal(t, db, "SELECT v.column1 FROM jl JOIN (VALUES (2, 'x')) v ON v.column1 = jl.a", int64(2))
	batteryErr(t, db, "SELECT * FROM (VALUES (1), (2, 3))", "all VALUES must have the same number of terms")
	batteryErr(t, db, "SELECT * FROM jl, (VALUES (jl.a)) v", "column not found")
	batteryVal(t, db, "SELECT * FROM (VALUES ((SELECT 42)))", int64(42))
	batteryRows(t, db, "SELECT * FROM (VALUES (1, 'a'), (2, 'b')) UNION ALL SELECT * FROM (SELECT 3, 'c')", 3)

	batteryVal(t, db, "SELECT count(*) FROM jl WHERE 0", int64(0))
	batteryVal(t, db, "SELECT count(*) FROM jl WHERE 1", int64(3))
}
