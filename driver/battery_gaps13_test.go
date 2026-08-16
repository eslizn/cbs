package driver_test

// Gap-closing battery tests (task 52) part 13: parser DDL/DML variants --
// INSERT DEFAULT VALUES / upserts, named table and column constraints, FK
// actions, index forms with COLLATE/ASC/DESC/WHERE, generated columns,
// ALTER TABLE forms and virtual-table creation.

import (
	"testing"
)

func TestBattery13_InsertVariants(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE child(a INTEGER, b TEXT)",
		"INSERT INTO child DEFAULT VALUES",
		"INSERT INTO child DEFAULT VALUES RETURNING a",
		"INSERT INTO child(a) VALUES (5) ON CONFLICT DO NOTHING",
		"INSERT INTO child(a, b) VALUES (1, 'x') ON CONFLICT(a) DO UPDATE SET b = excluded.b",
		"INSERT OR IGNORE INTO child(a) VALUES (1)",
		"INSERT OR REPLACE INTO child(a) VALUES (1)",
		"INSERT INTO child(a) VALUES (1), (2), (3)",
		"INSERT INTO child SELECT a, b FROM child WHERE a = 1",
	)
}

func TestBattery13_TableConstraints(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE parent(id INTEGER PRIMARY KEY, x INTEGER, y INTEGER)",
		"INSERT INTO parent VALUES (1, 10, 20), (2, 30, 40)",
		"CREATE TABLE tc1(a INTEGER, b INTEGER, CONSTRAINT pk PRIMARY KEY (a, b) ON CONFLICT REPLACE)",
		"CREATE TABLE tc2(a INTEGER, CONSTRAINT uq UNIQUE (a) ON CONFLICT IGNORE)",
		"CREATE TABLE tc3(a INTEGER, CONSTRAINT ck CHECK (a > 0))",
		"CREATE TABLE tc4(a INTEGER, FOREIGN KEY (a) REFERENCES parent(id) ON DELETE CASCADE ON UPDATE SET NULL)",
		"CREATE TABLE tc5(a INTEGER, b INTEGER, CONSTRAINT fk FOREIGN KEY (a) REFERENCES parent(id) ON DELETE SET DEFAULT ON UPDATE RESTRICT)",
		"CREATE TABLE tc6(a INTEGER, CONSTRAINT fk2 FOREIGN KEY (a) REFERENCES parent(id) MATCH SIMPLE ON DELETE NO ACTION ON UPDATE SET NULL)",
		"CREATE TABLE tc7(a INTEGER, CONSTRAINT fk3 FOREIGN KEY (a) REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED)",
		"INSERT INTO tc1 VALUES (1, 2), (3, 4)",
		"INSERT INTO tc2 VALUES (1), (2)",
		"INSERT INTO tc3 VALUES (5)",
		"INSERT INTO tc4 VALUES (1), (2)",
		"INSERT INTO tc5 VALUES (1, 0)",
		"INSERT INTO tc6 VALUES (1)",
		"INSERT INTO tc7 VALUES (1)",
	)
}

func TestBattery13_ColumnConstraints(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE cc1(a INTEGER PRIMARY KEY AUTOINCREMENT, b TEXT UNIQUE ON CONFLICT IGNORE, c INTEGER NOT NULL ON CONFLICT ROLLBACK DEFAULT 5, d TEXT CHECK (d <> ''), e TEXT COLLATE NOCASE, f REAL DEFAULT 1.5)",
		"CREATE TABLE cc2(a INTEGER PRIMARY KEY DESC, b INTEGER)",
		"CREATE TABLE cc3(a INTEGER, b INTEGER REFERENCES parent(id) ON DELETE CASCADE ON UPDATE SET NULL)",
		"CREATE TABLE cc4(a INTEGER DEFAULT 2, b INTEGER DEFAULT (a + 1), c INTEGER GENERATED ALWAYS AS (a + b) STORED)",
		"CREATE TABLE cc5(a INTEGER, b INTEGER AS (a * 2))",
		"CREATE TABLE cc6(a INTEGER NOT NULL, b TEXT UNIQUE, c INTEGER PRIMARY KEY)",
		"INSERT INTO cc1(a, b, c, d, e, f) VALUES (1, 'x', 2, 'ok', 'MiXeD', 2.5)",
		"INSERT INTO cc2(a, b) VALUES (1, 2)",
		"INSERT INTO cc3(a, b) VALUES (1, 2)",
		"INSERT INTO cc4(a, b) VALUES (3, 4)",
		"INSERT INTO cc5(a) VALUES (5)",
		"INSERT INTO cc6(a, b) VALUES (1, 'u')",
	)
}

func TestBattery13_IndexVariants(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE parent(id INTEGER PRIMARY KEY, x INTEGER, y INTEGER)",
		"INSERT INTO parent VALUES (1, 10, 20), (2, 30, 40)",
		"CREATE UNIQUE INDEX IF NOT EXISTS ux ON parent(x COLLATE BINARY DESC) WHERE x > 0",
		"CREATE INDEX IF NOT EXISTS ix ON parent(x, y DESC)",
		"CREATE INDEX ix2 ON parent(lower(x))",
		"CREATE INDEX ix3 ON parent(x + 1)",
		"CREATE INDEX ux2 ON parent(x) WHERE y > 0",
		"DROP INDEX IF EXISTS ix",
		"DROP INDEX IF EXISTS ix3",
		"DROP INDEX IF EXISTS missing",
	)
	batteryDrain(t, db,
		"SELECT x FROM parent ORDER BY x",
		"SELECT x FROM parent WHERE x > 0 ORDER BY x DESC",
		"SELECT x FROM parent WHERE lower(x) = '10'",
	)
}

func TestBattery13_AlterVariants(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE child(a INTEGER, b TEXT)",
		"INSERT INTO child VALUES (1, 'x')",
		"ALTER TABLE child RENAME COLUMN a TO a2",
		"ALTER TABLE child ADD COLUMN c INTEGER DEFAULT 0",
		"ALTER TABLE child ADD COLUMN d TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE child ADD COLUMN e TEXT",
		"ALTER TABLE child DROP COLUMN c",
		"ALTER TABLE child RENAME TO child2",
		"ALTER TABLE child2 RENAME TO child",
		"ALTER TABLE child ADD CONSTRAINT chk2 CHECK (a2 > 0)",
	)
	batteryDrain(t, db,
		"SELECT a2, b, d, e FROM child",
	)
}

func TestBattery13_VirtualTables(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE vfts USING fts5(x)",
		"INSERT INTO vfts(x) VALUES ('hello world'), ('goodbye moon')",
		"CREATE VIRTUAL TABLE vrt USING rtree(id, x0, x1, y0, y1)",
		"INSERT INTO vrt VALUES (1, 0.0, 1.0, 0.0, 1.0), (2, 2.0, 3.0, 2.0, 3.0)",
	)
	batteryDrain(t, db,
		"SELECT * FROM vfts WHERE vfts MATCH 'hello'",
		"SELECT * FROM vrt WHERE x1 > 0.5",
	)
}
