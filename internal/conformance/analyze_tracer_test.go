package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_AnalyzeReindex runs a battery of ANALYZE and
// REINDEX forms on both engines and requires identical results.
func TestReferenceTracer_AnalyzeReindex(t *testing.T) {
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
		{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT, c INTEGER)"},
		{Op: "exec", SQL: "CREATE TABLE u(x TEXT, y INTEGER)"},
		{Op: "exec", SQL: "CREATE INDEX idx_t_b ON t(b)"},
		{Op: "exec", SQL: "CREATE INDEX idx_t_cb ON t(c, b)"},
		{Op: "exec", SQL: "CREATE INDEX idx_t_expr ON t(lower(b))"},
		{Op: "exec", SQL: "CREATE UNIQUE INDEX idx_u_x ON u(x)"},
		{Op: "exec", SQL: "INSERT INTO t VALUES (1,'a',10),(2,'b',20),(3,'c',30),(4,'a',40),(5,'b',50),(6,'c',60),(7,'a',70)"},
		{Op: "exec", SQL: "INSERT INTO u VALUES ('p',1),('q',2),('r',3)"},
		{Op: "exec", SQL: "DELETE FROM t WHERE a = 4"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	// ANALYZE (all) creates sqlite_stat1 with rows for tables and indexes.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ANALYZE"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ANALYZE"})
	compareSuccessOrError(t, ctx, "anr.stat1_rows", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT tbl, idx FROM sqlite_stat1 ORDER BY tbl, idx"})
	compareSuccessOrError(t, ctx, "anr.stat1_schema", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT sql FROM sqlite_schema WHERE name = 'sqlite_stat1'"})
	compareSuccessOrError(t, ctx, "anr.stat1_nonempty", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT count(*) FROM sqlite_stat1 WHERE stat IS NOT NULL AND stat != ''"})
	// The planner still returns correct results with stats present.
	compareSuccessOrError(t, ctx, "anr.query_after", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT a, b FROM t WHERE b = 'a' ORDER BY a"})

	// ANALYZE <table> only touches that table's stats.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DELETE FROM sqlite_stat1"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DELETE FROM sqlite_stat1"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ANALYZE u"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ANALYZE u"})
	compareSuccessOrError(t, ctx, "anr.stat1_table_target", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT tbl, idx FROM sqlite_stat1 ORDER BY tbl, idx"})

	// ANALYZE <index> only touches that index.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DELETE FROM sqlite_stat1"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DELETE FROM sqlite_stat1"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ANALYZE idx_t_cb"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ANALYZE idx_t_cb"})
	compareSuccessOrError(t, ctx, "anr.stat1_index_target", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT tbl, idx FROM sqlite_stat1 ORDER BY tbl, idx"})

	// REINDEX (all) keeps queries correct.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "REINDEX"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "REINDEX"})
	compareSuccessOrError(t, ctx, "anr.reindex_all", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT a, b FROM t WHERE c = 30"})
	compareSuccessOrError(t, ctx, "anr.reindex_all2", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT x FROM u WHERE x = 'q'"})

	// REINDEX <table> and REINDEX <index>, including an expression index.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "REINDEX t"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "REINDEX t"})
	compareSuccessOrError(t, ctx, "anr.reindex_table", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT b FROM t WHERE b = 'c' ORDER BY a"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "REINDEX idx_u_x"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "REINDEX idx_u_x"})
	compareSuccessOrError(t, ctx, "anr.reindex_index", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT y FROM u WHERE x = 'r'"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "REINDEX idx_t_expr"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "REINDEX idx_t_expr"})
	compareSuccessOrError(t, ctx, "anr.reindex_expr_index", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT a FROM t WHERE lower(b) = 'b' ORDER BY a"})
	// ANALYZE covers the expression index too.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ANALYZE t"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ANALYZE t"})
	compareSuccessOrError(t, ctx, "anr.stat1_expr", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT idx FROM sqlite_stat1 WHERE tbl = 't' AND idx IS NOT NULL ORDER BY idx"})

	// A fresh ANALYZE after REINDEX still works.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ANALYZE"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ANALYZE"})
	compareSuccessOrError(t, ctx, "anr.stat1_after", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT tbl, idx FROM sqlite_stat1 ORDER BY tbl, idx"})

	// Error cases.
	compareErrors(t, ctx, "anr.error.reindex_nosuch", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "REINDEX nosuch"})
	compareErrors(t, ctx, "anr.error.analyze_nosuch", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "ANALYZE nosuch"})
}
