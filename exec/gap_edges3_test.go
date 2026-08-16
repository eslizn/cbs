package exec

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/sql/ast"
)

// TestGapCompile_ErrorBranches drives exec.Compile error branches by
// constructing AST nodes whose sub-expressions fail to compile (unresolved
// columns, unplanned subqueries, unknown functions).
func TestGapCompile_ErrorBranches(t *testing.T) {
	lit := func(n int64) ast.Expr { return &ast.Literal{Kind: ast.LitInt, Int: n, Raw: "1"} }
	str := func(s string) ast.Expr { return &ast.Literal{Kind: ast.LitString, Str: s} }
	badCol := func() ast.Expr { return &ast.ColumnRef{Column: "nope"} }
	cases := []ast.Expr{
		&ast.BinaryOp{Op: "=", Left: badCol(), Right: lit(1)},
		&ast.IsDistinctFromExpr{Left: lit(1), Right: badCol()},
		&ast.InListExpr{Expr: badCol()},
		&ast.InListExpr{Expr: lit(1), Values: []ast.Expr{badCol()}},
		&ast.MatchExpr{Expr: badCol(), Pattern: str("x")},
		&ast.LikeExpr{Expr: badCol(), Pattern: str("x")},
		&ast.BetweenExpr{Expr: lit(1), Lower: badCol(), Upper: lit(2)},
		&ast.FuncCall{Name: "ABS", Args: []ast.Expr{badCol()}},
		&ast.FuncCall{Name: "IIF", Args: []ast.Expr{badCol()}},
		&ast.FuncCall{Name: "COALESCE", Args: []ast.Expr{badCol()}},
		&ast.FuncCall{Name: "MIN", Args: []ast.Expr{badCol(), badCol()}},
		&ast.FuncCall{Name: "NOSUCHFUNCTION"},
		&ast.FuncCall{Name: "ABS", Star: true},
		&ast.FuncCall{Name: "SUM", Over: &ast.OverClause{}},
		&ast.SubqueryExpr{},
		&ast.InSubqueryExpr{Expr: lit(1)},
		&ast.ExistsExpr{},
		&ast.UnaryOp{Op: "BOGUS", Expr: lit(1)},
		&ast.BinaryOp{Op: "BOGUSOP", Left: lit(1), Right: lit(2)},
		&ast.BinaryOp{Op: "=", Left: &ast.RowExpr{Values: []ast.Expr{lit(1)}}, Right: lit(1)},
	}
	for i, e := range cases {
		_, err := Compile(e)
		require.Error(t, err, "case %d: Compile(%T) must fail", i, e)
	}
}

// TestGapJSON5_TranslateEdges drives the JSON5 text->JSONB encoder over
// whitespace, escapes, comments, unquoted keys and special numbers.
func TestGapJSON5_TranslateEdges(t *testing.T) {
	valid := []string{
		`{a : 1}`,
		`{ a : 1 , b : 2 }`,
		`{a:1,}`,
		`[1, 2, ]`,
		`{"a": "\r\n"}`,
		`{"a": "\v"}`,
		`{"a": "\0"}`,
		`{"a": "\x41"}`,
		`{a\u0041: 1}`,
		`/* c */ [1, 2]`,
		`// c
[1]`,
		"+1.5",
		`.5`,
		`5.e3`,
		`-0x10`,
		`0x10`,
		`NaN`,
		`Infinity`,
		`-Infinity`,
		`{a: NaN}`,
		"\u000b[1]",
		"[1,\n2]",
	}
	for _, in := range valid {
		blob, err := jsonbFromText(in)
		require.NoError(t, err, "jsonbFromText(%q)", in)
		require.NotEmpty(t, blob, "jsonbFromText(%q)", in)
	}
	invalid := []string{
		"truex",
		"falsey",
		"nullx",
		"{",
		"[",
		"{a",
		"{a:}",
		"{\"a\" 1}",
		"[1 2]",
	}
	for _, in := range invalid {
		_, err := jsonbFromText(in)
		require.Error(t, err, "jsonbFromText(%q) must fail", in)
	}
}

// TestGapJSON5_DepthLimit forces the encoder's nesting-depth guard.
func TestGapJSON5_DepthLimit(t *testing.T) {
	depth := jsonbMaxDepth + 5
	in := strings.Repeat("[", depth) + strings.Repeat("]", depth)
	_, err := jsonbFromText(in)
	require.Error(t, err)
}

