package driver_test

// Gap-closing battery tests (task 52) part 6: aggregate-output expression
// shapes, UPSERT expression substitution, EXPLAIN variants, PRAGMA write
// paths, JSONB deep validation, date/time modifiers, ALTER TABLE rewrites,
// generated columns, WITHOUT ROWID DML, triggers, recursive CTEs, external
// sort spill, multi-page DROP/VACUUM and virtual-table insert/query forms.

import (
	"strings"
	"testing"
)

// TestBattery_AggOutputShapes drives the driver's compileOverAgg rewriter:
// scalar functions over grouped rows, scalar MIN/MAX, unary/binary ops on
// group keys, ORDER BY over aggregates and HAVING scalar predicates.
func TestBattery_AggOutputShapes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(k TEXT, v INTEGER)",
		"INSERT INTO t VALUES ('a', 1), ('b', 2), ('a', 3), ('c', 4), ('b', 5)",
	)
	batteryDrain(t, db,
		"SELECT upper(k), sum(v) FROM t GROUP BY k",
		"SELECT k || 'x', count(*) FROM t GROUP BY k",
		"SELECT -length(k), sum(v) FROM t GROUP BY k",
		"SELECT k = 'a', sum(v) FROM t GROUP BY k",
		"SELECT max(v, 0), min(v, 10), count(*) FROM t GROUP BY k",
		"SELECT count(*) FROM t GROUP BY k HAVING length(k) > 1",
		"SELECT k, sum(v) FROM t GROUP BY k ORDER BY sum(v) DESC",
		"SELECT k, sum(v) FROM t GROUP BY k ORDER BY length(k) || 'z'",
		"SELECT count(*) FROM t WHERE v > 2",
		"SELECT sum(DISTINCT v) FROM t",
		"SELECT count(*) FILTER (WHERE v > 2) FROM t",
		"SELECT group_concat(k, ',') FROM t",
		"SELECT group_concat(DISTINCT k ORDER BY k DESC) FROM t",
		"SELECT k, count(*) FROM t GROUP BY k HAVING sum(v) > 3",
		"SELECT k, sum(v), avg(v), min(v), max(v) FROM t GROUP BY k ORDER BY 2",
	)
}

// TestBattery_UpsertExprSubst covers UPSERT DO UPDATE expressions whose
// excluded.* references are substituted by the driver before compiling:
// nested CASE, LIKE, IS NULL, IN, functions and scalar subqueries.
func TestBattery_UpsertExprSubst(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE up(id INTEGER PRIMARY KEY, v TEXT, n INTEGER, s TEXT)",
		"INSERT INTO up VALUES (1, 'a', 10, 'x')",
		"INSERT INTO up VALUES (1, 'b', 20, 'y') ON CONFLICT(id) DO UPDATE SET v = upper(excluded.v), n = up.n + excluded.n, s = CASE WHEN excluded.n > 15 THEN excluded.s ELSE up.s END",
		"INSERT INTO up VALUES (1, 'c', 30, 'z') ON CONFLICT(id) DO UPDATE SET s = coalesce(NULLIF(excluded.s, 'z'), up.s) WHERE up.n > 0",
		"INSERT INTO up VALUES (1, 'e', 50, 'r') ON CONFLICT(id) DO UPDATE SET n = excluded.n WHERE excluded.s LIKE '%'",
		"INSERT INTO up VALUES (1, 'f', 60, 's') ON CONFLICT(id) DO UPDATE SET n = CASE WHEN up.n < 100 THEN up.n + excluded.n ELSE 0 END, v = up.v || excluded.v",
		"INSERT INTO up(id, v, n) VALUES (9, 'z', 1) ON CONFLICT DO NOTHING",
	)
	batteryVal(t, db, "SELECT n || ':' || s FROM up WHERE id = 1", "110:y")
}

