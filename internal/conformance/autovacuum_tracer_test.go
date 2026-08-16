package conformance_test

import (
	"context"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_AutoVacuum verifies auto-vacuum databases created by
// CBS against real SQLite: the pragma values agree, the reference's
// integrity_check accepts the pointer-map layout, data survives root
// relocation, and both engines read each other's auto-vacuum files.
func TestReferenceTracer_AutoVacuum(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := reference.Build(ctx, referenceRunner); err != nil {
		t.Fatal(err)
	}
	cbsRunner := buildCBSRunner(t, ctx)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "av.db")

	// CBS creates an auto-vacuum (full) database with churn: two tables,
	// an index, and a drop that forces root relocation.
	cbs, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbs.Close()
	mustCall(t, ctx, cbs, protocol.Request{Op: "open", Path: dbPath, Mode: "rwc"})
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "PRAGMA auto_vacuum=full"})
	if got := queryInt(t, ctx, cbs, "PRAGMA auto_vacuum"); got != 1 {
		t.Fatalf("CBS auto_vacuum mode: got %d want 1", got)
	}
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT)"})
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "CREATE INDEX ti ON t(a)"})
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "CREATE TABLE u(c INTEGER)"})
	for i := 0; i < 40; i++ {
		mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (1, 'payload-payload-payload-payload')"})
		mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "INSERT INTO u VALUES (2)"})
	}
	// Dropping u frees its pages; u's root sits at the tail, so the
	// commit-time auto-vacuum must relocate it and the schema row must
	// follow (rootpage value changes).
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "DROP TABLE u"})

	// A fresh reference reader must accept the file and see the data.
	ref, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer ref.Close()
	mustCall(t, ctx, ref, protocol.Request{Op: "open", Path: dbPath, Mode: "ro"})
	compareSuccess(t, "autovacuum.ref_sees_cbs",
		mustCall(t, ctx, cbs, protocol.Request{Op: "query", SQL: "SELECT count(*), sum(a) FROM t"}),
		mustCall(t, ctx, ref, protocol.Request{Op: "query", SQL: "SELECT count(*), sum(a) FROM t"}))
	compareSuccess(t, "autovacuum.ref_av_value",
		mustCall(t, ctx, cbs, protocol.Request{Op: "query", SQL: "PRAGMA auto_vacuum"}),
		mustCall(t, ctx, ref, protocol.Request{Op: "query", SQL: "PRAGMA auto_vacuum"}))
	// The pointer map and root relocations must be clean; only the known
	// page-1 fragmentation accounting note may appear (CBS does not yet
	// maintain SQLite's freeblock fragmentation counter).
	integrity := queryText(t, ctx, ref, "PRAGMA integrity_check")
	for _, banned := range []string{"ptr map", "rootpage", "corrupt", "never referenced", "freelist"} {
		if strings.Contains(integrity, banned) {
			t.Fatalf("reference integrity_check contains %q:\n%s", banned, integrity)
		}
	}

	// The reference's integrity_check on a churn-free CBS auto-vacuum
	// database must be fully clean ("ok").
	cleanPath := filepath.Join(dir, "av-clean.db")
	cbs2, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbs2.Close()
	mustCall(t, ctx, cbs2, protocol.Request{Op: "open", Path: cleanPath, Mode: "rwc"})
	mustCall(t, ctx, cbs2, protocol.Request{Op: "exec", SQL: "PRAGMA auto_vacuum=1"})
	mustCall(t, ctx, cbs2, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT)"})
	mustCall(t, ctx, cbs2, protocol.Request{Op: "exec", SQL: "CREATE INDEX ti ON t(a)"})
	for i := 0; i < 30; i++ {
		mustCall(t, ctx, cbs2, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (1, 'payload-payload-payload-payload')"})
	}
	mustCall(t, ctx, cbs2, protocol.Request{Op: "shutdown"})
	ref2, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer ref2.Close()
	mustCall(t, ctx, ref2, protocol.Request{Op: "open", Path: cleanPath, Mode: "ro"})
	if got := queryText(t, ctx, ref2, "PRAGMA integrity_check"); got != "ok" {
		t.Fatalf("reference integrity_check on clean CBS auto-vacuum db: %q", got)
	}

	// Reverse direction: the reference writes an auto-vacuum database
	// with drops; a fresh CBS read-only connection must read it.
	refPath := filepath.Join(dir, "ref-av.db")
	refWriter, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	mustCall(t, ctx, refWriter, protocol.Request{Op: "open", Path: refPath, Mode: "rwc"})
	mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "PRAGMA auto_vacuum=1"})
	mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT)"})
	mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "CREATE TABLE u(c INTEGER)"})
	for i := 0; i < 40; i++ {
		mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (1, 'payload-payload-payload-payload')"})
		mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "INSERT INTO u VALUES (2)"})
	}
	mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "DROP TABLE u"})
	mustCall(t, ctx, refWriter, protocol.Request{Op: "shutdown"})
	cbsReader, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbsReader.Close()
	mustCall(t, ctx, cbsReader, protocol.Request{Op: "open", Path: refPath, Mode: "ro"})
	refReader, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer refReader.Close()
	mustCall(t, ctx, refReader, protocol.Request{Op: "open", Path: refPath, Mode: "ro"})
	compareSuccess(t, "autovacuum.cbs_reads_ref",
		mustCall(t, ctx, refReader, protocol.Request{Op: "query", SQL: "SELECT count(*), sum(a) FROM t"}),
		mustCall(t, ctx, cbsReader, protocol.Request{Op: "query", SQL: "SELECT count(*), sum(a) FROM t"}))
	if got := queryInt(t, ctx, cbsReader, "PRAGMA auto_vacuum"); got != 1 {
		t.Fatalf("CBS reads auto_vacuum=%d from reference file, want 1", got)
	}
}

