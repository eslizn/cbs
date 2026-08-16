package exec

import (
	"math"
	"strings"
	"testing"

	"github.com/eslizn/cbs/engine/format"
)

// TestJSONBWhitespaceAndComments drives the JSON5 whitespace and comment
// scanning paths of the text->JSONB encoder.
func TestJSONBWhitespaceAndComments(t *testing.T) {
	ok := []string{
		"1 /* c */",
		"1/*c*/ ",
		"1 // trailing",
		"1//trailing\n",
		"1\u00a0",
		"1\xe1\x9a\x80",
		"1\u200a",
		"1\u2028",
		"1\u2029",
		"1\u202f",
		"1\u3000",
		"1\ufeff",
		"1 \u00a0 \u2028 ",
	}
	for _, in := range ok {
		if _, err := jsonbFromText(in); err != nil {
			t.Errorf("jsonbFromText(%q): %v", in, err)
		}
	}
	bad := []string{
		"1 /* unterminated",
		"1 //a\n2",
		"1 /*a*/ 2",
	}
	for _, in := range bad {
		if _, err := jsonbFromText(in); err == nil {
			t.Errorf("jsonbFromText(%q) unexpectedly succeeded", in)
		}
	}
}

// TestJSONBUnescapeEdges covers the escape decoding used when JSONB TEXT
// payloads are turned back into Go strings.
func TestJSONBUnescapeEdges(t *testing.T) {
	cases := []struct {
		payload string
		want    string
	}{
		{`\b`, "\b"},
		{`\f`, "\f"},
		{`\n`, "\n"},
		{`\r`, "\r"},
		{`\t`, "\t"},
		{`\v`, "\v"},
		{`\0`, "\x00"},
		{`\01`, "1"}, // \0 followed by a digit is invalid; the digit remains
		{`\'`, "'"},
		{`\"`, `"`},
		{`\/`, "/"},
		{`\\`, `\`},
		{`\x41`, "A"},
		{`\x`, ""}, // too short for \xNN
		{`\u0041`, "A"},
		{`\uD83D\uDE00`, "\U0001F600"},
		{`\uD83D`, "\xED\xA0\xBD"},
		{`\u`, ""}, // too short for \uXXXX
		{"\\\nA", "A"},
		{"\\\rA", "A"},
		{"\\\r\nA", "A"},
		{"\\\u2028A", "A"},
		{"\\\u2029", "\x00"},
		{`a\`, "a"}, // trailing backslash
		{`a\\b`, `a\b`},
	}
	for _, tc := range cases {
		got := jsonbUnescapeText([]byte(tc.payload))
		if got != tc.want {
			t.Errorf("jsonbUnescapeText(%q) = %q, want %q", tc.payload, got, tc.want)
		}
	}
}

// TestJSONBRenderText5Edges renders crafted TEXT5 payloads, exercising the
// escape-preserving renderer.
func TestJSONBRenderText5Edges(t *testing.T) {
	cases := []struct {
		payload string
		want    string
	}{
		{`a\r\nb`, `"a\r\nb"`},
		{`a\nb`, `"a\nb"`},
		{`\x41`, `"\u0041"`},
		{`\0`, `"\u0000"`},
		{`\v`, `"\u000b"`},
		{`\'`, `"'"`},
		{`a"b`, `"a\"b"`},
		{string([]byte{'a', 0x01, 'b'}), `"a\u0001b"`},
		{"a\\\u2028b", `"ab"`},
		{`\q`, `"\q"`},
	}
	for _, tc := range cases {
		var sb strings.Builder
		err := jsonbRenderText5(&sb, []byte(tc.payload))
		if err != nil {
			t.Errorf("jsonbRenderText5(%q): %v", tc.payload, err)
			continue
		}
		if sb.String() != tc.want {
			t.Errorf("jsonbRenderText5(%q) = %q, want %q", tc.payload, sb.String(), tc.want)
		}
	}
	if err := jsonbRenderText5(&strings.Builder{}, []byte(`\x`)); err == nil {
		t.Error("short \\x escape not rejected")
	}
	if err := jsonbRenderText5(&strings.Builder{}, []byte{'\\', 0xe2, 0x80, 0x00}); err == nil {
		t.Error("malformed U+2028 sequence not rejected")
	}
}

// TestJSONBIntToValueEdges covers decimal and hex integer overflow paths.
func TestJSONBIntToValueEdges(t *testing.T) {
	cases := []struct {
		payload []byte
		op      byte
		want    format.Value
	}{
		{[]byte("-9223372036854775809"), jsonbInt, format.Value{Kind: format.ValueInt, Int: math.MinInt64}},
		{[]byte("9223372036854775808"), jsonbInt, format.Value{Kind: format.ValueFloat, Float: 9.223372036854776e18}},
		{[]byte(""), jsonbInt, format.Value{Kind: format.ValueNull}},
	}
	for _, tc := range cases {
		got, err := jsonbIntToValue(tc.payload, tc.op)
		if tc.want.Kind == format.ValueNull {
			if err == nil {
				t.Errorf("jsonbIntToValue(%q): expected error", tc.payload)
			}
			continue
		}
		if err != nil {
			t.Errorf("jsonbIntToValue(%q): %v", tc.payload, err)
			continue
		}
		if got.Kind != tc.want.Kind {
			t.Errorf("jsonbIntToValue(%q) kind = %d, want %d", tc.payload, got.Kind, tc.want.Kind)
		}
	}
	if _, err := jsonbIntToValue([]byte("0x10000000000000000"), jsonbInt5); err == nil {
		t.Error("17-digit hex overflow not rejected")
	}
	// 16 hex digits with the high bit set -> float via bit pattern.
	got, err := jsonbIntToValue([]byte("0x8000000000000000"), jsonbInt5)
	if err != nil {
		t.Fatalf("jsonbIntToValue(0x8000...): %v", err)
	}
	if got.Kind != format.ValueFloat || got.Float != math.Float64frombits(0x8000000000000000) {
		t.Errorf("high-bit hex = %+v", got)
	}
}

// TestJSONBPayloadSizeEdges covers the multi-byte header decoders.
func TestJSONBPayloadSizeEdges(t *testing.T) {
	if _, _, ok := jsonbPayloadSize([]byte{0x0f | 15<<4, 0, 0, 0, 0, 0, 0, 1, 0}, 0); !ok {
		t.Error("9-byte header rejected")
	}
	if _, _, ok := jsonbPayloadSize([]byte{0x0f | 15<<4, 0, 0, 0}, 0); ok {
		t.Error("truncated 9-byte header accepted")
	}
	if _, _, ok := jsonbPayloadSize([]byte{0x0f | 15<<4, 1, 0, 0, 0, 0, 0, 1, 0}, 0); ok {
		t.Error("non-zero guard bytes accepted")
	}
	if _, sz, ok := jsonbPayloadSize([]byte{0x0f | 14<<4, 0, 0, 1, 0}, 0); !ok || sz != 0x100 {
		t.Errorf("5-byte header = %d, %v", sz, ok)
	}
}
