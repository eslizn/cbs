package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestTableUniqueAndCompositePrimaryKeySurviveReopen(t *testing.T) {
	ctx := context.Background()
	dsn, path := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, ctx, `CREATE TABLE t(
		a TEXT UNIQUE,
		b INTEGER,
		c INTEGER,
		PRIMARY KEY(b, c),
		UNIQUE(c, a)
	)`))

	// Constraint autoindexes are persisted as schema entries with NULL SQL.
	rows, err := db.QueryContext(ctx, "SELECT name,sql FROM sqlite_schema WHERE type='index' ORDER BY name")
	require.NoError(t, err)
	var names []string
	for rows.Next() {
		var name string
		var definition sql.NullString
		require.NoError(t, rows.Scan(&name, &definition))
		require.False(t, definition.Valid)
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"sqlite_autoindex_t_1", "sqlite_autoindex_t_2", "sqlite_autoindex_t_3"}, names)

	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES('one', 1, 1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES('two', 1, 2)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES('three', 1, 1)")) // composite PK
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES('one', 2, 3)"))   // column UNIQUE
	// As with SQLite rowid tables, NULL in a composite primary key does not
	// collide with another NULL key (WITHOUT ROWID is intentionally separate).
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES('null-one', NULL, 4)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES('null-two', NULL, 4)"))
	require.NoError(t, db.Close())

	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	// Reload reconstructs autoindexes from CREATE TABLE because their schema
	// SQL is NULL; mutation enforcement must therefore remain intact.
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES('four', 1, 1)"))
	require.Error(t, exec0(db, ctx, "UPDATE t SET a='one' WHERE a='two'"))
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&count))
	require.Equal(t, int64(4), count)
}
