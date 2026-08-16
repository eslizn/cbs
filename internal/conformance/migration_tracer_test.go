package conformance_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_MigrationBidirectionalIntegrity is the release-level
// handoff suite: each engine creates a database, the other engine reopens it,
// performs a write, and the first engine reads the result after a fresh open.
// Every handoff also runs integrity_check so a successful SQL query cannot
// hide an incompatible on-disk layout.
func TestReferenceTracer_MigrationBidirectionalIntegrity(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := reference.Build(ctx, referenceRunner); err != nil {
		t.Fatal(err)
	}
	cbsRunner := buildCBSRunner(t, ctx)
	dir := t.TempDir()

	ref, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer ref.Close()
	cbs, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbs.Close()

	// Reference -> CBS -> reference.
	referencePath := filepath.Join(dir, "reference-created.db")
	mustCall(t, ctx, ref, protocol.Request{Op: "open", Path: referencePath, Mode: "rwc"})
	for _, sql := range []string{
		"PRAGMA journal_mode=DELETE",
		"CREATE TABLE t(id INTEGER PRIMARY KEY, name TEXT NOT NULL, score REAL)",
		"CREATE INDEX t_name ON t(name)",
		"INSERT INTO t VALUES(1,'one',1.5),(2,'two',2.5)",
	} {
		mustCall(t, ctx, ref, protocol.Request{Op: "exec", SQL: sql})
	}
	refInitialRows := mustCall(t, ctx, ref, protocol.Request{Op: "query", SQL: "SELECT id,name,score FROM t ORDER BY id"})
	refInitialIntegrity := mustCall(t, ctx, ref, protocol.Request{Op: "query", SQL: "PRAGMA integrity_check"})
	mustCall(t, ctx, ref, protocol.Request{Op: "shutdown"})

	mustCall(t, ctx, cbs, protocol.Request{Op: "open", Path: referencePath, Mode: "rwc"})
	compareSuccess(t, "migration.reference_to_cbs.initial",
		refInitialRows,
		mustCall(t, ctx, cbs, protocol.Request{Op: "query", SQL: "SELECT id,name,score FROM t ORDER BY id"}))
	assertIntegrity(t, "migration.reference_to_cbs.reference_initial", refInitialIntegrity)
	assertIntegrity(t, "migration.reference_to_cbs.cbs_initial", mustCall(t, ctx, cbs, protocol.Request{Op: "query", SQL: "PRAGMA integrity_check"}))
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "UPDATE t SET score=score+10 WHERE id=2"})
	cbsFinalRows := mustCall(t, ctx, cbs, protocol.Request{Op: "query", SQL: "SELECT id,name,score FROM t ORDER BY id"})
	cbsFinalIntegrity := mustCall(t, ctx, cbs, protocol.Request{Op: "query", SQL: "PRAGMA integrity_check"})
	mustCall(t, ctx, cbs, protocol.Request{Op: "shutdown"})

	ref, err = protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer ref.Close()
	mustCall(t, ctx, ref, protocol.Request{Op: "open", Path: referencePath, Mode: "ro"})
	compareSuccess(t, "migration.cbs_to_reference.final",
		cbsFinalRows,
		mustCall(t, ctx, ref, protocol.Request{Op: "query", SQL: "SELECT id,name,score FROM t ORDER BY id"}))
	assertIntegrity(t, "migration.cbs_to_reference.cbs_final", cbsFinalIntegrity)
	assertIntegrity(t, "migration.cbs_to_reference.reference_final", mustCall(t, ctx, ref, protocol.Request{Op: "query", SQL: "PRAGMA integrity_check"}))

	// CBS -> reference -> CBS.
	cbsPath := filepath.Join(dir, "cbs-created.db")
	cbs, err = protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbs.Close()
	mustCall(t, ctx, cbs, protocol.Request{Op: "open", Path: cbsPath, Mode: "rwc"})
	for _, sql := range []string{
		"CREATE TABLE t(id INTEGER PRIMARY KEY, name TEXT, score REAL)",
		"CREATE INDEX t_name ON t(name)",
		"INSERT INTO t VALUES(1,'one',1.5),(2,'two',2.5)",
	} {
		mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: sql})
	}
	cbsCreatedRows := mustCall(t, ctx, cbs, protocol.Request{Op: "query", SQL: "SELECT id,name,score FROM t ORDER BY id"})
	cbsCreatedIntegrity := mustCall(t, ctx, cbs, protocol.Request{Op: "query", SQL: "PRAGMA integrity_check"})
	mustCall(t, ctx, cbs, protocol.Request{Op: "shutdown"})

	mustCall(t, ctx, ref, protocol.Request{Op: "open", Path: cbsPath, Mode: "rwc"})
	compareSuccess(t, "migration.cbs_to_reference.initial", cbsCreatedRows,
		mustCall(t, ctx, ref, protocol.Request{Op: "query", SQL: "SELECT id,name,score FROM t ORDER BY id"}))
	assertIntegrity(t, "migration.cbs_to_reference.cbs_initial", cbsCreatedIntegrity)
	assertIntegrity(t, "migration.cbs_to_reference.reference_initial", mustCall(t, ctx, ref, protocol.Request{Op: "query", SQL: "PRAGMA integrity_check"}))
	mustCall(t, ctx, ref, protocol.Request{Op: "exec", SQL: "UPDATE t SET name='changed' WHERE id=1"})
	refFinalRows := mustCall(t, ctx, ref, protocol.Request{Op: "query", SQL: "SELECT id,name,score FROM t ORDER BY id"})
	refFinalIntegrity := mustCall(t, ctx, ref, protocol.Request{Op: "query", SQL: "PRAGMA integrity_check"})
	mustCall(t, ctx, ref, protocol.Request{Op: "shutdown"})

	cbs, err = protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbs.Close()
	mustCall(t, ctx, cbs, protocol.Request{Op: "open", Path: cbsPath, Mode: "ro"})
	compareSuccess(t, "migration.reference_to_cbs.final",
		refFinalRows,
		mustCall(t, ctx, cbs, protocol.Request{Op: "query", SQL: "SELECT id,name,score FROM t ORDER BY id"}))
	assertIntegrity(t, "migration.reference_to_cbs.reference_final", refFinalIntegrity)
	assertIntegrity(t, "migration.reference_to_cbs.cbs_final", mustCall(t, ctx, cbs, protocol.Request{Op: "query", SQL: "PRAGMA integrity_check"}))
}

func assertIntegrity(t *testing.T, caseID string, response protocol.Response) {
	t.Helper()
	if !response.OK || len(response.Rows) != 1 || len(response.Rows[0]) != 1 {
		t.Fatalf("%s integrity_check response invalid: %#v", caseID, response)
	}
	value, err := response.Rows[0][0].Bytes()
	if err != nil {
		t.Fatalf("%s integrity_check value: %v", caseID, err)
	}
	result := string(value)
	if result == "ok" || strings.Contains(result, "Fragmentation of") {
		return
	}
	t.Fatalf("%s integrity_check reported corruption: %q", caseID, result)
}
