package orm_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/stretchr/testify/require"
	gsqlite "gorm.io/driver/sqlite"
	"gorm.io/gorm"

	_ "github.com/eslizn/cbs"
)

func cbsDSN(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	return "s3:///" + strings.TrimLeft(filepath.ToSlash(dir), "/") + "?mode=rwc&db=app.db"
}

func openSQLDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", cbsDSN(t))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func TestGORMUsesCBSDSN(t *testing.T) {
	sqlDB := openSQLDB(t)
	gdb, err := gorm.Open(gsqlite.New(gsqlite.Config{Conn: sqlDB}), &gorm.Config{})
	require.NoError(t, err)

	type User struct {
		ID   int64 `gorm:"primaryKey"`
		Name string
		Age  int
	}
	require.NoError(t, gdb.AutoMigrate(&User{}))

	user := User{Name: "alice", Age: 30}
	require.NoError(t, gdb.Create(&user).Error)
	require.NotZero(t, user.ID)

	var got User
	require.NoError(t, gdb.First(&got, user.ID).Error)
	require.Equal(t, user.Name, got.Name)
	require.Equal(t, user.Age, got.Age)

	require.NoError(t, gdb.Transaction(func(tx *gorm.DB) error {
		return tx.Model(&User{}).Where("id = ?", user.ID).Update("age", 31).Error
	}))
	require.NoError(t, gdb.First(&got, user.ID).Error)
	require.Equal(t, 31, got.Age)
}

func TestEntSQLDriverUsesCBSDSN(t *testing.T) {
	db := openSQLDB(t)
	drv := entsql.OpenDB(dialect.SQLite, db)
	t.Cleanup(func() { require.NoError(t, drv.Close()) })
	ctx := context.Background()

	var result entsql.Result
	require.NoError(t, drv.Exec(ctx,
		"CREATE TABLE ent_users(id INTEGER PRIMARY KEY, name TEXT NOT NULL)",
		[]any{}, &result))
	require.NoError(t, drv.Exec(ctx,
		"INSERT INTO ent_users(name) VALUES (?)", []any{"bob"}, &result))

	var rows entsql.Rows
	require.NoError(t, drv.Query(ctx,
		"SELECT id, name FROM ent_users ORDER BY id", []any{}, &rows))
	require.True(t, rows.Next())
	var id int64
	var name string
	require.NoError(t, rows.Scan(&id, &name))
	require.NotZero(t, id)
	require.Equal(t, "bob", name)
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())

	tx, err := drv.Tx(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Exec(ctx,
		"UPDATE ent_users SET name = ? WHERE id = ?", []any{"robert", id}, nil))
	require.NoError(t, tx.Commit())

	require.NoError(t, drv.Query(ctx,
		"SELECT name FROM ent_users WHERE id = ?", []any{id}, &rows))
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&name))
	require.Equal(t, "robert", name)
	require.NoError(t, rows.Close())
}

func TestReturningInsideDatabaseSQLTransaction(t *testing.T) {
	db := openSQLDB(t)
	ctx := context.Background()
	_, err := db.ExecContext(ctx, "CREATE TABLE returning_rows(id INTEGER PRIMARY KEY AUTOINCREMENT, value TEXT NOT NULL)")
	require.NoError(t, err)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	var id int64
	require.NoError(t, tx.QueryRowContext(ctx,
		"INSERT INTO returning_rows(value) VALUES (?) RETURNING id", "before").Scan(&id))
	var value string
	require.NoError(t, tx.QueryRowContext(ctx,
		"UPDATE returning_rows SET value = ? WHERE id = ? RETURNING value", "after", id).Scan(&value))
	require.Equal(t, "after", value)
	require.NoError(t, tx.QueryRowContext(ctx,
		"DELETE FROM returning_rows WHERE id = ? RETURNING value", id).Scan(&value))
	require.Equal(t, "after", value)
	require.NoError(t, tx.Commit())
}
