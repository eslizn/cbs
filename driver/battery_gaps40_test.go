package driver_test

// Gap-closing battery tests (task 52) part 40: DML error paths, VACUUM,
// savepoints, ANALYZE/REINDEX, vtab insert edges, view modification and
// window aggregate frames.

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBattery40_InsertErrorPaths drives INSERT error branches.
func TestBattery40_InsertErrorPaths(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t2(a INTEGER, b TEXT)",
		"CREATE TABLE gen(a INTEGER, g INTEGER GENERATED ALWAYS AS (a * 2) STORED)",
	)
	batteryErr(t, db, "INSERT INTO t2 VALUES (1, 'x', 3)", "3 values for 2 columns")
	batteryErr(t, db, "INSERT INTO gen(g) VALUES (4)", "generated")
	batteryErr(t, db, "INSERT INTO t2(a) VALUES (1) ON CONFLICT(nope) DO NOTHING", "column not found")
}

// TestBattery40_WithoutRowIDErrorPaths drives WITHOUT ROWID UPDATE/INSERT
// error branches: NOT NULL, primary-key NULL, OR IGNORE collisions and
// STRICT type checks.
func TestBattery40_WithoutRowIDErrorPaths(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wr(a INTEGER PRIMARY KEY, b TEXT NOT NULL) WITHOUT ROWID",
		"CREATE TABLE st(a INTEGER PRIMARY KEY, b TEXT) STRICT",
		"CREATE TABLE wrn(a INTEGER, b TEXT, PRIMARY KEY(a)) WITHOUT ROWID",
		"INSERT INTO wr VALUES (1, 'x'), (2, 'y')",
		"CREATE UNIQUE INDEX wr_b ON wr(b)",
		"INSERT INTO wrn VALUES (1, 'x')",
		"INSERT INTO st VALUES (1, 'p')",
	)
	batteryErr(t, db, "UPDATE wr SET b = NULL WHERE a = 1", "NOT NULL constraint failed")
	batteryErr(t, db, "UPDATE wr SET a = NULL WHERE a = 1", "NOT NULL constraint failed")
	batteryErr(t, db, "UPDATE wrn SET a = NULL", "NOT NULL constraint failed")
	batteryOK(t, db, "UPDATE OR IGNORE wr SET b = 'y' WHERE a = 1")
	batteryVal(t, db, "SELECT b FROM wr WHERE a = 1", "x")
	batteryErr(t, db, "INSERT INTO wr(a, b) VALUES (3, NULL)", "NOT NULL constraint failed")
	batteryErr(t, db, "INSERT INTO wr(a, b) VALUES (NULL, 'z')", "NOT NULL constraint failed")
	batteryOK(t, db, "INSERT OR IGNORE INTO wr VALUES (2, 'dup')")
	batteryVal(t, db, "SELECT count(*) FROM wr", int64(2))
	batteryErr(t, db, "UPDATE st SET b = x'01' WHERE a = 1", "cannot store")
}

// TestBattery40_VacuumEdges drives VACUUM error paths and VACUUM INTO.
func TestBattery40_VacuumEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE vt1(id INTEGER PRIMARY KEY, k TEXT)",
		"INSERT INTO vt1 VALUES (1, 'a'), (2, 'b')",
		"CREATE INDEX vt1_idx ON vt1(k)",
	)
	batteryOK(t, db, "BEGIN")
	batteryErr(t, db, "VACUUM", "cannot VACUUM from within a transaction")
	batteryOK(t, db, "COMMIT")
	// VACUUM INTO a fresh path succeeds; INTO an existing file fails.
	db2 := batteryDB(t)
	batteryOK(t, db2, "CREATE TABLE x(a INTEGER)")
	existing := filepath.Join(t.TempDir(), "exists.db")
	require.NoError(t, os.WriteFile(existing, []byte("x"), 0o644))
	batteryErr(t, db2, "VACUUM INTO '"+existing+"'", "cannot VACUUM into an existing file")
}

// TestBattery40_SavepointEdges drives SAVEPOINT/ROLLBACK TO/RELEASE.
func TestBattery40_SavepointEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE sp(a INTEGER)",
		"SAVEPOINT s1",
		"INSERT INTO sp VALUES (1)",
		"SAVEPOINT s2",
		"INSERT INTO sp VALUES (2)",
		"ROLLBACK TO s1",
		"RELEASE s1",
	)
	batteryVal(t, db, "SELECT count(*) FROM sp", int64(0))
	batteryErr(t, db, "ROLLBACK TO nope", "no such savepoint")
	batteryErr(t, db, "RELEASE nope", "no such savepoint")
	// SAVEPOINT that owns the transaction commits on RELEASE.
	batteryOK(t, db, "SAVEPOINT own")
	batteryOK(t, db, "INSERT INTO sp VALUES (3)")
	batteryOK(t, db, "RELEASE own")
	batteryVal(t, db, "SELECT count(*) FROM sp", int64(1))
	// Read-only connection cannot SAVEPOINT.
	dir := t.TempDir()
	path := filepath.ToSlash(filepath.Join(dir, "ro.db"))
	ro, err := sqlOpen(t, path+"?mode=rwc")
	require.NoError(t, err)
	_, _ = ro.Exec("CREATE TABLE x(a)")
	require.NoError(t, ro.Close())
	ro2, err := sqlOpen(t, path+"?mode=ro")
	require.NoError(t, err)
	_, err = ro2.Exec("SAVEPOINT s")
	require.Error(t, err)
}

