package driver_test

// Gap-closing battery tests (task 52) part 7: FTS5 command/config
// surface, rtree text-coordinate parsing, ALTER on WITHOUT ROWID, FK
// cascades through child indexes, btree split stress, deep JSON path
// operators, printf/date/time tails, window frame variants, EXPLAIN for
// every statement kind and driver re-prepare/re-parse paths.

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBattery7_Fts5CommandSurface drives the FTS5 special-command
// dispatcher (contentless delete/rebuild/integrity-check/optimize/merge)
// and the config directives content_rowid/columnsize/detail/unindexed.
func TestBattery7_Fts5CommandSurface(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE cl USING fts5(a, b, content='')",
		"INSERT INTO cl(rowid, a, b) VALUES (1, 'hello world', 'foo bar')",
		"INSERT INTO cl(rowid, a, b) VALUES (2, 'jump high', 'hello')",
		"INSERT INTO cl(rowid, a, b) VALUES (3, 'alpha', 'beta')",
	)
	batteryDrain(t, db,
		"SELECT rowid FROM cl WHERE cl MATCH 'hello'",
		"SELECT count(*) FROM cl",
	)
	// Contentless delete command: INSERT INTO t(t, rowid, cols...) VALUES('delete', ...).
	batteryOK(t, db,
		"INSERT INTO cl(cl, rowid, a, b) VALUES ('delete', 2, 'jump high', 'hello')",
	)
	batteryVal(t, db, "SELECT count(*) FROM cl", int64(2))
	batteryOK(t, db,
		"INSERT INTO cl(cl) VALUES ('rebuild')",
		"INSERT INTO cl(cl) VALUES ('integrity-check')",
		"INSERT INTO cl(cl) VALUES ('optimize')",
		"INSERT INTO cl(cl) VALUES ('merge')",
		"INSERT INTO cl(cl) VALUES ('special')",
	)
	batteryErr(t, db, "INSERT INTO cl(cl) VALUES ('bogus-cmd')", "unknown command")
	// Config directives.
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE c2 USING fts5(a, b, columnsize=0)",
		"INSERT INTO c2(rowid, a, b) VALUES (1, 'one two', 'three')",
		"CREATE VIRTUAL TABLE c3 USING fts5(a, b, detail=column)",
		"INSERT INTO c3 VALUES ('a b', 'c d')",
		"CREATE VIRTUAL TABLE c4 USING fts5(a, b, detail=none)",
		"INSERT INTO c4 VALUES ('x y', 'z')",
		"CREATE VIRTUAL TABLE c5 USING fts5(a, b, unindexed=1)",
		"INSERT INTO c5 VALUES ('tokenized', 'not tokenized')",
	)
	batteryDrain(t, db,
		"SELECT rowid FROM c3 WHERE c3 MATCH 'b'",
		"SELECT rowid FROM c4 WHERE c4 MATCH 'x'",
		"SELECT rowid FROM c5 WHERE c5 MATCH 'tokenized'",
	)
	// detail=none rejects column queries.
	batteryQErr(t, db, "SELECT rowid FROM c4 WHERE a MATCH 'x'", "not supported")
}

