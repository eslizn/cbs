package exec

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/eslizn/cbs/engine/format"
)

// jsonbHex encodes JSON text to a blob and returns hex (test helper).
func jsonbHex(t *testing.T, text string) []byte {
	t.Helper()
	blob, err := jsonbFromText(text)
	if err != nil {
		t.Fatalf("jsonbFromText(%q): %v", text, err)
	}
	return blob
}

// TestJSONBSetEdits checks jsonb_set/replace/insert/remove byte-exactness
// against values captured from the reference runner.
func TestJSONBSetEdits(t *testing.T) {
	cases := []struct {
		name string
		mode int
		doc  string
		path string
		val  format.Value
		want string
	}{
		{"set float", jsonbEditSet, "{}", "$.a", format.Value{Kind: format.ValueFloat, Float: 2.0}, "6c1a6135322e30"},
		{"set text", jsonbEditSet, "{}", "$.a", format.Value{Kind: format.ValueText, Bytes: []byte("txt")}, "6c1a613a747874"},
		{"set blob", jsonbEditSet, "{}", "$.a", format.Value{Kind: format.ValueBlob, Bytes: jsonbHex(t, `{"a":1}`)}, "7c1a614c17611331"},
		{"set int", jsonbEditSet, "{}", "$.a", format.Value{Kind: format.ValueInt, Int: 42}, "5c1a61233432"},
		{"set null", jsonbEditSet, "{}", "$.a", format.Value{Kind: format.ValueNull}, "3c1a6100"},
		{"set deep", jsonbEditSet, `{"a":1}`, "$.b.c", format.Value{Kind: format.ValueInt, Int: 5}, "bc176113311a624c1a631335"},
		{"set overwrite", jsonbEditSet, `{"a":1}`, "$.a", format.Value{Kind: format.ValueInt, Int: 5}, "4c17611335"},
		{"replace missing", jsonbEditReplace, `{"a":1}`, "$.b", format.Value{Kind: format.ValueInt, Int: 5}, "4c17611331"},
		{"insert exists", jsonbEditInsert, `{"a":1}`, "$.a", format.Value{Kind: format.ValueInt, Int: 5}, "4c17611331"},
		{"insert new", jsonbEditInsert, `{"a":1}`, "$.b", format.Value{Kind: format.ValueInt, Int: 5}, "8c176113311a621335"},
		{"insert arr exists", jsonbEditInsert, `[1,2]`, "$[1]", format.Value{Kind: format.ValueInt, Int: 9}, "4b13311332"},
		{"insert arr beyond", jsonbEditInsert, `[1,2]`, "$[5]", format.Value{Kind: format.ValueInt, Int: 9}, "4b13311332"},
		{"insert arr end", jsonbEditInsert, `[1,2]`, "$[2]", format.Value{Kind: format.ValueInt, Int: 9}, "6b133113321339"},
		{"insert arr hash", jsonbEditInsert, `[1,2]`, "$[#]", format.Value{Kind: format.ValueInt, Int: 9}, "6b133113321339"},
		{"remove key", jsonbEditRemove, `{"a":1,"b":2}`, "$.a", format.Value{}, "4c17621332"},
		{"remove arr", jsonbEditRemove, `[1,2,3]`, "$[1]", format.Value{}, "4b13311333"},
		{"remove beyond", jsonbEditRemove, `[1,2,3]`, "$[9]", format.Value{}, "6b133113321333"},
		{"remove missing", jsonbEditRemove, `{"a":1}`, "$.x", format.Value{}, "4c17611331"},
	}
	for _, tc := range cases {
		doc := jsonbHex(t, tc.doc)
		var v []byte
		var err error
		if tc.mode == jsonbEditRemove {
			v = nil
		} else {
			v, err = jsonbValueToNode(tc.val)
			if err != nil {
				t.Fatalf("%s: valueToNode: %v", tc.name, err)
			}
		}
		var got []byte
		if tc.mode == jsonbEditRemove {
			paths := []string{tc.path}
			got, _, err = jsonbRemoveEdits(doc, paths)
		} else {
			got, err = jsonbEdit(doc, tc.path, v, tc.mode)
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if h := hex.EncodeToString(got); h != tc.want {
			t.Errorf("%s = %s, want %s", tc.name, h, tc.want)
		}
	}
}

func TestJSONArrayInsert(t *testing.T) {
	cases := []struct {
		name    string
		fn      string
		args    []format.Value
		want    string
		wantErr string
	}{
		{
			name: "1-arg normalize",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{{Kind: format.ValueText, Bytes: []byte(`[ 1 , 2 ]`)}},
			want: `[1,2]`,
		},
		{
			name: "insert front",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`[1,2,3]`)},
				{Kind: format.ValueText, Bytes: []byte(`$[0]`)},
				{Kind: format.ValueInt, Int: 0},
			},
			want: `[0,1,2,3]`,
		},
		{
			name: "insert middle and hash",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`[1,3]`)},
				{Kind: format.ValueText, Bytes: []byte(`$[1]`)},
				{Kind: format.ValueInt, Int: 2},
				{Kind: format.ValueText, Bytes: []byte(`$[#]`)},
				{Kind: format.ValueInt, Int: 4},
			},
			want: `[1,2,3,4]`,
		},
		{
			name: "insert negative hash-1",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`[1,2,3]`)},
				{Kind: format.ValueText, Bytes: []byte(`$[#-1]`)},
				{Kind: format.ValueText, Bytes: []byte(`x`)},
			},
			want: `[1,2,"x",3]`,
		},
		{
			name: "insert null value",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`[1,2]`)},
				{Kind: format.ValueText, Bytes: []byte(`$[1]`)},
				{Kind: format.ValueNull},
			},
			want: `[1,null,2]`,
		},
		{
			name: "auto-vivify missing object array",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`{}`)},
				{Kind: format.ValueText, Bytes: []byte(`$.a[0]`)},
				{Kind: format.ValueInt, Int: 10},
			},
			want: `{"a":[10]}`,
		},
		{
			name: "out of range noop",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`[1,2]`)},
				{Kind: format.ValueText, Bytes: []byte(`$[9]`)},
				{Kind: format.ValueInt, Int: 99},
			},
			want: `[1,2]`,
		},
		{
			name: "null path skipped",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`[1,2]`)},
				{Kind: format.ValueNull},
				{Kind: format.ValueInt, Int: 99},
			},
			want: `[1,2]`,
		},
		{
			name: "jsonb input and output",
			fn:   "JSONB_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueBlob, Bytes: jsonbHex(t, `{"a":[1,3]}`)},
				{Kind: format.ValueText, Bytes: []byte(`$.a[1]`)},
				{Kind: format.ValueInt, Int: 2},
			},
			want: `{"a":[1,2,3]}`,
		},
		{
			name: "json text on jsonb input",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueBlob, Bytes: jsonbHex(t, `[1,3]`)},
				{Kind: format.ValueText, Bytes: []byte(`$[1]`)},
				{Kind: format.ValueInt, Int: 2},
			},
			want: `[1,2,3]`,
		},
		{
			name: "error root path",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`[1]`)},
				{Kind: format.ValueText, Bytes: []byte(`$`)},
				{Kind: format.ValueInt, Int: 2},
			},
			wantErr: "not an array element: '$'",
		},
		{
			name: "error existing object key",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`{"a":1}`)},
				{Kind: format.ValueText, Bytes: []byte(`$.a`)},
				{Kind: format.ValueInt, Int: 2},
			},
			wantErr: "not an array element: '$.a'",
		},
		{
			name: "error missing object key",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`{}`)},
				{Kind: format.ValueText, Bytes: []byte(`$.b`)},
				{Kind: format.ValueInt, Int: 2},
			},
			wantErr: "not an array element: '$.b'",
		},
		{
			name: "error even args",
			fn:   "JSON_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`[1]`)},
				{Kind: format.ValueText, Bytes: []byte(`$[0]`)},
			},
			wantErr: "json_array_insert() needs an odd number of arguments",
		},
		{
			name: "jsonb error even args",
			fn:   "JSONB_ARRAY_INSERT",
			args: []format.Value{
				{Kind: format.ValueText, Bytes: []byte(`[1]`)},
				{Kind: format.ValueText, Bytes: []byte(`$[0]`)},
			},
			wantErr: "jsonb_array_insert() needs an odd number of arguments",
		},
	}
	for _, tc := range cases {
		got, err := jsonFunc(tc.fn, tc.args)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err=%v, want containing %q", tc.name, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected err: %v", tc.name, err)
			continue
		}
		if tc.fn == "JSONB_ARRAY_INSERT" {
			text, err := jsonbRenderText(got.Bytes)
			if err != nil {
				t.Errorf("%s: render: %v", tc.name, err)
				continue
			}
			if text != tc.want {
				t.Errorf("%s = %s, want %s", tc.name, text, tc.want)
			}
		} else {
			if string(got.Bytes) != tc.want {
				t.Errorf("%s = %s, want %s", tc.name, string(got.Bytes), tc.want)
			}
			if got.Subtype != format.JSONSubtype {
				t.Errorf("%s: subtype=%d, want %d", tc.name, got.Subtype, format.JSONSubtype)
			}
		}
	}
}

