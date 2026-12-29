package exec

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/errs"
)

// sqlitePrintf renders a format string with SQLite 3.55.0 printf() semantics,
// ported from sqlite3_str_vappendf (VXPRINTF) and sqlite3_result_str().
// Non-NULL format strings always yield TEXT (including "" for printf(”) or
// formats whose first conversion is invalid); NULL is only returned by the
// caller when no format argument is passed or the format argument is NULL.
func sqlitePrintf(formatString string, args []format.Value) (string, bool) {
	s, isNull, _ := sqlitePrintfErr(formatString, args)
	return s, isNull
}

var maxPrintfLen = maxSQLStringOrBlobLen

func checkPrintfLen(outLen, add int) error {
	if add > maxPrintfLen || outLen > maxPrintfLen-add {
		return errs.New(errs.TooBig, "string or blob too big")
	}
	return nil
}

func sqlitePrintfErr(formatString string, args []format.Value) (string, bool, error) {
	a := &printfArgs{args: args}
	var out strings.Builder
	null := false // SQLite 3.54.0+: sqlite3_result_str returns "" (non-NULL TEXT) on empty output
	f := formatString
	for i := 0; i < len(f); i++ {
		c := f[i]
		if c != '%' {
			if err := checkPrintfLen(out.Len(), 1); err != nil {
				return "", false, err
			}
			out.WriteByte(c)
			null = false
			continue
		}
		i++
		if i >= len(f) {
			if err := checkPrintfLen(out.Len(), 1); err != nil {
				return "", false, err
			}
			out.WriteByte('%')
			null = false
			break
		}
		c = f[i]

		// Flags.
		flagLeftJustify := false
		flagPrefix := byte(0)
		flagAlternate := false
		flagAltform2 := false
		flagZeroPad := false
		cThousand := byte(0)
		for {
			switch c {
			case '-':
				flagLeftJustify = true
			case '+':
				flagPrefix = '+'
			case ' ':
				if flagPrefix == 0 {
					flagPrefix = ' '
				}
			case '#':
				flagAlternate = true
			case '!':
				flagAltform2 = true
			case '0':
				flagZeroPad = true
			case ',':
				cThousand = ','
			case 'l':
				// length modifier ignored for SQL function args
			default:
				goto flagsDone
			}
			i++
			if i >= len(f) {
				c = 0
				break
			}
			c = f[i]
		}
	flagsDone:
		if c == 0 {
			break
		}

		// Width.
		width := 0
		if c == '*' {
			i++
			if i >= len(f) {
				c = 0
			} else {
				c = f[i]
			}
			w := a.getInt()
			if w < 0 {
				flagLeftJustify = true
				if w < -maxSQLStringOrBlobLen {
					return "", false, errs.New(errs.TooBig, "string or blob too big")
				}
				width = int(-w)
			} else {
				if w > maxSQLStringOrBlobLen {
					return "", false, errs.New(errs.TooBig, "string or blob too big")
				}
				width = int(w)
			}
		} else if c >= '1' && c <= '9' {
			for c >= '0' && c <= '9' {
				if width > maxSQLStringOrBlobLen {
					return "", false, errs.New(errs.TooBig, "string or blob too big")
				}
				width = width*10 + int(c-'0')
				i++
				if i >= len(f) {
					c = 0
					break
				}
				c = f[i]
			}
		}

		// Precision.
		precision := -1
		if c == '.' {
			i++
			if i >= len(f) {
				c = 0
			} else {
				c = f[i]
			}
			precision = 0
			if c == '*' {
				i++
				if i >= len(f) {
					c = 0
				} else {
					c = f[i]
				}
				p := a.getInt()
				if p > maxSQLStringOrBlobLen {
					return "", false, errs.New(errs.TooBig, "string or blob too big")
				}
				if p < 0 {
					precision = -1
				} else {
					precision = int(p)
				}
			} else {
				for c >= '0' && c <= '9' {
					if precision > maxSQLStringOrBlobLen {
						return "", false, errs.New(errs.TooBig, "string or blob too big")
					}
					precision = precision*10 + int(c-'0')
					i++
					if i >= len(f) {
						c = 0
						break
					}
					c = f[i]
				}
			}
		}

		if width > maxSQLStringOrBlobLen || precision > maxSQLStringOrBlobLen {
			return "", false, errs.New(errs.TooBig, "string or blob too big")
		}

		// Conversion type.
		infop := printfInfoOf(c)
		if infop == nil {
			// Unknown conversion: stop formatting; the accumulated
			// output so far is the result (NULL if empty).
			return out.String(), null, nil
		}
		xtype := infop.typ

		bufpt := ""
		length := 0

		switch xtype {
		case etFLOAT, etEXP, etGENERIC:
			realvalue := a.getDouble()
			if precision < 0 {
				precision = 6
			}
			iRound := 0
			switch xtype {
			case etFLOAT:
				iRound = -precision
			case etGENERIC:
				if precision == 0 {
					precision = 1
				}
				iRound = precision
			default: // etEXP
				iRound = precision + 1
			}
			mxRound := 16
			if flagAltform2 {
				mxRound = 20
			}
			s := fpDecode(realvalue, iRound, mxRound)
			if s.isSpecial == 2 {
				if flagZeroPad {
					bufpt = "null"
				} else {
					bufpt = "NaN"
				}
				length = len(bufpt)
				goto doWidth
			} else if s.isSpecial == 1 {
				if flagZeroPad {
					s.z = "9"
					s.iDP = 1000
					s.n = 1
				} else {
					if s.sign == '-' {
						bufpt = "-Inf"
					} else if flagPrefix != 0 {
						bufpt = string(flagPrefix) + "Inf"
					} else {
						bufpt = "Inf"
					}
					length = len(bufpt)
					goto doWidth
				}
			}
			var prefix byte
			if s.sign == '-' {
				if flagAlternate && flagPrefix == 0 && xtype == etFLOAT && s.iDP <= iRound {
					prefix = 0
				} else {
					prefix = '-'
				}
			} else {
				prefix = flagPrefix
			}
			digits := s.z
			n := s.n
			iDP := s.iDP
			exp := 0

			rtz := false
			if xtype == etGENERIC {
				exp = iDP - 1
				precision--
				rtz = !flagAlternate
				if exp < -4 || exp > precision {
					xtype = etEXP
				} else {
					precision = precision - exp
					xtype = etFLOAT
				}
			} else {
				rtz = flagAltform2
			}
			e2 := 0
			if xtype == etEXP {
				e2 = 0
			} else {
				e2 = iDP - 1
			}

			flagDp := false
			if precision > 0 || flagAlternate || flagAltform2 {
				flagDp = true
			}
			var sb strings.Builder
			if prefix != 0 {
				sb.WriteByte(prefix)
			}
			j := 0
			if e2 < 0 {
				sb.WriteByte('0')
			} else if cThousand != 0 {
				for ; e2 >= 0; e2-- {
					if j < n {
						sb.WriteByte(digits[j])
						j++
					} else {
						sb.WriteByte('0')
					}
					if e2%3 == 0 && e2 > 1 {
						sb.WriteByte(cThousand)
					}
				}
			} else {
				j = e2 + 1
				if j > n {
					j = n
				}
				sb.WriteString(digits[:j])
				e2 -= j
				if e2 >= 0 {
					for k := 0; k <= e2; k++ {
						sb.WriteByte('0')
					}
					e2 = -1
				}
			}
			if flagDp {
				sb.WriteByte('.')
			}
			if e2 < -1 && precision > 0 {
				nn := -1 - e2
				if nn > precision {
					nn = precision
				}
				for k := 0; k < nn; k++ {
					sb.WriteByte('0')
				}
				precision -= nn
			}
			if precision > 0 {
				nn := n - j
				if nn > precision {
					nn = precision
				}
				if nn > 0 {
					sb.WriteString(digits[j : j+nn])
					precision -= nn
				}
				if precision > 0 && !rtz {
					for k := 0; k < precision; k++ {
						sb.WriteByte('0')
					}
				}
			}
			// Remove trailing zeros and "." if nothing follows.
			if rtz && flagDp {
				t := sb.String()
				end := len(t)
				for end > 0 && t[end-1] == '0' {
					end--
				}
				if end > 0 && t[end-1] == '.' {
					if flagAltform2 {
						// keep a trailing 0 after the decimal point
						sb.Reset()
						sb.WriteString(t[:end])
						sb.WriteByte('0')
					} else {
						end--
						sb.Reset()
						sb.WriteString(t[:end])
					}
				} else {
					sb.Reset()
					sb.WriteString(t[:end])
				}
			}
			// Exponent suffix.
			if xtype == etEXP {
				exp = iDP - 1
				if infop.charset != 0 {
					sb.WriteByte('E')
				} else {
					sb.WriteByte('e')
				}
				if exp < 0 {
					sb.WriteByte('-')
					exp = -exp
				} else {
					sb.WriteByte('+')
				}
				if exp >= 100 {
					sb.WriteByte(byte(exp/100 + '0'))
					exp %= 100
				}
				sb.WriteByte(byte(exp/10 + '0'))
				sb.WriteByte(byte(exp%10 + '0'))
			}
			bufpt = sb.String()
			length = len(bufpt)
			// Width padding.
			if length < width {
				nPad := width - length
				if err := checkPrintfLen(out.Len(), width); err != nil {
					return "", false, err
				}
				if flagLeftJustify {
					for k := 0; k < nPad; k++ {
						sb.WriteByte(' ')
					}
				} else if !flagZeroPad {
					pad := strings.Repeat(" ", nPad)
					sb.Reset()
					sb.WriteString(pad)
					sb.WriteString(bufpt)
				} else {
					body := bufpt
					sign := ""
					if len(body) > 0 && (body[0] == '-' || body[0] == '+' || body[0] == ' ') {
						sign = body[:1]
						body = body[1:]
					}
					sb.Reset()
					sb.WriteString(sign)
					for k := 0; k < nPad; k++ {
						sb.WriteByte('0')
					}
					sb.WriteString(body)
				}
				bufpt = sb.String()
				length = len(bufpt)
			}
			if err := checkPrintfLen(out.Len(), len(bufpt)); err != nil {
				return "", false, err
			}
			out.WriteString(bufpt)
			null = false
			continue
		case etRADIX, etDECIMAL, etORDINAL, etPOINTER:
			var longvalue uint64
			var prefix byte
			if infop.flags&1 != 0 { // FLAG_SIGNED
				v := a.getInt()
				if v < 0 {
					longvalue = ^uint64(v) + 1
					prefix = '-'
				} else {
					longvalue = uint64(v)
					prefix = flagPrefix
				}
			} else {
				longvalue = uint64(a.getInt())
				prefix = 0
			}
			if longvalue == 0 {
				flagAlternate = false
			}
			if flagZeroPad {
				if flagAlternate && infop.prefix != 0 {
					width -= len(printfPrefix(infop.prefix))
				}
				if precision < width-int(boolToInt(prefix != 0)) {
					precision = width - int(boolToInt(prefix != 0))
				}
			}
			base := int(infop.base)
			digits := ""
			if xtype == etORDINAL {
				ord := "thstndrd"
				x := int(longvalue % 10)
				if x >= 4 || (longvalue/10)%10 == 1 {
					x = 0
				}
				digits = ord[x*2 : x*2+2]
			}
			if base == 10 {
				digits = strconv.FormatUint(longvalue, 10) + digits
			} else {
				d := strconv.FormatUint(longvalue, base)
				if infop.charset != 0 {
					d = strings.ToUpper(d)
				}
				digits = d + digits
			}
			length = len(digits)
			if precision > length {
				nn := precision - length
				digits = strings.Repeat("0", nn) + digits
				length = precision
			}
			if cThousand != 0 {
				nn := (length - 1) / 3
				if nn > 0 {
					var sb strings.Builder
					for k := 0; k < length; k++ {
						if k > 0 && (length-k)%3 == 0 {
							sb.WriteByte(cThousand)
						}
						sb.WriteByte(digits[k])
					}
					digits = sb.String()
					length = len(digits)
				}
			}
			if prefix != 0 {
				digits = string(prefix) + digits
			}
			if flagAlternate && infop.prefix != 0 {
				digits = printfPrefix(infop.prefix) + digits
			}
			bufpt = digits
			length = len(bufpt)
			goto doWidth
		case etSTRING, etDYNSTRING:
			t := a.getText()
			if t == nil {
				bufpt = ""
			} else {
				bufpt = string(t)
			}
			if precision >= 0 {
				if flagAltform2 {
					length = utf8PrefixLen(bufpt, precision)
				} else {
					length = precision
					if length > len(bufpt) {
						length = len(bufpt)
					}
				}
			} else {
				length = len(bufpt)
			}
			goto adjustWidthForUTF8
		case etESCAPE_q, etESCAPE_Q, etESCAPE_w:
			var q byte = '\''
			needQuote := 0
			var escarg string
			if xtype == etESCAPE_w {
				q = '"'
				flagAlternate = false
			}
			t := a.getText()
			if t == nil {
				if xtype == etESCAPE_Q {
					escarg = "NULL"
				} else {
					escarg = "(NULL)"
				}
			} else {
				escarg = string(t)
				if xtype == etESCAPE_Q {
					needQuote = 1
				}
			}
			k := precision
			i := 0
			n := 0
			for ; k != 0 && i < len(escarg); i++ {
				ch := escarg[i]
				if ch == q {
					n++
				}
				if flagAltform2 && ch&0xc0 == 0xc0 {
					for i+1 < len(escarg) && escarg[i+1]&0xc0 == 0x80 {
						i++
					}
				}
				k--
			}
			if flagAlternate {
				nBack := 0
				nCtrl := 0
				for k2 := 0; k2 < i; k2++ {
					if escarg[k2] == '\\' {
						nBack++
					} else if escarg[k2] <= 0x1f {
						nCtrl++
					}
				}
				if nCtrl != 0 || xtype == etESCAPE_q {
					n += nBack + 5*nCtrl
					if xtype == etESCAPE_Q {
						n += 10
						needQuote = 2
					}
				} else {
					flagAlternate = false
				}
			}
			buf := make([]byte, 0, n+i+3)
			if needQuote == 2 {
				buf = append(buf, "unistr('"...)
			} else if needQuote == 1 {
				buf = append(buf, '\'')
			}
			k2 := i
			if flagAlternate {
				for i2 := 0; i2 < k2; i2++ {
					ch := escarg[i2]
					buf = append(buf, ch)
					if ch == q {
						buf = append(buf, ch)
					} else if ch == '\\' {
						buf = append(buf, '\\')
					} else if ch <= 0x1f {
						// rewrite as \u00XX
						buf[len(buf)-1] = '\\'
						buf = append(buf, 'u', '0', '0')
						if ch >= 0x10 {
							buf = append(buf, '1')
						} else {
							buf = append(buf, '0')
						}
						buf = append(buf, "0123456789abcdef"[ch&0xf])
					}
				}
			} else {
				for i2 := 0; i2 < k2; i2++ {
					ch := escarg[i2]
					buf = append(buf, ch)
					if ch == q {
						buf = append(buf, ch)
					}
				}
			}
			if needQuote != 0 {
				buf = append(buf, '\'')
				if needQuote == 2 {
					buf = append(buf, ')')
				}
			}
			bufpt = string(buf)
			length = len(bufpt)
			goto adjustWidthForUTF8
		case etESCAPE_j, etESCAPE_J:
			t := a.getText()
			if t == nil {
				if xtype == etESCAPE_J {
					bufpt = "null"
				} else {
					bufpt = ""
				}
			} else {
				escarg := string(t)
				px := len(escarg)
				if precision >= 0 {
					if flagAltform2 {
						px = utf8PrefixLen(escarg, precision)
					} else if precision < px {
						px = precision
					}
				}
				var sb strings.Builder
				sb.Grow(px + 2)
				if xtype == etESCAPE_J {
					sb.WriteByte('"')
				}
				const hexDigits = "0123456789abcdef"
				for k2 := 0; k2 < px; k2++ {
					ch := escarg[k2]
					if ch == '"' || ch == '\\' {
						sb.WriteByte('\\')
						sb.WriteByte(ch)
					} else if ch <= 0x1f {
						sb.WriteByte('\\')
						if (uint(1)<<ch)&0x3700 != 0 {
							sb.WriteByte("btn?fr"[ch-8])
						} else {
							sb.WriteString("u00")
							sb.WriteByte(hexDigits[ch>>4])
							sb.WriteByte(hexDigits[ch&0xf])
						}
					} else {
						sb.WriteByte(ch)
					}
				}
				if xtype == etESCAPE_J {
					sb.WriteByte('"')
				}
				bufpt = sb.String()
			}
			length = len(bufpt)
			goto adjustWidthForUTF8
		case etCHARX:
			// SQLite's %c takes a text argument and renders its first
			// UTF-8 character (integers are converted to text first, so
			// printf('%c', 65) → '6' from "65"). A precision N > 1
			// repeats the character N times.
			t := a.getText()
			buf := make([]byte, 4)
			length = 1
			if len(t) > 0 {
				buf[0] = t[0]
				if buf[0]&0xc0 == 0xc0 {
					for length < 4 && length < len(t) && t[length]&0xc0 == 0x80 {
						buf[length] = t[length]
						length++
					}
				}
			} else {
				buf[0] = 0
			}
			if precision > 1 {
				nPrior := 1
				width -= precision - 1
				if width > 1 && !flagLeftJustify {
					if err := checkPrintfLen(out.Len(), width-1); err != nil {
						return "", false, err
					}
					for k := 0; k < width-1; k++ {
						out.WriteByte(' ')
					}
					null = false
					width = 0
				}
				if err := checkPrintfLen(out.Len(), length); err != nil {
					return "", false, err
				}
				out.Write(buf[:length])
				null = false
				precision--
				for precision > 1 {
					// SQLite doubles the output by copying the previous
					// tail (nCopyBytes bytes), capping nPrior so the total
					// never exceeds precision characters.
					if nPrior > precision-1 {
						nPrior = precision - 1
					}
					nCopyBytes := length * nPrior
					if err := checkPrintfLen(out.Len(), nCopyBytes); err != nil {
						return "", false, err
					}
					for nCopyBytes > 0 {
						out.Write(buf[:length])
						nCopyBytes -= length
					}
					precision -= nPrior
					nPrior *= 2
				}
			}
			bufpt = string(buf[:length])
			flagAltform2 = true
			goto adjustWidthForUTF8
		case etPERCENT:
			bufpt = "%"
			length = 1
			goto doWidth
		case etSIZE:
			// %n in SQL printf mode produces no output and consumes no
			// argument.
			length = 0
			width = 0
			goto doWidth
		}

	adjustWidthForUTF8:
		if flagAltform2 && width > 0 {
			// Adjust width to account for extra bytes in UTF-8 chars.
			ii := length - 1
			for ii >= 0 {
				if bufpt[ii]&0xc0 == 0x80 {
					width++
				}
				ii--
			}
		}

	doWidth:
		width -= length
		if width > 0 {
			if err := checkPrintfLen(out.Len(), width+length); err != nil {
				return "", false, err
			}
			if !flagLeftJustify {
				for k := 0; k < width; k++ {
					out.WriteByte(' ')
				}
			}
			out.WriteString(bufpt[:length])
			if flagLeftJustify {
				for k := 0; k < width; k++ {
					out.WriteByte(' ')
				}
			}
		} else {
			if err := checkPrintfLen(out.Len(), length); err != nil {
				return "", false, err
			}
			out.WriteString(bufpt[:length])
		}
		null = false
	}
	return out.String(), null, nil
}

