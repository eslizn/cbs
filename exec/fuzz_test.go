package exec

import (
	"testing"
)

func FuzzJSONParse(f *testing.F) {
	for _, seed := range []string{
		`{}`, `[]`, `null`, `true`, `false`, `0`, `-1.5e3`, `"str"`,
		`{"a":[1,{"b":2}],"c":"d"}`, `[1,2,3]`, `{"\u00e9":1}`,
		`{"a":1,"a":2}`, `  { }  `, `{"n":null}`, `[[]]`, `[{"x":[]}]`,
		`{"a": "b\"c"}`, `[1e999, -0.0, 0.5]`, `"`, `{`, `[1,`, `{"a":}`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_, _ = jsonParse(s)
	})
}

// FuzzJSONBRoundTrip parses JSON text, renders it back and re-parses the
// rendered text, asserting the JSONB encoding is stable across the cycle.
func FuzzJSONBRoundTrip(f *testing.F) {
	for _, seed := range []string{
		`{}`, `[]`, `null`, `true`, `false`, `0`, `-1.5e3`, `"str"`,
		`{"a":[1,{"b":2}],"c":"d"}`, `[1,2,3]`, `{"\u00e9":1}`,
		`{"a":1,"a":2}`, `{"n":null}`, `[[]]`, `[{"x":[]}]`,
		`{"a": "b\"c"}`, `[1e999, -0.0, 0.5]`, `"\u0000"`, `{"k": {}}`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		blob, err := jsonbFromText(s)
		if err != nil {
			return
		}
		text, err := jsonbRenderText(blob)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		// JSON5 input (e.g. ".0") renders canonical JSON; the canonical text
		// must be a fixpoint of parse -> render.
		blob2, err := jsonbFromText(text)
		if err != nil {
			t.Fatalf("reparse: %v", err)
		}
		text2, err := jsonbRenderText(blob2)
		if err != nil {
			t.Fatalf("re-render: %v", err)
		}
		if text != text2 {
			t.Fatalf("render not idempotent: %q -> %q -> %q", s, text, text2)
		}
	})
}

// FuzzJSONBValidity feeds arbitrary bytes to the JSONB validator/renderer
// to catch panics and invalid-offset escapes.
func FuzzJSONBValidity(f *testing.F) {
	f.Add([]byte{0x00})
	f.Add([]byte{0x21, 0x01})
	f.Add([]byte{0x41, 0x02, 0x00, 0x00})
	f.Fuzz(func(t *testing.T, data []byte) {
		if n := jsonbValidityCheck(data, 0, len(data), 0); n != 0 {
			return
		}
		_, _ = jsonbRenderText(data)
	})
}