// TestBattery_ExplainVariants executes EXPLAIN and EXPLAIN QUERY PLAN over
// the main statement kinds so the explain renderers run.
func TestBattery_ExplainVariants(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER, b TEXT, c INTEGER)",
		"CREATE INDEX idx_t ON t(b)",
		"CREATE VIEW v AS SELECT a, b FROM t",
	)
	batteryDrain(t, db,
		"EXPLAIN SELECT * FROM t",
		"EXPLAIN QUERY PLAN SELECT * FROM t",
		"EXPLAIN SELECT a FROM t WHERE b = 'x'",
		"EXPLAIN SELECT t1.a, t2.b FROM t t1 JOIN t t2 ON t1.a = t2.a",
		"EXPLAIN SELECT count(*), b FROM t GROUP BY b",
		"EXPLAIN SELECT * FROM v",
		"EXPLAIN INSERT INTO t VALUES (1, 'a', 2)",
		"EXPLAIN UPDATE t SET a = 1 WHERE b = 'x'",
		"EXPLAIN DELETE FROM t WHERE a = 1",
		"EXPLAIN QUERY PLAN SELECT * FROM t WHERE a > 5 ORDER BY a LIMIT 3",
		"EXPLAIN QUERY PLAN SELECT * FROM t WHERE b = 'x' AND a > 1",
		"EXPLAIN CREATE TABLE t2(x INTEGER)",
	)
}

// TestBattery_PragmaHeaderWrites sets and reads the header-version PRAGMAs
// that route through writeHeaderVersion, plus storage introspection.
func TestBattery_PragmaHeaderWrites(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA user_version = 5",
		"PRAGMA application_id = 42",
		"PRAGMA schema_version = 7",
		"PRAGMA user_version = -3",
	)
	batteryDrain(t, db,
		"PRAGMA user_version = 6",
		"PRAGMA application_id = 43",
		"PRAGMA schema_version = 8",
	)
	batteryScan(t, db,
		"PRAGMA user_version",
		"PRAGMA application_id",
		"PRAGMA schema_version",
	)
	batteryDrain(t, db,
		"PRAGMA database_list",
		"PRAGMA collation_list",
		"PRAGMA pragma_list",
		"PRAGMA compile_options",
	)
	batteryOK(t, db,
		"CREATE TABLE pragt(a INTEGER, b TEXT)",
		"CREATE INDEX idx_pragt ON pragt(b)",
	)
	batteryDrain(t, db,
		"PRAGMA table_info(pragt)",
		"PRAGMA index_list(pragt)",
		"PRAGMA index_info(idx_pragt)",
	)
}

// TestBattery_PragmaModes exercises the connection-level PRAGMA setters.
func TestBattery_PragmaModes(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"PRAGMA cache_size",
		"PRAGMA quick_check",
	)
	batteryOK(t, db,
		"PRAGMA cache_size = 2000",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA foreign_keys = ON",
		"PRAGMA recursive_triggers = ON",
		"PRAGMA busy_timeout = 100",
		"PRAGMA secure_delete = ON",
		"PRAGMA wal_checkpoint(PASSIVE)",
	)
}

// TestBattery_JsonbDeep exercises the JSONB text↔binary conversion,
// validity walker, path parsing and edit functions.
func TestBattery_JsonbDeep(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT json_valid('{\"a\":1}')",
		"SELECT json_valid('{bad')",
		"SELECT json_valid('null')",
		"SELECT jsonb_valid('{\"a\":1}')",
		"SELECT jsonb_valid(jsonb('{\"a\":1}'))",
		"SELECT jsonb_valid(jsonb('\"x\"'))",
		"SELECT jsonb(json('{\"a\":[1,2,3],\"b\":\"c\"}'))",
		"SELECT jsonb('1.5')",
		"SELECT jsonb('1e999')",
		"SELECT jsonb('123456789012345678901234567890')",
		"SELECT jsonb('-0')",
		"SELECT jsonb('[1,2,3]')",
		"SELECT jsonb('{\"a\":{\"b\":[true,false,null]}}')",
		"SELECT jsonb('\"\\\\u0041\"')",
		"SELECT jsonb('\"a\\\\nb\"')",
		"SELECT jsonb_extract(jsonb('{\"a\":[1,2]}'), '$.a[0]')",
		"SELECT jsonb_extract(jsonb('{\"a\":{\"b\":\"c\"}}'), '$.a.b')",
		"SELECT jsonb_extract(jsonb('{\"a\":[{\"b\":2}]}'), '$.a[0].b')",
		"SELECT jsonb_set(jsonb('{\"a\":1}'), '$.a', '2')",
		"SELECT jsonb_insert(jsonb('{\"a\":[1,3]}'), '$.a[1]', '2')",
		"SELECT jsonb_remove(jsonb('{\"a\":1,\"b\":2}'), '$.b')",
		"SELECT jsonb_replace(jsonb('{\"a\":1}'), '$.a', '9')",
		"SELECT jsonb_patch(jsonb('{\"a\":1}'), jsonb('{\"b\":2}'))",
		"SELECT jsonb_type(jsonb('[1,\"a\",null]'))",
		"SELECT jsonb_array_length(jsonb('[1,2,3]'))",
		"SELECT jsonb_array(jsonb('1'), jsonb('2'))",
		"SELECT jsonb_object('a', jsonb('1'))",
		"SELECT json_extract(jsonb('{\"a\":1}'), '$.a')",
		"SELECT json_type(jsonb('{\"a\":1}'), '$.a')",
		"SELECT json_valid(jsonb('{\"a\":1}'))",
		"SELECT json_error_position('{bad')",
		"SELECT json_pretty('{\"a\":[1,2]}')",
		"SELECT json_quote('a\"b\\\\c')",
		"SELECT json_quote(char(10) || char(9))",
		"SELECT json_array(1, 'a', null)",
		"SELECT json_object('a', 1, 'b', 2)",
		"SELECT json_array_length('[1,2,3]')",
		"SELECT json_extract('{\"a\":[10,20,30]}', '$.a[1]')",
		"SELECT json_extract('{\"a\":[10,20,30]}', '$.a[#-1]')",
		"SELECT json_extract('{\"a\":{\"b\":[1,2]}}', '$.**.b')",
		"SELECT json_extract('{\"a\":[1,2,3]}', '$.*')",
	)
}