// utf8PrefixLen returns the byte length of the longest prefix of s with
// at most max UTF-8 characters.
func utf8PrefixLen(s string, max int) int {
	runes := 0
	for i := 0; i < len(s); {
		_, sz := decodeRune(s[i:])
		if sz == 0 {
			break
		}
		runes++
		i += sz
		if runes == max {
			return i
		}
	}
	return len(s)
}

func decodeRune(s string) (rune, int) {
	if len(s) == 0 {
		return 0, 0
	}
	c := s[0]
	if c < 0x80 {
		return rune(c), 1
	}
	n := 0
	switch {
	case c&0xe0 == 0xc0:
		n = 2
	case c&0xf0 == 0xe0:
		n = 3
	case c&0xf8 == 0xf0:
		n = 4
	default:
		return rune(c), 1
	}
	if len(s) < n {
		return rune(c), 1
	}
	for i := 1; i < n; i++ {
		if s[i]&0xc0 != 0x80 {
			return rune(c), 1
		}
	}
	r := rune(c & (0x3f >> uint(n)))
	for i := 1; i < n; i++ {
		r = r<<6 | rune(s[i]&0x3f)
	}
	return r, n
}

// printfPrefix returns the alternate-form prefix for a radix conversion
// (aPrefix offsets in SQLite: 1 → "0x", 2 → "0", 4 → "0X").
func printfPrefix(offset int) string {
	switch offset {
	case 1:
		return "0x"
	case 2:
		return "0"
	case 4:
		return "0X"
	}
	return ""
}

