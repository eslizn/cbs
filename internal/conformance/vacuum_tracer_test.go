package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_Vacuum runs a battery of VACUUM and VACUUM INTO
// forms on both engines and requires identical results.
func TestReferenceTracer_Vacuum(t *testing.T) {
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
	refDB := filepath.Join(dir, "reference.db")
	cbsDB := filepath.Join(dir, "cbs.db")
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: refDB, Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: cbsDB, Mode: "rwc"})

	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"},
		{Op: "exec", SQL: "CREATE TABLE u(x TEXT, y INTEGER)"},
		{Op: "exec", SQL: "CREATE INDEX idx_t_b ON t(b)"},
		{Op: "exec", SQL: "CREATE VIEW v AS SELECT a, b FROM t"},
		{Op: "exec", SQL: "INSERT INTO t VALUES (1,'one',1.5),(2,'two',2.5),(3,'three',3.5),(4,'four',4.5)"},
		{Op: "exec", SQL: "INSERT INTO u VALUES ('a',1),('b',2),('c',3)"},
		{Op: "exec", SQL: "DELETE FROM t WHERE a IN (2, 4)"},
		{Op: "exec", SQL: "PRAGMA user_version = 7"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	cases := []struct {
		id  string
		sql string
	}{
		{id: "data_before", sql: "SELECT a, b, c FROM t ORDER BY a"},
		{id: "page_count_before", sql: "PRAGMA page_count"},
		{id: "freelist_before", sql: "PRAGMA freelist_count"},
	}
	for _, c := range cases {
		compareSuccessOrError(t, ctx, "vacuum."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}

	// VACUUM INTO: rebuild into a fresh file, then compare its contents.
	refOut := filepath.Join(dir, "reference-out.db")
	cbsOut := filepath.Join(dir, "cbs-out.db")
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "VACUUM INTO '" + refOut + "'"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "VACUUM INTO '" + cbsOut + "'"})
	// Open the outputs and compare.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: refOut, Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: cbsOut, Mode: "rwc"})
	for _, c := range []struct {
		id  string
		sql string
	}{
		{id: "into.t", sql: "SELECT a, b, c FROM t ORDER BY a"},
		{id: "into.u", sql: "SELECT x, y FROM u ORDER BY y"},
		{id: "into.index", sql: "SELECT * FROM t WHERE b = 'three'"},
		{id: "into.view", sql: "SELECT * FROM v ORDER BY a"},
		{id: "into.user_version", sql: "PRAGMA user_version"},
		{id: "into.page_count", sql: "PRAGMA page_count"},
		{id: "into.freelist", sql: "PRAGMA freelist_count"},
		{id: "into.integrity", sql: "PRAGMA integrity_check"},
	} {
		compareSuccessOrError(t, ctx, "vacuum."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}

	// Back to the originals for the in-place VACUUM.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: refDB, Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: cbsDB, Mode: "rwc"})

	// In-place VACUUM compacts the database.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "VACUUM"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "VACUUM"})
	for _, c := range []struct {
		id  string
		sql string
	}{
		{id: "after.t", sql: "SELECT a, b, c FROM t ORDER BY a"},
		{id: "after.u", sql: "SELECT x, y FROM u ORDER BY y"},
		{id: "after.index", sql: "SELECT * FROM t WHERE b = 'three'"},
		{id: "after.view", sql: "SELECT * FROM v ORDER BY a"},
		{id: "after.user_version", sql: "PRAGMA user_version"},
		{id: "after.page_count", sql: "PRAGMA page_count"},
		{id: "after.freelist", sql: "PRAGMA freelist_count"},
		{id: "after.integrity", sql: "PRAGMA integrity_check"},
	} {
		compareSuccessOrError(t, ctx, "vacuum."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}

	// The rebuilt database still accepts writes.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (5,'five',5.5)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (5,'five',5.5)"})
	compareSuccessOrError(t, ctx, "vacuum.after.write_read", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT a, b FROM t WHERE a = 5"})

	// Error cases.
	compareErrors(t, ctx, "vacuum.error.into_exists", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "VACUUM INTO '" + refOut + "'"})
	compareErrors(t, ctx, "vacuum.error.into_missing_dir", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "VACUUM INTO '" + filepath.Join(dir, "nosuchdir", "x.db") + "'"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "BEGIN"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "BEGIN"})
	compareErrors(t, ctx, "vacuum.error.in_tx", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "VACUUM"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "COMMIT"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "COMMIT"})
}