// TestBattery_DateTimeModifiers6 sweeps date/time modifiers and formats.
func TestBattery_DateTimeModifiers6(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT datetime('2024-01-15 12:30:45')",
		"SELECT datetime('2024-01-15 12:30')",
		"SELECT date('2024-01-15')",
		"SELECT time('12:30:45')",
		"SELECT datetime('2024-02-30')",
		"SELECT datetime('2024-06-31 23:59:59')",
		"SELECT datetime('2024-01-31', 'startofmonth')",
		"SELECT date('2024-05-15', 'startofyear')",
		"SELECT datetime('2024-05-15 10:00:00', 'startofday')",
		"SELECT datetime('2024-05-15', '+1 month')",
		"SELECT datetime('2024-01-31', '+1 month')",
		"SELECT datetime('2024-01-01', '-1 day')",
		"SELECT datetime('2024-01-01 12:00:00', '+30 minutes')",
		"SELECT datetime('2024-01-01', 'weekday 1')",
		"SELECT date('2024-01-01', 'weekday 0')",
		"SELECT datetime(1700000000, 'unixepoch')",
		"SELECT datetime(1700000000.5, 'unixepoch')",
		"SELECT date('now', 'utc')",
		"SELECT datetime('2024-01-01', 'localtime')",
		"SELECT julianday('2024-01-01')",
		"SELECT unixepoch('2024-01-01')",
		"SELECT strftime('%Y-%m-%d', '2024-01-01')",
		"SELECT strftime('%s', '2024-01-01')",
		"SELECT strftime('%W', '2024-01-01')",
		"SELECT strftime('%w', '2024-01-01')",
		"SELECT strftime('%j', '2024-01-01')",
		"SELECT strftime('%H:%M:%S', '12:30:45')",
		"SELECT date('2024-01-01 12:00:00')",
		"SELECT datetime('now')",
		"SELECT date('now')",
		"SELECT time('now')",
		"SELECT datetime('2023-02-28', '+1 day')",
		"SELECT date('2024-12-31', '+1 day')",
	)
}

