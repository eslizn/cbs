package lexer

import "strings"

// Lexer scans SQL source one token at a time.
type Lexer struct {
	src []byte
	pos int

	line, col int

	peeked    *Token
	peekedSet bool
}

// New returns a fresh Lexer over src.
func New(src string) *Lexer {
	return &Lexer{src: []byte(src), pos: 0, line: 1, col: 1}
}

// Peek returns the next token without consuming it.
func (l *Lexer) Peek() Token {
	if l.peekedSet {
		return *l.peeked
	}
	t := l.next()
	l.peeked = &t
	l.peekedSet = true
	return t
}

// Next returns the next token, advancing the cursor.
func (l *Lexer) Next() Token {
	if l.peekedSet {
		t := *l.peeked
		l.peekedSet = false
		l.peeked = nil
		return t
	}
	return l.next()
}

func (l *Lexer) next() Token {
	l.skipWhitespaceAndComments()
	if l.pos >= len(l.src) {
		return l.emit(TokEOF, "", l.pos, l.line, l.col)
	}

	startPos, startLine, startCol := l.pos, l.line, l.col
	c := l.src[l.pos]

	// Blob literal: X'...' / x'...'
	if (c == 'x' || c == 'X') && l.pos+1 < len(l.src) && l.src[l.pos+1] == '\'' {
		return l.scanBlobLiteral(startPos, startLine, startCol)
	}

	if isIdentStart(c) {
		return l.scanIdentOrKeyword(startPos, startLine, startCol)
	}
	if c == '"' {
		return l.scanQuotedIdent('"', '"', startPos, startLine, startCol)
	}
	if c == '`' {
		return l.scanQuotedIdent('`', '`', startPos, startLine, startCol)
	}
	if c == '[' {
		return l.scanQuotedIdent('[', ']', startPos, startLine, startCol)
	}
	if c == '\'' {
		return l.scanStringLiteral(startPos, startLine, startCol)
	}
	if isDigit(c) || (c == '.' && l.pos+1 < len(l.src) && isDigit(l.src[l.pos+1])) {
		return l.scanNumber(startPos, startLine, startCol)
	}
	switch c {
	case '?':
		l.advance()
		// ?N is a numbered parameter (SQLite's TK_VARIABLE with digits).
		for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
			l.advance()
		}
		return l.emit(TokQuestion, string(l.src[startPos:l.pos]), startPos, startLine, startCol)
	case ':', '@', '$':
		return l.scanNamedParam(startPos, startLine, startCol)
	}
	return l.scanPunctOrOp(startPos, startLine, startCol)
}

func (l *Lexer) skipWhitespaceAndComments() {
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		if isWS(c) {
			l.advance()
			continue
		}
		if c == '-' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '-' {
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.advance()
			}
			continue
		}
		if c == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '*' {
			l.advance()
			l.advance()
			for l.pos < len(l.src) {
				if l.src[l.pos] == '*' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '/' {
					l.advance()
					l.advance()
					break
				}
				l.advance()
			}
			continue
		}
		break
	}
}

func (l *Lexer) advance() {
	if l.pos >= len(l.src) {
		return
	}
	if l.src[l.pos] == '\n' {
		l.line++
		l.col = 1
	} else {
		l.col++
	}
	l.pos++
}

func (l *Lexer) emit(k Kind, v string, pos, line, col int) Token {
	return Token{Kind: k, Value: v, Pos: pos, Line: line, Column: col}
}

func (l *Lexer) errorTok(msg string, pos, line, col int) Token {
	return Token{Kind: TokError, Value: msg, Pos: pos, Line: line, Column: col}
}

func (l *Lexer) scanIdentOrKeyword(startPos, startLine, startCol int) Token {
	for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) {
		l.advance()
	}
	val := string(l.src[startPos:l.pos])
	if IsKeyword(strings.ToUpper(val)) {
		return l.emit(TokKeyword, val, startPos, startLine, startCol)
	}
	return l.emit(TokIdent, val, startPos, startLine, startCol)
}

