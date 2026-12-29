package exec

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/eslizn/cbs/engine/format"
)

// parseIntPrefix parses the longest prefix of s that looks like an integer.
// Implements SQLite's CAST(text AS INTEGER) semantics: skips leading
// whitespace, handles optional sign, then greedily consumes digits.
// Returns 0 if no digits are found after an optional sign, saturating to
// math.MaxInt64 / math.MinInt64 on overflow.
func parseIntPrefix(s string) int64 {
	// Skip leading whitespace.
	s = strings.TrimLeft(s, " \t\r\n")
	if s == "" {
		return 0
	}
	neg := false
	if s[0] == '-' {
		neg = true
		s = s[1:]
	} else if s[0] == '+' {
		s = s[1:]
	}
	const maxPos = uint64(math.MaxInt64)
	const maxNeg = uint64(math.MaxInt64) + 1
	limit := maxPos
	if neg {
		limit = maxNeg
	}
	// Consume decimal digits.
	var n uint64
	overflow := false
	any := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			break
		}
		any = true
		if overflow {
			continue
		}
		d := uint64(c - '0')
		if n > (limit-d)/10 {
			overflow = true
			continue
		}
		n = n*10 + d
	}
	if !any {
		return 0
	}
	if overflow {
		if neg {
			return math.MinInt64
		}
		return math.MaxInt64
	}
	if neg {
		if n == maxNeg {
			return math.MinInt64
		}
		return -int64(n)
	}
	return int64(n)
}

func floatToInt64(f float64) int64 {
	if math.IsNaN(f) {
		return 0
	}
	if f >= 9223372036854775808.0 {
		return math.MaxInt64
	}
	if f <= -9223372036854775808.0 {
		return math.MinInt64
	}
	return int64(f)
}

func castAffinity(targetType string) string {
	upper := strings.ToUpper(targetType)
	switch {
	case strings.Contains(upper, "INT"):
		return "INTEGER"
	case strings.Contains(upper, "CHAR"), strings.Contains(upper, "CLOB"), strings.Contains(upper, "TEXT"):
		return "TEXT"
	case upper == "" || strings.Contains(upper, "BLOB"):
		return "BLOB"
	case strings.Contains(upper, "REAL"), strings.Contains(upper, "FLOA"), strings.Contains(upper, "DOUB"):
		return "REAL"
	default:
		return "NUMERIC"
	}
}

func init() {
	registerScalar(&ScalarSpec{
		Name: "CAST", MinArgs: 2, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			targetType := ""
			if args[1].Kind == format.ValueText {
				targetType = string(args[1].Bytes)
			}
			v := args[0]
			if v.Kind == format.ValueNull {
				return v, nil
			}
			switch castAffinity(targetType) {
			case "INTEGER":
				switch v.Kind {
				case format.ValueInt:
					return v, nil
				case format.ValueFloat:
					return format.Value{Kind: format.ValueInt, Int: floatToInt64(v.Float)}, nil
				case format.ValueText, format.ValueBlob:
					// SQLite parses the leading numeric prefix (blobs count as text).
					n := parseIntPrefix(string(v.Bytes))
					return format.Value{Kind: format.ValueInt, Int: n}, nil
				}
				return format.Value{Kind: format.ValueInt, Int: 0}, nil
			case "REAL":
				switch v.Kind {
				case format.ValueInt:
					return format.Value{Kind: format.ValueFloat, Float: float64(v.Int)}, nil
				case format.ValueFloat:
					return v, nil
				case format.ValueText, format.ValueBlob:
					// SQLite's sqlite3AtoF parses the leading numeric
					// prefix; unparseable text/blob becomes 0.0.
					return format.Value{Kind: format.ValueFloat, Float: parseRealPrefix(string(v.Bytes))}, nil
				}
				return format.Value{Kind: format.ValueFloat, Float: 0}, nil
			case "NUMERIC":
				switch v.Kind {
				case format.ValueInt:
					return v, nil
				case format.ValueFloat:
					return v, nil
				case format.ValueText, format.ValueBlob:
					s := string(v.Bytes)
					if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
						return format.Value{Kind: format.ValueInt, Int: n}, nil
					}
					// SQLite's applyNumericAffinity: a real parse that
					// lands on an integral in-int64 value is stored as an
					// integer (MEM_IntReal), so unparseable text becomes
					// INTEGER 0 rather than real 0.0.
					f := parseRealPrefix(s)
					if !math.IsNaN(f) && f >= -9223372036854775808.0 && f < 9223372036854775808.0 && f == float64(int64(f)) {
						return format.Value{Kind: format.ValueInt, Int: int64(f)}, nil
					}
					return format.Value{Kind: format.ValueFloat, Float: f}, nil
				}
				return format.Value{Kind: format.ValueInt, Int: 0}, nil
			case "BLOB":
				switch v.Kind {
				case format.ValueText:
					return format.Value{Kind: format.ValueBlob, Bytes: v.Bytes}, nil
				case format.ValueBlob:
					return v, nil
				case format.ValueInt:
					return format.Value{Kind: format.ValueBlob, Bytes: []byte(strconv.FormatInt(v.Int, 10))}, nil
				case format.ValueFloat:
					return format.Value{Kind: format.ValueBlob, Bytes: []byte(valueToText(v))}, nil
				}
				return v, nil
			case "TEXT":
				return format.Value{Kind: format.ValueText, Bytes: []byte(valueToText(v))}, nil
			default:
				return v, nil
			}
		},
	})
	registerScalar(&ScalarSpec{
		Name: "UNICODE", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			a := args[0]
			if a.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			s := valueToText(a)
			if len(s) == 0 {
				return format.Value{Kind: format.ValueNull}, nil
			}
			r, _ := utf8.DecodeRuneInString(s)
			return format.Value{Kind: format.ValueInt, Int: int64(r)}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "CHAR", MinArgs: 0, MaxArgs: -1,
		Fn: func(args []format.Value) (format.Value, error) {
			var sb strings.Builder
			for _, a := range args {
				var codePoint int64
				switch a.Kind {
				case format.ValueNull:
					// sqlite3_value_int64(NULL) is zero in the core char() path.
				case format.ValueInt:
					codePoint = a.Int
				case format.ValueFloat:
					codePoint = int64(a.Float)
				case format.ValueText, format.ValueBlob:
					codePoint = parseIntPrefix(string(a.Bytes))
				}
				sb.WriteRune(rune(codePoint))
			}
			return format.Value{Kind: format.ValueText, Bytes: []byte(sb.String())}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "UNISTR", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			if args[0].Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return unistr(valueToText(args[0]))
		},
	})
	registerScalar(&ScalarSpec{
		Name: "UNISTR_QUOTE", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			return unistrQuote(args[0]), nil
		},
	})
}

