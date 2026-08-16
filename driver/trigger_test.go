package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestDriver_M4_17_Trigger_AfterInsert_CopyColumn(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, tag TEXT)"))
	require.NoError(t, exec0(db, ctx,
		"CREATE TRIGGER tr_copy AFTER INSERT ON t BEGIN INSERT INTO t VALUES (NEW.a + 100, 'triggered') END"))

	// Single-row INSERT — trigger fires once.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'orig')"))

	// Two rows: original (1, 'orig') + triggered (101, 'triggered').
	var cnt int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&cnt))
	require.Equal(t, int64(2), cnt)

	var tag string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT tag FROM t WHERE a > 100").Scan(&tag))
	require.Equal(t, "triggered", tag)
}

func TestDriver_M4_17_Trigger_CreateAndPersist(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER, tag TEXT DEFAULT 'orig')"))
	require.NoError(t, exec0(db, ctx,
		"CREATE TRIGGER tlog AFTER INSERT ON t BEGIN INSERT INTO t VALUES (NEW.v + 1000, 'trig') END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (42, NULL)"))

	// Two rows: original (42) and triggered (1042).
	var cnt int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&cnt))
	require.Equal(t, int64(2), cnt)
}

func TestDriver_DropTriggerAndViewRemoveSchemaEntries(t *testing.T) {
	dsn, path := rwDSN(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, tag TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT a FROM t"))
	require.NoError(t, exec0(db, ctx,
		"CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO t VALUES (NEW.a + 1, NEW.tag) END"))
	require.NoError(t, exec0(db, ctx, "DROP VIEW v"))
	require.NoError(t, exec0(db, ctx, "DROP TRIGGER tr"))
	_, err = db.QueryContext(ctx, "SELECT * FROM v")
	require.Error(t, err)
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'one')"))
	var rows int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&rows))
	require.Equal(t, int64(1), rows)
	require.NoError(t, exec0(db, ctx, "DROP VIEW IF EXISTS v"))
	require.NoError(t, exec0(db, ctx, "DROP TRIGGER IF EXISTS tr"))

	var count int64
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_schema WHERE name IN ('v', 'tr')").Scan(&count))
	require.Zero(t, count)
	require.NoError(t, db.Close())

	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_schema WHERE name IN ('v', 'tr')").Scan(&count))
	require.Zero(t, count)
}

func TestDriver_ViewAndTriggerNamesMustBeUnique(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, tag TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW object_name AS SELECT a FROM t"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW IF NOT EXISTS object_name AS SELECT a FROM t"))
	require.Error(t, exec0(db, ctx, "CREATE VIEW object_name AS SELECT a FROM t"))
	require.Error(t, exec0(db, ctx,
		"CREATE TRIGGER object_name AFTER INSERT ON t BEGIN INSERT INTO t VALUES (NEW.a + 1, NEW.tag) END"))
	require.Error(t, exec0(db, ctx,
		"CREATE TRIGGER IF NOT EXISTS object_name AFTER INSERT ON t BEGIN INSERT INTO t VALUES (NEW.a + 1, NEW.tag) END"))
	require.NoError(t, exec0(db, ctx,
		"CREATE TRIGGER trigger_name AFTER INSERT ON t BEGIN INSERT INTO t VALUES (NEW.a + 1, NEW.tag) END"))
	require.NoError(t, exec0(db, ctx,
		"CREATE TRIGGER IF NOT EXISTS trigger_name AFTER INSERT ON t BEGIN INSERT INTO t VALUES (NEW.a + 1, NEW.tag) END"))
	require.Error(t, exec0(db, ctx,
		"CREATE TRIGGER trigger_name AFTER INSERT ON t BEGIN INSERT INTO t VALUES (NEW.a + 1, NEW.tag) END"))
	require.Error(t, exec0(db, ctx, "CREATE VIEW IF NOT EXISTS trigger_name AS SELECT a FROM t"))
}

func TestDriver_CreateTriggerRequiresExistingTargetTable(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	err := exec0(db, context.Background(),
		"CREATE TRIGGER tr AFTER INSERT ON missing BEGIN INSERT INTO missing VALUES (NEW.a) END")
	require.Error(t, err)
	var count int64
	require.NoError(t, db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='tr'").Scan(&count))
	require.Zero(t, count)
}

func TestDriver_DropViewIfExistsRejectsDifferentObjectType(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.Error(t, exec0(db, ctx, "DROP VIEW IF EXISTS t"))
}
