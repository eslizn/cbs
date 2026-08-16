package driver_test

// Gap-closing battery tests (task 52) part 5: printf deep formats, JSON/JSONB
// path and edit variants, ALTER TABLE rewrites, triggers, foreign keys,
// window frames, CTE shapes, UPSERT modes and driver error paths.

import (
	"fmt"
	"testing"
)

// TestBattery_PrintfDeep sweeps the printf format machinery beyond the
// common flags: Inf/NaN rendering, %c codepoints, %q/%Q/%w escaping,
// numeric prefixes and unicode-aware string truncation.
func TestBattery_PrintfDeep(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		`SELECT printf('%020f', 1e999)`,
		`SELECT printf('%+f', 1e999)`,
		`SELECT printf('%+d', 42)`,
		`SELECT printf('% d', 42)`,
		`SELECT printf('%05d', -42)`,
		`SELECT printf('%5d', -42)`,
		`SELECT printf('%o', 8)`,
		`SELECT printf('%x', 255)`,
		`SELECT printf('%X', 255)`,
		`SELECT printf('%u', -1)`,
		`SELECT printf('%i', 3.9)`,
		`SELECT printf('%d', '12abc')`,
		`SELECT printf('%d', 'abc12')`,
		`SELECT printf('%.0f', 2.5)`,
		`SELECT printf('%.1f', 2.5)`,
		`SELECT printf('%e', 1e300)`,
		`SELECT printf('%E', 1e300)`,
		`SELECT printf('%g', 1e-7)`,
		`SELECT printf('%g', 1e15)`,
		`SELECT printf('%s', NULL)`,
		`SELECT printf('%Q', NULL)`,
		`SELECT printf('%Q', char(10))`,
		`SELECT printf('%Q', char(9)||'a')`,
		`SELECT printf('%q', 'a''b')`,
		`SELECT printf('%q', 'a\b')`,
		`SELECT printf('%w', 'a"b')`,
		`SELECT printf('%c', 0x1F600)`,
		`SELECT printf('%2.3c', 65)`,
		`SELECT printf('%p', 42)`,
		`SELECT printf('%s', 'héllo')`,
		`SELECT printf('%.3s', 'héllo')`,
		`SELECT printf('%3s', 'é')`,
		`SELECT printf('%5s|', 'ab')`,
		`SELECT printf('%#x', 255)`,
		`SELECT printf('%#o', 8)`,
		`SELECT printf('%08.2f', -3.14159)`,
		`SELECT printf('%+08.2f', 3.14159)`,
		`SELECT printf('% .0f', 3.14159)`,
		`SELECT printf('%-+8.2f|', 3.14)`,
		`SELECT printf('%%,')`,
		`SELECT printf('abc')`,
		`SELECT printf('%d')`,
		`SELECT printf('%d', NULL)`,
		`SELECT printf('%f', 0.0/0.0)`,
	)
}

