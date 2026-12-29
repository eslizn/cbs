package driver_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// openMemoryDB opens a fresh in-memory database.
func openMemoryDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

// openFileDB opens a file-backed database that persists across close/reopen.
func openFileDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?mode=rwc")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

// queryInts runs a query and returns the first column of every row.
func queryInts(t *testing.T, db *sql.DB, q string) []int64 {
	t.Helper()
	rows, err := db.Query(q)
	require.NoError(t, err)
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var v int64
		require.NoError(t, rows.Scan(&v))
		out = append(out, v)
	}
	require.NoError(t, rows.Err())
	return out
}

// TestDriver_RTree_BasicDML covers create, insert with explicit/NULL ids,
// auto-assigned ids, last_insert_rowid and float32 rounding.
func TestDriver_RTree_BasicDML(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2)"))

	// Explicit ids; last_insert_rowid reflects the supplied id.
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (1, 0.0, 10.0, 0.0, 10.0)"))
	var last int64
	require.NoError(t, db.QueryRow("SELECT last_insert_rowid()").Scan(&last))
	require.Equal(t, int64(1), last)

	// NULL id and omitted id both auto-assign max(rowid)+1.
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (NULL, -5.5, 5.5, -1.25, 3.75)"))
	require.NoError(t, db.QueryRow("SELECT last_insert_rowid()").Scan(&last))
	require.Equal(t, int64(2), last)
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes(x1,x2,y1,y2) VALUES (0.0, 1.0, 0.0, 1.0)"))
	require.NoError(t, db.QueryRow("SELECT last_insert_rowid()").Scan(&last))
	require.Equal(t, int64(3), last)

	// Text ids parse like SQLite's atoi.
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES ('7abc', 1.0, 2.0, 3.0, 4.0)"))

	// NULL coordinates become 0.0 (SQLite rtreeUpdate behavior).
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (8, NULL, NULL, NULL, NULL)"))

	require.Equal(t, []int64{1, 2, 3, 7, 8}, queryInts(t, db, "SELECT id FROM boxes ORDER BY id"))
	require.Equal(t, int64(5), countRows(t, db, "SELECT * FROM boxes"))

	// 0.1 rounds to SQLite's directed float32 bounds.
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE r2 USING rtree(id, a, b)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO r2 VALUES (1, 0.1, 0.1)"))
	var lo, hi float64
	require.NoError(t, db.QueryRow("SELECT a, b FROM r2 WHERE id = 1").Scan(&lo, &hi))
	require.Equal(t, 0.099999986588954926, lo)
	require.Equal(t, 0.10000000149011612, hi)
}

// TestDriver_RTree_Constraints covers geometry and unique constraints plus
// the OR IGNORE / OR REPLACE conflict algorithms.
func TestDriver_RTree_Constraints(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (1, 0.0, 10.0, 0.0, 10.0)"))

	// x1<=x2 violation matches SQLite's message.
	err := exec0(db, ctx, "INSERT INTO boxes VALUES (5, 10.0, 1.0, 0.0, 1.0)")
	require.Error(t, err)
	require.Contains(t, err.Error(), "rtree constraint failed: boxes.(x1<=x2)")

	// Duplicate id violates the unique constraint.
	err = exec0(db, ctx, "INSERT INTO boxes VALUES (1, 1.0, 2.0, 3.0, 4.0)")
	require.Error(t, err)
	require.Contains(t, err.Error(), "UNIQUE constraint failed: boxes.id")

	// OR IGNORE skips the row without failing the statement.
	require.NoError(t, exec0(db, ctx, "INSERT OR IGNORE INTO boxes VALUES (1, 1.0, 2.0, 3.0, 4.0)"))
	require.Equal(t, int64(1), countRows(t, db, "SELECT * FROM boxes"))
	var changes int64
	require.NoError(t, db.QueryRow("SELECT changes()").Scan(&changes))
	require.Equal(t, int64(0), changes)

	// OR REPLACE deletes the conflicting row and inserts the new one.
	require.NoError(t, exec0(db, ctx, "INSERT OR REPLACE INTO boxes VALUES (1, 1.0, 2.0, 3.0, 4.0)"))
	require.Equal(t, int64(1), countRows(t, db, "SELECT * FROM boxes"))
	var x1 float64
	require.NoError(t, db.QueryRow("SELECT x1 FROM boxes WHERE id = 1").Scan(&x1))
	require.Equal(t, 1.0, x1)

	// Geometry violations still fail under OR IGNORE / OR REPLACE.
	require.Error(t, exec0(db, ctx, "INSERT OR IGNORE INTO boxes VALUES (9, 5.0, 1.0, 0.0, 1.0)"))
	require.Error(t, exec0(db, ctx, "INSERT OR REPLACE INTO boxes VALUES (9, 5.0, 1.0, 0.0, 1.0)"))

	// Too few / too many columns match SQLite's module errors.
	require.Error(t, exec0(db, ctx, "CREATE VIRTUAL TABLE bad USING rtree(id, x1)"))
	require.Error(t, exec0(db, ctx, "CREATE VIRTUAL TABLE bad USING rtree(id)"))
}

