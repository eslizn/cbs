package driver_test

// Gap-closing battery tests (task 52) part 37: index creation over
// populated tables, JSONB value paths, WITHOUT ROWID DML, VACUUM
// rebuild edges and window aggregate compilation.

import (
	"strings"
	"testing"
)

// TestBattery37_IndexCreatePaths drives CREATE INDEX variants over
// populated tables: unique, expression, partial, DESC/COLLATE and
// WITHOUT ROWID backfill paths.
func TestBattery37_IndexCreatePaths(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, k TEXT, v INTEGER)",
		"CREATE TABLE wr(a INTEGER, b TEXT, PRIMARY KEY(a, b)) WITHOUT ROWID",
		"INSERT INTO t VALUES (1, 'b', 2), (2, 'a', 1), (3, 'c', 3), (4, 'a', 1)",
		"INSERT INTO wr VALUES (1, 'x'), (2, 'y'), (3, 'z')",
		"CREATE UNIQUE INDEX uq ON t(id)",
		"CREATE INDEX expr_idx ON t(v * 2)",
		"CREATE INDEX partial_idx ON t(k) WHERE v > 1",
		"CREATE INDEX desc_idx ON t(k DESC)",
		"CREATE INDEX coll_idx ON t(k COLLATE NOCASE)",
		"CREATE INDEX wr_idx ON wr(b)",
	)
	batteryDrain(t, db,
		"SELECT * FROM t WHERE k = 'a'",
		"SELECT * FROM t WHERE v * 2 = 4",
		"SELECT * FROM t WHERE k = 'a' AND v > 0",
		"SELECT * FROM wr WHERE b = 'y'",
	)
	batteryErr(t, db, "CREATE UNIQUE INDEX uq ON t(id)", "already exists")
	batteryErr(t, db, "CREATE UNIQUE INDEX uq2 ON t(k, v)", "UNIQUE constraint failed")
}

// TestBattery37_JsonbEdges drives JSONB scalar conversions, set/remove
// edits, validity and table-function scans.
func TestBattery37_JsonbEdges(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT jsonb('{\"a\": 1}')",
		"SELECT jsonb('[1,2,3]')",
		"SELECT jsonb('null')",
		"SELECT jsonb('\"str\"')",
		"SELECT jsonb(1)",
		"SELECT jsonb_extract(jsonb('{\"a\": [1,2,3]}'), '$.a[1]')",
		"SELECT jsonb_set(jsonb('{\"a\": 1}'), '$.b', jsonb('2'))",
		"SELECT jsonb_insert(jsonb('{\"a\": [1]}'), '$.a[0]', jsonb('0'))",
		"SELECT jsonb_remove(jsonb('{\"a\": 1, \"b\": 2}'), '$.a')",
		"SELECT jsonb_patch(jsonb('{\"a\": 1}'), jsonb('{\"b\": 2}'))",
		"SELECT jsonb_type(jsonb('1'))",
		"SELECT jsonb_array_length(jsonb('[1,2]'))",
		"SELECT jsonb_valid(jsonb('{}'))",
		"SELECT jsonb('{\"a\": 1}') -> '$.a'",
	)
	batteryDrain(t, db,
		"SELECT * FROM jsonb_each(jsonb('{\"a\": 1}'))",
		"SELECT * FROM jsonb_tree(jsonb('{\"a\": [1]}'))",
	)
	batteryErr(t, db, "SELECT jsonb('{bad')", "")
	batteryErr(t, db, "SELECT jsonb_set(jsonb('1'), '$.a', jsonb('2'))", "")
}

