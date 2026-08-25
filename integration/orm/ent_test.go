package orm_test

import (
	"context"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/stretchr/testify/require"
)

func openENT(t *testing.T) (*entsql.Driver, context.Context) {
	t.Helper()
	drv := entsql.OpenDB(dialect.SQLite, openSQLDB(t))
	t.Cleanup(func() { require.NoError(t, drv.Close()) })
	return drv, context.Background()
}

func entExec(t *testing.T, ctx context.Context, drv *entsql.Driver, query string, args ...any) {
	t.Helper()
	var result entsql.Result
	require.NoError(t, drv.Exec(ctx, query, args, &result))
}

func TestEntSQL_SelectBuilderAndPredicates(t *testing.T) {
	drv, ctx := openENT(t)
	entExec(t, ctx, drv, "CREATE TABLE ent_users(id INTEGER PRIMARY KEY, name TEXT NOT NULL, age INTEGER, city TEXT)")
	entExec(t, ctx, drv, "INSERT INTO ent_users(name, age, city) VALUES (?, ?, ?)", "alice", 30, "shanghai")
	entExec(t, ctx, drv, "INSERT INTO ent_users(name, age, city) VALUES (?, ?, ?)", "bob", 25, "shanghai")
	entExec(t, ctx, drv, "INSERT INTO ent_users(name, age, city) VALUES (?, ?, ?)", "carol", 35, "beijing")

	// AND-composed predicates with parameters.
	sel := entsql.Select("name").
		From(entsql.Table("ent_users")).
		Where(entsql.And(entsql.EQ("city", "shanghai"), entsql.GT("age", 26))).
		OrderBy("age")
	query, args := sel.Query()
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
	require.Equal(t, []string{"alice"}, names)

	// IN predicate.
	sel = entsql.Select("name").From(entsql.Table("ent_users")).
		Where(entsql.In("id", 1, 3)).OrderBy("id")
	query, args = sel.Query()
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	names = names[:0]
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"alice", "carol"}, names)

	// LIKE and IS NULL.
	sel = entsql.Select("name").From(entsql.Table("ent_users")).
		Where(entsql.Or(entsql.Like("name", "a%"), entsql.IsNull("city"))).OrderBy("id")
	query, args = sel.Query()
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	names = names[:0]
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"alice"}, names)

	// LIMIT / OFFSET.
	sel = entsql.Select("name").From(entsql.Table("ent_users")).
		OrderBy(entsql.Desc("age")).Limit(2).Offset(1)
	query, args = sel.Query()
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	names = names[:0]
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"alice", "bob"}, names)

	// DISTINCT.
	sel = entsql.Select("city").From(entsql.Table("ent_users")).Distinct().OrderBy("city")
	query, args = sel.Query()
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	names = names[:0]
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"beijing", "shanghai"}, names)

	// COUNT.
	sel = entsql.Select().From(entsql.Table("ent_users")).Count()
	query, args = sel.Query()
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	require.True(t, rows.Next())
	var total int64
	require.NoError(t, rows.Scan(&total))
	require.NoError(t, rows.Close())
	require.Equal(t, int64(3), total)
}

func TestEntSQL_GroupByHavingAndJoin(t *testing.T) {
	drv, ctx := openENT(t)
	entExec(t, ctx, drv, "CREATE TABLE ent_users(id INTEGER PRIMARY KEY, name TEXT NOT NULL, age INTEGER, city TEXT)")
	entExec(t, ctx, drv, "INSERT INTO ent_users(name, age, city) VALUES (?, ?, ?)", "alice", 30, "shanghai")
	entExec(t, ctx, drv, "INSERT INTO ent_users(name, age, city) VALUES (?, ?, ?)", "bob", 25, "shanghai")
	entExec(t, ctx, drv, "INSERT INTO ent_users(name, age, city) VALUES (?, ?, ?)", "carol", 35, "beijing")
	entExec(t, ctx, drv, "CREATE TABLE ent_profiles(id INTEGER PRIMARY KEY, user_id INTEGER, city TEXT)")
	entExec(t, ctx, drv, "INSERT INTO ent_profiles(user_id, city) VALUES (?, ?)", 1, "shanghai")

	// GROUP BY + HAVING with a parameterized raw predicate.
	sel := entsql.Select("city", "COUNT(*) AS cnt").
		From(entsql.Table("ent_users")).
		GroupBy("city").
		Having(entsql.ExprP("COUNT(*) >= ?", 2)).
		OrderBy("city")
	query, args := sel.Query()
	var rows entsql.Rows
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	var cities []string
	for rows.Next() {
		var city string
		var cnt int64
		require.NoError(t, rows.Scan(&city, &cnt))
		cities = append(cities, city)
		require.Equal(t, int64(2), cnt)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"shanghai"}, cities)

	// LEFT JOIN with column-to-column ON predicate and a WHERE on the alias.
	users := entsql.Table("ent_users").As("u")
	profiles := entsql.Table("ent_profiles").As("p")
	sel = entsql.Select(users.C("name"), profiles.C("city")).
		From(users).
		LeftJoin(profiles).
		OnP(entsql.ColumnsEQ(profiles.C("user_id"), users.C("id"))).
		Where(entsql.EQ(profiles.C("city"), "shanghai"))
	query, args = sel.Query()
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	names := make(map[string]string)
	for rows.Next() {
		var name, city string
		require.NoError(t, rows.Scan(&name, &city))
		names[name] = city
	}
	require.NoError(t, rows.Close())
	require.Equal(t, "shanghai", names["alice"])
	require.Len(t, names, 1)
}

