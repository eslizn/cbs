package exec

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/eslizn/cbs/engine/format"
)

// TestGapPrintf_SpecialFloats drives NaN / ±Inf rendering.
func TestGapPrintf_SpecialFloats(t *testing.T) {
	cases := []struct {
		format string
		args   []format.Value
	}{
		{"%f", []format.Value{fval(math.NaN())}},
		{"%08.2f", []format.Value{fval(math.NaN())}},
		{"%f", []format.Value{fval(math.Inf(1))}},
		{"%+f", []format.Value{fval(math.Inf(1))}},
		{"%f", []format.Value{fval(math.Inf(-1))}},
		{"%g", []format.Value{fval(math.Inf(1))}},
		{"%e", []format.Value{fval(math.Inf(1))}},
	}
	for _, tc := range cases {
		_, _ = sqlitePrintf(tc.format, tc.args)
	}
}

// TestGapPrintf_FormatCorners drives truncated formats, ordinals, %Q
// escaping, NULL padding and float edge branches.
func TestGapPrintf_FormatCorners(t *testing.T) {
	cases := []struct {
		format string
		args   []format.Value
	}{
		{"%", nil},
		{"abc%", nil},
		{"%R", []format.Value{ival(4)}},  // x>=4 -> th
		{"%R", []format.Value{ival(11)}}, // teen -> th
		{"%R", []format.Value{ival(13)}}, // teen -> th
		{"%R", []format.Value{ival(21)}}, // 21st
		{"%#.2f", []format.Value{fval(-1.5)}},
		{"%.2s", []format.Value{text("hello world")}},
		{"%g", []format.Value{fval(100.0)}},
		{"%g", []format.Value{fval(0.0001)}},
		{"%Q", []format.Value{text("a\nb")}},
		{"%Q", []format.Value{text("a\\b")}},
		{"%Q", []format.Value{text("a'b")}},
		{"%5q", []format.Value{{Kind: format.ValueNull}}},
		{"%-5q|", []format.Value{{Kind: format.ValueNull}}},
		{"%.1Q", []format.Value{text("ab")}},
		{"%f", []format.Value{text("3.14")}},
		{"%d", []format.Value{text("  +12")}},
		{"%d", []format.Value{text("99999999999999999999999999")}},
		{"%d", []format.Value{text("-99999999999999999999999999")}},
		{"%d", []format.Value{text("+")}},
		{"%d", []format.Value{text("  ")}},
		{"%.19g", []format.Value{fval(1.5)}},
		{"%.20g", []format.Value{fval(0.1)}},
		{"%!f", []format.Value{fval(math.NaN())}},
		{"%w", []format.Value{text("hi")}},
	}
	for _, tc := range cases {
		_, _ = sqlitePrintf(tc.format, tc.args)
	}
}

// TestGapPrintf_IntOverflow drives valueToInt64Strict overflow saturation.
func TestGapPrintf_IntOverflow(t *testing.T) {
	_ = valueToInt64Strict(text("99999999999999999999999999"))
	_ = valueToInt64Strict(text("-99999999999999999999999999"))
}

// TestGapDateTime_Malformed drives invalid timestring rejection.
func TestGapDateTime_Malformed(t *testing.T) {
	now := time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC)
	bad := []string{
		"", "garbage", "2024-13-01", "2024-01-32", "24:00:00",
		"2024-01-01 25:00:00", "2024-01-01 10:99:00", "2024-01-01 10:00:99",
		"2024-01-01T10:00:00+99:00", "0000-00-00", "2024-00-10",
		"2024-01-01 10:00:00.123456789012345", "-0", "+0",
	}
	for _, s := range bad {
		_, _ = sqliteTimeFunc("DATE", []format.Value{text(s)}, now)
		_, _ = sqliteTimeFunc("DATETIME", []format.Value{text(s)}, now)
	}
}