// TestBattery37_WithoutRowIDDML drives WITHOUT ROWID insert/update/
// delete paths including OR REPLACE primary-key rewrites.
func TestBattery37_WithoutRowIDDML(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wr(a INTEGER, b TEXT, PRIMARY KEY(a, b)) WITHOUT ROWID",
		"INSERT INTO wr VALUES (1, 'x'), (2, 'y')",
		"UPDATE wr SET b = 'z' WHERE a = 1",
		"INSERT OR REPLACE INTO wr VALUES (1, 'w')",
		"UPDATE wr SET a = 3 WHERE b = 'w'",
		"DELETE FROM wr WHERE a = 2",
	)
	batteryVal(t, db, "SELECT count(*) FROM wr", int64(2))
	batteryDrain(t, db, "SELECT * FROM wr ORDER BY a")
}

// TestBattery37_VacuumRebuild drives VACUUM over rowid and WITHOUT
// ROWID tables with indexes, FKs and enough pages to exercise the
// page-collection and root-page-move paths.
func TestBattery37_VacuumRebuild(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, k TEXT, v INTEGER)",
		"CREATE INDEX idx ON t(k)",
		"CREATE TABLE wr(a INTEGER, b TEXT, PRIMARY KEY(a)) WITHOUT ROWID",
		"CREATE TABLE parent(id INTEGER PRIMARY KEY)",
		"CREATE TABLE child(cid INTEGER PRIMARY KEY, pid INTEGER REFERENCES parent(id))",
		"INSERT INTO parent VALUES (1)",
		"INSERT INTO child VALUES (1, 1)",
	)
	var rows []string
	for i := 0; i < 200; i++ {
		rows = append(rows, "("+itoa(i)+", 'k"+itoa(i)+"', "+itoa(i)+")")
	}
	batteryOK(t, db, "INSERT INTO t VALUES "+strings.Join(rows, ","))
	rows = rows[:0]
	for i := 0; i < 200; i++ {
		rows = append(rows, "("+itoa(i)+", 'w"+itoa(i)+"')")
	}
	batteryOK(t, db, "INSERT INTO wr VALUES "+strings.Join(rows, ","))
	batteryOK(t, db, "DELETE FROM t WHERE id % 2 = 0")
	batteryOK(t, db, "VACUUM")
	batteryVal(t, db, "SELECT count(*) FROM t", int64(100))
	batteryVal(t, db, "SELECT count(*) FROM wr", int64(200))
	batteryVal(t, db, "SELECT count(*) FROM child", int64(1))
	batteryDrain(t, db, "SELECT * FROM t WHERE k = 'k3'")
}

// TestBattery37_WindowAggEdges drives window aggregate compilation and
// frame evaluation across frame kinds and boundary expressions.
func TestBattery37_WindowAggEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE w(v INTEGER, g TEXT)",
		"INSERT INTO w VALUES (1, 'a'), (2, 'a'), (3, 'b'), (4, 'b'), (5, 'b')",
	)
	batteryDrain(t, db,
		"SELECT sum(v) OVER (PARTITION BY g ORDER BY v ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM w",
		"SELECT sum(v) OVER (PARTITION BY g ORDER BY v RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM w",
		"SELECT avg(v) OVER (PARTITION BY g ORDER BY v ROWS UNBOUNDED PRECEDING) FROM w",
		"SELECT count(*) OVER (PARTITION BY g ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING) FROM w",
		"SELECT max(v) OVER (PARTITION BY g ORDER BY v ROWS BETWEEN 2 PRECEDING AND 1 PRECEDING) FROM w",
		"SELECT min(v) OVER (PARTITION BY g ORDER BY v ROWS BETWEEN 1 FOLLOWING AND 2 FOLLOWING) FROM w",
		"SELECT first_value(v) OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT last_value(v) OVER (PARTITION BY g ORDER BY v ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM w",
		"SELECT nth_value(v, 2) OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT ntile(2) OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT lag(v, 1, 0) OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT lead(v, 1, 0) OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT row_number() OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT dense_rank() OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT rank() OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT percent_rank() OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT cume_dist() OVER (PARTITION BY g ORDER BY v) FROM w",
		"SELECT group_concat(v) OVER (PARTITION BY g ORDER BY v) FROM w",
	)
}
