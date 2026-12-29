package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// Auto-vacuum: PRAGMA auto_vacuum takes effect on a fresh database, pages
// are reclaimed at commit (full mode) or via PRAGMA incremental_vacuum
// (incremental mode), and the pointer-map pages are reserved.

func TestDriver_AutoVacuumFullReclaimsOnDrop(t *testing.T) {
	dsn, path := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.Equal(t, int64(0), pragmaInt(t, db, ctx, "PRAGMA auto_vacuum"))
	require.NoError(t, exec0(db, ctx, "PRAGMA auto_vacuum=1"))
	require.Equal(t, int64(1), pragmaInt(t, db, ctx, "PRAGMA auto_vacuum"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	for i := 0; i < 60; i++ {
		_, err := db.ExecContext(ctx, "INSERT INTO t VALUES (?, 'payload-payload-payload-payload')", i)
		require.NoError(t, err)
	}
	// Page 2 is the pointer-map page in an auto-vacuum database.
	require.NoError(t, exec0(db, ctx, "DROP TABLE t"))

	// Full auto-vacuum at commit must reclaim the freed pages: the
	// database is back to a single page (the header page).
	require.Equal(t, int64(1), pragmaInt(t, db, ctx, "PRAGMA page_count"))
	require.Equal(t, int64(0), pragmaInt(t, db, ctx, "PRAGMA freelist_count"))

	// Data written after the vacuum works and pages are reused.
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t2(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t2 VALUES (42)"))
	var v int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a FROM t2").Scan(&v))
	require.Equal(t, int64(42), v)

	// A reopened connection sees the same mode and data.
	require.NoError(t, db.Close())
	db2, err := sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db2.Close()
	require.Equal(t, int64(1), pragmaInt(t, db2, ctx, "PRAGMA auto_vacuum"))
	require.NoError(t, db2.QueryRowContext(ctx, "SELECT a FROM t2").Scan(&v))
	require.Equal(t, int64(42), v)
}

func TestDriver_AutoVacuumIncrementalVacuum(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "PRAGMA auto_vacuum=incremental"))
	require.Equal(t, int64(2), pragmaInt(t, db, ctx, "PRAGMA auto_vacuum"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	for i := 0; i < 60; i++ {
		_, err := db.ExecContext(ctx, "INSERT INTO t VALUES (?, 'payload-payload-payload-payload')", i)
		require.NoError(t, err)
	}
	require.NoError(t, exec0(db, ctx, "DROP TABLE t"))
	free := pragmaInt(t, db, ctx, "PRAGMA freelist_count")
	pages := pragmaInt(t, db, ctx, "PRAGMA page_count")
	require.Greater(t, free, int64(0), "incremental mode keeps freed pages")
	require.Greater(t, pages, int64(1))

	// PRAGMA incremental_vacuum moves the tail pages into the free slots
	// and truncates; the freelist drains and the page count shrinks.
	require.NoError(t, exec0(db, ctx, "PRAGMA incremental_vacuum"))
	require.Equal(t, int64(0), pragmaInt(t, db, ctx, "PRAGMA freelist_count"))
	require.Less(t, pragmaInt(t, db, ctx, "PRAGMA page_count"), pages)

	// A bounded form vacuuming 0 pages is a no-op on an already-empty db.
	require.NoError(t, exec0(db, ctx, "PRAGMA incremental_vacuum(10)"))

	// Data still works afterwards.
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t2(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t2 VALUES (7)"))
	var v int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a FROM t2").Scan(&v))
	require.Equal(t, int64(7), v)
}

func TestDriver_AutoVacuumSetIgnoredOnExistingDatabase(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "PRAGMA auto_vacuum=1"))
	require.Equal(t, int64(0), pragmaInt(t, db, ctx, "PRAGMA auto_vacuum"),
		"setting auto_vacuum after the header exists must be ignored")
}

func TestDriver_AutoVacuumValues(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	// Keywords and numbers, with out-of-range values clamped to 0 like
	// SQLite's getAutoVacuum.
	require.NoError(t, exec0(db, ctx, "PRAGMA auto_vacuum=full"))
	require.Equal(t, int64(1), pragmaInt(t, db, ctx, "PRAGMA auto_vacuum"))
	require.NoError(t, exec0(db, ctx, "PRAGMA auto_vacuum=2"))
	require.Equal(t, int64(2), pragmaInt(t, db, ctx, "PRAGMA auto_vacuum"))
	require.NoError(t, exec0(db, ctx, "PRAGMA auto_vacuum=none"))
	require.Equal(t, int64(0), pragmaInt(t, db, ctx, "PRAGMA auto_vacuum"))
}

// TestDriver_AutoVacuumDiskLayout verifies the pointer-map page appears at
// page 2 in an auto-vacuum database created by CBS: the first table's root
// lands on page 3 instead of page 2.
func TestDriver_AutoVacuumDiskLayout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "av.db")
	db, err := sql.Open("sqlite", path+"?mode=rwc")
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "PRAGMA auto_vacuum=1"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1)"))

	var rootpage int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT rootpage FROM sqlite_schema WHERE name='t'").Scan(&rootpage))
	require.Equal(t, int64(3), rootpage, "root must skip the pointer-map page 2")
	require.Equal(t, int64(3), pragmaInt(t, db, ctx, "PRAGMA page_count"), "page 2 is the pointer map")
}

