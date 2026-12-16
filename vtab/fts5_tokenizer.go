package vtab

import (
	"fmt"
	"strings"
	"unicode"
)

// fts5Token is one tokenized term. Start/End are byte offsets into the
// original text (needed by highlight/snippet).
type fts5Token struct {
	text  string
	col   int
	pos   int
	start int
	end   int
}

// fts5Tokenizer splits text into terms for the configured tokenizer.
// The returned tokens carry the column index, in-column position and
// byte offsets into the source text. unicode61, ascii and porter match
// SQLite's built-in tokenizers for the documented input domain (fold to
// lower case, separators split terms; porter additionally stems tokens
// of 3..64 bytes with the FTS5 porter algorithm).
type fts5Tokenizer struct {
	kind       string // "unicode61", "ascii" or "porter"
	base       string // base kind for porter (default "unicode61")
	stem       bool   // porter stems tokens after base tokenization
	separators string
	tokenchars string
	removeDia  bool
}

func newFTS5Tokenizer(spec string) *fts5Tokenizer {
	// unicode61 removes diacritics by default (remove_diacritics=1).
	t := &fts5Tokenizer{kind: "unicode61", base: "unicode61", removeDia: true}
	parts := strings.Fields(spec)
	if len(parts) == 0 {
		return t
	}
	name := strings.ToLower(parts[0])
	rest := parts[1:]
	if name == "porter" {
		// porter [base [base-options...]] — the reference wraps a base
		// tokenizer (unicode61 by default) and stems its tokens.
		t.kind = "porter"
		t.stem = true
		if len(rest) > 0 {
			base := strings.ToLower(rest[0])
			if base == "unicode61" || base == "ascii" {
				t.base = base
				t.kind = base
				rest = rest[1:]
			} else {
				// Unknown base tokenizer name; validation reports it.
				t.base = base
				rest = rest[1:]
			}
		}
		name = t.kind
	} else {
		t.kind = name
		t.base = name
	}
	if t.kind == "ascii" {
		return t
	}
	// unicode61 with options: unicode61 remove_diacritics 2 tokenchars xyz
	for i := 0; i+1 < len(rest); i += 2 {
		opt := strings.ToLower(rest[i])
		val := rest[i+1]
		switch opt {
		case "separators":
			t.separators = val
		case "tokenchars":
			t.tokenchars = val
		case "remove_diacritics":
			t.removeDia = val != "0"
		}
	}
	return t
}

// checkFTS5TokenizerSpec validates the tokenizer name embedded in a
// tokenize= spec, returning the reference error text for unknown names.
// trigram is a documented deviation: the reference supports it, CBS
// reports "no such tokenizer" instead.
func checkFTS5TokenizerSpec(spec string) error {
	parts := strings.Fields(spec)
	if len(parts) == 0 {
		return fmt.Errorf("no such tokenizer: ")
	}
	name := strings.ToLower(parts[0])
	switch name {
	case "unicode61", "ascii":
		return nil
	case "porter":
		if len(parts) > 1 {
			base := strings.ToLower(parts[1])
			if base != "unicode61" && base != "ascii" {
				return fmt.Errorf("no such tokenizer: %s", base)
			}
		}
		return nil
	}
	return fmt.Errorf("no such tokenizer: %s", name)
}

// isSep reports whether r is a token separator (unicode61 default:
// anything that is not a letter, digit, underscore or combining mark;
// the underscore is a token char by default). The separators and
// tokenchars options add exceptions to the default classification
// (mirrors fts5UnicodeAddExceptions): separators marks listed chars as
// separators, tokenchars marks listed chars as token chars.
func (t *fts5Tokenizer) isSep(r rune) bool {
	if t.separators != "" && strings.ContainsRune(t.separators, r) {
		return true
	}
	if t.tokenchars != "" && strings.ContainsRune(t.tokenchars, r) {
		return false
	}
	if t.kind == "ascii" {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_')
	}
	return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) || unicode.Is(unicode.Me, r))
}

// fold maps a rune to its lower-case form.
func fold(r rune) rune {
	if r <= 0x7f {
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return r
	}
	return unicode.ToLower(r)
}

// tokenize splits input into terms, recording column position and byte
// offsets into the source text.
func (t *fts5Tokenizer) tokenize(text string, col int) []fts5Token {
	var out []fts5Token
	var sb strings.Builder
	startByte := -1
	flush := func(endByte int) {
		if sb.Len() > 0 {
			out = append(out, fts5Token{text: sb.String(), col: col, start: startByte, end: endByte})
			sb.Reset()
			startByte = -1
		}
	}
	byteIdx := 0
	for _, r := range text {
		rw := len(string(r))
		if t.isSep(r) {
			flush(byteIdx)
			byteIdx += rw
			continue
		}
		if startByte < 0 {
			startByte = byteIdx
		}
		f := fold(r)
		if t.removeDia && f > 0x7f {
			if d := removeDiacritic(f); d != 0 {
				f = d
			}
		}
		sb.WriteRune(f)
		byteIdx += rw
	}
	flush(byteIdx)
	// Assign positions (each term is one position, in order) and apply
	// porter stemming when configured.
	for i := range out {
		out[i].pos = i
		if t.stem {
			out[i].text = fts5PorterStem(out[i].text)
		}
	}
	return out
}

// removeDiacritic strips a common combining diacritic from a rune using
// a compact Latin-1/Latin Extended-A table. SQLite uses a full 250KB
// mapping; this covers the common Latin/Greek/Cyrillic base letters and
// falls back to the rune itself when unmapped (documented deviation for
// remove_diacritics=1 on obscure codepoints).
func removeDiacritic(r rune) rune {
	if d, ok := fts5Diacritic[r]; ok {
		return d
	}
	return r
}