// TestBattery_AlterVariants covers ALTER TABLE rewrites that touch FK
// references, indexes, generated columns and defaults.
func TestBattery_AlterVariants(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE parent(id INTEGER PRIMARY KEY, name TEXT)",
		"CREATE TABLE child(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES parent(id) ON DELETE CASCADE, note TEXT)",
		"CREATE TABLE fkchild(c INTEGER REFERENCES parent)",
		"CREATE INDEX idx_child ON child(pid)",
		"CREATE TABLE gen(a INTEGER, b INTEGER GENERATED ALWAYS AS (a * 2) VIRTUAL, c INTEGER GENERATED ALWAYS AS (a + 1) STORED)",
		"INSERT INTO parent VALUES (1, 'p1'), (2, 'p2')",
		"INSERT INTO child VALUES (10, 1, 'c1'), (11, 2, 'c2')",
		"INSERT INTO fkchild VALUES (1)",
		"INSERT INTO gen(a) VALUES (5), (6)",
		"ALTER TABLE parent RENAME COLUMN name TO label",
		"ALTER TABLE child RENAME COLUMN pid TO parent_id",
		"ALTER TABLE parent RENAME TO parents",
		"ALTER TABLE gen ADD COLUMN d INTEGER DEFAULT 7",
		"ALTER TABLE child ADD COLUMN extra TEXT DEFAULT 'x'",
	)
	batteryDrain(t, db,
		"SELECT * FROM child",
		"SELECT * FROM gen",
		"SELECT * FROM parents",
		"SELECT * FROM fkchild",
	)
	batteryOK(t, db,
		"ALTER TABLE child DROP COLUMN extra",
		"ALTER TABLE gen DROP COLUMN c",
	)
}

// TestBattery_GeneratedColumns exercises generated-column analysis and
// computation paths, including rejections.
func TestBattery_GeneratedColumns(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE gok(a INTEGER, b INTEGER GENERATED ALWAYS AS (abs(a)) VIRTUAL, c TEXT GENERATED ALWAYS AS ('v' || a) STORED)",
		"INSERT INTO gok(a) VALUES (3), (-5)",
		"CREATE INDEX idx_gok ON gok(b)",
		"CREATE TABLE gdeps(x INTEGER, y INTEGER GENERATED ALWAYS AS (x * 2), z INTEGER GENERATED ALWAYS AS (y + 1))",
		"INSERT INTO gdeps(x) VALUES (4)",
	)
	batteryDrain(t, db,
		"SELECT b, c FROM gok ORDER BY a",
		"SELECT y, z FROM gdeps",
	)
	batteryErr(t, db, "CREATE TABLE gbad(a INTEGER, r INTEGER GENERATED ALWAYS AS (rowid))", "rowid")
	batteryErr(t, db, "CREATE TABLE gbad2(a INTEGER, r INTEGER GENERATED ALWAYS AS (random()))", "non-deterministic")
	batteryErr(t, db, "CREATE TABLE gcyc(a INTEGER, b INTEGER GENERATED ALWAYS AS (c), c INTEGER GENERATED ALWAYS AS (b))", "cycle")
	batteryErr(t, db, "CREATE TABLE gpk(a INTEGER, b INTEGER GENERATED ALWAYS AS (a + 1) PRIMARY KEY)", "PRIMARY KEY")
}

// TestBattery_Defaults covers DEFAULT expressions and DEFAULT VALUES.
func TestBattery_Defaults(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE def(a INTEGER DEFAULT 5, b TEXT DEFAULT 'x', c REAL DEFAULT 1.5, d INTEGER DEFAULT (abs(-3)))",
		"INSERT INTO def(a) VALUES (1)",
		"INSERT INTO def DEFAULT VALUES",
		"INSERT INTO def(a, b) VALUES (2, 'y')",
	)
	batteryErr(t, db, "INSERT INTO def VALUES (1)", "1 values for 4 columns")
	batteryDrain(t, db,
		"SELECT * FROM def ORDER BY a",
		"SELECT a, b, c, d FROM def WHERE a = 1",
	)
}

// TestBattery_WithoutRowID covers WITHOUT ROWID table DML.
func TestBattery_WithoutRowID(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wr(a TEXT PRIMARY KEY, b INTEGER) WITHOUT ROWID",
		"CREATE TABLE wr2(a INTEGER, b TEXT, PRIMARY KEY (a, b)) WITHOUT ROWID",
		"INSERT INTO wr VALUES ('x', 1), ('y', 2)",
		"INSERT INTO wr2 VALUES (1, 'a'), (1, 'b')",
		"UPDATE wr SET b = 3 WHERE a = 'x'",
		"UPDATE wr SET b = b + 1",
		"DELETE FROM wr WHERE a = 'y'",
		"DELETE FROM wr2 WHERE a = 1 AND b = 'a'",
		"INSERT OR REPLACE INTO wr VALUES ('x', 9)",
	)
	batteryVal(t, db, "SELECT count(*) FROM wr", int64(1))
	batteryVal(t, db, "SELECT count(*) FROM wr2", int64(1))
	batteryDrain(t, db,
		"SELECT * FROM wr ORDER BY a",
		"SELECT * FROM wr2",
	)
}

