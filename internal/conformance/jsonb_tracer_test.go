package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_JSONB sweeps the JSONB surface: byte-exact blobs,
// jsonb_* functions, JSONB-aware text functions and the json_each /
// json_tree / jsonb_each / jsonb_tree table-valued functions.
func TestReferenceTracer_JSONB(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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
		// ---- jsonb(): byte-exact encoding. ----
		{id: "jsonb.basic", sql: "SELECT hex(jsonb('{\"a\":1}')), hex(jsonb('[1,2.5,\"x\",true,null]')), hex(jsonb('{}')), hex(jsonb('[]'))"},
		{id: "jsonb.escapes", sql: "SELECT hex(jsonb('\"a\\\\nb\"')), hex(jsonb('\"\\\\u0041\"')), hex(jsonb('\"\\\\x41\"')), hex(jsonb('\"\\\\v\"')), hex(jsonb('\"\\\\0\"'))"},
		{id: "jsonb.numbers", sql: "SELECT hex(jsonb('1.')), hex(jsonb('.5')), hex(jsonb('+1.5')), hex(jsonb('-0x10')), hex(jsonb('5.e3')), hex(jsonb('1e999'))"},
		{id: "jsonb.specials", sql: "SELECT hex(jsonb('NaN')), hex(jsonb('Infinity')), hex(jsonb('-Infinity')), hex(jsonb('9e999'))"},
		{id: "jsonb.json5", sql: "SELECT hex(jsonb('{a:1,}')), hex(jsonb(\"'single'\")), hex(jsonb('{\"a\\\\u0041\":1}'))"},
		{id: "jsonb.types", sql: "SELECT hex(jsonb(1)), hex(jsonb(5.5)), hex(jsonb('txt' COLLATE NOCASE)), hex(jsonb(NULL))"},
		{id: "jsonb.idempotent", sql: "SELECT hex(jsonb(jsonb('{\"a\":1}')))"},
		{id: "jsonb.blob_bad", sql: "SELECT jsonb(x'0102')"},
		{id: "jsonb.bigint", sql: "SELECT hex(jsonb('123456789012345678901234567890'))"},

		// ---- jsonb_extract(). ----
		{id: "bextract.scalar", sql: "SELECT jsonb_extract('{\"a\":1}', '$.a'), jsonb_extract('[1,2]', '$[0]'), jsonb_extract('{\"a\":\"x\\\\u0041\"}', '$.a'), jsonb_extract('{\"a\":true}', '$.a'), jsonb_extract('{\"a\":null}', '$.a')"},
		{id: "bextract.composite", sql: "SELECT hex(jsonb_extract('{\"a\":{\"b\":2}}', '$.a')), hex(jsonb_extract('{\"a\":[1,2]}', '$.a')), hex(jsonb_extract('{\"a\":1}', '$'))"},
		{id: "bextract.missing", sql: "SELECT jsonb_extract('{\"a\":1}', '$.b'), jsonb_extract('[1,2]', '$[5]'), jsonb_extract('{\"a\":1}', '$.a.b')"},
		{id: "bextract.multi", sql: "SELECT hex(jsonb_extract('{\"a\":1}', '$.a', '$.b')), hex(jsonb_extract('[1,2]', '$[0]', '$[1]'))"},
		{id: "bextract.null", sql: "SELECT jsonb_extract(NULL, '$.a')"},
		{id: "bextract.blob_input", sql: "SELECT jsonb_extract(jsonb('{\"a\":1}'), '$.a'), hex(jsonb_extract(jsonb('{\"a\":[1,2]}'), '$.a'))"},

		// ---- jsonb_set / insert / replace / remove. ----
		{id: "bset.new", sql: "SELECT hex(jsonb_set('{}', '$.a', 42)), hex(jsonb_set('{}', '$.a', 2.0)), hex(jsonb_set('{}', '$.a', 'txt')), hex(jsonb_set('{}', '$.a', NULL))"},
		{id: "bset.overwrite", sql: "SELECT hex(jsonb_set('{\"a\":1}', '$.a', 5)), hex(jsonb_set('{\"a\":1}', '$.a', 'x'))"},
		{id: "bset.deep", sql: "SELECT hex(jsonb_set('{\"a\":1}', '$.b.c', 5)), hex(jsonb_set('{\"a\":[1,2]}', '$.a[0]', 9)), hex(jsonb_set('{\"a\":1}', '$.a[0]', 9))"},
		{id: "bset.blob_value", sql: "SELECT hex(jsonb_set('{}', '$.a', jsonb('{\"x\":1}'))), hex(jsonb_set('{\"a\":1}', '$.b', jsonb('[1,2]')))"},
		{id: "bset.root", sql: "SELECT hex(jsonb_set('{\"a\":1}', '$', 5)), hex(jsonb_set('{\"a\":1}', NULL, 5))"},
		{id: "bset.multi", sql: "SELECT hex(jsonb_set('{\"a\":1}', '$.b', 2, '$.c', 3)), hex(jsonb_set('{\"a\":1}', '$.a', 2, '$.b', 3))"},
		{id: "breplace.missing", sql: "SELECT hex(jsonb_replace('{\"a\":1}', '$.b', 5)), hex(jsonb_replace('{\"a\":1}', '$.a', 5))"},
		{id: "binsert.exists", sql: "SELECT hex(jsonb_insert('{\"a\":1}', '$.a', 5)), hex(jsonb_insert('[1,2]', '$[1]', 9)), hex(jsonb_insert('[1,2]', '$[5]', 9))"},
		{id: "binsert.new", sql: "SELECT hex(jsonb_insert('{\"a\":1}', '$.b', 5)), hex(jsonb_insert('[1,2]', '$[2]', 9)), hex(jsonb_insert('[1,2]', '$[#]', 9))"},
		{id: "bremove", sql: "SELECT hex(jsonb_remove('{\"a\":1,\"b\":2}', '$.a')), hex(jsonb_remove('[1,2,3]', '$[1]')), hex(jsonb_remove('[1,2,3]', '$[9]'))"},
		{id: "bremove.root", sql: "SELECT jsonb_remove('{\"a\":1}', '$'), hex(jsonb_remove('{\"a\":1,\"b\":2}', '$.a', '$.b'))"},
		{id: "bedits.odd", sql: "SELECT jsonb_set('{\"a\":1}', '$.x')"},
		{id: "bedits.badpath", sql: "SELECT jsonb_set('{\"a\":1}', 'x', 5)"},

		// ---- jsonb_patch(). ----
		{id: "bpatch.merge", sql: "SELECT hex(jsonb_patch('{\"a\":1,\"b\":2}', '{\"b\":9,\"c\":3}')), hex(jsonb_patch('{\"a\":1}', '{}'))"},
		{id: "bpatch.delete", sql: "SELECT hex(jsonb_patch('{\"a\":1}', '{\"a\":null}')), hex(jsonb_patch('{\"a\":1}', 'null'))"},
		{id: "bpatch.scalar_target", sql: "SELECT hex(jsonb_patch('1', '{\"a\":1}')), hex(jsonb_patch('1', '{}'))"},
		{id: "bpatch.nested", sql: "SELECT hex(jsonb_patch('{\"a\":{\"b\":1}}', '{\"a\":{\"b\":2,\"c\":3}}')), hex(jsonb_patch('{\"a\":1}', '{\"a\":{\"b\":2}}'))"},
		{id: "bpatch.blob_input", sql: "SELECT hex(jsonb_patch(jsonb('{\"a\":1}'), jsonb('{\"b\":2}')))"},

		// ---- jsonb_array / jsonb_object. ----
		{id: "barray", sql: "SELECT hex(jsonb_array(1, 'x', 2.5, NULL)), hex(jsonb_array()), hex(jsonb_array(jsonb('{\"a\":1}')))"},
		{id: "bobject", sql: "SELECT hex(jsonb_object('a', 1, 'b', 'x')), hex(jsonb_object()), hex(jsonb_object('a', jsonb('[1]')))"},
		{id: "bobject.odd", sql: "SELECT jsonb_object('a')"},
		{id: "bobject.null_label", sql: "SELECT hex(jsonb_object(NULL, 1)), hex(jsonb_object('a', NULL))"},
		{id: "barray.blob", sql: "SELECT jsonb_array(x'0102')"},

		// ---- jsonb group aggregates. ----
		{id: "bgroup_array", sql: "SELECT hex(jsonb_group_array(x)) FROM (SELECT 1 x UNION ALL SELECT 2) s"},
		{id: "bgroup_array_null", sql: "SELECT hex(jsonb_group_array(x)) FROM (SELECT NULL x UNION ALL SELECT 1) s"},
		{id: "bgroup_array_empty", sql: "SELECT hex(jsonb_group_array(x)) FROM (SELECT 1 x) s WHERE 0"},
		{id: "bgroup_object", sql: "SELECT hex(jsonb_group_object('a', x)) FROM (SELECT 1 x UNION ALL SELECT 2) s"},
		{id: "bgroup_object_null", sql: "SELECT hex(jsonb_group_object(NULL, x)) FROM (SELECT 1 x) s"},
		{id: "bgroup_nofrom", sql: "SELECT hex(jsonb_group_array(NULL)), hex(jsonb_group_object('a', 1))"},
		{id: "group_array_text", sql: "SELECT json_group_array(x) FROM (SELECT 1 x UNION ALL SELECT 2) s"},
		{id: "group_object_text", sql: "SELECT json_group_object('a', x) FROM (SELECT 1 x UNION ALL SELECT 2) s"},
		{id: "group_array_distinct", sql: "SELECT json_group_array(DISTINCT x) FROM (SELECT 1 x UNION ALL SELECT 1 UNION ALL SELECT 2) s"},

		// ---- JSONB-aware text functions. ----
		{id: "json_on_blob", sql: "SELECT json(jsonb('{\"a\":1}')), json_type(jsonb('{\"a\":[1,2]}')), json_type(jsonb('{\"a\":1}'), '$.a')"},
		{id: "arrlen_on_blob", sql: "SELECT json_array_length(jsonb('[1,2,3]')), json_array_length(jsonb('{\"a\":[1,2]}'), '$.a'), json_array_length(jsonb('1'))"},
		{id: "quote_on_blob", sql: "SELECT json_quote(jsonb('{\"a\":1}')), json_quote(jsonb('\"x\"')), json_quote(jsonb('1'))"},
		{id: "pretty_on_blob", sql: "SELECT json_pretty(jsonb('{\"a\":[1,2]}'))"},
		{id: "errpos_on_blob", sql: "SELECT json_error_position(x'4c17'), json_error_position(x'4c17611331')"},
		{id: "valid_on_blob", sql: "SELECT json_valid(jsonb('{\"a\":1}')), json_valid(x'4c17')"},
		{id: "extract_on_blob", sql: "SELECT json_extract(jsonb('{\"a\":1}'), '$.a'), json_extract(jsonb('{\"a\":1}'), '$'), json_extract(jsonb('{\"a\":1}'), '$.a', '$.b')"},
		{id: "set_on_blob", sql: "SELECT json_set(jsonb('{\"a\":1}'), '$.b', 2), json_remove(jsonb('{\"a\":1,\"b\":2}'), '$.a'), json_patch(jsonb('{\"a\":1}'), '{\"b\":2}')"},
		{id: "json_text_float", sql: "SELECT json_array(2.0), json_array(1e21), json_quote(2.0)"},

		// ---- json_each / json_tree table functions. ----
		{id: "jeach.array", sql: "SELECT key, value, type, atom, id, parent, fullkey, path, rowid FROM json_each('[10,20,30]')"},
		{id: "jeach.object", sql: "SELECT key, value, type, atom, id, parent, fullkey, path FROM json_each('{\"a\":1,\"b\":[2,3]}')"},
		{id: "jeach.scalar", sql: "SELECT key, value, type, atom, id, parent, fullkey, path FROM json_each('5')"},
		{id: "jeach.null_root", sql: "SELECT key, value, type FROM json_each('null')"},
		{id: "jeach.path", sql: "SELECT key, value, type, id, parent, fullkey, path FROM json_each('{\"a\":{\"b\":2}}', '$.a')"},
		{id: "jeach.path_arr", sql: "SELECT key, value FROM json_each('[10,20]', '$[1]')"},
		{id: "jeach.path_missing", sql: "SELECT count(*) FROM json_each('[10,20]', '$[5]'), count(*) FROM json_each('{\"a\":1}', '$')"},
		{id: "jeach.null", sql: "SELECT count(*) FROM json_each(NULL), count(*) FROM json_each('{}')"},
		{id: "jeach.malformed", sql: "SELECT count(*) FROM json_each('{bad')"},
		{id: "jeach.escaped_value", sql: "SELECT value, type FROM json_each('{\"a\":\"x\\\\u0041\"}')"},
		{id: "jeach.quoted_keys", sql: "SELECT key, fullkey FROM json_tree('{\"a b\":1,\"c-d\":2,\"1x\":3}')"},
		{id: "jtree", sql: "SELECT key, value, type, atom, id, parent, fullkey, path FROM json_tree('{\"a\":[1,{\"b\":2}]}')"},
		{id: "jtree.path", sql: "SELECT key, value, type, id, parent, fullkey, path FROM json_tree('{\"a\":[1,{\"b\":2}]}', '$.a[1]')"},
		{id: "jtree.types", sql: "SELECT type, count(*) FROM json_tree('[1,true,null,\"s\",1.5]') GROUP BY type ORDER BY type"},
		{id: "jeach.join", sql: "SELECT e.key, e.value FROM json_each('{\"a\":1,\"b\":2}') e JOIN (SELECT 1 n) t ON t.n = e.value"},
		{id: "jtree_blob_input", sql: "SELECT hex(value) FROM json_tree(jsonb('{\"a\":[1,2]}'))"},
		{id: "jtree_jsonb_values", sql: "SELECT key, hex(value) FROM jsonb_tree('{\"a\":[1,2]}')"},
		{id: "jeach_blob_input", sql: "SELECT key, value FROM jsonb_each(jsonb('{\"a\":[1,2]}'))"},
		{id: "jeach.aggregate", sql: "SELECT count(*), sum(value) FROM json_each('[1,2,3]')"},
	}
	for _, tc := range cases {
		compareSuccessOrError(t, ctx, "jsonb."+tc.id, referenceClient, cbsClient,
			protocol.Request{Op: "query", SQL: tc.sql})
	}
}