// TestBattery_JSONDeep covers json1/jsonb edit, path, unicode and table
// functions beyond the common extract cases.
func TestBattery_JSONDeep(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		`SELECT json_set('{"a":1}', '$.a', 2)`,
		`SELECT json_set('{"a":{"b":1}}', '$.a.b', 9)`,
		`SELECT json_set('{"a":1}', '$.b', 2)`,
		`SELECT json_set('[1,2]', '$[#]', 3)`,
		`SELECT json_set('[1,[2]]', '$[1][#]', 9)`,
		`SELECT json_replace('{"a":1}', '$.a', 5)`,
		`SELECT json_insert('{"a":1}', '$.a', 5)`,
		`SELECT json_insert('{"a":1}', '$.b', 5)`,
		`SELECT json_remove('{"a":1,"b":2,"c":3}', '$.b', '$.c')`,
		`SELECT json_remove('[1,2,3]', '$[1]')`,
		`SELECT json_patch('{"a":1}', '{"b":2}')`,
		`SELECT json_patch('{"a":1}', '{"a":null}')`,
		`SELECT json_type('{"a":1}', '$.a')`,
		`SELECT json_type('[1,2]', '$[1]')`,
		`SELECT json_array_length('[1,2,3]', '$')`,
		`SELECT json_valid('{bad')`,
		`SELECT json_valid('{"a":1}', 2)`,
		`SELECT json_valid('{"a":1}', 8)`,
		`SELECT json_error_position('{bad json')`,
		`SELECT json_quote('str')`,
		`SELECT json_extract('{"a":[1,2]}', '$.a', '$.a[1]')`,
		`SELECT json_extract('{"a":"\u00e9\u0041"}', '$.a')`,
		`SELECT json_extract('{"a":"\ud83d\ude00"}', '$.a')`,
		`SELECT json('{"a": 1, "b": [true, null, 1.5e2]}')`,
		`SELECT json('{"a":1,}')`,
		`SELECT json_object('k', 1, 'j', json('{"x":2}'))`,
		`SELECT json_array(1, 'two', json_array(3))`,
		`SELECT json_group_array(x) FROM (SELECT 1 x UNION ALL SELECT 2)`,
		`SELECT json_group_object(k, v) FROM (SELECT 'a' k, 1 v UNION ALL SELECT 'b', 2)`,
	)
	batteryScan(t, db,
		`SELECT jsonb('{"a":[1,2]}')`,
		`SELECT jsonb_extract('{"a":[1,2]}', '$.a[1]')`,
		`SELECT json(jsonb('{"a":1}'))`,
		`SELECT jsonb_type('{"a":1}', '$.a')`,
		`SELECT jsonb_array_length('{"a":[1,2,3]}', '$.a')`,
		`SELECT jsonb_valid('{"a":1}')`,
		`SELECT jsonb_set('{"a":1}', '$.a', 2)`,
		`SELECT jsonb_replace('{"a":1}', '$.a', 2)`,
		`SELECT jsonb_insert('{"a":1}', '$.b', 2)`,
		`SELECT jsonb_remove('{"a":1,"b":2}', '$.a')`,
		`SELECT jsonb_patch('{"a":1}', '{"b":2}')`,
		`SELECT jsonb_object('a', 1, 'b', 2)`,
		`SELECT jsonb_array(1, 2, 3)`,
		`SELECT json_extract(jsonb('{"a":{"b":7}}'), '$.a.b')`,
	)
	// json_each / json_tree table functions with path args.
	batteryRows(t, db, "SELECT key FROM json_each('{\"a\":1,\"b\":2}')", 2)
	batteryRows(t, db, "SELECT key FROM json_tree('{\"a\":[1,2]}')", 4)
	batteryRows(t, db, "SELECT value FROM json_each('[10,20,30]', '$')", 3)
	batteryRows(t, db, "SELECT value FROM json_tree('{\"a\":{\"b\":1}}', '$.a')", 2)
}

