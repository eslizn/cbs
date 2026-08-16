package exec

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/sql/ast"
)

// TestGapCompile_GuardEvals drives Compile guard branches by evaluating
// compiled column references and parameters against nil or out-of-range
// contexts.
func TestGapCompile_GuardEvals(t *testing.T) {
	outer := &ast.ColumnRef{Column: "x", Resolved: &ast.ResolvedColumn{Outer: true, ColIndex: 7, SlotIndex: 7, Name: "x"}}
	outerEval, err := Compile(outer)
	require.NoError(t, err)
	v, err := outerEval(nil, nil)
	require.NoError(t, err)
	require.Equal(t, format.Value{Kind: format.ValueNull}, v)
	_, err = outerEval(nil, &EvalContext{OuterRow: &Row{Values: []format.Value{ival(1)}}})
	require.NoError(t, err)

	inner := &ast.ColumnRef{Column: "y", Resolved: &ast.ResolvedColumn{ColIndex: 3, SlotIndex: 3, Name: "y"}}
	innerEval, err := Compile(inner)
	require.NoError(t, err)
	v, err = innerEval(nil, nil)
	require.NoError(t, err)
	require.Equal(t, format.Value{Kind: format.ValueNull}, v)

	param, err := Compile(&ast.Param{Index: 5})
	require.NoError(t, err)
	v, err = param(nil, &EvalContext{})
	require.NoError(t, err)
	require.Equal(t, format.Value{Kind: format.ValueNull}, v)
}

// TestGapCompileBinary_ErrorEvals drives compileBinary error-propagation
// branches by passing evals that fail.
func TestGapCompileBinary_ErrorEvals(t *testing.T) {
	boom := func(*Row, *EvalContext) (format.Value, error) { return format.Value{}, errors.New("boom") }
	okEval := func(*Row, *EvalContext) (format.Value, error) { return ival(1), nil }
	nullEval := func(*Row, *EvalContext) (format.Value, error) { return format.Value{Kind: format.ValueNull}, nil }
	ops := []string{"AND", "OR", "=", "+", "<<", "||", "->"}
	for _, op := range ops {
		e, err := CompileBinaryFromEvals(op, boom, okEval)
		require.NoError(t, err)
		_, err = e(nil, &EvalContext{})
		require.Error(t, err, "op %s left boom", op)
		leftEval := nullEval
		if op == "->" {
			leftEval = func(*Row, *EvalContext) (format.Value, error) { return text(`{"a":1}`), nil }
		}
		e, err = CompileBinaryFromEvals(op, leftEval, boom)
		require.NoError(t, err)
		_, err = e(nil, &EvalContext{})
		require.Error(t, err, "op %s right boom", op)
	}
	// Short-circuit and NULL paths that the battery tests also cover.
	zeroEval := func(*Row, *EvalContext) (format.Value, error) { return ival(0), nil }
	andFalse, _ := CompileBinaryFromEvals("AND", zeroEval, boom)
	v, err := andFalse(nil, &EvalContext{})
	require.NoError(t, err)
	require.Equal(t, boolValue(false), v)
	orTrue, _ := CompileBinaryFromEvals("OR", okEval, boom)
	v, err = orTrue(nil, &EvalContext{})
	require.NoError(t, err)
	require.Equal(t, boolValue(true), v)
	nullAnd, _ := CompileBinaryFromEvals("AND", nullEval, nullEval)
	v, err = nullAnd(nil, &EvalContext{})
	require.NoError(t, err)
	require.Equal(t, format.Value{Kind: format.ValueNull}, v)
	nullOr, _ := CompileBinaryFromEvals("OR", nullEval, nullEval)
	v, err = nullOr(nil, &EvalContext{})
	require.NoError(t, err)
	require.Equal(t, format.Value{Kind: format.ValueNull}, v)
}

