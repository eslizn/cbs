package orm_test

// Raw-SQL sweep part 2: VALUES scans, reverse_unordered_selects, JSONB,
// last_insert_rowid, CAST and foreign-key cascades, all issued through
// GORM's Raw/Exec API against the CBS SQLite engine.

import (
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/stretchr/testify/require"
)

// TestGORM_RawValuesAndReverse covers the materialised VALUES scan and the
// reverse_unordered_selects connection option.
func TestGORM_RawValuesAndReverse(t *testing.T) {
	gdb := openGORM(t)

	// FROM (VALUES ...) materialises rows at plan time.
	var n int64
	require.NoError(t, gdb.Raw(
		"SELECT count(*) FROM (VALUES (1, 'a'), (2, 'b'), (3, 'c'))").
		Scan(&n).Error)
	require.Equal(t, int64(3), n)
	var sum int64
	require.NoError(t, gdb.Raw(
		"SELECT sum(column1) FROM (VALUES (1), (2), (3), (4))").Scan(&sum).Error)
	require.Equal(t, int64(10), sum)
	// VALUES joined against a real table.
	require.NoError(t, gdb.Exec("CREATE TABLE vt(id INTEGER PRIMARY KEY)").Error)
	require.NoError(t, gdb.Exec("INSERT INTO vt VALUES (1), (2), (5)").Error)
	require.NoError(t, gdb.Raw(
		"SELECT count(*) FROM (VALUES (1), (2), (3)) JOIN vt ON vt.id = column1").
		Scan(&n).Error)
	require.Equal(t, int64(2), n)

	// reverse_unordered_selects flips the scan order of unordered queries.
	require.NoError(t, gdb.Exec("PRAGMA reverse_unordered_selects = ON").Error)
	var names []string
	require.NoError(t, gdb.Raw("SELECT id FROM vt").Scan(&names).Error)
	require.Equal(t, []string{"5", "2", "1"}, names)
	require.NoError(t, gdb.Exec("PRAGMA reverse_unordered_selects = OFF").Error)
	require.NoError(t, gdb.Raw("SELECT id FROM vt").Scan(&names).Error)
	require.Equal(t, []string{"1", "2", "5"}, names)
}

// TestGORM_RawJSONBFunctions covers the jsonb_* family end to end.
func TestGORM_RawJSONBFunctions(t *testing.T) {
	gdb := openGORM(t)

	// Normalise a JSON text into a JSONB blob and read it back.
	blob := gormStr(t, gdb, "SELECT jsonb('{\"a\":[1,2,{\"b\":3}]}')")
	require.NotEmpty(t, blob)
	require.Equal(t, int64(3), gormInt(t, gdb,
		"SELECT json_array_length(jsonb('{\"a\":[1,2,3]}'), '$.a')"))
	require.Equal(t, "3", gormStr(t, gdb,
		"SELECT json_extract(jsonb('{\"a\":[1,2,3]}'), '$.a[2]')"))
	require.Equal(t, "array", gormStr(t, gdb,
		"SELECT json_type(jsonb('{\"a\":[1,2,3]}'), '$.a')"))
	require.Equal(t, int64(1), gormInt(t, gdb,
		"SELECT json_valid('{\"a\":1}')"))

	// JSONB_SET / JSONB_REMOVE / JSONB_PATCH mutate the blob.
	require.Equal(t, "9", gormStr(t, gdb,
		"SELECT json_extract(jsonb_set(jsonb('{\"a\":1}'), '$.a', '9'), '$.a')"))
	require.Equal(t, int64(1), gormInt(t, gdb,
		"SELECT json_extract(jsonb_remove(jsonb('{\"a\":1}'), '$.a'), '$.a') IS NULL"))
	require.Equal(t, "2", gormStr(t, gdb,
		"SELECT json_extract(jsonb_patch(jsonb('{\"a\":1}'), jsonb('{\"b\":2}')), '$.b')"))

	// JSONB_ARRAY / JSONB_OBJECT construct blobs.
	require.Equal(t, "1", gormStr(t, gdb,
		"SELECT json_extract(jsonb_array(1, 2, 3), '$[0]')"))
	require.Equal(t, "x", gormStr(t, gdb,
		"SELECT json_extract(jsonb_object('k', 'x'), '$.k')"))

	// JSONB round trip through a stored column.
	require.NoError(t, gdb.Exec("CREATE TABLE jt(v BLOB)").Error)
	require.NoError(t, gdb.Exec("INSERT INTO jt VALUES (jsonb('{\"a\":[1,2,3]}'))").Error)
	require.Equal(t, "3", gormStr(t, gdb, "SELECT json_extract(v, '$.a[2]') FROM jt"))
}

