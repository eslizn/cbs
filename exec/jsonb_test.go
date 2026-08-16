package exec

import (
	"encoding/hex"
	"testing"

	"github.com/eslizn/cbs/engine/format"
)

// TestJSONBFromText checks the text->JSONB encoder byte-for-byte against
// values captured from the pinned SQLite 3.53.4 reference runner
// (SELECT hex(jsonb(?1))). This locks the exact node encodings:
// opcode in the low nibble, payload size in the high nibble, TEXTJ vs
// TEXT5 choices, INT5 hex literals, FLOAT5 JSON5 forms and the
// 9e999/-9e999 Infinity replacements.
func TestJSONBFromText(t *testing.T) {
	cases := []struct {
		in   string
		want string // hex of the expected blob
	}{
		{`{"a":1}`, "4c17611331"},
		{`[1,2.5,"x",true,null]`, "ab133135322e3517780100"},
		{`{"a":"x\u0041","b":0x10}`, "cc11176178785c753030343117624430783130"},
		{`{a:1,}`, "4c17611331"},
		{`1.`, "26312e"},
		{`.5`, "262e35"},
		{`+1.5`, "35312e35"},
		{`NaN`, "00"},
		{`Infinity`, "553965393939"},
		{`-Infinity`, "652d3965393939"},
		{`1e2`, "35316532"},
		{`0`, "1330"},
		{`true`, "01"},
		{`{}`, "0c"},
		{`[]`, "0b"},
		{`"\x41"`, "495c783431"},
		{`"\u0041"`, "685c7530303431"},
		{`"a\nb"`, "48615c6e62"},
		{`"tab\there"`, "987461625c7468657265"},
		{`-0x10`, "542d30783130"},
		{`"\0"`, "295c30"},
		{"\"\\r\\n\"", "485c725c6e"},
		{`"\v"`, "295c76"},
		{`9e999`, "553965393939"},
		{`-9e999`, "652d3965393939"},
		{"\"\U0001F600\"", "47f09f9880"},
		{`"\uD83D\uDE00"`, "c80c5c75443833445c7544453030"},
		{`5.e3`, "46352e6533"},
		{`123456789012345678901234567890`, "c31e313233343536373839303132333435363738393031323334353637383930"},
		{`{"a":[1,{"b":2}],"c":"d"}`, "cc0e17617b13314c1762133217631764"},
		{`"simple"`, "6773696d706c65"},
		{`-5`, "232d35"},
		{`2.0`, "35322e30"},
		{`1e-3`, "4531652d33"},
		{`[[]]`, "1b0b"},
		{`[[],{}]`, "2b0b0c"},
		{`""`, "07"},
		{`-0`, "232d30"},
		{`1e+2`, "4531652b32"},
		{`0.5`, "35302e35"},
		{`'single'`, "6773696e676c65"},
		{`"a'b"`, "37612762"},
		{`{"key with space":1}`, "cc12c70e6b657920776974682073706163651331"},
		{`{"":1}`, "3c071331"},
		{`{"a\u0041":1}`, "ac78615c75303034311331"},
		{`[1,2,]`, "4b13311332"},
		{`{a:1}`, "4c17611331"},
		{`1e999`, "553165393939"},
		{`0e0`, "35306530"},
		{"\"line\nbreak\"", "a96c696e650a627265616b"},
		{"\"tab\there\"", "897461620968657265"},
		{`0x10`, "4430783130"},
	}
	for _, tc := range cases {
		got, err := jsonbFromText(tc.in)
		if err != nil {
			t.Errorf("jsonbFromText(%q): unexpected error: %v", tc.in, err)
			continue
		}
		if h := hex.EncodeToString(got); h != tc.want {
			t.Errorf("jsonbFromText(%q) = %s, want %s", tc.in, h, tc.want)
		}
	}
}

// TestJSONBFromTextErrors checks that malformed inputs are rejected.
func TestJSONBFromTextErrors(t *testing.T) {
	bad := []string{
		`{`, `}`, `[`, `]`, `{"a"`, `{"a":}`, `{a}`, `{"a" 1}`, `[1 2]`,
		`01`, `+`, `-`, `.`, `"unterminated`, `'unterminated`, `"bad\q"`,
		`tru`, `trux`, `nul`, `nulx`, `{"a":1,`, `[1,,2]`, `1e`, `1e+`,
		`0x`, `"a`, `{"a":1}x`, ``, `-0x`, `{1:2}`, `[1}2]`, `{,}`,
		`{"a":1,,}`, `[1,2}`, `'a`, `"a\"`, `1.e`, `1e+-2`, `0xG`, `truee`,
	}
	for _, in := range bad {
		if got, err := jsonbFromText(in); err == nil {
			t.Errorf("jsonbFromText(%q) = %x, want error", in, got)
		}
	}
}