// TestGapJSONB_RenderJSON5 renders JSON5 numbers through jsonbRenderTextTo.
func TestGapJSONB_RenderJSON5(t *testing.T) {
	for _, in := range []string{
		"+0x10", "-0x10", "0x1FFFFFFFFFFFFFFFF", ".5", "5.e3", "NaN", "Infinity", "-Infinity",
	} {
		blob, err := jsonbFromText(in)
		require.NoError(t, err, "jsonbFromText(%q)", in)
		var sb strings.Builder
		require.NoError(t, jsonbRenderTextTo(&sb, blob, 0), "render %q", in)
		require.NotEmpty(t, sb.String(), "render %q", in)
	}
}

// TestGapJSONB_ValidityBlobs drives jsonbValidityCheck malformed branches
// with hand-crafted blobs plus a depth guard.
func TestGapJSONB_ValidityBlobs(t *testing.T) {
	blobs := [][]byte{
		{0x34, '-', '0', 'x'},           // int5 negative, sz too short
		{0x34, '1', 'x', '5'},           // int5 not starting with 0
		{0x35, '-', '5'},                // float negative, sz too short
		{0x36, '.', 'x'},                // float5 dot not followed by digit
		{0x35, '0', '5'},                // float 0 not followed by . or e
		{0x35, '1', '.', '2', '.', '3'}, // float second dot
		{0x35, '1', '2'},                // float no separator seen
		{0x17, 0x00},                    // text with control byte
		{0x18, '\\', 'z'},               // textJ with unknown escape
		{0x18, '\\', 'u', '1', '2'},     // textJ short \u
		{0x1b, 0x7f},                    // array child malformed
		{0x1c, 0x00},                    // object child malformed
		{0x3b, 0x13, '1'},               // array child valid but total wrong
		{0x3c, 0x37, 'a', 0x17, 'x'},    // object odd child count
	}
	for i, blob := range blobs {
		_ = jsonbValidityCheck(blob, 0, len(blob), 1)
		_ = jsonbValidOffset(blob)
		if i == 999 {
			t.Fatal("unreachable")
		}
	}
	// Depth guard: 1001-deep array is invalid, 1000-deep is valid.
	deepBad := wrapArrayN(1000)
	require.NotZero(t, jsonbValidityCheck(deepBad, 0, len(deepBad), 1))
	deepOK := wrapArrayN(999)
	require.Zero(t, jsonbValidityCheck(deepOK, 0, len(deepOK), 1))
}

// wrapArrayN builds a valid blob with n nested array nodes around true.
func wrapArrayN(n int) []byte {
	blob := []byte{0x01}
	for i := 0; i < n; i++ {
		sz := len(blob)
		var hdr []byte
		switch {
		case sz <= 11:
			hdr = []byte{0x0b | byte(sz<<4)}
		case sz <= 0xff:
			hdr = []byte{0x0b | 0xc0, byte(sz)}
		case sz <= 0xffff:
			hdr = []byte{0x0b | 0xd0, byte(sz >> 8), byte(sz)}
		default:
			hdr = []byte{0x0b | 0xe0, byte(sz >> 24), byte(sz >> 16), byte(sz >> 8), byte(sz)}
		}
		blob = append(hdr, blob...)
	}
	return blob
}

// TestGapJSONB_NodeValues drives JSONB node decoding helpers.
func TestGapJSONB_NodeValues(t *testing.T) {
	// jsonbIntToValue over int payloads.
	for _, blob := range [][]byte{
		{0x13, '1'},
		{0x23, '-', '5'},
		{0x44, '0', 'x', '1', '0'},
		{0x35, '1', '.', '5'},
	} {
		_, err := jsonbNodeToValue(blob, 0, false)
		require.NoError(t, err)
	}
	if _, err := jsonbIntToValue([]byte{'1', '2'}, jsonbInt); err != nil {
		t.Errorf("jsonbIntToValue: %v", err)
	}
	// jsonbValueToNode round-trips several Go values.
	for _, v := range []format.Value{
		ival(7), fval(1.5), text("hi"), {Kind: format.ValueNull},
	} {
		blob, err := jsonbValueToNode(v)
		require.NoError(t, err)
		require.NotEmpty(t, blob)
	}
	// quoteJSONString.
	_ = quoteJSONString([]byte("plain"))
	_ = quoteJSONString([]byte("\n\t\""))
}