// TestDriver_AutoVacuumRootMoveInTransaction verifies that root-page
// relocation inside an explicit transaction (COMMIT runs the vacuum) still
// rewrites sqlite_schema.rootpage.
func TestDriver_AutoVacuumRootMoveInTransaction(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "PRAGMA auto_vacuum=1"))
	require.NoError(t, exec0(db, ctx, "BEGIN"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(x INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(y INTEGER)"))
	for i := 0; i < 40; i++ {
		_, err := db.ExecContext(ctx, "INSERT INTO b VALUES (1)")
		require.NoError(t, err)
	}
	require.NoError(t, exec0(db, ctx, "DROP TABLE a"))
	require.NoError(t, exec0(db, ctx, "COMMIT"))

	// b's root was relocated (a's freed root slot sits below it); the
	// schema row must point at the new location.
	var rootpage int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT rootpage FROM sqlite_schema WHERE name='b'").Scan(&rootpage))
	require.Equal(t, int64(3), rootpage)
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM b").Scan(&n))
	require.Equal(t, int64(40), n)

	// A fresh connection reads the same state.
	require.NoError(t, db.Close())
	db2, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db2.Close()
	require.NoError(t, db2.QueryRowContext(ctx, "SELECT count(*) FROM b").Scan(&n))
	require.Equal(t, int64(40), n)
}

// TestDriver_AutoVacuumIncrementalRootMove verifies that PRAGMA
// incremental_vacuum relocating a root page rewrites sqlite_schema.
func TestDriver_AutoVacuumIncrementalRootMove(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "PRAGMA auto_vacuum=incremental"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(x INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(y INTEGER)"))
	for i := 0; i < 40; i++ {
		_, err := db.ExecContext(ctx, "INSERT INTO b VALUES (1)")
		require.NoError(t, err)
	}
	require.NoError(t, exec0(db, ctx, "DROP TABLE a"))
	require.Greater(t, pragmaInt(t, db, ctx, "PRAGMA freelist_count"), int64(0))

	require.NoError(t, exec0(db, ctx, "PRAGMA incremental_vacuum"))

	var rootpage int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT rootpage FROM sqlite_schema WHERE name='b'").Scan(&rootpage))
	require.Equal(t, int64(3), rootpage, "b's root must be relocated into a's freed slot")
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM b").Scan(&n))
	require.Equal(t, int64(40), n)
}
