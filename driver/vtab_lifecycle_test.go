package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// TestDriver_VirtualTable_LifecycleAndReopen covers the virtual-table
// contract: DDL persists the CREATE VIRTUAL TABLE schema row, DML routes
// through the module (rowid semantics included), ALTER RENAME TO updates
// the schema row while keeping the live module instance (and its data)
// within the same connection, and reopening restores the table from the
// schema row. Persistent modules (FTS5) restore their index and content
// from the shadow tables after reopen, so the surviving row is visible
// again and the table stays writable.
func TestDriver_VirtualTable_LifecycleAndReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "vt.db")
	{
		db, _ := sql.Open("sqlite", path+"?mode=rwc")
		require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE docs USING fts5(title, body)"))
		require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('hello', 'world')"))
		require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('second', 'doc')"))
		var n int64
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM docs").Scan(&n))
		require.Equal(t, int64(2), n)
		var rowid int64
		require.NoError(t, db.QueryRowContext(ctx, "SELECT rowid FROM docs ORDER BY rowid LIMIT 1").Scan(&rowid))
		require.Equal(t, int64(1), rowid)
		// UPDATE and DELETE through the module.
		_, err := db.ExecContext(ctx, "DELETE FROM docs WHERE rowid = 1")
		require.NoError(t, err)
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM docs").Scan(&n))
		require.Equal(t, int64(1), n)
		// Rename: the live module instance (with its row) survives the
		// catalog reload triggered by the DDL commit.
		require.NoError(t, exec0(db, ctx, "ALTER TABLE docs RENAME TO papers"))
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM papers").Scan(&n))
		require.Equal(t, int64(1), n)
		db.Close()
	}
	// Reopen: the virtual table persists in sqlite_schema.
	{
		db, _ := sql.Open("sqlite", path+"?mode=rw")
		defer db.Close()
		var n int64
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name = 'papers'").Scan(&n))
		require.Equal(t, int64(1), n)
		// The FTS5 index and content persist through the shadow tables,
		// so the surviving row is present after reopen.
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM papers").Scan(&n))
		require.Equal(t, int64(1), n)
		require.NoError(t, exec0(db, ctx, "INSERT INTO papers VALUES ('after', 'reopen')"))
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM papers").Scan(&n))
		require.Equal(t, int64(2), n)
		require.NoError(t, exec0(db, ctx, "DROP TABLE papers"))
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name = 'papers'").Scan(&n))
		require.Equal(t, int64(0), n)
	}
}