// TestGapDateTime_Modifiers drives modifier and timezone parsing.
func TestGapDateTime_Modifiers(t *testing.T) {
	now := time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC)
	base := text("2024-01-01 10:00:00")
	mods := [][]string{
		{"+1 day"}, {"-2 months"}, {"start of month"}, {"start of year"},
		{"start of day"}, {"weekday 1"}, {"weekday 6"}, {"unixepoch"},
		{"localtime"}, {"utc"}, {"auto"}, {"subsec"}, {"subsecond"},
		{"+1.5 hours"}, {"+12 hours"}, {"+250 minutes"}, {"+1 seconds"},
		{"-1 day", "+2 hours"}, {"+1 month", "-3 days"},
	}
	for _, m := range mods {
		args := make([]format.Value, 0, len(m)+1)
		args = append(args, base)
		for _, mm := range m {
			args = append(args, text(mm))
		}
		_, _ = sqliteTimeFunc("DATE", args, now)
		_, _ = sqliteTimeFunc("DATETIME", args, now)
		_, _ = sqliteTimeFunc("TIME", args, now)
		_, _ = sqliteTimeFunc("JULIANDAY", args, now)
		_, _ = sqliteTimeFunc("UNIXEPOCH", args, now)
	}
	// Julian day / unix epoch inputs.
	for _, in := range []string{"2440587.5", "2451545.0", "0"} {
		_, _ = sqliteTimeFunc("DATE", []format.Value{text(in)}, now)
		_, _ = sqliteTimeFunc("JULIANDAY", []format.Value{text(in)}, now)
	}
	// Subsecond + timezone forms.
	for _, in := range []string{
		"2024-01-01 10:00:00.123", "2024-01-01T10:00:00Z",
		"2024-01-01 10:00:00+05:30", "2024-01-01 10:00:00 UTC",
		"2024-01-01 10:00:00 GMT", "2024-01-01 10:00:00 +0200",
		"2024-01-01 10:00:00.5+05:30", "  2024-01-01 10:00:00  ",
	} {
		_, _ = sqliteTimeFunc("DATETIME", []format.Value{text(in)}, now)
	}
	// Negative and large years.
	for _, in := range []string{"-0001-01-01", "-4713-11-24 12:00:00", "10000-01-01"} {
		_, _ = sqliteTimeFunc("DATE", []format.Value{text(in)}, now)
		_, _ = sqliteTimeFunc("STRFTIME", []format.Value{text("%Y-%m-%d %F"), text(in)}, now)
	}
}

// TestGapDateTime_Strftime drives strftime format codes.
func TestGapDateTime_Strftime(t *testing.T) {
	now := time.Date(2024, 1, 15, 10, 30, 45, 123000000, time.UTC)
	formats := []string{
		"%Y %m %d %H %M %S", "%f", "%F", "%G %g", "%e", "%k", "%I %l",
		"%j %J", "%p %P", "%R %T", "%s %S", "%u %w %U %W %V", "%d", "%D",
		"%", "%%", "%Q", "%x", "%X", "%z",
	}
	for _, f := range formats {
		_, _ = sqliteTimeFunc("STRFTIME", []format.Value{text(f), text("2024-01-15 10:30:45.123")}, now)
	}
	// Sunday %u -> 7 and 12-hour %I -> 12.
	_, _ = sqliteTimeFunc("STRFTIME", []format.Value{text("%u %w %I"), text("2024-01-07 00:30:00")}, now)
	_, _ = sqliteTimeFunc("STRFTIME", []format.Value{text("%I"), text("2024-01-07 12:30:00")}, now)
	// No-arg / NULL first arg.
	_, _ = sqliteTimeFunc("STRFTIME", nil, now)
	_, _ = sqliteTimeFunc("STRFTIME", []format.Value{{Kind: format.ValueNull}}, now)
	// Unknown function name.
	_, _ = sqliteTimeFunc("BOGUS", []format.Value{text("2024-01-01")}, now)
}