// TestJSONBPatch checks the merge-patch port.
func TestJSONBPatch(t *testing.T) {
	cases := []struct {
		name   string
		target string
		patch  string
		want   string
	}{
		{"merge", `{"a":1,"b":2}`, `{"b":9,"c":3}`, "cc0c176113311762133917631333"},
		{"null patch", `{"a":1}`, `null`, "00"},
		{"delete key", `{"a":1}`, `{"a":null}`, "0c"},
		{"scalar target", `1`, `{"a":1}`, "4c17611331"},
		{"nested", `{"a":{"b":1}}`, `{"a":{"b":2,"c":3}}`, "bc17618c1762133217631333"},
		{"array patch value", `{"a":1}`, `{"b":[1,2]}`, "bc1761133117624b13311332"},
		{"no-op patch", `{"a":1}`, `{}`, "4c17611331"},
	}
	for _, tc := range cases {
		target := jsonbHex(t, tc.target)
		patch := jsonbHex(t, tc.patch)
		got, err := jsonbMergePatch(target, 0, patch, 0, 0)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if h := hex.EncodeToString(got); h != tc.want {
			t.Errorf("%s = %s, want %s", tc.name, h, tc.want)
		}
	}
}

// TestJSONBExtractNodes checks path extraction.
func TestJSONBExtractNodes(t *testing.T) {
	blob := jsonbHex(t, `{"a":{"b":2},"c":[10,20]}`)
	cases := []struct {
		path string
		want string // hex of the extracted node; "" for missing
	}{
		{"$", "cc1017614c1762133217636b233130233230"},
		{"$.a", "4c17621332"},
		{"$.a.b", "1332"},
		{"$.c[1]", "233230"},
		{"$.x", ""},
		{"$.c[5]", ""},
		{"$.c[#]", ""},
		{"$[0]", ""},
	}
	for _, tc := range cases {
		node, ok, err := jsonbExtractNodes(blob, tc.path)
		if err != nil {
			t.Errorf("%s: %v", tc.path, err)
			continue
		}
		if !ok {
			if tc.want != "" {
				t.Errorf("%s: missing, want %s", tc.path, tc.want)
			}
			continue
		}
		if h := hex.EncodeToString(node); h != tc.want {
			t.Errorf("%s = %s, want %s", tc.path, h, tc.want)
		}
	}
}

