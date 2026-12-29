package driver_test

// Gap-closing battery tests (task 52) part 21: window frames (EXCLUDE /
// GROUPS / RANGE / N-PRECEDING), window ranking and LAG/LEAD, JSONB text
// encoder edges, datetime modifiers, join-ON expression shapes, vtab
// insert-select edges, PRAGMA/read-only paths.

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBattery21_WindowFrames(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wf(a INTEGER, b INTEGER)",
		"INSERT INTO wf VALUES (1, 10), (1, 20), (2, 30), (2, 40), (2, 50)",
	)
	batteryDrain(t, db,
		"SELECT sum(b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING EXCLUDE CURRENT ROW) FROM wf",
		"SELECT sum(b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING EXCLUDE GROUP) FROM wf",
		"SELECT sum(b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING EXCLUDE TIES) FROM wf",
		"SELECT sum(b) OVER (ORDER BY a GROUPS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT sum(b) OVER (ORDER BY a RANGE BETWEEN 5 PRECEDING AND 5 FOLLOWING) FROM wf",
		"SELECT sum(b) OVER (ORDER BY a ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM wf",
		"SELECT sum(b) OVER (ORDER BY a ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING) FROM wf",
		"SELECT avg(b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT min(b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT max(b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT count(*) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT count(b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT group_concat(b, '|') OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT json_group_array(b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT jsonb_group_array(b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT json_group_object(a, b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
		"SELECT sum(b) FILTER (WHERE b > 15) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wf",
	)
}

func TestBattery21_WindowRankAndLag(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wr(a INTEGER, b INTEGER)",
		"INSERT INTO wr VALUES (1, 10), (2, 10), (3, 30), (3, 40)",
	)
	batteryDrain(t, db,
		"SELECT percent_rank() OVER (PARTITION BY a ORDER BY b) FROM wr",
		"SELECT cume_dist() OVER (PARTITION BY a ORDER BY b) FROM wr",
		"SELECT lag(b, 1, -1) OVER (ORDER BY a) FROM wr",
		"SELECT lead(b, 1, -1) OVER (ORDER BY a) FROM wr",
		"SELECT lag(b, 1) OVER (ORDER BY a) FROM wr",
		"SELECT lag(b, 1.5) OVER (ORDER BY a) FROM wr",
		"SELECT first_value(b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wr",
		"SELECT last_value(b) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wr",
		"SELECT nth_value(b, 2) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM wr",
		"SELECT ntile(2) OVER (ORDER BY a) FROM wr",
		"SELECT ntile(4) OVER (PARTITION BY a ORDER BY b) FROM wr",
		"SELECT sum(b) OVER (PARTITION BY a ORDER BY b) FROM wr",
		"SELECT rank() OVER (ORDER BY b) FROM wr",
		"SELECT dense_rank() OVER (ORDER BY b) FROM wr",
	)
	// Single-row partition hits the PERCENT_RANK early return.
	batteryDrain(t, db, "SELECT percent_rank() OVER (PARTITION BY a ORDER BY b) FROM (SELECT 1 a, 1 b)")
}