// TestBattery_Triggers6 covers trigger program shapes and RAISE handling.
func TestBattery_Triggers6(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE log(id INTEGER PRIMARY KEY AUTOINCREMENT, msg TEXT)",
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE TRIGGER trg_ins AFTER INSERT ON t BEGIN INSERT INTO log(msg) VALUES ('ins:' || NEW.a || ':' || NEW.b); END",
		"CREATE TRIGGER trg_upd AFTER UPDATE OF b ON t BEGIN INSERT INTO log(msg) VALUES ('upd:' || OLD.b || '->' || NEW.b); END",
		"CREATE TRIGGER trg_del BEFORE DELETE ON t BEGIN INSERT INTO log(msg) VALUES ('del:' || OLD.a); END",
		"INSERT INTO t VALUES (1, 'x')",
		"UPDATE t SET b = 'y' WHERE a = 1",
		"DELETE FROM t WHERE a = 1",
		"CREATE VIEW v AS SELECT a, b FROM t",
		"CREATE TRIGGER trg_io INSTEAD OF INSERT ON v BEGIN INSERT INTO t VALUES (NEW.a, NEW.b); END",
		"INSERT INTO v VALUES (5, 'z')",
		"CREATE TRIGGER trg_raise BEFORE INSERT ON t BEGIN SELECT RAISE(ABORT, 'no insert'); END",
	)
	batteryVal(t, db, "SELECT count(*) FROM log", int64(4))
	batteryErr(t, db, "INSERT INTO t VALUES (9, 'x')", "no insert")
	batteryOK(t, db, "DROP TRIGGER trg_raise")
	batteryOK(t, db, "INSERT INTO t VALUES (9, 'x')")
	batteryOK(t, db,
		"CREATE TABLE t2(a INTEGER)",
		"CREATE TRIGGER trg_skip BEFORE INSERT ON t2 BEGIN SELECT RAISE(IGNORE); END",
		"INSERT INTO t2 VALUES (1)",
	)
	batteryVal(t, db, "SELECT count(*) FROM t2", int64(0))
	batteryDrain(t, db, "SELECT msg FROM log ORDER BY id")
}

// TestBattery_RecursiveCte covers recursive CTE plans whose self-reference
// is wrapped in filter/project/sort/aggregate operators.
func TestBattery_RecursiveCte(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 5) SELECT sum(x) FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x * 2 FROM c WHERE x < 100) SELECT count(*) FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION SELECT x + 1 FROM c WHERE x < 4) SELECT count(*) FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 8 LIMIT 5) SELECT count(*) FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 6) SELECT group_concat(x, ',') FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 4) SELECT max(x) FROM c WHERE x % 2 = 0",
	)
}

// TestBattery_ExternalSort forces the external-merge sort spill path with
// more than 2 MiB of sort keys.
func TestBattery_ExternalSort(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE big(x INTEGER, y TEXT)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare("INSERT INTO big VALUES (?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	pad := strings.Repeat("x", 1024)
	for i := 0; i < 4000; i++ {
		if _, err := stmt.Exec(i, pad); err != nil {
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	batteryDrain(t, db,
		"SELECT x FROM big ORDER BY x DESC LIMIT 5",
		"SELECT x, y FROM big ORDER BY y, x LIMIT 5",
		"SELECT DISTINCT x FROM big ORDER BY x LIMIT 5",
		"SELECT y FROM big ORDER BY x LIMIT 3",
	)
}

// TestBattery_MultiPageDrop exercises the b-tree page-free walker with
// multi-level table and index trees.
func TestBattery_MultiPageDrop(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE bigt(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE UNIQUE INDEX idx_bigt ON bigt(b)",
	)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare("INSERT INTO bigt VALUES (?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		if _, err := stmt.Exec(i, strings.Repeat("v", 40)+itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	batteryOK(t, db,
		"DELETE FROM bigt WHERE a % 3 = 0",
		"DROP TABLE bigt",
	)
	batteryScan(t, db, "PRAGMA freelist_count")
}

// TestBattery_IndexSplit covers index page splits, lookups and deletes
// through a large unique index.
func TestBattery_IndexSplit(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE it(a INTEGER, b TEXT)",
		"CREATE UNIQUE INDEX idx_it ON it(b)",
		"CREATE INDEX idx_it2 ON it(a, b)",
	)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare("INSERT INTO it VALUES (?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8000; i++ {
		if _, err := stmt.Exec(i%97, itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	batteryDrain(t, db,
		"SELECT b FROM it WHERE b = '1234'",
		"SELECT a, b FROM it WHERE a = 5 AND b >= '1000' AND b < '1100'",
		"SELECT b FROM it WHERE b > '7000' ORDER BY b LIMIT 5",
	)
	batteryVal(t, db, "SELECT count(*) FROM it WHERE a = 3", int64(8000/97+1))
	batteryOK(t, db, "DELETE FROM it WHERE a = 5")
	batteryVal(t, db, "SELECT count(*) FROM it", int64(8000-(8000/97+1)))
}

// TestBattery_Fts5QueryForms exercises the FTS5 MATCH expression grammar.
func TestBattery_Fts5QueryForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE docs USING fts5(title, body)",
		"INSERT INTO docs VALUES ('the quick brown fox', 'jumps over the lazy dog')",
		"INSERT INTO docs VALUES ('hello world', 'the quick rabbit')",
		"INSERT INTO docs VALUES ('alpha', 'beta gamma')",
	)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'quick'", 2)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'quick OR hello'", 2)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'quick NOT hello'", 1)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'title:quick'", 1)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH '\"quick brown\"'", 1)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'qui*'", 2)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'NEAR(quick brown)'", 1)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH '^the'", 2)
}

