package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_View differentially exercises view semantics: declared
// column lists, expression column naming, nested views, lazy creation,
// read-only enforcement, TEMP view scoping and drop invalidation.
func TestReferenceTracer_View(t *testing.T) {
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

	execBoth("CREATE TABLE t(a INTEGER, b TEXT, c INTEGER)")
	execBoth("INSERT INTO t VALUES(1,'x',10),(2,'y',20)")

	// Declared column list.
	execBoth("CREATE VIEW vdecl(x2, y2) AS SELECT a, b FROM t")
	compareQuery("view.declared_columns", "SELECT x2, y2 FROM vdecl ORDER BY x2")

	// Expression column naming (unaliased expressions take their SQL text).
	execBoth("CREATE VIEW vexpr AS SELECT a+1 AS p, b, 42, a*2 FROM t")
	compareQuery("view.expression_names", "SELECT * FROM vexpr ORDER BY p")

	// Nested views.
	execBoth("CREATE VIEW vn1 AS SELECT a FROM t WHERE a > 1")
	execBoth("CREATE VIEW vn2 AS SELECT a*10 AS a10 FROM vn1")
	compareQuery("view.nested", "SELECT a10 FROM vn2 ORDER BY a10")

	// Lazy creation: views may reference missing tables.
	execBoth("CREATE VIEW vmiss AS SELECT * FROM missing_tbl")
	compareErr("view.lazy_missing_table", "SELECT * FROM vmiss")
	execBoth("DROP VIEW vmiss")

	// Aggregate and subquery views.
	execBoth("CREATE VIEW vagg AS SELECT count(*) AS c FROM t")
	compareQuery("view.aggregate", "SELECT c FROM vagg")
	execBoth("CREATE VIEW vsub AS SELECT n FROM (SELECT a AS n FROM t)")
	compareQuery("view.subquery", "SELECT n FROM vsub ORDER BY n")

	// Views are read-only.
	execBoth("CREATE VIEW vr AS SELECT a, b FROM t WHERE a > 0")
	compareErr("view.insert_rejected", "INSERT INTO vr VALUES(9,'z')")
	compareErr("view.update_rejected", "UPDATE vr SET b='z' WHERE a=1")
	compareErr("view.delete_rejected", "DELETE FROM vr WHERE a=1")

	// Column count mismatch is reported lazily.
	execBoth("CREATE VIEW vfew(a, b, c) AS SELECT 1")
	compareErr("view.column_count_mismatch", "SELECT * FROM vfew")

	// TEMP view is connection-scoped: a second connection must not see it.
	execBoth("CREATE TEMP VIEW tv AS SELECT 7 AS seven")
	compareQuery("view.temp_visible_same_conn", "SELECT seven FROM tv")
	dir2 := t.TempDir()
	ref2, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer ref2.Close()
	cbs2, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbs2.Close()
	mustCall(t, ctx, ref2, protocol.Request{Op: "open", Path: filepath.Join(dir2, "reference2.db"), Mode: "rwc"})
	mustCall(t, ctx, cbs2, protocol.Request{Op: "open", Path: filepath.Join(dir2, "cbs2.db"), Mode: "rwc"})
	compareErrors(t, ctx, "view.temp_hidden_other_conn", ref2, cbs2, protocol.Request{Op: "query", SQL: "SELECT * FROM tv"})
	mustCall(t, ctx, ref2, protocol.Request{Op: "shutdown"})
	mustCall(t, ctx, cbs2, protocol.Request{Op: "shutdown"})
	execBoth("DROP VIEW tv")

	// DROP VIEW invalidation.
	execBoth("CREATE VIEW vd AS SELECT a FROM t")
	execBoth("DROP VIEW vd")
	compareErr("view.drop_missing", "DROP VIEW vd")
	execBoth("DROP VIEW IF EXISTS vd")
}
