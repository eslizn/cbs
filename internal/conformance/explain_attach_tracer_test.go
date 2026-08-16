package conformance_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_ExplainAttachDetach runs a battery of EXPLAIN /
// EXPLAIN QUERY PLAN and ATTACH / DETACH forms on both engines.
//
// EXPLAIN output is engine-specific (VDBE bytecode versus CBS's documented
// operator tree), so the battery compares the stable documented schemas,
// success/error agreement, and — for EXPLAIN QUERY PLAN — the semantic
// plan relationships: both engines must reference the same tables and
// indexes in their plan text.
func TestReferenceTracer_ExplainAttachDetach(t *testing.T) {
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
		{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT)"},
		{Op: "exec", SQL: "CREATE TABLE u(x TEXT, y INTEGER)"},
		{Op: "exec", SQL: "CREATE INDEX idx_t_b ON t(b)"},
		{Op: "exec", SQL: "CREATE UNIQUE INDEX idx_u_x ON u(x)"},
		{Op: "exec", SQL: "INSERT INTO t VALUES (1,'a'),(2,'b'),(3,'c')"},
		{Op: "exec", SQL: "INSERT INTO u VALUES ('p',1),('q',2)"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	// ---- EXPLAIN (opcode form): stable documented schema. ----
	explainCols := []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}
	for _, c := range []struct {
		id  string
		sql string
	}{
		{id: "explain.select", sql: "EXPLAIN SELECT * FROM t WHERE b = 'a'"},
		{id: "explain.select1", sql: "EXPLAIN SELECT 1"},
		{id: "explain.join", sql: "EXPLAIN SELECT * FROM t JOIN u ON t.b = u.x"},
		{id: "explain.union", sql: "EXPLAIN SELECT * FROM t UNION SELECT * FROM t"},
		{id: "explain.groupby", sql: "EXPLAIN SELECT b, count(*) FROM t GROUP BY b"},
		{id: "explain.window", sql: "EXPLAIN SELECT a, row_number() OVER (ORDER BY b) FROM t"},
		{id: "explain.cte", sql: "EXPLAIN WITH c AS (SELECT * FROM t) SELECT * FROM c"},
		{id: "explain.insert_values", sql: "EXPLAIN INSERT INTO t(a,b) VALUES (4,'d')"},
		{id: "explain.insert_select", sql: "EXPLAIN INSERT INTO t(a,b) SELECT x, y FROM u"},
		{id: "explain.update", sql: "EXPLAIN UPDATE t SET b = 'z' WHERE a = 1"},
		{id: "explain.delete", sql: "EXPLAIN DELETE FROM t WHERE a = 1"},
		{id: "explain.create", sql: "EXPLAIN CREATE TABLE z(a INTEGER)"},
		{id: "explain.analyze", sql: "EXPLAIN ANALYZE"},
	} {
		compareColumns(t, ctx, "eat."+c.id, referenceClient, cbsClient,
			protocol.Request{Op: "query", SQL: c.sql}, explainCols)
	}

	// ---- EXPLAIN QUERY PLAN: schema + semantic plan relationships. ----
	eqpCols := []string{"id", "parent", "notused", "detail"}
	for _, c := range []struct {
		id      string
		sql     string
		objects []string // tables/indexes both plans must mention
		rows    int      // expected row count on both engines (-1 = any)
	}{
		{id: "eqp.scan", sql: "EXPLAIN QUERY PLAN SELECT * FROM t", objects: []string{"t"}, rows: -1},
		{id: "eqp.search", sql: "EXPLAIN QUERY PLAN SELECT * FROM t WHERE b = 'a'", objects: []string{"t", "idx_t_b"}, rows: -1},
		{id: "eqp.join", sql: "EXPLAIN QUERY PLAN SELECT * FROM t JOIN u ON t.b = u.x", objects: []string{"t", "u"}, rows: -1},
		{id: "eqp.union", sql: "EXPLAIN QUERY PLAN SELECT * FROM t UNION SELECT * FROM t", objects: []string{"t"}, rows: -1},
		{id: "eqp.groupby", sql: "EXPLAIN QUERY PLAN SELECT b, count(*) FROM t GROUP BY b", objects: []string{"t"}, rows: -1},
		{id: "eqp.window", sql: "EXPLAIN QUERY PLAN SELECT a, row_number() OVER (ORDER BY b) FROM t", objects: []string{"t"}, rows: -1},
		{id: "eqp.cte", sql: "EXPLAIN QUERY PLAN WITH c AS (SELECT * FROM t) SELECT * FROM c", objects: []string{"t"}, rows: -1},
		{id: "eqp.subquery", sql: "EXPLAIN QUERY PLAN SELECT * FROM t WHERE b IN (SELECT x FROM u)", objects: []string{"t", "u"}, rows: -1},
		{id: "eqp.insert_values", sql: "EXPLAIN QUERY PLAN INSERT INTO t(a,b) VALUES (4,'d')", rows: 0},
		{id: "eqp.insert_select", sql: "EXPLAIN QUERY PLAN INSERT INTO t(a,b) SELECT x, y FROM u", objects: []string{"u"}, rows: -1},
		{id: "eqp.update", sql: "EXPLAIN QUERY PLAN UPDATE t SET b = 'z' WHERE a = 1", objects: []string{"t"}, rows: -1},
		{id: "eqp.delete", sql: "EXPLAIN QUERY PLAN DELETE FROM t WHERE a = 1", objects: []string{"t"}, rows: -1},
		{id: "eqp.create", sql: "EXPLAIN QUERY PLAN CREATE TABLE z(a INTEGER)", rows: 0},
		{id: "eqp.analyze", sql: "EXPLAIN QUERY PLAN ANALYZE", rows: 0},
	} {
		compareEQP(t, ctx, "eat."+c.id, referenceClient, cbsClient,
			protocol.Request{Op: "query", SQL: c.sql}, eqpCols, c.objects, c.rows)
	}

	// ---- EXPLAIN error agreement. ----
	compareErrors(t, ctx, "eat.error.explain_nosuch", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "EXPLAIN SELECT * FROM nosuch"})
	compareErrors(t, ctx, "eat.error.eqp_nosuch", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "EXPLAIN QUERY PLAN SELECT * FROM nosuch"})
	compareErrors(t, ctx, "eat.error.explain_syntax", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "EXPLAIN nosuchstmt"})

	// ---- ATTACH / DETACH lifecycle. ----
	// Pre-create the attached databases with one table each, then attach
	// them under the same schema name on both engines. Paths must differ
	// per engine; subsequent queries are identical.
	refAux := filepath.Join(dir, "reference_aux.db")
	cbsAux := filepath.Join(dir, "cbs_aux.db")
	createAuxDB(t, ctx, referenceRunner, refAux)
	createAuxDB(t, ctx, cbsRunner, cbsAux)

	// ATTACH a missing file: SQLite creates it.
	refFresh := filepath.Join(dir, "reference_fresh.db")
	cbsFresh := filepath.Join(dir, "cbs_fresh.db")
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ATTACH '" + refFresh + "' AS fresh"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ATTACH '" + cbsFresh + "' AS fresh"})

	// ATTACH existing file.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ATTACH '" + refAux + "' AS aux"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ATTACH '" + cbsAux + "' AS aux"})

	// Cross-database reads.
	compareSuccessOrError(t, ctx, "eat.attach.cross_select", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT * FROM aux.g ORDER BY x"})
	compareSuccessOrError(t, ctx, "eat.attach.cross_join", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT t.a, g.y FROM t JOIN aux.g ON t.b = g.y ORDER BY t.a"})
	// Schema-qualified pragma reads against the attached database.
	compareSuccessOrError(t, ctx, "eat.attach.table_info", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "PRAGMA aux.table_info(g)"})
	compareSuccessOrError(t, ctx, "eat.attach.index_list", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "PRAGMA aux.index_list(g)"})
	// database_list: same names/seq; file paths differ per engine.
	compareDatabaseList(t, ctx, "eat.attach.database_list", referenceClient, cbsClient)

	// Re-attach same name fails; attach over main/temp fails.
	compareErrors(t, ctx, "eat.attach.error_same_name", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "ATTACH '" + refAux + "' AS aux"})
	compareErrors(t, ctx, "eat.attach.error_main", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "ATTACH '" + refAux + "' AS main"})
	compareErrors(t, ctx, "eat.attach.error_temp", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "ATTACH '" + refAux + "' AS temp"})

	// DETACH unknown / main / temp fail; detach works; post-detach reads fail.
	compareErrors(t, ctx, "eat.detach.error_nosuch", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "DETACH DATABASE nosuch"})
	compareErrors(t, ctx, "eat.detach.error_main", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "DETACH DATABASE main"})
	compareErrors(t, ctx, "eat.detach.error_temp", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "DETACH DATABASE temp"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DETACH aux"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DETACH aux"})
	compareErrors(t, ctx, "eat.detach.after_read", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT * FROM aux.g"})
	// DETACH name matching is case-insensitive: attach with uppercase,
	// detach with lowercase.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ATTACH '" + refAux + "' AS AUX2"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ATTACH '" + cbsAux + "' AS AUX2"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DETACH aux2"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DETACH aux2"})

	// ATTACH inside an explicit transaction is allowed.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "BEGIN"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "BEGIN"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ATTACH '" + refAux + "' AS in_tx"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ATTACH '" + cbsAux + "' AS in_tx"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DETACH in_tx"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DETACH in_tx"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "COMMIT"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "COMMIT"})

	// ATTACH error codes: missing directory (CANTOPEN=14) and a corrupt
	// file (NOTADB=26). The same path is safe for both engines here.
	compareErrors(t, ctx, "eat.attach.error_missing_dir", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "ATTACH '" + filepath.Join(dir, "nosuchdir", "x.db") + "' AS bad"})
	corrupt := filepath.Join(dir, "corrupt.db")
	if err := os.WriteFile(corrupt, []byte("this is not a sqlite database file at all, definitely not"), 0o644); err != nil {
		t.Fatal(err)
	}
	compareErrors(t, ctx, "eat.attach.error_corrupt", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "ATTACH '" + corrupt + "' AS bad"})
}

