package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// M9.5: ATTACH/DETACH DATABASE tests.

func TestDriver_Attach_StatementsParse(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	// ATTACH and DETACH statements should parse and execute without error.
	dir := t.TempDir()
	otherPath := filepath.Join(dir, "other.db")

	// Create the other database.
	{
		otherDB, _ := sql.Open("sqlite", otherPath+"?mode=rwc")
		require.NoError(t, exec0(otherDB, ctx, "CREATE TABLE t(x INTEGER)"))
		otherDB.Close()
	}

	// ATTACH returns success.
	_, err := db.ExecContext(ctx, "ATTACH '"+otherPath+"' AS other")
	require.NoError(t, err)

	// DETACH returns success.
	_, err = db.ExecContext(ctx, "DETACH DATABASE other")
	require.NoError(t, err)
}

func TestDriver_AttachDetach_Idempotent(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	dir := t.TempDir()
	otherPath := filepath.Join(dir, "other.db")
	{
		otherDB, _ := sql.Open("sqlite", otherPath+"?mode=rwc")
		require.NoError(t, exec0(otherDB, ctx, "CREATE TABLE t(x INTEGER)"))
		otherDB.Close()
	}

	// Multiple ATTACH/DETACH cycles should work.
	for i := 0; i < 3; i++ {
		_, err := db.ExecContext(ctx, "ATTACH '"+otherPath+"' AS other")
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, "DETACH DATABASE other")
		require.NoError(t, err)
	}
}

func TestDriver_Attach_MainUnaffected(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	// Main database should work fine after ATTACH/DETACH.
	require.NoError(t, exec0(db, ctx, "CREATE TABLE main_t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO main_t VALUES (1)"))

	dir := t.TempDir()
	otherPath := filepath.Join(dir, "other.db")
	{
		otherDB, _ := sql.Open("sqlite", otherPath+"?mode=rwc")
		require.NoError(t, exec0(otherDB, ctx, "CREATE TABLE t(x INTEGER)"))
		otherDB.Close()
	}

	_, err := db.ExecContext(ctx, "ATTACH '"+otherPath+"' AS other")
	require.NoError(t, err)

	// Main table still queryable.
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM main_t").Scan(&n))
	require.Equal(t, int64(1), n)

	_, err = db.ExecContext(ctx, "DETACH DATABASE other")
	require.NoError(t, err)
}

// M11.4-A: cross-database SELECT queries via ATTACH.

func TestDriver_Attach_CrossDBSimpleSelect(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	// Create a second database with a table.
	dir := t.TempDir()
	otherPath := filepath.Join(dir, "other.db")
	{
		otherDB, _ := sql.Open("sqlite", otherPath+"?mode=rwc")
		require.NoError(t, exec0(otherDB, ctx, "CREATE TABLE t(x INTEGER, y TEXT)"))
		require.NoError(t, exec0(otherDB, ctx, "INSERT INTO t VALUES (1, 'hello')"))
		require.NoError(t, exec0(otherDB, ctx, "INSERT INTO t VALUES (2, 'world')"))
		otherDB.Close()
	}

	_, err := db.ExecContext(ctx, "ATTACH '"+otherPath+"' AS other")
	require.NoError(t, err)
	defer db.ExecContext(ctx, "DETACH DATABASE other")

	// Query from attached database with schema-qualified table name.
	rows, err := db.QueryContext(ctx, "SELECT x, y FROM other.t ORDER BY x")
	require.NoError(t, err)
	defer rows.Close()

	var results []struct {
		x int64
		y string
	}
	for rows.Next() {
		var r struct {
			x int64
			y string
		}
		require.NoError(t, rows.Scan(&r.x, &r.y))
		results = append(results, r)
	}
	require.NoError(t, rows.Err())
	require.Len(t, results, 2)
	require.Equal(t, int64(1), results[0].x)
	require.Equal(t, "hello", results[0].y)
	require.Equal(t, int64(2), results[1].x)
	require.Equal(t, "world", results[1].y)
}

