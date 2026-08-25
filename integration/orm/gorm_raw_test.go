package orm_test

// GORM Raw-SQL feature sweep: datetime/printf/json/window/CTE/set-op/
// explain/pragma/without-rowid/trigger statements issued through GORM's
// documented Raw API, validating CBS's SQLite surface indirectly.

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// gormStr runs a single-value raw query and returns the scanned string.
func gormStr(t *testing.T, gdb *gorm.DB, sql string) string {
	t.Helper()
	var out string
	require.NoError(t, gdb.Raw(sql).Scan(&out).Error, "sql: %s", sql)
	return out
}

// gormInt runs a single-value raw query and returns the scanned int64.
func gormInt(t *testing.T, gdb *gorm.DB, sql string) int64 {
	t.Helper()
	var out int64
	require.NoError(t, gdb.Raw(sql).Scan(&out).Error, "sql: %s", sql)
	return out
}

// gormFloat runs a single-value raw query and returns the scanned float64.
func gormFloat(t *testing.T, gdb *gorm.DB, sql string) float64 {
	t.Helper()
	var out float64
	require.NoError(t, gdb.Raw(sql).Scan(&out).Error, "sql: %s", sql)
	return out
}

// seedRawUsers populates orm_users with the standard alice/bob/carol set.
func seedRawUsers(t *testing.T, gdb *gorm.DB) {
	t.Helper()
	require.NoError(t, gdb.AutoMigrate(&ormUser{}))
	users := []ormUser{
		{Name: "alice", Age: 30, Email: "alice@example.com", Score: 9.5, Active: true, JoinedAt: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)},
		{Name: "bob", Age: 25, Email: "bob@example.com", Score: 7.25, Active: true, JoinedAt: time.Date(2024, 2, 3, 0, 0, 0, 0, time.UTC)},
		{Name: "carol", Age: 35, Email: "", Score: 6.0, Active: false, JoinedAt: time.Date(2024, 3, 4, 0, 0, 0, 0, time.UTC)},
	}
	require.NoError(t, gdb.Create(&users).Error)
}

func TestGORM_RawDateTimeFunctions(t *testing.T) {
	gdb := openGORM(t)
	require.Equal(t, "2024-01-02 03:04:05", gormStr(t, gdb, "SELECT datetime('2024-01-02 03:04:05')"))
	require.Equal(t, "2024-01-02", gormStr(t, gdb, "SELECT date('2024-01-02 03:04:05')"))
	require.Equal(t, "03:04:05", gormStr(t, gdb, "SELECT time('2024-01-02 03:04:05')"))
	require.Equal(t, "2024-01-03 03:04:05", gormStr(t, gdb, "SELECT datetime('2024-01-02 03:04:05', '+1 day')"))
	require.Equal(t, "2024-01-02 00:00:00", gormStr(t, gdb, "SELECT datetime('2024-01-02 03:04:05', 'start of day')"))
	// 'utc' assumes local time; expectation follows the machine timezone.
	_, offset := time.Now().Zone()
	utcShift := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC).Add(-time.Duration(offset) * time.Second).Format("2006-01-02 15:04:05")
	require.Equal(t, utcShift, gormStr(t, gdb, "SELECT datetime('2024-01-02 03:04:05', 'utc')"))
	require.Equal(t, "2024-01-02", gormStr(t, gdb, "SELECT strftime('%Y-%m-%d', '2024-01-02 03:04:05')"))
	require.Equal(t, "07:08", gormStr(t, gdb, "SELECT strftime('%H:%M', '2024-01-02 07:08:09')"))
	require.Equal(t, "031", gormStr(t, gdb, "SELECT strftime('%j', '2024-01-31 00:00:00')"))
	require.Equal(t, int64(1704153600), gormInt(t, gdb, "SELECT unixepoch('2024-01-02 00:00:00')"))
	require.Equal(t, "2024-01-02 00:00:00", gormStr(t, gdb, "SELECT datetime(unixepoch('2024-01-02 00:00:00'), 'unixepoch')"))
	jd := gormFloat(t, gdb, "SELECT julianday('2024-01-01')")
	require.InDelta(t, 2460310.5, jd, 0.001)
	diff := gormStr(t, gdb, "SELECT timediff('2024-01-03 00:00:00', '2024-01-01 00:00:00')")
	require.Equal(t, "+0000-00-02 00:00:00.000", diff)
	// now-based functions: only sanity-check the shape.
	require.True(t, len(gormStr(t, gdb, "SELECT datetime('now')")) >= 19)
	require.Greater(t, gormInt(t, gdb, "SELECT strftime('%s', 'now')"), int64(0))
	// date arithmetic used inside a predicate over a real table.
	seedRawUsers(t, gdb)
	require.Equal(t, int64(2), gormInt(t, gdb,
		"SELECT count(*) FROM orm_users WHERE joined_at >= datetime('2024-01-15')"))
	require.Equal(t, int64(1), gormInt(t, gdb,
		"SELECT count(*) FROM orm_users WHERE strftime('%Y', joined_at) = '2024' AND age > 30"))
}

