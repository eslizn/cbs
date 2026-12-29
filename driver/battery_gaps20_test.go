package driver_test

// Gap-closing battery tests (task 52) part 20: UPSERT excluded expression
// forms, statement reprepare on schema change, VACUUM INTO/errors, ATTACH
// variants, ANALYZE, datetime auto/subsec, printf edges, substr/abs edges,
// LIKE backtracking, composite-FK lookup, trigger expression forms and
// hash-join shapes.

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"database/sql"
)

func TestBattery20_UpsertExcludedExprForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE ue(a INTEGER PRIMARY KEY, b TEXT)",
		"INSERT INTO ue VALUES (1, 'x')",
		"INSERT INTO ue VALUES (1, 'y') ON CONFLICT(a) DO UPDATE SET b = excluded.b COLLATE NOCASE",
		"INSERT INTO ue VALUES (1, 'z') ON CONFLICT(a) DO UPDATE SET b = excluded.b IS NULL",
		"INSERT INTO ue VALUES (1, 'w') ON CONFLICT(a) DO UPDATE SET b = excluded.b IS NOT DISTINCT FROM 'q'",
		"INSERT INTO ue VALUES (1, 'v') ON CONFLICT(a) DO UPDATE SET b = excluded.b IN ('a', 'v')",
		"INSERT INTO ue VALUES (1, 'u') ON CONFLICT(a) DO UPDATE SET b = excluded.b BETWEEN 't' AND 'z'",
		"INSERT INTO ue VALUES (1, 't') ON CONFLICT(a) DO UPDATE SET b = excluded.b LIKE 't%'",
	)
}

func TestBattery20_ReprepareOnSchemaChange(t *testing.T) {
	db := batteryDB(t)
	db.SetMaxOpenConns(1)
	batteryOK(t, db, "CREATE TABLE t(a INTEGER, b TEXT)")
	stmt, err := db.Prepare("SELECT count(*) FROM t")
	require.NoError(t, err)
	defer stmt.Close()
	var n int64
	require.NoError(t, stmt.QueryRow().Scan(&n))
	batteryOK(t, db, "ALTER TABLE t ADD COLUMN c TEXT")
	require.NoError(t, stmt.QueryRow().Scan(&n))

	ins, err := db.Prepare("INSERT INTO t(a, b) VALUES (?, ?)")
	require.NoError(t, err)
	defer ins.Close()
	batteryOK(t, db, "CREATE TABLE t2(x INTEGER)")
	_, err = ins.Exec(1, "one")
	require.NoError(t, err)

	upd, err := db.Prepare("UPDATE t SET b = ? WHERE a = ?")
	require.NoError(t, err)
	defer upd.Close()
	batteryOK(t, db, "CREATE TABLE t3(x INTEGER)")
	_, err = upd.Exec("uno", 1)
	require.NoError(t, err)

	del, err := db.Prepare("DELETE FROM t WHERE a = ?")
	require.NoError(t, err)
	defer del.Close()
	batteryOK(t, db, "CREATE TABLE t4(x INTEGER)")
	_, err = del.Exec(1)
	require.NoError(t, err)
}

func TestBattery20_VacuumIntoAndErrors(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)",
		"INSERT INTO t VALUES (1, 'x'), (2, 'y')",
	)
	dir := t.TempDir()
	target := filepath.ToSlash(filepath.Join(dir, "vac-target.db"))
	batteryOK(t, db, "VACUUM INTO '"+target+"'")
	batteryErr(t, db, "VACUUM INTO '"+target+"'", "existing file")
	batteryOK(t, db, "BEGIN")
	batteryErr(t, db, "VACUUM", "cannot VACUUM from within a transaction")
	batteryOK(t, db, "ROLLBACK")
	batteryOK(t, db, "VACUUM")
	// VACUUM with connection-scoped temp objects.
	batteryOK(t, db,
		"CREATE TEMP TABLE tt(x INTEGER)",
		"INSERT INTO tt VALUES (1)",
		"CREATE TEMP VIEW tv AS SELECT x FROM tt",
		"VACUUM",
	)
	batteryVal(t, db, "SELECT count(*) FROM tt", int64(1))
}

func TestBattery20_AttachVariants(t *testing.T) {
	db := batteryDB(t)
	dir := t.TempDir()
	aux := filepath.ToSlash(filepath.Join(dir, "aux.db"))
	batteryOK(t, db, "CREATE TABLE main_t(a INTEGER)")
	// Pre-create an attached database containing a table and rows.
	auxDB, err := sql.Open("sqlite", aux+"?mode=rwc")
	require.NoError(t, err)
	_, err = auxDB.Exec("CREATE TABLE t(x INTEGER)")
	require.NoError(t, err)
	_, err = auxDB.Exec("INSERT INTO t VALUES (1), (2)")
	require.NoError(t, err)
	require.NoError(t, auxDB.Close())

	batteryOK(t, db, "ATTACH '"+aux+"' AS aux")
	batteryVal(t, db, "SELECT count(*) FROM aux.t", int64(2))
	batteryOK(t, db, "DETACH aux")
	// Attaching a fresh empty file initialises an empty database.
	empty := filepath.ToSlash(filepath.Join(dir, "empty.db"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "empty.db"), nil, 0o644))
	batteryOK(t, db, "ATTACH '"+empty+"' AS e")
	batteryOK(t, db, "DETACH e")
	// Error paths.
	batteryErr(t, db, "ATTACH '"+aux+"' AS main", "already in use")
	batteryErr(t, db, "ATTACH '"+aux+"' AS temp", "already in use")
	batteryOK(t, db, "ATTACH '"+aux+"' AS aux")
	batteryErr(t, db, "ATTACH '"+aux+"' AS aux", "already in use")
	batteryOK(t, db, "DETACH aux")
	bad := filepath.ToSlash(filepath.Join(dir, "bad.db"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.db"), []byte("hello world"), 0o644))
	batteryErr(t, db, "ATTACH '"+bad+"' AS bad", "not a SQLite database")
}

func TestBattery20_Analyze(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE INDEX idx_t_b ON t(b)",
		"INSERT INTO t VALUES (1, 'x'), (2, 'y'), (3, 'x')",
		"ANALYZE",
		"ANALYZE t",
		"ANALYZE idx_t_b",
	)
	batteryVal(t, db, "SELECT count(*) FROM sqlite_stat1", int64(1))
}