// printfArgs wraps the SQL function arguments with SQLite's arg getters:
// out-of-range reads yield 0 / 0.0 / NULL without consuming.
type printfArgs struct {
	args []format.Value
	used int
}

func (a *printfArgs) getInt() int64 {
	if a.used >= len(a.args) {
		return 0
	}
	v := a.args[a.used]
	a.used++
	return valueToInt64Strict(v)
}

func (a *printfArgs) getDouble() float64 {
	if a.used >= len(a.args) {
		return 0
	}
	v := a.args[a.used]
	a.used++
	switch v.Kind {
	case format.ValueNull:
		return 0
	case format.ValueInt:
		return float64(v.Int)
	case format.ValueFloat:
		return v.Float
	case format.ValueText, format.ValueBlob:
		f, _ := strconv.ParseFloat(trimNumericPrefix(string(v.Bytes)), 64)
		return f
	}
	return 0
}

func (a *printfArgs) getText() []byte {
	if a.used >= len(a.args) {
		return nil
	}
	v := a.args[a.used]
	a.used++
	if v.Kind == format.ValueNull {
		return nil
	}
	// SQLite treats %s/%q/%Q arguments as C strings: text stops at the
	// first NUL byte (blob X'00' renders as an empty string).
	t := []byte(valueToText(v))
	if i := bytes.IndexByte(t, 0); i >= 0 {
		t = t[:i]
	}
	return t
}

