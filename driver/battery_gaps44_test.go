package driver_test

// Gap-closing battery tests (task 52) part 44: sqlite_master alias
// introspection, ON CONFLICT DO NOTHING over composite-primary-key
// conflicts, and time.Time bind/scan interop (mattn-compatible).

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestBattery_SQLiteMasterAlias verifies that sqlite_master is queryable
// as the legacy alias of sqlite_schema, the way GORM's migrator
// introspects tables, columns and indexes.
func TestBattery_SQLiteMasterAlias(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t1(a INTEGER, b TEXT)",
		"CREATE INDEX idx_t1_a ON t1(a)",
	)
	// Same rows through both names.
	batteryVal(t, db, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 't1'", int64(1))
	batteryVal(t, db, "SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 't1'", int64(1))
	batteryVal(t, db, "SELECT count(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = 't1' AND name = 'idx_t1_a'", int64(1))
	// Column presence via LIKE on the stored CREATE TABLE text.
	batteryVal(t, db, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND tbl_name = 't1' AND sql LIKE '%a %'", int64(1))
	// Missing objects report zero, not an error.
	batteryVal(t, db, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'missing'", int64(0))
	// Parameterized introspection matches GORM's generated SQL.
	var count int64
	require.NoError(t, db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type = ? AND tbl_name = ? AND name = ?",
		"index", "t1", "idx_t1_a").Scan(&count))
	require.Equal(t, int64(1), count)
}

// TestBattery_OnConflictDoNothingPrimaryKey verifies that a bare
// ON CONFLICT DO NOTHING swallows composite-primary-key uniqueness
// conflicts (GORM emits this for many2many join-table inserts).
func TestBattery_OnConflictDoNothingPrimaryKey(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE jt(a INTEGER, b INTEGER, PRIMARY KEY (a, b))",
		"INSERT INTO jt VALUES (1, 1), (1, 2) ON CONFLICT DO NOTHING",
		"INSERT INTO jt VALUES (1, 1), (1, 2), (1, 3) ON CONFLICT DO NOTHING",
	)
	batteryVal(t, db, "SELECT count(*) FROM jt", int64(3))
	batteryVal(t, db, "SELECT count(*) FROM jt WHERE a = 1 AND b = 3", int64(1))
}

// TestBattery_TimeBindAndScan verifies time.Time parameters bind as text
// timestamps (mattn format) and that timestamp/datetime/date columns scan
// back into time.Time, matching mattn/go-sqlite3 semantics.
func TestBattery_TimeBindAndScan(t *testing.T) {
	path := t.TempDir() + "/time.db"
	db, err := sqlOpen(t, path+"?mode=rwc")
	require.NoError(t, err)
	batteryOK(t, db, "CREATE TABLE t(ts DATETIME, d DATE, note TEXT)")

	now := time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC)
	_, err = db.Exec("INSERT INTO t VALUES (?, ?, ?)", now, now, "plain")
	require.NoError(t, err)

	var ts, d time.Time
	var note string
	require.NoError(t, db.QueryRow("SELECT ts, d, note FROM t").Scan(&ts, &d, &note))
	require.True(t, ts.Equal(now), "ts = %v, want %v", ts, now)
	require.True(t, d.Equal(now), "d = %v, want %v", d, now)
	require.Equal(t, "plain", note)

	// The stored text uses the mattn SQLiteTimestampFormats[0] layout and
	// survives a reopen (declared type rebuilt from sqlite_schema).
	require.NoError(t, db.Close())
	db, err = sqlOpen(t, path+"?mode=rw")
	require.NoError(t, err)
	require.NoError(t, db.QueryRow("SELECT ts FROM t").Scan(&ts))
	require.True(t, ts.Equal(now), "reopen ts = %v", ts)

	// Non-datetime columns keep TEXT as string.
	var raw string
	require.NoError(t, db.QueryRow("SELECT note FROM t").Scan(&raw))
	require.Equal(t, "plain", raw)

	// INTEGER unix seconds / milliseconds in a datetime column.
	_, err = db.Exec("INSERT INTO t(ts) VALUES (?)", int64(1700000000))
	require.NoError(t, err)
	require.NoError(t, db.QueryRow("SELECT ts FROM t WHERE ts = 1700000000").Scan(&ts))
	require.True(t, ts.Equal(time.Unix(1700000000, 0).UTC()), "unix ts = %v", ts)
	_, err = db.Exec("INSERT INTO t(ts) VALUES (?)", int64(1700000000000))
	require.NoError(t, err)
	require.NoError(t, db.QueryRow("SELECT ts FROM t WHERE ts = 1700000000000").Scan(&ts))
	require.True(t, ts.Equal(time.Unix(0, 1700000000000*int64(time.Millisecond)).UTC()), "ms ts = %v", ts)

	// Unparseable text in a datetime column scans as zero time (mattn).
	_, err = db.Exec("INSERT INTO t(ts) VALUES (?)", "not-a-date")
	require.NoError(t, err)
	require.NoError(t, db.QueryRow("SELECT ts FROM t WHERE note IS NULL AND ts = 'not-a-date'").Scan(&ts))
	require.True(t, ts.IsZero(), "zero ts = %v", ts)
}
