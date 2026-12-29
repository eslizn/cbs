package driver_test

// Gap-closing battery tests (task 52) part 24: PRAGMA query-form paths in
// driver.Stmt.QueryContext (storage pragmas, header read/write, schema
// pragmas, error paths) plus RETURNING-through-Query and attached-database
// variants.

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBattery24_PragmaQueryForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)",
		"CREATE TABLE gen(a INTEGER, b INTEGER GENERATED ALWAYS AS (a*2) STORED, c INTEGER GENERATED ALWAYS AS (a+1) VIRTUAL)",
		"CREATE INDEX t_b ON t(b)",
		"CREATE TABLE wr(a INTEGER, b TEXT, PRIMARY KEY(a, b)) WITHOUT ROWID",
		"CREATE INDEX wr_b ON wr(b)",
		"CREATE TABLE parent(id INTEGER PRIMARY KEY, name TEXT)",
		"CREATE TABLE child(cid INTEGER PRIMARY KEY, pid INTEGER REFERENCES parent(id))",
		"CREATE TABLE child2(x INTEGER REFERENCES parent)",
		"INSERT INTO t VALUES (1, 'x'), (2, 'y')",
		"INSERT INTO wr VALUES (1, 'x'), (2, 'y')",
		"INSERT INTO parent VALUES (1, 'p')",
		"INSERT INTO child VALUES (1, 99)",
	)
	aux := filepath.Join(t.TempDir(), "aux.db")
	{
		auxDB, err := sql.Open("sqlite", aux+"?mode=rwc")
		require.NoError(t, err)
		_, err = auxDB.Exec("CREATE TABLE q(v TEXT)")
		require.NoError(t, err)
		_, err = auxDB.Exec("INSERT INTO q VALUES ('hello')")
		require.NoError(t, err)
		require.NoError(t, auxDB.Close())
	}
	batteryOK(t, db, "ATTACH DATABASE '"+aux+"' AS aux")
	// Read forms through Query.
	batteryDrain(t, db,
		"PRAGMA busy_timeout",
		"PRAGMA secure_delete",
		"PRAGMA freelist_count",
		"PRAGMA wal_checkpoint",
		"PRAGMA application_id",
		"PRAGMA schema_version",
		"PRAGMA user_version",
		"PRAGMA page_count",
		"PRAGMA page_size",
		"PRAGMA encoding",
		"PRAGMA database_list",
		"PRAGMA table_list",
		"PRAGMA compile_options",
		"PRAGMA function_list",
		"PRAGMA module_list",
		"PRAGMA integrity_check",
		"PRAGMA quick_check",
		"PRAGMA foreign_key_check",
		"PRAGMA index_list(t)",
		"PRAGMA index_list(wr)",
		"PRAGMA index_xinfo(t_b)",
		"PRAGMA index_xinfo(wr_b)",
		"PRAGMA index_info(t_b)",
		"PRAGMA index_info(missing_idx)",
		"PRAGMA table_info(t)",
		"PRAGMA table_info(missing_tbl)",
		"PRAGMA table_xinfo(gen)",
		"PRAGMA table_xinfo(missing_tbl)",
		"PRAGMA foreign_key_list(child)",
		"PRAGMA foreign_key_list(child2)",
		"PRAGMA journal_mode",
		"PRAGMA synchronous",
		"PRAGMA locking_mode",
		"PRAGMA cache_size",
		"PRAGMA collation_list",
	)
	// Assignment forms through Query.
	batteryDrain(t, db,
		"PRAGMA busy_timeout=5000",
		"PRAGMA secure_delete=ON",
		"PRAGMA application_id=999",
		"PRAGMA user_version=42",
		"PRAGMA schema_version=3",
	)
	// Error paths.
	batteryDrain(t, db,
		"PRAGMA secure_delete=fast",
		"PRAGMA secure_delete=1",
		"PRAGMA secure_delete=0",
	)
	batteryQErr(t, db, "PRAGMA page_size=4096", "PRAGMA page_size")
	batteryQErr(t, db, "PRAGMA page_count=3", "PRAGMA page_count")
	batteryQErr(t, db, "PRAGMA encoding=utf8", "PRAGMA encoding")
	batteryQErr(t, db, "PRAGMA no_such_pragma=1", "")
	// Header reads while a transaction is open (openTx reader path).
	batteryOK(t, db, "BEGIN")
	batteryDrain(t, db,
		"PRAGMA application_id",
		"PRAGMA schema_version",
		"PRAGMA page_count",
		"PRAGMA page_size",
	)
	batteryOK(t, db, "COMMIT")
	// RETURNING statements queried through database/sql.
	batteryDrain(t, db,
		"INSERT INTO t VALUES (10, 'r') RETURNING a, b",
		"UPDATE t SET b = 'z' WHERE a = 10 RETURNING a, b",
		"DELETE FROM t WHERE a = 10 RETURNING a",
	)
	batteryVal(t, db, "SELECT count(*) FROM t", int64(2))
}

func TestBattery24_PragmaAttachList(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE main_t(a INTEGER)")
	aux := filepath.Join(t.TempDir(), "aux2.db")
	{
		auxDB, err := sql.Open("sqlite", aux+"?mode=rwc")
		require.NoError(t, err)
		_, err = auxDB.Exec("CREATE TABLE et(x INTEGER)")
		require.NoError(t, err)
		require.NoError(t, auxDB.Close())
	}
	batteryOK(t, db, "ATTACH DATABASE '"+aux+"' AS extra")
	batteryDrain(t, db, "PRAGMA database_list", "PRAGMA table_list")
}

func TestBattery24_ClosedConnQuery(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", dir+"/c.db?mode=rwc")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	err = db.QueryRow("SELECT 1").Scan(new(any))
	require.Error(t, err)
}
