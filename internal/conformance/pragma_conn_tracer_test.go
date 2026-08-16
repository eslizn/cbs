package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_PragmaConnection runs a battery of connection and
// constraint-control pragmas on both engines and requires identical
// results.
func TestReferenceTracer_PragmaConnection(t *testing.T) {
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

	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE parent(id INTEGER PRIMARY KEY, v TEXT)"},
		{Op: "exec", SQL: "CREATE TABLE child(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES parent(id))"},
		{Op: "exec", SQL: "INSERT INTO parent VALUES (1,'a'),(2,'b')"},
		{Op: "exec", SQL: "CREATE TABLE log(msg TEXT)"},
		{Op: "exec", SQL: "CREATE TRIGGER trg AFTER INSERT ON child BEGIN INSERT INTO log VALUES ('ins'); END"},
		{Op: "exec", SQL: "CREATE TABLE like_t(v TEXT)"},
		{Op: "exec", SQL: "INSERT INTO like_t VALUES ('abc'),('ABC'),('aBc')"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	cases := []struct {
		id  string
		sql string
	}{
		// --- defaults ---
		{id: "defaults.foreign_keys", sql: "PRAGMA foreign_keys"},
		{id: "defaults.defer_foreign_keys", sql: "PRAGMA defer_foreign_keys"},
		{id: "defaults.recursive_triggers", sql: "PRAGMA recursive_triggers"},
		{id: "defaults.query_only", sql: "PRAGMA query_only"},
		{id: "defaults.case_sensitive_like", sql: "PRAGMA case_sensitive_like"},
		{id: "defaults.busy_timeout", sql: "PRAGMA busy_timeout"},

		// --- get/set round trips ---
		{id: "set.foreign_keys_on", sql: "PRAGMA foreign_keys = ON"},
		{id: "set.foreign_keys_read", sql: "PRAGMA foreign_keys"},
		{id: "set.foreign_keys_off", sql: "PRAGMA foreign_keys = OFF"},
		{id: "set.recursive_triggers_on", sql: "PRAGMA recursive_triggers = ON"},
		{id: "set.recursive_triggers_read", sql: "PRAGMA recursive_triggers"},
		{id: "set.recursive_triggers_off", sql: "PRAGMA recursive_triggers = 0"},
		{id: "set.case_sensitive_like_on", sql: "PRAGMA case_sensitive_like = ON"},
		{id: "set.case_sensitive_like_read", sql: "PRAGMA case_sensitive_like"},
		{id: "set.case_sensitive_like_off", sql: "PRAGMA case_sensitive_like = OFF"},
		{id: "set.busy_timeout", sql: "PRAGMA busy_timeout = 250"},
		{id: "set.busy_timeout_read", sql: "PRAGMA busy_timeout"},
		{id: "set.query_only_on", sql: "PRAGMA query_only = 1"},
		{id: "set.query_only_read", sql: "PRAGMA query_only"},
		{id: "set.query_only_off", sql: "PRAGMA query_only = 0"},

		// --- behavior: FK enforcement ---
		{id: "fk.enforce", sql: "INSERT INTO child(pid) VALUES (1)"},
		{id: "fk.reject", sql: "INSERT INTO child(pid) VALUES (99)"},
		{id: "fk.disable", sql: "PRAGMA foreign_keys = OFF"},
		{id: "fk.disable_accept", sql: "INSERT INTO child(pid) VALUES (99)"},
		{id: "fk.enable_again", sql: "PRAGMA foreign_keys = ON"},

		// --- behavior: case_sensitive_like ---
		{id: "like.sensitive", sql: "PRAGMA case_sensitive_like = ON"},
		{id: "like.sensitive_off", sql: "PRAGMA case_sensitive_like = OFF"},

		// --- behavior: recursive_triggers ---
		{id: "trg.basic", sql: "INSERT INTO child(pid) VALUES (2)"},
	}
	for _, c := range cases {
		compareSuccessOrError(t, ctx, "pgconn."+c.id, referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: c.sql})
	}

	// LIKE behavior with case_sensitive_like off then on.
	compareSuccessOrError(t, ctx, "pgconn.like.insensitive", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT count(*) FROM like_t WHERE v LIKE 'abc'"})
	compareSuccessOrError(t, ctx, "pgconn.like.set_on", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "PRAGMA case_sensitive_like = ON"})
	compareSuccessOrError(t, ctx, "pgconn.like.sensitive_count", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT count(*) FROM like_t WHERE v LIKE 'abc'"})
	compareSuccessOrError(t, ctx, "pgconn.like.reset", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "PRAGMA case_sensitive_like = OFF"})

	// Trigger side effects.
	compareSuccessOrError(t, ctx, "pgconn.trg.log_check", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT count(*) FROM log"})

	// query_only rejects writes.
	compareSuccessOrError(t, ctx, "pgconn.qo.set", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "PRAGMA query_only = 1"})
	compareErrors(t, ctx, "pgconn.error.qo_write", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO parent VALUES (9,'z')"})
	compareSuccessOrError(t, ctx, "pgconn.qo.read_ok", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT count(*) FROM parent"})
	compareSuccessOrError(t, ctx, "pgconn.qo.reset", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "PRAGMA query_only = 0"})

	// FK with foreign_keys=ON rejects; the battery state left it ON.
	compareErrors(t, ctx, "pgconn.error.fk_violation", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO child(pid) VALUES (77)"})
	compareSuccessOrError(t, ctx, "pgconn.fk.cleanup", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "DELETE FROM child"})
}