// TestGORM_RawLastInsertRowidAndCast covers last_insert_rowid() and CAST.
func TestGORM_RawLastInsertRowidAndCast(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.Exec("CREATE TABLE lid(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT)").Error)

	var id int64
	require.NoError(t, gdb.Exec("INSERT INTO lid(v) VALUES ('x')").Error)
	require.NoError(t, gdb.Raw("SELECT last_insert_rowid()").Scan(&id).Error)
	require.Equal(t, int64(1), id)
	require.NoError(t, gdb.Exec("INSERT INTO lid(v) VALUES ('y')").Error)
	require.NoError(t, gdb.Raw("SELECT last_insert_rowid()").Scan(&id).Error)
	require.Equal(t, int64(2), id)

	require.Equal(t, int64(42), gormInt(t, gdb, "SELECT CAST('42' AS INTEGER)"))
	require.Equal(t, "42", gormStr(t, gdb, "SELECT CAST(42 AS TEXT)"))
	require.Equal(t, "1.5", gormStr(t, gdb, "SELECT CAST(1.5 AS TEXT)"))
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT CAST('1.9' AS INTEGER)"))
	require.Equal(t, int64(0), gormInt(t, gdb, "SELECT CAST('abc' AS INTEGER)"))
	require.Equal(t, "2024-01-02", gormStr(t, gdb, "SELECT CAST('2024-01-02' AS TEXT)"))
}

// TestGORM_RawForeignKeys covers FK enforcement with CASCADE / SET NULL /
// RESTRICT actions through raw DDL and DML.
func TestGORM_RawForeignKeys(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.Exec("PRAGMA foreign_keys = ON").Error)

	require.NoError(t, gdb.Exec("CREATE TABLE fk_parent(id INTEGER PRIMARY KEY, name TEXT)").Error)
	require.NoError(t, gdb.Exec(
		"CREATE TABLE fk_child(id INTEGER PRIMARY KEY, parent_id INTEGER REFERENCES fk_parent(id) ON DELETE CASCADE)").Error)
	require.NoError(t, gdb.Exec("INSERT INTO fk_parent VALUES (1, 'p1'), (2, 'p2'), (3, 'p3')").Error)
	require.NoError(t, gdb.Exec("INSERT INTO fk_child VALUES (10, 1), (11, 1), (12, 2)").Error)

	// RESTRICT: deleting a referenced parent fails.
	require.NoError(t, gdb.Exec("CREATE TABLE fk_strict(id INTEGER PRIMARY KEY, parent_id INTEGER REFERENCES fk_parent(id) ON DELETE RESTRICT)").Error)
	require.NoError(t, gdb.Exec("INSERT INTO fk_strict VALUES (20, 3)").Error)
	require.Error(t, gdb.Exec("DELETE FROM fk_parent WHERE id = 3").Error)

	// CASCADE: deleting the parent removes the children.
	require.NoError(t, gdb.Exec("DELETE FROM fk_parent WHERE id = 1").Error)
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT count(*) FROM fk_child"))

	// SET NULL: deleting the parent nulls the child reference.
	require.NoError(t, gdb.Exec(
		"CREATE TABLE fk_null(id INTEGER PRIMARY KEY, parent_id INTEGER REFERENCES fk_parent(id) ON DELETE SET NULL)").Error)
	require.NoError(t, gdb.Exec("INSERT INTO fk_null VALUES (30, 2)").Error)
	require.NoError(t, gdb.Exec("DELETE FROM fk_parent WHERE id = 2").Error)
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT count(*) FROM fk_null WHERE parent_id IS NULL"))

	// Inserting a child with a missing parent is rejected.
	require.Error(t, gdb.Exec("INSERT INTO fk_child(parent_id) VALUES (999)").Error)
}

// TestGORM_RawCTERecursiveAndMore covers recursive CTEs plus UNION
// variations through GORM Raw.
func TestGORM_RawCTERecursiveAndMore(t *testing.T) {
	gdb := openGORM(t)

	// Recursive CTE counting to ten.
	require.Equal(t, int64(55), gormInt(t, gdb,
		"WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM cnt WHERE x < 10) SELECT sum(x) FROM cnt"))

	// CTE chaining: one CTE feeding the next (b sees a's value 2, so 2*3=6).
	require.Equal(t, "6", gormStr(t, gdb,
		"WITH a(x) AS (SELECT 2), b(y) AS (SELECT x * 3 FROM a) SELECT y FROM b"))

	// INTERSECT and EXCEPT set operations.
	require.Equal(t, int64(1), gormInt(t, gdb,
		"SELECT count(*) FROM (SELECT 1 UNION SELECT 2 INTERSECT SELECT 2)"))
	require.Equal(t, int64(1), gormInt(t, gdb,
		"SELECT count(*) FROM (SELECT 1 UNION SELECT 2 EXCEPT SELECT 2)"))

	// EXISTS / NOT EXISTS and scalar subqueries.
	require.Equal(t, int64(1), gormInt(t, gdb,
		"SELECT CASE WHEN EXISTS (SELECT 1 WHERE 1 = 1) THEN 1 ELSE 0 END"))
	require.Equal(t, int64(7), gormInt(t, gdb,
		"SELECT (SELECT 7)"))
}

