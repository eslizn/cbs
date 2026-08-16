package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// TestDriver_M4_8_InnerIndexJoin_SameResultsAsScan verifies the join
// results match whether or not the inner side has an index.
func TestDriver_M4_8_InnerIndexJoin_SameResultsAsScan(t *testing.T) {
	// Two runs: without and with an index on orders.uid.
	run := func(t *testing.T, withIndex bool) [][]string {
		dsn, _ := rwDSN(t)
		db, err := sql.Open("sqlite", dsn)
		require.NoError(t, err)
		defer db.Close()
		ctx := context.Background()
		require.NoError(t, exec0(db, ctx, "CREATE TABLE users(id INTEGER, name TEXT)"))
		require.NoError(t, exec0(db, ctx, "CREATE TABLE orders(uid INTEGER, amount INTEGER)"))
		require.NoError(t, exec0(db, ctx, "INSERT INTO users VALUES (1,'a'),(2,'b'),(3,'c'),(4,'d')"))
		require.NoError(t, exec0(db, ctx, "INSERT INTO orders VALUES (1,10),(1,20),(2,30),(4,40),(4,50)"))
		if withIndex {
			require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_uid ON orders(uid)"))
		}
		rows, err := db.QueryContext(ctx,
			"SELECT u.name, o.amount FROM users u JOIN orders o ON u.id = o.uid ORDER BY u.name, o.amount")
		require.NoError(t, err)
		defer rows.Close()
		return rowsToStrings(t, rows)
	}
	scanResult := run(t, false)
	indexResult := run(t, true)
	require.Equal(t, scanResult, indexResult)
	// Sanity: expected 5 matches.
	require.Len(t, indexResult, 5)
}

// TestDriver_M4_8_InnerIndexJoin_LeftJoin — LEFT JOIN semantics preserved
// when inner walk is via IndexLookup: unmatched left rows still emit with
// nullRight padding.
func TestDriver_M4_8_InnerIndexJoin_LeftJoin(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE users(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE orders(uid INTEGER, amount INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO users VALUES (1,'alice'),(2,'bob'),(3,'carol')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO orders VALUES (1,10),(2,30)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_uid ON orders(uid)"))

	rows, err := db.QueryContext(ctx,
		"SELECT u.name, o.amount FROM users u LEFT JOIN orders o ON u.id = o.uid ORDER BY u.name")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{
		{"alice", "10"},
		{"bob", "30"},
		{"carol", "<NULL>"}, // no matching order
	}, got)
}

// TestDriver_M4_8_InnerIndexJoin_ReversedOn — ON `o.uid = u.id` (inner col
// on the LEFT of `=`) must still trigger the optimization.
func TestDriver_M4_8_InnerIndexJoin_ReversedOn(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE users(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE orders(uid INTEGER, amount INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO users VALUES (1,'a'),(2,'b')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO orders VALUES (1,10),(2,20)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_uid ON orders(uid)"))

	rows, err := db.QueryContext(ctx,
		"SELECT u.name, o.amount FROM users u JOIN orders o ON o.uid = u.id ORDER BY u.name")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a", "10"}, {"b", "20"}}, got)
}

// TestDriver_M4_8_InnerIndexJoin_NullOuterKey — NULL on the outer side of
// the join key must yield no matches (SQL `NULL = anything` = UNKNOWN).
func TestDriver_M4_8_InnerIndexJoin_NullOuterKey(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE users(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE orders(uid INTEGER, amount INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO users(name) VALUES ('a')")) // id defaults to NULL
	require.NoError(t, exec0(db, ctx, "INSERT INTO users VALUES (2,'b')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO orders VALUES (2,20)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_uid ON orders(uid)"))

	// INNER JOIN on NULL id should skip the NULL row.
	rows, err := db.QueryContext(ctx,
		"SELECT u.name, o.amount FROM users u JOIN orders o ON u.id = o.uid ORDER BY u.name")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"b", "20"}}, got)

	// LEFT JOIN with NULL outer key must still emit the outer row + nulls.
	rows, err = db.QueryContext(ctx,
		"SELECT u.name, o.amount FROM users u LEFT JOIN orders o ON u.id = o.uid ORDER BY u.name")
	require.NoError(t, err)
	defer rows.Close()
	got = rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a", "<NULL>"}, {"b", "20"}}, got)
}

// TestDriver_M4_8_InnerIndexJoin_MultiColumnPrefix — a two-column index
// should be picked when both columns have equalities in ON.
func TestDriver_M4_8_InnerIndexJoin_MultiColumnPrefix(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE outer_t(a INTEGER, b INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE inner_t(x INTEGER, y INTEGER, tag TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO outer_t VALUES (1,10),(2,20),(3,30)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO inner_t VALUES (1,10,'m1'),(1,20,'x'),(2,20,'m2')"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_xy ON inner_t(x,y)"))

	rows, err := db.QueryContext(ctx,
		"SELECT o.a, i.tag FROM outer_t o JOIN inner_t i ON o.a = i.x AND o.b = i.y ORDER BY i.tag")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"1", "m1"}, {"2", "m2"}}, got)
}

// TestDriver_M4_8_InnerIndexJoin_NoMatchingIndex — when ON doesn't align
// with any inner index, plan falls back to TableScan and correctness is
// preserved.
func TestDriver_M4_8_InnerIndexJoin_NoMatchingIndex(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE users(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE orders(uid INTEGER, amount INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO users VALUES (1,'a'),(2,'b')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO orders VALUES (1,10),(2,20)"))
	// Index on wrong column: won't help.
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_amount ON orders(amount)"))

	rows, err := db.QueryContext(ctx,
		"SELECT u.name, o.amount FROM users u JOIN orders o ON u.id = o.uid ORDER BY u.name")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a", "10"}, {"b", "20"}}, got)
}

// TestDriver_M4_8_InnerIndexJoin_DuplicateInnerRows — multiple inner rows
// per outer row must all be emitted (not deduplicated).
func TestDriver_M4_8_InnerIndexJoin_DuplicateInnerRows(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE users(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE orders(uid INTEGER, amount INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO users VALUES (1,'alice')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO orders VALUES (1,10),(1,20),(1,30)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_uid ON orders(uid)"))

	rows, err := db.QueryContext(ctx,
		"SELECT o.amount FROM users u JOIN orders o ON u.id = o.uid ORDER BY o.amount")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"10"}, {"20"}, {"30"}}, got)
}

// TestDriver_M4_8_InnerIndexJoin_ThreeTableChain — index used at the last
// join step. Verifies index lookup composes cleanly with an outer nested
// loop already in progress.
func TestDriver_M4_8_InnerIndexJoin_ThreeTableChain(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER, aname TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(aid INTEGER, bid INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(bid INTEGER, cname TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO a VALUES (1,'a1'),(2,'a2')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO b VALUES (1,10),(2,20)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES (10,'c10'),(20,'c20')"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_c_bid ON c(bid)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_b_aid ON b(aid)"))

	rows, err := db.QueryContext(ctx,
		"SELECT a.aname, c.cname FROM a JOIN b ON a.id = b.aid JOIN c ON b.bid = c.bid ORDER BY a.aname")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"a1", "c10"}, {"a2", "c20"}}, got)
}