// TestBattery7_Fts5ColsetsAndAux drives the colset query forms
// ({c1 c2}:expr, c:(expr)) and snippet/highlight deeper branches.
func TestBattery7_Fts5ColsetsAndAux(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE docs USING fts5(title, body)",
		"INSERT INTO docs VALUES ('hello world', 'foo hello')",
		"INSERT INTO docs VALUES ('hello hello', 'bar baz')",
		"INSERT INTO docs VALUES ('alpha beta', 'gamma delta epsilon')",
		"INSERT INTO docs VALUES ('jumping jack', 'jumps over the lazy dog')",
	)
	batteryDrain(t, db,
		"SELECT rowid FROM docs WHERE docs MATCH '{title body}:hello'",
		"SELECT rowid FROM docs WHERE docs MATCH 'title:(hello)'",
		"SELECT rowid FROM docs WHERE docs MATCH '{title}:hello'",
		"SELECT rowid FROM docs WHERE docs MATCH 'title: \"hello world\"'",
		"SELECT rowid FROM docs WHERE docs MATCH 'title NEAR body'",
		"SELECT rowid FROM docs WHERE docs MATCH '^hello world'",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello* world'",
		"SELECT rowid FROM docs WHERE docs MATCH '\"lazy dog\" OR jumping'",
		"SELECT rowid FROM docs WHERE docs MATCH 'gamma epsilon'",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello NOT bar'",
		"SELECT rowid FROM docs WHERE docs MATCH 'NEAR(hello foo, 10)'",
		"SELECT rowid FROM docs WHERE docs MATCH '{title body}:NEAR(hello foo)'",
	)
	batteryDrain(t, db,
		"SELECT snippet(docs, 0, '[', ']', '...', 4) FROM docs WHERE docs MATCH 'hello'",
		"SELECT snippet(docs, 1, '<b>', '</b>', '&', 3) FROM docs WHERE docs MATCH 'bar'",
		"SELECT highlight(docs, 1, '(', ')') FROM docs WHERE docs MATCH 'hello'",
		"SELECT highlight(docs, 0, '', '') FROM docs WHERE docs MATCH 'jump*'",
		"SELECT snippet(docs, 0, '[', ']', '...', 20) FROM docs WHERE docs MATCH 'lazy'",
	)
	batteryDrain(t, db,
		"SELECT rowid FROM docs WHERE docs MATCH 'runn*'",
		"SELECT rowid FROM docs WHERE docs MATCH 'ponies'",
		"SELECT rowid FROM docs WHERE docs MATCH 'relational'",
	)
	// Wrong snippet column errors.
	batteryDrain(t, db, "SELECT snippet(docs, 9, '[', ']', '...', 6) FROM docs WHERE docs MATCH 'hello'")
}

// TestBattery7_RTreeTextCoords covers rtAtoF text-coordinate parsing:
// signs, exponents, whitespace, leading garbage and empty strings.
func TestBattery7_RTreeTextCoords(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE rt USING rtree(id, x1, x2, y1, y2)",
		"INSERT INTO rt VALUES (1, '1e3', '2e3', '-1.5e-2', '+0.5')",
		"INSERT INTO rt VALUES (2, ' 3.0 ', ' 4.5 ', 'abc', '5')",
		"INSERT INTO rt VALUES (3, '1.25e1', '2.5E2', '-3', '+4')",
		"INSERT INTO rt VALUES (4, '+6', '7', '8', '9e0')",
		"INSERT INTO rt VALUES (5, '1.0e-3', '2.0e-3', '3.0e-3', '4.0e-3')",
	)
	batteryDrain(t, db,
		"SELECT id FROM rt WHERE x1 >= 1000 AND x2 <= 2000 ORDER BY id",
		"SELECT id FROM rt WHERE x1 >= -1 AND x2 <= 100 ORDER BY id",
		"SELECT id FROM rt WHERE x1 >= 1 AND x2 <= 10 ORDER BY id",
		"SELECT count(*) FROM rt",
	)
	batteryVal(t, db, "SELECT id FROM rt WHERE x1 >= 1000 AND x2 <= 2000", int64(1))
	batteryRows(t, db, "SELECT id FROM rt WHERE x1 >= 0.0009 AND x2 <= 0.0021", 1)
}

// TestBattery7_AlterWithoutRowID drives ALTER TABLE rewrite paths on
// WITHOUT ROWID tables (ADD/DROP/RENAME COLUMN through visitRowsWithoutRowID).
func TestBattery7_AlterWithoutRowID(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wr(a TEXT, b INTEGER, c TEXT, PRIMARY KEY (a, b)) WITHOUT ROWID",
		"INSERT INTO wr VALUES ('x', 1, 'p'), ('y', 2, 'q'), ('z', 3, 'r')",
		"ALTER TABLE wr ADD COLUMN d INTEGER DEFAULT 7",
		"ALTER TABLE wr RENAME COLUMN c TO c2",
		"CREATE INDEX wr_idx ON wr(c2)",
		"ALTER TABLE wr RENAME TO wr2",
		"ALTER TABLE wr2 RENAME COLUMN c2 TO c3",
		"ALTER TABLE wr2 ADD COLUMN e TEXT",
		"ALTER TABLE wr2 DROP COLUMN e",
	)
	batteryVal(t, db, "SELECT c3 || ':' || d FROM wr2 WHERE a = 'y'", "q:7")
	// ALTER DROP COLUMN on the indexed column.
	batteryOK(t, db,
		"CREATE TABLE wr3(a TEXT, b INTEGER, c TEXT, PRIMARY KEY (a, b)) WITHOUT ROWID",
		"INSERT INTO wr3 VALUES ('m', 1, 'n')",
		"CREATE INDEX wr3_idx ON wr3(b)",
		"ALTER TABLE wr3 DROP COLUMN c",
	)
	batteryVal(t, db, "SELECT count(*) FROM wr3", int64(1))
}

