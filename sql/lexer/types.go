// Package lexer is the SQLite-flavoured SQL scanner used by cbs.
//
// Defines the token set needed by simple SELECT queries: identifiers,
// keywords, string / blob / numeric literals, parameter markers, comments,
// punctuation, and operators (arithmetic / comparison / logical / IN /
// LIKE / IS [NOT] NULL).
//
// Keyword matching is case-insensitive (SELECT == select).
package lexer

import "fmt"

// Kind is the token type.
type Kind uint8

const (
	TokError Kind = iota
	TokEOF

	TokIdent      // unquoted, "quoted", `quoted`, [quoted]
	TokKeyword    // upper-case form is in the keyword table
	TokString     // 'foo' (single-quoted)
	TokBlob       // X'AABB'
	TokInteger    // 1234
	TokFloat      // 1.5e2
	TokQuestion   // bare ?
	TokNamedParam // :name / @name / $name

	// Punctuation
	TokLParen
	TokRParen
	TokComma
	TokSemicolon
	TokDot
	TokStar // bare * (also used as "all columns" in SELECT)

	// Arithmetic
	TokPlus
	TokMinus
	TokSlash
	TokPercent

	// Comparison
	TokLT
	TokLE
	TokGT
	TokGE
	TokEQ // = or ==
	TokNE // != or <>

	// Bitwise / string
	TokAmpersand // &
	TokPipe      // |
	TokPipePipe  // ||  (string concat)

	// Tilde for NOT-bitwise
	TokTilde

	// Bitwise shift
	TokLShift // <<
	TokRShift // >>

	TokArrow     // ->
	TokArrowText // ->>
)

// String returns a debug representation.
func (k Kind) String() string {
	switch k {
	case TokError:
		return "ERROR"
	case TokEOF:
		return "EOF"
	case TokIdent:
		return "IDENT"
	case TokKeyword:
		return "KW"
	case TokString:
		return "STRING"
	case TokBlob:
		return "BLOB"
	case TokInteger:
		return "INT"
	case TokFloat:
		return "FLOAT"
	case TokQuestion:
		return "?"
	case TokNamedParam:
		return "NAMED_PARAM"
	case TokLParen:
		return "("
	case TokRParen:
		return ")"
	case TokComma:
		return ","
	case TokSemicolon:
		return ";"
	case TokDot:
		return "."
	case TokStar:
		return "*"
	case TokPlus:
		return "+"
	case TokMinus:
		return "-"
	case TokSlash:
		return "/"
	case TokPercent:
		return "%"
	case TokLT:
		return "<"
	case TokLE:
		return "<="
	case TokGT:
		return ">"
	case TokGE:
		return ">="
	case TokEQ:
		return "="
	case TokNE:
		return "!="
	case TokAmpersand:
		return "&"
	case TokPipe:
		return "|"
	case TokPipePipe:
		return "||"
	case TokTilde:
		return "~"
	case TokLShift:
		return "<<"
	case TokRShift:
		return ">>"
	case TokArrow:
		return "->"
	case TokArrowText:
		return "->>"
	}
	return fmt.Sprintf("Kind(%d)", k)
}

// Token is one scanned lexical element.
type Token struct {
	Kind   Kind
	Value  string // raw source text (case preserved); for keywords callers should use UpperValue
	Pos    int    // byte offset into source
	Line   int
	Column int
}

// UpperValue returns Value upper-cased; convenient for keyword comparisons.
func (t Token) UpperValue() string {
	out := make([]byte, len(t.Value))
	for i := 0; i < len(t.Value); i++ {
		c := t.Value[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		out[i] = c
	}
	return string(out)
}
