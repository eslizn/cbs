package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// TestDriver_M4_4_CreateIndex_Basic covers the golden path: create a table,
// insert rows, create an index, then run an equality-lookup that the
// planner should route through the new index.
func TestDriver_M4_4_CreateIndex_Basic(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()

	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	stmt, err := db.PrepareContext(ctx, "INSERT INTO t VALUES (?, ?)")
	require.NoError(t, err)
	for i := 0; i < 5; i++ {
		_, err = stmt.ExecContext(ctx, int64(i*10), "v"+itoa(i))
		require.NoError(t, err)
	}
	stmt.Close()

	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_a ON t(a)"))

	// Lookup by indexed column.
	var b string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t WHERE a = ?", 30).Scan(&b))
	require.Equal(t, "v3", b)

	// Non-existent value → no rows.
	rows, err := db.QueryContext(ctx, "SELECT b FROM t WHERE a = ?", 999)
	require.NoError(t, err)
	require.False(t, rows.Next())
	rows.Close()
}

// TestDriver_M4_4_Index_MaintainedOnInsert verifies INSERT after CREATE
// INDEX populates the index automatically.
func TestDriver_M4_4_Index_MaintainedOnInsert(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'one')"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_a ON t(a)"))
	// New row after index creation must still be reachable via the index.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (99, 'ninety-nine')"))

	var b string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t WHERE a = ?", 99).Scan(&b))
	require.Equal(t, "ninety-nine", b)
}

// TestDriver_M4_4_Index_MaintainedOnDelete verifies DELETE removes the
// row from the secondary index.
func TestDriver_M4_4_Index_MaintainedOnDelete(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'one'), (2, 'two'), (3, 'three')"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_a ON t(a)"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM t WHERE a = 2"))

	// Deleted key must NOT surface via index lookup.
	rows, err := db.QueryContext(ctx, "SELECT b FROM t WHERE a = ?", 2)
	require.NoError(t, err)
	require.False(t, rows.Next())
	rows.Close()

	// Remaining keys still reachable.
	var b string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t WHERE a = ?", 3).Scan(&b))
	require.Equal(t, "three", b)
}

// TestDriver_M4_4_Index_MaintainedOnUpdate verifies UPDATE removes the old
// index entry and inserts the new one.
func TestDriver_M4_4_Index_MaintainedOnUpdate(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'one')"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_a ON t(a)"))

	// Change the indexed column.
	require.NoError(t, exec0(db, ctx, "UPDATE t SET a = 42 WHERE b = 'one'"))

	// Old key gone.
	rows, err := db.QueryContext(ctx, "SELECT b FROM t WHERE a = ?", 1)
	require.NoError(t, err)
	require.False(t, rows.Next())
	rows.Close()

	// New key present.
	var b string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t WHERE a = ?", 42).Scan(&b))
	require.Equal(t, "one", b)
}

// TestDriver_M4_4_CreateIndex_UniqueIfNotExists exercises optional flags.
func TestDriver_M4_4_CreateIndex_UniqueIfNotExists(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX IF NOT EXISTS idx_u ON t(a)"))
	// Second attempt is a no-op with IF NOT EXISTS.
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX IF NOT EXISTS idx_u ON t(a)"))
	// Without IF NOT EXISTS on a duplicate, we should fail.
	err := exec0(db, ctx, "CREATE INDEX idx_u ON t(a)")
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "already exists")
}

func TestDriver_CreateIndexRejectsSchemaObjectNameConflicts(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW taken AS SELECT a FROM t"))
	require.Error(t, exec0(db, ctx, "CREATE INDEX taken ON t(a)"))
	require.Error(t, exec0(db, ctx, "CREATE INDEX IF NOT EXISTS taken ON t(a)"))
}

