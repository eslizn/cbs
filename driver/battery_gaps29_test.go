package driver_test

// Gap-closing battery tests (task 52) part 29: connection-pragma write
// forms, withTx conflict/rollback paths and savepoint error branches.

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBattery29_PragmaExecForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"PRAGMA application_id=123",
		"PRAGMA user_version=7",
		"PRAGMA schema_version=2",
		"PRAGMA journal_mode=WAL",
		"PRAGMA journal_mode=DELETE",
		"PRAGMA synchronous=FULL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA locking_mode=EXCLUSIVE",
		"PRAGMA locking_mode=NORMAL",
		"PRAGMA cache_size=2048",
		"PRAGMA wal_checkpoint=0",
		"PRAGMA foreign_keys=ON",
		"PRAGMA defer_foreign_keys=ON",
		"PRAGMA recursive_triggers=ON",
		"PRAGMA case_sensitive_like=ON",
		"PRAGMA query_only=OFF",
	)
	batteryErr(t, db, "PRAGMA application_id=notanumber", "invalid value")
	batteryErr(t, db, "PRAGMA user_version=notanumber", "invalid value")
	batteryErr(t, db, "PRAGMA busy_timeout=-5", "invalid value")
	batteryErr(t, db, "PRAGMA foreign_keys=notabool", "invalid value")
	batteryErr(t, db, "PRAGMA bogus=1", "PRAGMA bogus")
	batteryDrain(t, db,
		"PRAGMA journal_mode",
		"PRAGMA synchronous",
		"PRAGMA locking_mode",
		"PRAGMA cache_size",
		"PRAGMA application_id",
		"PRAGMA user_version",
		"PRAGMA schema_version",
		"PRAGMA busy_timeout",
		"PRAGMA secure_delete",
	)
}

func TestBattery29_WithTxConflictPaths(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	// query_only blocks writes.
	batteryOK(t, db, "PRAGMA query_only=ON")
	batteryErr(t, db, "INSERT INTO t VALUES (1, 'x')", "readonly")
	batteryOK(t, db, "PRAGMA query_only=OFF")
	batteryOK(t, db, "INSERT INTO t VALUES (1, 'x'), (2, 'y')")
	// Plain statement error inside an explicit transaction.
	batteryOK(t, db, "BEGIN")
	batteryErr(t, db, "INSERT INTO t VALUES (1, 'dup')", "")
	batteryOK(t, db, "INSERT INTO t VALUES (3, 'z')")
	batteryOK(t, db, "COMMIT")
	batteryVal(t, db, "SELECT count(*) FROM t", int64(3))
	// OR FAIL keeps the transaction open.
	batteryOK(t, db, "BEGIN")
	batteryErr(t, db, "INSERT OR FAIL INTO t VALUES (1, 'f')", "")
	batteryOK(t, db, "INSERT INTO t VALUES (4, 'w')")
	batteryOK(t, db, "COMMIT")
	batteryVal(t, db, "SELECT count(*) FROM t", int64(4))
	// OR ROLLBACK aborts the whole transaction (tx is gone afterwards).
	batteryOK(t, db, "BEGIN")
	batteryOK(t, db, "INSERT INTO t VALUES (5, 'v')")
	batteryErr(t, db, "INSERT OR ROLLBACK INTO t VALUES (1, 'r')", "")
	batteryVal(t, db, "SELECT count(*) FROM t WHERE a = 5", int64(0))
	batteryOK(t, db, "INSERT INTO t VALUES (6, 'u')")
	// OR ABORT (default) rolls back just the statement.
	batteryOK(t, db, "BEGIN")
	batteryOK(t, db, "INSERT INTO t VALUES (7, 'q')")
	batteryErr(t, db, "INSERT INTO t VALUES (1, 'dup')", "")
	batteryOK(t, db, "COMMIT")
	batteryVal(t, db, "SELECT count(*) FROM t", int64(6))
}

func TestBattery29_SavepointErrors(t *testing.T) {
	dir := t.TempDir()
	ro, err := sql.Open("sqlite", dir+"/ro.db?mode=ro")
	require.NoError(t, err)
	defer ro.Close()
	_, err = ro.Exec("SAVEPOINT s1")
	require.Error(t, err)

	db := batteryDB(t)
	batteryOK(t, db, "PRAGMA query_only=ON")
	_, err = db.Exec("SAVEPOINT s1")
	require.Error(t, err)
	batteryOK(t, db, "PRAGMA query_only=OFF")
	batteryOK(t, db,
		"SAVEPOINT a",
		"SAVEPOINT b",
		"RELEASE b",
		"ROLLBACK TO a",
		"RELEASE a",
	)
}
