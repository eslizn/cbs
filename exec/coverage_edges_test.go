package exec

import (
	"testing"

	"github.com/eslizn/cbs/engine/format"
)

// TestCoverage_AggKindString covers every AggKind String() case.
func TestCoverage_AggKindString(t *testing.T) {
	cases := map[AggKind]string{
		AggCount:           "COUNT",
		AggCountStar:       "COUNT(*)",
		AggSum:             "SUM",
		AggAvg:             "AVG",
		AggMin:             "MIN",
		AggMax:             "MAX",
		AggTotal:           "TOTAL",
		AggGroupConcat:     "GROUP_CONCAT",
		AggJsonGroupArray:  "JSON_GROUP_ARRAY",
		AggJsonGroupObject: "JSON_GROUP_OBJECT",
	}
	for kind, want := range cases {
		if got := kind.String(); got != want {
			t.Errorf("AggKind(%d).String() = %q, want %q", kind, got, want)
		}
	}
	if got := AggKind(99).String(); got != "?" {
		t.Errorf("unknown AggKind String() = %q, want ?", got)
	}
}

// TestCoverage_PrintfDirect drives sqlitePrintf conversion corners that
// are awkward to reach through the SQL interface.
func TestCoverage_PrintfDirect(t *testing.T) {
	cases := []struct {
		format string
		args   []format.Value
	}{
		{"%s", []format.Value{text("hello")}},
		{"%5s", []format.Value{text("hi")}},
		{"%-5s|", []format.Value{text("hi")}},
		{"%.3s", []format.Value{text("hello")}},
		{"%*s", []format.Value{ival(5), text("a")}},
		{"%*s", []format.Value{ival(-5), text("a")}},
		{"%*.*f", []format.Value{ival(8), ival(2), fval(3.14159)}},
		{"%f", []format.Value{fval(3.14)}},
		{"%e", []format.Value{fval(3.14)}},
		{"%g", []format.Value{fval(3.14)}},
		{"%G", []format.Value{fval(3.14)}},
		{"%#g", []format.Value{fval(3.0)}},
		{"%.0f", []format.Value{fval(3.7)}},
		{"%08.2f", []format.Value{fval(3.14159)}},
		{"%,.2f", []format.Value{fval(1234567.891)}},
		{"%+d", []format.Value{ival(42)}},
		{"% d", []format.Value{ival(42)}},
		{"%05d", []format.Value{ival(42)}},
		{"%#x", []format.Value{ival(255)}},
		{"%#X", []format.Value{ival(255)}},
		{"%#o", []format.Value{ival(8)}},
		{"%u", []format.Value{ival(-1)}},
		{"%p", []format.Value{ival(1)}},
		{"%R", []format.Value{ival(21)}},
		{"%c", []format.Value{ival(65)}},
		{"%q", []format.Value{text("it's")}},
		{"%Q", []format.Value{text("it's")}},
		{"%w", []format.Value{text("héllo")}},
		{"%z", []format.Value{ival(1024)}},
		{"%%", nil},
		{"a%b", []format.Value{ival(1)}},
		{"", nil},
		{"%s", []format.Value{{Kind: format.ValueNull}}},
		{"%q", []format.Value{{Kind: format.ValueNull}}},
		{"%Q", []format.Value{{Kind: format.ValueNull}}},
		{"%!f", []format.Value{fval(1.0)}},
		{"%!.2f", []format.Value{fval(1.0)}},
		{"%d", []format.Value{text("12abc")}},
		{"%d", []format.Value{text("")}},
		{"%d", []format.Value{{Kind: format.ValueBlob, Bytes: []byte{0x31, 0x32}}}},
		{"%s", []format.Value{text("\xff\xfe")}},
		{"%1$d", []format.Value{ival(42)}},
	}
	for _, tc := range cases {
		_, _ = sqlitePrintf(tc.format, tc.args)
	}
	// Verify a couple of outputs for regression safety.
	if s, _ := sqlitePrintf("%05d", []format.Value{ival(42)}); s != "00042" {
		t.Errorf("%%05d = %q, want %q", s, "00042")
	}
	if s, _ := sqlitePrintf("%q", []format.Value{text("it's")}); s == "" {
		t.Errorf("%%q returned empty")
	}
}

// TestCoverage_DecodeRune covers the UTF-8 decoder edge cases.
func TestCoverage_DecodeRune(t *testing.T) {
	cases := []struct {
		s    string
		want int
	}{
		{"", 0},
		{"a", 1},
		{"é", 2},
		{"€", 3},
		{"𝄞", 4},
		{"\xff", 1},
		{"\xc3", 1},         // truncated 2-byte
		{"\xc3(", 1},        // invalid continuation
		{"\xe2\x82", 1},     // truncated 3-byte
		{"\xf0\x9d\x84", 1}, // truncated 4-byte
	}
	for _, tc := range cases {
		_, sz := decodeRune(tc.s)
		if sz != tc.want {
			t.Errorf("decodeRune(%q) size = %d, want %d", tc.s, sz, tc.want)
		}
	}
}

// TestCoverage_ValueToInt64Strict covers printf numeric-prefix parsing.
func TestCoverage_ValueToInt64Strict(t *testing.T) {
	if got := valueToInt64Strict(ival(42)); got != 42 {
		t.Errorf("int = %d", got)
	}
	if got := valueToInt64Strict(fval(3.9)); got != 3 {
		t.Errorf("float = %d", got)
	}
	if got := valueToInt64Strict(text("+12abc")); got != 12 {
		t.Errorf("text = %d", got)
	}
	if got := valueToInt64Strict(text("-7")); got != -7 {
		t.Errorf("text - = %d", got)
	}
	if got := valueToInt64Strict(text("abc")); got != 0 {
		t.Errorf("garbage = %d", got)
	}
	if got := valueToInt64Strict(text("12.5e2")); got != 1250 {
		t.Errorf("float prefix = %d", got)
	}
	if got := valueToInt64Strict(format.Value{Kind: format.ValueNull}); got != 0 {
		t.Errorf("null = %d", got)
	}
}

func ival(v int64) format.Value   { return format.Value{Kind: format.ValueInt, Int: v} }
func fval(v float64) format.Value { return format.Value{Kind: format.ValueFloat, Float: v} }
func text(s string) format.Value  { return format.Value{Kind: format.ValueText, Bytes: []byte(s)} }
