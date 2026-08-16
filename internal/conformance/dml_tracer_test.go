package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_Dml runs a battery of INSERT/UPDATE/DELETE/UPSERT/
// RETURNING edge forms on both engines and requires identical results.
func TestReferenceTracer_Dml(t *testing.T) {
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
		{Op: "exec", SQL: "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT, n INTEGER)"},
		{Op: "exec", SQL: "CREATE TABLE u(id INTEGER PRIMARY KEY, v TEXT)"},
		{Op: "exec", SQL: "CREATE TABLE src(id INTEGER, v TEXT)"},
		{Op: "exec", SQL: "INSERT INTO t VALUES (1,'one',10),(2,'two',20),(3,'three',30)"},
		{Op: "exec", SQL: "INSERT INTO src VALUES (1,'ONE'),(4,'four'),(2,'TWO')"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	// Each case runs against fresh tables on both engines.
	run := func(id, sql string) {
		for _, setup := range []string{
			"DELETE FROM t", "DELETE FROM u",
		} {
			mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: setup})
			mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: setup})
		}
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (1,'one',10),(2,'two',20),(3,'three',30)"})
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES (1,'one',10),(2,'two',20),(3,'three',30)"})
		compareSuccessOrError(t, ctx, "dml."+id, referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: sql})
		// Compare resulting table contents.
		for _, q := range []string{"SELECT id, v, n FROM t ORDER BY id", "SELECT id, v FROM u ORDER BY id"} {
			compareSuccessOrError(t, ctx, "dml."+id+".after", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: q})
		}
	}

	// --- INSERT ---
	run("insert_basic", "INSERT INTO t VALUES (4,'four',40)")
	run("insert_cols", "INSERT INTO t(id, v) VALUES (4,'four')")
	run("insert_multi_row", "INSERT INTO t VALUES (4,'four',40),(5,'five',50)")
	run("insert_default_values", "INSERT INTO t DEFAULT VALUES")
	run("insert_default_col", "INSERT INTO t(id, v, n) VALUES (4, DEFAULT, 40)")
	run("insert_or_replace", "INSERT OR REPLACE INTO t VALUES (2,'TWO',99)")
	run("insert_or_ignore", "INSERT OR IGNORE INTO t VALUES (2,'TWO',99)")
	run("insert_or_abort", "INSERT OR ABORT INTO t VALUES (2,'TWO',99)")
	run("insert_select", "INSERT INTO t SELECT id, v, id*10 FROM src")
	run("insert_select_where", "INSERT INTO t SELECT id, v, n FROM src WHERE id > 1 ORDER BY id DESC")
	run("insert_expr", "INSERT INTO t VALUES (4, upper('four'), 20+20)")

	// --- UPSERT ---
	run("upsert_do_nothing", "INSERT INTO t VALUES (2,'TWO',99) ON CONFLICT DO NOTHING")
	run("upsert_do_nothing_target", "INSERT INTO t VALUES (2,'TWO',99) ON CONFLICT(id) DO NOTHING")
	run("upsert_do_update", "INSERT INTO t VALUES (2,'TWO',99) ON CONFLICT(id) DO UPDATE SET v='upd', n=99")
	run("upsert_excluded", "INSERT INTO t VALUES (2,'TWO',99) ON CONFLICT(id) DO UPDATE SET v=excluded.v, n=excluded.n")
	run("upsert_excluded_expr", "INSERT INTO t VALUES (2,'TWO',99) ON CONFLICT(id) DO UPDATE SET n = t.n + excluded.n")
	run("upsert_where", "INSERT INTO t VALUES (2,'TWO',99) ON CONFLICT(id) DO UPDATE SET v='upd' WHERE t.n < 25")
	run("upsert_where_false", "INSERT INTO t VALUES (2,'TWO',99) ON CONFLICT(id) DO UPDATE SET v='upd' WHERE t.n > 25")
	run("upsert_new_row", "INSERT INTO t VALUES (9,'nine',90) ON CONFLICT(id) DO UPDATE SET v='upd'")
	run("upsert_multi", "INSERT INTO t VALUES (1,'a',1),(2,'b',2) ON CONFLICT(id) DO UPDATE SET v='x'")
	run("upsert_do_update_no_target", "INSERT INTO t VALUES (2,'TWO',99) ON CONFLICT DO UPDATE SET v='upd'")

	// --- UPDATE ---
	run("update_basic", "UPDATE t SET v = 'x' WHERE id = 2")
	run("update_multi_set", "UPDATE t SET v = 'x', n = n + 1 WHERE id >= 2")
	run("update_all", "UPDATE t SET n = 0")
	run("update_expr", "UPDATE t SET v = v || '!' WHERE id = 1")
	run("update_or_ignore", "UPDATE OR IGNORE t SET id = 1 WHERE id = 2")
	run("update_subquery", "UPDATE t SET n = (SELECT max(n) FROM t) WHERE id = 1")
	run("update_from", "UPDATE t SET v = s.v FROM src s WHERE t.id = s.id")
	run("update_from_multi", "UPDATE t SET n = t.n + 1 FROM src s WHERE s.id = t.id AND s.id > 1")
	run("update_from_alias", "UPDATE t AS tt SET v = s.v FROM src AS s WHERE tt.id = s.id")
	run("update_from_self_join", "UPDATE t SET v = s.v FROM src s, src s2 WHERE t.id = s.id AND s.id = s2.id")

	// --- DELETE ---
	run("delete_where", "DELETE FROM t WHERE id = 2")
	run("delete_subquery", "DELETE FROM t WHERE id IN (SELECT id FROM src WHERE id > 2)")

	// --- RETURNING ---
	run("returning_insert", "INSERT INTO t VALUES (4,'four',40) RETURNING id, v")
	run("returning_insert_star", "INSERT INTO t VALUES (4,'four',40) RETURNING *")
	run("returning_insert_expr", "INSERT INTO t VALUES (4,'four',40) RETURNING id + 1 AS next_id")
	run("returning_insert_multi", "INSERT INTO t VALUES (4,'four',40),(5,'five',50) RETURNING id, v ORDER BY id DESC")
	run("returning_update", "UPDATE t SET v = 'x' WHERE id >= 2 RETURNING id, v, n")
	run("returning_update_all", "UPDATE t SET n = 0 RETURNING id ORDER BY id DESC")
	run("returning_delete", "DELETE FROM t WHERE id >= 2 RETURNING id, v")
	run("returning_delete_all", "DELETE FROM t RETURNING id ORDER BY id")

	// --- CTE-prefixed DML ---
	run("cte_insert", "WITH x AS (SELECT 8 AS id, 'eight' AS v, 80 AS n) INSERT INTO t SELECT * FROM x")
	run("cte_update", "WITH x AS (SELECT 2 AS id, 'upd' AS v) UPDATE t SET v = (SELECT v FROM x WHERE x.id = 2) WHERE id = 2")
	run("cte_delete", "WITH x AS (SELECT 2 AS id) DELETE FROM t WHERE id IN (SELECT id FROM x)")
	run("cte_recursive_insert", "WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM cnt WHERE x < 3) INSERT INTO u SELECT x, 'c' FROM cnt")

	// Error cases.
	errorCases := []struct {
		id  string
		sql string
	}{
		{id: "error.returning_no_col", sql: "INSERT INTO t VALUES (4,'four',40) RETURNING nosuch"},
		{id: "error.upsert_no_target_col", sql: "INSERT INTO t VALUES (2,'TWO',99) ON CONFLICT(nosuch) DO NOTHING"},
		{id: "error.upsert_do_nothing_set", sql: "INSERT INTO t VALUES (2,'TWO',99) ON CONFLICT DO NOTHING SET v='x'"},
		{id: "error.update_no_such_col", sql: "UPDATE t SET nosuch = 1 WHERE id = 1"},
		{id: "error.insert_col_mismatch", sql: "INSERT INTO t(id, v) VALUES (1, 'a', 2)"},
		{id: "error.insert_too_many_values", sql: "INSERT INTO t VALUES (1,'a',2,3)"},
		{id: "error.update_order_limit", sql: "UPDATE t SET v = 'x' ORDER BY id DESC LIMIT 2"},
		{id: "error.update_limit_offset", sql: "UPDATE t SET v = 'x' ORDER BY id LIMIT 1 OFFSET 1"},
		{id: "error.delete_order_limit", sql: "DELETE FROM t ORDER BY id DESC LIMIT 2"},
		{id: "error.delete_limit_no_order", sql: "DELETE FROM t LIMIT 1"},
		{id: "error.update_from_dup_alias", sql: "UPDATE t SET v = s.v FROM src s, src s WHERE t.id = s.id"},
		{id: "error.cte_insert_select_upsert", sql: "WITH x AS (SELECT 2 AS id, 'TWO' AS v) INSERT INTO u SELECT id, v FROM x ON CONFLICT(id) DO UPDATE SET v = excluded.v"},
	}
	for _, c := range errorCases {
		compareErrors(t, ctx, "dml.error."+c.id, referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: c.sql})
	}
}