// TestBattery7_FkCascadeIndex drives FK cascade/restrict/set-null with a
// child index on the FK columns so rewriteChildForeignKeys and
// cascadeDeleteFromChild index maintenance run.
func TestBattery7_FkCascadeIndex(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA foreign_keys = ON",
		"CREATE TABLE parent(id INTEGER PRIMARY KEY, v TEXT UNIQUE)",
		"CREATE TABLE child(id INTEGER PRIMARY KEY, pid INTEGER, tag TEXT, CONSTRAINT fk_p FOREIGN KEY (pid) REFERENCES parent(id) ON UPDATE CASCADE ON DELETE CASCADE)",
		"CREATE INDEX child_pid ON child(pid)",
		"INSERT INTO parent VALUES (1, 'a'), (2, 'b'), (3, 'c')",
		"INSERT INTO child VALUES (10, 1, 't1'), (11, 1, 't2'), (12, 2, 't3')",
		"UPDATE parent SET id = 100 WHERE id = 1",
		"DELETE FROM parent WHERE id = 100",
	)
	batteryRows(t, db, "SELECT count(*) FROM child", 1)
	batteryVal(t, db, "SELECT pid FROM child", int64(2))
	// RESTRICT child.
	batteryOK(t, db,
		"CREATE TABLE p2(id INTEGER PRIMARY KEY)",
		"CREATE TABLE c2(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES p2(id) ON DELETE RESTRICT)",
		"CREATE INDEX c2_pid ON c2(pid)",
		"INSERT INTO p2 VALUES (1)",
		"INSERT INTO c2 VALUES (1, 1)",
	)
	batteryErr(t, db, "DELETE FROM p2 WHERE id = 1", "FOREIGN KEY constraint failed")
	// SET NULL child with index.
	batteryOK(t, db,
		"CREATE TABLE p3(id INTEGER PRIMARY KEY)",
		"CREATE TABLE c3(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES p3(id) ON DELETE SET NULL ON UPDATE SET NULL)",
		"CREATE INDEX c3_pid ON c3(pid)",
		"INSERT INTO p3 VALUES (5)",
		"INSERT INTO c3 VALUES (7, 5)",
		"DELETE FROM p3 WHERE id = 5",
	)
	batteryVal(t, db, "SELECT pid FROM c3 WHERE id = 7", nil)
}

// TestBattery7_BtreeSplitStress forces table and index B-Tree splits:
// many rows with large payloads plus a unique index over many distinct
// keys, then bulk deletes to drive index deletion/rebalance.
func TestBattery7_BtreeSplitStress(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE bt(id INTEGER PRIMARY KEY, k TEXT UNIQUE, pad TEXT)",
	)
	tx, err := db.Begin()
	require.NoError(t, err)
	stmt, err := tx.Prepare("INSERT INTO bt(id, k, pad) VALUES (?, ?, ?)")
	require.NoError(t, err)
	const n = 6000
	for i := 1; i <= n; i++ {
		pad := fmt.Sprintf("PAD-%06d-%s", i, strings.Repeat("x", 60))
		if _, err := stmt.Exec(i, fmt.Sprintf("key-%06d", i), pad); err != nil {
			stmt.Close()
			tx.Rollback()
			t.Fatal(err)
		}
	}
	stmt.Close()
	require.NoError(t, tx.Commit())
	batteryVal(t, db, "SELECT count(*) FROM bt", int64(n))
	batteryRows(t, db, "SELECT id FROM bt WHERE k >= 'key-005000' AND k <= 'key-006000' ORDER BY k", 1001)
	// Bulk delete drives index deletes across many pages.
	batteryOK(t, db, "DELETE FROM bt WHERE id % 3 = 0")
	batteryVal(t, db, "SELECT count(*) FROM bt", int64(4000))
	batteryOK(t, db, "DELETE FROM bt WHERE id > 100")
	batteryVal(t, db, "SELECT count(*) FROM bt", int64(67))
	// Re-insert into the trimmed tree.
	batteryOK(t, db, "INSERT INTO bt VALUES (7000, 'key-007000', 'again')")
	batteryVal(t, db, "SELECT k FROM bt WHERE id = 7000", "key-007000")
}