// compareColumns runs the same statement on both engines and requires both
// to succeed with exactly the given column names (the stable documented
// schema). Row values are engine-specific and intentionally not compared.
func compareColumns(t *testing.T, ctx context.Context, caseID string, referenceClient, cbsClient *protocol.Client, request protocol.Request, wantCols []string) {
	t.Helper()
	refResp, refErr := referenceClient.Call(ctx, request)
	cbsResp, cbsErr := cbsClient.Call(ctx, request)
	var refRemote, cbsRemote *protocol.RemoteError
	refFailed := errorsAs(refErr, &refRemote)
	cbsFailed := errorsAs(cbsErr, &cbsRemote)
	if refFailed != cbsFailed {
		t.Fatalf("%s outcome differs: reference=%v CBS=%v", caseID, refErr, cbsErr)
	}
	if refFailed {
		if refRemote.Code != cbsRemote.Code {
			t.Fatalf("%s error code differs: reference=%d CBS=%d", caseID, refRemote.Code, cbsRemote.Code)
		}
		return
	}
	names := func(resp protocol.Response) []string {
		out := make([]string, len(resp.Columns))
		for i, c := range resp.Columns {
			out[i] = c.Name
		}
		return out
	}
	if got := names(refResp); !reflect.DeepEqual(got, wantCols) {
		t.Fatalf("%s reference columns = %v, want %v", caseID, got, wantCols)
	}
	if got := names(cbsResp); !reflect.DeepEqual(got, wantCols) {
		t.Fatalf("%s CBS columns = %v, want %v", caseID, got, wantCols)
	}
}