// trimNumericPrefix extracts the longest numeric prefix of s (SQLite's
// sqlite3AtoF accepts a leading numeric prefix).
func trimNumericPrefix(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n') {
		i++
	}
	j := i
	if j < len(s) && (s[j] == '+' || s[j] == '-') {
		j++
	}
	digits := false
	for j < len(s) && s[j] >= '0' && s[j] <= '9' {
		j++
		digits = true
	}
	if j < len(s) && s[j] == '.' {
		j++
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
			digits = true
		}
	}
	if digits && j < len(s) && (s[j] == 'e' || s[j] == 'E') {
		k := j + 1
		if k < len(s) && (s[k] == '+' || s[k] == '-') {
			k++
		}
		if k < len(s) && s[k] >= '0' && s[k] <= '9' {
			j = k
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
		}
	}
	return s[i:j]
}

// valueToInt64Strict mirrors sqlite3VdbeIntValue for printf arguments:
// text/blob parse a numeric prefix; garbage yields 0.
func valueToInt64Strict(v format.Value) int64 {
	switch v.Kind {
	case format.ValueNull:
		return 0
	case format.ValueInt:
		return v.Int
	case format.ValueFloat:
		return int64(v.Float)
	case format.ValueText, format.ValueBlob:
		p := trimNumericPrefix(string(v.Bytes))
		if p == "" {
			return 0
		}
		neg := false
		body := p
		if body[0] == '+' || body[0] == '-' {
			neg = body[0] == '-'
			body = body[1:]
		}
		// integer part
		intPart := body
		if idx := strings.IndexAny(body, ".eE"); idx >= 0 {
			intPart = body[:idx]
		}
		if intPart == "" {
			return 0
		}
		n, err := strconv.ParseInt(intPart, 10, 64)
		if err != nil {
			if errors.Is(err, strconv.ErrRange) {
				// Overflow: sqlite3_value_int64 saturates via the double
				// path for huge values.
				f, ferr := strconv.ParseFloat(p, 64)
				if ferr == nil {
					return floatToInt64(f)
				}
			}
			return 0
		}
		if neg {
			n = -n
		}
		// Fractional or exponent part: truncate toward zero.
		if strings.ContainsAny(body, ".eE") {
			f, ferr := strconv.ParseFloat(p, 64)
			if ferr == nil {
				return int64(f)
			}
		}
		return n
	}
	return 0
}

