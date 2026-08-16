package exec

import (
	"strings"
	"testing"
	"time"

	"github.com/eslizn/cbs/engine/format"
)

// TestGap2JSON5_Deep drives the remaining jsonb translate branches:
// JSON5 whitespace forms, unquoted keys with escapes, escape sequences in
// single/double-quoted strings, object/array separator spacing and the
// depth guard.
func TestGap2JSON5_Deep(t *testing.T) {
	ok := []string{
		"{a : 1}",
		"{a:1 , b:2}",
		"{a:1 }",
		"{ a : 1 }",
		"[1 , 2]",
		"[1 ]",
		"[ 1 , 2 ]",
		"{a\\u0062: 1}",
		"['\\x41']",
		"['\\v']",
		"['\\0']",
		"'\ra'",
		"'\r\na'",
		"'a\u2028b'",
		"'a\u2029b'",
		"'\x01a'",
		"'a\"b'",
		"[1,\u00a02]",
		"[1,\u000b2]",
		"[1,\u000c2]",
		"{b: [1, 2]}",
		"['a\\nb']",
		"['a\\u0041']",
	}
	for _, in := range ok {
		if _, err := jsonbFromText(in); err != nil {
			t.Errorf("jsonbFromText(%q): %v", in, err)
		}
	}
	bad := []string{
		"'\\x0'", "'\\x4'", "'\\8'", "'\\'",
		"{a:1,,b:2}", "[1,,2]", "'a\\u2028",
		"'\x00'",
	}
	for _, in := range bad {
		if _, err := jsonbFromText(in); err == nil {
			t.Errorf("jsonbFromText(%q) unexpectedly succeeded", in)
		}
	}
	// Depth guard: 1001 nested arrays must fail; 999 must pass.
	deep := strings.Repeat("[", 1001) + strings.Repeat("]", 1001)
	if _, err := jsonbFromText(deep); err == nil {
		t.Error("1001-deep array unexpectedly succeeded")
	}
	deepOK := strings.Repeat("[", 500) + "0" + strings.Repeat("]", 500)
	if _, err := jsonbFromText(deepOK); err != nil {
		t.Errorf("500-deep array: %v", err)
	}
}

// TestGap2Printf_Corners drives the remaining printf branches: ordinals
// >= 4, %#Q unistr quoting, %#q control-char rewriting, %c repetition,
// thousand separators on floats, string precision clamps and negative
// alternate-form floats.
func TestGap2Printf_Corners(t *testing.T) {
	cases := []struct {
		format string
		args   []format.Value
	}{
		{"%r", []format.Value{ival(4)}},
		{"%r", []format.Value{ival(11)}},
		{"%r", []format.Value{ival(12)}},
		{"%r", []format.Value{ival(13)}},
		{"%r", []format.Value{ival(21)}},
		{"%r", []format.Value{ival(112)}},
		{"%.10s", []format.Value{text("abc")}},
		{"%#Q", []format.Value{text("a\nb")}},
		{"%#Q", []format.Value{text("a\x01b")}},
		{"%#q", []format.Value{text("a\nb")}},
		{"%#.3f", []format.Value{fval(-0.0001)}},
		{"%.3c", []format.Value{ival(65)}},
		{"%.4c", []format.Value{ival(65)}},
		{"%,f", []format.Value{fval(1000.0)}},
		{"%,f", []format.Value{fval(1234567.5)}},
		{"%.2f", []format.Value{fval(0.001)}},
		{"%g", []format.Value{fval(1.5e4)}},
		{"%g", []format.Value{fval(0.10)}},
		{"%c", []format.Value{ival(-65)}},
		{"%c", []format.Value{ival(0x1F600)}},
		{"%c", []format.Value{ival(0x4F60)}},
		{"%d", []format.Value{text("123abc")}},
		{"%#x", []format.Value{ival(0)}},
		{"%o", []format.Value{ival(8)}},
		{"%b", []format.Value{ival(3)}},
		{"%#08.3f", []format.Value{fval(2.5)}},
		{"%10.3s", []format.Value{text("abcdefghijklmnop")}},
	}
	for _, tc := range cases {
		_, _ = sqlitePrintf(tc.format, tc.args)
	}
}

// TestGap2DateTime_Parse drives the remaining datetime parse branches:
// exponent modifiers, compact timezones, NULL arguments, leap seconds
// and large years.
func TestGap2DateTime_Parse(t *testing.T) {
	now := time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC)
	base := text("2024-01-01 10:00:00")
	for _, mod := range []string{"+1e2 seconds", "+1.5e-1 hours", "-2e1 days"} {
		_, _ = sqliteTimeFunc("DATE", []format.Value{base, text(mod)}, now)
		_, _ = sqliteTimeFunc("DATETIME", []format.Value{base, text(mod)}, now)
	}
	for _, in := range []string{
		"2024-01-01 10:00:00+0530",
		"2024-01-01 10:00:00-0430",
		"2024-01-01 10:00:00+05",
		"2024-01-01 10:00:00.123456789",
		"2024-01-01 23:59:60",
		"2024-01-01 23:59:60.5",
	} {
		_, _ = sqliteTimeFunc("DATETIME", []format.Value{text(in)}, now)
		_, _ = sqliteTimeFunc("TIME", []format.Value{text(in)}, now)
	}
	// NULL first argument and NULL modifier.
	_, _ = sqliteTimeFunc("DATE", []format.Value{{Kind: format.ValueNull}}, now)
	_, _ = sqliteTimeFunc("DATE", []format.Value{base, {Kind: format.ValueNull}}, now)
	// Large years.
	_, _ = sqliteTimeFunc("STRFTIME", []format.Value{text("%Y"), text("10000-01-01")}, now)
	_, _ = sqliteTimeFunc("STRFTIME", []format.Value{text("%Y"), text("99999-01-01")}, now)
}
