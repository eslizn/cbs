package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// TestDriver_VacuumRebuild preserves data, triggers, views and the schema
// catalog. Regression: the rebuild used to copy sqlite_schema rows as if
// it were an ordinary table (duplicating catalog entries) and dropped
// triggers.
func TestDriver_VacuumRebuild(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE audit(id INTEGER PRIMARY KEY, a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER trg AFTER INSERT ON t BEGIN INSERT INTO audit(a) VALUES (NEW.a); END"))
	// The trigger fires from creation on; audit rows are rebuilt by
	// VACUUM together with every other table.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'one'), (2, 'two')"))
	batteryVal(t, db, "SELECT count(*) FROM audit", int64(2))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT a, b FROM t"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM t WHERE a = 1"))
	require.NoError(t, exec0(db, ctx, "VACUUM"))

	// Data survives the rebuild.
	batteryVal(t, db, "SELECT count(*) FROM t", int64(1))
	batteryVal(t, db, "SELECT b FROM t", "two")
	// The schema catalog holds exactly one entry per object.
	batteryVal(t, db, "SELECT count(*) FROM sqlite_schema WHERE type IN ('table', 'view', 'trigger')", int64(4))
	// The trigger survived and still fires after VACUUM.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (3, 'three')"))
	batteryVal(t, db, "SELECT count(*) FROM audit", int64(3))
	// The view survived and reflects the new data.
	batteryVal(t, db, "SELECT count(*) FROM v", int64(2))
}

// TestDriver_VacuumKeepsTempTables verifies connection-scoped TEMP tables
// survive VACUUM on a single pooled connection (SQLite leaves the TEMP
// store untouched).
func TestDriver_VacuumKeepsTempTables(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TEMP TABLE tmp1(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO tmp1 VALUES (1), (2)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10), (20)"))
	require.NoError(t, exec0(db, ctx, "VACUUM"))
	batteryVal(t, db, "SELECT count(*) FROM tmp1", int64(2))
	batteryVal(t, db, "SELECT count(*) FROM t", int64(2))
}

// TestDriver_VacuumKeepsTempViews verifies connection-scoped TEMP views
// survive VACUUM on a single pooled connection, including views that
// reference TEMP tables (SQLite leaves the TEMP store untouched).
// Regression: rebuilding a TEMP table first forked the reopened
// connection's catalog, dropping subsequently recreated TEMP views.
func TestDriver_VacuumKeepsTempViews(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10), (20)"))
	require.NoError(t, exec0(db, ctx, "CREATE TEMP TABLE tt(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO tt VALUES (1), (2)"))
	require.NoError(t, exec0(db, ctx, "CREATE TEMP VIEW tv AS SELECT a FROM tt"))
	require.NoError(t, exec0(db, ctx, "CREATE TEMP VIEW tv2 AS SELECT a FROM t"))
	require.NoError(t, exec0(db, ctx, "VACUUM"))
	batteryVal(t, db, "SELECT count(*) FROM tt", int64(2))
	batteryVal(t, db, "SELECT count(*) FROM tv", int64(2))
	batteryVal(t, db, "SELECT count(*) FROM tv2", int64(2))
}