// unistr decodes the escape forms accepted by SQLite's unistr(X): \\XXXX,
// \\uXXXX, \\UXXXXXXXX, \\+XXXXXX and \\\\. All numeric forms are Unicode
// code points written in hexadecimal.
func unistr(input string) (format.Value, error) {
	var output strings.Builder
	for i := 0; i < len(input); {
		if input[i] != '\\' {
			r, size := utf8.DecodeRuneInString(input[i:])
			output.WriteRune(r)
			i += size
			continue
		}
		if i+1 >= len(input) {
			return format.Value{}, fmt.Errorf("invalid unistr escape")
		}
		start, digits := i+1, 4
		switch input[start] {
		case '\\':
			output.WriteByte('\\')
			i += 2
			continue
		case 'u':
			start++
		case 'U':
			start++
			digits = 8
		case '+':
			start++
			digits = 6
		}
		if start+digits > len(input) {
			return format.Value{}, fmt.Errorf("invalid unistr escape")
		}
		codePoint, err := strconv.ParseUint(input[start:start+digits], 16, 32)
		if err != nil || codePoint > utf8.MaxRune || (codePoint >= 0xD800 && codePoint <= 0xDFFF) {
			return format.Value{}, fmt.Errorf("invalid unistr escape")
		}
		output.WriteRune(rune(codePoint))
		i = start + digits
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(output.String())}, nil
}

// unistrQuote emits a SQL literal that can be pasted back into SQLite without
// embedding control bytes. Plain values retain quote(X)'s compact form.
func unistrQuote(value format.Value) format.Value {
	if value.Kind != format.ValueText {
		if value.Kind == format.ValueNull {
			return format.Value{Kind: format.ValueText, Bytes: []byte("NULL")}
		}
		if value.Kind == format.ValueBlob {
			return format.Value{Kind: format.ValueText, Bytes: []byte(fmt.Sprintf("X'%X'", value.Bytes))}
		}
		if value.Kind == format.ValueFloat {
			return format.Value{Kind: format.ValueText, Bytes: []byte(formatFloatShort(value.Float))}
		}
		return format.Value{Kind: format.ValueText, Bytes: []byte(valueToText(value))}
	}
	text := string(value.Bytes)
	needsUnistr := false
	for _, r := range text {
		if r >= 0x01 && r <= 0x1f {
			needsUnistr = true
			break
		}
	}
	var escaped strings.Builder
	for _, r := range text {
		switch {
		case r >= 0x01 && r <= 0x1f:
			escaped.WriteString(fmt.Sprintf("\\u%04x", r))
		case r == '\\' && needsUnistr:
			escaped.WriteString("\\\\")
		case r == '\'':
			escaped.WriteString("''")
		default:
			escaped.WriteRune(r)
		}
	}
	quoted := "'" + escaped.String() + "'"
	if needsUnistr {
		quoted = "unistr(" + quoted + ")"
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(quoted)}
}

// parseRealPrefix parses the longest prefix of s that looks like a real
// number (SQLite's sqlite3AtoF for CAST(... AS REAL)): optional sign,
// digits, optional fraction, optional exponent. Returns 0.0 when no
// number is present.
func parseRealPrefix(s string) float64 {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	start := i
	if i < len(s) && (s[i] == '-' || s[i] == '+') {
		i++
	}
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
		digits++
	}
	frac := false
	if i < len(s) && s[i] == '.' {
		frac = true
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return 0
	}
	_ = frac
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < len(s) && (s[j] == '-' || s[j] == '+') {
			j++
		}
		if j < len(s) && s[j] >= '0' && s[j] <= '9' {
			i = j
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
	}
	f, err := strconv.ParseFloat(s[start:i], 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return f
		}
		return 0
	}
	return f
}
