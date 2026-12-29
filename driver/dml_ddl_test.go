package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func rwDSN(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	return path + "?mode=rwc", path
}

func TestDriver_M2_CreateInsertSelect(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()

	ctx := context.Background()
	_, err = db.ExecContext(ctx, "CREATE TABLE t(a INTEGER, b TEXT)")
	require.NoError(t, err)

	res, err := db.ExecContext(ctx, "INSERT INTO t(a, b) VALUES (1, 'alpha'), (2, 'beta'), (3, 'gamma')")
	require.NoError(t, err)
	n, _ := res.RowsAffected()
	require.Equal(t, int64(3), n)

	rows, err := db.QueryContext(ctx, "SELECT a, b FROM t ORDER BY a")
	require.NoError(t, err)
	defer rows.Close()

	var as []int64
	var bs []string
	for rows.Next() {
		var a int64
		var b string
		require.NoError(t, rows.Scan(&a, &b))
		as = append(as, a)
		bs = append(bs, b)
	}
	require.Equal(t, []int64{1, 2, 3}, as)
	require.Equal(t, []string{"alpha", "beta", "gamma"}, bs)
}

func TestDriver_M2_InsertWithParam(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a, b)"))

	stmt, err := db.PrepareContext(ctx, "INSERT INTO t VALUES (?, ?)")
	require.NoError(t, err)
	defer stmt.Close()

	for i := 1; i <= 5; i++ {
		_, err = stmt.ExecContext(ctx, int64(i), "v"+itoa(i))
		require.NoError(t, err)
	}
	require.Equal(t, int64(5), countRows(t, db, "SELECT a FROM t"))
}

func TestDriver_M2_Update(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'old'), (2, 'old'), (3, 'old')"))

	res, err := db.ExecContext(ctx, "UPDATE t SET b = ? WHERE a > ?", "new", 1)
	require.NoError(t, err)
	n, _ := res.RowsAffected()
	require.Equal(t, int64(2), n)

	rows, _ := db.QueryContext(ctx, "SELECT a, b FROM t ORDER BY a")
	defer rows.Close()
	var got []string
	for rows.Next() {
		var a int64
		var b string
		require.NoError(t, rows.Scan(&a, &b))
		got = append(got, b)
	}
	require.Equal(t, []string{"old", "new", "new"}, got)
}

func TestDriver_M2_Delete(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a)"))
	for i := 1; i <= 10; i++ {
		require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES ("+itoa(i)+")"))
	}
	res, err := db.ExecContext(ctx, "DELETE FROM t WHERE a > 3 AND a < 8")
	require.NoError(t, err)
	n, _ := res.RowsAffected()
	require.Equal(t, int64(4), n)
	require.Equal(t, int64(6), countRows(t, db, "SELECT a FROM t"))
}

func TestDriver_M2_DropTable(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1)"))
	require.NoError(t, exec0(db, ctx, "DROP TABLE t"))

	_, err := db.QueryContext(ctx, "SELECT a FROM t")
	require.Error(t, err)
}

func TestDriver_DropTableRemovesOwnedSchemaObjects(t *testing.T) {
	dsn, path := rwDSN(t)
	ctx := context.Background()

	{
		db, err := sql.Open("sqlite", dsn)
		require.NoError(t, err)
		require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
		require.NoError(t, exec0(db, ctx, "CREATE INDEX t_b ON t(b)"))
		require.NoError(t, exec0(db, ctx,
			"CREATE TRIGGER t_after AFTER INSERT ON t BEGIN INSERT INTO t VALUES (NEW.a + 1, NEW.b) END"))
		require.NoError(t, exec0(db, ctx, "DROP TABLE t"))

		var count int64
		require.NoError(t, db.QueryRowContext(ctx,
			"SELECT count(*) FROM sqlite_schema WHERE tbl_name = 't'").Scan(&count))
		require.Zero(t, count)
		require.NoError(t, db.Close())
	}

	// Reopening rebuilds the catalog from sqlite_schema, so this also catches
	// orphaned index or trigger records that survive only on disk.
	db, err := sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	var count int64
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_schema WHERE tbl_name = 't'").Scan(&count))
	require.Zero(t, count)
}

func TestDriver_CreateTableRejectsSchemaObjectNameConflicts(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX taken ON t(a)"))
	require.Error(t, exec0(db, ctx, "CREATE TABLE taken(v INTEGER)"))
	require.Error(t, exec0(db, ctx, "CREATE TABLE IF NOT EXISTS taken(v INTEGER)"))
}

func TestDriver_DropTableIfExistsRejectsDifferentObjectType(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT a FROM t"))
	require.Error(t, exec0(db, ctx, "DROP TABLE IF EXISTS v"))
}

func TestDriver_M2_PersistsAcrossClose(t *testing.T) {
	dsn, path := rwDSN(t)
	_ = path

	// Session 1: write.
	{
		db, _ := sql.Open("sqlite", dsn)
		ctx := context.Background()
		require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
		require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'one'), (2, 'two')"))
		require.NoError(t, db.Close())
	}

	// Session 2: reopen with same DSN, expect data preserved.
	{
		db, _ := sql.Open("sqlite", dsn)
		defer db.Close()
		require.Equal(t, int64(2), countRows(t, db, "SELECT a FROM t"))
	}
}

func TestDriver_M2_LargeInsertTriggersSplit(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))

	stmt, err := db.PrepareContext(ctx, "INSERT INTO t VALUES (?, ?)")
	require.NoError(t, err)
	defer stmt.Close()

	const N = 200
	for i := 1; i <= N; i++ {
		_, err = stmt.ExecContext(ctx, int64(i), "padding-text-"+itoa(i))
		require.NoError(t, err)
	}
	require.Equal(t, int64(N), countRows(t, db, "SELECT a FROM t"))

	// Spot-check ordering.
	row := db.QueryRow("SELECT a FROM t ORDER BY a DESC LIMIT 1")
	var maxa int64
	require.NoError(t, row.Scan(&maxa))
	require.Equal(t, int64(N), maxa)
}

// helpers ---

func exec0(db *sql.DB, ctx context.Context, q string) error {
	_, err := db.ExecContext(ctx, q)
	return err
}

func countRows(t *testing.T, db *sql.DB, q string) int64 {
	t.Helper()
	rows, err := db.Query(q)
	require.NoError(t, err)
	defer rows.Close()
	var n int64
	for rows.Next() {
		n++
	}
	return n
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	var u uint64
	if neg {
		u = uint64(-i)
	} else {
		u = uint64(i)
	}
	var b [20]byte
	pos := len(b)
	for u > 0 {
		pos--
		b[pos] = byte('0' + u%10)
		u /= 10
	}
	if neg {
		pos--
		b[pos] = '-'
	}
	return string(b[pos:])
}

func TestDriver_M5_4_InsertSelect(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE src(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO src VALUES (1),(2),(3)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE dst(v INTEGER)"))

	require.NoError(t, exec0(db, ctx, "INSERT INTO dst SELECT v FROM src WHERE v > 1"))

	var cnt int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dst").Scan(&cnt))
	require.Equal(t, int64(2), cnt)
}