func TestDriver_Attach_CrossDBJoin(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	// Create main table.
	require.NoError(t, exec0(db, ctx, "CREATE TABLE main_t(id INTEGER PRIMARY KEY, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO main_t VALUES (1, 'Alice')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO main_t VALUES (2, 'Bob')"))

	// Create second database with related table.
	dir := t.TempDir()
	otherPath := filepath.Join(dir, "other.db")
	{
		otherDB, _ := sql.Open("sqlite", otherPath+"?mode=rwc")
		require.NoError(t, exec0(otherDB, ctx, "CREATE TABLE scores(user_id INTEGER, score INTEGER)"))
		require.NoError(t, exec0(otherDB, ctx, "INSERT INTO scores VALUES (1, 100)"))
		require.NoError(t, exec0(otherDB, ctx, "INSERT INTO scores VALUES (2, 200)"))
		otherDB.Close()
	}

	_, err := db.ExecContext(ctx, "ATTACH '"+otherPath+"' AS other")
	require.NoError(t, err)
	defer db.ExecContext(ctx, "DETACH DATABASE other")

	// Cross-database JOIN.
	rows, err := db.QueryContext(ctx, `
		SELECT m.name, s.score
		FROM main_t m
		JOIN other.scores s ON m.id = s.user_id
		ORDER BY m.id
	`)
	require.NoError(t, err)
	defer rows.Close()

	var results []struct {
		name  string
		score int64
	}
	for rows.Next() {
		var r struct {
			name  string
			score int64
		}
		require.NoError(t, rows.Scan(&r.name, &r.score))
		results = append(results, r)
	}
	require.NoError(t, rows.Err())
	require.Len(t, results, 2)
	require.Equal(t, "Alice", results[0].name)
	require.Equal(t, int64(100), results[0].score)
	require.Equal(t, "Bob", results[1].name)
	require.Equal(t, int64(200), results[1].score)
}

func TestDriver_Attach_CrossDBAggregate(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	dir := t.TempDir()
	otherPath := filepath.Join(dir, "other.db")
	{
		otherDB, _ := sql.Open("sqlite", otherPath+"?mode=rwc")
		require.NoError(t, exec0(otherDB, ctx, "CREATE TABLE items(price INTEGER)"))
		require.NoError(t, exec0(otherDB, ctx, "INSERT INTO items VALUES (10)"))
		require.NoError(t, exec0(otherDB, ctx, "INSERT INTO items VALUES (20)"))
		require.NoError(t, exec0(otherDB, ctx, "INSERT INTO items VALUES (30)"))
		otherDB.Close()
	}

	_, err := db.ExecContext(ctx, "ATTACH '"+otherPath+"' AS other")
	require.NoError(t, err)
	defer db.ExecContext(ctx, "DETACH DATABASE other")

	var sum, count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT SUM(price), COUNT(*) FROM other.items").Scan(&sum, &count))
	require.Equal(t, int64(60), sum)
	require.Equal(t, int64(3), count)
}

func TestDriver_Attach_CrossDBReattach(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	dir := t.TempDir()
	otherPath := filepath.Join(dir, "other.db")
	{
		otherDB, _ := sql.Open("sqlite", otherPath+"?mode=rwc")
		require.NoError(t, exec0(otherDB, ctx, "CREATE TABLE t(x INTEGER)"))
		require.NoError(t, exec0(otherDB, ctx, "INSERT INTO t VALUES (42)"))
		otherDB.Close()
	}

	// ATTACH, query, DETACH, then ATTACH again and query.
	for i := 0; i < 2; i++ {
		_, err := db.ExecContext(ctx, "ATTACH '"+otherPath+"' AS other")
		require.NoError(t, err)

		var x int64
		require.NoError(t, db.QueryRowContext(ctx, "SELECT x FROM other.t").Scan(&x))
		require.Equal(t, int64(42), x)

		_, err = db.ExecContext(ctx, "DETACH DATABASE other")
		require.NoError(t, err)
	}
}

func TestDriver_Attach_CrossDBInsertSelect(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE main_t(x INTEGER, y TEXT)"))

	dir := t.TempDir()
	otherPath := filepath.Join(dir, "other.db")
	{
		otherDB, _ := sql.Open("sqlite", otherPath+"?mode=rwc")
		require.NoError(t, exec0(otherDB, ctx, "CREATE TABLE t(x INTEGER, y TEXT)"))
		require.NoError(t, exec0(otherDB, ctx, "INSERT INTO t VALUES (1, 'one')"))
		require.NoError(t, exec0(otherDB, ctx, "INSERT INTO t VALUES (2, 'two')"))
		otherDB.Close()
	}

	_, err := db.ExecContext(ctx, "ATTACH '"+otherPath+"' AS other")
	require.NoError(t, err)
	defer db.ExecContext(ctx, "DETACH DATABASE other")

	// INSERT INTO main FROM attached SELECT.
	require.NoError(t, exec0(db, ctx, "INSERT INTO main_t SELECT x, y FROM other.t"))

	// Verify data was copied.
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM main_t").Scan(&count))
	require.Equal(t, int64(2), count)
}