// TestDriver_M4_4_Index_PersistsAcrossReopen ensures the index survives a
// fresh connection: sqlite_schema round-trips through loadCatalog and the
// planner still routes through it.
func TestDriver_M4_4_Index_PersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "persist.db")
	dsn := path + "?mode=rwc"

	{
		db, err := sql.Open("sqlite", dsn)
		require.NoError(t, err)
		ctx := context.Background()
		require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
		require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10, 'ten'), (20, 'twenty'), (30, 'thirty')"))
		require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_a ON t(a)"))
		require.NoError(t, db.Close())
	}

	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()

	var b string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t WHERE a = ?", 20).Scan(&b))
	require.Equal(t, "twenty", b)
}

func TestDriver_CreateIndexKeyMetadataPersistsAcrossReopen(t *testing.T) {
	dsn, path := rwDSN(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v TEXT COLLATE NOCASE)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_v ON t(v DESC)"))
	require.NoError(t, db.Close())

	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	var seq, cid, desc, key int64
	var name, coll string
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA index_xinfo(t_v)").Scan(&seq, &cid, &name, &desc, &coll, &key))
	require.Equal(t, int64(1), desc)
	require.Equal(t, "NOCASE", coll)
}

func TestDriver_PartialIndexMaintainsMembershipAcrossMutationsAndReopen(t *testing.T) {
	dsn, path := rwDSN(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, -1), (2, 1), (3, 2)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX t_v_positive ON t(v) WHERE v > 0"))
	// Values outside the predicate never conflict.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (4, -1)"))
	var outsideCount int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE v = -1").Scan(&outsideCount))
	require.Equal(t, int64(2), outsideCount)
	// Values inside it do, including rows present before the index was built.
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES (5, 1)"))
	// Enter and leave the predicate through UPDATE; the maintained index must
	// follow both transitions.
	require.NoError(t, exec0(db, ctx, "UPDATE t SET v = 3 WHERE id = 1"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES (6, 3)"))
	require.NoError(t, exec0(db, ctx, "UPDATE t SET v = -3 WHERE id = 1"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (6, 3)"))
	require.NoError(t, db.Close())

	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.QueryContext(ctx, "PRAGMA index_list(t)")
	require.NoError(t, err)
	defer rows.Close()
	var partial int64
	for rows.Next() {
		var seq, unique int64
		var name, origin string
		require.NoError(t, rows.Scan(&seq, &name, &unique, &origin, &partial))
		if name == "t_v_positive" {
			break
		}
	}
	require.Equal(t, int64(1), partial)
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES (7, 3)"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM t WHERE id = 6"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (7, 3)"))
}

func TestDriver_PartialIndexRejectsBoundParameters(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	_, err = db.ExecContext(ctx, "CREATE INDEX t_v ON t(v) WHERE v > ?", 0)
	require.Error(t, err)
}

func TestDriver_PartialIndexRejectsStatementTimeFunctions(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v TEXT)"))
	require.Error(t, exec0(db, ctx, "CREATE INDEX t_v ON t(v) WHERE date() IS NOT NULL"))
}

func TestDriver_PartialIndexRejectsRandomFunctions(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.Error(t, exec0(db, ctx, "CREATE INDEX t_v ON t(v) WHERE random() > 0"))
}

func TestDriver_DropIndexRemovesConstraintAndPersists(t *testing.T) {
	dsn, path := rwDSN(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX t_v ON t(v)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "DROP INDEX t_v"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "DROP INDEX IF EXISTS t_v"))
	require.NoError(t, db.Close())

	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&count))
	require.Equal(t, int64(2), count)
	rows, err := db.QueryContext(ctx, "PRAGMA index_list(t)")
	require.NoError(t, err)
	defer rows.Close()
	require.False(t, rows.Next())
}

func TestDriver_DropIndexRejectsImplicitConstraintIndex(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER UNIQUE)"))
	require.Error(t, exec0(db, ctx, "DROP INDEX sqlite_autoindex_t_1"))
}