func TestGORM_RawPrintf(t *testing.T) {
	gdb := openGORM(t)
	require.Equal(t, "00042", gormStr(t, gdb, "SELECT printf('%05d', 42)"))
	require.Equal(t, "+42", gormStr(t, gdb, "SELECT printf('%+d', 42)"))
	require.Equal(t, "3.14", gormStr(t, gdb, "SELECT printf('%.2f', 3.14159)"))
	require.Equal(t, "a-b", gormStr(t, gdb, "SELECT printf('%s-%s', 'a', 'b')"))
	require.Equal(t, "ff", gormStr(t, gdb, "SELECT printf('%x', 255)"))
	require.Equal(t, "10", gormStr(t, gdb, "SELECT printf('%o', 8)"))
	require.Equal(t, "6", gormStr(t, gdb, "SELECT printf('%c', 65)"))
	require.Equal(t, "h", gormStr(t, gdb, "SELECT printf('%c', 'hello')"))
	require.Equal(t, "12", gormStr(t, gdb, "SELECT printf('%d', '12')"))
	require.Equal(t, "18446744073709551615", gormStr(t, gdb, "SELECT printf('%u', -1)"))
	require.Equal(t, "ab  |", gormStr(t, gdb, "SELECT printf('%-4s|', 'ab')"))
	require.Equal(t, "0x1F", gormStr(t, gdb, "SELECT printf('0x%02X', 31)"))
	require.Equal(t, "1.500000e+00", gormStr(t, gdb, "SELECT printf('%e', 1.5)"))
	require.Equal(t, "1e+07", gormStr(t, gdb, "SELECT printf('%g', 1e7)"))
}

func TestGORM_RawJSON(t *testing.T) {
	gdb := openGORM(t)
	require.Equal(t, `{"a":1}`, gormStr(t, gdb, "SELECT json('{\"a\":1}')"))
	require.Equal(t, int64(2), gormInt(t, gdb, "SELECT json_extract('{\"a\":{\"b\":2}}', '$.a.b')"))
	require.Equal(t, `{"x":5}`, gormStr(t, gdb, "SELECT json_set('{}', '$.x', 5)"))
	require.Equal(t, `[1,"two",null]`, gormStr(t, gdb, "SELECT json_array(1, 'two', NULL)"))
	require.Equal(t, `{"a":1}`, gormStr(t, gdb, "SELECT json_object('a', 1)"))
	require.Equal(t, int64(3), gormInt(t, gdb, "SELECT json_array_length('[1,2,3]')"))
	require.Equal(t, `{"b":2}`, gormStr(t, gdb, "SELECT json_remove('{\"a\":1,\"b\":2}', '$.a')"))
	require.Equal(t, "integer", gormStr(t, gdb, "SELECT json_type('{\"a\":1}', '$.a')"))
	require.Equal(t, int64(0), gormInt(t, gdb, "SELECT json_valid('nope')"))
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT json_valid('{\"a\":1}')"))
	require.Equal(t, `"hi"`, gormStr(t, gdb, "SELECT json_quote('hi')"))

	// JSON aggregates over a table.
	seedRawUsers(t, gdb)
	require.Equal(t, `[30,25,35]`, gormStr(t, gdb, "SELECT json_group_array(age ORDER BY age) FROM orm_users"))
	require.Equal(t, `{"alice":30,"bob":25,"carol":35}`,
		gormStr(t, gdb, "SELECT json_group_object(name, age) FROM orm_users"))

	// json_each table-valued function.
	rows, err := gdb.Raw("SELECT key, value FROM json_each('{\"a\":1,\"b\":2}') ORDER BY key").Rows()
	require.NoError(t, err)
	defer rows.Close()
	var keys []string
	var vals []int64
	for rows.Next() {
		var key string
		var val int64
		require.NoError(t, rows.Scan(&key, &val))
		keys = append(keys, key)
		vals = append(vals, val)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"a", "b"}, keys)
	require.Equal(t, []int64{1, 2}, vals)
}

