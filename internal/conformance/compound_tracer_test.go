package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_CompoundCte runs a battery of compound SELECT
// (UNION/INTERSECT/EXCEPT chains with ORDER BY/LIMIT) and CTE forms on
// both engines and requires identical results, including error codes for
// malformed compounds.
func TestReferenceTracer_CompoundCte(t *testing.T) {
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
		{Op: "exec", SQL: "CREATE TABLE t1(k INTEGER, v TEXT)"},
		{Op: "exec", SQL: "CREATE TABLE t2(k INTEGER, v TEXT)"},
		{Op: "exec", SQL: "INSERT INTO t1 VALUES (1,'one'),(2,'two'),(3,'three'),(3,'three'),(NULL,'nul')"},
		{Op: "exec", SQL: "INSERT INTO t2 VALUES (2,'two'),(3,'THREE'),(4,'four'),(NULL,'nul')"},
		{Op: "exec", SQL: "CREATE TABLE emp(id INTEGER, name TEXT, mgr INTEGER)"},
		{Op: "exec", SQL: "INSERT INTO emp VALUES (1,'alice',NULL),(2,'bob',1),(3,'carol',1),(4,'dave',2),(5,'erin',3)"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	cases := []struct {
		id  string
		sql string
	}{
		// --- UNION / UNION ALL basics ---
		{id: "union_basic", sql: "SELECT k FROM t1 UNION SELECT k FROM t2 ORDER BY k"},
		{id: "union_all_basic", sql: "SELECT k FROM t1 UNION ALL SELECT k FROM t2 ORDER BY k"},
		{id: "union_dedup", sql: "SELECT k, v FROM t1 UNION SELECT k, v FROM t2 ORDER BY k, v"},
		{id: "union_null_dedup", sql: "SELECT k FROM t1 UNION SELECT k FROM t2"},
		{id: "union_chain3", sql: "SELECT k FROM t1 UNION SELECT k FROM t2 UNION SELECT k+10 FROM t1 ORDER BY k"},
		{id: "union_all_chain3", sql: "SELECT k FROM t1 UNION ALL SELECT k FROM t2 UNION ALL SELECT k+10 FROM t1 ORDER BY k"},
		{id: "union_where_member", sql: "SELECT k FROM t1 WHERE k > 1 UNION SELECT k FROM t2 WHERE k < 4 ORDER BY k"},
		{id: "union_agg_member", sql: "SELECT count(*) FROM t1 UNION SELECT 5 ORDER BY 1"},
		{id: "union_literal", sql: "SELECT 1 UNION SELECT 2 UNION SELECT 3 ORDER BY 1"},
		{id: "union_dup_all_rows", sql: "SELECT v FROM t1 UNION SELECT v FROM t2 ORDER BY v"},
		{id: "union_type_coerce", sql: "SELECT k FROM t1 UNION SELECT v FROM t2 ORDER BY 1"},
		{id: "union_text_first", sql: "SELECT v FROM t1 UNION SELECT k FROM t2 ORDER BY 1"},

		// --- INTERSECT / EXCEPT ---
		{id: "intersect_basic", sql: "SELECT k FROM t1 INTERSECT SELECT k FROM t2 ORDER BY k"},
		{id: "intersect_dup", sql: "SELECT k FROM t1 INTERSECT SELECT k FROM t2"},
		{id: "except_basic", sql: "SELECT k FROM t1 EXCEPT SELECT k FROM t2 ORDER BY k"},
		{id: "except_dup", sql: "SELECT k FROM t1 EXCEPT SELECT k FROM t2"},
		{id: "except_dup_rows", sql: "SELECT v FROM t1 EXCEPT SELECT v FROM t2"},
		{id: "mixed_left_assoc", sql: "SELECT k FROM t1 UNION SELECT k FROM t2 INTERSECT SELECT k+1 FROM t1 ORDER BY k"},
		{id: "intersect_all", sql: "SELECT k FROM t1 INTERSECT ALL SELECT k FROM t2 ORDER BY k"},

		// --- compound ORDER BY / LIMIT ---
		{id: "union_order_by_pos", sql: "SELECT k FROM t1 UNION SELECT k FROM t2 ORDER BY 1 DESC LIMIT 3"},
		{id: "union_order_by_name", sql: "SELECT v AS val FROM t1 UNION SELECT v FROM t2 ORDER BY val LIMIT 2"},
		{id: "union_limit_offset", sql: "SELECT k FROM t1 UNION ALL SELECT k FROM t2 ORDER BY k LIMIT 3 OFFSET 2"},
		{id: "union_all_limit", sql: "SELECT k FROM t1 UNION ALL SELECT k FROM t2 LIMIT 4"},

		// --- compound as subquery / FROM source ---
		{id: "union_subquery_from", sql: "SELECT * FROM (SELECT k FROM t1 UNION SELECT k FROM t2) ORDER BY k"},
		{id: "union_in_expr", sql: "SELECT k FROM t1 WHERE k IN (SELECT k FROM t2 UNION SELECT 5) ORDER BY k"},
		{id: "compound_distinct_outer", sql: "SELECT DISTINCT k FROM (SELECT k FROM t1 UNION ALL SELECT k FROM t2) ORDER BY k"},

		// --- CTE basics ---
		{id: "cte_basic", sql: "WITH x AS (SELECT 1 AS n) SELECT * FROM x"},
		{id: "cte_from_table", sql: "WITH big AS (SELECT k, v FROM t1 WHERE k > 1) SELECT k, v FROM big ORDER BY k"},
		{id: "cte_multi", sql: "WITH a AS (SELECT k FROM t1), b AS (SELECT k FROM t2) SELECT a.k FROM a JOIN b ON a.k = b.k ORDER BY a.k"},
		{id: "cte_chain_ref", sql: "WITH a AS (SELECT k FROM t1 WHERE k > 1), b AS (SELECT k+1 AS k FROM a) SELECT k FROM b ORDER BY k"},
		{id: "cte_col_aliases", sql: "WITH x(a, b) AS (SELECT 1, 2) SELECT a, b FROM x"},
		{id: "cte_join_table", sql: "WITH x AS (SELECT k FROM t2) SELECT t1.v FROM t1 JOIN x ON t1.k = x.k ORDER BY t1.v"},
		{id: "cte_used_twice", sql: "WITH x AS (SELECT k FROM t1 WHERE k <= 2) SELECT a.k FROM x a JOIN x b ON a.k = b.k ORDER BY a.k"},
		{id: "cte_shadow_table", sql: "WITH t1 AS (SELECT 42 AS k) SELECT k FROM t1"},
		{id: "cte_nested_subquery", sql: "SELECT * FROM (WITH x AS (SELECT 1 AS n) SELECT n FROM x) y"},
		{id: "cte_union_member", sql: "WITH x AS (SELECT k FROM t1) SELECT k FROM x UNION SELECT k FROM t2 ORDER BY k"},
		{id: "cte_agg", sql: "WITH x AS (SELECT k, count(*) AS c FROM t1 GROUP BY k) SELECT c FROM x ORDER BY c"},
		{id: "cte_compound_body", sql: "WITH x AS (SELECT k FROM t1 UNION SELECT k FROM t2) SELECT count(*) FROM x"},

		// --- recursive CTE ---
		{id: "cte_rec_countdown_all", sql: "WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM cnt WHERE x < 5) SELECT x FROM cnt ORDER BY x"},
		{id: "cte_rec_countdown_union", sql: "WITH RECURSIVE cnt(x) AS (SELECT 1 UNION SELECT x+1 FROM cnt WHERE x < 5) SELECT x FROM cnt ORDER BY x"},
		{id: "cte_rec_tree", sql: "WITH RECURSIVE sub(id, name, depth) AS (SELECT id, name, 0 FROM emp WHERE mgr IS NULL UNION ALL SELECT e.id, e.name, s.depth+1 FROM emp e JOIN sub s ON e.mgr = s.id) SELECT name, depth FROM sub ORDER BY depth, name"},
		{id: "cte_rec_join", sql: "WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM cnt WHERE x < 3) SELECT t1.k FROM t1 JOIN cnt ON t1.k = cnt.x ORDER BY t1.k"},
		{id: "cte_rec_multi_col", sql: "WITH RECURSIVE seq(a, b) AS (SELECT 1, 2 UNION ALL SELECT a+1, b*2 FROM seq WHERE a < 4) SELECT a, b FROM seq ORDER BY a"},
		{id: "cte_rec_where", sql: "WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM cnt WHERE x < 6) SELECT x FROM cnt WHERE x % 2 = 0 ORDER BY x"},
		{id: "cte_rec_agg_outer", sql: "WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM cnt WHERE x < 4) SELECT count(*) FROM cnt"},
		{id: "cte_rec_implicit", sql: "WITH cnt(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM cnt WHERE x < 3) SELECT x FROM cnt ORDER BY x"},
	}
	for _, c := range cases {
		compareSuccessOrError(t, ctx, "compound."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}

	// Error cases.
	errorCases := []struct {
		id  string
		sql string
	}{
		{id: "error_col_count", sql: "SELECT 1 UNION SELECT 1, 2"},
		{id: "error_col_count_chain", sql: "SELECT 1, 2 UNION SELECT 1, 2 UNION SELECT 1"},
		{id: "error_order_by_missing_col", sql: "SELECT k FROM t1 UNION SELECT k FROM t2 ORDER BY nosuch"},
		{id: "error_order_by_range", sql: "SELECT k FROM t1 UNION SELECT k FROM t2 ORDER BY 3"},
		{id: "error_cte_dup_name", sql: "WITH x AS (SELECT 1), x AS (SELECT 2) SELECT * FROM x"},
		{id: "error_cte_col_count", sql: "WITH x(a, b) AS (SELECT 1) SELECT * FROM x"},
		{id: "error_cte_undefined", sql: "WITH x AS (SELECT 1) SELECT * FROM nosuchcte"},
		{id: "error_cte_dup_alias", sql: "WITH x AS (SELECT 1) SELECT * FROM x, x"},
	}
	for _, c := range errorCases {
		compareErrors(t, ctx, "compound.error."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}
}