// TestDriver_RTree_Query covers range and equality scans with pruning and
// the residual filter, including NULL coordinate rows.
func TestDriver_RTree_Query(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2)"))
	for i := 1; i <= 20; i++ {
		require.NoError(t, exec0(db, ctx, fmt.Sprintf(
			"INSERT INTO boxes VALUES (%d, %d.0, %d.0, 0.0, 100.0)", i, i, i+1)))
	}
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (99, NULL, NULL, NULL, NULL)"))

	require.Equal(t, []int64{5, 6, 7, 8}, queryInts(t, db, "SELECT id FROM boxes WHERE x1 >= 5 AND x2 <= 9 ORDER BY id"))
	require.Equal(t, []int64{10}, queryInts(t, db, "SELECT id FROM boxes WHERE x1 = 10 AND x2 = 11"))
	require.Equal(t, []int64{99}, queryInts(t, db, "SELECT id FROM boxes WHERE id = 99"))
	// Row 99 has all-zero coordinates; a range over 0 must include it.
	require.Equal(t, []int64{1, 99}, queryInts(t, db, "SELECT id FROM boxes WHERE x1 >= 0 AND x2 <= 2 ORDER BY id"))
	// A point query far outside every box returns nothing.
	require.Empty(t, queryInts(t, db, "SELECT id FROM boxes WHERE x1 >= 1000 AND x2 <= 2000"))
}

// TestDriver_RTree_UpdateDelete covers UPDATE of coordinates and ids,
// UPDATE OR IGNORE, and DELETE.
func TestDriver_RTree_UpdateDelete(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (1, 0.0, 10.0, 0.0, 10.0)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (2, -5.5, 5.5, -1.25, 3.75)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (3, 10.0, 20.0, 50.0, 100.0)"))

	// Coordinate update.
	require.NoError(t, exec0(db, ctx, "UPDATE boxes SET x2 = 999.0 WHERE id = 2"))
	var x2 float64
	require.NoError(t, db.QueryRow("SELECT x2 FROM boxes WHERE id = 2").Scan(&x2))
	require.Equal(t, 999.0, x2)

	// The updated box answers a range query.
	require.Equal(t, []int64{1, 2, 3}, queryInts(t, db, "SELECT id FROM boxes WHERE x1 >= -6 AND x2 <= 1000 ORDER BY id"))

	// Id update.
	require.NoError(t, exec0(db, ctx, "UPDATE boxes SET id = 20 WHERE id = 3"))
	require.Equal(t, []int64{1, 2, 20}, queryInts(t, db, "SELECT id FROM boxes ORDER BY id"))

	// Updating into a duplicate id fails unless OR IGNORE / OR REPLACE.
	require.Error(t, exec0(db, ctx, "UPDATE boxes SET id = 1 WHERE id = 20"))
	require.NoError(t, exec0(db, ctx, "UPDATE OR IGNORE boxes SET id = 1 WHERE id = 20"))
	require.Equal(t, []int64{1, 2, 20}, queryInts(t, db, "SELECT id FROM boxes ORDER BY id"))
	require.NoError(t, exec0(db, ctx, "UPDATE OR REPLACE boxes SET id = 1 WHERE id = 20"))
	require.Equal(t, []int64{1, 2}, queryInts(t, db, "SELECT id FROM boxes ORDER BY id"))

	// A geometry-violating UPDATE fails and leaves the row unchanged.
	// (id 1 is the OR REPLACE survivor with x1=10.)
	require.Error(t, exec0(db, ctx, "UPDATE boxes SET x1 = 50.0 WHERE id = 1"))
	var x1 float64
	require.NoError(t, db.QueryRow("SELECT x1 FROM boxes WHERE id = 1").Scan(&x1))
	require.Equal(t, 10.0, x1)

	// DELETE.
	require.NoError(t, exec0(db, ctx, "DELETE FROM boxes WHERE id = 1"))
	require.Equal(t, []int64{2}, queryInts(t, db, "SELECT id FROM boxes ORDER BY id"))
	// Deleting a missing id is a no-op.
	require.NoError(t, exec0(db, ctx, "DELETE FROM boxes WHERE id = 1234"))
	require.Equal(t, int64(1), countRows(t, db, "SELECT * FROM boxes"))
}