// TestBattery40_AnalyzeReindex drives ANALYZE and REINDEX variants.
func TestBattery40_AnalyzeReindex(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE at(id INTEGER PRIMARY KEY, k TEXT)",
		"CREATE INDEX at_idx ON at(k)",
		"INSERT INTO at VALUES (1, 'a'), (2, 'b'), (3, 'c')",
		"ANALYZE",
		"ANALYZE at",
		"ANALYZE at_idx",
		"REINDEX",
		"REINDEX at_idx",
		"REINDEX at",
	)
	batteryErr(t, db, "ANALYZE nope", "no such table")
	batteryErr(t, db, "REINDEX nope", "unable to identify")
	batteryDrain(t, db, "SELECT * FROM sqlite_stat1")
}

// TestBattery40_VtabInsertEdges drives vtab INSERT error branches.
func TestBattery40_VtabInsertEdges(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE VIRTUAL TABLE fv USING fts5(a, b)",
		"INSERT INTO fv VALUES ('x', 'y')",
	)
	batteryErr(t, db, "INSERT INTO fv VALUES ('x', 'y', 'z')", "3 values for 2 columns")
	batteryErr(t, db, "INSERT INTO fv(fv) VALUES ('nonsense')", "nonsense")
	batteryVal(t, db, "SELECT count(*) FROM fv", int64(1))
}

// TestBattery40_ViewWithoutTrigger drives modification of a plain view.
func TestBattery40_ViewWithoutTrigger(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE VIEW vw AS SELECT 1 AS x")
	batteryErr(t, db, "INSERT INTO vw VALUES (2)", "cannot modify")
	batteryErr(t, db, "UPDATE vw SET x = 2", "cannot modify")
	batteryErr(t, db, "DELETE FROM vw", "cannot modify")
}

// TestBattery40_WindowAggFrames drives window aggregate frames.
func TestBattery40_WindowAggFrames(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE wv(id INTEGER PRIMARY KEY, c NUMERIC, s TEXT)",
		"INSERT INTO wv VALUES (1, 2, 'abc'), (2, 2.5, 'de'), (3, NULL, NULL), (4, '7', 'f')",
	)
	batteryDrain(t, db,
		"SELECT sum(c) OVER (ORDER BY id) FROM wv",
		"SELECT total(c) OVER (ORDER BY id) FROM wv",
		"SELECT avg(c) OVER (ORDER BY id) FROM wv",
		"SELECT min(c) OVER (ORDER BY id) FROM wv",
		"SELECT max(c) OVER (ORDER BY id) FROM wv",
		"SELECT count(*) OVER (ORDER BY id) FROM wv",
		"SELECT group_concat(s, '-') OVER (ORDER BY id) FROM wv",
		"SELECT sum(c) FILTER (WHERE c > 1) OVER (ORDER BY id) FROM wv",
		"SELECT json_group_array(s) OVER (ORDER BY id) FROM wv",
		"SELECT json_group_object(s, c) OVER (ORDER BY id) FROM wv",
		"SELECT jsonb_group_array(s) OVER (ORDER BY id) FROM wv",
		"SELECT jsonb_group_object(s, c) OVER (ORDER BY id) FROM wv",
	)
	batteryDrain(t, db,
		"SELECT sum(s) OVER () FROM wv",
		"SELECT group_concat(s) FILTER (WHERE 0) OVER () FROM wv",
		"SELECT json_group_array(s) FILTER (WHERE 0) OVER () FROM wv",
	)
}

// TestBattery40_VacuumTempBulk drives VACUUM over connection-scoped TEMP
// objects and bulk tables (batched row copy).
func TestBattery40_VacuumTempBulk(t *testing.T) {
	db := batteryDB(t)
	// Bulk table: enough rows to exercise the 50-row batch copy.
	batteryOK(t, db, "CREATE TABLE bulk(id INTEGER PRIMARY KEY, v TEXT)")
	var stmts []string
	for i := 1; i <= 120; i++ {
		stmts = append(stmts, fmt.Sprintf("INSERT INTO bulk VALUES (%d, 'v%d')", i, i))
	}
	batteryOK(t, db, stmts...)
	// TEMP table and view survive VACUUM.
	batteryOK(t, db,
		"CREATE TEMP TABLE tt(a INTEGER, b TEXT)",
	)
	var tempStmts []string
	for i := 1; i <= 120; i++ {
		tempStmts = append(tempStmts, fmt.Sprintf("INSERT INTO tt VALUES (%d, 't%d')", i, i))
	}
	batteryOK(t, db, tempStmts...)
	batteryOK(t, db, "CREATE TEMP VIEW tv AS SELECT a FROM tt WHERE b = 't1'")
	batteryOK(t, db, "VACUUM")
	batteryVal(t, db, "SELECT count(*) FROM bulk", int64(120))
	batteryVal(t, db, "SELECT count(*) FROM tt", int64(120))
	batteryVal(t, db, "SELECT count(*) FROM tv", int64(1))
}