// scanQuotedIdent reads an identifier quoted by either ("..." or `...`) or
// bracket form ([..]). For "" / “ doubling is the in-string escape; for []
// SQL Server style there is no escape.
func (l *Lexer) scanQuotedIdent(open, close byte, startPos, startLine, startCol int) Token {
	// Skip opening quote.
	l.advance()
	var sb strings.Builder
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		if c == close {
			// For "" / ``: doubled quote -> literal quote inside.
			if (close == '"' || close == '`') && l.pos+1 < len(l.src) && l.src[l.pos+1] == close {
				sb.WriteByte(close)
				l.advance()
				l.advance()
				continue
			}
			l.advance()
			return l.emit(TokIdent, sb.String(), startPos, startLine, startCol)
		}
		sb.WriteByte(c)
		l.advance()
	}
	return l.errorTok("unterminated quoted identifier", startPos, startLine, startCol)
}

// scanStringLiteral reads a 'foo' literal. ” is the doubled-escape for '.
// Returns the unescaped Value (without surrounding quotes).
func (l *Lexer) scanStringLiteral(startPos, startLine, startCol int) Token {
	l.advance() // opening '
	var sb strings.Builder
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		if c == '\'' {
			if l.pos+1 < len(l.src) && l.src[l.pos+1] == '\'' {
				sb.WriteByte('\'')
				l.advance()
				l.advance()
				continue
			}
			l.advance()
			return l.emit(TokString, sb.String(), startPos, startLine, startCol)
		}
		sb.WriteByte(c)
		l.advance()
	}
	return l.errorTok("unterminated string literal", startPos, startLine, startCol)
}

// scanBlobLiteral reads X'AABB...' / x'AABB...'. Hex chars only; even count.
// Returns the hex chars (without X prefix or quotes) as Value.
func (l *Lexer) scanBlobLiteral(startPos, startLine, startCol int) Token {
	l.advance() // X
	l.advance() // '
	hexStart := l.pos
	for l.pos < len(l.src) && l.src[l.pos] != '\'' {
		if !isHex(l.src[l.pos]) {
			l.advance()
			return l.errorTok("invalid hex digit in blob literal", startPos, startLine, startCol)
		}
		l.advance()
	}
	if l.pos >= len(l.src) {
		return l.errorTok("unterminated blob literal", startPos, startLine, startCol)
	}
	hex := string(l.src[hexStart:l.pos])
	l.advance() // closing '
	if len(hex)%2 != 0 {
		return l.errorTok("blob literal must have even number of hex digits", startPos, startLine, startCol)
	}
	return l.emit(TokBlob, hex, startPos, startLine, startCol)
}

// scanNumber recognises integers and floats (with exponent).
func (l *Lexer) scanNumber(startPos, startLine, startCol int) Token {
	// SQLite accepts hexadecimal integer literals such as 0x7fff. Keep the
	// original spelling so strconv.ParseInt(..., 0, ...) at the execution
	// boundary handles both decimal and hexadecimal consistently.
	if l.src[l.pos] == '0' && l.pos+1 < len(l.src) && (l.src[l.pos+1] == 'x' || l.src[l.pos+1] == 'X') {
		l.advance()
		l.advance()
		hexStart := l.pos
		for l.pos < len(l.src) && isHexDigit(l.src[l.pos]) {
			l.advance()
		}
		if l.pos == hexStart {
			return l.errorTok("malformed hexadecimal integer", startPos, startLine, startCol)
		}
		return l.emit(TokInteger, string(l.src[startPos:l.pos]), startPos, startLine, startCol)
	}
	isFloat := false
	for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
		l.advance()
	}
	if l.pos < len(l.src) && l.src[l.pos] == '.' {
		isFloat = true
		l.advance()
		for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
			l.advance()
		}
	}
	if l.pos < len(l.src) && (l.src[l.pos] == 'e' || l.src[l.pos] == 'E') {
		isFloat = true
		l.advance()
		if l.pos < len(l.src) && (l.src[l.pos] == '+' || l.src[l.pos] == '-') {
			l.advance()
		}
		if l.pos >= len(l.src) || !isDigit(l.src[l.pos]) {
			return l.errorTok("malformed exponent", startPos, startLine, startCol)
		}
		for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
			l.advance()
		}
	}
	val := string(l.src[startPos:l.pos])
	if isFloat {
		return l.emit(TokFloat, val, startPos, startLine, startCol)
	}
	return l.emit(TokInteger, val, startPos, startLine, startCol)
}