// printfInfo describes one conversion character, mirroring SQLite's
// fmtinfo[] table (type, base, flags, charset, prefix).
type printfInfo struct {
	typ     int
	base    int
	flags   int
	charset int
	prefix  int
}

const (
	etRADIX     = 0
	etFLOAT     = 1
	etEXP       = 2
	etGENERIC   = 3
	etSIZE      = 4
	etSTRING    = 5
	etDYNSTRING = 6
	etPERCENT   = 7
	etCHARX     = 8
	etESCAPE_q  = 9
	etESCAPE_Q  = 10
	etTOKEN     = 11
	etSRCITEM   = 12
	etPOINTER   = 13
	etESCAPE_w  = 14
	etORDINAL   = 15
	etDECIMAL   = 16
	etESCAPE_j  = 17
	etESCAPE_J  = 18

	flagSigned = 1
	flagString = 4
)

func printfInfoOf(c byte) *printfInfo {
	switch c {
	case 's':
		return &printfInfo{typ: etSTRING, flags: flagString}
	case 'z':
		return &printfInfo{typ: etDYNSTRING, flags: flagString}
	case 'd', 'i':
		return &printfInfo{typ: etDECIMAL, base: 10, flags: flagSigned}
	case 'u':
		return &printfInfo{typ: etDECIMAL, base: 10}
	case 'x':
		return &printfInfo{typ: etRADIX, base: 16, prefix: 1}
	case 'X':
		return &printfInfo{typ: etRADIX, base: 16, charset: 1, prefix: 4}
	case 'o':
		return &printfInfo{typ: etRADIX, base: 8, prefix: 2}
	case 'c':
		return &printfInfo{typ: etCHARX}
	case 'e':
		return &printfInfo{typ: etEXP}
	case 'E':
		return &printfInfo{typ: etEXP, charset: 1}
	case 'f':
		return &printfInfo{typ: etFLOAT}
	case 'g':
		return &printfInfo{typ: etGENERIC}
	case 'G':
		return &printfInfo{typ: etGENERIC, charset: 1}
	case 'q':
		return &printfInfo{typ: etESCAPE_q, flags: flagString}
	case 'Q':
		return &printfInfo{typ: etESCAPE_Q, flags: flagString}
	case 'w':
		return &printfInfo{typ: etESCAPE_w, flags: flagString}
	case 'j':
		return &printfInfo{typ: etESCAPE_j, flags: flagString}
	case 'J':
		return &printfInfo{typ: etESCAPE_J, flags: flagString}
	case 'p':
		return &printfInfo{typ: etPOINTER, base: 16, prefix: 1}
	case 'r':
		return &printfInfo{typ: etORDINAL, base: 10, flags: flagSigned}
	case 'n':
		return &printfInfo{typ: etSIZE}
	case '%':
		return &printfInfo{typ: etPERCENT}
	}
	return nil
}

