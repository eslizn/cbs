package orm_test

import (
	"context"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/stretchr/testify/require"
)

func entSeedUsers(t *testing.T, ctx context.Context, drv *entsql.Driver) {
	t.Helper()
	entExec(t, ctx, drv, "CREATE TABLE ent_users(id INTEGER PRIMARY KEY, name TEXT NOT NULL, age INTEGER, city TEXT)")
	entExec(t, ctx, drv, "INSERT INTO ent_users(name, age, city) VALUES (?, ?, ?)", "alice", 30, "shanghai")
	entExec(t, ctx, drv, "INSERT INTO ent_users(name, age, city) VALUES (?, ?, ?)", "bob", 25, "shanghai")
	entExec(t, ctx, drv, "INSERT INTO ent_users(name, age, city) VALUES (?, ?, ?)", "carol", 35, "beijing")
	entExec(t, ctx, drv, "CREATE TABLE ent_profiles(id INTEGER PRIMARY KEY, user_id INTEGER UNIQUE, city TEXT)")
	entExec(t, ctx, drv, "INSERT INTO ent_profiles(user_id, city) VALUES (?, ?)", 1, "shanghai")
}

func entNames(t *testing.T, ctx context.Context, drv *entsql.Driver, q entsql.Querier) []string {
	t.Helper()
	query, args := q.Query()
	var rows entsql.Rows
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	return names
}

func TestEntSQL_UnionAndSetOps(t *testing.T) {
	drv, ctx := openENT(t)
	entSeedUsers(t, ctx, drv)
	table := entsql.Table("ent_users")

	// UNION deduplicates; UNION ALL keeps both sides. Each set-op call
	// mutates its receiver, so every compound starts from a fresh selector.
	under30 := func() *entsql.Selector { return entsql.Select("name").From(table).Where(entsql.LT("age", 30)) }
	over30 := func() *entsql.Selector { return entsql.Select("name").From(table).Where(entsql.GTE("age", 30)) }
	require.Equal(t, []string{"alice", "bob", "carol"},
		entNames(t, ctx, drv, under30().Union(over30()).OrderBy("name")))
	require.Equal(t, []string{"alice", "bob", "carol"},
		entNames(t, ctx, drv, under30().UnionAll(over30()).OrderBy("name")))

	// INTERSECT and EXCEPT over filtered projections.
	names := entsql.Select("name").From(table)
	shanghai := entsql.Select("name").From(table).Where(entsql.EQ("city", "shanghai"))
	beijing := entsql.Select("name").From(table).Where(entsql.EQ("city", "beijing"))
	require.Equal(t, []string{"alice", "bob"},
		entNames(t, ctx, drv, names.Intersect(shanghai).OrderBy("name")))
	require.Equal(t, []string{"alice", "bob"},
		entNames(t, ctx, drv, shanghai.Except(beijing).OrderBy("name")))

	// A compound select with LIMIT on the whole result.
	require.Equal(t, []string{"alice", "bob"},
		entNames(t, ctx, drv, under30().UnionAll(over30()).OrderBy("name").Limit(2)))
}

func TestEntSQL_CTEAndSubqueries(t *testing.T) {
	drv, ctx := openENT(t)
	entSeedUsers(t, ctx, drv)

	// WITH adults AS (SELECT ...) SELECT name FROM adults ORDER BY name.
	// The WITH clause is only rendered when the CTE is part of a Queries
	// batch; ent then emits it as a prefix of the following statement.
	adults := entsql.Select("id", "name").From(entsql.Table("ent_users")).Where(entsql.GTE("age", 30))
	batch := entsql.Queries{
		entsql.With("adults").As(adults),
		entsql.Select("name").From(entsql.Table("adults")).OrderBy("name"),
	}
	require.Equal(t, []string{"alice", "carol"}, entNames(t, ctx, drv, batch))

	// Subquery in FROM with an alias, filtered by the outer query.
	sub := entsql.Select("name", "age").From(entsql.Table("ent_users")).Where(entsql.GT("age", 26)).As("sub")
	outer := entsql.Select("name").From(sub).Where(entsql.EQ("age", 30))
	require.Equal(t, []string{"alice"}, entNames(t, ctx, drv, outer))

	// EXISTS / NOT EXISTS correlated subqueries.
	hasProfile := entsql.Select("id").From(entsql.Table("ent_profiles")).Where(entsql.ExprP("ent_profiles.user_id = ent_users.id"))
	require.Equal(t, []string{"alice"},
		entNames(t, ctx, drv, entsql.Select("name").From(entsql.Table("ent_users")).Where(entsql.Exists(hasProfile))))
	require.Equal(t, []string{"bob", "carol"},
		entNames(t, ctx, drv, entsql.Select("name").From(entsql.Table("ent_users")).Where(entsql.NotExists(hasProfile)).OrderBy("name")))

	// Schema-qualified table reference.
	require.Equal(t, []string{"alice", "bob", "carol"},
		entNames(t, ctx, drv, entsql.Select("name").From(entsql.Table("ent_users").Schema("main")).OrderBy("name")))
}

func TestEntSQL_ExprColumnsAndScanHelpers(t *testing.T) {
	drv, ctx := openENT(t)
	entSeedUsers(t, ctx, drv)

	// Expression columns: scalar functions and arithmetic with aliases.
	sel := entsql.Select("name").From(entsql.Table("ent_users")).
		AppendSelectExprAs(entsql.Expr("UPPER(name)"), "up").
		AppendSelectExprAs(entsql.Expr("age * 2"), "double_age").
		Where(entsql.EQ("name", "bob"))
	query, args := sel.Query()
	var rows entsql.Rows
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	require.True(t, rows.Next())
	var name, upper string
	var doubleAge int64
	require.NoError(t, rows.Scan(&name, &upper, &doubleAge))
	require.NoError(t, rows.Close())
	require.Equal(t, "bob", name)
	require.Equal(t, "BOB", upper)
	require.Equal(t, int64(50), doubleAge)

	// ScanOne / ScanInt64 helpers over a single-column result.
	count := entsql.Select().From(entsql.Table("ent_users")).Count()
	query, args = count.Query()
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	n, err := entsql.ScanInt64(&rows)
	require.NoError(t, err)
	require.NoError(t, rows.Close())
	require.Equal(t, int64(3), n)

	// Aggregate expression with GROUP BY through the builder.
	sel = entsql.Select("city").From(entsql.Table("ent_users")).
		AppendSelectExprAs(entsql.Expr("COUNT(*)"), "cnt").
		GroupBy("city").OrderBy("city")
	query, args = sel.Query()
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	var cities []string
	var counts []int64
	for rows.Next() {
		var city string
		var cnt int64
		require.NoError(t, rows.Scan(&city, &cnt))
		cities = append(cities, city)
		counts = append(counts, cnt)
	}
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"beijing", "shanghai"}, cities)
	require.Equal(t, []int64{1, 2}, counts)
}

// Keep the dialect import referenced so the builder is SQLite-flavoured.
var _ = dialect.SQLite
