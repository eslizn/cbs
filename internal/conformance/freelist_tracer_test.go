package conformance_test

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_FreelistAndSecureDelete verifies freelist behavior
// against real SQLite: DROP returns pages to the freelist, re-inserts
// reuse them, PRAGMA freelist_count/secure_delete agree, and both engines
// read each other's freelist state from the same file.
func TestReferenceTracer_FreelistAndSecureDelete(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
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

	// A fresh database has an empty freelist on both engines.
	compareSuccess(t, "freelist.initial",
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "PRAGMA freelist_count"}),
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "PRAGMA freelist_count"}))

	// Grow both databases identically, then drop: pages must land on the
	// freelist and page_count must not shrink.
	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT)"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	for _, request := range []protocol.Request{{Op: "exec", SQL: "INSERT INTO t VALUES (1, 'payload-payload-payload-payload'),(2, 'payload-payload-payload-payload'),(3, 'payload-payload-payload-payload'),(4, 'payload-payload-payload-payload'),(5, 'payload-payload-payload-payload')"}} {
		for i := 0; i < 40; i++ {
			mustCall(t, ctx, referenceClient, request)
			mustCall(t, ctx, cbsClient, request)
		}
	}
	compareSuccess(t, "freelist.after_inserts",
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "PRAGMA freelist_count"}),
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "PRAGMA freelist_count"}))
	refPagesBefore := queryInt(t, ctx, referenceClient, "PRAGMA page_count")
	cbsPagesBefore := queryInt(t, ctx, cbsClient, "PRAGMA page_count")

	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DROP TABLE t"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DROP TABLE t"})
	refFree := queryInt(t, ctx, referenceClient, "PRAGMA freelist_count")
	cbsFree := queryInt(t, ctx, cbsClient, "PRAGMA freelist_count")
	if refFree <= 0 {
		t.Fatalf("reference freelist_count must be > 0 after DROP, got %d", refFree)
	}
	if cbsFree <= 0 {
		t.Fatalf("CBS freelist_count must be > 0 after DROP, got %d", cbsFree)
	}
	if got := queryInt(t, ctx, referenceClient, "PRAGMA page_count"); got != refPagesBefore {
		t.Fatalf("reference page_count changed by DROP: before=%d after=%d", refPagesBefore, got)
	}
	if got := queryInt(t, ctx, cbsClient, "PRAGMA page_count"); got != cbsPagesBefore {
		t.Fatalf("CBS page_count changed by DROP: before=%d after=%d", cbsPagesBefore, got)
	}

	// Re-creating the same table consumes the freelist instead of growing
	// the file on both engines.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT)"})
	for _, request := range []protocol.Request{{Op: "exec", SQL: "INSERT INTO t VALUES (1, 'payload-payload-payload-payload'),(2, 'payload-payload-payload-payload'),(3, 'payload-payload-payload-payload'),(4, 'payload-payload-payload-payload'),(5, 'payload-payload-payload-payload')"}} {
		for i := 0; i < 40; i++ {
			mustCall(t, ctx, referenceClient, request)
			mustCall(t, ctx, cbsClient, request)
		}
	}
	if got := queryInt(t, ctx, referenceClient, "PRAGMA page_count"); got != refPagesBefore {
		t.Fatalf("reference page_count grew despite freelist: before=%d after=%d", refPagesBefore, got)
	}
	if got := queryInt(t, ctx, cbsClient, "PRAGMA page_count"); got != cbsPagesBefore {
		t.Fatalf("CBS page_count grew despite freelist: before=%d after=%d", cbsPagesBefore, got)
	}
	if got := queryInt(t, ctx, referenceClient, "PRAGMA freelist_count"); got >= refFree {
		t.Fatalf("reference freelist_count did not shrink on reuse: before=%d after=%d", refFree, got)
	}
	if got := queryInt(t, ctx, cbsClient, "PRAGMA freelist_count"); got >= cbsFree {
		t.Fatalf("CBS freelist_count did not shrink on reuse: before=%d after=%d", cbsFree, got)
	}
	compareSuccess(t, "freelist.after_reuse",
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "SELECT count(*) FROM t"}),
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "SELECT count(*) FROM t"}))

	// secure_delete: default, set, clear, fast, and lenient values agree.
	compareSuccess(t, "secure_delete.default",
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete"}),
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete"}))
	compareSuccess(t, "secure_delete.query_form_assignment",
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete=1"}),
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete=1"}))
	compareSuccess(t, "secure_delete.on",
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete"}),
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete"}))
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "PRAGMA secure_delete=0"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "PRAGMA secure_delete=0"})
	compareSuccess(t, "secure_delete.off",
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete"}),
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete"}))
	// FAST selects fast secure delete (2); unknown words silently mean off.
	compareSuccess(t, "secure_delete.fast",
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete=fast"}),
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete=fast"}))
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "PRAGMA secure_delete=banana"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "PRAGMA secure_delete=banana"})
	compareSuccess(t, "secure_delete.lenient_word",
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete"}),
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "PRAGMA secure_delete"}))

	// Dropping with secure_delete on still frees pages on both engines.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "PRAGMA secure_delete=1"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "PRAGMA secure_delete=1"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DROP TABLE t"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DROP TABLE t"})
	// Absolute freelist counts cannot be compared across engines: CBS
	// splits b-tree pages at the midpoint while SQLite uses its
	// quick-balance fast path, so identical SQL produces slightly
	// different page counts (see tasks.md task 29 notes). The freelist
	// mechanics themselves are verified per engine and through the
	// same-file interop checks below.
	if got := queryInt(t, ctx, referenceClient, "PRAGMA freelist_count"); got <= 0 {
		t.Fatalf("reference freelist_count must be > 0 after secure_delete DROP, got %d", got)
	}
	if got := queryInt(t, ctx, cbsClient, "PRAGMA freelist_count"); got <= 0 {
		t.Fatalf("CBS freelist_count must be > 0 after secure_delete DROP, got %d", got)
	}

	// Interop, CBS -> reference: CBS commits freelist changes through its
	// WAL; a fresh read-only reference process must observe them.
	cbsWriter, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbsWriter.Close()
	interop := filepath.Join(dir, "interop-cbs.db")
	mustCall(t, ctx, cbsWriter, protocol.Request{Op: "open", Path: interop, Mode: "rwc"})
	mustCall(t, ctx, cbsWriter, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(a INTEGER)"})
	for i := 0; i < 200; i++ {
		mustCall(t, ctx, cbsWriter, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (1)"})
	}
	mustCall(t, ctx, cbsWriter, protocol.Request{Op: "exec", SQL: "DROP TABLE t"})
	cbsFreeAfter := queryInt(t, ctx, cbsWriter, "PRAGMA freelist_count")
	if cbsFreeAfter <= 0 {
		t.Fatalf("CBS freelist_count must be > 0 after DROP, got %d", cbsFreeAfter)
	}
	mustCall(t, ctx, cbsWriter, protocol.Request{Op: "shutdown"})
	refReader, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer refReader.Close()
	mustCall(t, ctx, refReader, protocol.Request{Op: "open", Path: interop, Mode: "ro"})
	if got := queryInt(t, ctx, refReader, "PRAGMA freelist_count"); got != cbsFreeAfter {
		t.Fatalf("reference sees freelist_count=%d, CBS reported %d", got, cbsFreeAfter)
	}

	// Interop, reference -> CBS: a reference-created database with freed
	// pages is read correctly by a fresh CBS read-only connection.
	refWriter, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer refWriter.Close()
	interop2 := filepath.Join(dir, "interop-ref.db")
	mustCall(t, ctx, refWriter, protocol.Request{Op: "open", Path: interop2, Mode: "rwc"})
	mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(a INTEGER)"})
	for i := 0; i < 200; i++ {
		mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (1)"})
	}
	mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "DROP TABLE t"})
	refFreeAfter := queryInt(t, ctx, refWriter, "PRAGMA freelist_count")
	if refFreeAfter <= 0 {
		t.Fatalf("reference freelist_count must be > 0 after DROP, got %d", refFreeAfter)
	}
	mustCall(t, ctx, refWriter, protocol.Request{Op: "shutdown"})
	cbsReader, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbsReader.Close()
	mustCall(t, ctx, cbsReader, protocol.Request{Op: "open", Path: interop2, Mode: "ro"})
	if got := queryInt(t, ctx, cbsReader, "PRAGMA freelist_count"); got != refFreeAfter {
		t.Fatalf("CBS sees freelist_count=%d, reference reported %d", got, refFreeAfter)
	}
}

func queryInt(t *testing.T, ctx context.Context, client *protocol.Client, sql string) int64 {
	t.Helper()
	response := mustCall(t, ctx, client, protocol.Request{Op: "query", SQL: sql})
	if len(response.Rows) != 1 || len(response.Rows[0]) != 1 {
		t.Fatalf("%q: expected one integer row, got %#v", sql, response.Rows)
	}
	v := response.Rows[0][0]
	if v.Type != "integer" {
		t.Fatalf("%q: expected integer row, got %#v", sql, v)
	}
	n, err := strconv.ParseInt(v.Integer, 10, 64)
	if err != nil {
		t.Fatalf("%q: bad integer row %#v: %v", sql, v, err)
	}
	return n
}