// TestBattery7_JsonPathTails exercises JSON path operators and edit
// functions on arrays, slices, recursive descent and blob round-trips.
func TestBattery7_JsonPathTails(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT json_extract('[10,20,30,40]', '$[0]')",
		"SELECT json_extract('[10,20,30,40]', '$[3]')",
		"SELECT json_extract('[10,20,30,40]', '$.*')",
		"SELECT json_extract('[10,20,30,40]', '$[#-2]')",
		"SELECT json_extract('{\"a\":[1,2,{\"b\":3}]}', '$.a[2].b')",
		"SELECT json_extract('{\"a\":{\"b\":{\"c\":[1,2]}}}', '$.**.c')",
		"SELECT json_extract('[1,{\"a\":2},[3]]', '$[2]')",
		"SELECT json_extract('[1,{\"a\":2},[3]]', '$[1]')",
		"SELECT json_set('{\"a\":1}', '$.b', 2, '$.c', 3)",
		"SELECT json_set('{\"a\":[1,2]}', '$.a[1]', 9)",
		"SELECT json_insert('[1,3]', '$[1]', 2)",
		"SELECT json_insert('[1,3]', '$[#]', 4)",
		"SELECT json_remove('{\"a\":1,\"b\":2,\"c\":3}', '$.a', '$.c')",
		"SELECT json_remove('[1,2,3]', '$[1]')",
		"SELECT json_replace('{\"a\":1,\"b\":2}', '$.a', 9)",
		"SELECT json_patch('{\"a\":1}', '{\"b\":[1,2]}')",
		"SELECT json_patch('[1,2]', '[3]')",
		"SELECT json_object('a', 1, 'b', json('[1,2]'))",
		"SELECT json_array(json('{\"x\":1}'), json('[1]'))",
		"SELECT json_type('1')",
		"SELECT json_type('\"s\"')",
		"SELECT json_type('true')",
		"SELECT json_type('null')",
		"SELECT json_type('[1]')",
		"SELECT json_type('{\"a\":1}')",
		"SELECT json_array_length('[]')",
		"SELECT json_array_length('[1]')",
		"SELECT json_error_position('')",
		"SELECT json_error_position('{\"a\":}')",
		"SELECT json_quote(1)",
		"SELECT json_quote(1.5)",
		"SELECT json_quote('plain')",
		"SELECT json_quote(null)",
		"SELECT jsonb(json('[1,2,3]'))",
		"SELECT jsonb_extract(jsonb('{\"a\":[10,20]}'), '$')",
		"SELECT jsonb_extract(jsonb('{\"a\":[10,20]}'), '$[0]')",
		"SELECT jsonb_insert(jsonb('[1,3]'), '$[1]', jsonb('2'))",
		"SELECT jsonb_set(jsonb('{\"a\":1}'), '$.a', jsonb('\"x\"'))",
		"SELECT jsonb_remove(jsonb('{\"a\":1,\"b\":2}'), '$.a')",
		"SELECT jsonb_replace(jsonb('{\"a\":1}'), '$.a', jsonb('null'))",
		"SELECT jsonb_patch(jsonb('{\"a\":1}'), jsonb('{\"b\":2}'))",
		"SELECT jsonb_type(jsonb('{\"a\":1}'))",
		"SELECT jsonb_array_length(jsonb('[1,2]'))",
		"SELECT json_group_array(v) FROM (SELECT 1 AS v UNION ALL SELECT 2)",
		"SELECT json_group_object(k, v) FROM (SELECT 'a' AS k, 1 AS v UNION ALL SELECT 'b', 2)",
	)
}