func TestGORM_RawWindowFunctions(t *testing.T) {
	gdb := openGORM(t)
	seedRawUsers(t, gdb)
	type windowRow struct {
		Name     string
		RowNum   int64
		Rank     int64
		SumAge   int64
		LagAge   int64
		CountAll int64
		FirstVal string
	}
	var rows []windowRow
	require.NoError(t, gdb.Raw(`
		SELECT name,
		       ROW_NUMBER() OVER (ORDER BY age) AS row_num,
		       RANK() OVER (ORDER BY age) AS rank,
		       SUM(age) OVER (ORDER BY age ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS sum_age,
		       LAG(age, 1, 0) OVER (ORDER BY age) AS lag_age,
		       COUNT(*) OVER (PARTITION BY active) AS count_all,
		       FIRST_VALUE(name) OVER (ORDER BY age) AS first_val
		FROM orm_users ORDER BY age`).Scan(&rows).Error)
	require.Len(t, rows, 3)
	require.Equal(t, "bob", rows[0].Name)
	require.Equal(t, int64(1), rows[0].RowNum)
	require.Equal(t, int64(25), rows[0].SumAge)
	require.Equal(t, int64(0), rows[0].LagAge)
	require.Equal(t, int64(2), rows[0].CountAll)
	require.Equal(t, "bob", rows[0].FirstVal)
	require.Equal(t, "alice", rows[1].Name)
	require.Equal(t, int64(2), rows[1].RowNum)
	require.Equal(t, int64(55), rows[1].SumAge)
	require.Equal(t, int64(25), rows[1].LagAge)
	require.Equal(t, "carol", rows[2].Name)
	require.Equal(t, int64(3), rows[2].RowNum)
	require.Equal(t, int64(90), rows[2].SumAge)
	require.Equal(t, int64(1), rows[2].CountAll)
}

func TestGORM_RawCTEAndSetOps(t *testing.T) {
	gdb := openGORM(t)
	seedRawUsers(t, gdb)
	// Plain CTE.
	require.Equal(t, int64(2), gormInt(t, gdb,
		"WITH adults AS (SELECT * FROM orm_users WHERE age >= 30) SELECT count(*) FROM adults"))
	// Recursive CTE.
	require.Equal(t, int64(10), gormInt(t, gdb,
		"WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM seq WHERE x < 4) SELECT sum(x) FROM seq"))
	// UNION / UNION ALL / INTERSECT / EXCEPT.
	require.Equal(t, int64(3), gormInt(t, gdb,
		"SELECT count(*) FROM (SELECT age FROM orm_users WHERE age < 30 UNION SELECT age FROM orm_users WHERE age >= 30)"))
	require.Equal(t, int64(1), gormInt(t, gdb,
		"SELECT count(*) FROM (SELECT age FROM orm_users WHERE age < 30 INTERSECT SELECT age FROM orm_users WHERE age < 35)"))
	require.Equal(t, int64(1), gormInt(t, gdb,
		"SELECT count(*) FROM (SELECT age FROM orm_users EXCEPT SELECT age FROM orm_users WHERE age >= 30)"))
	var names []string
	require.NoError(t, gdb.Raw(
		"SELECT name FROM orm_users WHERE age >= 30 UNION ALL SELECT name FROM orm_users WHERE age < 30 ORDER BY 1").
		Scan(&names).Error)
	require.Equal(t, []string{"alice", "bob", "carol"}, names)
}

