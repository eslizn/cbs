package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// Freelist management: PRAGMA freelist_count reflects the page-1 freelist
// header, dropped tables return their pages to the freelist, and later
// inserts reuse those pages instead of growing the file.

func TestDriver_FreelistCountAndPageReuse(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.Equal(t, int64(0), pragmaInt(t, db, ctx, "PRAGMA freelist_count"))

	// Fill several pages so the drop has something to free.
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	for i := 0; i < 60; i++ {
		_, err := db.ExecContext(ctx, "INSERT INTO t VALUES (?, 'payload-payload-payload-payload')", i)
		require.NoError(t, err)
	}
	require.Equal(t, int64(0), pragmaInt(t, db, ctx, "PRAGMA freelist_count"))
	before := pragmaInt(t, db, ctx, "PRAGMA page_count")

	// Dropping the table returns its pages to the freelist; the file does
	// not shrink.
	require.NoError(t, exec0(db, ctx, "DROP TABLE t"))
	free := pragmaInt(t, db, ctx, "PRAGMA freelist_count")
	require.Greater(t, free, int64(0), "dropped pages must land on the freelist")
	require.Equal(t, before, pragmaInt(t, db, ctx, "PRAGMA page_count"), "DROP must not shrink the file")

	// Re-creating the same table and inserting the same rows reuses the
	// freelist pages: the file must not grow and the freelist must shrink.
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	for i := 0; i < 60; i++ {
		_, err := db.ExecContext(ctx, "INSERT INTO t VALUES (?, 'payload-payload-payload-payload')", i)
		require.NoError(t, err)
	}
	require.Equal(t, before, pragmaInt(t, db, ctx, "PRAGMA page_count"), "re-insert must reuse freed pages")
	require.Less(t, pragmaInt(t, db, ctx, "PRAGMA freelist_count"), free, "re-insert must consume freelist pages")

	// The reused pages still hold correct data.
	require.Equal(t, int64(60), countRows(t, db, "SELECT a FROM t"))
}

func TestDriver_SecureDeletePragma(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	// Default is off.
	require.Equal(t, int64(0), pragmaInt(t, db, ctx, "PRAGMA secure_delete"))

	require.NoError(t, exec0(db, ctx, "PRAGMA secure_delete=1"))
	require.Equal(t, int64(1), pragmaInt(t, db, ctx, "PRAGMA secure_delete"))

	require.NoError(t, exec0(db, ctx, "PRAGMA secure_delete=0"))
	require.Equal(t, int64(0), pragmaInt(t, db, ctx, "PRAGMA secure_delete"))

	// FAST reports 2; unknown words silently select off, exactly like
	// SQLite's sqlite3GetBoolean.
	require.NoError(t, exec0(db, ctx, "PRAGMA secure_delete=fast"))
	require.Equal(t, int64(2), pragmaInt(t, db, ctx, "PRAGMA secure_delete"))
	require.NoError(t, exec0(db, ctx, "PRAGMA secure_delete=banana"))
	require.Equal(t, int64(0), pragmaInt(t, db, ctx, "PRAGMA secure_delete"))
	require.NoError(t, exec0(db, ctx, "PRAGMA secure_delete=yes"))
	require.Equal(t, int64(1), pragmaInt(t, db, ctx, "PRAGMA secure_delete"))

	// With secure delete on, a drop still frees pages (the freelist
	// machinery is orthogonal to the zeroing).
	require.NoError(t, exec0(db, ctx, "PRAGMA secure_delete=1"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	for i := 0; i < 60; i++ {
		_, err := db.ExecContext(ctx, "INSERT INTO t VALUES (?)", i)
		require.NoError(t, err)
	}
	require.NoError(t, exec0(db, ctx, "DROP TABLE t"))
	require.Greater(t, pragmaInt(t, db, ctx, "PRAGMA freelist_count"), int64(0))
}

func pragmaInt(t *testing.T, db *sql.DB, ctx context.Context, q string) int64 {
	t.Helper()
	var v int64
	require.NoError(t, db.QueryRowContext(ctx, q).Scan(&v))
	return v
}