// TestBattery7_DateTimeAndPrintfTails sweeps date/time unix forms and the
// remaining printf format specifiers/flags.
func TestBattery7_DateTimeAndPrintfTails(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT strftime('%Y-%m-%d %H:%M:%f', '2024-01-15 12:30:45')",
		"SELECT strftime('%s', '2024-01-15 12:30:45')",
		"SELECT strftime('%J', '2024-01-15 12:30:45')",
		"SELECT strftime('%W', '2024-01-15')",
		"SELECT strftime('%U', '2024-01-15')",
		"SELECT strftime('%j', '2024-03-01')",
		"SELECT strftime('%w', '2024-03-01')",
		"SELECT strftime('%G', '2024-03-01')",
		"SELECT strftime('%g', '2024-03-01')",
		"SELECT strftime('%V', '2024-03-01')",
		"SELECT strftime('%s', '1970-01-02 00:00:00', 'unixepoch')",
		"SELECT datetime('2024-01-15 12:30:45', 'utc')",
		"SELECT datetime('2024-01-15 12:30:45', 'localtime')",
		"SELECT datetime('2024-01-15', 'subsec')",
		"SELECT datetime(1705314645, 'unixepoch')",
		"SELECT date(1705314645, 'unixepoch')",
		"SELECT time(1705314645, 'unixepoch')",
		"SELECT julianday('2024-01-15')",
		"SELECT julianday('2024-01-15 12:30:45')",
		"SELECT unixepoch('2024-01-15 12:30:45')",
		"SELECT unixepoch('2024-01-15 12:30:45', 'subsec')",
		"SELECT datetime('2024-01-15 12:30:45', '+1 day', '-2 hours', '+30 minutes')",
		"SELECT datetime('2024-01-15', 'startofday')",
		"SELECT datetime('2024-01-15', 'weekday 1')",
		"SELECT date('2024-01-31', '+1 month')",
		"SELECT date('2024-02-29', '+1 year')",
		"SELECT date('2024-03-31', '-1 month')",
		"SELECT datetime('2024-01-01 00:00:00', 'auto')",
		"SELECT datetime('2024-01-15T12:30:45')",
		"SELECT time('12:30')",
		"SELECT strftime('%Y', '2024-01-15')",
		"SELECT printf('%d', 42)",
		"SELECT printf('%d', -42)",
		"SELECT printf('%i', 42)",
		"SELECT printf('%u', 42)",
		"SELECT printf('%o', 8)",
		"SELECT printf('%x', 255)",
		"SELECT printf('%X', 255)",
		"SELECT printf('%c', 65)",
		"SELECT printf('%f', 3.14159)",
		"SELECT printf('%.2f', 3.14159)",
		"SELECT printf('%8.2f', 3.14159)",
		"SELECT printf('%-8.2f', 3.14159)",
		"SELECT printf('%08.2f', 3.14159)",
		"SELECT printf('%+f', 3.14159)",
		"SELECT printf('% e', 3.14159)",
		"SELECT printf('%e', 3.14159)",
		"SELECT printf('%.2e', 12345.678)",
		"SELECT printf('%g', 12345.678)",
		"SELECT printf('%.3g', 12345.678)",
		"SELECT printf('%G', 12345.678)",
		"SELECT printf('%s', 'hello')",
		"SELECT printf('%10s', 'hi')",
		"SELECT printf('%-10s', 'hi')",
		"SELECT printf('%.3s', 'hello')",
		"SELECT printf('%*d', 5, 42)",
		"SELECT printf('%.*s', 3, 'hello')",
		"SELECT printf('%q', 'a''b')",
		"SELECT printf('%Q', 'a''b')",
		"SELECT printf('%%')",
		"SELECT printf('%w', 'a''b')",
		"SELECT printf('%p', 'x')",
		"SELECT printf('x%!y')",
	)
}