func TestGORM_RawExplainAndPragmas(t *testing.T) {
	gdb := openGORM(t)
	seedRawUsers(t, gdb)

	// EXPLAIN and EXPLAIN QUERY PLAN are row-returning queries.
	rows, err := gdb.Raw("EXPLAIN QUERY PLAN SELECT name FROM orm_users WHERE age > 25").Rows()
	require.NoError(t, err)
	require.True(t, rows.Next())
	rows.Close()
	rows, err = gdb.Raw("EXPLAIN SELECT 1").Rows()
	require.NoError(t, err)
	require.True(t, rows.Next())
	rows.Close()

	// Pragmas through Raw: single-value and multi-row forms.
	require.Equal(t, "ok", gormStr(t, gdb, "PRAGMA integrity_check"))
	require.NoError(t, gdb.Exec("PRAGMA user_version = 7").Error)
	require.Equal(t, int64(7), gormInt(t, gdb, "PRAGMA user_version"))
	require.Greater(t, gormInt(t, gdb, "PRAGMA page_count"), int64(0))
	require.GreaterOrEqual(t, gormInt(t, gdb, "PRAGMA schema_version"), int64(0))
	rows, err = gdb.Raw("PRAGMA database_list").Rows()
	require.NoError(t, err)
	require.True(t, rows.Next())
	var dbSeq int64
	var dbName, dbFile string
	require.NoError(t, rows.Scan(&dbSeq, &dbName, &dbFile))
	rows.Close()
	require.Equal(t, "main", dbName)

	rows, err = gdb.Raw("PRAGMA table_info(orm_users)").Rows()
	require.NoError(t, err)
	cols := 0
	for rows.Next() {
		cols++
		var cid int64
		var name, typ string
		var notNull, pk int64
		var dflt any
		require.NoError(t, rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk))
	}
	rows.Close()
	require.GreaterOrEqual(t, cols, 8)

	rows, err = gdb.Raw("PRAGMA index_list(orm_users)").Rows()
	require.NoError(t, err)
	idxCount := 0
	for rows.Next() {
		idxCount++
		var seq int64
		var name, origin string
		var unique, partial int64
		require.NoError(t, rows.Scan(&seq, &name, &unique, &origin, &partial))
	}
	rows.Close()
	require.GreaterOrEqual(t, idxCount, 4)

	rows, err = gdb.Raw("PRAGMA index_info(idx_orm_users_name)").Rows()
	require.NoError(t, err)
	require.True(t, rows.Next())
	var seqno, cid int64
	var name string
	require.NoError(t, rows.Scan(&seqno, &cid, &name))
	rows.Close()
	require.Equal(t, "name", name)

	// foreign_key_check returns no rows on a clean database.
	rows, err = gdb.Raw("PRAGMA foreign_key_check").Rows()
	require.NoError(t, err)
	require.False(t, rows.Next())
	rows.Close()
}