// TestGapJSONBValidity drives jsonbValidityCheck over crafted payloads.
func TestGapJSONBValidity(t *testing.T) {
	valid := [][]byte{
		{0x00}, {0x01}, {0x02}, // null/true/false
		{0x33, '1', '2', '3'},                    // int
		{0x23, '-', '7'},                         // negative int
		{0x44, '0', 'x', '1', 'F'},               // int5 hex
		{0x35, '1', '.', '5'},                    // float
		{0x26, '.', '5'},                         // float5 leading dot
		{0x45, '-', '1', 'e', '2'},               // negative float exponent
		{0x17, 'a'},                              // text
		{0x27, 'a', '\''},                        // text with quote
		{0x18, 'a'},                              // textJ
		{0x19, 'a'},                              // text5
		{0x2A, 0x01, 'a'},                        // textRaw with control char
		{0x1B, 0x00},                             // array [null]
		{0x6C, 0x17, 'a', 0x00, 0x17, 'b', 0x01}, // object {"a":null,"b":true}
	}
	for i, blob := range valid {
		if got := jsonbValidityCheck(blob, 0, len(blob), 0); got != 0 {
			t.Errorf("valid[%d] %x: got %d", i, blob, got)
		}
	}
	invalid := [][]byte{
		{0x00, 0x00},                        // trailing byte
		{0x03},                              // int with zero payload
		{0x33, 'a', 'b', 'c'},               // int non-digit
		{0x13, '-'},                         // negative int missing digit
		{0x34, '0', '1', '1'},               // int5 missing 0x
		{0x34, '0', 'x', 'z'},               // int5 non-hex
		{0x25, '.', '1'},                    // float leading dot
		{0x25, '1', '.'},                    // float trailing dot
		{0x45, '1', '.', '2', '.', '3'},     // double dot
		{0x55, '1', 'e', '2', 'e', '3'},     // double exponent
		{0x25, '1', 'e'},                    // trailing exponent
		{0x35, '1', 'e', '-'},               // exponent sign at end
		{0x25, '0', '1'},                    // leading zero invalid
		{0x35, '1', '2', 'x'},               // garbage char
		{0x15, '1'},                         // no fractional part (seen==0)
		{0x27, 0x01},                        // text with control char
		{0x18, '"'},                         // textJ with bare quote
		{0x18, 0x01},                        // textJ with control char
		{0x18, '\\', 'x'},                   // textJ bad escape
		{0x18, '\\', 'u', '1', '2'},         // textJ truncated \u
		{0x5C, 0x00, 0x00, 0x17, 'b', 0x01}, // object key not text
		{0x5C, 0x17, 'a', 0x00, 0x17, 'b'},  // object odd count
		{0x11, 0x30},                        // array child truncated
		{0x0F},                              // unknown opcode
		{0x13, '1', '2'},                    // int payload too short for header
	}
	for i, blob := range invalid {
		if got := jsonbValidityCheck(blob, 0, len(blob), 0); got == 0 {
			t.Errorf("invalid[%d] %x: unexpectedly valid", i, blob)
		}
	}
}

// TestGapJSONBRenderControlChars renders a textRaw node with control chars.
func TestGapJSONBRenderControlChars(t *testing.T) {
	blob := []byte{0x2A, 0x01, 'a', 0x07}
	var sb strings.Builder
	if err := jsonbRenderTextTo(&sb, blob, 0); err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(sb.String(), `\u00`) {
		t.Errorf("control char not escaped: %q", sb.String())
	}
}

// TestGapJSONBFromTextJSON5 drives JSON5 literal edges.
func TestGapJSONBFromTextJSON5(t *testing.T) {
	ok := []string{
		"NaN", "Infinity", "-Infinity", "+Infinity",
		"'single quoted'", "{a: 1, b: 'x'}", "[1, 2, 3,]", "{a: 1,}",
		"0x1F", "-0x10", "1.5e2", ".5", "-.25", "1.",
		"'\\u0041'", "\"\\u0041\"",
	}
	for _, in := range ok {
		if _, err := jsonbFromText(in); err != nil {
			t.Errorf("jsonbFromText(%q): %v", in, err)
		}
	}
	bad := []string{
		"01", "1.2.3", "'unterminated", "\"unterminated", "0x", "-",
		"{a 1}", "{: 1}", "[1 2]", "tru", "nul", "'\\u12'", "1_000", "1e", "1e+", "'\\q'", "-NaN",
	}
	for _, in := range bad {
		if _, err := jsonbFromText(in); err == nil {
			t.Errorf("jsonbFromText(%q) unexpectedly succeeded", in)
		}
	}
}
