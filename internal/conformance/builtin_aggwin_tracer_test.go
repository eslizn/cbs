package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_BuiltinAggregateWindow sweeps aggregate and window
// built-in edge cases — empty inputs, overflow, mixed storage classes,
// DISTINCT/FILTER and NULL handling — on both engines.
func TestReferenceTracer_BuiltinAggregateWindow(t *testing.T) {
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
		{Op: "exec", SQL: "CREATE TABLE s(k INTEGER, v TEXT, n REAL, b BLOB)"},
		{Op: "exec", SQL: "CREATE TABLE emp(id INTEGER, dept TEXT, salary REAL)"},
		{Op: "exec", SQL: "CREATE TABLE empty_t(k INTEGER)"},
		{Op: "exec", SQL: "INSERT INTO s VALUES (1,'a',1.5,X'01'),(2,'b',NULL,NULL),(NULL,'c',3.5,X'03'),(4,NULL,-2.5,X'04'),(5,'e',0.0,X'05'),(1,'a',1.5,X'01')"},
		{Op: "exec", SQL: "INSERT INTO emp VALUES (1,'x',100),(2,'x',200),(3,'y',150),(4,'y',NULL),(5,'x',100),(6,'z',300),(7,'z',300)"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	cases := []struct {
		id  string
		sql string
	}{
		// ---- aggregate edge cases. ----
		{id: "agg.counts", sql: "SELECT count(*), count(k), count(v), count(n), count(b) FROM s"},
		{id: "agg.count_distinct_mixed", sql: "SELECT count(DISTINCT k), count(DISTINCT v), count(DISTINCT n), count(DISTINCT b) FROM s"},
		{id: "agg.count_distinct_null", sql: "SELECT count(DISTINCT k) FROM (SELECT NULL AS k UNION ALL SELECT NULL UNION ALL SELECT 1)"},
		{id: "agg.sum_mixed", sql: "SELECT sum(k), sum(n), typeof(sum(k)), typeof(sum(n)) FROM s"},
		{id: "agg.sum_overflow_neg", sql: "SELECT sum(k) FROM (SELECT -9223372036854775808 AS k UNION ALL SELECT -1)"},
		{id: "agg.sum_int_to_real", sql: "SELECT sum(k), typeof(sum(k)) FROM (SELECT 1 AS k UNION ALL SELECT 2.5)"},
		{id: "agg.sum_text_blob", sql: "SELECT sum(v), sum(b) FROM s"},
		{id: "agg.total_mixed", sql: "SELECT total(k), total(n), typeof(total(k)) FROM s"},
		{id: "agg.avg_mixed", sql: "SELECT avg(k), avg(n), avg(v) FROM s"},
		{id: "agg.avg_overflow", sql: "SELECT avg(k) FROM (SELECT 9223372036854775807 AS k UNION ALL SELECT 9223372036854775807)"},
		{id: "agg.min_max_mixed", sql: "SELECT min(k), max(k), min(n), max(n), min(v), max(v) FROM s"},
		{id: "agg.min_max_blob", sql: "SELECT hex(min(b)), hex(max(b)) FROM s"},
		{id: "agg.min_max_cross_type", sql: "SELECT min(k), max(k) FROM (SELECT 1 AS k UNION ALL SELECT 'a' UNION ALL SELECT 2.5 UNION ALL SELECT X'01')"},
		{id: "agg.min_max_two_arg", sql: "SELECT min(3, 5), min('a', 'b'), max(3, 5), max('a', 'b'), min(NULL, 5), max(NULL, 5)"},
		{id: "agg.group_concat_nulls", sql: "SELECT group_concat(v, '|') FROM s"},
		{id: "agg.group_concat_blob", sql: "SELECT hex(group_concat(b)) FROM s"},
		{id: "agg.string_agg_nulls", sql: "SELECT string_agg(v, ',') FROM s"},
		{id: "agg.string_agg_empty", sql: "SELECT string_agg(v, ',') FROM (SELECT NULL AS v)"},
		{id: "agg.empty_all", sql: "SELECT count(*), count(k), sum(k), total(k), avg(k), min(k), max(k), group_concat(k), string_agg(k, ',') FROM empty_t"},
		{id: "agg.empty_grouped", sql: "SELECT k, count(*), sum(k), min(k), max(k) FROM s WHERE k > 100 GROUP BY k ORDER BY k"},
		{id: "agg.group_concat_grouped", sql: "SELECT k, group_concat(v, '-') FROM s GROUP BY k ORDER BY k"},
		{id: "agg.filter", sql: "SELECT sum(k) FILTER (WHERE k > 2), count(*) FILTER (WHERE v = 'a') FROM s"},
		{id: "agg.filter_grouped", sql: "SELECT k, sum(n) FILTER (WHERE n > 0) FROM s GROUP BY k ORDER BY k"},
		{id: "agg.distinct_group_concat", sql: "SELECT group_concat(DISTINCT v, ';') FROM s"},
		{id: "agg.sum_float_precise", sql: "SELECT sum(n) FROM (SELECT 0.1 AS n UNION ALL SELECT 0.2)"},
		{id: "agg.min_max_twoarg_mixed", sql: "SELECT min('5', 3), max('5', 3)"},

		// ---- window function edge cases. ----
		{id: "win.empty", sql: "SELECT row_number() OVER (ORDER BY k), count(*) OVER (), sum(k) OVER () FROM empty_t"},
		{id: "win.empty_partition", sql: "SELECT dept, count(*) OVER (PARTITION BY dept) FROM emp WHERE dept = 'zzz'"},
		{id: "win.rank_nulls", sql: "SELECT id, rank() OVER (ORDER BY salary), dense_rank() OVER (ORDER BY salary), percent_rank() OVER (ORDER BY salary), cume_dist() OVER (ORDER BY salary) FROM emp ORDER BY id"},
		{id: "win.rank_desc_nulls", sql: "SELECT id, rank() OVER (ORDER BY salary DESC), dense_rank() OVER (ORDER BY salary DESC) FROM emp ORDER BY id"},
		{id: "win.ntile_edges", sql: "SELECT id, ntile(1) OVER (ORDER BY id), ntile(5) OVER (ORDER BY id), ntile(7) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.lag_lead_edges", sql: "SELECT id, lag(salary, 0) OVER (ORDER BY id), lag(salary, 100, -1) OVER (ORDER BY id), lead(salary, 100, -1) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.lag_lead_neg_offset", sql: "SELECT id, lag(salary, -1, 0) OVER (ORDER BY id), lead(salary, -1, 0) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.first_last_null", sql: "SELECT id, first_value(salary) OVER (ORDER BY id), last_value(salary) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM emp ORDER BY id"},
		{id: "win.nth_out_of_range", sql: "SELECT id, nth_value(salary, 100) OVER (ORDER BY id), nth_value(salary, 0) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.nth_neg", sql: "SELECT id, nth_value(salary, -1) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.sums_nulls", sql: "SELECT id, sum(salary) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win.avg_nulls", sql: "SELECT id, avg(salary) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM emp ORDER BY id"},
		{id: "win.min_max_nulls", sql: "SELECT id, min(salary) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING), max(salary) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM emp ORDER BY id"},
		{id: "win.count_nulls", sql: "SELECT id, count(salary) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING), count(*) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM emp ORDER BY id"},
		{id: "win.group_concat_over", sql: "SELECT id, group_concat(dept) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win.total_over", sql: "SELECT id, total(salary) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win.filter_over", sql: "SELECT id, sum(salary) FILTER (WHERE dept = 'x') OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win.distinct_agg_over", sql: "SELECT id, count(DISTINCT dept) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win.percent_rank_empty_part", sql: "SELECT id, percent_rank() OVER (PARTITION BY dept ORDER BY salary) FROM emp WHERE dept IN ('x','z') ORDER BY id"},
		{id: "win.rank_ties", sql: "SELECT id, rank() OVER (ORDER BY salary), row_number() OVER (ORDER BY salary) FROM emp ORDER BY id"},

		// ---- error agreement. ----
		{id: "error.ntile_zero", sql: "SELECT ntile(0) OVER (ORDER BY id) FROM emp"},
		{id: "error.ntile_neg", sql: "SELECT ntile(-2) OVER (ORDER BY id) FROM emp"},
		{id: "error.sum_toomany", sql: "SELECT sum(k, k) FROM s"},
		{id: "error.count_toomany", sql: "SELECT count(k, k) FROM s"},
		{id: "error.avg_noargs", sql: "SELECT avg() FROM s"},
		{id: "error.group_concat_noargs", sql: "SELECT group_concat() FROM s"},
		{id: "error.string_agg_onearg", sql: "SELECT string_agg(v) FROM s"},
		{id: "error.min_max_three", sql: "SELECT min(1, 2, 3) FROM s"},
		{id: "error.nth_value_onearg", sql: "SELECT nth_value(salary) OVER (ORDER BY id) FROM emp"},
	}

	for _, c := range cases {
		compareSuccessOrError(t, ctx, "baw."+c.id, referenceClient, cbsClient,
			protocol.Request{Op: "query", SQL: c.sql})
	}
}
