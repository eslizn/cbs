package lexer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// allKinds drains the lexer until EOF and returns the (Kind, Value) pairs.
func tokenize(t *testing.T, src string) []Token {
	t.Helper()
	l := New(src)
	var out []Token
	for {
		tk := l.Next()
		out = append(out, tk)
		if tk.Kind == TokEOF || tk.Kind == TokError {
			return out
		}
	}
}

func TestLexer_BasicSelect(t *testing.T) {
	toks := tokenize(t, "SELECT a, b FROM t WHERE a > 1 ORDER BY b DESC LIMIT 10")
	want := []Kind{
		TokKeyword, TokIdent, TokComma, TokIdent,
		TokKeyword, TokIdent,
		TokKeyword, TokIdent, TokGT, TokInteger,
		TokKeyword, TokKeyword, TokIdent, TokKeyword,
		TokKeyword, TokInteger,
		TokEOF,
	}
	require.Len(t, toks, len(want))
	for i := range want {
		require.Equal(t, want[i], toks[i].Kind, "tok #%d %q", i, toks[i].Value)
	}
}

func TestLexer_KeywordsCaseInsensitive(t *testing.T) {
	for _, s := range []string{"select", "SELECT", "SeLeCt"} {
		toks := tokenize(t, s)
		require.Equal(t, TokKeyword, toks[0].Kind, "src=%s", s)
		require.Equal(t, "SELECT", toks[0].UpperValue())
	}
}

func TestLexer_StringLiteral(t *testing.T) {
	toks := tokenize(t, `SELECT 'hello' || ' world'`)
	require.Equal(t, TokString, toks[1].Kind)
	require.Equal(t, "hello", toks[1].Value)
	require.Equal(t, TokPipePipe, toks[2].Kind)
	require.Equal(t, " world", toks[3].Value)
}

func TestLexer_StringDoubledQuote(t *testing.T) {
	toks := tokenize(t, `'it''s'`)
	require.Equal(t, TokString, toks[0].Kind)
	require.Equal(t, "it's", toks[0].Value)
}

func TestLexer_BlobLiteral(t *testing.T) {
	for _, s := range []string{`X'AABB'`, `x'aabb'`} {
		toks := tokenize(t, s)
		require.Equal(t, TokBlob, toks[0].Kind, "src=%s", s)
	}
}

func TestLexer_BlobOddLengthRejected(t *testing.T) {
	toks := tokenize(t, `X'ABC'`)
	require.Equal(t, TokError, toks[0].Kind)
}

func TestLexer_QuotedIdentDouble(t *testing.T) {
	toks := tokenize(t, `"my col"`)
	require.Equal(t, TokIdent, toks[0].Kind)
	require.Equal(t, "my col", toks[0].Value)
}

func TestLexer_QuotedIdentDoubledEscape(t *testing.T) {
	toks := tokenize(t, `"a""b"`)
	require.Equal(t, TokIdent, toks[0].Kind)
	require.Equal(t, `a"b`, toks[0].Value)
}

func TestLexer_QuotedIdentBracket(t *testing.T) {
	toks := tokenize(t, `[my col]`)
	require.Equal(t, TokIdent, toks[0].Kind)
	require.Equal(t, "my col", toks[0].Value)
}

func TestLexer_QuotedIdentBacktick(t *testing.T) {
	toks := tokenize(t, "`my col`")
	require.Equal(t, TokIdent, toks[0].Kind)
	require.Equal(t, "my col", toks[0].Value)
}

func TestLexer_NumberInteger(t *testing.T) {
	toks := tokenize(t, "42 0 999999999")
	require.Equal(t, TokInteger, toks[0].Kind)
	require.Equal(t, "42", toks[0].Value)
	require.Equal(t, TokInteger, toks[1].Kind)
	require.Equal(t, "0", toks[1].Value)
	require.Equal(t, TokInteger, toks[2].Kind)
}

func TestLexer_NumberHexInteger(t *testing.T) {
	toks := tokenize(t, "0x7fff 0XCAFE")
	require.Equal(t, TokInteger, toks[0].Kind)
	require.Equal(t, "0x7fff", toks[0].Value)
	require.Equal(t, TokInteger, toks[1].Kind)
	require.Equal(t, "0XCAFE", toks[1].Value)
}

