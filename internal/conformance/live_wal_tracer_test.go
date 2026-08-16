package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_LiveWAL verifies that CBS and the reference SQLite
// process observe each other's committed WAL frames: a read-only connection
// opened before the writes must see later commits through live WAL refresh,
// in both directions.
func TestReferenceTracer_LiveWAL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := reference.Build(ctx, referenceRunner); err != nil {
		t.Fatal(err)
	}
	cbsRunner := buildCBSRunner(t, ctx)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.db")

	// Reference creates the database in WAL mode and commits a row.
	writer, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	mustCall(t, ctx, writer, protocol.Request{Op: "open", Path: dbPath, Mode: "rwc"})
	mustCall(t, ctx, writer, protocol.Request{Op: "exec", SQL: "PRAGMA journal_mode=WAL"})
	mustCall(t, ctx, writer, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(v INTEGER)"})
	mustCall(t, ctx, writer, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES(1)"})

	// CBS read-only reader opens BEFORE further writes and must observe
	// the reference's later commits through live WAL refresh.
	reader, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	mustCall(t, ctx, reader, protocol.Request{Op: "open", Path: dbPath, Mode: "ro"})
	compareSuccess(t, "live_wal.reference_to_cbs_initial",
		mustCall(t, ctx, writer, protocol.Request{Op: "query", SQL: "SELECT v FROM t ORDER BY v"}),
		mustCall(t, ctx, reader, protocol.Request{Op: "query", SQL: "SELECT v FROM t ORDER BY v"}))

	mustCall(t, ctx, writer, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES(2),(3)"})
	compareSuccess(t, "live_wal.reference_to_cbs_refresh",
		mustCall(t, ctx, writer, protocol.Request{Op: "query", SQL: "SELECT v FROM t ORDER BY v"}),
		mustCall(t, ctx, reader, protocol.Request{Op: "query", SQL: "SELECT v FROM t ORDER BY v"}))

	// Reverse direction, sequential handoff: the reference writer closes
	// (releasing its -shm), a CBS writer commits through its WAL, and a
	// fresh reference reader rebuilds the index from the WAL and sees the
	// CBS frames.
	mustCall(t, ctx, writer, protocol.Request{Op: "shutdown"})

	cbsWriter, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbsWriter.Close()
	mustCall(t, ctx, cbsWriter, protocol.Request{Op: "open", Path: dbPath, Mode: "rwc"})
	mustCall(t, ctx, cbsWriter, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES(4)"})
	// The writer sees its own committed frame through its WAL.
	mustCall(t, ctx, cbsWriter, protocol.Request{Op: "query", SQL: "SELECT v FROM t ORDER BY v"})
	// The long-lived CBS reader refreshes and sees the CBS writer's commit.
	compareSuccess(t, "live_wal.cbs_to_cbs_reader",
		mustCall(t, ctx, cbsWriter, protocol.Request{Op: "query", SQL: "SELECT v FROM t ORDER BY v"}),
		mustCall(t, ctx, reader, protocol.Request{Op: "query", SQL: "SELECT v FROM t ORDER BY v"}))

	// A fresh reference reader rebuilds the WAL index (no -shm after the
	// reference writer closed) and sees the CBS frames; a fresh CBS
	// read-only connection is the comparison baseline.
	freshCBS, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer freshCBS.Close()
	mustCall(t, ctx, freshCBS, protocol.Request{Op: "open", Path: dbPath, Mode: "ro"})
	refReader, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer refReader.Close()
	mustCall(t, ctx, refReader, protocol.Request{Op: "open", Path: dbPath, Mode: "ro"})
	compareSuccess(t, "live_wal.cbs_to_reference",
		mustCall(t, ctx, freshCBS, protocol.Request{Op: "query", SQL: "SELECT v FROM t ORDER BY v"}),
		mustCall(t, ctx, refReader, protocol.Request{Op: "query", SQL: "SELECT v FROM t ORDER BY v"}))
}