// TestBattery_AlterRewrite covers ALTER TABLE variants that rewrite SQL
// (DROP/RENAME COLUMN with dependent objects, WITHOUT ROWID tables).
func TestBattery_AlterRewrite(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE aw(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)",
		"CREATE VIEW aw_v AS SELECT a, b FROM aw",
		"CREATE INDEX aw_b ON aw(b)",
		"CREATE TRIGGER aw_t AFTER INSERT ON aw BEGIN UPDATE aw SET b = NEW.b WHERE a = NEW.a; END",
		"INSERT INTO aw VALUES (1, 'x', 0)",
		"INSERT INTO aw VALUES (2, 'y', 0)",
		"ALTER TABLE aw DROP COLUMN c",
	)
	batteryRows(t, db, "SELECT a FROM aw_v", 2)
	batteryOK(t, db,
		"ALTER TABLE aw RENAME COLUMN b TO b2",
		"ALTER TABLE aw RENAME TO aw2",
		"INSERT INTO aw2 VALUES (3, 'z')",
		"ALTER TABLE aw2 ADD COLUMN d INTEGER DEFAULT 7",
		"ALTER TABLE aw2 ADD COLUMN e TEXT",
	)
	batteryVal(t, db, "SELECT d FROM aw2 WHERE a = 3", int64(7))
	batteryRows(t, db, "SELECT a FROM aw2 WHERE e IS NULL", 3)

	// WITHOUT ROWID ALTER with auto-index rebuild.
	batteryOK(t, db,
		"CREATE TABLE awr(a TEXT PRIMARY KEY, b INTEGER, c TEXT) WITHOUT ROWID",
		"INSERT INTO awr VALUES ('a', 1, 'x'), ('b', 2, 'y')",
		"CREATE INDEX awr_b ON awr(b)",
		"ALTER TABLE awr DROP COLUMN c",
		"ALTER TABLE awr RENAME COLUMN b TO bb",
	)
	batteryVal(t, db, "SELECT bb FROM awr WHERE a = 'a'", int64(1))

	// Generated column rewrites on rename.
	batteryOK(t, db,
		"CREATE TABLE awg(a INTEGER, b INTEGER AS (a + 1) STORED)",
		"INSERT INTO awg(a) VALUES (5)",
		"ALTER TABLE awg RENAME COLUMN a TO a2",
	)
	batteryVal(t, db, "SELECT b FROM awg", int64(6))
}

// TestBattery_Triggers covers trigger bodies, WHEN clauses, RAISE and
// recursive triggers.
func TestBattery_Triggers(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE tg(id INTEGER PRIMARY KEY, v TEXT, n INTEGER DEFAULT 0)",
		"CREATE TABLE tg_log(id INTEGER, msg TEXT)",
		"CREATE TRIGGER tg_i AFTER INSERT ON tg WHEN NEW.v != 'skip' BEGIN INSERT INTO tg_log VALUES (NEW.id, 'i:'||NEW.v); END",
		"CREATE TRIGGER tg_u AFTER UPDATE OF v ON tg BEGIN INSERT INTO tg_log VALUES (NEW.id, 'u:'||NEW.v); END",
		"CREATE TRIGGER tg_d AFTER DELETE ON tg BEGIN INSERT INTO tg_log VALUES (OLD.id, 'd'); END",
		"INSERT INTO tg VALUES (1, 'a', 0)",
		"INSERT INTO tg VALUES (2, 'skip', 0)",
		"UPDATE tg SET v = 'b' WHERE id = 1",
		"DELETE FROM tg WHERE id = 2",
	)
	batteryVal(t, db, "SELECT count(*) FROM tg_log", int64(3))
	batteryOK(t, db,
		"CREATE TRIGGER tg_abort BEFORE INSERT ON tg BEGIN SELECT RAISE(ABORT, 'boom'); END",
	)
	batteryErr(t, db, "INSERT INTO tg VALUES (10, 'z', 0)", "boom")
	batteryOK(t, db,
		"DROP TRIGGER tg_abort",
		"CREATE TRIGGER tg_ignore BEFORE INSERT ON tg BEGIN SELECT RAISE(IGNORE); END",
		"INSERT INTO tg VALUES (9, 'z', 0)",
	)
	batteryRows(t, db, "SELECT id FROM tg WHERE id = 9", 0)
	batteryOK(t, db,
		"CREATE TABLE tg_p(a, b)",
		"CREATE VIEW tg_pv AS SELECT a, b FROM tg_p",
		"CREATE TRIGGER tg_inst INSTEAD OF INSERT ON tg_pv BEGIN INSERT INTO tg_log VALUES (99, 'inst:'||NEW.b); END",
		"INSERT INTO tg_pv VALUES (1, 'x')",
	)
	batteryVal(t, db, "SELECT msg FROM tg_log WHERE id = 99", "inst:x")
	batteryOK(t, db,
		"PRAGMA recursive_triggers = ON",
		"CREATE TABLE tg_r(id INTEGER PRIMARY KEY, v TEXT)",
		"CREATE TRIGGER tg_r1 AFTER INSERT ON tg_r WHEN length(NEW.v) < 3 BEGIN INSERT INTO tg_r(v) SELECT NEW.v || '*'; END",
		"INSERT INTO tg_r(v) VALUES ('a')",
	)
	batteryRows(t, db, "SELECT id FROM tg_r", 3)
}

