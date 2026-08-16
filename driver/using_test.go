package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestDriver_M4_10_JoinUsing_Basic(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE users(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE prefs(id INTEGER, theme TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO users VALUES (1,'a'),(2,'b')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO prefs VALUES (1,'dark'),(2,'light')"))

	rows, err := db.QueryContext(ctx,
		"SELECT users.name, prefs.theme FROM users JOIN prefs USING (id) ORDER BY users.name")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a", "dark"}, {"b", "light"}}, got)
}

func TestDriver_M4_10_JoinUsing_LeftOuter(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE u(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER, theme TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO u VALUES (1,'a'),(2,'b'),(3,'c')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES (1,'dark')"))

	rows, err := db.QueryContext(ctx,
		"SELECT u.name, p.theme FROM u LEFT JOIN p USING (id) ORDER BY u.name")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a", "dark"}, {"b", "<NULL>"}, {"c", "<NULL>"}}, got)
}

func TestDriver_M4_10_JoinUsing_MultiCol(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(x INTEGER, y INTEGER, av TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(x INTEGER, y INTEGER, bv TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1,10,'a1'),(1,20,'a2'),(2,20,'a3')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (1,10,'b1'),(1,20,'b2')"))

	rows, err := db.QueryContext(ctx,
		"SELECT a.av, b.bv FROM a JOIN b USING (x, y) ORDER BY a.av")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a1", "b1"}, {"a2", "b2"}}, got)
}

func TestDriver_M4_10_JoinUsing_Alias(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE users(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE prefs(id INTEGER, theme TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO users VALUES (1,'a')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO prefs VALUES (1,'dark')"))

	rows, err := db.QueryContext(ctx,
		"SELECT u.name, p.theme FROM users u JOIN prefs p USING (id)")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a", "dark"}}, got)
}

func TestDriver_M4_10_JoinUsing_UnknownColumn(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(other INTEGER)"))
	// USING (id) — id doesn't exist on b.
	_, err = db.QueryContext(ctx, "SELECT * FROM a JOIN b USING (id)")
	require.Error(t, err)
}