func TestGORM_RawWithoutRowidAndTriggers(t *testing.T) {
	gdb := openGORM(t)
	// WITHOUT ROWID table with single and composite primary keys.
	require.NoError(t, gdb.Exec("CREATE TABLE wr(a TEXT PRIMARY KEY, b INTEGER) WITHOUT ROWID").Error)
	require.NoError(t, gdb.Exec("CREATE TABLE wr2(a INTEGER, b INTEGER, c TEXT, PRIMARY KEY (a, b)) WITHOUT ROWID").Error)
	require.NoError(t, gdb.Exec("INSERT INTO wr VALUES ('x', 1), ('y', 2)").Error)
	require.NoError(t, gdb.Exec("INSERT INTO wr2 VALUES (1, 1, 'p'), (1, 2, 'q')").Error)
	require.Equal(t, int64(2), gormInt(t, gdb, "SELECT count(*) FROM wr"))
	require.Equal(t, "q", gormStr(t, gdb, "SELECT c FROM wr2 WHERE a = 1 AND b = 2"))
	require.NoError(t, gdb.Exec("UPDATE wr SET b = b + 10 WHERE a = 'x'").Error)
	require.Equal(t, int64(11), gormInt(t, gdb, "SELECT b FROM wr WHERE a = 'x'"))
	require.NoError(t, gdb.Exec("DELETE FROM wr WHERE a = 'y'").Error)
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT count(*) FROM wr"))

	// Triggers: AFTER INSERT / AFTER UPDATE / AFTER DELETE write an audit row.
	// The table must exist before CREATE TRIGGER; seed inserts happen after
	// the triggers are attached so they are captured too.
	require.NoError(t, gdb.AutoMigrate(&ormUser{}))
	require.NoError(t, gdb.Exec("CREATE TABLE audit_log(event TEXT, name TEXT)").Error)
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER trg_ai AFTER INSERT ON orm_users
		BEGIN INSERT INTO audit_log VALUES ('insert', NEW.name); END`).Error)
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER trg_au AFTER UPDATE OF age ON orm_users
		BEGIN INSERT INTO audit_log VALUES ('update', NEW.name); END`).Error)
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER trg_ad AFTER DELETE ON orm_users
		BEGIN INSERT INTO audit_log VALUES ('delete', OLD.name); END`).Error)
	seedRawUsers(t, gdb)
	require.NoError(t, gdb.Exec("UPDATE orm_users SET age = age + 1 WHERE name = 'bob'").Error)
	require.NoError(t, gdb.Exec("DELETE FROM orm_users WHERE name = 'carol'").Error)
	require.Equal(t, int64(5), gormInt(t, gdb, "SELECT count(*) FROM audit_log"))
	require.Equal(t, "insert", gormStr(t, gdb, "SELECT event FROM audit_log WHERE name = 'alice'"))
	require.Equal(t, "update", gormStr(t, gdb, "SELECT event FROM audit_log WHERE name = 'bob'"))
	require.Equal(t, "delete", gormStr(t, gdb, "SELECT event FROM audit_log WHERE name = 'carol'"))
	require.NoError(t, gdb.Exec("DROP TRIGGER trg_ai").Error)

	// BEFORE INSERT trigger with RAISE(IGNORE) suppresses the row.
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER trg_bi BEFORE INSERT ON orm_users
		WHEN NEW.name = 'blocked'
		BEGIN SELECT RAISE(IGNORE); END`).Error)
	require.NoError(t, gdb.Exec("INSERT INTO orm_users (name, age) VALUES ('blocked', 1)").Error)
	require.Equal(t, int64(0), gormInt(t, gdb, "SELECT count(*) FROM orm_users WHERE name = 'blocked'"))
}