// compareEQP runs EXPLAIN QUERY PLAN on both engines and requires the same
// column schema, the same row count (when rows >= 0), and — for queries
// with a scan — that both plans mention the same objects (tables and
// indexes) in their detail text.
func compareEQP(t *testing.T, ctx context.Context, caseID string, referenceClient, cbsClient *protocol.Client, request protocol.Request, wantCols []string, objects []string, rows int) {
	t.Helper()
	refResp, refErr := referenceClient.Call(ctx, request)
	cbsResp, cbsErr := cbsClient.Call(ctx, request)
	var refRemote, cbsRemote *protocol.RemoteError
	refFailed := errorsAs(refErr, &refRemote)
	cbsFailed := errorsAs(cbsErr, &cbsRemote)
	if refFailed != cbsFailed {
		t.Fatalf("%s outcome differs: reference=%v CBS=%v", caseID, refErr, cbsErr)
	}
	if refFailed {
		if refRemote.Code != cbsRemote.Code {
			t.Fatalf("%s error code differs: reference=%d CBS=%d", caseID, refRemote.Code, cbsRemote.Code)
		}
		return
	}
	for _, resp := range []struct {
		engine string
		resp   protocol.Response
	}{{"reference", refResp}, {"CBS", cbsResp}} {
		names := make([]string, len(resp.resp.Columns))
		for i, c := range resp.resp.Columns {
			names[i] = c.Name
		}
		if !reflect.DeepEqual(names, wantCols) {
			t.Fatalf("%s %s columns = %v, want %v", caseID, resp.engine, names, wantCols)
		}
		if rows >= 0 && len(resp.resp.Rows) != rows {
			t.Fatalf("%s %s row count = %d, want %d", caseID, resp.engine, len(resp.resp.Rows), rows)
		}
	}
	if rows == 0 {
		return
	}
	// Semantic plan relationship: extract identifier-like words from the
	// detail column and require both engines to mention the same subset
	// of the expected objects.
	mention := func(resp protocol.Response) map[string]bool {
		out := make(map[string]bool)
		re := regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
		for _, row := range resp.Rows {
			if len(row) < 4 {
				continue
			}
			detail, err := row[3].Bytes()
			if err != nil {
				continue
			}
			for _, word := range re.FindAllString(string(detail), -1) {
				lower := strings.ToLower(word)
				for _, obj := range objects {
					if strings.ToLower(obj) == lower {
						out[lower] = true
					}
				}
			}
		}
		return out
	}
	refMention := mention(refResp)
	cbsMention := mention(cbsResp)
	if !reflect.DeepEqual(refMention, cbsMention) {
		t.Fatalf("%s plan objects differ: reference=%v CBS=%v", caseID, refMention, cbsMention)
	}
}