func TestBattery21_JsonbEdges(t *testing.T) {
	db := batteryDB(t)
	valid := []string{
		"SELECT jsonb('{\"a\": 1, \"b\": [true, false, null]}')",
		"SELECT jsonb('[1, 2.5, -3, 1e10, 0.5e-2]')",
		"SELECT jsonb('.5')",
		"SELECT jsonb('+1')",
		"SELECT jsonb('-0')",
		"SELECT jsonb('0x10')",
		"SELECT jsonb('0X1F')",
		"SELECT jsonb('\"\\u0041\"')",
		"SELECT jsonb('\"a\\nb\"')",
		"SELECT jsonb('\"\\v\\n\"')",
		"SELECT jsonb('{\"k\": \"\\u0041\"}')",
		"SELECT jsonb('  [ 1 , 2 ]  ')",
		"SELECT jsonb('{\"a\" : 1}')",
		"SELECT jsonb('NaN')",
		"SELECT jsonb('Infinity')",
		"SELECT jsonb('-Infinity')",
		"SELECT jsonb('9e999')",
		"SELECT jsonb('\"\\ud83d\\ude00\"')",
		"SELECT jsonb('{\"a\": [1, 2, [3, 4]]}')",
		"SELECT jsonb('\"abc\\\"def\"')",
		"SELECT jsonb('[[[[1]]]]')",
		"SELECT json_quote(char(1))",
		"SELECT json_quote(char(10))",
		"SELECT json_quote(char(127))",
		"SELECT json_quote('\\u0001')",
		"SELECT jsonb('{\"a\": 1,}')",
		"SELECT jsonb('[1, 2,]')",
		"SELECT jsonb('1.')",
	}
	batteryScan(t, db, valid...)
	long := strings.Repeat("y", 6000)
	batteryScan(t, db, `SELECT jsonb(json_array('`+long+`'))`)
	invalid := []string{
		"SELECT jsonb('{\"a\": 1: 2}')",
		"SELECT jsonb('[1, 2')",
		"SELECT jsonb('{\"a\": 1')",
		"SELECT jsonb('\"abc\\')",
		"SELECT jsonb('\"' || char(0) || '\"')",
		"SELECT jsonb('falsex')",
		"SELECT jsonb('truey')",
		"SELECT jsonb('01')",
		"SELECT jsonb('00')",
		"SELECT jsonb('/*c')",
		"SELECT jsonb('\"\\u12xz\"')",
		"SELECT jsonb('{\"a\" 1}')",
		"SELECT jsonb('[,]')",
		"SELECT jsonb('{,}')",
		"SELECT jsonb('nul')",
		"SELECT jsonb('{\"a\":1}{\"b\":2}')",
		"SELECT jsonb('--c')",
	}
	for _, q := range invalid {
		batteryQErr(t, db, q, "JSON")
	}
}

func TestBattery21_DatetimeModifiers(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT datetime('2020-01-01', '+1 day')",
		"SELECT datetime('2020-01-01', '-1.5 hours')",
		"SELECT datetime('2020-01-01', '+30 minutes')",
		"SELECT datetime('2020-01-01', 'start of month')",
		"SELECT datetime('2020-01-01', 'start of year')",
		"SELECT datetime('2020-01-01 12:34:56', 'start of day')",
		"SELECT datetime('2020-01-01', 'weekday 1')",
		"SELECT datetime('2020-01-01', 'ceiling')",
		"SELECT datetime('2020-01-01', 'floor')",
		"SELECT datetime('2020-01-01', 'unixepoch')",
		"SELECT datetime('2020-01-01', 'localtime')",
		"SELECT datetime('2020-01-01', 'utc')",
		"SELECT datetime('2020-01-01', 'julianday')",
		"SELECT datetime('2020-01-01', '+2.5')",
		"SELECT datetime('2020-01-01', '+100')",
		"SELECT date('2020-01-01 15:30:00')",
		"SELECT strftime('%Y-%m-%d', '2020-01-01', '+1 day')",
		"SELECT julianday('2020-01-01')",
		"SELECT unixepoch('2020-01-01 12:00:00')",
	)
}

