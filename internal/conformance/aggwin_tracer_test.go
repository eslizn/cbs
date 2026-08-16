package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_AggregateWindow runs a battery of aggregation and
// window-function forms on both engines and requires identical results.
func TestReferenceTracer_AggregateWindow(t *testing.T) {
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
		{Op: "exec", SQL: "CREATE TABLE s(k INTEGER, v TEXT, n REAL)"},
		{Op: "exec", SQL: "INSERT INTO s VALUES (1,'a',1.5),(1,'b',2.5),(2,'c',NULL),(2,'d',4.0),(3,'e',5.0),(3,NULL,NULL),(4,'g',7.0)"},
		{Op: "exec", SQL: "CREATE TABLE emp(id INTEGER, dept TEXT, salary INTEGER)"},
		{Op: "exec", SQL: "INSERT INTO emp VALUES (1,'eng',100),(2,'eng',200),(3,'eng',200),(4,'sales',150),(5,'sales',300),(6,'sales',300),(7,'ops',250)"},
		{Op: "exec", SQL: "CREATE TABLE empty_t(k INTEGER)"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	cases := []struct {
		id  string
		sql string
	}{
		// --- basic aggregates ---
		{id: "agg.count_star", sql: "SELECT count(*) FROM s"},
		{id: "agg.count_col", sql: "SELECT count(n) FROM s"},
		{id: "agg.count_distinct", sql: "SELECT count(DISTINCT k) FROM s"},
		{id: "agg.sum", sql: "SELECT sum(k) FROM s"},
		{id: "agg.sum_null", sql: "SELECT sum(n) FROM s"},
		{id: "agg.total", sql: "SELECT total(k) FROM s"},
		{id: "agg.avg", sql: "SELECT avg(k) FROM s"},
		{id: "agg.avg_real", sql: "SELECT avg(n) FROM s"},
		{id: "agg.min_max", sql: "SELECT min(k), max(k) FROM s"},
		{id: "agg.min_text", sql: "SELECT min(v), max(v) FROM s"},
		{id: "agg.group_concat", sql: "SELECT group_concat(v) FROM s"},
		{id: "agg.group_concat_sep", sql: "SELECT group_concat(v, ';') FROM s"},
		{id: "agg.group_concat_order", sql: "SELECT group_concat(v ORDER BY v DESC) FROM s"},
		{id: "agg.group_concat_distinct", sql: "SELECT group_concat(DISTINCT v) FROM s"},
		{id: "agg.string_agg", sql: "SELECT string_agg(v, ',') FROM s"},
		{id: "agg.empty_count", sql: "SELECT count(*), count(k), sum(k), total(k), avg(k), min(k), max(k), group_concat(k) FROM empty_t"},
		{id: "agg.group_by", sql: "SELECT k, count(*), sum(n) FROM s GROUP BY k ORDER BY k"},
		{id: "agg.group_by_having", sql: "SELECT k, count(*) FROM s GROUP BY k HAVING count(*) > 1 ORDER BY k"},
		{id: "agg.group_by_expr", sql: "SELECT k % 2, count(*) FROM s GROUP BY k % 2 ORDER BY 1"},
		{id: "agg.agg_over_empty_group", sql: "SELECT v, count(*) FROM s GROUP BY v ORDER BY v"},
		{id: "agg.sum_text", sql: "SELECT sum(v) FROM s"},
		{id: "agg.sum_overflow", sql: "SELECT sum(k) FROM (SELECT 9223372036854775807 AS k UNION ALL SELECT 1) "},
		{id: "agg.bare_col", sql: "SELECT k, count(*) FROM s"},
		{id: "agg.bare_col_group", sql: "SELECT v, k, count(*) FROM s GROUP BY v ORDER BY v"},

		// --- basic windows (default frame) ---
		{id: "win.row_number", sql: "SELECT id, dept, row_number() OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.row_number_part", sql: "SELECT id, dept, row_number() OVER (PARTITION BY dept ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.rank", sql: "SELECT id, dept, rank() OVER (ORDER BY salary) FROM emp ORDER BY id"},
		{id: "win.dense_rank", sql: "SELECT id, dept, dense_rank() OVER (ORDER BY salary) FROM emp ORDER BY id"},
		{id: "win.ntile", sql: "SELECT id, ntile(3) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.percent_rank", sql: "SELECT id, percent_rank() OVER (ORDER BY salary) FROM emp ORDER BY id"},
		{id: "win.cume_dist", sql: "SELECT id, cume_dist() OVER (ORDER BY salary) FROM emp ORDER BY id"},
		{id: "win.lag", sql: "SELECT id, lag(salary) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.lag_offset", sql: "SELECT id, lag(salary, 2, 0) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.lead", sql: "SELECT id, lead(salary) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.first_value", sql: "SELECT id, first_value(salary) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.last_value", sql: "SELECT id, last_value(salary) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.nth_value", sql: "SELECT id, nth_value(salary, 2) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.sum_over", sql: "SELECT id, sum(salary) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.avg_over", sql: "SELECT id, avg(salary) OVER (PARTITION BY dept ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.count_over", sql: "SELECT id, count(*) OVER (PARTITION BY dept ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.min_over", sql: "SELECT id, min(salary) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM emp ORDER BY id"},
		{id: "win.no_order", sql: "SELECT id, row_number() OVER () FROM emp ORDER BY id"},
		{id: "win.multi_funcs", sql: "SELECT id, row_number() OVER (ORDER BY id), sum(salary) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.filter", sql: "SELECT id, sum(salary) FILTER (WHERE salary > 150) OVER (ORDER BY id) FROM emp ORDER BY id"},
		{id: "win.named", sql: "SELECT id, sum(salary) OVER w FROM emp WINDOW w AS (ORDER BY id) ORDER BY id"},
		{id: "win.named_inherit", sql: "SELECT id, sum(salary) OVER (w ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM emp WINDOW w AS (ORDER BY id) ORDER BY id"},

		// --- window frames ---
		{id: "win.frame_rows_prec", sql: "SELECT id, sum(salary) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win.frame_rows_follow", sql: "SELECT id, sum(salary) OVER (ORDER BY id ROWS BETWEEN CURRENT ROW AND 2 FOLLOWING) FROM emp ORDER BY id"},
		{id: "win.frame_rows_unbounded", sql: "SELECT id, sum(salary) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM emp ORDER BY id"},
		{id: "win.frame_range", sql: "SELECT id, sum(salary) OVER (ORDER BY salary RANGE BETWEEN 50 PRECEDING AND 50 FOLLOWING) FROM emp ORDER BY id"},
		{id: "win.frame_range_default", sql: "SELECT id, sum(salary) OVER (ORDER BY salary) FROM emp ORDER BY id"},
		{id: "win.frame_groups", sql: "SELECT id, sum(salary) OVER (ORDER BY salary GROUPS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM emp ORDER BY id"},
		{id: "win.frame_exclude_current", sql: "SELECT id, sum(salary) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING EXCLUDE CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win.frame_exclude_group", sql: "SELECT id, sum(salary) OVER (ORDER BY salary ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW EXCLUDE GROUP) FROM emp ORDER BY id"},
		{id: "win.frame_exclude_ties", sql: "SELECT id, sum(salary) OVER (ORDER BY salary ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW EXCLUDE TIES) FROM emp ORDER BY id"},
		{id: "win.frame_exclude_no_others", sql: "SELECT id, sum(salary) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING EXCLUDE NO OTHERS) FROM emp ORDER BY id"},
		{id: "win.frame_agg_partition", sql: "SELECT id, dept, avg(salary) OVER (PARTITION BY dept ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win.frame_desc", sql: "SELECT id, sum(salary) OVER (ORDER BY id DESC ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win.frame_range_peer_sum", sql: "SELECT id, sum(salary) OVER (ORDER BY salary) FROM emp ORDER BY id"},
		{id: "win.exclude_current_agg", sql: "SELECT id, sum(salary) OVER (ORDER BY id ROWS BETWEEN 2 PRECEDING AND 2 FOLLOWING EXCLUDE CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win.exclude_group_agg", sql: "SELECT id, sum(salary) OVER (ORDER BY salary ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING EXCLUDE GROUP) FROM emp ORDER BY id"},
		{id: "win.group_concat_over", sql: "SELECT id, group_concat(salary) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win.filter_agg", sql: "SELECT dept, count(*) FILTER (WHERE salary > 150) OVER (PARTITION BY dept) FROM emp ORDER BY id"},
		{id: "win.named_partition", sql: "SELECT id, row_number() OVER w FROM emp WINDOW w AS (PARTITION BY dept ORDER BY id) ORDER BY id"},
		{id: "win.named_chain", sql: "SELECT id, sum(salary) OVER w1, row_number() OVER w2 FROM emp WINDOW w1 AS (ORDER BY id), w2 AS (PARTITION BY dept ORDER BY id) ORDER BY id"},
		{id: "win.frame_groups_unbounded", sql: "SELECT id, sum(salary) OVER (ORDER BY salary GROUPS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM emp ORDER BY id"},
		{id: "win_agg_mix", sql: "SELECT id, sum(salary) OVER (ORDER BY id), count(*) FROM emp ORDER BY id"},
	}
	for _, c := range cases {
		compareSuccessOrError(t, ctx, "aggwin."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}

	// Error cases.
	errorCases := []struct {
		id  string
		sql string
	}{
		{id: "error.agg_in_where", sql: "SELECT k FROM s WHERE count(*) > 1"},
		{id: "error.win_no_over", sql: "SELECT row_number() FROM s"},
		{id: "error.win_in_where", sql: "SELECT id FROM emp WHERE row_number() OVER (ORDER BY id) > 1"},
		{id: "error.win_frame_order_required", sql: "SELECT id, sum(salary) OVER (RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM emp"},
		{id: "error.group_concat_no_sep", sql: "SELECT group_concat(v, ';', ',') FROM s"},
		{id: "error.win_distinct", sql: "SELECT count(DISTINCT dept) OVER (ORDER BY id) FROM emp"},
	}
	for _, c := range errorCases {
		compareErrors(t, ctx, "aggwin.error."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}
}
