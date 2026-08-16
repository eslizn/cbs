package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_Trigger differentially exercises trigger programs:
// BEFORE/AFTER/INSTEAD OF timing, INSERT/UPDATE/DELETE events, UPDATE OF,
// WHEN clauses, OLD/NEW references, multi-statement bodies, RAISE and the
// recursive_triggers default.
func TestReferenceTracer_Trigger(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := reference.Build(ctx, referenceRunner); err != nil {
		t.Fatal(err)
	}
	cbsRunner := buildCBSRunner(t, ctx)
	referenceClient, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer referenceClient.Close()
	cbsClient, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbsClient.Close()

	dir := t.TempDir()
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: filepath.Join(dir, "reference.db"), Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: filepath.Join(dir, "cbs.db"), Mode: "rwc"})

	execBoth := func(sql string) {
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: sql})
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: sql})
	}
	compareQuery := func(caseID, sql string) {
		compareSuccess(t, caseID,
			mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: sql}),
			mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: sql}))
	}
	compareErr := func(caseID, sql string) {
		compareErrors(t, ctx, caseID, referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: sql})
	}

	// BEFORE/AFTER INSERT ordering and OLD/NEW in UPDATE/DELETE triggers.
	execBoth("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	execBoth("CREATE TABLE log1(msg TEXT)")
	execBoth("CREATE TRIGGER tr_before BEFORE INSERT ON t BEGIN INSERT INTO log1 VALUES('before:'||NEW.b); END")
	execBoth("CREATE TRIGGER tr_after AFTER INSERT ON t BEGIN INSERT INTO log1 VALUES('after:'||NEW.b); END")
	execBoth("INSERT INTO t VALUES(1,'x')")
	compareQuery("trigger.before_after_order", "SELECT msg FROM log1 ORDER BY rowid")

	execBoth("CREATE TABLE up(a INTEGER PRIMARY KEY, b TEXT)")
	execBoth("CREATE TABLE uplog(oldb TEXT, newb TEXT)")
	execBoth("CREATE TRIGGER tr_up AFTER UPDATE ON up BEGIN INSERT INTO uplog VALUES(OLD.b, NEW.b); END")
	execBoth("INSERT INTO up VALUES(1,'x')")
	execBoth("UPDATE up SET b='y' WHERE a=1")
	compareQuery("trigger.update_old_new", "SELECT oldb, newb FROM uplog")

	execBoth("CREATE TABLE dl(a INTEGER PRIMARY KEY, b TEXT)")
	execBoth("CREATE TABLE dllog(b TEXT)")
	execBoth("CREATE TRIGGER tr_dl BEFORE DELETE ON dl BEGIN INSERT INTO dllog VALUES(OLD.b); END")
	execBoth("INSERT INTO dl VALUES(1,'gone')")
	execBoth("DELETE FROM dl WHERE a=1")
	compareQuery("trigger.delete_old", "SELECT b FROM dllog")

	// WHEN clause and UPDATE OF.
	execBoth("CREATE TABLE wh(a INTEGER PRIMARY KEY, b TEXT)")
	execBoth("CREATE TABLE whlog(b TEXT)")
	execBoth("CREATE TRIGGER tr_wh AFTER INSERT ON wh WHEN NEW.b != 'skip' BEGIN INSERT INTO whlog VALUES(NEW.b); END")
	execBoth("INSERT INTO wh VALUES(1,'keep')")
	execBoth("INSERT INTO wh VALUES(2,'skip')")
	compareQuery("trigger.when_clause", "SELECT b FROM whlog")

	execBoth("CREATE TABLE uo(a INTEGER PRIMARY KEY, b TEXT, c TEXT)")
	execBoth("CREATE TABLE uolog(msg TEXT)")
	execBoth("CREATE TRIGGER tr_uo AFTER UPDATE OF b ON uo BEGIN INSERT INTO uolog VALUES('b-updated'); END")
	execBoth("INSERT INTO uo VALUES(1,'b1','c1')")
	execBoth("UPDATE uo SET c='c2' WHERE a=1")
	execBoth("UPDATE uo SET b='b2' WHERE a=1")
	compareQuery("trigger.update_of", "SELECT msg FROM uolog ORDER BY rowid")

	// Multi-statement bodies.
	execBoth("CREATE TABLE mb(a INTEGER PRIMARY KEY)")
	execBoth("CREATE TABLE mb1(x INTEGER)")
	execBoth("CREATE TABLE mb2(x INTEGER)")
	execBoth("CREATE TRIGGER tr_mb AFTER INSERT ON mb BEGIN INSERT INTO mb1 VALUES(NEW.a); INSERT INTO mb2 VALUES(NEW.a*10); END")
	execBoth("INSERT INTO mb VALUES(5)")
	compareQuery("trigger.multi_statement", "SELECT x FROM mb1")
	compareQuery("trigger.multi_statement_2", "SELECT x FROM mb2")

	// RAISE(IGNORE) in a BEFORE trigger skips the row; RAISE(ABORT) carries
	// the message and the 19/1811 (CONSTRAINT_TRIGGER) error code.
	execBoth("CREATE TABLE ig(a INTEGER PRIMARY KEY, b TEXT)")
	execBoth("CREATE TRIGGER tr_ig BEFORE INSERT ON ig WHEN NEW.b='bad' BEGIN SELECT RAISE(IGNORE); END")
	execBoth("INSERT INTO ig VALUES(1,'ok')")
	execBoth("INSERT INTO ig VALUES(2,'bad')")
	compareQuery("trigger.raise_ignore", "SELECT a FROM ig ORDER BY a")

	execBoth("CREATE TABLE ab(a INTEGER PRIMARY KEY)")
	execBoth("CREATE TRIGGER tr_ab AFTER INSERT ON ab BEGIN SELECT RAISE(ABORT, 'my abort'); END")
	compareErr("trigger.raise_abort", "INSERT INTO ab VALUES(1)")
	compareQuery("trigger.raise_abort_no_row", "SELECT count(*) AS n FROM ab")

	// Recursion defaults: same-table chains stop at depth 1; cross-table
	// chains fire one level with recursive_triggers off.
	execBoth("CREATE TABLE s(a INTEGER PRIMARY KEY)")
	execBoth("CREATE TRIGGER tr_s AFTER INSERT ON s BEGIN INSERT INTO s VALUES(NEW.a+10); END")
	execBoth("INSERT INTO s VALUES(1)")
	compareQuery("trigger.recursive_off_same_table", "SELECT a FROM s ORDER BY a")

	execBoth("CREATE TABLE r1(a INTEGER PRIMARY KEY)")
	execBoth("CREATE TABLE r2(a INTEGER PRIMARY KEY)")
	execBoth("CREATE TRIGGER tr_r1 AFTER INSERT ON r1 BEGIN INSERT INTO r2 VALUES(NEW.a); END")
	execBoth("CREATE TRIGGER tr_r2 AFTER INSERT ON r2 BEGIN INSERT INTO r1 VALUES(NEW.a+100); END")
	execBoth("INSERT INTO r1 VALUES(1)")
	compareQuery("trigger.recursive_off_cross_table_a", "SELECT a FROM r1 ORDER BY a")
	compareQuery("trigger.recursive_off_cross_table_b", "SELECT a FROM r2 ORDER BY a")

	// INSTEAD OF INSERT/UPDATE/DELETE on views perform the real DML in the
	// trigger program with OLD/NEW images.
	execBoth("CREATE TABLE base(a INTEGER PRIMARY KEY, b TEXT)")
	execBoth("CREATE TABLE aud(op TEXT, a INTEGER, oldb TEXT, newb TEXT)")
	execBoth("CREATE VIEW vv AS SELECT a, b FROM base")
	execBoth("CREATE TRIGGER tr_vio INSTEAD OF INSERT ON vv BEGIN INSERT INTO base VALUES(NEW.a, NEW.b); END")
	execBoth("CREATE TRIGGER tr_vupd INSTEAD OF UPDATE ON vv BEGIN INSERT INTO aud VALUES('upd', OLD.a, OLD.b, NEW.b); UPDATE base SET b=NEW.b WHERE a=OLD.a; END")
	execBoth("CREATE TRIGGER tr_vdel INSTEAD OF DELETE ON vv BEGIN INSERT INTO aud VALUES('del', OLD.a, OLD.b, NULL); DELETE FROM base WHERE a=OLD.a; END")
	execBoth("INSERT INTO vv VALUES(1,'one')")
	execBoth("INSERT INTO vv VALUES(2,'two')")
	execBoth("UPDATE vv SET b='ONE' WHERE a=1")
	execBoth("DELETE FROM vv WHERE a=2")
	compareQuery("trigger.instead_of_insert", "SELECT a, b FROM base ORDER BY a")
	compareQuery("trigger.instead_of_update", "SELECT op, a, oldb, newb FROM aud ORDER BY rowid")

	// SELECT trigger bodies: with FROM (evaluated for RAISE) and
	// INSERT...SELECT bodies.
	execBoth("CREATE TABLE sf(a INTEGER PRIMARY KEY)")
	execBoth("CREATE TABLE sff(f INTEGER)")
	execBoth("INSERT INTO sff VALUES(0)")
	execBoth("CREATE TRIGGER tr_sf AFTER INSERT ON sf BEGIN SELECT RAISE(ABORT, 'flag') FROM sff WHERE f=1; END")
	execBoth("INSERT INTO sf VALUES(1)")
	execBoth("UPDATE sff SET f=1")
	compareErr("trigger.select_body_from", "INSERT INTO sf VALUES(2)")
	execBoth("CREATE TABLE sl(v INTEGER)")
	execBoth("CREATE TABLE sllog(c INTEGER)")
	execBoth("CREATE TRIGGER tr_sl AFTER INSERT ON sl BEGIN INSERT INTO sllog SELECT v FROM sl WHERE v = NEW.v; END")
	execBoth("INSERT INTO sl VALUES(7)")
	compareQuery("trigger.insert_select_body", "SELECT c FROM sllog")

	// Validation errors.
	compareErr("trigger.missing_table", "CREATE TRIGGER tr_x AFTER INSERT ON nope BEGIN SELECT 1; END")
	compareErr("trigger.instead_of_on_table", "CREATE TRIGGER tr_y INSTEAD OF INSERT ON t BEGIN SELECT 1; END")
	compareErr("trigger.trigger_on_view", "CREATE TRIGGER tr_z AFTER INSERT ON vv BEGIN SELECT 1; END")

	// Triggers persist across reopen.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "reopen"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "reopen"})
	execBoth("INSERT INTO t VALUES(2,'y')")
	compareQuery("trigger.reopen_still_fires", "SELECT msg FROM log1 ORDER BY rowid")
}