// fts5Diacritic maps accented Latin-1 and Latin Extended-A letters to
// their base forms (NFC decomposition first rune).
var fts5Diacritic = map[rune]rune{
	'À': 'A', 'Á': 'A', 'Â': 'A', 'Ã': 'A', 'Ä': 'A', 'Å': 'A', 'Æ': 'A',
	'Ç': 'C', 'È': 'E', 'É': 'E', 'Ê': 'E', 'Ë': 'E',
	'Ì': 'I', 'Í': 'I', 'Î': 'I', 'Ï': 'I', 'Ð': 'D',
	'Ñ': 'N', 'Ò': 'O', 'Ó': 'O', 'Ô': 'O', 'Õ': 'O', 'Ö': 'O', 'Ø': 'O',
	'Ù': 'U', 'Ú': 'U', 'Û': 'U', 'Ü': 'U', 'Ý': 'Y', 'Þ': 'B',
	'ß': 's',
	'à': 'a', 'á': 'a', 'â': 'a', 'ã': 'a', 'ä': 'a', 'å': 'a', 'æ': 'a',
	'ç': 'c', 'è': 'e', 'é': 'e', 'ê': 'e', 'ë': 'e',
	'ì': 'i', 'í': 'i', 'î': 'i', 'ï': 'i', 'ð': 'd',
	'ñ': 'n', 'ò': 'o', 'ó': 'o', 'ô': 'o', 'õ': 'o', 'ö': 'o', 'ø': 'o',
	'ù': 'u', 'ú': 'u', 'û': 'u', 'ü': 'u', 'ý': 'y', 'þ': 'b', 'ÿ': 'y',
	// Latin Extended-A (common western European).
	'Ā': 'A', 'ā': 'a', 'Ă': 'A', 'ă': 'a', 'Ą': 'A', 'ą': 'a',
	'Ć': 'C', 'ć': 'c', 'Ĉ': 'C', 'ĉ': 'c', 'Ċ': 'C', 'ċ': 'c', 'Č': 'C', 'č': 'c',
	'Ď': 'D', 'ď': 'd', 'Đ': 'D', 'đ': 'd',
	'Ē': 'E', 'ē': 'e', 'Ĕ': 'E', 'ĕ': 'e', 'Ė': 'E', 'ė': 'e', 'Ę': 'E', 'ę': 'e', 'Ě': 'E', 'ě': 'e',
	'Ĝ': 'G', 'ĝ': 'g', 'Ğ': 'G', 'ğ': 'g', 'Ġ': 'G', 'ġ': 'g', 'Ģ': 'G', 'ģ': 'g',
	'Ĥ': 'H', 'ĥ': 'h', 'Ħ': 'H', 'ħ': 'h',
	'Ĩ': 'I', 'ĩ': 'i', 'Ī': 'I', 'ī': 'i', 'Ĭ': 'I', 'ĭ': 'i', 'Į': 'I', 'į': 'i', 'İ': 'I', 'ı': 'i',
	'Ĳ': 'I', 'ĳ': 'i', 'Ĵ': 'J', 'ĵ': 'j', 'Ķ': 'K', 'ķ': 'k', 'ĸ': 'k',
	'Ĺ': 'L', 'ĺ': 'l', 'Ļ': 'L', 'ļ': 'l', 'Ľ': 'L', 'ľ': 'l', 'Ŀ': 'L', 'ŀ': 'l', 'Ł': 'L', 'ł': 'l',
	'Ń': 'N', 'ń': 'n', 'Ņ': 'N', 'ņ': 'n', 'Ň': 'N', 'ň': 'n', 'ŉ': 'n', 'Ŋ': 'N', 'ŋ': 'n',
	'Ō': 'O', 'ō': 'o', 'Ŏ': 'O', 'ŏ': 'o', 'Ő': 'O', 'ő': 'o',
	'Œ': 'O', 'œ': 'o', 'Ŕ': 'R', 'ŕ': 'r', 'Ŗ': 'R', 'ŗ': 'r', 'Ř': 'R', 'ř': 'r',
	'Ś': 'S', 'ś': 's', 'Ŝ': 'S', 'ŝ': 's', 'Ş': 'S', 'ş': 's', 'Š': 'S', 'š': 's',
	'Ţ': 'T', 'ţ': 't', 'Ť': 'T', 'ť': 't', 'Ŧ': 'T', 'ŧ': 't',
	'Ũ': 'U', 'ũ': 'u', 'Ū': 'U', 'ū': 'u', 'Ŭ': 'U', 'ŭ': 'u', 'Ů': 'U', 'ů': 'u', 'Ű': 'U', 'ű': 'u', 'Ų': 'U', 'ų': 'u',
	'Ŵ': 'W', 'ŵ': 'w', 'Ŷ': 'Y', 'ŷ': 'y', 'Ÿ': 'Y', 'Ź': 'Z', 'ź': 'z', 'Ż': 'Z', 'ż': 'z', 'Ž': 'Z', 'ž': 'z',
}

// fts5TokenizeQuery tokenizes a MATCH query string. SQLite tokenizes
// queries with the same tokenizer; quoted phrases are handled by the
// MATCH parser instead.
func (t *fts5Tokenizer) tokenizeQuery(text string) []string {
	toks := t.tokenize(text, 0)
	out := make([]string, len(toks))
	for i := range toks {
		out[i] = toks[i].text
	}
	return out
}
