package conformance_test

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_CrashRecoveryInterop verifies that a torn WAL tail
// recovers to the last committed state and that a real SQLite process
// agrees on that state: CBS commits two rows, the WAL is truncated at the
// first commit boundary (crash), and both CBS and the reference read
// exactly the surviving row.
func TestReferenceTracer_CrashRecoveryInterop(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := reference.Build(ctx, referenceRunner); err != nil {
		t.Fatal(err)
	}
	cbsRunner := buildCBSRunner(t, ctx)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "crash.db")

	cbs, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	mustCall(t, ctx, cbs, protocol.Request{Op: "open", Path: dbPath, Mode: "rwc"})
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT)"})
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (1, 'alpha')"})
	firstEnd := walCommitFrameEnd(t, dbPath+"-wal")
	if firstEnd <= 0 {
		t.Fatal("no commit boundary found in WAL")
	}
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (2, 'beta')"})
	mustCall(t, ctx, cbs, protocol.Request{Op: "shutdown"})

	// Crash: the second commit's frames are torn away.
	if err := os.Truncate(dbPath+"-wal", firstEnd); err != nil {
		t.Fatal(err)
	}

	// CBS recovery sees only the first row.
	recovered, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	mustCall(t, ctx, recovered, protocol.Request{Op: "open", Path: dbPath, Mode: "rwc"})
	compareSuccess(t, "crash.cbs_recovered_state",
		mustCall(t, ctx, recovered, protocol.Request{Op: "query", SQL: "SELECT a, b FROM t"}),
		mustCall(t, ctx, recovered, protocol.Request{Op: "query", SQL: "SELECT a, b FROM t"}))
	if got := queryInt(t, ctx, recovered, "SELECT count(*) FROM t"); got != 1 {
		t.Fatalf("CBS recovered count=%d, want 1", got)
	}

	// The reference reads the same recovered file and agrees.
	ref, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer ref.Close()
	mustCall(t, ctx, ref, protocol.Request{Op: "open", Path: dbPath, Mode: "ro"})
	compareSuccess(t, "crash.ref_agrees",
		mustCall(t, ctx, recovered, protocol.Request{Op: "query", SQL: "SELECT a, b FROM t"}),
		mustCall(t, ctx, ref, protocol.Request{Op: "query", SQL: "SELECT a, b FROM t"}))
	if got := queryInt(t, ctx, ref, "SELECT count(*) FROM t"); got != 1 {
		t.Fatalf("reference recovered count=%d, want 1", got)
	}
}

// walCommitFrameEnd returns the byte offset just past the last frame that
// carries a commit marker (24-byte frame header + 4096-byte page), or -1.
func walCommitFrameEnd(t *testing.T, walPath string) int64 {
	t.Helper()
	data, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatal(err)
	}
	const (
		walHeader = 32
		frameSize = 24 + 4096
	)
	last := int64(-1)
	for off := walHeader; off+frameSize <= len(data); off += frameSize {
		commitSize := binary.BigEndian.Uint32(data[off+4 : off+8])
		if commitSize != 0 {
			last = int64(off + frameSize)
		}
	}
	return last
}