// TestBattery_ForeignKeys covers FK actions and child-table rewrites.
func TestBattery_ForeignKeys(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA foreign_keys = ON",
		"CREATE TABLE fk_p(id INTEGER PRIMARY KEY, v TEXT)",
		"CREATE TABLE fk_c(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES fk_p(id) ON DELETE CASCADE ON UPDATE CASCADE)",
		"CREATE TABLE fk_n(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES fk_p(id) ON DELETE SET NULL ON UPDATE SET NULL)",
		"CREATE TABLE fk_r(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES fk_p(id) ON DELETE RESTRICT)",
		"INSERT INTO fk_p VALUES (1, 'a'), (2, 'b')",
		"INSERT INTO fk_c VALUES (10, 1), (11, 2)",
		"INSERT INTO fk_n VALUES (20, 1)",
		"INSERT INTO fk_r VALUES (30, 2)",
		"UPDATE fk_p SET id = 5 WHERE id = 1",
	)
	batteryVal(t, db, "SELECT pid FROM fk_c WHERE id = 10", int64(5))
	batteryOK(t, db, "DELETE FROM fk_p WHERE id = 5")
	batteryRows(t, db, "SELECT id FROM fk_c", 1)
	batteryRows(t, db, "SELECT id FROM fk_n WHERE pid IS NULL", 1)
	batteryErr(t, db, "DELETE FROM fk_p WHERE id = 2", "FOREIGN KEY")
	batteryErr(t, db, "INSERT INTO fk_c VALUES (99, 12345)", "FOREIGN KEY")
}

// TestBattery_DateTimeDeep covers date/time modifiers and strftime codes.
func TestBattery_DateTimeDeep(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		`SELECT datetime('2020-02-29 12:00:00', 'start of year')`,
		`SELECT datetime('2020-02-29 12:00:00', 'start of month')`,
		`SELECT datetime('2020-02-29 12:00:00', 'start of day')`,
		`SELECT datetime('2020-02-29 12:00:00', 'start of hour')`,
		`SELECT date('2020-02-29 12:00:00', '+1 day')`,
		`SELECT date('2020-02-29 12:00:00', '-1 month')`,
		`SELECT date('2020-02-29 12:00:00', '+1 year')`,
		`SELECT date('2020-02-29 12:00:00', 'weekday 0')`,
		`SELECT date('2020-02-29 12:00:00', 'weekday 6')`,
		`SELECT date('2020-02-29 12:00:00', 'unixepoch')`,
		`SELECT datetime(1582992000, 'unixepoch')`,
		`SELECT datetime('2020-02-29 12:00:00', 'auto')`,
		`SELECT time('2020-02-29 12:34:56')`,
		`SELECT time('12:34:56')`,
		`SELECT date('2020-02-29')`,
		`SELECT julianday('2020-02-29')`,
		`SELECT strftime('%Y-%m-%d %H:%M:%S', '2020-02-29 12:00:00')`,
		`SELECT strftime('%s', '2020-02-29 12:00:00')`,
		`SELECT strftime('%j', '2020-02-29')`,
		`SELECT strftime('%w', '2020-02-29')`,
		`SELECT strftime('%W', '2020-02-29')`,
		`SELECT strftime('%U', '2020-02-29')`,
		`SELECT strftime('%V', '2020-02-29')`,
		`SELECT strftime('%J', '2020-02-29')`,
		`SELECT strftime('%f', '2020-02-29 12:00:00.5')`,
		`SELECT strftime('%d', '2020-02-05')`,
		`SELECT strftime('%m', '2020-11-05')`,
		`SELECT strftime('%Y', '2020-11-05')`,
		`SELECT unixepoch('2020-02-29 12:00:00')`,
		`SELECT datetime('2020-06-01 12:00:00', 'localtime')`,
		`SELECT datetime('2020-06-01 12:00:00', 'utc')`,
		`SELECT datetime('2020-06-01T12:00:00-03:30')`,
		`SELECT date('now')`,
		`SELECT date('now', 'start of month', '+1 day', '-1 year')`,
		`SELECT julianday('2020-02-29', '+1 day') - julianday('2020-02-29')`,
	)
}