// fpDecoded is the FpDecode result: s.z holds n significant digits with
// the decimal point after iDP digits; sign is '+' or '-'; isSpecial is 0
// for normal, 1 for Infinity, 2 for NaN.
type fpDecoded struct {
	sign      byte
	z         string
	n         int
	iDP       int
	isSpecial int
}

// fpDecode ports sqlite3FpDecode: exact decimal digits of r, rounded to
// iRound significant digits (iRound <= 0 means round to -iRound decimal
// places; mxRound caps the digit count).
func fpDecode(r float64, iRound, mxRound int) fpDecoded {
	var d fpDecoded
	if r < 0 {
		d.sign = '-'
		r = -r
	} else if r == 0 {
		d.sign = '+'
		d.n = 1
		d.iDP = 1
		d.z = "0"
		return d
	} else {
		d.sign = '+'
	}
	if math.IsInf(r, 0) {
		d.isSpecial = 1
		return d
	}
	if math.IsNaN(r) {
		d.isSpecial = 2
		return d
	}
	// Extract mantissa and exponent.
	bits := math.Float64bits(r)
	e := int((bits >> 52) & 0x7ff)
	v := bits & 0x000fffffffffffff
	if e == 0 {
		// subnormal
		nn := leadingZeros64(v)
		v <<= uint(nn)
		e = -1074 - nn
	} else {
		v = (v << 11) | (1 << 63)
		e -= 1086
	}
	// Exact decimal digits of v × 2^e.
	digits, iDP := exactDecimal(v, e)
	n := len(digits)

	// Fp2Convert10 caps the digit count: iRound+1 when 0 < iRound < 18,
	// else 18 (round-half-even at 18).
	if iRound > 0 && iRound < 18 {
		if n > iRound+1 {
			digits = digits[:iRound+1]
			n = iRound + 1
		}
	} else if n > 18 {
		digits, iDP = roundHalfEven18(digits, iDP)
		n = len(digits)
	}

	if iRound <= 0 {
		iRound = iDP - iRound
		if iRound == 0 && digits[0] >= '5' {
			iRound = 1
			digits = "0" + digits
			n++
			iDP++
		}
	}
	if iRound > 0 && (iRound < n || n > mxRound) {
		if iRound > mxRound {
			iRound = mxRound
		}
		if iRound == 17 && len(digits) >= 18 {
			// The precision-17 round-trip optimization: try to reduce the
			// precision if the shorter rendering round-trips to the same
			// double (SQLite renders 49.47 rather than 49.469999999999999).
			exp := iDP - n
			if digits[15] == '9' && digits[14] == '9' {
				jj := 14
				for jj > 0 && digits[jj-1] == '9' {
					jj--
				}
				v2 := uint64(1)
				if jj != 0 {
					v2 = 0
					for kk := 0; kk < jj; kk++ {
						v2 = v2*10 + uint64(digits[kk]-'0')
					}
					v2++
				}
				if roundTrips(v2, exp+n-jj, r) {
					iRound = jj + 1
				}
			} else if iDP >= n || (digits[15] == '0' && digits[14] == '0' && digits[13] == '0') {
				jj := 13
				for jj > 0 && digits[jj-1] == '0' {
					jj--
				}
				v2 := uint64(0)
				for kk := 0; kk < jj; kk++ {
					v2 = v2*10 + uint64(digits[kk]-'0')
				}
				if roundTrips(v2, exp+n-jj, r) {
					iRound = jj + 1
				}
			}
		}
		if len(digits) > iRound && digits[iRound] >= '5' {
			rounded := roundUpDigits(digits[:iRound], iRound-1)
			if len(rounded) > iRound {
				digits = rounded
				n = len(rounded)
				iDP++
			} else {
				digits = rounded
				n = iRound
			}
		} else {
			digits = digits[:iRound]
			n = iRound
		}
	}
	// Trim trailing zeros.
	for n > 1 && digits[n-1] == '0' {
		n--
	}
	d.z = digits[:n]
	d.n = n
	d.iDP = iDP
	return d
}