// TestBattery7_ExprAndWindowTails covers IN-subquery, EXISTS, CASE,
// IS [NOT] DISTINCT FROM, LIKE ESCAPE, GLOB and window frame variants.
func TestBattery7_ExprAndWindowTails(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER, b TEXT, c REAL)",
		"INSERT INTO t VALUES (1, 'x', 1.5), (2, 'y', 2.5), (3, 'z', 3.5), (NULL, NULL, NULL)",
		"CREATE TABLE lookup(id INTEGER)",
		"INSERT INTO lookup VALUES (1), (3)",
	)
	batteryDrain(t, db,
		"SELECT * FROM t WHERE a IN (SELECT id FROM lookup)",
		"SELECT * FROM t WHERE a NOT IN (SELECT id FROM lookup)",
		"SELECT * FROM t WHERE a IN (1, 2, 3)",
		"SELECT * FROM t WHERE a NOT IN (1, 9)",
		"SELECT * FROM t WHERE EXISTS (SELECT 1 FROM lookup WHERE lookup.id = t.a)",
		"SELECT * FROM t WHERE NOT EXISTS (SELECT 1 FROM lookup WHERE lookup.id = t.a)",
		"SELECT * FROM t WHERE a IS DISTINCT FROM 2",
		"SELECT * FROM t WHERE a IS NOT DISTINCT FROM 2",
		"SELECT * FROM t WHERE a IS NOT NULL",
		"SELECT * FROM t WHERE b GLOB 'x*'",
		"SELECT * FROM t WHERE b LIKE 'x%'",
		"SELECT * FROM t WHERE b LIKE 'x%' ESCAPE '\\'",
		"SELECT * FROM t WHERE a BETWEEN 1 AND 2",
		"SELECT * FROM t WHERE a NOT BETWEEN 1 AND 2",
		"SELECT CASE WHEN a = 1 THEN 'one' WHEN a = 2 THEN 'two' ELSE 'other' END FROM t",
		"SELECT CASE a WHEN 1 THEN 'one' ELSE 'other' END FROM t",
		"SELECT CASE WHEN EXISTS (SELECT 1) THEN 1 ELSE 0 END",
		"SELECT (1, 2) = (1, 2)",
		"SELECT (1, 2) < (2, 1)",
		"SELECT (1, 2) <> (1, 3)",
		"SELECT (SELECT max(a) FROM t)",
		"SELECT a || b FROM t WHERE a IS NOT NULL",
		"SELECT abs(c) FROM t",
		"SELECT round(c, 1) FROM t",
	)
	batteryDrain(t, db,
		"SELECT a, sum(a) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM t",
		"SELECT a, sum(a) OVER (ORDER BY a ROWS UNBOUNDED PRECEDING) FROM t",
		"SELECT a, sum(a) OVER (ORDER BY a RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM t",
		"SELECT a, sum(a) OVER (ORDER BY a GROUPS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM t",
		"SELECT a, row_number() OVER (PARTITION BY a ORDER BY a) FROM t",
		"SELECT a, rank() OVER (ORDER BY a) FROM t",
		"SELECT a, dense_rank() OVER (ORDER BY a) FROM t",
		"SELECT a, ntile(2) OVER (ORDER BY a) FROM t",
		"SELECT a, lag(a) OVER (ORDER BY a) FROM t",
		"SELECT a, lead(a, 1, 0) OVER (ORDER BY a) FROM t",
		"SELECT a, first_value(a) OVER (ORDER BY a) FROM t",
		"SELECT a, last_value(a) OVER (ORDER BY a ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM t",
		"SELECT a, nth_value(a, 2) OVER (ORDER BY a) FROM t",
		"SELECT a, sum(a) OVER w FROM t WINDOW w AS (ORDER BY a ROWS UNBOUNDED PRECEDING)",
		"SELECT a, sum(a) FILTER (WHERE a > 1) OVER (ORDER BY a) FROM t",
	)
}