// TestDriver_RTree_Transactions covers explicit-transaction ROLLBACK and
// SAVEPOINT ROLLBACK TO recovery of the shadow tables.
func TestDriver_RTree_Transactions(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (1, 0.0, 10.0, 0.0, 10.0)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (2, 0.0, 10.0, 0.0, 10.0)"))

	// ROLLBACK reverts inserts and deletes.
	require.NoError(t, exec0(db, ctx, "BEGIN"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (100, 1.0, 2.0, 3.0, 4.0)"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM boxes WHERE id = 1"))
	require.NoError(t, exec0(db, ctx, "ROLLBACK"))
	require.Equal(t, []int64{1, 2}, queryInts(t, db, "SELECT id FROM boxes ORDER BY id"))

	// ROLLBACK TO a savepoint reverts only the work after it.
	require.NoError(t, exec0(db, ctx, "BEGIN"))
	require.NoError(t, exec0(db, ctx, "SAVEPOINT sp1"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (101, 1.0, 2.0, 3.0, 4.0)"))
	require.NoError(t, exec0(db, ctx, "ROLLBACK TO sp1"))
	require.NoError(t, exec0(db, ctx, "RELEASE sp1"))
	require.Equal(t, []int64{1, 2}, queryInts(t, db, "SELECT id FROM boxes ORDER BY id"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (102, 1.0, 2.0, 3.0, 4.0)"))
	require.NoError(t, exec0(db, ctx, "COMMIT"))
	require.Equal(t, []int64{1, 2, 102}, queryInts(t, db, "SELECT id FROM boxes ORDER BY id"))
}

// TestDriver_RTree_BulkSplitAndDelete exercises splits (root growth,
// multi-level parents), node removal and reinsertion after heavy deletes.
func TestDriver_RTree_BulkSplitAndDelete(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2)"))
	for i := 1; i <= 300; i++ {
		require.NoError(t, exec0(db, ctx, fmt.Sprintf(
			"INSERT INTO boxes VALUES (%d, %d.0, %d.0, %d.0, %d.0)", i, i, i+1, i%7, i%7+2)))
	}
	require.Equal(t, int64(300), countRows(t, db, "SELECT * FROM boxes"))

	// Range query across the split tree.
	got := queryInts(t, db, "SELECT id FROM boxes WHERE x1 >= 50 AND x1 <= 60 ORDER BY id")
	require.Len(t, got, 11)
	require.Equal(t, int64(50), got[0])
	require.Equal(t, int64(60), got[10])

	// Delete every other row (node removal + reinsertion paths).
	for i := 2; i <= 300; i += 2 {
		require.NoError(t, exec0(db, ctx, fmt.Sprintf("DELETE FROM boxes WHERE id = %d", i)))
	}
	require.Equal(t, int64(150), countRows(t, db, "SELECT * FROM boxes"))
	require.Equal(t, []int64{1, 3, 5}, queryInts(t, db, "SELECT id FROM boxes WHERE x1 >= 1 AND x1 <= 5 ORDER BY id"))

	// Delete down to a single row (id 299 survives the even-id pass) and
	// reinsert into the collapsed tree.
	for i := 1; i <= 297; i++ {
		require.NoError(t, exec0(db, ctx, fmt.Sprintf("DELETE FROM boxes WHERE id = %d", i)))
	}
	require.Equal(t, []int64{299}, queryInts(t, db, "SELECT id FROM boxes ORDER BY id"))
	for i := 400; i <= 420; i++ {
		require.NoError(t, exec0(db, ctx, fmt.Sprintf(
			"INSERT INTO boxes VALUES (%d, %d.0, %d.0, %d.0, %d.0)", i, i, i+1, i%5, i%5+2)))
	}
	require.Equal(t, int64(22), countRows(t, db, "SELECT * FROM boxes"))
	require.Equal(t, []int64{400, 401, 402}, queryInts(t, db, "SELECT id FROM boxes WHERE x1 >= 400 AND x1 <= 402 ORDER BY id"))
}

// TestDriver_RTree_PersistenceReopen verifies shadow-table persistence:
// data, queries and mutations survive a full close/reopen cycle.
func TestDriver_RTree_PersistenceReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "rtree.db")

	{
		db := openFileDB(t, path)
		require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2)"))
		for i := 1; i <= 120; i++ {
			require.NoError(t, exec0(db, ctx, fmt.Sprintf(
				"INSERT INTO boxes VALUES (%d, %d.0, %d.0, %d.0, %d.0)", i, i, i+1, i%7, i%7+2)))
		}
		require.NoError(t, exec0(db, ctx, "UPDATE boxes SET x2 = 999.0 WHERE id = 100"))
		require.NoError(t, exec0(db, ctx, "DELETE FROM boxes WHERE id = 101"))
		db.Close()
	}

	{
		db := openFileDB(t, path)
		// The virtual table and its shadow tables are in sqlite_schema.
		require.Equal(t, []int64{1}, queryInts(t, db,
			"SELECT count(*) FROM sqlite_schema WHERE name = 'boxes'"))
		require.Equal(t, int64(3), countRows(t, db,
			"SELECT name FROM sqlite_schema WHERE name LIKE 'boxes\\_%' ESCAPE '\\'"))
		// Data survived with the update and delete applied.
		require.Equal(t, int64(119), countRows(t, db, "SELECT * FROM boxes"))
		var x2 float64
		require.NoError(t, db.QueryRow("SELECT x2 FROM boxes WHERE id = 100").Scan(&x2))
		require.Equal(t, 999.0, x2)
		require.Equal(t, []int64{50, 51, 52, 53, 54, 55}, queryInts(t, db,
			"SELECT id FROM boxes WHERE x1 >= 50 AND x1 <= 55 ORDER BY id"))
		// Mutations after reopen.
		require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (1000, 1.0, 2.0, 3.0, 4.0)"))
		require.Equal(t, int64(120), countRows(t, db, "SELECT * FROM boxes"))
		db.Close()
	}

	// A second reopen still sees the post-reopen insert.
	{
		db := openFileDB(t, path)
		require.Equal(t, int64(120), countRows(t, db, "SELECT * FROM boxes"))
	}
}