// TestJSONBRenderText checks the blob->text renderer.
func TestJSONBRenderText(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`{"a":1}`, `{"a":1}`},
		{`[1,2.5,"x",true,null]`, `[1,2.5,"x",true,null]`},
		{`-0x10`, `-16`},
		{`0x10`, `16`},
		{`5.e3`, `5.0e3`},
		{`.5`, `0.5`},
		{`1.`, `1.0`},
		{`+1.5`, `1.5`},
		{`Infinity`, `9e999`},
		{`-Infinity`, `-9e999`},
		{`"a\nb"`, `"a\nb"`},
		{`"\u0041"`, `"\u0041"`},
		{`"\x41"`, `"\u0041"`},
		{`"\v"`, `"\u000b"`},
		{`"\0"`, `"\u0000"`},
		{`"tab\there"`, `"tab\there"`},
		{`1e2`, `1e2`},
		{`1e+2`, `1e+2`},
		{`9e999`, `9e999`},
		{`{"a":[1,{"b":2}],"c":"d"}`, `{"a":[1,{"b":2}],"c":"d"}`},
		{`"simple"`, `"simple"`},
		{"\"\U0001F600\"", "\"\U0001F600\""},
		{`123456789012345678901234567890`, `123456789012345678901234567890`},
		{"\"line\nbreak\"", "\"line\\nbreak\""},
		{"\"tab\there\"", "\"tab\\there\""},
		{`"a'b"`, `"a'b"`},
		{`{"key with space":1}`, `{"key with space":1}`},
		{`{"a\u0041":1}`, `{"a\u0041":1}`},
		{`""`, `""`},
		{`'single'`, `"single"`},
		{`{"":1}`, `{"":1}`},
		{`1e999`, `1e999`},
		{`0e0`, `0e0`},
		{`NaN`, `null`},
	}
	for _, tc := range cases {
		blob, err := jsonbFromText(tc.in)
		if err != nil {
			t.Errorf("jsonbFromText(%q): %v", tc.in, err)
			continue
		}
		got, err := jsonbRenderText(blob)
		if err != nil {
			t.Errorf("jsonbRenderText(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("render(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestJSONBValidity checks the bounded malformed-input validation.
func TestJSONBValidity(t *testing.T) {
	// Valid blobs (built from text) must validate.
	for _, in := range []string{
		`{"a":1}`, `[]`, `{}`, `null`, `[1,[2,[3]]]`, `"x"`, `5.e3`, `-0x10`, `"a\nb"`,
		`{"a":[1,{"b":2}],"c":"d"}`, `123456789012345678901234567890`,
	} {
		blob, err := jsonbFromText(in)
		if err != nil {
			t.Errorf("encode %q: %v", in, err)
			continue
		}
		if off := jsonbValidOffset(blob); off != 0 {
			t.Errorf("valid %q: offset %d", in, off)
		}
	}
	// Corrupted blobs must be rejected.
	corrupt := map[string][]byte{
		"truncated object":    {0x4c, 0x17, 0x61}, // object sz 4, only 2 payload bytes
		"bad size code":       {0xcc, 0x17, 0x61},
		"odd object children": {0x0c | 2<<4, 0x17, 0x61}, // label without value
		"null with payload":   {0x00 | 1<<4, 0x01},
		"int bad payload":     {0x13, 0x78},
		"trailing garbage":    {0x13, 0x31, 0x00},
		"empty":               {},
		"unknown opcode":      {0x0f},
		"deep overflow":       deepJSONBBytes(1002),
	}
	for name, blob := range corrupt {
		if off := jsonbValidOffset(blob); off == 0 {
			t.Errorf("corrupt %q: not rejected", name)
		}
	}
	// The encoder itself must reject inputs nested beyond the limit.
	deep := `[`
	for i := 0; i < 1002; i++ {
		deep += `[`
	}
	for i := 0; i < 1003; i++ {
		deep += `]`
	}
	if _, err := jsonbFromText(deep); err == nil {
		t.Error("deep nesting not rejected")
	}
}

// deepJSONBBytes builds a nested array of depth n: [[[...]]].
func deepJSONBBytes(n int) []byte {
	blob := []byte{0x0b} // empty array
	for i := 0; i < n; i++ {
		inner := blob
		blob = append([]byte{0x0b | byte(len(inner)<<4)}, inner...)
	}
	return blob
}

// TestJSONBNodeValue checks scalar extraction semantics.
func TestJSONBNodeValue(t *testing.T) {
	blob, err := jsonbFromText(`{"a":1,"b":2.5,"c":"x\n","d":true,"e":null,"f":-0x10}`)
	if err != nil {
		t.Fatal(err)
	}
	n, _, ok := jsonbPayloadSize(blob, 0)
	if !ok {
		t.Fatal("bad header")
	}
	pos := n
	for i := 0; i < 6; i++ {
		_, _, sz, ok := jsonbNode(blob, pos)
		if !ok {
			t.Fatalf("label %d at %d", i, pos)
		}
		pos += 1 + sz // label
		v, err := jsonbNodeToValue(blob, pos, false)
		if err != nil {
			t.Fatalf("value %d: %v", i, err)
		}
		switch i {
		case 0:
			if v.Kind != format.ValueInt || v.Int != 1 {
				t.Errorf("a = %+v", v)
			}
		case 1:
			if v.Kind != format.ValueFloat || v.Float != 2.5 {
				t.Errorf("b = %+v", v)
			}
		case 2:
			if v.Kind != format.ValueText || string(v.Bytes) != "x\n" {
				t.Errorf("c = %+v", v)
			}
		case 3:
			if v.Kind != format.ValueInt || v.Int != 1 {
				t.Errorf("d = %+v", v)
			}
		case 4:
			if v.Kind != format.ValueNull {
				t.Errorf("e = %+v", v)
			}
		case 5:
			if v.Kind != format.ValueInt || v.Int != -16 {
				t.Errorf("f = %+v", v)
			}
		}
		_, _, sz, ok = jsonbNode(blob, pos)
		if !ok {
			t.Fatalf("value node %d at %d", i, pos)
		}
		pos += 1 + sz
	}
}

// TestJSONBPretty checks the pretty renderer layout.
func TestJSONBPretty(t *testing.T) {
	blob, err := jsonbFromText(`{"a":[1,2],"b":{"c":"d"}}`)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n    \"a\": [\n        1,\n        2\n    ],\n    \"b\": {\n        \"c\": \"d\"\n    }\n}"
	got, err := jsonbRenderPretty(blob)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("pretty:\n%s\nwant:\n%s", got, want)
	}
}