func isHexDigit(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func (l *Lexer) scanNamedParam(startPos, startLine, startCol int) Token {
	l.advance() // : @ $
	if l.pos >= len(l.src) || !isIdentStart(l.src[l.pos]) {
		return l.errorTok("expected identifier after :/@/$", startPos, startLine, startCol)
	}
	for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) {
		l.advance()
	}
	return l.emit(TokNamedParam, string(l.src[startPos:l.pos]), startPos, startLine, startCol)
}

func (l *Lexer) scanPunctOrOp(startPos, startLine, startCol int) Token {
	c := l.src[l.pos]
	switch c {
	case '(':
		l.advance()
		return l.emit(TokLParen, "(", startPos, startLine, startCol)
	case ')':
		l.advance()
		return l.emit(TokRParen, ")", startPos, startLine, startCol)
	case ',':
		l.advance()
		return l.emit(TokComma, ",", startPos, startLine, startCol)
	case ';':
		l.advance()
		return l.emit(TokSemicolon, ";", startPos, startLine, startCol)
	case '.':
		l.advance()
		return l.emit(TokDot, ".", startPos, startLine, startCol)
	case '*':
		l.advance()
		return l.emit(TokStar, "*", startPos, startLine, startCol)
	case '+':
		l.advance()
		return l.emit(TokPlus, "+", startPos, startLine, startCol)
	case '-':
		l.advance()
		if l.pos < len(l.src) && l.src[l.pos] == '>' {
			l.advance()
			if l.pos < len(l.src) && l.src[l.pos] == '>' {
				l.advance()
				return l.emit(TokArrowText, "->>", startPos, startLine, startCol)
			}
			return l.emit(TokArrow, "->", startPos, startLine, startCol)
		}
		return l.emit(TokMinus, "-", startPos, startLine, startCol)
	case '/':
		l.advance()
		return l.emit(TokSlash, "/", startPos, startLine, startCol)
	case '%':
		l.advance()
		return l.emit(TokPercent, "%", startPos, startLine, startCol)
	case '~':
		l.advance()
		return l.emit(TokTilde, "~", startPos, startLine, startCol)
	case '&':
		l.advance()
		return l.emit(TokAmpersand, "&", startPos, startLine, startCol)
	case '|':
		l.advance()
		if l.pos < len(l.src) && l.src[l.pos] == '|' {
			l.advance()
			return l.emit(TokPipePipe, "||", startPos, startLine, startCol)
		}
		return l.emit(TokPipe, "|", startPos, startLine, startCol)
	case '<':
		l.advance()
		if l.pos < len(l.src) {
			switch l.src[l.pos] {
			case '=':
				l.advance()
				return l.emit(TokLE, "<=", startPos, startLine, startCol)
			case '>':
				l.advance()
				return l.emit(TokNE, "<>", startPos, startLine, startCol)
			case '<':
				l.advance()
				return l.emit(TokLShift, "<<", startPos, startLine, startCol)
			}
		}
		return l.emit(TokLT, "<", startPos, startLine, startCol)
	case '>':
		l.advance()
		if l.pos < len(l.src) {
			switch l.src[l.pos] {
			case '=':
				l.advance()
				return l.emit(TokGE, ">=", startPos, startLine, startCol)
			case '>':
				l.advance()
				return l.emit(TokRShift, ">>", startPos, startLine, startCol)
			}
		}
		return l.emit(TokGT, ">", startPos, startLine, startCol)
	case '=':
		l.advance()
		if l.pos < len(l.src) && l.src[l.pos] == '=' {
			l.advance()
		}
		return l.emit(TokEQ, "=", startPos, startLine, startCol)
	case '!':
		l.advance()
		if l.pos < len(l.src) && l.src[l.pos] == '=' {
			l.advance()
			return l.emit(TokNE, "!=", startPos, startLine, startCol)
		}
		return l.errorTok("unexpected '!'", startPos, startLine, startCol)
	}
	l.advance()
	return l.errorTok("unexpected character "+string(c), startPos, startLine, startCol)
}

// helpers
func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}
func isIdentCont(c byte) bool { return isIdentStart(c) || isDigit(c) }
func isDigit(c byte) bool     { return c >= '0' && c <= '9' }
func isHex(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}
func isWS(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
