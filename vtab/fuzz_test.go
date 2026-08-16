package vtab

import "testing"

// FuzzFTS5Query exercises the MATCH query grammar: phrases, colsets,
// NEAR clusters, AND/OR/NOT precedence and caret anchors.
func FuzzFTS5Query(f *testing.F) {
	for _, seed := range []string{
		`hello world`, `"exact phrase"`, `a OR b AND c`, `NOT x`,
		`title: term`, `body: "a b"`, `a NEAR(b)`, `a NEAR/3 (b c)`,
		`^anchor`, `tok*`, `(a b) OR c`, `a AND NOT b`, `"a b" c`, ``,
		`a OR (b NEAR c)`, `title:^prefix*`, `a - b`, `a AND b OR c`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		tok := newFTS5Tokenizer("")
		_, _ = parseFTS5Query(s, []string{"title", "body"}, -1, tok, fts5DetailFull)
	})
}

// FuzzFTS5DecodeStructure decodes arbitrary index-structure records and
// re-encodes successful decodes (structure records come from untrusted
// database files).
func FuzzFTS5DecodeStructure(f *testing.F) {
	f.Add([]byte{0x00})
	f.Add([]byte{0x01, 0x00, 0x00, 0x00})
	f.Add([]byte{0x00, 0x00, 0x00, 0x00, 0x01, 0x02})
	f.Fuzz(func(t *testing.T, data []byte) {
		s, err := fts5DecodeStructure(data)
		if err != nil {
			return
		}
		encoded := fts5EncodeStructure(s.cookie, s.levels, s.nWriteCnt)
		if len(encoded) == 0 {
			t.Fatal("empty re-encode")
		}
	})
}

// FuzzFTS5DecodeDoclist decodes postings-list payloads found inside index
// segment records.
func FuzzFTS5DecodeDoclist(f *testing.F) {
	f.Add([]byte{0x00})
	f.Add([]byte{0x01})
	f.Add([]byte{0x02, 0x00, 0x01})
	f.Fuzz(func(t *testing.T, data []byte) {
		entries := fts5DecodeDoclist(data)
		for _, e := range entries {
			_ = e.rowid
			_ = e.poslist
		}
	})
}
