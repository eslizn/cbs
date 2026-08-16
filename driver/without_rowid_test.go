package driver_test

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestWithoutRowID_BasicCRUD(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT) WITHOUT ROWID"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'a')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(2,'b')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'dup')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(NULL,'x')"))

	var id int64
	var v string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id,v FROM t WHERE id=2").Scan(&id, &v))
	require.Equal(t, int64(2), id)
	require.Equal(t, "b", v)

	require.NoError(t, exec0(db, ctx, "UPDATE t SET v='B' WHERE id=2"))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT v FROM t WHERE id=2").Scan(&v))
	require.Equal(t, "B", v)

	require.NoError(t, exec0(db, ctx, "DELETE FROM t WHERE id=1"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n))
	require.Equal(t, int64(1), n)
}

func TestWithoutRowID_CompositePrimaryKey(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INT, b INT, v TEXT, PRIMARY KEY(b,a)) WITHOUT ROWID"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,2,'x')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(2,2,'y')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(1,2,'z')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(1,NULL,'z')"))

	var v string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT v FROM t WHERE a=2 AND b=2").Scan(&v))
	require.Equal(t, "y", v)
}

func TestWithoutRowID_RejectsMissingPKAndAutoIncrement(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.Error(t, exec0(db, ctx, "CREATE TABLE t(v TEXT) WITHOUT ROWID"))
	require.Error(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT) WITHOUT ROWID"))
}

func TestWithoutRowID_SecondaryIndexUsesPrimaryKeySuffix(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, name TEXT, extra INT) WITHOUT ROWID"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_name ON t(name)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'a',10)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(2,'b',20)"))
	require.NoError(t, exec0(db, ctx, "UPDATE t SET name='B' WHERE id=2"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM t WHERE id=1"))

	var id, extra int64
	var name string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id,name,extra FROM t WHERE name='B'").Scan(&id, &name, &extra))
	require.Equal(t, int64(2), id)
	require.Equal(t, "B", name)
	require.Equal(t, int64(20), extra)

	rows, err := db.QueryContext(ctx, "PRAGMA index_xinfo(t_name)")
	require.NoError(t, err)
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var seqno, cid, desc, key int64
		var nameCol, coll string
		require.NoError(t, rows.Scan(&seqno, &cid, &nameCol, &desc, &coll, &key))
		cols = append(cols, nameCol)
	}
	require.Equal(t, []string{"name", "id"}, cols)
}

func TestWithoutRowID_UniqueConstraint(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT UNIQUE) WITHOUT ROWID"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'a')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(2,'a')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(2,NULL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(3,NULL)"))
}

func TestWithoutRowID_UpdatePrimaryKey(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT) WITHOUT ROWID"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'a')"))
	require.NoError(t, exec0(db, ctx, "UPDATE t SET id=5, v='A' WHERE id=1"))
	var id int64
	var v string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id,v FROM t").Scan(&id, &v))
	require.Equal(t, int64(5), id)
	require.Equal(t, "A", v)
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE id=1").Scan(&n))
	require.Zero(t, n)
}

func TestWithoutRowID_NoHiddenRowID(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT) WITHOUT ROWID"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'a')"))
	require.Error(t, exec0(db, ctx, "SELECT rowid FROM t"))
}

func TestWithoutRowID_OfficialInteropRoundTrip(t *testing.T) {
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 CLI not available")
	}
	dir := t.TempDir()

	// CBS → official SQLite
	cbsPath := filepath.Join(dir, "cbs.db")
	db, err := sql.Open("sqlite", cbsPath+"?mode=rwc")
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INT, b TEXT, c REAL, PRIMARY KEY(b,a)) WITHOUT ROWID"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_c ON t(c)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'x',3.5)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(2,'y',4.5)"))
	require.NoError(t, db.Close())

	out, err := exec.Command(sqlite3, cbsPath, "SELECT a,b,c FROM t ORDER BY b,a; SELECT a,b,c FROM t WHERE c=4.5; PRAGMA integrity_check;").CombinedOutput()
	require.NoError(t, err, string(out))
	text := string(out)
	require.Contains(t, text, "1|x|3.5")
	require.Contains(t, text, "2|y|4.5")
	require.Contains(t, strings.TrimSpace(text), "ok")

	// official SQLite → CBS
	refPath := filepath.Join(dir, "ref.db")
	script := "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT) WITHOUT ROWID;\nINSERT INTO t VALUES(7,'hello');\nINSERT INTO t VALUES(8,'world');\n"
	require.NoError(t, exec.Command(sqlite3, refPath, script).Run())
	db, err = sql.Open("sqlite", refPath+"?mode=ro")
	require.NoError(t, err)
	defer db.Close()
	var id int64
	var v string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id,v FROM t WHERE id=7").Scan(&id, &v))
	require.Equal(t, int64(7), id)
	require.Equal(t, "hello", v)
	_ = os.Remove(cbsPath)
}