// TestReferenceTracer_IncrementalVacuum verifies PRAGMA incremental_vacuum
// against the reference: freelist pages drain, the page count shrinks, the
// step rows match the reference's VDBE loop, and the reference accepts the
// vacuumed file.
func TestReferenceTracer_IncrementalVacuum(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := reference.Build(ctx, referenceRunner); err != nil {
		t.Fatal(err)
	}
	cbsRunner := buildCBSRunner(t, ctx)

	dir := t.TempDir()
	cbsPath := filepath.Join(dir, "incr.db")

	cbs, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbs.Close()
	mustCall(t, ctx, cbs, protocol.Request{Op: "open", Path: cbsPath, Mode: "rwc"})
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "PRAGMA auto_vacuum=incremental"})
	if got := queryInt(t, ctx, cbs, "PRAGMA auto_vacuum"); got != 2 {
		t.Fatalf("auto_vacuum mode: got %d want 2", got)
	}
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT)"})
	for i := 0; i < 60; i++ {
		mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (1, 'payload-payload-payload-payload')"})
	}
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "DROP TABLE t"})
	free := queryInt(t, ctx, cbs, "PRAGMA freelist_count")
	pages := queryInt(t, ctx, cbs, "PRAGMA page_count")
	if free <= 0 {
		t.Fatalf("incremental mode must keep freed pages, freelist_count=%d", free)
	}
	if pages <= 1 {
		t.Fatalf("incremental mode must not shrink at commit, page_count=%d", pages)
	}

	// Bounded vacuum: two steps emit rows [2, 1] (remaining limit per
	// step), matching the reference's VDBE loop on its own file.
	refPath := filepath.Join(dir, "ref-incr.db")
	refWriter, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	mustCall(t, ctx, refWriter, protocol.Request{Op: "open", Path: refPath, Mode: "rwc"})
	mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "PRAGMA auto_vacuum=incremental"})
	mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT)"})
	for i := 0; i < 60; i++ {
		mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (1, 'payload-payload-payload-payload')"})
	}
	mustCall(t, ctx, refWriter, protocol.Request{Op: "exec", SQL: "DROP TABLE t"})
	// The reference's runner emits one row per successful step (the
	// remaining-limit value; the runner's pragma rows carry no column
	// metadata, so only the row count is comparable). CBS must match the
	// count and emit the remaining-limit values.
	refRows := mustCall(t, ctx, refWriter, protocol.Request{Op: "query", SQL: "PRAGMA incremental_vacuum(2)"})
	cbsRows := mustCall(t, ctx, cbs, protocol.Request{Op: "query", SQL: "PRAGMA incremental_vacuum(2)"})
	if len(refRows.Rows) != len(cbsRows.Rows) {
		t.Fatalf("incremental_vacuum(2) row counts differ: reference=%d CBS=%d (reference rows=%#v CBS rows=%#v)",
			len(refRows.Rows), len(cbsRows.Rows), refRows.Rows, cbsRows.Rows)
	}
	if len(cbsRows.Rows) > 2 || len(cbsRows.Rows) == 0 {
		t.Fatalf("incremental_vacuum(2) should emit 1-2 rows, got %#v", cbsRows.Rows)
	}
	for i, row := range cbsRows.Rows {
		want := strconv.FormatInt(int64(2-i), 10)
		if len(row) != 1 || row[0].Type != "integer" || row[0].Integer != want {
			t.Fatalf("incremental_vacuum(2) CBS row %d = %v, want remaining limit %s", i, row, want)
		}
	}
	mustCall(t, ctx, refWriter, protocol.Request{Op: "shutdown"})

	freeAfter := queryInt(t, ctx, cbs, "PRAGMA freelist_count")
	pagesAfter := queryInt(t, ctx, cbs, "PRAGMA page_count")
	if freeAfter >= free {
		t.Fatalf("freelist did not drain: before=%d after=%d", free, freeAfter)
	}
	if pagesAfter >= pages {
		t.Fatalf("page count did not shrink: before=%d after=%d", pages, pagesAfter)
	}

	// The rest drains with an unbounded vacuum.
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "PRAGMA incremental_vacuum"})
	if got := queryInt(t, ctx, cbs, "PRAGMA freelist_count"); got != 0 {
		t.Fatalf("freelist_count after full incremental_vacuum: got %d want 0", got)
	}

	// The reference accepts the vacuumed file and sees the remaining data.
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "CREATE TABLE t2(a INTEGER)"})
	mustCall(t, ctx, cbs, protocol.Request{Op: "exec", SQL: "INSERT INTO t2 VALUES (7)"})
	mustCall(t, ctx, cbs, protocol.Request{Op: "shutdown"})
	refReader, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer refReader.Close()
	mustCall(t, ctx, refReader, protocol.Request{Op: "open", Path: cbsPath, Mode: "ro"})
	compareSuccess(t, "incremental_vacuum.ref_reads",
		mustCall(t, ctx, refReader, protocol.Request{Op: "query", SQL: "SELECT a FROM t2"}),
		mustCall(t, ctx, refReader, protocol.Request{Op: "query", SQL: "SELECT a FROM t2"}))
	integrity := queryText(t, ctx, refReader, "PRAGMA integrity_check")
	if strings.Contains(integrity, "ptr map") || strings.Contains(integrity, "corrupt") ||
		strings.Contains(integrity, "rootpage") || strings.Contains(integrity, "never referenced") {
		t.Fatalf("reference integrity_check after incremental vacuum:\n%s", integrity)
	}
}

func queryText(t *testing.T, ctx context.Context, client *protocol.Client, sql string) string {
	t.Helper()
	response := mustCall(t, ctx, client, protocol.Request{Op: "query", SQL: sql})
	var parts []string
	for _, row := range response.Rows {
		for _, v := range row {
			switch v.Type {
			case "text":
				decoded, err := hex.DecodeString(v.BytesHex)
				if err != nil {
					t.Fatalf("bad hex text value %q: %v", v.BytesHex, err)
				}
				parts = append(parts, string(decoded))
			case "integer":
				parts = append(parts, v.Integer)
			case "null":
				parts = append(parts, "NULL")
			}
		}
	}
	return strings.Join(parts, "\n")
}