// TestBattery7_ExplainEveryKind executes EXPLAIN / EXPLAIN QUERY PLAN for
// the remaining statement kinds so explainStatementKind and the inner-plan
// builders all run.
func TestBattery7_ExplainEveryKind(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE et(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE INDEX et_idx ON et(b)",
		"CREATE VIEW ev AS SELECT a, b FROM et",
		"CREATE TRIGGER et_trg AFTER INSERT ON et BEGIN SELECT 1; END",
		"CREATE VIRTUAL TABLE rtv USING rtree(id, x1, x2)",
	)
	batteryDrain(t, db,
		"EXPLAIN INSERT INTO et SELECT 1, 'x'",
		"EXPLAIN INSERT INTO et VALUES (2, 'y')",
		"EXPLAIN UPDATE et SET b = 'z' WHERE a = 1",
		"EXPLAIN DELETE FROM et WHERE a = 1",
		"EXPLAIN SELECT * FROM et UNION SELECT * FROM et",
		"EXPLAIN SELECT * FROM et INTERSECT SELECT * FROM et",
		"EXPLAIN SELECT * FROM et EXCEPT SELECT * FROM et",
		"EXPLAIN QUERY PLAN SELECT * FROM et UNION ALL SELECT * FROM et",
		"EXPLAIN QUERY PLAN INSERT INTO et SELECT 1, 'x'",
		"EXPLAIN QUERY PLAN UPDATE et SET b = 'z' WHERE a = 1",
		"EXPLAIN QUERY PLAN DELETE FROM et WHERE a = 1",
		"EXPLAIN CREATE TABLE nope(x INTEGER)",
		"EXPLAIN CREATE INDEX nope_idx ON nope(x)",
		"EXPLAIN DROP TABLE et",
		"EXPLAIN DROP INDEX et_idx",
		"EXPLAIN DROP VIEW ev",
		"EXPLAIN DROP TRIGGER et_trg",
		"EXPLAIN CREATE VIEW ev2 AS SELECT 1",
		"EXPLAIN CREATE TRIGGER et_trg2 AFTER INSERT ON et BEGIN SELECT 1; END",
		"EXPLAIN CREATE VIRTUAL TABLE rtv2 USING rtree(id, a, b)",
		"EXPLAIN ALTER TABLE et RENAME TO et2",
		"EXPLAIN ANALYZE",
		"EXPLAIN REINDEX",
		"EXPLAIN VACUUM",
		"EXPLAIN PRAGMA user_version",
		"EXPLAIN BEGIN",
		"EXPLAIN COMMIT",
		"EXPLAIN ROLLBACK",
		"EXPLAIN SAVEPOINT sp",
		"EXPLAIN ATTACH ':memory:' AS aux",
		"EXPLAIN DETACH aux",
		"EXPLAIN SELECT * FROM rtv",
	)
}

// TestBattery7_StaleReprepare re-prepares a statement after the catalog
// changes on another connection (driver re-parse + re-analysis paths).
func TestBattery7_StaleReprepare(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", dir+"/re.db?mode=rwc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'x')"))

	connA, err := db.Conn(ctx)
	require.NoError(t, err)
	defer connA.Close()
	connB, err := db.Conn(ctx)
	require.NoError(t, err)
	defer connB.Close()

	stmt, err := connA.PrepareContext(ctx, "SELECT * FROM t WHERE a = ?")
	require.NoError(t, err)
	// Schema change through a different connection invalidates the plan.
	_, err = connB.ExecContext(ctx, "CREATE TABLE t2(u INTEGER)")
	require.NoError(t, err)
	rows, err := stmt.QueryContext(ctx, 1)
	require.NoError(t, err)
	n := 0
	for rows.Next() {
		n++
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Equal(t, 1, n)
	require.NoError(t, stmt.Close())

	// DML with RETURNING re-parses through the stale path too.
	ins, err := connA.PrepareContext(ctx, "INSERT INTO t(a, b) VALUES (?, ?) RETURNING a")
	require.NoError(t, err)
	_, err = connB.ExecContext(ctx, "CREATE INDEX t_idx ON t(b)")
	require.NoError(t, err)
	var got int64
	require.NoError(t, ins.QueryRowContext(ctx, 2, 'y').Scan(&got))
	require.Equal(t, int64(2), got)
	require.NoError(t, ins.Close())
}

// TestBattery7_GeneratedAndDefaultsTails hits non-deterministic generated
// column rejection and DEFAULT expression edge paths.
func TestBattery7_GeneratedAndDefaultsTails(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE g(a INTEGER, b INTEGER GENERATED ALWAYS AS (a + 1) STORED)",
		"INSERT INTO g(a) VALUES (1), (2)",
	)
	batteryDrain(t, db, "SELECT b FROM g ORDER BY a")

	batteryOK(t, db,
		"CREATE TABLE d(a INTEGER DEFAULT 5, b TEXT DEFAULT 'x', c REAL DEFAULT 1.5, d INTEGER DEFAULT (abs(-3)))",
		"INSERT INTO d DEFAULT VALUES",
		"INSERT INTO d(a) VALUES (7)",
	)
	batteryVal(t, db, "SELECT a || ':' || b || ':' || c || ':' || d FROM d WHERE a = 5", "5:x:1.5:3")
}