func TestLexer_NumberFloat(t *testing.T) {
	cases := []struct {
		s    string
		want string
	}{
		{"1.5", "1.5"},
		{"0.1", "0.1"},
		{".25", ".25"},
		{"1e10", "1e10"},
		{"1.5e-3", "1.5e-3"},
		{"3E+2", "3E+2"},
	}
	for _, c := range cases {
		toks := tokenize(t, c.s)
		require.Equal(t, TokFloat, toks[0].Kind, "src=%s", c.s)
		require.Equal(t, c.want, toks[0].Value, "src=%s", c.s)
	}
}

func TestLexer_ParameterMarkers(t *testing.T) {
	toks := tokenize(t, "? :name @arg $val")
	require.Equal(t, TokQuestion, toks[0].Kind)
	require.Equal(t, TokNamedParam, toks[1].Kind)
	require.Equal(t, ":name", toks[1].Value)
	require.Equal(t, TokNamedParam, toks[2].Kind)
	require.Equal(t, "@arg", toks[2].Value)
	require.Equal(t, TokNamedParam, toks[3].Kind)
	require.Equal(t, "$val", toks[3].Value)
}

func TestLexer_Operators(t *testing.T) {
	toks := tokenize(t, "= == != <> < <= > >= + - * / % & | || ~")
	want := []Kind{
		TokEQ, TokEQ, TokNE, TokNE,
		TokLT, TokLE, TokGT, TokGE,
		TokPlus, TokMinus, TokStar, TokSlash, TokPercent,
		TokAmpersand, TokPipe, TokPipePipe, TokTilde,
		TokEOF,
	}
	require.Len(t, toks, len(want))
	for i := range want {
		require.Equal(t, want[i], toks[i].Kind, "tok #%d", i)
	}
}

func TestLexer_LineComment(t *testing.T) {
	toks := tokenize(t, "SELECT 1 -- trailing comment\n+ 2")
	require.Equal(t, TokKeyword, toks[0].Kind)
	require.Equal(t, TokInteger, toks[1].Kind)
	require.Equal(t, TokPlus, toks[2].Kind)
	require.Equal(t, TokInteger, toks[3].Kind)
}

func TestLexer_BlockComment(t *testing.T) {
	toks := tokenize(t, "SELECT 1 /* foo\nbar */ + 2")
	require.Equal(t, 4, len(toks)-1) // 4 tokens + EOF
}

func TestLexer_PositionTracking(t *testing.T) {
	toks := tokenize(t, "SELECT\n  a")
	// 'a' is on line 2, column 3.
	require.Equal(t, 2, toks[1].Line)
	require.Equal(t, 3, toks[1].Column)
}

func TestLexer_PeekDoesNotConsume(t *testing.T) {
	l := New("SELECT a")
	t1 := l.Peek()
	t2 := l.Peek()
	require.Equal(t, t1, t2)
	t3 := l.Next()
	require.Equal(t, t1, t3)
	t4 := l.Next()
	require.Equal(t, "a", t4.Value)
}

func TestLexer_UnterminatedString(t *testing.T) {
	toks := tokenize(t, "'oops")
	require.Equal(t, TokError, toks[0].Kind)
}

func TestLexer_UnterminatedQuotedIdent(t *testing.T) {
	toks := tokenize(t, `"oops`)
	require.Equal(t, TokError, toks[0].Kind)
}

func TestLexer_BadExponent(t *testing.T) {
	toks := tokenize(t, "1e")
	require.Equal(t, TokError, toks[0].Kind)
}

func TestLexer_DotIsToken(t *testing.T) {
	toks := tokenize(t, "t.col")
	require.Equal(t, TokIdent, toks[0].Kind)
	require.Equal(t, TokDot, toks[1].Kind)
	require.Equal(t, TokIdent, toks[2].Kind)
}

func FuzzLexer(f *testing.F) {
	f.Add("SELECT * FROM t WHERE a > 1")
	f.Add("'foo''bar'")
	f.Add("X'AB'")
	f.Add(":name @x $y")
	f.Add("/* comment */ -- comment\n")
	f.Fuzz(func(t *testing.T, src string) {
		l := New(src)
		for i := 0; i < 1000; i++ {
			tk := l.Next()
			if tk.Kind == TokEOF || tk.Kind == TokError {
				return
			}
		}
	})
}
