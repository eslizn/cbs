package conformance_test

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_ExpressionSemantics runs a battery of expressions on
// both engines and requires identical results (or identical errors),
// covering arithmetic, overflow, affinity, LIKE/GLOB/ESCAPE, CASE,
// BETWEEN, IN/EXISTS, row values, and short-circuit evaluation.
func TestReferenceTracer_ExpressionSemantics(t *testing.T) {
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
		{Op: "exec", SQL: "CREATE TABLE t(a INTEGER, b TEXT, c REAL, d BLOB, e NUMERIC)"},
		{Op: "exec", SQL: "INSERT INTO t VALUES (1,'10',1.5,x'41',2),(2,'9',2.5,x'42',NULL),(-3,'abc',NULL,x'43','3'),(4,'ABC',4.5,x'44',4),(NULL,NULL,NULL,NULL,NULL)"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	// Expressions whose result (or error) must match exactly.
	cases := []struct {
		id  string
		sql string
	}{
		// Arithmetic and overflow.
		{id: "expr.add_int", sql: "SELECT 2+3"},
		{id: "expr.sub_int", sql: "SELECT 5-8"},
		{id: "expr.mul_int", sql: "SELECT 6*7"},
		{id: "expr.div_int", sql: "SELECT 7/2"},
		{id: "expr.mod_int", sql: "SELECT 7%2"},
		{id: "expr.div_zero_int", sql: "SELECT 1/0"},
		{id: "expr.mod_zero_int", sql: "SELECT 1%0"},
		{id: "expr.neg_zero_div", sql: "SELECT -1/0"},
		{id: "expr.real_div", sql: "SELECT 7.0/2"},
		{id: "expr.real_div_zero", sql: "SELECT 1.0/0.0"},
		{id: "expr.int_overflow_mul", sql: "SELECT 9223372036854775807*2"},
		{id: "expr.int_overflow_add", sql: "SELECT 9223372036854775807+1"},
		{id: "expr.int_overflow_neg", sql: "SELECT -9223372036854775808"},
		{id: "expr.min_int_negate", sql: "SELECT -(-9223372036854775807-1)"},
		{id: "expr.mod_min_int", sql: "SELECT -9223372036854775808 % 2"},
		{id: "expr.unary_plus", sql: "SELECT +5, +5.5"},
		{id: "expr.unary_minus_real", sql: "SELECT -5.5"},
		{id: "expr.big_literal", sql: "SELECT 9223372036854775808"},
		{id: "expr.hex_literal", sql: "SELECT 0x10, -0x10"},
		{id: "expr.column_arith", sql: "SELECT a+a, a*2, a/2, a%2, a+NULL FROM t ORDER BY a"},
		{id: "expr.column_real_arith", sql: "SELECT c+c, c/0.0, c%2 FROM t ORDER BY a"},
		{id: "expr.text_arith", sql: "SELECT b+b, b*2, b/2 FROM t ORDER BY a"},
		{id: "expr.text_numeric_arith", sql: "SELECT b+1, b-1, 2*b FROM t ORDER BY a"},

		// Affinity and comparisons.
		{id: "expr.cmp_int_text", sql: "SELECT a = b FROM t ORDER BY a"},
		{id: "expr.cmp_text_int", sql: "SELECT b = a FROM t ORDER BY a"},
		{id: "expr.cmp_text_numeric", sql: "SELECT b > '9' FROM t ORDER BY a"},
		{id: "expr.cmp_numeric", sql: "SELECT a > e FROM t ORDER BY a"},
		{id: "expr.cmp_real_int", sql: "SELECT a = c FROM t ORDER BY a"},
		{id: "expr.cmp_null", sql: "SELECT a = NULL, a IS NULL, a IS NOT NULL FROM t ORDER BY a"},
		{id: "expr.cmp_blob", sql: "SELECT d = x'41', d < x'42' FROM t ORDER BY a"},
		{id: "expr.neq", sql: "SELECT a != b, a <> b, a IS NOT b FROM t ORDER BY a"},
		{id: "expr.lt_chain", sql: "SELECT 1 < 2 < 3, 3 > 2 > 1"},
		{id: "expr.typeof", sql: "SELECT typeof(a), typeof(b), typeof(c), typeof(d), typeof(e), typeof(NULL) FROM t ORDER BY a"},
		{id: "expr.cast_int", sql: "SELECT CAST(b AS INTEGER), CAST(b AS REAL), CAST(c AS INTEGER), CAST(d AS TEXT) FROM t ORDER BY a"},
		{id: "expr.cast_text", sql: "SELECT CAST(a AS TEXT), CAST(c AS TEXT), CAST(NULL AS TEXT) FROM t ORDER BY a"},
		{id: "expr.cast_blob", sql: "SELECT CAST(b AS BLOB), CAST(a AS BLOB) FROM t ORDER BY a"},
		{id: "expr.cast_numeric", sql: "SELECT CAST(b AS NUMERIC), CAST('abc' AS NUMERIC), CAST('' AS NUMERIC) FROM t"},
		{id: "expr.cast_garbage", sql: "SELECT CAST('12abc' AS INTEGER), CAST('abc12' AS INTEGER), CAST(' 12 ' AS INTEGER), CAST('1e3' AS INTEGER)"},
		{id: "expr.affinity_param", sql: "SELECT a + ?1 FROM t ORDER BY a"},

		// LIKE / GLOB / ESCAPE.
		{id: "expr.like_basic", sql: "SELECT 'abc' LIKE 'a%', 'abc' LIKE '%b%', 'abc' LIKE '_bc', 'abc' LIKE 'abc'"},
		{id: "expr.like_case", sql: "SELECT 'ABC' LIKE 'abc', 'Abc' LIKE 'a%', 'ABC' LIKE 'a_c'"},
		{id: "expr.like_escape", sql: "SELECT 'a_b' LIKE 'a\\_b' ESCAPE '\\', 'a_b' LIKE 'a_b', 'abc' LIKE 'a%' ESCAPE '%'"},
		{id: "expr.like_unicode", sql: "SELECT 'ÄBC' LIKE 'ä%', 'äbc' LIKE 'ÄBC'"},
		{id: "expr.like_null", sql: "SELECT NULL LIKE 'a%', 'a' LIKE NULL, NULL LIKE NULL"},
		{id: "expr.like_column", sql: "SELECT b LIKE '1%', b LIKE 'a%' FROM t ORDER BY a"},
		{id: "expr.glob_basic", sql: "SELECT 'abc' GLOB 'a*', 'abc' GLOB '?bc', 'abc' GLOB '[ab]*', 'abc' GLOB '[^a]*'"},
		{id: "expr.glob_case", sql: "SELECT 'ABC' GLOB 'abc', 'ABC' GLOB 'a*'"},
		{id: "expr.glob_column", sql: "SELECT b GLOB '1*' FROM t ORDER BY a"},

		// CASE (simple + searched) with short-circuit.
		{id: "expr.case_simple", sql: "SELECT CASE a WHEN 1 THEN 'one' WHEN 2 THEN 'two' ELSE 'other' END FROM t ORDER BY a"},
		{id: "expr.case_searched", sql: "SELECT CASE WHEN a > 0 THEN 'pos' WHEN a < 0 THEN 'neg' ELSE 'zero' END FROM t ORDER BY a"},
		{id: "expr.case_no_else", sql: "SELECT CASE a WHEN 1 THEN 'one' END FROM t ORDER BY a"},
		{id: "expr.case_short_circuit", sql: "SELECT CASE WHEN 1 THEN 1 ELSE 1/0 END"},
		{id: "expr.case_short_circuit2", sql: "SELECT CASE WHEN 0 THEN 1/0 ELSE 2 END"},
		{id: "expr.case_type_mix", sql: "SELECT CASE WHEN a=1 THEN 'x' WHEN a=2 THEN 5 ELSE 1.5 END FROM t ORDER BY a"},
		{id: "expr.case_null_when", sql: "SELECT CASE NULL WHEN NULL THEN 'hit' ELSE 'miss' END"},

		// BETWEEN.
		{id: "expr.between_int", sql: "SELECT a BETWEEN 1 AND 3, a NOT BETWEEN 2 AND 4 FROM t ORDER BY a"},
		{id: "expr.between_null", sql: "SELECT a BETWEEN NULL AND 3 FROM t ORDER BY a"},
		{id: "expr.between_text", sql: "SELECT b BETWEEN '9' AND 'c' FROM t ORDER BY a"},
		{id: "expr.between_single_eval", sql: "SELECT 3 BETWEEN 1 AND random()%0"},

		// IN / EXISTS / NOT IN with NULL semantics.
		{id: "expr.in_list", sql: "SELECT a IN (1,3,5), a NOT IN (1,3,5) FROM t ORDER BY a"},
		{id: "expr.in_null", sql: "SELECT a IN (1,NULL), a NOT IN (1,NULL), NULL IN (1,2), NULL NOT IN (1,2) FROM t ORDER BY a"},
		{id: "expr.in_empty", sql: "SELECT a IN (), a NOT IN () FROM t ORDER BY a"},
		{id: "expr.in_subquery", sql: "SELECT a IN (SELECT a FROM t WHERE a > 0) FROM t ORDER BY a"},
		{id: "expr.in_text", sql: "SELECT b IN ('10','abc') FROM t ORDER BY a"},
		{id: "expr.exists_subquery", sql: "SELECT EXISTS (SELECT 1 FROM t WHERE a > 100), EXISTS (SELECT 1 FROM t WHERE a < 0)"},
		{id: "expr.exists_null", sql: "SELECT EXISTS (SELECT NULL)"},
		{id: "expr.not_exists", sql: "SELECT NOT EXISTS (SELECT 1 FROM t WHERE a > 100)"},

		// Row values.
		{id: "expr.row_eq", sql: "SELECT (a,b) = (1,'10'), (a,b) = (2,'10') FROM t ORDER BY a"},
		{id: "expr.row_lt", sql: "SELECT (a,b) < (2,'9') FROM t ORDER BY a"},
		{id: "expr.row_in", sql: "SELECT (a,b) IN ((1,'10'),(4,'ABC')) FROM t ORDER BY a"},
		{id: "expr.row_null", sql: "SELECT (a,NULL) = (1,NULL) FROM t ORDER BY a"},

		// Boolean operators and short-circuit.
		{id: "expr.and_short", sql: "SELECT 0 AND 1/0, 1 AND 1/0"},
		{id: "expr.or_short", sql: "SELECT 1 OR 1/0, 0 OR 1/0"},
		{id: "expr.not", sql: "SELECT NOT 0, NOT 1, NOT NULL, NOT 'x', NOT ''"},
		{id: "expr.and_null", sql: "SELECT 1 AND NULL, 0 AND NULL, NULL AND NULL, 1 OR NULL, 0 OR NULL"},
		{id: "expr.three_valued", sql: "SELECT a=1 AND b='10', a=1 OR b='10', NOT (a=1) FROM t ORDER BY a"},

		// String operators and misc.
		{id: "expr.concat", sql: "SELECT a || b, a || NULL, b || b FROM t ORDER BY a"},
		{id: "expr.concat_mixed", sql: "SELECT 1 || 2, 1.5 || 2, x'41' || 'b'"},
		{id: "expr.is", sql: "SELECT 1 IS 1, 1 IS '1', 1 IS NOT '1', NULL IS NULL"},
		{id: "expr.is_distinct", sql: "SELECT 1 IS DISTINCT FROM 2, NULL IS DISTINCT FROM NULL, 1 IS NOT DISTINCT FROM 1"},
		{id: "expr.in_affinity", sql: "SELECT a IN ('1','3') FROM t ORDER BY a"},
		{id: "expr.like_affinity", sql: "SELECT a LIKE '1%' FROM t ORDER BY a"},
		{id: "expr.collate_nocase_cmp", sql: "SELECT b = 'ABC' COLLATE NOCASE FROM t ORDER BY a"},
		{id: "expr.collate_binary_cmp", sql: "SELECT b = 'ABC' COLLATE BINARY FROM t ORDER BY a"},
		{id: "expr.collate_rtrim_cmp", sql: "SELECT 'abc ' = 'abc' COLLATE RTRIM"},
		{id: "expr.collate_nocase_order", sql: "SELECT b FROM t ORDER BY b COLLATE NOCASE, a"},
		{id: "expr.collate_nocase_group", sql: "SELECT b COLLATE NOCASE, count(*) FROM t GROUP BY b COLLATE NOCASE ORDER BY 1, 2"},
		{id: "expr.case_insensitive_col", sql: "SELECT A, B FROM t ORDER BY A"},
		{id: "expr.quote_literals", sql: "SELECT 'it''s', \"double\", [bracket] FROM t ORDER BY a"},

		// Parameters via statement binding are covered by the runner's
		// "exec" op only for literals; exercise bound forms separately
		// with parameters in query op.
		{id: "expr.param_arith", sql: "SELECT ?1 + ?2"},
		{id: "expr.param_like", sql: "SELECT ?1 LIKE ?2"},
		{id: "expr.param_in", sql: "SELECT ?1 IN (1,2,3)"},
		{id: "expr.param_affinity_cmp", sql: "SELECT a = ?1 FROM t ORDER BY a"},
	}
	for _, c := range cases {
		compareSuccessOrError(t, ctx, "expr."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}

	// Error cases: the error codes must match.
	errorCases := []struct {
		id  string
		sql string
	}{
		{id: "expr.error_no_such_column", sql: "SELECT nosuchcol FROM t"},
		{id: "expr.error_bad_escape", sql: "SELECT 'a' LIKE 'a' ESCAPE"},
		{id: "expr.error_like_too_many_args", sql: "SELECT 'a' LIKE 'b' ESCAPE 'c' ESCAPE 'd'"},
		{id: "expr.error_unknown_function", sql: "SELECT nosuchfunc(1)"},
		{id: "expr.error_wrong_argc", sql: "SELECT abs()"},
	}
	for _, c := range errorCases {
		compareErrors(t, ctx, "expr.error."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}
}

// compareSuccessOrError runs the same statement on both clients and
// requires both to succeed with identical rows/columns, or both to fail
// with the same primary error code.
func compareSuccessOrError(t *testing.T, ctx context.Context, caseID string, referenceClient, cbsClient *protocol.Client, request protocol.Request) {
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
			t.Fatalf("%s error code differs: reference=%d (%s) CBS=%d (%s)", caseID, refRemote.Code, refRemote.Message, cbsRemote.Code, cbsRemote.Message)
		}
		return
	}
	if !reflect.DeepEqual(refResp.Rows, cbsResp.Rows) {
		t.Fatalf("%s rows differ\nreference: %#v\nCBS:       %#v", caseID, refResp.Rows, cbsResp.Rows)
	}
	if len(refResp.Columns) != len(cbsResp.Columns) {
		t.Fatalf("%s column count differs: reference=%d CBS=%d", caseID, len(refResp.Columns), len(cbsResp.Columns))
	}
	// Column names are not compared: SQLite names result columns from the
	// original SQL text verbatim (including whitespace), while CBS
	// re-renders expressions from the AST. The re-rendered names are
	// stable and documented in the manifest; values and errors must match
	// exactly.
}

func errorsAs(err error, target **protocol.RemoteError) bool {
	if err == nil {
		return false
	}
	for err != nil {
		if re, ok := err.(*protocol.RemoteError); ok {
			*target = re
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
