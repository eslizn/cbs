package driver_test

// Gap-closing battery tests (task 52) part 18: trigger firing paths,
// foreign-key actions, WITHOUT ROWID updates, STRICT tables, generated
// columns and ALTER TABLE rewrite variants.

import (
	"testing"
)

func TestBattery18_TriggerMatrix(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE log(id INTEGER, msg TEXT)",
		"CREATE TABLE tgt(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)",
		"CREATE TRIGGER trg_bi BEFORE INSERT ON tgt BEGIN INSERT INTO log VALUES (1, NEW.b); END",
		"CREATE TRIGGER trg_ai AFTER INSERT ON tgt BEGIN INSERT INTO log VALUES (2, NEW.b); END",
		"CREATE TRIGGER trg_bu BEFORE UPDATE ON tgt BEGIN INSERT INTO log VALUES (3, NEW.b || OLD.b); END",
		"CREATE TRIGGER trg_au AFTER UPDATE OF b ON tgt BEGIN INSERT INTO log VALUES (4, NEW.b); END",
		"CREATE TRIGGER trg_bd BEFORE DELETE ON tgt BEGIN INSERT INTO log VALUES (5, OLD.b); END",
		"CREATE TRIGGER trg_ad AFTER DELETE ON tgt BEGIN INSERT INTO log VALUES (6, OLD.b); END",
		"INSERT INTO tgt VALUES (1, 'x', 10)",
		"UPDATE tgt SET b = 'y' WHERE a = 1",
		"DELETE FROM tgt WHERE a = 1",
	)
	batteryScan(t, db, "SELECT count(*) FROM log")
}

func TestBattery18_TriggerIgnore(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t2(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE TRIGGER trg_ign BEFORE INSERT ON t2 BEGIN SELECT RAISE(IGNORE); END",
		"CREATE TRIGGER trg_ign_d BEFORE DELETE ON t2 BEGIN SELECT RAISE(IGNORE); END",
		"CREATE TRIGGER trg_ign_u BEFORE UPDATE ON t2 BEGIN SELECT RAISE(IGNORE); END",
		"INSERT INTO t2 VALUES (1, 'x')",
		"INSERT INTO t2 VALUES (2, 'y')",
		"UPDATE t2 SET b = 'z' WHERE a = 1",
		"DELETE FROM t2 WHERE a = 2",
	)
	batteryScan(t, db, "SELECT count(*) FROM t2")
}

func TestBattery18_TriggerBodyStatements(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE src(a INTEGER)",
		"CREATE TABLE dst(a INTEGER)",
		"CREATE TABLE cnt(n INTEGER)",
		"INSERT INTO cnt VALUES (0)",
		"CREATE TRIGGER trg_copy AFTER INSERT ON src BEGIN INSERT INTO dst VALUES (NEW.a); UPDATE cnt SET n = n + 1; DELETE FROM dst WHERE a = NEW.a; END",
		"INSERT INTO src VALUES (1), (2), (3)",
	)
	batteryScan(t, db, "SELECT count(*) FROM dst", "SELECT n FROM cnt")
}

func TestBattery18_ForeignKeyActions(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA foreign_keys = ON",
		"CREATE TABLE parent(a INTEGER, b INTEGER, PRIMARY KEY (a, b)) WITHOUT ROWID",
		"CREATE TABLE child(a INTEGER, b INTEGER, c TEXT, FOREIGN KEY (a, b) REFERENCES parent(a, b) ON DELETE CASCADE ON UPDATE CASCADE)",
		"CREATE TABLE parent2(a INTEGER, b INTEGER, PRIMARY KEY (a, b)) WITHOUT ROWID",
		"CREATE TABLE child2(a INTEGER, b INTEGER, c TEXT, FOREIGN KEY (a, b) REFERENCES parent2(a, b) ON DELETE SET NULL)",
		"INSERT INTO parent VALUES (1, 1), (2, 2)",
		"INSERT INTO child VALUES (1, 1, 'x'), (2, 2, 'y')",
		"INSERT INTO parent2 VALUES (1, 1)",
		"INSERT INTO child2 VALUES (1, 1, 'p')",
		"UPDATE parent SET a = 10 WHERE a = 1",
		"DELETE FROM parent WHERE a = 2",
		"DELETE FROM parent2 WHERE a = 1",
	)
	batteryScan(t, db, "SELECT count(*) FROM child", "SELECT count(*) FROM child2")
}
func TestBattery18_WithoutRowidUpdateStrict(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wu(a INTEGER PRIMARY KEY, b TEXT, c INTEGER GENERATED ALWAYS AS (length(b)) STORED) WITHOUT ROWID",
		"INSERT INTO wu(a, b) VALUES (1, 'abc'), (2, 'de')",
		"UPDATE wu SET b = 'longer' WHERE a = 1",
		"UPDATE wu SET a = 5 WHERE a = 2",
		"CREATE TABLE st(a INTEGER PRIMARY KEY, b TEXT NOT NULL) STRICT",
		"INSERT INTO st VALUES (1, 'ok')",
		"UPDATE st SET b = 'new' WHERE a = 1",
	)
	batteryScan(t, db, "SELECT c FROM wu WHERE a = 1", "SELECT b FROM st WHERE a = 1")
}

func TestBattery18_IndexWhereWithoutRowid(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE iw(a INTEGER PRIMARY KEY, b TEXT, c INTEGER) WITHOUT ROWID",
		"INSERT INTO iw VALUES (1, 'x', 5), (2, 'y', NULL)",
		"CREATE INDEX iw_c ON iw(c) WHERE c > 0",
		"CREATE INDEX iw_ab ON iw(a, b)",
	)
	batteryScan(t, db, "SELECT a FROM iw WHERE c > 0", "SELECT b FROM iw WHERE a = 2")
}

func TestBattery18_AlterRewriteVariants(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE ar(a, bcol, c, CHECK (c > 0))",
		"INSERT INTO ar VALUES (1, 2, 3)",
		"ALTER TABLE ar RENAME COLUMN bcol TO b",
		"ALTER TABLE ar RENAME TO ar2",
	)
	batteryDrain(t, db, "SELECT * FROM ar2")
}
