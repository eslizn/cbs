package driver_test

// Gap-closing battery tests (task 52) part 36: hash-join key shapes, CTE
// dedup/limits, CAST edge paths, json_each roots, savepoint/transaction
// error branches and reachable DML/vtab error paths.

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBattery36_HashJoinShapes drives the HashJoin int/string/multi-key
// branches including lazy string-hash promotion on NULL keys.
func TestBattery36_HashJoinShapes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE a(id INTEGER, t TEXT, k1 TEXT, k2 INTEGER)",
		"CREATE TABLE b(id INTEGER, t TEXT, k1 TEXT, k2 INTEGER)",
		"INSERT INTO a VALUES (1, 'x', 'p', 1), (2, 'y', 'q', 2), (3, NULL, 'r', 3)",
		"INSERT INTO b VALUES (10, 'x', 'p', 1), (11, 'y', 'q', 2), (12, 'z', 's', 4)",
	)
	batteryDrain(t, db,
		"SELECT a.id, b.id FROM a JOIN b ON a.t = b.t",
		"SELECT a.id, b.id FROM a JOIN b ON a.id = b.id",
		"SELECT a.id, b.id FROM a JOIN b ON a.k1 = b.k1 AND a.k2 = b.k2",
		"SELECT a.id, b.id FROM a JOIN b ON a.id = b.k2",
	)
	// Many right rows force value-block reallocation ( > 128 rows ).
	batteryOK(t, db, "CREATE TABLE big(x INTEGER)")
	for i := 0; i < 300; i++ {
		batteryOK(t, db, "INSERT INTO big VALUES ("+itoa(i)+")")
	}
	batteryDrain(t, db, "SELECT count(*) FROM big a JOIN big b ON a.x = b.x")
}

// TestBattery36_CTEEdges drives recursive-CTE UNION dedup and LIMIT
// branches.
func TestBattery36_CTEEdges(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION SELECT x + 1 FROM c WHERE x < 5) SELECT * FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION SELECT 1) SELECT * FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 100 LIMIT 5) SELECT * FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 3), d(y) AS (SELECT * FROM c) SELECT * FROM d",
	)
}

// TestBattery36_CastEdges drives CAST corner conversions: blob/real/text
// to text, blob to int/real, numeric casts.
func TestBattery36_CastEdges(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT CAST(NULL AS TEXT)",
		"SELECT CAST(X'4142' AS TEXT)",
		"SELECT CAST(1.5 AS INTEGER)",
		"SELECT CAST(1 AS REAL)",
		"SELECT CAST(1 AS TEXT)",
		"SELECT CAST(1.5 AS TEXT)",
		"SELECT CAST('abc' AS INTEGER)",
		"SELECT CAST('1.5' AS INTEGER)",
		"SELECT CAST(X'31' AS INTEGER)",
		"SELECT CAST(1 AS BLOB)",
		"SELECT CAST(1.5 AS BLOB)",
		"SELECT CAST('abc' AS BLOB)",
		"SELECT CAST(X'31' AS REAL)",
		"SELECT CAST(1 AS NUMERIC)",
		"SELECT CAST('1e2' AS REAL)",
	)
}

// TestBattery36_JSONEachEdges drives json_each/json_tree root paths.
func TestBattery36_JSONEachEdges(t *testing.T) {
	db := batteryDB(t)
	batteryDrain(t, db,
		"SELECT * FROM json_each(NULL)",
		"SELECT * FROM json_each('[1,2,3]', '$[1]')",
		"SELECT * FROM json_each('{\"a\": [1,2]}', '$.a')",
		"SELECT * FROM json_tree('{\"a\": 1}')",
		"SELECT * FROM json_each(X'7b2261223a317d')",
	)
	batteryErr(t, db, "SELECT * FROM json_each('{bad json')", "")
	batteryErr(t, db, "SELECT json('{bad json')", "")
}