func TestBattery21_JoinOnShapes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE oj(a INTEGER, b TEXT)",
		"CREATE TABLE ij(x INTEGER, y TEXT)",
		"INSERT INTO oj VALUES (1, 'one'), (2, 'two')",
		"INSERT INTO ij VALUES (1, 'one'), (2, 'two')",
	)
	batteryDrain(t, db,
		"SELECT * FROM oj LEFT JOIN ij ON ij.x = oj.a",
		"SELECT * FROM oj LEFT JOIN ij ON ij.x = -oj.a",
		"SELECT * FROM oj LEFT JOIN ij ON ij.x = oj.a + 1",
		"SELECT * FROM oj LEFT JOIN ij ON ij.x = (oj.a)",
		"SELECT * FROM oj LEFT JOIN ij ON ij.x = lower(oj.b)",
		"SELECT * FROM oj LEFT JOIN ij ON ij.x = CASE WHEN oj.a > 0 THEN 1 ELSE 2 END",
		"SELECT * FROM oj LEFT JOIN ij ON ij.x = oj.a IN (1, 2)",
		"SELECT * FROM oj LEFT JOIN ij ON ij.x = oj.b LIKE 'o%'",
		"SELECT * FROM oj LEFT JOIN ij ON ij.x = oj.a IS NULL",
		"SELECT * FROM oj JOIN ij ON ij.x = oj.a + 0",
		"SELECT * FROM oj LEFT JOIN ij ON ij.x = 5",
		"SELECT * FROM oj LEFT JOIN ij ON ij.x = ?1",
	)
	// WHERE col = const-like shapes drive noColumnRefs in index matching.
	batteryDrain(t, db,
		"SELECT * FROM oj WHERE a = -1",
		"SELECT * FROM oj WHERE a = 1 + 1",
		"SELECT * FROM oj WHERE a = (1)",
		"SELECT * FROM oj WHERE a = abs(-1)",
		"SELECT * FROM oj WHERE a = 1 IN (1, 2)",
		"SELECT * FROM oj WHERE a = 'x' LIKE 'x'",
		"SELECT * FROM oj WHERE a = (b IS NULL)",
		"SELECT * FROM oj WHERE a = b",
		"SELECT * FROM oj WHERE a = ?1",
	)
}

func TestBattery21_VtabInsertEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE boxes(id INTEGER, x1 INTEGER, x2 INTEGER, y1 INTEGER, y2 INTEGER)",
		"INSERT INTO boxes VALUES (1, 0, 10, 0, 10), (2, 5, 15, 5, 15)",
		"CREATE VIRTUAL TABLE rt USING rtree(id, x1, x2, y1, y2)",
		"CREATE VIRTUAL TABLE ft USING fts5(title, body)",
	)
	// INSERT..SELECT with a rowid column and a command column.
	batteryOK(t, db,
		"INSERT INTO rt(id, x1, x2, y1, y2) SELECT id + 100, x1, x2, y1, y2 FROM boxes",
		"INSERT INTO ft(title, body) SELECT 'doc-' || id, 'content ' || id FROM boxes",
		"INSERT INTO ft(rowid, title, body) VALUES (7, 'single', 'row')",
		"INSERT INTO ft(title) VALUES ('defaults')",
		"INSERT INTO ft(ft) VALUES ('optimize')",
	)
	batteryErr(t, db, "INSERT INTO ft VALUES ('too_few')", "1 values for 2 columns")
	batteryErr(t, db, "INSERT INTO ft VALUES ('a', 'b', 'c')", "values for")
	batteryVal(t, db, "SELECT count(*) FROM ft", int64(4))
	batteryVal(t, db, "SELECT count(*) FROM rt", int64(2))
}

func TestBattery21_PragmaAndReadOnly(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(a INTEGER)", "INSERT INTO t VALUES (1)")
	batteryDrain(t, db,
		"PRAGMA cache_size",
		"PRAGMA page_size",
		"PRAGMA user_version",
		"PRAGMA journal_mode",
		"PRAGMA synchronous",
		"PRAGMA foreign_keys",
		"PRAGMA auto_vacuum",
		"PRAGMA table_info(t)",
		"PRAGMA index_list(t)",
		"PRAGMA database_list",
		"PRAGMA freelist_count",
		"PRAGMA page_count",
	)
	batteryOK(t, db, "PRAGMA user_version = 5")
	batteryOK(t, db, "PRAGMA cache_size = 2000")
	batteryOK(t, db, "PRAGMA synchronous = NORMAL")
	// Read-only connection rejects writes.
	dir := t.TempDir()
	path := filepath.ToSlash(filepath.Join(dir, "ro.db"))
	rw, err := sql.Open("sqlite", path+"?mode=rwc")
	require.NoError(t, err)
	_, err = rw.Exec("CREATE TABLE rt(a INTEGER)")
	require.NoError(t, err)
	require.NoError(t, rw.Close())
	ro, err := sql.Open("sqlite", path+"?mode=ro")
	require.NoError(t, err)
	defer ro.Close()
	batteryErr(t, ro, "CREATE TABLE x(a)", "read-only")
	batteryErr(t, ro, "INSERT INTO rt VALUES (1)", "read-only")
}
