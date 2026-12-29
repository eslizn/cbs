package driver_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestDriver_Trigger_BeforeAfterInsertOrder(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE log1(msg TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_before BEFORE INSERT ON t BEGIN INSERT INTO log1 VALUES('before:'||NEW.b); END"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_after AFTER INSERT ON t BEGIN INSERT INTO log1 VALUES('after:'||NEW.b); END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'x')"))
	require.Equal(t, []string{"before:x", "after:x"}, mutationStrings(t, db, "SELECT msg FROM log1 ORDER BY rowid"))
}

func TestDriver_Trigger_UpdateOldNew(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE up(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE uplog(oldb TEXT, newb TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_up AFTER UPDATE ON up BEGIN INSERT INTO uplog VALUES(OLD.b, NEW.b); END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO up VALUES(1,'x')"))
	require.NoError(t, exec0(db, ctx, "UPDATE up SET b='y' WHERE a=1"))
	rows, err := db.QueryContext(ctx, "SELECT oldb, newb FROM uplog")
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())
	var oldb, newb string
	require.NoError(t, rows.Scan(&oldb, &newb))
	require.Equal(t, "x", oldb)
	require.Equal(t, "y", newb)
}

func TestDriver_Trigger_DeleteOld(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE dl(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE dllog(b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_dl BEFORE DELETE ON dl BEGIN INSERT INTO dllog VALUES(OLD.b); END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO dl VALUES(1,'gone')"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM dl WHERE a=1"))
	require.Equal(t, []string{"gone"}, mutationStrings(t, db, "SELECT b FROM dllog"))
}

func TestDriver_Trigger_WhenClause(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE wh(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE whlog(b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_wh AFTER INSERT ON wh WHEN NEW.b != 'skip' BEGIN INSERT INTO whlog VALUES(NEW.b); END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO wh VALUES(1,'keep')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO wh VALUES(2,'skip')"))
	require.Equal(t, []string{"keep"}, mutationStrings(t, db, "SELECT b FROM whlog"))
}

func TestDriver_Trigger_RaiseIgnoreSkipsRow(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE ig(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_ig BEFORE INSERT ON ig WHEN NEW.b='bad' BEGIN SELECT RAISE(IGNORE); END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO ig VALUES(1,'ok')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO ig VALUES(2,'bad')"))
	require.Equal(t, []int64{1}, mutationInts(t, db, "SELECT a FROM ig ORDER BY a"))
}

func TestDriver_Trigger_RaiseIgnoreAfterStopsStatement(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	for _, stmt := range []string{
		"CREATE TABLE ai(a INTEGER PRIMARY KEY, b INTEGER)",
		"CREATE TRIGGER ai_after AFTER INSERT ON ai WHEN NEW.a = 2 BEGIN SELECT RAISE(IGNORE); END",
		"INSERT INTO ai VALUES(1,1),(2,2),(3,3)",
	} {
		require.NoError(t, exec0(db, ctx, stmt), stmt)
	}
	// The row that fired the AFTER trigger remains, but later rows are not
	// processed by the statement.
	require.Equal(t, []int64{1, 2}, mutationInts(t, db, "SELECT a FROM ai ORDER BY a"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO ai VALUES(3,3),(4,4)"))

	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER ai_update AFTER UPDATE ON ai WHEN NEW.a = 2 BEGIN SELECT RAISE(IGNORE); END"))
	require.NoError(t, exec0(db, ctx, "UPDATE ai SET b=b+10"))
	require.Equal(t, []int64{11, 12, 3, 4}, mutationInts(t, db, "SELECT b FROM ai ORDER BY a"))

	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER ai_delete AFTER DELETE ON ai WHEN OLD.a = 2 BEGIN SELECT RAISE(IGNORE); END"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM ai"))
	require.Equal(t, []int64{3, 4}, mutationInts(t, db, "SELECT a FROM ai ORDER BY a"))
}

func TestDriver_Trigger_RaiseAbort(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE ab(a INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_ab AFTER INSERT ON ab BEGIN SELECT RAISE(ABORT, 'my abort'); END"))
	err := exec0(db, ctx, "INSERT INTO ab VALUES(1)")
	require.Error(t, err)
	require.Contains(t, err.Error(), "my abort")
	require.Empty(t, mutationInts(t, db, "SELECT a FROM ab"))
}

func TestDriver_ReturningInsertUsesActualInsertedRowIDs(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE ret(a INTEGER PRIMARY KEY, b TEXT)"))
	rows, err := db.QueryContext(ctx, "INSERT INTO ret(a,b) VALUES (10,'x'),(30,'y') RETURNING a,b")
	require.NoError(t, err)
	defer rows.Close()
	var got []string
	for rows.Next() {
		var a int64
		var b string
		require.NoError(t, rows.Scan(&a, &b))
		got = append(got, fmt.Sprintf("%d:%s", a, b))
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"10:x", "30:y"}, got)
}

func TestDriver_Trigger_UpdateOf(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE uo(a INTEGER PRIMARY KEY, b TEXT, c TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE uolog(msg TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_uo AFTER UPDATE OF b ON uo BEGIN INSERT INTO uolog VALUES('b-updated'); END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO uo VALUES(1,'b1','c1')"))
	require.NoError(t, exec0(db, ctx, "UPDATE uo SET c='c2' WHERE a=1"))
	require.Empty(t, mutationStrings(t, db, "SELECT msg FROM uolog"))
	require.NoError(t, exec0(db, ctx, "UPDATE uo SET b='b2' WHERE a=1"))
	require.Equal(t, []string{"b-updated"}, mutationStrings(t, db, "SELECT msg FROM uolog"))
}

func TestDriver_Trigger_MultiStatementBody(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE mb(a INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE mb1(x INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE mb2(x INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_mb AFTER INSERT ON mb BEGIN INSERT INTO mb1 VALUES(NEW.a); INSERT INTO mb2 VALUES(NEW.a*10); END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO mb VALUES(5)"))
	require.Equal(t, []int64{5}, mutationInts(t, db, "SELECT x FROM mb1"))
	require.Equal(t, []int64{50}, mutationInts(t, db, "SELECT x FROM mb2"))
}

func TestDriver_Trigger_RecursiveOffDefault(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE s(a INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_s AFTER INSERT ON s BEGIN INSERT INTO s VALUES(NEW.a+10); END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO s VALUES(1)"))
	// Same-table recursion is suppressed by default: {1, 11}, not {1, 11, 21}.
	require.Equal(t, []int64{1, 11}, mutationInts(t, db, "SELECT a FROM s ORDER BY a"))
}

func TestDriver_Trigger_RecursiveOn(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE r1(a INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE r2(a INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_r1 AFTER INSERT ON r1 BEGIN INSERT INTO r2 VALUES(NEW.a); END"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_r2 AFTER INSERT ON r2 BEGIN INSERT INTO r1 VALUES(NEW.a+100); END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO r1 VALUES(1)"))
	// Cross-table chains fire one level with recursive off: r1={1,101}, r2={1}.
	require.Equal(t, []int64{1, 101}, mutationInts(t, db, "SELECT a FROM r1 ORDER BY a"))
	require.Equal(t, []int64{1}, mutationInts(t, db, "SELECT a FROM r2"))
	require.NoError(t, exec0(db, ctx, "PRAGMA recursive_triggers=ON"))
	require.Error(t, exec0(db, ctx, "INSERT INTO r1 VALUES(2)"))
	require.NoError(t, exec0(db, ctx, "PRAGMA recursive_triggers=OFF"))
}

func TestDriver_Trigger_InsteadOfInsertOnView(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE base(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW vv AS SELECT a, b FROM base"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_vio INSTEAD OF INSERT ON vv BEGIN INSERT INTO base VALUES(NEW.a, NEW.b); END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO vv VALUES(1,'one')"))
	require.Equal(t, []int64{1}, mutationInts(t, db, "SELECT a FROM base"))
	// Views without an INSTEAD OF trigger stay read-only.
	require.NoError(t, exec0(db, ctx, "CREATE VIEW vv2 AS SELECT a FROM base"))
	require.Error(t, exec0(db, ctx, "INSERT INTO vv2 VALUES(9)"))
}

func TestDriver_Trigger_Validation(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.Error(t, exec0(db, ctx, "CREATE TRIGGER tr_bad AFTER INSERT ON nope BEGIN SELECT 1; END"))  // missing table
	require.Error(t, exec0(db, ctx, "CREATE TRIGGER tr_io INSTEAD OF INSERT ON t BEGIN SELECT 1; END")) // INSTEAD OF on table
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT a FROM t"))
	require.Error(t, exec0(db, ctx, "CREATE TRIGGER tr_v AFTER INSERT ON v BEGIN SELECT 1; END")) // non-INSTEAD-OF on view
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_ok BEFORE DELETE ON t BEGIN SELECT 1; END"))
	require.NoError(t, exec0(db, ctx, "DROP TRIGGER tr_ok"))
}

func TestDriver_Trigger_PersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "trig.db")
	dsn := path + "?mode=rwc"
	ctx := context.Background()
	{
		db, _ := sql.Open("sqlite", dsn)
		require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY, tag TEXT)"))
		require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_copy AFTER INSERT ON t BEGIN INSERT INTO t VALUES (NEW.a + 100, 'triggered') END"))
		require.NoError(t, db.Close())
	}
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'orig')"))
	require.Equal(t, []int64{1, 101}, mutationInts(t, db, "SELECT a FROM t ORDER BY a"))
}

func mutationStrings(t *testing.T, db *sql.DB, q string) []string {
	t.Helper()
	rows, err := db.Query(q)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	return out
}

func TestDriver_Trigger_InsteadOfUpdateDeleteOnView(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE base(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE aud(op TEXT, a INTEGER, oldb TEXT, newb TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW vv AS SELECT a, b FROM base"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_vupd INSTEAD OF UPDATE ON vv BEGIN INSERT INTO aud VALUES('upd', OLD.a, OLD.b, NEW.b); UPDATE base SET b=NEW.b WHERE a=OLD.a; END"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_vdel INSTEAD OF DELETE ON vv BEGIN INSERT INTO aud VALUES('del', OLD.a, OLD.b, NULL); DELETE FROM base WHERE a=OLD.a; END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO base VALUES(1,'x'),(2,'y')"))
	require.NoError(t, exec0(db, ctx, "UPDATE vv SET b='X' WHERE a=1"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM vv WHERE a=2"))
	require.Equal(t, []int64{1}, mutationInts(t, db, "SELECT a FROM base"))
	var oldb, newb string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT oldb, newb FROM aud WHERE op='upd'").Scan(&oldb, &newb))
	require.Equal(t, "x", oldb)
	require.Equal(t, "X", newb)
	var op string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT op FROM aud WHERE a=2").Scan(&op))
	require.Equal(t, "del", op)
}

func TestDriver_Trigger_InsteadOfUpdateExpressionView(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE base(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE aud(a INTEGER, oldb TEXT, newb TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW vv AS SELECT a, b||'!' AS b2 FROM base"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr INSTEAD OF UPDATE ON vv BEGIN INSERT INTO aud VALUES(OLD.a, OLD.b2, NEW.b2); END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO base VALUES(1,'x')"))
	require.NoError(t, exec0(db, ctx, "UPDATE vv SET b2='Z' WHERE a=1"))
	var oldb, newb string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT oldb, newb FROM aud").Scan(&oldb, &newb))
	require.Equal(t, "x!", oldb)
	require.Equal(t, "Z", newb)
}

func TestDriver_Trigger_SelectBodyWithFrom(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE flags(f INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO flags VALUES(0)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT RAISE(ABORT, 'flag set') FROM flags WHERE f=1; END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'x')"))
	require.NoError(t, exec0(db, ctx, "UPDATE flags SET f=1"))
	err := exec0(db, ctx, "INSERT INTO t VALUES(2,'y')")
	require.Error(t, err)
	require.Contains(t, err.Error(), "flag set")
	require.Equal(t, []int64{1}, mutationInts(t, db, "SELECT a FROM t"))
}

func TestDriver_Trigger_InsertSelectBody(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE sl(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE sllog(c INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr AFTER INSERT ON sl BEGIN INSERT INTO sllog SELECT v FROM sl WHERE v = NEW.v; END"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO sl VALUES(7)"))
	require.Equal(t, []int64{7}, mutationInts(t, db, "SELECT c FROM sllog"))
}

// TestDriver_Trigger_BeforeUpdate fires BEFORE UPDATE triggers before the
// row is written: the body sees OLD/NEW, RAISE(IGNORE) skips the write,
// and RAISE(ABORT) aborts the statement. Regression test for the missing
// BEFORE UPDATE firing in UpdateExec.applyWork.
func TestDriver_Trigger_BeforeUpdate(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE tlog(b TEXT, newb TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'x'), (2, 'y')"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_bu BEFORE UPDATE ON t BEGIN INSERT INTO tlog VALUES (OLD.b, NEW.b); END"))
	require.NoError(t, exec0(db, ctx, "UPDATE t SET b = 'X' WHERE a = 1"))
	require.Equal(t, []string{"x"}, mutationStrings(t, db, "SELECT b FROM tlog"))
	// RAISE(IGNORE) in BEFORE UPDATE skips the row write.
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_ign BEFORE UPDATE ON t WHEN NEW.b = 'skip' BEGIN SELECT RAISE(IGNORE); END"))
	require.NoError(t, exec0(db, ctx, "UPDATE t SET b = 'skip' WHERE a = 2"))
	require.Equal(t, []string{"y"}, mutationStrings(t, db, "SELECT b FROM t WHERE a = 2"))
	// RAISE(ABORT) aborts the statement and leaves the row untouched.
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_abort BEFORE UPDATE ON t WHEN OLD.a = 1 BEGIN SELECT RAISE(ABORT, 'blocked'); END"))
	err := exec0(db, ctx, "UPDATE t SET b = 'nope' WHERE a = 1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "blocked")
	require.Equal(t, []string{"X"}, mutationStrings(t, db, "SELECT b FROM t WHERE a = 1"))
}