// roundHalfEven18 rounds the exact decimal digits to 18 significant
// digits with round-half-to-even, returning the new digits and iDP.
func roundHalfEven18(digits string, iDP int) (string, int) {
	if len(digits) <= 18 {
		return digits, iDP
	}
	keep := digits[:18]
	rest := digits[18:]
	roundUp := false
	switch {
	case rest[0] > '5':
		roundUp = true
	case rest[0] == '5':
		for _, c := range rest[1:] {
			if c != '0' {
				roundUp = true
				break
			}
		}
		if !roundUp && keep[17]%2 == 1 { // tie → round to even
			roundUp = true
		}
	}
	if roundUp {
		keep = roundUpDigits(keep, 17)
		if len(keep) > 18 {
			iDP++
		}
	}
	return keep, iDP
}

// roundUpDigits increments digits[0:j+1] as a decimal number, carrying to
// the left; the result may gain one leading digit.
func roundUpDigits(digits string, j int) string {
	b := []byte(digits)
	for {
		b[j]++
		if b[j] <= '9' {
			break
		}
		b[j] = '0'
		if j == 0 {
			return "1" + string(b)
		}
		j--
	}
	return string(b)
}

// exactDecimal computes the exact decimal digits of v × 2^e as
// (digits, iDP) where the value equals 0.digits × 10^iDP.
func exactDecimal(v uint64, e int) (string, int) {
	// value = v × 2^e
	// For e >= 0: integer = v << e.
	// For e < 0: integer = v × 5^(-e), scale = 10^(-e): the decimal point
	// sits k positions from the right, k = -e.
	if e >= 0 {
		digits := u64ShiftDecimal(v, uint(e))
		return digits, len(digits)
	}
	k := -e
	m := u64MulPow5(v, uint(k))
	iDP := len(m) - k
	return m, iDP
}

