package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_JSON1 sweeps the JSON1 text-function surface — paths,
// extraction, mutation, JSON5 input, error behavior and value-vs-json rules.
func TestReferenceTracer_JSON1(t *testing.T) {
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

	cases := []struct {
		id  string
		sql string
	}{
		// ---- json() / json_valid() / json_type(). ----
		{id: "valid.basic", sql: "SELECT json_valid('{}'), json_valid('[]'), json_valid('null'), json_valid('1'), json_valid('\"s\"'), json_valid('x'), json_valid('')"},
		{id: "valid.malformed", sql: "SELECT json_valid('{'), json_valid('[1,'), json_valid('{\"a\":}'), json_valid('01'), json_valid('+1'), json_valid('.5'), json_valid('1.'), json_valid('1e'), json_valid('NaN'), json_valid('Infinity')"},
		{id: "valid.utf8", sql: "SELECT json_valid(X'7b7d'), json_valid('{\"a\":1} '), json_valid('  {\"a\":1}')"},
		{id: "json.normalize", sql: "SELECT json(' {\"b\":2, \"a\":1} '), json('[1, 2, 3]'), json('null'), json('1.5'), json('\"x\"')"},
		{id: "json.rewrite", sql: "SELECT json('{\"a\":1,\"a\":2}'), json('[1,1,1]'), json('1e2'), json('-0'), json('1.00')"},
		{id: "json.error", sql: "SELECT json('{'), json('[1,'), json('{\"a\":}')"},
		{id: "json.null", sql: "SELECT json(NULL), json_valid(NULL), json_type(NULL)"},
		{id: "type.basic", sql: "SELECT json_type('{\"a\":1}'), json_type('[1]'), json_type('null'), json_type('1'), json_type('\"s\"')"},
		{id: "type.path", sql: "SELECT json_type('{\"a\":[1,2]}', '$.a'), json_type('{\"a\":[1,2]}', '$.a[0]'), json_type('{\"a\":{\"b\":true}}', '$.a.b')"},
		{id: "type.missing", sql: "SELECT json_type('{\"a\":1}', '$.b'), json_type('{\"a\":1}', '$[0]')"},

		// ---- json_extract() and path rules. ----
		{id: "extract.basic", sql: "SELECT json_extract('{\"a\":1,\"b\":[10,20,30]}', '$.a'), json_extract('{\"a\":1,\"b\":[10,20,30]}', '$.b'), json_extract('{\"a\":1,\"b\":[10,20,30]}', '$.b[1]')"},
		{id: "extract.multi", sql: "SELECT json_extract('{\"a\":1,\"b\":2}', '$.a', '$.b'), json_extract('{\"a\":1,\"b\":2}', '$', '$.a')"},
		{id: "extract.missing", sql: "SELECT json_extract('{\"a\":1}', '$.b'), json_extract('{\"a\":1}', '$.a.b'), json_extract('[1,2]', '$[5]'), json_extract('{\"a\":1}', '$')"},
		{id: "extract.root", sql: "SELECT json_extract('{\"a\":1}', '$'), json_extract('[1,2]', '$')"},
		{id: "extract.types", sql: "SELECT json_extract('{\"a\":true,\"b\":null,\"c\":1.5,\"d\":\"s\"}', '$.a'), json_extract('{\"a\":true,\"b\":null,\"c\":1.5,\"d\":\"s\"}', '$.b'), json_extract('{\"a\":true,\"b\":null,\"c\":1.5,\"d\":\"s\"}', '$.c'), json_extract('{\"a\":true,\"b\":null,\"c\":1.5,\"d\":\"s\"}', '$.d')"},
		{id: "extract.escaped", sql: "SELECT json_extract('{\"a.b\":1}', '$.a.b'), json_extract('{\"a.b\":1}', '$.\"a.b\"')"},
		{id: "extract.dash", sql: "SELECT json_extract('{\"a-b\":1}', '$.a-b'), json_extract('{\"a-b\":1}', '$.\"a-b\"')"},
		{id: "extract.legacy", sql: "SELECT json_extract('{\"a\":1}', 'a'), json_extract('{\"a\":1}', 'a.b')"},
		{id: "extract.null_doc", sql: "SELECT json_extract(NULL, '$.a'), json_extract('{\"a\":1}', NULL)"},
		{id: "extract.bad_path", sql: "SELECT json_extract('{\"a\":1}', '$.a['), json_extract('{\"a\":1}', 'a'), json_extract('{\"a\":1}', '')"},
		{id: "extract.json_vals", sql: "SELECT json_extract('{\"a\":{\"b\":1}}', '$.a'), json_extract('{\"a\":[1,2]}', '$.a')"},

		// ---- json_set / replace / insert / remove. ----
		{id: "set.new", sql: "SELECT json_set('{\"a\":1}', '$.b', 2), json_set('{\"a\":1}', '$.a', 2)"},
		{id: "set.deep", sql: "SELECT json_set('{\"a\":{\"b\":1}}', '$.a.c', 2), json_set('{\"a\":[1,2]}', '$.a[2]', 3)"},
		{id: "set.types", sql: "SELECT json_set('{}', '$.a', NULL), json_set('{}', '$.a', 's'), json_set('{}', '$.a', 1.5), json_set('{}', '$.a', '{\"x\":1}')"},
		{id: "set.array_growth", sql: "SELECT json_set('[1,2]', '$[5]', 6), json_set('[1,2]', '$[#]', 3), json_set('{}', '$[0]', 1)"},
		{id: "set.root", sql: "SELECT json_set('{}', '$', 5), json_set('{\"a\":1}', '$', 5)"},
		{id: "set.multi", sql: "SELECT json_set('{\"a\":1}', '$.a', 2, '$.b', 3), json_set('{\"a\":1}', '$.a', 2, '$.a', 3)"},
		{id: "set.missing", sql: "SELECT json_set('{\"a\":1}', '$.a.b', 2), json_set('{\"a\":1}', '$.a[1]', 2)"},
		{id: "replace.existing", sql: "SELECT json_replace('{\"a\":1}', '$.a', 2), json_replace('{\"a\":1}', '$.b', 2), json_replace('[1,2]', '$[0]', 9)"},
		{id: "insert.new", sql: "SELECT json_insert('{\"a\":1}', '$.a', 2), json_insert('{\"a\":1}', '$.b', 2), json_insert('[1,2]', '$[0]', 9), json_insert('[1,2]', '$[5]', 6)"},
		{id: "remove.basic", sql: "SELECT json_remove('{\"a\":1,\"b\":2}', '$.a'), json_remove('{\"a\":1,\"b\":2}', '$.a', '$.b'), json_remove('[1,2,3]', '$[1]')"},
		{id: "remove.missing", sql: "SELECT json_remove('{\"a\":1}', '$.b'), json_remove('{\"a\":1}', '$'), json_remove('[1,2]', '$[5]'), json_remove('[1]', '$[0]')"},
		{id: "remove.deep", sql: "SELECT json_remove('{\"a\":{\"b\":1,\"c\":2}}', '$.a.b'), json_remove('{\"a\":[1,2]}', '$.a[0]')"},
		{id: "mutate.bad_doc", sql: "SELECT json_set(NULL, '$.a', 1), json_set('not json', '$.a', 1), json_remove(NULL, '$.a')"},

		// ---- json_array / json_object / json_quote / json_patch / array_length. ----
		{id: "array.basic", sql: "SELECT json_array(1, 'a', NULL, 1.5, '{\"x\":1}'), json_array()"},
		{id: "object.basic", sql: "SELECT json_object('a', 1, 'b', 'x'), json_object()"},
		{id: "object.dup", sql: "SELECT json_object('a', 1, 'a', 2)"},
		{id: "object.odd", sql: "SELECT json_object('a')"},
		{id: "object.null_key", sql: "SELECT json_object(NULL, 1), json_object('a', NULL)"},
		{id: "quote.basic", sql: "SELECT json_quote('a\"b'), json_quote('it''s'), json_quote(NULL), json_quote(1), json_quote(1.5), json_quote(true)"},
		{id: "quote.unicode", sql: "SELECT json_quote('héllo ☃'), json_quote('\\u0001')"},
		{id: "patch.merge", sql: "SELECT json_patch('{\"a\":1,\"b\":2}', '{\"b\":3,\"c\":4}')"},
		{id: "patch.null", sql: "SELECT json_patch('{\"a\":1,\"b\":2}', '{\"b\":null}'), json_patch('{\"a\":1}', 'null')"},
		{id: "patch.array", sql: "SELECT json_patch('[1,2]', '[3]'), json_patch('{\"a\":1}', '[1]')"},
		{id: "patch.root", sql: "SELECT json_patch('{\"a\":1}', '{\"a\":2}'), json_patch(NULL, '{\"a\":1}'), json_patch('{\"a\":1}', NULL)"},
		{id: "arrlen.basic", sql: "SELECT json_array_length('[1,2,3]'), json_array_length('[]'), json_array_length('{}'), json_array_length('{\"a\":[1,2]}', '$.a')"},
		{id: "arrlen.nonarray", sql: "SELECT json_array_length('1'), json_array_length('\"s\"'), json_array_length('null'), json_array_length('{\"a\":1}')"},
		{id: "arrlen.missing", sql: "SELECT json_array_length('{\"a\":1}', '$.b'), json_array_length('{\"a\":[1]}', '$[0]')"},

		// ---- error behavior. ----
		{id: "error.bad_json", sql: "SELECT json_extract('{bad', '$'), json_extract('[1,]', '$[0]'), json_type('{bad')"},
		{id: "error.set_bad", sql: "SELECT json_set('{bad', '$.a', 1), json_insert('bad', '$.a', 1), json_remove('bad', '$.a'), json_patch('bad', '{}')"},
		{id: "error.path", sql: "SELECT json_extract('{}', '$..'), json_extract('{}', '$['), json_set('{}', '$..a', 1)"},
		{id: "error.arrlen", sql: "SELECT json_array_length('{bad')"},

		// ---- value-vs-json rules (arguments that are SQL values). ----
		{id: "value.sql_int", sql: "SELECT json_type(1), json_type(1.5), json_type(X'7b7d'), json_type('1')"},
		{id: "value.array_sql", sql: "SELECT json_array(1, 2), json_array('{\"a\":1}'), json_array(json('{\"a\":1}'))"},
		{id: "value.object_sql", sql: "SELECT json_object('a', 1), json_object('a', '{\"x\":1}'), json_object('a', json('{\"x\":1}'))"},
		{id: "value.extract_sql", sql: "SELECT json_extract(json('{\"a\":1}'), '$.a'), json_extract('{\"a\":\"{\\\"b\\\":1}\"}', '$.a'), json_extract('{\"a\":\"{\\\"b\\\":1}\"}', '$.a.b')"},
		{id: "value.set_sql", sql: "SELECT json_set('{}', '$.a', '{\"b\":1}'), json_set('{}', '$.a', json('{\"b\":1}'))"},
		{id: "value.quote_sql", sql: "SELECT json_quote(json('{\"a\":1}')), json_quote('{\"a\":1}')"},

		// ---- JSON5 input. ----
		{id: "json5.object", sql: "SELECT json('{a: 1, b: [1, 2,],}'), json('{a: 1,}')"},
		{id: "json5.strings", sql: "SELECT json('{a: \"x\"}'), json(\"{a: 'x'}\")"},
		{id: "json5.comments", sql: "SELECT json('{a: 1, // comment\n b: 2}'), json('{a: 1 /* c */, b: 2}')"},
		{id: "json5.hex", sql: "SELECT json('{a: 0x1F}'), json('{a: 0b101}'), json('{a: 0o17}')"},
		{id: "json5.numbers", sql: "SELECT json('{a: +1, b: -1, c: .5, d: 1., e: 1e2, f: 1e+2, g: 1e-2}')"},
		{id: "json5.trailing", sql: "SELECT json('[1, 2, 3,]'), json('{a: 1,}')"},
		{id: "json5.extra", sql: "SELECT json('{a: Infinity}'), json('{a: -Infinity}'), json('{a: NaN}')"},
		{id: "json5.unescaped", sql: "SELECT json(\"['x']\"), json('[\"a\\u0041\"]'), json('[\"a\\x41\"]'), json('[\"a\\q\"]')"},
		{id: "json5.array_elide", sql: "SELECT json('[1, , 3]')"},
		{id: "json5.valid", sql: "SELECT json_valid('{a: 1}'), json_valid('{a: 1}', 2), json_valid('// c\n[1]', 2), json_valid('{a: 0x1}', 2), json_valid('{a: 01}', 2)"},
		{id: "json5.preserve", sql: "SELECT json_extract('{a: 1, b: [2,]}', '$.b[0]')"},
		{id: "json5.set", sql: "SELECT json_set('{a: 1}', '$.b', 2)"},
	}

	for _, c := range cases {
		compareSuccessOrError(t, ctx, "json1."+c.id, referenceClient, cbsClient,
			protocol.Request{Op: "query", SQL: c.sql})
	}
}