// TestBattery36_TxEdges drives savepoint/transaction error branches and
// RELEASE commit paths.
func TestBattery36_TxEdges(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlOpen(t, dir+"/tx.db?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	batteryOK(t, db, "CREATE TABLE t(a INTEGER)")
	// Read-only connection rejects BEGIN/SAVEPOINT.
	ro, err := sqlOpen(t, dir+"/tx.db?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	batteryErr(t, ro, "BEGIN", "")
	batteryErr(t, ro, "SAVEPOINT sp", "")
	// Double BEGIN, COMMIT/ROLLBACK without a transaction.
	batteryErr(t, db, "BEGIN; BEGIN", "")
	batteryErr(t, db, "COMMIT", "")
	batteryErr(t, db, "ROLLBACK", "")
	// Savepoint sequence: explicit BEGIN + nested savepoints + RELEASE.
	batteryOK(t, db,
		"BEGIN",
		"INSERT INTO t VALUES (1)",
		"SAVEPOINT sp1",
		"INSERT INTO t VALUES (2)",
		"SAVEPOINT sp2",
		"UPDATE t SET a = a + 10",
		"ROLLBACK TO sp2",
		"RELEASE sp2",
		"RELEASE sp1",
		"COMMIT",
	)
	batteryVal(t, db, "SELECT count(*) FROM t", int64(2))
}

// TestBattery36_DMLErrors drives reachable DML/vtab error paths.
func TestBattery36_DMLErrors(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE gen(a INTEGER, b INTEGER AS (a * 2) VIRTUAL)",
		"CREATE TABLE up(t INTEGER)",
		"CREATE VIRTUAL TABLE rt USING rtree(id, x0, x1, y0, y1)",
		"CREATE TABLE src(x INTEGER)",
		"INSERT INTO src VALUES (1)",
	)
	batteryErr(t, db, "UPDATE gen SET b = 5 WHERE a = 1", "")
	batteryErr(t, db, "UPDATE rt SET x0 = 1 FROM src WHERE rt.id = 1", "")
	batteryErr(t, db, "INSERT INTO gen(b) VALUES (5)", "")
	batteryErr(t, db, "UPDATE gen SET a = 1, b = 2", "")
}

// TestBattery36_WindowErrors drives window-function error branches.
func TestBattery36_WindowErrors(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE w(v INTEGER)", "INSERT INTO w VALUES (1), (2)")
	batteryErr(t, db, "SELECT nth_value(v, 0) OVER (ORDER BY v) FROM w", "")
	batteryErr(t, db, "SELECT nth_value(v, -1) OVER (ORDER BY v) FROM w", "")
	batteryErr(t, db, "SELECT ntile(0) OVER (ORDER BY v) FROM w", "")
	batteryErr(t, db, "SELECT lag(v) OVER () FROM w", "")
}

// TestBattery36_AttachEdges drives ATTACH DATABASE variants: attach a
// pre-created database, cross-schema queries, DETACH and re-ATTACH.
func TestBattery36_AttachEdges(t *testing.T) {
	db := batteryDB(t)
	dir := t.TempDir()
	aux := filepath.ToSlash(filepath.Join(dir, "aux.db"))
	// Pre-create the attached database with a table and rows.
	auxDB, err := sqlOpen(t, aux+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	batteryOK(t, auxDB,
		"CREATE TABLE u(b INTEGER)",
		"INSERT INTO u VALUES (1)",
	)
	require.NoError(t, auxDB.Close())

	batteryOK(t, db, "CREATE TABLE t(a INTEGER)")
	batteryOK(t, db, "ATTACH DATABASE '"+aux+"' AS aux")
	batteryOK(t, db, "INSERT INTO t VALUES (5)")
	batteryDrain(t, db, "SELECT * FROM aux.u", "SELECT * FROM t JOIN aux.u ON 1=1")
	batteryVal(t, db, "SELECT count(*) FROM aux.u", int64(1))
	batteryOK(t, db, "DETACH DATABASE aux")
	batteryErr(t, db, "SELECT * FROM aux.u", "not found")
	batteryOK(t, db, "ATTACH DATABASE '"+aux+"' AS aux2")
	batteryDrain(t, db, "SELECT * FROM aux2.u")
	batteryErr(t, db, "ATTACH DATABASE '"+aux+"' AS aux2", "already in use")
	batteryOK(t, db, "DETACH DATABASE aux2")
}