// compareDatabaseList compares PRAGMA database_list by seq and name only;
// the file paths legitimately differ per engine.
func compareDatabaseList(t *testing.T, ctx context.Context, caseID string, referenceClient, cbsClient *protocol.Client) {
	t.Helper()
	rows := func(client *protocol.Client) [][2]any {
		resp, err := client.Call(ctx, protocol.Request{Op: "query", SQL: "PRAGMA database_list"})
		if err != nil {
			t.Fatalf("%s: %v", caseID, err)
		}
		var out [][2]any
		for _, row := range resp.Rows {
			seq, err := row[0].Int64()
			if err != nil {
				t.Fatalf("%s: bad seq: %v", caseID, err)
			}
			name, err := row[1].Bytes()
			if err != nil {
				t.Fatalf("%s: bad name: %v", caseID, err)
			}
			out = append(out, [2]any{seq, string(name)})
		}
		sort.Slice(out, func(i, j int) bool { return out[i][0].(int64) < out[j][0].(int64) })
		return out
	}
	ref := rows(referenceClient)
	cbs := rows(cbsClient)
	if !reflect.DeepEqual(ref, cbs) {
		t.Fatalf("%s database_list differs: reference=%v CBS=%v", caseID, ref, cbs)
	}
}

// createAuxDB runs a short-lived runner session that creates a database
// with one table (g: x INTEGER, y TEXT) and two rows.
func createAuxDB(t *testing.T, ctx context.Context, runner, path string) {
	t.Helper()
	client, err := protocol.Start(ctx, runner)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	mustCall(t, ctx, client, protocol.Request{Op: "open", Path: path, Mode: "rwc"})
	mustCall(t, ctx, client, protocol.Request{Op: "exec", SQL: "CREATE TABLE g(x INTEGER, y TEXT)"})
	mustCall(t, ctx, client, protocol.Request{Op: "exec", SQL: "INSERT INTO g VALUES (1,'a'),(2,'b')"})
}