func TestEntSQL_InsertUpdateDeleteBuilders(t *testing.T) {
	drv, ctx := openENT(t)
	entExec(t, ctx, drv, "CREATE TABLE ent_users(id INTEGER PRIMARY KEY, name TEXT NOT NULL, age INTEGER)")
	entExec(t, ctx, drv, "CREATE TABLE ent_posts(id INTEGER PRIMARY KEY, user_id INTEGER, title TEXT)")

	// INSERT ... RETURNING id (dialect-aware builder so RETURNING is emitted).
	builder := entsql.Dialect(dialect.SQLite)
	ins := builder.Insert("ent_users").Set("name", "bob").Set("age", 25).Returning("id")
	query, args := ins.Query()
	var rows entsql.Rows
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	require.True(t, rows.Next())
	var id int64
	require.NoError(t, rows.Scan(&id))
	require.NoError(t, rows.Close())
	require.NotZero(t, id)

	// Multi-row INSERT with column list.
	ins = builder.Insert("ent_posts").Columns("user_id", "title").
		Values(id, "p1").Values(id, "p2")
	query, args = ins.Query()
	var result entsql.Result
	require.NoError(t, drv.Exec(ctx, query, args, &result))
	affected, err := result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(2), affected)

	// UPDATE with Set / Add / SetNull and WHERE.
	upd := builder.Update("ent_users").Set("age", 31).Where(entsql.EQ("name", "bob"))
	query, args = upd.Query()
	require.NoError(t, drv.Exec(ctx, query, args, &result))
	affected, err = result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), affected)
	upd = builder.Update("ent_users").Add("age", 1).Where(entsql.EQ("name", "bob"))
	query, args = upd.Query()
	require.NoError(t, drv.Exec(ctx, query, args, &result))
	upd = builder.Update("ent_users").SetNull("age").Where(entsql.EQ("name", "bob"))
	query, args = upd.Query()
	require.NoError(t, drv.Exec(ctx, query, args, &result))

	sel := entsql.Select("age").From(entsql.Table("ent_users")).Where(entsql.EQ("name", "bob"))
	query, args = sel.Query()
	require.NoError(t, drv.Query(ctx, query, args, &rows))
	require.True(t, rows.Next())
	var age any
	require.NoError(t, rows.Scan(&age))
	require.NoError(t, rows.Close())
	require.Nil(t, age)

	// DELETE with WHERE returns the affected count.
	del := builder.Delete("ent_posts").Where(entsql.EQ("user_id", id))
	query, args = del.Query()
	require.NoError(t, drv.Exec(ctx, query, args, &result))
	affected, err = result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(2), affected)
}

func TestEntSQL_TxCommitRollback(t *testing.T) {
	drv, ctx := openENT(t)
	entExec(t, ctx, drv, "CREATE TABLE ent_users(id INTEGER PRIMARY KEY, name TEXT NOT NULL)")
	entExec(t, ctx, drv, "INSERT INTO ent_users(name) VALUES (?)", "keep")

	tx, err := drv.Tx(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Exec(ctx, "INSERT INTO ent_users(name) VALUES (?)", []any{"commit-me"}, nil))
	require.NoError(t, tx.Commit())

	tx, err = drv.Tx(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Exec(ctx, "INSERT INTO ent_users(name) VALUES (?)", []any{"rollback-me"}, nil))
	require.NoError(t, tx.Rollback())

	sel := entsql.Select("name").From(entsql.Table("ent_users")).OrderBy("name")
	query, args := sel.Query()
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
	require.Equal(t, []string{"commit-me", "keep"}, names)
}

func TestEntSQL_ErrorHandling(t *testing.T) {
	drv, ctx := openENT(t)
	entExec(t, ctx, drv, "CREATE TABLE ent_users(id INTEGER PRIMARY KEY, name TEXT NOT NULL)")
	entExec(t, ctx, drv, "INSERT INTO ent_users(name) VALUES (?)", "alice")

	// Executing against a missing table surfaces the driver error.
	var result entsql.Result
	require.Error(t, drv.Exec(ctx, "INSERT INTO missing_table(name) VALUES (?)", []any{"x"}, &result))

	// Querying a missing table surfaces the driver error.
	var rows entsql.Rows
	require.Error(t, drv.Query(ctx, "SELECT * FROM missing_table", []any{}, &rows))

	// Scanning a NOT NULL violation into a driver error on Exec.
	require.Error(t, drv.Exec(ctx, "INSERT INTO ent_users(name) VALUES (?)", []any{}, &result))
}
