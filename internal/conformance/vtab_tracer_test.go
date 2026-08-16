package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_VirtualTable runs the virtual-table contract
// surface — CREATE/DROP/ALTER lifecycle, rowid DML, and schema
// persistence — against both engines. Full FTS/RTree query semantics are
// covered by their own batteries; here we verify the shared contract.
func TestReferenceTracer_VirtualTable(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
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

	// Lifecycle: CREATE, DML, RENAME, DROP all succeed on both engines.
	// Row contents of FTS tables differ in the fine details (document
	// layout), so DML is asserted for success and rowid-based reads.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE docs USING fts5(title, body)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE docs USING fts5(title, body)"})

	// The virtual table is visible in sqlite_schema as a table row.
	compareSuccessOrError(t, ctx, "vt.schema_row", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT type, name, tbl_name, rootpage FROM sqlite_schema WHERE name = 'docs'"})

	// INSERT returns success on both engines.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(title, body) VALUES ('hello', 'world')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(title, body) VALUES ('hello', 'world')"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs VALUES ('second', 'doc')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs VALUES ('second', 'doc')"})

	// Rowid-based reads: both engines expose a rowid and the row count.
	compareSuccessOrError(t, ctx, "vt.rowid_count", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT count(*) FROM docs"})
	compareSuccessOrError(t, ctx, "vt.rowid_range", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT rowid FROM docs ORDER BY rowid"})

	// ALTER TABLE RENAME TO succeeds.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ALTER TABLE docs RENAME TO papers"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ALTER TABLE docs RENAME TO papers"})
	compareSuccessOrError(t, ctx, "vt.rename_schema", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT type, name FROM sqlite_schema WHERE name = 'papers'"})
	compareSuccessOrError(t, ctx, "vt.rename_old_gone", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT count(*) FROM sqlite_schema WHERE name = 'docs'"})

	// DROP VIRTUAL TABLE removes the schema row.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DROP TABLE papers"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DROP TABLE papers"})
	compareSuccessOrError(t, ctx, "vt.drop_schema", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT count(*) FROM sqlite_schema WHERE name = 'papers'"})

	// RTree module lifecycle.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2)"})
	compareSuccessOrError(t, ctx, "vt.rtree_schema", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT type, name, rootpage FROM sqlite_schema WHERE name = 'boxes'"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES (1, 0.0, 10.0, 0.0, 10.0)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES (1, 0.0, 10.0, 0.0, 10.0)"})
	compareSuccessOrError(t, ctx, "vt.rtree_count", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT count(*) FROM boxes"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DROP TABLE boxes"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DROP TABLE boxes"})

	// Error agreement: unknown modules and misuse.
	compareErrors(t, ctx, "vt.error_unknown_module", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE bad USING nosuchmodule(x)"})
	compareErrors(t, ctx, "vt.error_drop_unknown", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "DROP TABLE nosuch_vt"})
}