func TestGORM_RawScalarFunctions(t *testing.T) {
	gdb := openGORM(t)
	seedRawUsers(t, gdb)
	// String functions.
	require.Equal(t, "HELLO", gormStr(t, gdb, "SELECT upper('hello')"))
	require.Equal(t, "hello", gormStr(t, gdb, "SELECT lower('HELLO')"))
	require.Equal(t, int64(5), gormInt(t, gdb, "SELECT length('hello')"))
	require.Equal(t, "ell", gormStr(t, gdb, "SELECT substr('hello', 2, 3)"))
	require.Equal(t, int64(3), gormInt(t, gdb, "SELECT instr('hello', 'll')"))
	require.Equal(t, "x  y", gormStr(t, gdb, "SELECT replace('x a y', 'a', '')"))
	require.Equal(t, "x", gormStr(t, gdb, "SELECT trim('  x  ')"))
	require.Equal(t, "x  ", gormStr(t, gdb, "SELECT ltrim('  x  ')"))
	require.Equal(t, "  x", gormStr(t, gdb, "SELECT rtrim('  x  ')"))
	require.Equal(t, "A", gormStr(t, gdb, "SELECT char(65)"))
	require.Equal(t, int64(65), gormInt(t, gdb, "SELECT unicode('A')"))
	require.Equal(t, "4142", gormStr(t, gdb, "SELECT hex('AB')"))
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT 'abc' GLOB 'a*'"))
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT 'abc' LIKE 'A%'"))
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT 'a%c' LIKE 'a\\%c' ESCAPE '\\'"))
	require.Equal(t, int64(0), gormInt(t, gdb, "SELECT 'abc' LIKE 'a\\%c' ESCAPE '\\'"))

	// Null handling and conditionals.
	require.Equal(t, "d", gormStr(t, gdb, "SELECT coalesce(NULL, 'd')"))
	require.Equal(t, int64(5), gormInt(t, gdb, "SELECT ifnull(NULL, 5)"))
	require.Equal(t, "y", gormStr(t, gdb, "SELECT iif(1 > 0, 'y', 'n')"))
	require.Equal(t, "text", gormStr(t, gdb, "SELECT typeof('x')"))
	require.Equal(t, "integer", gormStr(t, gdb, "SELECT typeof(1)"))
	require.Equal(t, "'a'", gormStr(t, gdb, "SELECT quote('a')"))

	// Math functions.
	require.Equal(t, int64(3), gormInt(t, gdb, "SELECT abs(-3)"))
	require.Equal(t, "3.14", gormStr(t, gdb, "SELECT round(3.14159, 2)"))
	require.Equal(t, int64(4), gormInt(t, gdb, "SELECT ceil(3.2)"))
	require.Equal(t, int64(3), gormInt(t, gdb, "SELECT floor(3.8)"))
	require.Equal(t, int64(3), gormInt(t, gdb, "SELECT sqrt(9)"))
	require.Equal(t, int64(8), gormInt(t, gdb, "SELECT pow(2, 3)"))
	require.InDelta(t, 2.71828, gormFloat(t, gdb, "SELECT exp(1)"), 0.0001)
	require.InDelta(t, 1.0, gormFloat(t, gdb, "SELECT ln(2.718281828)"), 0.001)
	require.InDelta(t, 2.0, gormFloat(t, gdb, "SELECT log10(100)"), 0.0001)
	require.InDelta(t, 1.0, gormFloat(t, gdb, "SELECT sin(1.5707963267948966)"), 0.0001)
	require.InDelta(t, 0.0, gormFloat(t, gdb, "SELECT cos(1.5707963267948966)"), 0.0001)
	require.InDelta(t, 45.0, gormFloat(t, gdb, "SELECT degrees(0.7853981633974483)"), 0.001)
	require.InDelta(t, 0.7853981633974483, gormFloat(t, gdb, "SELECT radians(45)"), 0.0001)

	// Scalar min/max and arithmetic.
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT min(3, 1, 2)"))
	require.Equal(t, int64(3), gormInt(t, gdb, "SELECT max(3, 1, 2)"))
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT 5 % 2"))
	require.Equal(t, int64(16), gormInt(t, gdb, "SELECT 1 << 4"))
	require.Equal(t, int64(12), gormInt(t, gdb, "SELECT ~(-13)"))
	require.Equal(t, int64(12), gormInt(t, gdb, "SELECT CAST('12' AS INTEGER)"))
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT CAST(1.9 AS INTEGER)"))
	require.Equal(t, "a", gormStr(t, gdb, "SELECT CAST('a' AS TEXT)"))

	// Column-level expressions over seeded rows.
	require.Equal(t, "ALICE", gormStr(t, gdb, "SELECT upper(name) FROM orm_users WHERE name = 'alice'"))
	require.Equal(t, "bob@example.com", gormStr(t, gdb, "SELECT replace(email, 'bob', 'bob') FROM orm_users WHERE name = 'bob'"))
}