// TestBattery_WindowAgg covers window frames, FILTER and aggregate breadth.
func TestBattery_WindowAgg(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE wa(g TEXT, v INTEGER, o INTEGER)")
	batteryOK(t, db, "INSERT INTO wa VALUES ('a', 1, 1), ('a', 2, 2), ('b', 3, 1), ('b', 4, 2), ('b', 5, 3)")
	batteryDrain(t, db,
		`SELECT sum(v) OVER (PARTITION BY g ORDER BY o ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM wa`,
		`SELECT sum(v) OVER (PARTITION BY g ORDER BY o ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wa`,
		`SELECT sum(v) OVER (PARTITION BY g ORDER BY o RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM wa`,
		`SELECT sum(v) OVER (PARTITION BY g ORDER BY o ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING) FROM wa`,
		`SELECT sum(v) OVER (ORDER BY o ROWS BETWEEN 2 PRECEDING AND 2 PRECEDING) FROM wa`,
		`SELECT row_number() OVER (ORDER BY o) FROM wa`,
		`SELECT rank() OVER (ORDER BY v) FROM wa`,
		`SELECT dense_rank() OVER (ORDER BY v) FROM wa`,
		`SELECT ntile(2) OVER (ORDER BY o) FROM wa`,
		`SELECT lag(v, 1) OVER (ORDER BY o) FROM wa`,
		`SELECT lag(v, 2, -1) OVER (ORDER BY o) FROM wa`,
		`SELECT lead(v) OVER (ORDER BY o) FROM wa`,
		`SELECT first_value(v) OVER (PARTITION BY g ORDER BY o) FROM wa`,
		`SELECT last_value(v) OVER (PARTITION BY g ORDER BY o ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM wa`,
		`SELECT nth_value(v, 2) OVER (PARTITION BY g ORDER BY o) FROM wa`,
		`SELECT count(*) FILTER (WHERE v > 2) OVER (PARTITION BY g) FROM wa`,
	)
	batteryVal(t, db, "SELECT group_concat(v, '-') FROM wa", "1-2-3-4-5")
	batteryVal(t, db, "SELECT string_agg(v, ',') FROM wa", "1,2,3,4,5")
	batteryVal(t, db, "SELECT count(DISTINCT g) FROM wa", int64(2))
	batteryVal(t, db, "SELECT total(v) FROM wa", 15.0)
	batteryScan(t, db, "SELECT min(v) FROM wa", "SELECT max(v) FROM wa")
	batteryScan(t, db,
		`SELECT sum(v) FILTER (WHERE g = 'a') FROM wa`,
		`SELECT avg(v) OVER (ORDER BY o ROWS UNBOUNDED PRECEDING) FROM wa`,
	)
}