// u64ShiftDecimal returns the decimal digits of v << s.
func u64ShiftDecimal(v uint64, s uint) string {
	digits := []byte(strconv.FormatUint(v, 10))
	for i := uint(0); i < s; i++ {
		carry := 0
		for j := len(digits) - 1; j >= 0; j-- {
			x := int(digits[j]-'0')*2 + carry
			digits[j] = byte(x%10 + '0')
			carry = x / 10
		}
		if carry > 0 {
			digits = append([]byte{byte(carry + '0')}, digits...)
		}
	}
	return string(digits)
}

// u64MulPow5 returns the decimal digits of v × 5^k.
func u64MulPow5(v uint64, k uint) string {
	digits := []byte(strconv.FormatUint(v, 10))
	for i := uint(0); i < k; i++ {
		carry := 0
		for j := len(digits) - 1; j >= 0; j-- {
			x := int(digits[j]-'0')*5 + carry
			digits[j] = byte(x%10 + '0')
			carry = x / 10
		}
		for carry > 0 {
			digits = append([]byte{byte(carry%10 + '0')}, digits...)
			carry /= 10
		}
	}
	return string(digits)
}

func leadingZeros64(v uint64) int {
	n := 0
	for v != 0 && v&(1<<63) == 0 {
		v <<= 1
		n++
	}
	return n
}

// roundTrips reports whether v×10^p parses back to r (SQLite's
// sqlite3Fp10Convert2 equality test in the %!.17g optimization).
func roundTrips(v uint64, p int, r float64) bool {
	f, err := strconv.ParseFloat(strconv.FormatUint(v, 10)+"e"+strconv.Itoa(p), 64)
	if err != nil {
		return false
	}
	return f == r
}