func TestBattery20_IntegrityCheck(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)",
		"INSERT INTO t VALUES (1, 'x'), (2, 'y')",
	)
	batteryDrain(t, db, "PRAGMA integrity_check", "PRAGMA quick_check")
}

func TestBattery20_DatetimeAutoAndSubsec(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT datetime(1092941466, 'auto')",
		"SELECT date('2451545.0', 'auto')",
		"SELECT time('2020-01-01 12:34:56.789')",
		"SELECT datetime('2020-01-01 12:34:56.789', 'auto')",
		"SELECT strftime('%H:%M:%f', '2020-01-01 12:34:56.789')",
		"SELECT time('12:34:56.5')",
		"SELECT datetime('2000-01-01 00:00:00', 'unixepoch')",
		"SELECT julianday('1092941466', 'julianday')",
	)
}

func TestBattery20_PrintfEdges(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT printf('abc%')",
		"SELECT printf('%')",
		"SELECT printf('%.0f', 2.5)",
		"SELECT printf('%.0f', 0.5)",
		"SELECT printf('%.0f', 1.5)",
		"SELECT printf('%.0f', -2.5)",
		"SELECT printf('%f', 1e300)",
		"SELECT printf('%!.17g', 2.675)",
	)
}

func TestBattery20_TextFuncEdges(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT abs('abc')",
		"SELECT abs('-2.5')",
		"SELECT abs('3')",
		"SELECT substr('hello', -10, 3)",
		"SELECT substr('hello', 3, -2)",
		"SELECT substr('hello', -10)",
		"SELECT substr(x'68656c6c6f', -10, 3)",
		"SELECT substr(x'68656c6c6f', 3, -2)",
		"SELECT substr(x'68656c6c6f', -10)",
		"SELECT substr('hello', 0, 3)",
	)
}

func TestBattery20_AggEdges(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT sum('abc')",
		"SELECT sum('1')",
		"SELECT sum(x'01')",
		"SELECT group_concat(x, ', ') FROM (SELECT 3 x UNION ALL SELECT 1 UNION ALL SELECT 2)",
		"SELECT group_concat(x ORDER BY x) FROM (SELECT 3 x UNION ALL SELECT 1 UNION ALL SELECT 2)",
		"SELECT group_concat(x, '-') FROM (SELECT 'b' x UNION ALL SELECT 'a')",
	)
}

func TestBattery20_LikeBacktrack(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT 'Xb' LIKE '%\\b' ESCAPE '\\'",
		"SELECT 'Xb' LIKE '%\\b'",
		"SELECT 'ab' LIKE '%b'",
		"SELECT 'aX' LIKE '_X'",
		"SELECT 'ax' LIKE 'a_'",
		"SELECT 'abc' LIKE 'a%c'",
	)
}

func TestBattery20_FkCompositeUnique(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE parent(a, b, c, UNIQUE(a, b))",
		"CREATE TABLE child(x, y, FOREIGN KEY(x, y) REFERENCES parent(a, b))",
		"PRAGMA foreign_keys = ON",
		"INSERT INTO parent VALUES (1, 2, 3)",
		"INSERT INTO child VALUES (1, 2)",
	)
	batteryErr(t, db, "INSERT INTO child VALUES (9, 9)", "FOREIGN KEY constraint failed")
}

func TestBattery20_TriggerExprForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER)",
		"CREATE TABLE log(x INTEGER)",
		"CREATE TRIGGER trg1 AFTER INSERT ON t BEGIN INSERT INTO log VALUES ((-new.a)); END",
		"CREATE TRIGGER trg2 AFTER INSERT ON t WHEN (new.a) > 0 BEGIN INSERT INTO log VALUES (1); END",
		"INSERT INTO t VALUES (5)",
	)
	batteryVal(t, db, "SELECT count(*) FROM log", int64(2))
}

func TestBattery20_HashJoinShapes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE tj1(a INTEGER, s TEXT)",
		"CREATE TABLE tj2(a INTEGER, s TEXT)",
	)
	for i := 0; i < 300; i++ {
		_, err := db.Exec(fmt.Sprintf("INSERT INTO tj1 VALUES (%d, 's%d')", i, i))
		require.NoError(t, err)
		_, err = db.Exec(fmt.Sprintf("INSERT INTO tj2 VALUES (%d, 's%d')", i, i))
		require.NoError(t, err)
	}
	batteryVal(t, db, "SELECT count(*) FROM tj1 JOIN tj2 ON tj1.a = tj2.a", int64(300))
	batteryVal(t, db, "SELECT count(*) FROM tj1 JOIN tj2 ON tj1.s = tj2.s", int64(300))
}
