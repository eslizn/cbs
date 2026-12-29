package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestDriver_View_DeclaredColumnList(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'x')"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v(x2, y2) AS SELECT a, b FROM t"))
	var x int64
	var y string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT x2, y2 FROM v").Scan(&x, &y))
	require.Equal(t, int64(1), x)
	require.Equal(t, "x", y)
	// The declared names shadow the underlying column names.
	require.Error(t, exec0(db, ctx, "SELECT a FROM v"))
}

func TestDriver_View_ExpressionColumnNames(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT a+1 AS p, b, 42, a*2 FROM t"))
	rows, err := db.QueryContext(ctx, "SELECT * FROM v")
	require.NoError(t, err)
	defer rows.Close()
	cols, err := rows.Columns()
	require.NoError(t, err)
	require.Equal(t, []string{"p", "b", "42", "a*2"}, cols)
}

func TestDriver_View_NestedViews(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1),(2)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v1 AS SELECT a FROM t WHERE a > 1"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v2 AS SELECT a*10 AS a10 FROM v1"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM v2").Scan(&n))
	require.Equal(t, int64(1), n)
	var v int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT a10 FROM v2").Scan(&v))
	require.Equal(t, int64(20), v)
}

func TestDriver_View_LazyCreationAndDrop(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	// SQLite creates views lazily: referencing a missing table is allowed.
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT * FROM missing_tbl"))
	require.Error(t, exec0(db, ctx, "SELECT * FROM v"))
	require.NoError(t, exec0(db, ctx, "DROP VIEW v"))
	require.NoError(t, exec0(db, ctx, "DROP VIEW IF EXISTS v"))
	require.Error(t, exec0(db, ctx, "DROP VIEW v"))
}

func TestDriver_View_ColumnCountMismatch(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v3c(a, b, c) AS SELECT 1"))
	err := exec0(db, ctx, "SELECT * FROM v3c")
	require.Error(t, err)
	require.Contains(t, err.Error(), "expected 3 columns for 'v3c' but got 1")
}

func TestDriver_View_ReadOnly(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'x')"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT a, b FROM t WHERE a > 0"))
	require.Error(t, exec0(db, ctx, "INSERT INTO v VALUES(2,'y')"))
	require.Error(t, exec0(db, ctx, "UPDATE v SET b='z' WHERE a=1"))
	require.Error(t, exec0(db, ctx, "DELETE FROM v WHERE a=1"))
	// The underlying table is untouched.
	var b string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b FROM t WHERE a=1").Scan(&b))
	require.Equal(t, "x", b)
}

func TestDriver_TempView_ConnectionScoped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tv.db")
	dsn := path + "?mode=rwc"
	ctx := context.Background()

	db1, _ := sql.Open("sqlite", dsn)
	defer db1.Close()
	require.NoError(t, exec0(db1, ctx, "CREATE TEMP VIEW tv AS SELECT 1 AS one"))
	var one int64
	require.NoError(t, db1.QueryRowContext(ctx, "SELECT one FROM tv").Scan(&one))
	require.Equal(t, int64(1), one)

	// A second connection must not see the TEMP view.
	db2, _ := sql.Open("sqlite", dsn)
	defer db2.Close()
	require.Error(t, exec0(db2, ctx, "SELECT * FROM tv"))

	// TEMP view shadows a persistent view of the same name on conn1.
	require.NoError(t, exec0(db1, ctx, "CREATE VIEW tv AS SELECT 9 AS nine"))
	var nine int64
	require.NoError(t, db1.QueryRowContext(ctx, "SELECT one FROM tv").Scan(&one))
	require.Equal(t, int64(1), one)
	require.Error(t, exec0(db1, ctx, "SELECT nine FROM tv"))

	// Dropping the TEMP view reveals the persistent one.
	require.NoError(t, exec0(db1, ctx, "DROP VIEW tv"))
	require.NoError(t, db1.QueryRowContext(ctx, "SELECT nine FROM tv").Scan(&nine))
	require.Equal(t, int64(9), nine)

	// TEMP views do not survive a reopen.
	require.NoError(t, exec0(db1, ctx, "CREATE TEMP VIEW tv2 AS SELECT 7 AS seven"))
	require.NoError(t, db1.Close())
	db3, _ := sql.Open("sqlite", dsn)
	defer db3.Close()
	require.Error(t, exec0(db3, ctx, "SELECT * FROM tv2"))
	// Persistent views survive.
	var nine2 int64
	require.NoError(t, db3.QueryRowContext(ctx, "SELECT nine FROM tv").Scan(&nine2))
	require.Equal(t, int64(9), nine2)
}

func TestDriver_View_QualificationAndJoin(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(x INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(5)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT t.x AS xx FROM t"))
	var xx int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT v.xx FROM v").Scan(&xx))
	require.Equal(t, int64(5), xx)
	require.NoError(t, exec0(db, ctx, "CREATE VIEW vj AS SELECT a.x AS ax, b.x AS bx FROM t a JOIN t b ON a.x=b.x"))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT ax, bx FROM vj").Scan(&xx, &xx))
	require.Equal(t, int64(5), xx)
}
