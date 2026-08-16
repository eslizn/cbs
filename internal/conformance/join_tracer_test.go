package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_JoinSemantics runs a battery of FROM/JOIN forms on
// both engines and requires identical results: inner/left/right/full joins
// (with and without ON/USING), NATURAL/USING projection, parenthesized
// joins (as first operand, left/right side, aliased/unaliased), subqueries
// in FROM, cross joins, self joins, ON-clause scoping, and NULL extension.
// Error cases assert identical error codes for malformed joins.
func TestReferenceTracer_JoinSemantics(t *testing.T) {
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
		{Op: "exec", SQL: "CREATE TABLE a(id INTEGER, av TEXT)"},
		{Op: "exec", SQL: "CREATE TABLE b(id INTEGER, bv TEXT)"},
		{Op: "exec", SQL: "CREATE TABLE c(id INTEGER, cv TEXT)"},
		{Op: "exec", SQL: "INSERT INTO a VALUES (1,'a1'),(2,'a2'),(3,'a3')"},
		{Op: "exec", SQL: "INSERT INTO b VALUES (1,'b1'),(2,'b2'),(4,'b4')"},
		{Op: "exec", SQL: "INSERT INTO c VALUES (1,'c1'),(3,'c3'),(5,'c5')"},
		{Op: "exec", SQL: "CREATE TABLE t1(k INTEGER, v TEXT)"},
		{Op: "exec", SQL: "CREATE TABLE t2(k TEXT, v TEXT)"},
		{Op: "exec", SQL: "INSERT INTO t1 VALUES (1,'one'),(2,'two'),(3,'three')"},
		{Op: "exec", SQL: "INSERT INTO t2 VALUES ('1','ONE'),('2','TWO'),('4','FOUR')"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	cases := []struct {
		id  string
		sql string
	}{
		{id: "join.inner", sql: "SELECT a.id, a.av, b.bv FROM a JOIN b ON a.id = b.id ORDER BY a.id"},
		{id: "join.inner_where", sql: "SELECT a.av, b.bv FROM a, b WHERE a.id = b.id ORDER BY a.id"},
		{id: "join.inner_multi", sql: "SELECT a.av, b.bv, c.cv FROM a JOIN b ON a.id=b.id JOIN c ON a.id=c.id ORDER BY a.id"},
		{id: "join.left", sql: "SELECT a.id, b.bv FROM a LEFT JOIN b ON a.id = b.id ORDER BY a.id"},
		{id: "join.left_null_ext", sql: "SELECT b.id, b.bv FROM a LEFT JOIN b ON a.id = b.id ORDER BY a.id"},
		{id: "join.left_on_extra", sql: "SELECT a.id, b.bv FROM a LEFT JOIN b ON a.id = b.id AND b.bv = 'b2' ORDER BY a.id"},
		{id: "join.left_where_null", sql: "SELECT a.av FROM a LEFT JOIN b ON a.id = b.id WHERE b.id IS NULL ORDER BY a.id"},
		{id: "join.right", sql: "SELECT a.av, b.id FROM a RIGHT JOIN b ON a.id = b.id ORDER BY b.id"},
		{id: "join.full", sql: "SELECT a.id, b.id FROM a FULL JOIN b ON a.id = b.id ORDER BY a.id, b.id"},
		{id: "join.cross", sql: "SELECT a.av, b.bv FROM a CROSS JOIN b ORDER BY a.id, b.id"},
		{id: "join.comma", sql: "SELECT a.av, b.bv FROM a, b ORDER BY a.id, b.id"},
		{id: "join.no_on", sql: "SELECT a.av, b.bv FROM a JOIN b ORDER BY a.id, b.id"},
		{id: "join.left_no_on", sql: "SELECT a.av, b.bv FROM a LEFT JOIN b ORDER BY a.id, b.id"},
		{id: "join.right_no_on", sql: "SELECT a.av, b.bv FROM a RIGHT JOIN b ORDER BY a.id, b.id"},
		{id: "join.full_no_on", sql: "SELECT a.id, b.id FROM a FULL JOIN b ORDER BY a.id, b.id"},
		{id: "join.natural", sql: "SELECT * FROM a NATURAL JOIN b ORDER BY id"},
		{id: "join.natural_multi", sql: "SELECT * FROM a NATURAL JOIN b NATURAL JOIN c ORDER BY id"},
		{id: "join.using", sql: "SELECT * FROM a JOIN b USING(id) ORDER BY id"},
		{id: "join.using_cols", sql: "SELECT id, av, bv FROM a JOIN b USING(id) ORDER BY id"},
		{id: "join.using_three", sql: "SELECT * FROM a JOIN b USING(id) JOIN c USING(id) ORDER BY id"},
		{id: "join.paren_left", sql: "SELECT a.av, x.cv FROM a JOIN (b JOIN c ON b.id = c.id) AS x ON a.id = x.id ORDER BY a.id"},
		{id: "join.paren_right", sql: "SELECT a.av, x.cv FROM (a JOIN b ON a.id = b.id) JOIN c AS x ON a.id = x.id ORDER BY a.id"},
		{id: "join.paren_first", sql: "SELECT * FROM (b JOIN c ON b.id = c.id) ORDER BY b.id"},
		{id: "join.paren_first_alias", sql: "SELECT x.id, x.bv, x.cv FROM (b JOIN c ON b.id = c.id) AS x ORDER BY x.id"},
		{id: "join.paren_no_alias", sql: "SELECT a.av, b.bv FROM a JOIN (b JOIN c ON b.id = c.id) ON a.id = b.id ORDER BY a.id"},
		{id: "join.paren_nested_natural", sql: "SELECT a.av, x.bv, x.cv FROM a JOIN (b NATURAL JOIN c) AS x ON a.id = x.id ORDER BY a.id"},
		{id: "join.subquery_from", sql: "SELECT s.av, b.bv FROM (SELECT * FROM a WHERE id > 1) AS s JOIN b ON s.id = b.id ORDER BY s.id"},
		{id: "join.subquery_agg", sql: "SELECT s.cnt, b.bv FROM (SELECT id, count(*) AS cnt FROM a GROUP BY id) AS s JOIN b ON s.id = b.id ORDER BY s.id"},
		{id: "join.self", sql: "SELECT x.av, y.av FROM a x JOIN a y ON x.id + 1 = y.id ORDER BY x.id"},
		{id: "join.numeric_keys", sql: "SELECT t1.v, t2.v FROM t1 JOIN t2 ON t1.k = t2.k ORDER BY t1.k"},
		{id: "join.numeric_keys_left", sql: "SELECT t1.k, t2.v FROM t1 LEFT JOIN t2 ON t1.k = t2.k ORDER BY t1.k"},
		{id: "join.collate_key", sql: "SELECT t1.v, t2.v FROM t1 JOIN t2 ON t1.k = t2.k COLLATE NOCASE ORDER BY t1.k"},
		{id: "join.multi_col", sql: "SELECT a.av, b.bv FROM a JOIN b ON a.id = b.id AND a.av = b.bv ORDER BY a.id"},
		{id: "join.three_way_left", sql: "SELECT a.av, b.bv, c.cv FROM a LEFT JOIN b ON a.id=b.id LEFT JOIN c ON a.id=c.id ORDER BY a.id"},
		{id: "join.left_right_mix", sql: "SELECT a.av, b.bv FROM a LEFT JOIN b ON a.id=b.id RIGHT JOIN c ON a.id=c.id ORDER BY a.id, b.id"},
		{id: "join.using_null", sql: "SELECT a.id, b.bv FROM a LEFT JOIN b USING(id) ORDER BY a.id"},
		{id: "join.natural_left", sql: "SELECT * FROM a NATURAL LEFT JOIN b ORDER BY id"},
		{id: "join.using_left", sql: "SELECT * FROM a LEFT JOIN b USING(id) ORDER BY id"},
		{id: "join.condition_types", sql: "SELECT a.id, b.id FROM a JOIN b ON a.id < b.id ORDER BY a.id, b.id"},
		{id: "join.on_expression", sql: "SELECT a.id, b.id FROM a JOIN b ON a.id + 1 = b.id ORDER BY a.id"},
	}
	for _, c := range cases {
		compareSuccessOrError(t, ctx, "join."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}

	// Error cases.
	errorCases := []struct {
		id  string
		sql string
	}{
		{id: "join.error_ambiguous", sql: "SELECT id FROM a JOIN b ON a.id = b.id"},
		{id: "join.error_using_missing", sql: "SELECT * FROM a JOIN b USING(nosuch)"},
		{id: "join.error_on_using_both", sql: "SELECT * FROM a JOIN b ON a.id=b.id USING(id)"},
		{id: "join.error_left_using_missing", sql: "SELECT * FROM a LEFT JOIN b USING(nosuch)"},
		{id: "join.error_right_using_missing", sql: "SELECT * FROM a RIGHT JOIN b USING(nosuch)"},
		{id: "join.error_full_using_missing", sql: "SELECT * FROM a FULL JOIN b USING(nosuch)"},
		{id: "join.error_natural_using", sql: "SELECT * FROM a NATURAL JOIN b USING(id)"},
		{id: "join.error_natural_on", sql: "SELECT * FROM a NATURAL JOIN b ON a.id = b.id"},
		{id: "join.error_paren_on_tail", sql: "SELECT * FROM (a JOIN b ON a.id = b.id) ON a.id = b.id"},
		{id: "join.error_paren_using", sql: "SELECT * FROM (a JOIN b ON a.id = b.id) USING(id)"},
		{id: "join.error_paren_scope", sql: "SELECT a.av, b.bv FROM a JOIN (b JOIN c ON b.id = a.id) AS x ON a.id = x.id"},
		{id: "join.error_sub_col_missing", sql: "SELECT x.nosuch FROM (SELECT 1 AS one) x"},
	}
	for _, c := range errorCases {
		compareErrors(t, ctx, "join.error."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}
}