// TestBattery_CteShapes covers multi-CTE, chained and recursive shapes.
func TestBattery_CteShapes(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		`WITH a(x) AS (SELECT 1), b(y) AS (SELECT x + 1 FROM a) SELECT * FROM b`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x * 2 FROM c WHERE x < 100) SELECT sum(x) FROM c`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 3) SELECT count(*) FROM c`,
		`WITH RECURSIVE c(x, y) AS (SELECT 1, 2 UNION ALL SELECT x + 1, y * 2 FROM c WHERE x < 4) SELECT * FROM c`,
		`WITH a(x) AS (SELECT 1) SELECT * FROM a JOIN (SELECT 2 AS y)`,
		`WITH cte(x) AS (SELECT 1 UNION ALL SELECT 2) SELECT x FROM cte ORDER BY x DESC LIMIT 1`,
		`WITH cte(x) AS (SELECT 1) SELECT * FROM cte UNION ALL SELECT 2`,
	)
}

// TestBattery_UpsertModes covers INSERT OR modes and ON CONFLICT variants.
func TestBattery_UpsertModes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE um(id INTEGER PRIMARY KEY, v TEXT UNIQUE, n INTEGER)",
		"INSERT OR REPLACE INTO um VALUES (1, 'a', 1)",
		"INSERT OR IGNORE INTO um VALUES (1, 'b', 2)",
		"INSERT OR ABORT INTO um VALUES (2, 'c', 3)",
		"REPLACE INTO um VALUES (3, 'c', 4)",
		"INSERT INTO um VALUES (4, 'd', 5) ON CONFLICT(id) DO NOTHING",
		"INSERT INTO um VALUES (4, 'e', 6) ON CONFLICT(id) DO UPDATE SET n = excluded.n WHERE um.n > 0",
		"INSERT INTO um(id, v) VALUES (5, 'f') ON CONFLICT(v) DO UPDATE SET n = 99",
	)
	batteryVal(t, db, "SELECT count(*) FROM um", int64(4))
	batteryOK(t, db,
		"UPDATE OR REPLACE um SET v = 'z' WHERE id = 1",
		"UPDATE OR IGNORE um SET id = 2 WHERE id = 5",
		"DELETE FROM um WHERE id = 2",
	)
	batteryVal(t, db, "SELECT n FROM um WHERE id = 4", int64(6))
	batteryErr(t, db, "INSERT OR FAIL INTO um VALUES (1, 'dup', 0)", "UNIQUE")
}

// TestBattery_ViewIndexDML covers view DML, index edges and vacuum/analyze.
func TestBattery_ViewIndexDML(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE vi(a INTEGER, b TEXT)",
		"CREATE VIEW vi_v AS SELECT a, b FROM vi WHERE a > 0",
		"CREATE INDEX vi_b ON vi(b)",
		"CREATE UNIQUE INDEX vi_a ON vi(a)",
		"INSERT INTO vi VALUES (1, 'x'), (2, NULL), (3, 'y')",
		"CREATE INDEX vi_ab ON vi(a, b) WHERE b IS NOT NULL",
		"ANALYZE",
		"REINDEX",
		"VACUUM",
	)
	batteryRows(t, db, "SELECT a FROM vi", 3)
	batteryErr(t, db, "INSERT INTO vi_v VALUES (4, 'z')", "view")
	batteryErr(t, db, "INSERT INTO vi VALUES (1, 'dup')", "UNIQUE")
	batteryOK(t, db, "DROP INDEX vi_ab", "CREATE TABLE vi2(a, b)")
	batteryRows(t, db, "SELECT name FROM sqlite_schema WHERE type = 'index'", 2)
	batteryOK(t, db, "DROP VIEW vi_v", "DROP TABLE vi", "DROP TABLE vi2")
}