func TestDriver_DropIndexIfExistsRejectsDifferentObjectType(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT a FROM t"))
	require.Error(t, exec0(db, ctx, "DROP INDEX IF EXISTS v"))
}

// TestDriver_M4_4_CreateIndex_Errors covers the analyzer-level rejects.
func TestDriver_M4_4_CreateIndex_Errors(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	// Table does not exist.
	err := exec0(db, ctx, "CREATE INDEX idx_x ON no_such_table(a)")
	require.Error(t, err)

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	// Column does not exist.
	err = exec0(db, ctx, "CREATE INDEX idx_x ON t(no_such_col)")
	require.Error(t, err)
}

// TestDriver_M4_5_UniqueIndex_InsertConflict — INSERT that would produce
// a duplicate value on a UNIQUE index must fail.
func TestDriver_M4_5_UniqueIndex_InsertConflict(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX idx_a ON t(a)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'one')"))
	// Duplicate value must fail.
	err := exec0(db, ctx, "INSERT INTO t VALUES (1, 'ONE')")
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "unique")
	// Original row unchanged.
	var b string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t WHERE a = ?", 1).Scan(&b))
	require.Equal(t, "one", b)
}

// TestDriver_M4_5_UniqueIndex_CreateOnDuplicates — CREATE UNIQUE INDEX on
// a table that already has duplicate values must fail.
func TestDriver_M4_5_UniqueIndex_CreateOnDuplicates(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1), (2), (1)"))
	err := exec0(db, ctx, "CREATE UNIQUE INDEX idx_a ON t(a)")
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "unique")
}

// TestDriver_M4_5_UniqueIndex_UpdateConflict — UPDATE that produces a
// duplicate on a UNIQUE index must fail.
func TestDriver_M4_5_UniqueIndex_UpdateConflict(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'one'), (2, 'two')"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX idx_a ON t(a)"))
	// UPDATE that would collide the two rows must fail.
	err := exec0(db, ctx, "UPDATE t SET a = 1 WHERE b = 'two'")
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "unique")

	// UPDATE to a distinct value succeeds.
	require.NoError(t, exec0(db, ctx, "UPDATE t SET a = 42 WHERE b = 'two'"))
}

// TestDriver_M4_5_UniqueIndex_NullDistinct — NULL values in the indexed
// columns are treated as distinct (SQLite semantics), so multiple NULL
// entries do not collide.
func TestDriver_M4_5_UniqueIndex_NullDistinct(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX idx_a ON t(a)"))
	// Multiple NULLs allowed.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(b) VALUES ('one')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(b) VALUES ('two')"))
	// Non-null still enforces uniqueness.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (5, 'five')"))
	err := exec0(db, ctx, "INSERT INTO t VALUES (5, 'FIVE')")
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "unique")
}

// TestDriver_M4_5_UniqueIndex_MultiColumn — UNIQUE(a,b) allows same a with
// different b, but rejects same (a,b) tuple.
func TestDriver_M4_5_UniqueIndex_MultiColumn(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b INTEGER, c TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX idx_ab ON t(a, b)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 10, 'x')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 20, 'y')")) // same a, different b
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (2, 10, 'z')")) // different a, same b
	// Duplicate (1, 10) rejected.
	err := exec0(db, ctx, "INSERT INTO t VALUES (1, 10, 'w')")
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "unique")
}

func TestDriver_UniqueNoCaseIndexRejectsCaseVariant(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX t_v ON t(v COLLATE NOCASE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES('Alpha')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES('alpha')"))
}

func TestDriver_UniqueNoCaseIndexSurvivesUpdateAndReopen(t *testing.T) {
	dsn, path := rwDSN(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX t_v ON t(v COLLATE NOCASE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES('Alpha'),('Beta')"))
	require.Error(t, exec0(db, ctx, "UPDATE t SET v='ALPHA' WHERE v='Beta'"))
	require.NoError(t, db.Close())

	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES('alpha')"))
}