// TestBattery_RTreeOps covers RTree update/delete and box queries.
func TestBattery_RTreeOps(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE rt USING rtree(id, minX, maxX, minY, maxY)",
		"INSERT INTO rt VALUES (1, 0, 10, 0, 10), (2, 5, 15, 5, 15), (3, 20, 30, 20, 30)",
		"UPDATE rt SET minX = 2, maxX = 12 WHERE id = 1",
		"DELETE FROM rt WHERE id = 3",
	)
	batteryRows(t, db, "SELECT id FROM rt WHERE minX >= 0 AND maxX <= 20", 2)
	batteryRows(t, db, "SELECT id FROM rt WHERE minX <= 10 AND maxX >= 5 AND minY <= 10 AND maxY >= 5", 2)
}

// TestBattery_VtabInsertSelect routes INSERT ... SELECT into a virtual
// table and runs FTS5 maintenance commands.
func TestBattery_VtabInsertSelect(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE src(id INTEGER, txt TEXT)",
		"INSERT INTO src VALUES (1, 'alpha beta'), (2, 'gamma delta')",
		"CREATE VIRTUAL TABLE docs USING fts5(body)",
		"INSERT INTO docs(body) SELECT txt FROM src WHERE id > 0",
	)
	batteryRows(t, db, "SELECT rowid FROM docs WHERE docs MATCH 'alpha'", 1)
	batteryOK(t, db,
		"INSERT INTO docs(docs) VALUES('optimize')",
		"INSERT INTO docs(docs) VALUES('integrity-check')",
	)
}

// TestBattery_AutoVacuum runs a full-auto-vacuum database through DML and
// VACUUM so the pager autovacuum paths execute.
func TestBattery_AutoVacuum(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA auto_vacuum = FULL",
		"CREATE TABLE av(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE TABLE av2(a INTEGER PRIMARY KEY, b TEXT)",
		"INSERT INTO av VALUES (1, 'x'), (2, 'y'), (3, 'z')",
		"INSERT INTO av2 VALUES (1, 'a'), (2, 'b'), (3, 'c')",
		"DELETE FROM av WHERE a IN (1, 3)",
		"VACUUM",
	)
	batteryDrain(t, db, "SELECT * FROM av")
	batteryScan(t, db,
		"PRAGMA auto_vacuum",
		"PRAGMA freelist_count",
		"PRAGMA page_count",
	)
}

// TestBattery_NumericEdges hits numeric operator edge cases.
func TestBattery_NumericEdges(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT 7 % 0",
		"SELECT 7.5 % 2",
		"SELECT 7.5 % 0",
		"SELECT -9223372036854775808 % -1",
		"SELECT 5 % -2",
		"SELECT 1.0 / 0",
		"SELECT -1.0 / 0",
		"SELECT 1e308 * 10",
		"SELECT 9223372036854775807 + 1",
		"SELECT -9223372036854775808 - 1",
		"SELECT 3 % 1.5",
	)
}
