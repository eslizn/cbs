package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_AlterTable differentially exercises ALTER TABLE RENAME
// TO / RENAME COLUMN / ADD COLUMN / DROP COLUMN and SQLite 3.53 ADD/DROP
// CONSTRAINT against the pinned reference runner.
func TestReferenceTracer_AlterTable(t *testing.T) {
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

	// ---- RENAME TO with dependent objects -------------------------------
	execBoth("CREATE TABLE parent(id INTEGER PRIMARY KEY, name TEXT)")
	execBoth("CREATE TABLE child(pid INTEGER REFERENCES parent(id), note TEXT)")
	execBoth("CREATE INDEX parent_name ON parent(name)")
	execBoth("CREATE VIEW parent_view AS SELECT id, name FROM parent WHERE name IS NOT NULL")
	execBoth("INSERT INTO parent VALUES(1,'a'),(2,'b')")
	execBoth("ALTER TABLE parent RENAME TO grandparent")
	execBoth("INSERT INTO grandparent VALUES(3,'c')")
	execBoth("INSERT INTO child VALUES(1,'n1')")
	compareQuery("alter.rename_to_data", "SELECT id, name FROM grandparent ORDER BY id")
	compareQuery("alter.rename_to_view", "SELECT id, name FROM parent_view ORDER BY id")
	compareQuery("alter.rename_to_index", "SELECT count(*) AS n FROM grandparent WHERE name='b'")
	compareErr("alter.rename_to_conflict", "ALTER TABLE grandparent RENAME TO parent_view")
	compareErr("alter.rename_to_missing", "ALTER TABLE nope RENAME TO x")
	compareQuery("alter.rename_to_fk_schema", "PRAGMA foreign_key_list(child)")

	// ---- RENAME COLUMN with dependent objects ---------------------------
	execBoth("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c TEXT)")
	execBoth("CREATE UNIQUE INDEX idx_bc ON t(b, c)")
	execBoth("CREATE VIEW v_b AS SELECT b FROM t WHERE b IS NOT NULL")
	execBoth("INSERT INTO t VALUES(1,'one','c1'),(2,'two','c2')")
	execBoth("ALTER TABLE t RENAME COLUMN b TO b2")
	execBoth("INSERT INTO t VALUES(3,'three','c3')")
	compareQuery("alter.rename_column_data", "SELECT a, b2, c FROM t ORDER BY a")
	compareQuery("alter.rename_column_index", "SELECT count(*) AS n FROM t WHERE b2='one'")
	compareQuery("alter.rename_column_view", "SELECT b2 FROM v_b ORDER BY b2")
	compareErr("alter.rename_column_old_name", "SELECT b FROM t")
	compareErr("alter.rename_column_duplicate", "ALTER TABLE t RENAME COLUMN b2 TO c")
	compareErr("alter.rename_column_missing", "ALTER TABLE t RENAME COLUMN zz TO q")
	compareErr("alter.rename_column_unique_violation", "INSERT INTO t VALUES(4,'one','c1')")

	// ---- ADD COLUMN -----------------------------------------------------
	execBoth("CREATE TABLE ad(x INTEGER PRIMARY KEY, y TEXT)")
	execBoth("INSERT INTO ad VALUES(1,'v')")
	execBoth("ALTER TABLE ad ADD COLUMN z TEXT DEFAULT 'dflt'")
	execBoth("ALTER TABLE ad ADD COLUMN nn INTEGER NOT NULL DEFAULT 7")
	execBoth("ALTER TABLE ad ADD COLUMN n2 INTEGER")
	execBoth("INSERT INTO ad VALUES(2,'v2','z2',9,NULL)")
	compareQuery("alter.add_column_defaults", "SELECT x, y, z, nn, n2 FROM ad ORDER BY x")
	compareErr("alter.add_column_duplicate", "ALTER TABLE ad ADD COLUMN y TEXT")
	compareErr("alter.add_column_unique", "ALTER TABLE ad ADD COLUMN u TEXT UNIQUE")
	compareErr("alter.add_column_primary_key", "ALTER TABLE ad ADD COLUMN p TEXT PRIMARY KEY")
	compareErr("alter.add_column_not_null", "ALTER TABLE ad ADD COLUMN n TEXT NOT NULL")

	// ---- DROP COLUMN ----------------------------------------------------
	execBoth("CREATE TABLE dc(a INTEGER, b TEXT, c TEXT)")
	execBoth("CREATE INDEX dc_c ON dc(c)")
	execBoth("INSERT INTO dc VALUES(1,'b1','c1'),(2,'b2','c2')")
	execBoth("ALTER TABLE dc DROP COLUMN a") // unrelated index survives
	execBoth("INSERT INTO dc VALUES('b3','c3')")
	compareQuery("alter.drop_column_data", "SELECT b, c FROM dc ORDER BY c")
	compareQuery("alter.drop_column_index", "SELECT count(*) AS n FROM dc WHERE c='c1'")
	compareErr("alter.drop_column_indexed", "ALTER TABLE dc DROP COLUMN c")
	compareErr("alter.drop_column_missing", "ALTER TABLE dc DROP COLUMN zz")

	execBoth("CREATE TABLE dcpk(a INTEGER PRIMARY KEY, b TEXT)")
	compareErr("alter.drop_column_pk", "ALTER TABLE dcpk DROP COLUMN a")
	execBoth("CREATE TABLE dcuq(a INTEGER, b TEXT UNIQUE)")
	compareErr("alter.drop_column_unique", "ALTER TABLE dcuq DROP COLUMN b")
	execBoth("CREATE TABLE dcck(a INTEGER, b TEXT, CHECK(a != b))")
	compareErr("alter.drop_column_check", "ALTER TABLE dcck DROP COLUMN a")
	execBoth("CREATE TABLE dcgen(a INTEGER, b TEXT, g TEXT GENERATED ALWAYS AS (b||'x'))")
	compareErr("alter.drop_column_generated", "ALTER TABLE dcgen DROP COLUMN b")
	execBoth("CREATE TABLE dcview(a INTEGER, b TEXT)")
	execBoth("CREATE VIEW dc_view AS SELECT b FROM dcview")
	compareErr("alter.drop_column_view", "ALTER TABLE dcview DROP COLUMN b")

	// WITHOUT ROWID drop + add
	execBoth("CREATE TABLE wr(a TEXT, b TEXT, c TEXT, PRIMARY KEY(a)) WITHOUT ROWID")
	execBoth("INSERT INTO wr VALUES('k1','v1','w1')")
	execBoth("ALTER TABLE wr DROP COLUMN b")
	execBoth("ALTER TABLE wr ADD COLUMN d TEXT DEFAULT 'dd'")
	execBoth("INSERT INTO wr VALUES('k2','w2','d2')")
	compareQuery("alter.without_rowid", "SELECT a, c, d FROM wr ORDER BY a")

	// ---- SQLite 3.53 ADD/DROP CONSTRAINT --------------------------------
	execBoth("CREATE TABLE ck(a INTEGER PRIMARY KEY, b TEXT)")
	execBoth("INSERT INTO ck VALUES(1,'ok')")
	execBoth("ALTER TABLE ck ADD CONSTRAINT ck1 CHECK(b != 'bad')")
	compareErr("alter.add_constraint_enforced", "INSERT INTO ck VALUES(2,'bad')")
	compareErr("alter.add_constraint_duplicate_name", "ALTER TABLE ck ADD CONSTRAINT ck1 CHECK(b != 'x')")
	execBoth("INSERT INTO ck VALUES(2,'fine')")
	execBoth("ALTER TABLE ck DROP CONSTRAINT ck1")
	execBoth("INSERT INTO ck VALUES(3,'bad')")
	compareQuery("alter.add_drop_constraint_data", "SELECT a, b FROM ck ORDER BY a")
	execBoth("CREATE TABLE ckbad(a INTEGER, b TEXT)")
	execBoth("INSERT INTO ckbad VALUES(1,'bad')")
	compareErr("alter.add_constraint_existing_violation", "ALTER TABLE ckbad ADD CONSTRAINT c2 CHECK(b != 'bad')")
	compareErr("alter.add_constraint_unknown_column", "ALTER TABLE ck ADD CONSTRAINT ck2 CHECK(zz > 0)")
	compareErr("alter.drop_constraint_missing", "ALTER TABLE ck DROP CONSTRAINT nope")

	// Reopen: everything persists.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "reopen"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "reopen"})
	compareQuery("alter.reopen_rename", "SELECT id, name FROM grandparent ORDER BY id")
	compareQuery("alter.reopen_rename_column", "SELECT a, b2 FROM t ORDER BY a")
	compareQuery("alter.reopen_add_column", "SELECT x, z FROM ad ORDER BY x")
	compareQuery("alter.reopen_drop_column", "SELECT b, c FROM dc ORDER BY c")
}