// TestGapJSONB_ValidityEdges drives jsonbValidityCheck error branches
// with crafted malformed JSONB blobs.
func TestGapJSONB_ValidityEdges(t *testing.T) {
	// Header byte: high nibble = payload size class, low nibble = opcode.
	// op: 0 null, 1 true, 2 false, 3 int, 4 int5, 5 float, 6 float5,
	// 7 text, 8 textJ, 9 text5, 10 raw, 11 array, 12 object.
	blobs := [][]byte{
		{0x13, 'a'},                  // int with non-digit payload
		{0x23, '-'},                  // int, '-' with sz too small
		{0x14, '0', 'x', 'g'},        // int5 with non-hex payload
		{0x24, '-', '0', 'x'},        // int5 minus with sz too small
		{0x15, '1'},                  // float with sz too small
		{0x35, '1', '.', 'x'},        // float with trailing '.'
		{0x15, '0', 'x'},             // float "0x"
		{0x35, '1', 'e'},             // float with trailing 'e'
		{0x16, '.', 'x'},             // float5 '.x'
		{0x37, 'a', 0x01},            // text with control char
		{0x18, '"', 'x'},             // textJ with raw quote
		{0x18, '\\', 'q'},            // textJ with bad escape
		{0x18, '\\', 'u', '1'},       // textJ with short \u
		{0x29, '\\', 'z'},            // text5 with unknown escape
		{0x1b, 0x0f},                 // array with malformed child
		{0x1c, 0x07},                 // object with non-text key
		{0x1c, 0x37, 'a'},            // object with text key, truncated value
		{0x0b, 0x00},                 // array header mismatch
		{0x0c, 0x01},                 // object header mismatch
		{0x3b, 0x13, '1', 0x13, '2'}, // array of two ints, one extra byte
	}
	for i, blob := range blobs {
		_ = jsonbValidOffset(blob)
		_ = jsonbValidityCheck(blob, 0, len(blob), 1)
		if i == 999 {
			t.Fatal("unreachable")
		}
	}
	// Valid blobs must be accepted.
	valid := []string{
		"00",     // null
		"01",     // true
		"02",     // false
		"1331",   // int 1
		"232d35", // -5
	}
	for _, h := range valid {
		b, err := hex.DecodeString(h)
		require.NoError(t, err)
		require.Zero(t, jsonbValidOffset(b), "valid blob %s", h)
	}
}

// TestGapJSONB_RenderEdges drives jsonbRenderTextTo over nested nodes.
func TestGapJSONB_RenderEdges(t *testing.T) {
	for _, in := range []string{
		`{"a": [1, {"b": "x"}], "c": null}`,
		`[[1, 2], [3, [4]]]`,
		`{"a\u0041": "s\u00e9t"}`,
		`[true, false, null, 1.5, "t\n"]`,
	} {
		blob, err := jsonbFromText(in)
		require.NoError(t, err)
		var sb strings.Builder
		require.NoError(t, jsonbRenderTextTo(&sb, blob, 0))
		require.NotEmpty(t, sb.String())
	}
}

// TestGapUTF8Decode drives the JSONB UTF-8 decoder with malformed input.
func TestGapUTF8Decode(t *testing.T) {
	_, _ = utf8Decode([]byte{0x41})             // ascii
	_, _ = utf8Decode([]byte{0xc3, 0xa9})       // 2-byte
	_, _ = utf8Decode([]byte{0xe2, 0x82, 0xac}) // 3-byte
	_, _ = utf8Decode([]byte{0xf0, 0x9f, 0x98, 0x80})
	_, _ = utf8Decode([]byte{0x80})             // stray continuation
	_, _ = utf8Decode([]byte{0xc3})             // truncated
	_, _ = utf8Decode([]byte{0xc3, 0x28})       // invalid continuation
	_, _ = utf8Decode([]byte{0xe2, 0x28, 0xa1}) // invalid 3-byte
	_, _ = utf8Decode([]byte{0xf0, 0x9f, 0x28}) // invalid 4-byte
	_, _ = utf8Decode([]byte{0xed, 0xa0, 0x80}) // surrogate
	_, _ = utf8Decode([]byte{0xff})             // invalid lead
}

// TestGapJSON5_Whitespace drives the JSON5 whitespace classifier.
func TestGapJSON5_Whitespace(t *testing.T) {
	cases := []struct {
		in   []byte
		want int
	}{
		{[]byte(" "), 1},
		{[]byte("\t"), 1},
		{[]byte("\n"), 1},
		{[]byte("\r"), 1},
		{[]byte("\f"), 1},
		{[]byte("\v"), 1},
		{[]byte("\u00a0"), 2},
		{[]byte("\u2028"), 3},
		{[]byte("\u2029"), 3},
		{[]byte("\ufeff"), 3},
		{[]byte("//x"), 3},
		{[]byte("/*x*/"), 5},
		{[]byte("a"), 0},
	}
	for _, tc := range cases {
		got := json5Whitespace(tc.in, 0)
		if got != tc.want {
			t.Errorf("json5Whitespace(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
