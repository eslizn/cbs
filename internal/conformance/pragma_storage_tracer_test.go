package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_PragmaStorage runs a battery of storage, WAL and
// integrity pragmas on both engines and requires identical results.
func TestReferenceTracer_PragmaStorage(t *testing.T) {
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
		{Op: "exec", SQL: "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"},
		{Op: "exec", SQL: "INSERT INTO t VALUES (1,'one'),(2,'two'),(3,'three')"},
		{Op: "exec", SQL: "DELETE FROM t WHERE a = 2"},
		{Op: "exec", SQL: "CREATE INDEX idx_t_b ON t(b)"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	cases := []struct {
		id  string
		sql string
	}{
		// --- defaults / reads ---
		{id: "defaults.journal_mode", sql: "PRAGMA journal_mode"},
		{id: "defaults.synchronous", sql: "PRAGMA synchronous"},
		{id: "defaults.locking_mode", sql: "PRAGMA locking_mode"},
		{id: "defaults.cache_size", sql: "PRAGMA cache_size"},
		{id: "defaults.secure_delete", sql: "PRAGMA secure_delete"},
		{id: "defaults.auto_vacuum", sql: "PRAGMA auto_vacuum"},
		{id: "defaults.freelist_count", sql: "PRAGMA freelist_count"},
		{id: "defaults.page_size", sql: "PRAGMA page_size"},
		{id: "defaults.user_version", sql: "PRAGMA user_version"},

		// --- sets ---
		{id: "set.synchronous_off", sql: "PRAGMA synchronous = OFF"},
		{id: "set.synchronous_read", sql: "PRAGMA synchronous"},
		{id: "set.synchronous_full", sql: "PRAGMA synchronous = FULL"},
		{id: "set.synchronous_read2", sql: "PRAGMA synchronous"},
		{id: "set.synchronous_normal", sql: "PRAGMA synchronous = NORMAL"},
		{id: "set.cache_size", sql: "PRAGMA cache_size = -2048"},
		{id: "set.cache_size_read", sql: "PRAGMA cache_size"},
		{id: "set.cache_size2", sql: "PRAGMA cache_size = 5000"},
		{id: "set.cache_size_read2", sql: "PRAGMA cache_size"},
		{id: "set.secure_delete_fast", sql: "PRAGMA secure_delete = FAST"},
		{id: "set.secure_delete_read", sql: "PRAGMA secure_delete"},
		{id: "set.secure_delete_off", sql: "PRAGMA secure_delete = OFF"},
		{id: "set.secure_delete_read2", sql: "PRAGMA secure_delete"},
		{id: "set.user_version", sql: "PRAGMA user_version = 42"},
		{id: "set.user_version_read", sql: "PRAGMA user_version"},
		{id: "set.application_id", sql: "PRAGMA application_id = 0x1234"},
		{id: "set.application_id_read", sql: "PRAGMA application_id"},

		// --- journal_mode changes ---
		{id: "set.journal_memory", sql: "PRAGMA journal_mode = MEMORY"},
		{id: "set.journal_memory_read", sql: "PRAGMA journal_mode"},
		{id: "set.journal_delete", sql: "PRAGMA journal_mode = DELETE"},
		{id: "set.journal_delete_read", sql: "PRAGMA journal_mode"},
		{id: "set.journal_truncate", sql: "PRAGMA journal_mode = TRUNCATE"},
		{id: "set.journal_truncate_read", sql: "PRAGMA journal_mode"},
		{id: "set.journal_persist", sql: "PRAGMA journal_mode = PERSIST"},
		{id: "set.journal_persist_read", sql: "PRAGMA journal_mode"},
		{id: "set.journal_off", sql: "PRAGMA journal_mode = OFF"},
		{id: "set.journal_off_read", sql: "PRAGMA journal_mode"},
		{id: "set.journal_wal", sql: "PRAGMA journal_mode = WAL"},
		{id: "set.journal_wal_read", sql: "PRAGMA journal_mode"},
		{id: "set.journal_back_delete", sql: "PRAGMA journal_mode = DELETE"},

		// --- locking_mode ---
		{id: "set.locking_exclusive", sql: "PRAGMA locking_mode = EXCLUSIVE"},
		{id: "set.locking_exclusive_read", sql: "PRAGMA locking_mode"},
		{id: "set.locking_normal", sql: "PRAGMA locking_mode = NORMAL"},
		{id: "set.locking_normal_read", sql: "PRAGMA locking_mode"},

		// --- integrity checks ---
		{id: "integrity_check", sql: "PRAGMA integrity_check"},
		{id: "integrity_check_n", sql: "PRAGMA integrity_check(2)"},
		{id: "quick_check", sql: "PRAGMA quick_check"},
		{id: "foreign_key_check", sql: "PRAGMA foreign_key_check"},

		// --- WAL checkpoint ---
		{id: "wal_checkpoint", sql: "PRAGMA wal_checkpoint"},
		{id: "wal_checkpoint_full", sql: "PRAGMA wal_checkpoint(FULL)"},
		{id: "wal_checkpoint_restart", sql: "PRAGMA wal_checkpoint(RESTART)"},
		{id: "wal_checkpoint_truncate", sql: "PRAGMA wal_checkpoint(TRUNCATE)"},

		// --- data still intact ---
		{id: "data_check", sql: "SELECT a, b FROM t ORDER BY a"},
	}
	for _, c := range cases {
		compareSuccessOrError(t, ctx, "pgstor."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}
}
