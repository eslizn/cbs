package vtab

import (
	"reflect"
	"testing"
)

// TestFTS5_PorterStem locks the FTS5 porter implementation to the
// reference (mkportersteps.tcl) outputs: the algorithm deviates from
// the classic Porter paper in places (runner stays runner, quickly
// stems to quickli).
func TestFTS5_PorterStem(t *testing.T) {
	cases := map[string]string{
		"runner": "runner", "running": "run", "run": "run",
		"jumps": "jump", "jumping": "jump", "jumped": "jump", "jumper": "jumper",
		"quickly": "quickli", "quick": "quick", "runs": "run",
		"happily": "happili", "relational": "relat", "conditional": "condit",
		"rational": "ration", "valenci": "valenc", "hesitanci": "hesit",
		"digitizer": "digit", "conformabli": "conform", "radicalli": "radic",
		"differentli": "differ", "vileli": "vile", "analogousli": "analog",
		"vietnamization": "vietnam", "predication": "predic", "operator": "oper",
		"feudalism": "feudal", "decisiveness": "decis", "hopefulness": "hope",
		"callousness": "callous", "formaliti": "formal", "sensitiviti": "sensit",
		"sensibiliti": "sensibl", "triplicate": "triplic", "formative": "form",
		"formalize": "formal", "electriciti": "electr", "electrical": "electr",
		"hopeful": "hope", "goodness": "good", "revival": "reviv",
		"allowance": "allow", "inference": "infer", "airliner": "airlin",
		"gyroscopic": "gyroscop", "adjustable": "adjust", "defensible": "defens",
		"irritant": "irrit", "replacement": "replac", "adjustment": "adjust",
		"dependent": "depend", "adoption": "adopt", "communism": "commun",
		"activate": "activ", "angulariti": "angular", "homologous": "homolog",
		"effective": "effect", "bowdlerize": "bowdler", "probate": "probat",
	}
	for in, want := range cases {
		if got := fts5PorterStem(in); got != want {
			t.Errorf("fts5PorterStem(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestFTS5_Tokenizer covers unicode61 default folding (lower case and
// diacritic removal), byte offsets, positions, ascii mode, and the
// separators/tokenchars/remove_diacritics options.
func TestFTS5_Tokenizer(t *testing.T) {
	tok := newFTS5Tokenizer("")
	toks := tok.tokenize("Hello, Wörld! foo_bar", 0)
	if len(toks) != 3 {
		t.Fatalf("token count = %d, want 3 (%+v)", len(toks), toks)
	}
	want := []struct {
		text       string
		pos        int
		start, end int
	}{
		{"hello", 0, 0, 5},
		{"world", 1, 7, 13},
		{"foo_bar", 2, 15, 22},
	}
	for i, w := range want {
		if toks[i].text != w.text || toks[i].pos != w.pos || toks[i].start != w.start || toks[i].end != w.end {
			t.Errorf("token %d = %+v, want text=%q pos=%d [%d,%d)", i, toks[i], w.text, w.pos, w.start, w.end)
		}
	}

	// remove_diacritics defaults to 1; 0 keeps the accents.
	if toks[1].text != "world" {
		t.Errorf("unicode61 default must fold Wörld to world, got %q", toks[1].text)
	}
	noDia := newFTS5Tokenizer("unicode61 remove_diacritics 0")
	if got := noDia.tokenize("Wörld", 0)[0].text; got != "wörld" {
		t.Errorf("remove_diacritics 0 keeps accents, got %q", got)
	}

	// ascii folds ASCII only and treats non-ASCII letters as
	// separators (the reference splits Wörld into w + rld).
	ascii := newFTS5Tokenizer("ascii")
	a := ascii.tokenize("Wörld ABC", 0)
	if len(a) != 3 || a[0].text != "w" || a[1].text != "rld" || a[2].text != "abc" {
		t.Fatalf("ascii tokens = %+v, want [w rld abc]", a)
	}

	// separators/tokenchars add exceptions to the default
	// classification (the default separators stay active).
	sep := newFTS5Tokenizer("unicode61 separators #")
	if got := sep.tokenize("a#b c", 0); len(got) != 3 || got[0].text != "a" || got[1].text != "b" || got[2].text != "c" {
		t.Fatalf("separators tokens = %+v, want [a b c]", got)
	}
	// A separator exception can split an otherwise-alphanumeric run.
	sepB := newFTS5Tokenizer("unicode61 separators b")
	if got := sepB.tokenize("ab cd", 0); len(got) != 2 || got[0].text != "a" || got[1].text != "cd" {
		t.Fatalf("separators-b tokens = %+v, want [a cd]", got)
	}
	tc := newFTS5Tokenizer("unicode61 tokenchars -")
	if got := tc.tokenize("a-b", 0); len(got) != 1 || got[0].text != "a-b" {
		t.Fatalf("tokenchars tokens = %+v", got)
	}

	// porter wraps the base tokenizer and stems tokens of 3..64 bytes.
	p := newFTS5Tokenizer("porter")
	pt := p.tokenize("Running quickly", 0)
	if len(pt) != 2 || pt[0].text != "run" || pt[1].text != "quickli" {
		t.Fatalf("porter tokens = %+v", pt)
	}
}

// TestFTS5_QueryParse covers the FTS5 MATCH grammar: phrase
// continuation, prefixes, caret anchors, colsets, OR/AND/NOT
// precedence, NEAR() clusters and the reference error texts.
func TestFTS5_QueryParse(t *testing.T) {
	tok := newFTS5Tokenizer("")
	parse := func(s string) (*fts5Query, error) {
		return parseFTS5Query(s, []string{"title", "body"}, -1, tok, fts5DetailFull)
	}
	phraseTerms := func(n fts5QNode) []string {
		if ph, ok := n.(*fts5QPhrase); ok {
			return ph.terms
		}
		return nil
	}

	q, err := parse("hello world")
	if err != nil {
		t.Fatal(err)
	}
	if q.root == nil {
		t.Fatal("empty root for 'hello world'")
	}
	// Adjacent nearsets are an implicit AND of single-term phrases.
	and, ok := q.root.(*fts5QAnd)
	if !ok {
		t.Fatalf("implicit AND root = %T", q.root)
	}
	if got := phraseTerms(and.left); !reflect.DeepEqual(got, []string{"hello"}) {
		t.Fatalf("left phrase terms = %v", got)
	}
	if got := phraseTerms(and.right); !reflect.DeepEqual(got, []string{"world"}) {
		t.Fatalf("right phrase terms = %v", got)
	}
	if len(q.phrases) != 2 {
		t.Fatalf("phrases = %d, want 2", len(q.phrases))
	}

	q, err = parse("hello OR world")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q.root.(*fts5QOr); !ok {
		t.Fatalf("root = %T, want *fts5QOr", q.root)
	}

	q, err = parse("hello AND world")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q.root.(*fts5QAnd); !ok {
		t.Fatalf("root = %T, want *fts5QAnd", q.root)
	}

	q, err = parse("hello NOT world")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q.root.(*fts5QNot); !ok {
		t.Fatalf("root = %T, want *fts5QNot", q.root)
	}

	// OR binds looser than AND: a OR b AND c => a OR (b AND c).
	q, err = parse("a OR b AND c")
	if err != nil {
		t.Fatal(err)
	}
	or, ok := q.root.(*fts5QOr)
	if !ok {
		t.Fatalf("root = %T, want *fts5QOr", q.root)
	}
	if _, ok := or.right.(*fts5QAnd); !ok {
		t.Fatalf("OR right = %T, want *fts5QAnd", or.right)
	}

	// Phrase continuation with +.
	q, err = parse("\"hello\" + \"world\"")
	if err != nil {
		t.Fatal(err)
	}
	if got := phraseTerms(q.root); !reflect.DeepEqual(got, []string{"hello", "world"}) {
		t.Fatalf("+ continuation terms = %v", got)
	}

	// Prefix star and caret anchor.
	q, err = parse("he*")
	if err != nil {
		t.Fatal(err)
	}
	ph := q.root.(*fts5QPhrase)
	if len(ph.prefixes) != 1 || !ph.prefixes[0] {
		t.Fatalf("he* must set prefixes[0], got %v", ph.prefixes)
	}
	q, err = parse("^hello")
	if err != nil {
		t.Fatal(err)
	}
	ph = q.root.(*fts5QPhrase)
	if !ph.first {
		t.Fatal("^hello must set first")
	}

	// Colset.
	q, err = parse("title : hello")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q.root.(*fts5QColset); !ok {
		t.Fatalf("colset root = %T, want *fts5QColset", q.root)
	}

	// NEAR() cluster with distance.
	q, err = parse("NEAR(hello world, 5)")
	if err != nil {
		t.Fatal(err)
	}
	near, ok := q.root.(*fts5QNear)
	if !ok {
		t.Fatalf("NEAR root = %T, want *fts5QNear", q.root)
	}
	if near.near != 5 || len(near.phrases) != 2 {
		t.Fatalf("NEAR = %+v", near)
	}

	// NEAR without distance defaults to 10.
	q, err = parse("NEAR(hello world)")
	if err != nil {
		t.Fatal(err)
	}
	if near, ok := q.root.(*fts5QNear); !ok || near.near != 10 {
		t.Fatalf("NEAR default = %+v", q.root)
	}

	// Reference error texts.
	for s, wantErr := range map[string]string{
		"":                  "fts5: syntax error near \"\"",
		"NOT hello":         "fts5: syntax error near \"NOT\"",
		"hello NOT":         "fts5: syntax error near \"\"",
		"hello OR OR world": "fts5: syntax error near \"OR\"",
		"hello^":            "fts5: syntax error near \"\"",
		"hello^2.0":         "fts5: syntax error near \".\"",
		"bar-":              "fts5: syntax error near \"\"",
		"hello-bar":         "no such column: bar",
		"-bar":              "no such column: bar",
		"foo:hello":         "no such column: foo",
		"NEAR(a, b)":        "expected integer, got \"b\"",
	} {
		if _, err := parse(s); err == nil || err.Error() != wantErr {
			t.Errorf("parse(%q) error = %v, want %q", s, err, wantErr)
		}
	}
}