// TestGORM_RawMiscScalars extends scalar coverage with printf, abs, round,
// length, instr, substr, replace, trim, upper/lower, hex and changes().
func TestGORM_RawMiscScalars(t *testing.T) {
	gdb := openGORM(t)

	require.Equal(t, "05", gormStr(t, gdb, "SELECT printf('%02d', 5)"))
	require.Equal(t, "3.14", gormStr(t, gdb, "SELECT printf('%.2f', 3.14159)"))
	require.Equal(t, "xx", gormStr(t, gdb, "SELECT printf('%*s', 2, 'xx')"))
	require.Equal(t, "ab", gormStr(t, gdb, "SELECT printf('%s', 'ab')"))
	require.Equal(t, int64(5), gormInt(t, gdb, "SELECT abs(-5)"))
	require.Equal(t, "3.5", gormStr(t, gdb, "SELECT round(3.456, 1)"))
	require.Equal(t, int64(4), gormInt(t, gdb, "SELECT length('abcd')"))
	require.Equal(t, int64(3), gormInt(t, gdb, "SELECT instr('abcd', 'cd')"))
	require.Equal(t, "bcd", gormStr(t, gdb, "SELECT substr('abcd', 2)"))
	require.Equal(t, "aXd", gormStr(t, gdb, "SELECT replace('abcd', 'bc', 'X')"))
	require.Equal(t, "ab", gormStr(t, gdb, "SELECT trim('  ab  ')"))
	require.Equal(t, "ABC", gormStr(t, gdb, "SELECT upper('abc')"))
	require.Equal(t, "abc", gormStr(t, gdb, "SELECT lower('ABC')"))
	require.Equal(t, "414243", gormStr(t, gdb, "SELECT hex('ABC')"))

	// changes() reflects the last statement's affected row count.
	require.NoError(t, gdb.Exec("CREATE TABLE chg(id INTEGER PRIMARY KEY)").Error)
	require.NoError(t, gdb.Exec("INSERT INTO chg VALUES (1), (2), (3)").Error)
	require.Equal(t, int64(3), gormInt(t, gdb, "SELECT changes()"))
	require.NoError(t, gdb.Exec("UPDATE chg SET id = id").Error)
	require.Equal(t, int64(3), gormInt(t, gdb, "SELECT changes()"))

	// Type probing functions.
	require.Equal(t, "integer", gormStr(t, gdb, "SELECT typeof(1)"))
	require.Equal(t, "text", gormStr(t, gdb, "SELECT typeof('x')"))
	require.Equal(t, "real", gormStr(t, gdb, "SELECT typeof(1.5)"))
	require.Equal(t, "null", gormStr(t, gdb, "SELECT typeof(NULL)"))
}

// TestGORM_RawMergeJoin forces the planner's external-sort merge-join path
// by growing the database past the hash-join memory cap (8 MiB) and then
// equi-joining two unindexed tables.
func TestGORM_RawMergeJoin(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.Exec("CREATE TABLE merge_a(id INTEGER PRIMARY KEY, k INTEGER, pad TEXT)").Error)
	require.NoError(t, gdb.Exec("CREATE TABLE merge_b(id INTEGER PRIMARY KEY, k INTEGER, pad TEXT)").Error)

	// 200 x 64 KiB rows on each side push the database well past 8 MiB so
	// the planner cannot build an in-memory hash table.
	blob := strings.Repeat("x", 64*1024)
	require.NoError(t, gdb.Transaction(func(tx *gorm.DB) error {
		for i := 0; i < 200; i++ {
			require.NoError(t, tx.Exec("INSERT INTO merge_a(k, pad) VALUES (?, ?)", i%50, blob).Error)
			require.NoError(t, tx.Exec("INSERT INTO merge_b(k, pad) VALUES (?, ?)", i%50, blob).Error)
		}
		return nil
	}))

	var n int64
	require.NoError(t, gdb.Model(&struct{}{}).
		Joins("JOIN merge_b ON merge_b.k = merge_a.k").
		Table("merge_a").
		Count(&n).Error)
	require.Equal(t, int64(800), n)
}

// TestGORM_RawErrorPaths covers documented error surfaces: duplicate
// primary keys, NOT NULL violations and missing tables.
func TestGORM_RawErrorPaths(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.Exec("CREATE TABLE err_t(id INTEGER PRIMARY KEY, v TEXT NOT NULL)").Error)

	require.Error(t, gdb.Exec("INSERT INTO err_t VALUES (1, 'a'), (1, 'b')").Error)
	require.Error(t, gdb.Exec("INSERT INTO err_t(id) VALUES (2)").Error)
	var miss any
	require.Error(t, gdb.Raw("SELECT * FROM no_such_table").Scan(&miss).Error)
	require.NoError(t, gdb.Exec("INSERT INTO err_t VALUES (3, 'c')").Error)
}