// TestJSONBEditEscapedKeys checks label comparison with escapes.
func TestJSONBEditEscapedKeys(t *testing.T) {
	doc := jsonbHex(t, `{"a\u0041":1}`) // key "aA" encoded as TEXTJ
	got, err := jsonbEdit(doc, `$.a\u0041`, jsonbAppendNodeBytes(jsonbInt, 1, []byte("9")), jsonbEditSet)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hex.EncodeToString(got), "1339") {
		t.Errorf("escaped-key set did not overwrite: %s", hex.EncodeToString(got))
	}
	// A raw key decodes on both sides of the comparison, so "aA"
	// matches the escaped label (SQLite jsonLabelCompareEscaped).
	got2, err := jsonbEdit(doc, `$.aA`, jsonbAppendNodeBytes(jsonbInt, 1, []byte("9")), jsonbEditSet)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hex.EncodeToString(got2), "1339") {
		t.Errorf("raw key should match escaped label: %s", hex.EncodeToString(got2))
	}
	// A literal-backslash label ("a\\u0041" decoded) must NOT match "aA":
	// the reference appends a fresh pair (verified against 3.53.4).
	docLit := jsonbHex(t, `{"a\\u0041":1}`)
	got3, err := jsonbEdit(docLit, `$.aA`, jsonbAppendNodeBytes(jsonbInt, 1, []byte("9")), jsonbEditSet)
	if err != nil {
		t.Fatal(err)
	}
	if h := hex.EncodeToString(got3); h != "cc1088615c5c753030343113312a61411339" {
		t.Errorf("literal-backslash label: %s", h)
	}
}