// TestDriver_RTree_RenameAndDrop covers ALTER TABLE RENAME TO (shadow
// tables included) and DROP TABLE cleanup.
func TestDriver_RTree_RenameAndDrop(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes VALUES (1, 0.0, 10.0)"))

	require.NoError(t, exec0(db, ctx, "ALTER TABLE boxes RENAME TO boxes2"))
	// Shadow tables are renamed with the virtual table.
	require.Equal(t, []int64{4}, queryInts(t, db,
		"SELECT count(*) FROM sqlite_schema WHERE name IN ('boxes2', 'boxes2_node', 'boxes2_rowid', 'boxes2_parent')"))
	require.Equal(t, []int64{0}, queryInts(t, db,
		"SELECT count(*) FROM sqlite_schema WHERE name LIKE 'boxes\\_%' ESCAPE '\\' OR name = 'boxes'"))
	// Data is preserved through the rename.
	require.Equal(t, int64(1), countRows(t, db, "SELECT * FROM boxes2"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO boxes2 VALUES (2, 1.0, 2.0)"))
	require.Equal(t, []int64{1, 2}, queryInts(t, db, "SELECT id FROM boxes2 ORDER BY id"))

	require.NoError(t, exec0(db, ctx, "DROP TABLE boxes2"))
	require.Equal(t, []int64{0}, queryInts(t, db,
		"SELECT count(*) FROM sqlite_schema WHERE name LIKE 'boxes%'"))
}

// TestDriver_RTree_3D covers the three-dimensional module variant and
// equality scans on the id column.
func TestDriver_RTree_3D(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE cubes USING rtree(id, x1, x2, y1, y2, z1, z2)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO cubes VALUES (1, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO cubes VALUES (2, 5.0, 6.0, 5.0, 6.0, 5.0, 6.0)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO cubes VALUES (3, 10.0, 11.0, 10.0, 11.0, 10.0, 11.0)"))

	require.Equal(t, []int64{2}, queryInts(t, db, "SELECT id FROM cubes WHERE z1 >= 5 AND z2 <= 6"))
	require.Equal(t, []int64{1, 2, 3}, queryInts(t, db, "SELECT id FROM cubes WHERE x1 >= 0 AND x2 <= 11 ORDER BY id"))
	require.Equal(t, []int64{3}, queryInts(t, db, "SELECT id FROM cubes WHERE id = 3"))
}