// TestBattery_DriverPaths covers driver-level statement shapes and PRAGMAs.
func TestBattery_DriverPaths(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE dp(id INTEGER PRIMARY KEY, a, b)")
	batteryDrain(t, db,
		"PRAGMA journal_mode",
		"PRAGMA page_size",
		"PRAGMA cache_size",
		"PRAGMA auto_vacuum",
		"PRAGMA foreign_keys",
		"PRAGMA user_version",
		"PRAGMA schema_version",
		"PRAGMA table_info(um)",
		"PRAGMA index_list(um)",
		"PRAGMA index_info(um)",
		"PRAGMA freelist_count",
		"PRAGMA page_count",
		"PRAGMA integrity_check",
		"PRAGMA quick_check",
		"PRAGMA wal_checkpoint",
		"PRAGMA synchronous",
		"PRAGMA recursive_triggers",
		"PRAGMA query_only",
	)
	batteryOK(t, db, "PRAGMA user_version = 5")
	batteryOK(t, db, "BEGIN", "SAVEPOINT s1", "RELEASE s1", "SAVEPOINT s2", "ROLLBACK TO s2", "RELEASE s2", "COMMIT")
	batteryDrain(t, db,
		"EXPLAIN SELECT 1",
		"EXPLAIN QUERY PLAN SELECT 1",
		"EXPLAIN INSERT INTO dp VALUES (9, 'g', 1)",
		"EXPLAIN UPDATE dp SET a = 1 WHERE id = 9",
		"EXPLAIN DELETE FROM dp WHERE id = 9",
		"EXPLAIN CREATE TABLE xx(a)",
		"EXPLAIN DROP TABLE xx",
	)
	batteryErr(t, db, "SELECT * FROM no_such_table_xyz", "table not found")
	batteryErr(t, db, "INSERT INTO dp VALUES (1, 1, 1, 1)", "values for")
	batteryErr(t, db, "SELECT * FROM dp WHERE", "parse error")
	batteryErr(t, db, "BEGIN; COMMIT; COMMIT", "")
}

// TestBattery_InsertDefaults covers DEFAULT expressions and NULL handling.
func TestBattery_InsertDefaults(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE idt(a INTEGER PRIMARY KEY, b TEXT DEFAULT 'x', c INTEGER DEFAULT 5, d REAL DEFAULT 1.5, e BLOB DEFAULT x'00', f TEXT DEFAULT (upper('q')), g INTEGER DEFAULT NULL)",
		"INSERT INTO idt(a) VALUES (1)",
		"INSERT INTO idt VALUES (2, 'y', 3, 2.5, x'11', 'z', 7)",
		"INSERT INTO idt DEFAULT VALUES",
	)
	batteryVal(t, db, "SELECT b FROM idt WHERE a = 1", "x")
	batteryVal(t, db, "SELECT c FROM idt WHERE a = 1", int64(5))
	batteryVal(t, db, "SELECT d FROM idt WHERE a = 2", 2.5)
	batteryVal(t, db, "SELECT f FROM idt WHERE a = 1", "Q")
	batteryRows(t, db, "SELECT a FROM idt", 3)
	batteryOK(t, db,
		"CREATE TABLE idt2(a INTEGER PRIMARY KEY AUTOINCREMENT, b TEXT)",
		"INSERT INTO idt2(b) VALUES ('p')",
		"INSERT INTO idt2(b) VALUES ('q')",
	)
	batteryVal(t, db, "SELECT max(a) FROM idt2", int64(2))
}

// TestBattery_StatementPrep exercises prepared statements with varied args.
func TestBattery_StatementPrep(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE sp(a INTEGER PRIMARY KEY, b TEXT)")
	stmt, err := db.Prepare("INSERT INTO sp VALUES (?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := stmt.Exec(i, fmt.Sprintf("v%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	stmt.Close()
	rows, err := db.Query("SELECT a, b FROM sp WHERE a >= ? ORDER BY a DESC", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var a int
		var b string
		if err := rows.Scan(&a, &b); err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 4 {
		t.Fatalf("want 4 rows, got %d", n)
	}
	var id int64
	res, err := db.Exec("INSERT INTO sp VALUES (99, 'last')")
	if err != nil {
		t.Fatal(err)
	}
	id, _ = res.LastInsertId()
	if id != 99 {
		t.Fatalf("last insert id = %d", id)
	}
}
