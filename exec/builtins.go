// Package exec — scalar built-in functions.
//
// Scalar functions are looked up by upper-cased name via LookupScalar.
// Each spec declares a min/max arg count and an evaluation function that
// receives already-evaluated argument Values and returns a Value.
//
// SQLite's core scalar functions we implement:
//
//	length(x)        -- byte length of TEXT/BLOB, digit count for numeric
//	upper(x)         -- ASCII uppercase (SQLite's default; ICU is opt-in)
//	lower(x)         -- ASCII lowercase
//	abs(x)           -- absolute value
//	trim(x [, chars])
//	ltrim(x [, chars])
//	rtrim(x [, chars])
//	substr(x, start [, len]) — 1-based, negative indexes count from the end
//	coalesce(a, b, ...)     -- first non-NULL argument (min 2 args)
//	ifnull(a, b)     -- alias for coalesce with exactly 2 args
//
// SQLite semantics: any NULL argument that participates in the arithmetic
// / string form propagates NULL, EXCEPT for coalesce/ifnull which are the
// whole point of null-handling. abs(NULL) = NULL etc.
package exec

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/eslizn/cbs/engine/format"
)

// ScalarSpec describes one scalar built-in function's signature and eval.
type ScalarSpec struct {
	Name    string
	MinArgs int
	MaxArgs int // -1 means unbounded
	// Fn evaluates the function on already-evaluated arguments.
	Fn func(args []format.Value) (format.Value, error)
	// ContextFn is used for connection-local or statement-stable functions.
	ContextFn func(eval *EvalContext, args []format.Value) (format.Value, error)
}

func (s *ScalarSpec) Call(eval *EvalContext, args []format.Value) (format.Value, error) {
	if s.ContextFn != nil {
		return s.ContextFn(eval, args)
	}
	return s.Fn(args)
}

var scalarRegistry = map[string]*ScalarSpec{}

// BuiltinScalars returns a stable snapshot of the scalar functions compiled
// into CBS. Callers receive copies so connection code cannot mutate the
// executor's registry.
func BuiltinScalars() []ScalarSpec {
	result := make([]ScalarSpec, 0, len(scalarRegistry))
	for _, spec := range scalarRegistry {
		result = append(result, *spec)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func registerScalar(s *ScalarSpec) {
	scalarRegistry[strings.ToUpper(s.Name)] = s
}

// LookupScalar returns the spec for name (case-insensitive), or nil.
func LookupScalar(name string) *ScalarSpec {
	return scalarRegistry[strings.ToUpper(name)]
}

// IsScalarFunc reports whether name is a registered scalar built-in.
func IsScalarFunc(name string) bool { return LookupScalar(name) != nil }

// IsDeterministicScalar reports whether a scalar is safe to persist in schema
// expressions such as generated columns and partial-index predicates.
func IsDeterministicScalar(name string) bool {
	spec := LookupScalar(name)
	if spec == nil || spec.ContextFn != nil {
		return false
	}
	switch strings.ToUpper(name) {
	case "RANDOM", "RANDOMBLOB":
		return false
	}
	return true
}

var errScalarBadArgs = errors.New("exec: scalar function argument count out of range")

// ValidateScalarCall checks that argCount is within [MinArgs, MaxArgs] for
// the named function. Returns an error suitable for the analyzer to surface
// at plan time.
func ValidateScalarCall(name string, argCount int) error {
	s := LookupScalar(name)
	if s == nil {
		return errors.New("exec: unknown scalar function: " + name)
	}
	if argCount < s.MinArgs || (s.MaxArgs != -1 && argCount > s.MaxArgs) {
		return errScalarBadArgs
	}
	return nil
}

func init() {
	// FTS5 auxiliary functions. The executor intercepts these calls at
	// compile time (compileFTSAux) to resolve the MATCH state; the
	// registry entries make the names visible to IsScalarFunc and
	// ValidateScalarCall. offsets() is not implemented by FTS5: every
	// call fails with the reference "unable to use function" error.
	registerScalar(&ScalarSpec{Name: "BM25", MinArgs: 1, MaxArgs: -1})
	registerScalar(&ScalarSpec{Name: "HIGHLIGHT", MinArgs: 4, MaxArgs: 4})
	registerScalar(&ScalarSpec{Name: "SNIPPET", MinArgs: 6, MaxArgs: 6})
	registerScalar(&ScalarSpec{Name: "OFFSETS", MinArgs: 1, MaxArgs: 1})
	registerScalar(&ScalarSpec{
		Name: "LENGTH", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			a := args[0]
			if a.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			var n int
			switch a.Kind {
			case format.ValueText:
				// SQLite length() returns character count for TEXT (UTF-8).
				n = len([]rune(string(a.Bytes)))
			case format.ValueBlob:
				n = len(a.Bytes)
			default:
				n = len(valueToText(a))
			}
			return format.Value{Kind: format.ValueInt, Int: int64(n)}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "OCTET_LENGTH", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			if args[0].Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return format.Value{Kind: format.ValueInt, Int: int64(len(valueToBytes(args[0])))}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "UPPER", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			a := args[0]
			if a.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return format.Value{Kind: format.ValueText, Bytes: []byte(asciiUpper(valueToText(a)))}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "LOWER", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			a := args[0]
			if a.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return format.Value{Kind: format.ValueText, Bytes: []byte(asciiLower(valueToText(a)))}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "ABS", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			a := args[0]
			switch a.Kind {
			case format.ValueNull:
				return format.Value{Kind: format.ValueNull}, nil
			case format.ValueInt:
				n := a.Int
				if n == math.MinInt64 {
					return format.Value{}, errors.New("integer overflow")
				}
				if n < 0 {
					n = -n
				}
				return format.Value{Kind: format.ValueInt, Int: n}, nil
			case format.ValueFloat:
				// SQLite 3.54.0+: absFunc uses signbit(rVal), so abs(-0.0) → +0.0.
				return format.Value{Kind: format.ValueFloat, Float: math.Abs(a.Float)}, nil
			}
			// TEXT/BLOB: coerce to double per SQLite; if unparseable → 0.0.
			r, err := strconv.ParseFloat(strings.TrimSpace(valueToText(a)), 64)
			if err != nil || math.IsNaN(r) || math.IsInf(r, 0) {
				r = 0
			}
			return format.Value{Kind: format.ValueFloat, Float: math.Abs(r)}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "TRIM", MinArgs: 1, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			return trimHelper(args, true, true)
		},
	})
	registerScalar(&ScalarSpec{
		Name: "LTRIM", MinArgs: 1, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			return trimHelper(args, true, false)
		},
	})
	registerScalar(&ScalarSpec{
		Name: "RTRIM", MinArgs: 1, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			return trimHelper(args, false, true)
		},
	})
	registerScalar(&ScalarSpec{
		Name: "SUBSTR", MinArgs: 2, MaxArgs: 3,
		Fn: func(args []format.Value) (format.Value, error) {
			return substrHelper(args)
		},
	})
	// SUBSTRING is an alias for SUBSTR (SQLite recognises both).
	registerScalar(&ScalarSpec{
		Name: "SUBSTRING", MinArgs: 2, MaxArgs: 3,
		Fn: func(args []format.Value) (format.Value, error) {
			return substrHelper(args)
		},
	})
	registerScalar(&ScalarSpec{
		Name: "COALESCE", MinArgs: 2, MaxArgs: -1,
		Fn: func(args []format.Value) (format.Value, error) {
			for _, a := range args {
				if a.Kind != format.ValueNull {
					return a, nil
				}
			}
			return format.Value{Kind: format.ValueNull}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "IFNULL", MinArgs: 2, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			if args[0].Kind != format.ValueNull {
				return args[0], nil
			}
			return args[1], nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "REPLACE", MinArgs: 3, MaxArgs: 3,
		Fn: func(args []format.Value) (format.Value, error) {
			if args[0].Kind == format.ValueNull || args[1].Kind == format.ValueNull || args[2].Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			if args[0].Kind == format.ValueBlob && args[1].Kind == format.ValueBlob && args[2].Kind == format.ValueBlob {
				if len(args[1].Bytes) == 0 {
					return args[0], nil
				}
				return format.Value{Kind: format.ValueBlob, Bytes: bytes.ReplaceAll(args[0].Bytes, args[1].Bytes, args[2].Bytes)}, nil
			}
			from := valueToText(args[1])
			if from == "" {
				if args[0].Kind == format.ValueBlob {
					return format.Value{Kind: format.ValueText, Bytes: append([]byte(nil), args[0].Bytes...)}, nil
				}
				return args[0], nil
			}
			s := valueToText(args[0])
			to := valueToText(args[2])
			return format.Value{Kind: format.ValueText, Bytes: []byte(strings.ReplaceAll(s, from, to))}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "CONCAT", MinArgs: 1, MaxArgs: -1,
		Fn: func(args []format.Value) (format.Value, error) {
			var out strings.Builder
			for _, arg := range args {
				if arg.Kind != format.ValueNull {
					out.WriteString(valueToText(arg))
				}
			}
			return format.Value{Kind: format.ValueText, Bytes: []byte(out.String())}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "CONCAT_WS", MinArgs: 2, MaxArgs: -1,
		Fn: func(args []format.Value) (format.Value, error) {
			if args[0].Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			separator := valueToText(args[0])
			parts := make([]string, 0, len(args)-1)
			for _, arg := range args[1:] {
				if arg.Kind != format.ValueNull {
					parts = append(parts, valueToText(arg))
				}
			}
			return format.Value{Kind: format.ValueText, Bytes: []byte(strings.Join(parts, separator))}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "ROUND", MinArgs: 1, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			return roundHelper(args)
		},
	})
	registerScalar(&ScalarSpec{
		Name: "PI", MinArgs: 0, MaxArgs: 0,
		Fn: func(args []format.Value) (format.Value, error) {
			return format.Value{Kind: format.ValueFloat, Float: math.Pi}, nil
		},
	})
	// ceilingFunc semantics: INTEGER input is echoed back as an INTEGER,
	// FLOAT input is transformed and returned as a FLOAT.
	rounding := func(fn func(float64) float64) func([]format.Value) (format.Value, error) {
		return func(args []format.Value) (format.Value, error) {
			switch args[0].Kind {
			case format.ValueNull:
				return format.Value{Kind: format.ValueNull}, nil
			case format.ValueInt:
				return args[0], nil
			case format.ValueFloat:
				return format.Value{Kind: format.ValueFloat, Float: fn(args[0].Float)}, nil
			}
			value, ok := scalarFloat(args[0])
			if !ok {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return format.Value{Kind: format.ValueFloat, Float: fn(value)}, nil
		}
	}
	registerScalar(&ScalarSpec{Name: "CEIL", MinArgs: 1, MaxArgs: 1, Fn: rounding(math.Ceil)})
	registerScalar(&ScalarSpec{Name: "CEILING", MinArgs: 1, MaxArgs: 1, Fn: rounding(math.Ceil)})
	registerScalar(&ScalarSpec{
		Name: "FLOOR", MinArgs: 1, MaxArgs: 1,
		Fn: rounding(math.Floor),
	})
	mathUnary := func(fn func(float64) float64, domain func(float64) bool) func([]format.Value) (format.Value, error) {
		return func(args []format.Value) (format.Value, error) {
			if args[0].Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			value, ok := scalarFloat(args[0])
			if !ok || (domain != nil && !domain(value)) {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return format.Value{Kind: format.ValueFloat, Float: fn(value)}, nil
		}
	}
	nonNegative := func(value float64) bool { return value >= 0 }
	positive := func(value float64) bool { return value > 0 }
	registerScalar(&ScalarSpec{Name: "SQRT", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Sqrt, nonNegative)})
	registerScalar(&ScalarSpec{Name: "EXP", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Exp, nil)})
	registerScalar(&ScalarSpec{Name: "LN", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Log, positive)})
	registerScalar(&ScalarSpec{Name: "LOG10", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Log10, positive)})
	registerScalar(&ScalarSpec{Name: "LOG2", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Log2, positive)})
	registerScalar(&ScalarSpec{
		Name: "LOG", MinArgs: 1, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			if args[0].Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			if len(args) == 1 {
				value, ok := scalarFloat(args[0])
				if !ok || value <= 0 {
					return format.Value{Kind: format.ValueNull}, nil
				}
				return format.Value{Kind: format.ValueFloat, Float: math.Log10(value)}, nil
			}
			base, baseOK := scalarFloat(args[0])
			value, valueOK := scalarFloat(args[1])
			if args[1].Kind == format.ValueNull || !baseOK || !valueOK || base <= 0 || base == 1 || value <= 0 {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return format.Value{Kind: format.ValueFloat, Float: math.Log(value) / math.Log(base)}, nil
		},
	})
	pow := func(args []format.Value) (format.Value, error) {
		left, leftOK := scalarFloat(args[0])
		right, rightOK := scalarFloat(args[1])
		if args[0].Kind == format.ValueNull || args[1].Kind == format.ValueNull || !leftOK || !rightOK {
			return format.Value{Kind: format.ValueNull}, nil
		}
		value := math.Pow(left, right)
		if math.IsNaN(value) {
			return format.Value{Kind: format.ValueNull}, nil
		}
		return format.Value{Kind: format.ValueFloat, Float: value}, nil
	}
	registerScalar(&ScalarSpec{Name: "POW", MinArgs: 2, MaxArgs: 2, Fn: pow})
	registerScalar(&ScalarSpec{Name: "POWER", MinArgs: 2, MaxArgs: 2, Fn: pow})
	registerScalar(&ScalarSpec{Name: "RADIANS", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(func(value float64) float64 { return value * math.Pi / 180 }, nil)})
	registerScalar(&ScalarSpec{Name: "DEGREES", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(func(value float64) float64 { return value * 180 / math.Pi }, nil)})
	registerScalar(&ScalarSpec{Name: "SIN", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Sin, nil)})
	registerScalar(&ScalarSpec{Name: "COS", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Cos, nil)})
	registerScalar(&ScalarSpec{Name: "TAN", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Tan, nil)})
	registerScalar(&ScalarSpec{Name: "SINH", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Sinh, nil)})
	registerScalar(&ScalarSpec{Name: "COSH", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Cosh, nil)})
	registerScalar(&ScalarSpec{Name: "TANH", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Tanh, nil)})
	registerScalar(&ScalarSpec{Name: "ASINH", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Asinh, nil)})
	registerScalar(&ScalarSpec{Name: "ACOSH", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Acosh, func(value float64) bool { return value >= 1 })})
	registerScalar(&ScalarSpec{Name: "ATANH", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Atanh, func(value float64) bool { return value > -1 && value < 1 })})
	registerScalar(&ScalarSpec{Name: "ASIN", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Asin, func(value float64) bool { return value >= -1 && value <= 1 })})
	registerScalar(&ScalarSpec{Name: "ACOS", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Acos, func(value float64) bool { return value >= -1 && value <= 1 })})
	registerScalar(&ScalarSpec{Name: "ATAN", MinArgs: 1, MaxArgs: 1, Fn: mathUnary(math.Atan, nil)})
	registerScalar(&ScalarSpec{
		Name: "ATAN2", MinArgs: 2, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			y, yOK := scalarFloat(args[0])
			x, xOK := scalarFloat(args[1])
			if args[0].Kind == format.ValueNull || args[1].Kind == format.ValueNull || !yOK || !xOK {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return format.Value{Kind: format.ValueFloat, Float: math.Atan2(y, x)}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "MOD", MinArgs: 2, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			left, leftOK := scalarFloat(args[0])
			right, rightOK := scalarFloat(args[1])
			if args[0].Kind == format.ValueNull || args[1].Kind == format.ValueNull || !leftOK || !rightOK || right == 0 {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return format.Value{Kind: format.ValueFloat, Float: math.Mod(left, right)}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "TRUNC", MinArgs: 1, MaxArgs: 1,
		Fn: rounding(math.Trunc),
	})
	registerScalar(&ScalarSpec{
		Name: "TYPEOF", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			var s string
			switch args[0].Kind {
			case format.ValueNull:
				s = "null"
			case format.ValueInt:
				s = "integer"
			case format.ValueFloat:
				s = "real"
			case format.ValueText:
				s = "text"
			case format.ValueBlob:
				s = "blob"
			}
			return format.Value{Kind: format.ValueText, Bytes: []byte(s)}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "INSTR", MinArgs: 2, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			if args[0].Kind == format.ValueNull || args[1].Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			if args[0].Kind == format.ValueBlob && args[1].Kind == format.ValueBlob {
				idx := bytes.Index(args[0].Bytes, args[1].Bytes)
				if idx < 0 {
					return format.Value{Kind: format.ValueInt, Int: 0}, nil
				}
				return format.Value{Kind: format.ValueInt, Int: int64(idx + 1)}, nil
			}
			s := valueToText(args[0])
			sub := valueToText(args[1])
			idx := strings.Index(s, sub)
			if idx < 0 {
				return format.Value{Kind: format.ValueInt, Int: 0}, nil
			}
			return format.Value{Kind: format.ValueInt, Int: int64(utf8.RuneCountInString(s[:idx]) + 1)}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "PRINTF", MinArgs: 0, MaxArgs: -1,
		Fn: func(args []format.Value) (format.Value, error) {
			return printfHelper(args)
		},
	})
	registerScalar(&ScalarSpec{
		Name: "FORMAT", MinArgs: 0, MaxArgs: -1,
		Fn: func(args []format.Value) (format.Value, error) {
			return printfHelper(args)
		},
	})
	registerScalar(&ScalarSpec{
		Name: "HEX", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			// SQLite's hex(NULL) is an empty string: sqlite3_value_blob
			// of NULL yields a zero-length blob.
			return format.Value{Kind: format.ValueText, Bytes: []byte(fmt.Sprintf("%X", valueToBytes(args[0])))}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "UNHEX", MinArgs: 1, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			if args[0].Kind == format.ValueNull || (len(args) == 2 && args[1].Kind == format.ValueNull) {
				return format.Value{Kind: format.ValueNull}, nil
			}
			ignored := ""
			if len(args) == 2 {
				ignored = valueToText(args[1])
			}
			var digits strings.Builder
			for _, r := range valueToText(args[0]) {
				if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
					digits.WriteRune(r)
					continue
				}
				if strings.ContainsRune(ignored, r) {
					continue
				}
				return format.Value{Kind: format.ValueNull}, nil
			}
			if digits.Len()%2 != 0 {
				return format.Value{Kind: format.ValueNull}, nil
			}
			decoded := make([]byte, digits.Len()/2)
			for i := range decoded {
				byteValue, err := strconv.ParseUint(digits.String()[2*i:2*i+2], 16, 8)
				if err != nil {
					return format.Value{Kind: format.ValueNull}, nil
				}
				decoded[i] = byte(byteValue)
			}
			return format.Value{Kind: format.ValueBlob, Bytes: decoded}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "QUOTE", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			a := args[0]
			switch a.Kind {
			case format.ValueNull:
				return format.Value{Kind: format.ValueText, Bytes: []byte("NULL")}, nil
			case format.ValueInt:
				return format.Value{Kind: format.ValueText, Bytes: []byte(strconv.FormatInt(a.Int, 10))}, nil
			case format.ValueFloat:
				// SQLite renders floats with "%!0.17g" (17 digits with
				// round-trip reduction and forced decimal point).
				text, _ := sqlitePrintf("%!0.17g", []format.Value{a})
				return format.Value{Kind: format.ValueText, Bytes: []byte(text)}, nil
			case format.ValueText:
				// SQL string literals escape an apostrophe by doubling it.
				return format.Value{Kind: format.ValueText, Bytes: []byte("'" + strings.ReplaceAll(string(a.Bytes), "'", "''") + "'")}, nil
			case format.ValueBlob:
				return format.Value{Kind: format.ValueText, Bytes: []byte("X'" + fmt.Sprintf("%X", a.Bytes) + "'")}, nil
			}
			return format.Value{Kind: format.ValueNull}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "NULLIF", MinArgs: 2, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			if compareValues(args[0], args[1]) == 0 {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return args[0], nil
		},
	})
	registerScalar(&ScalarSpec{
		// SQLite 3.49+ accepts condition/value pairs, followed by an optional
		// default. IF is a spelling alias of IIF.
		Name: "IIF", MinArgs: 2, MaxArgs: -1,
		Fn: func(args []format.Value) (format.Value, error) {
			for i := 0; i+1 < len(args); i += 2 {
				if isTruthy(args[i]) {
					return args[i+1], nil
				}
			}
			if len(args)%2 != 0 {
				return args[len(args)-1], nil
			}
			return format.Value{Kind: format.ValueNull}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "IF", MinArgs: 2, MaxArgs: -1,
		Fn: func(args []format.Value) (format.Value, error) {
			for i := 0; i+1 < len(args); i += 2 {
				if isTruthy(args[i]) {
					return args[i+1], nil
				}
			}
			if len(args)%2 != 0 {
				return args[len(args)-1], nil
			}
			return format.Value{Kind: format.ValueNull}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "SIGN", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			v := args[0]
			if v.Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			var n float64
			switch v.Kind {
			case format.ValueInt:
				n = float64(v.Int)
			case format.ValueFloat:
				n = v.Float
			case format.ValueText:
				parsed, err := strconv.ParseFloat(strings.TrimSpace(string(v.Bytes)), 64)
				if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
					return format.Value{Kind: format.ValueNull}, nil
				}
				n = parsed
			default:
				return format.Value{Kind: format.ValueNull}, nil
			}
			if n > 0 {
				return format.Value{Kind: format.ValueInt, Int: 1}, nil
			}
			if n < 0 {
				return format.Value{Kind: format.ValueInt, Int: -1}, nil
			}
			return format.Value{Kind: format.ValueInt, Int: 0}, nil
		},
	})
	// LIKELY/UNLIKELY — optimizer hints, no-ops at exec time.
	registerScalar(&ScalarSpec{
		Name: "LIKELY", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) { return args[0], nil },
	})
	registerScalar(&ScalarSpec{
		Name: "UNLIKELY", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) { return args[0], nil },
	})
	registerScalar(&ScalarSpec{
		Name: "LIKELIHOOD", MinArgs: 2, MaxArgs: 2,
		Fn: func(args []format.Value) (format.Value, error) {
			// This is a planner hint in SQLite. At evaluation time it returns X
			// unchanged; Y is intentionally not coerced into the result.
			return args[0], nil
		},
	})

	// Date/time functions. Accept 0+ args: first arg is a timestring
	// (defaults to 'now'), remaining args are modifiers. Supports basic
	// ISO-8601 parsing and 'now', 'localtime', 'utc' modifiers.
	timeFunc := func(name string) func(*EvalContext, []format.Value) (format.Value, error) {
		return func(eval *EvalContext, args []format.Value) (format.Value, error) {
			return sqliteTimeFunc(name, args, eval.StatementTime)
		}
	}
	registerScalar(&ScalarSpec{Name: "DATE", MinArgs: 0, MaxArgs: -1,
		ContextFn: timeFunc("DATE")})
	registerScalar(&ScalarSpec{Name: "TIME", MinArgs: 0, MaxArgs: -1,
		ContextFn: timeFunc("TIME")})
	registerScalar(&ScalarSpec{Name: "DATETIME", MinArgs: 0, MaxArgs: -1,
		ContextFn: timeFunc("DATETIME")})
	registerScalar(&ScalarSpec{Name: "JULIANDAY", MinArgs: 0, MaxArgs: -1,
		ContextFn: timeFunc("JULIANDAY")})
	registerScalar(&ScalarSpec{Name: "UNIXEPOCH", MinArgs: 0, MaxArgs: -1,
		ContextFn: timeFunc("UNIXEPOCH")})
	registerScalar(&ScalarSpec{Name: "STRFTIME", MinArgs: 1, MaxArgs: -1,
		ContextFn: timeFunc("STRFTIME")})
	registerScalar(&ScalarSpec{Name: "TIMEDIFF", MinArgs: 2, MaxArgs: 2,
		ContextFn: timeFunc("TIMEDIFF")})

	regJSON("JSON", 1, 1)
	regJSON("JSON_ERROR_POSITION", 1, 1)
	regJSON("JSON_PRETTY", 1, 2)
	regJSON("JSON_EXTRACT", 2, -1)
	regJSON("JSON_TYPE", 1, 2)
	regJSON("JSON_VALID", 1, 2)
	regJSON("JSON_QUOTE", 1, 1)
	regJSON("JSON_ARRAY", 0, -1)
	regJSON("JSON_OBJECT", 0, -1)
	regJSON("JSON_SET", 1, -1)
	regJSON("JSON_REPLACE", 1, -1)
	regJSON("JSON_INSERT", 1, -1)
	regJSON("JSON_ARRAY_INSERT", 1, -1)
	regJSON("JSON_REMOVE", 1, -1)
	regJSON("JSON_ARRAY_LENGTH", 1, 2)
	regJSON("JSON_PATCH", 2, 2)

	regJSON("JSONB", 1, 1)
	regJSON("JSONB_ARRAY", 0, -1)
	regJSON("JSONB_EXTRACT", 2, -1)
	regJSON("JSONB_SET", 1, -1)
	regJSON("JSONB_REPLACE", 1, -1)
	regJSON("JSONB_INSERT", 1, -1)
	regJSON("JSONB_ARRAY_INSERT", 1, -1)
	regJSON("JSONB_REMOVE", 1, -1)
	regJSON("JSONB_OBJECT", 0, -1)
	regJSON("JSONB_PATCH", 2, 2)
	regJSON("JSONB_TYPE", 1, 2)
	regJSON("JSONB_ARRAY_LENGTH", 1, 2)
	regJSON("JSONB_VALID", 1, 2)
}

func regJSON(name string, min, max int) {
	registerScalar(&ScalarSpec{Name: name, MinArgs: min, MaxArgs: max,
		Fn: func(args []format.Value) (format.Value, error) {
			return jsonFunc(name, args)
		}})
}

func jsonFunc(name string, args []format.Value) (format.Value, error) {
	if name == "JSON_PATCH" && len(args) == 2 && (args[0].Kind == format.ValueBlob || args[1].Kind == format.ValueBlob) {
		return jsonPatchBlob(args)
	}
	// JSONB functions return blobs; the text functions accept JSONB
	// blob inputs and render text output (SQLite 3.53 shared code).
	if len(args) > 0 && args[0].Kind == format.ValueBlob {
		switch name {
		case "JSON":
			return jsonNormalizeBlob(args[0])
		case "JSON_ERROR_POSITION":
			return jsonErrorPositionBlob(args[0])
		case "JSON_PRETTY":
			return jsonPrettyBlob(args)
		case "JSON_EXTRACT":
			return jsonExtractBlob(args)
		case "JSON_TYPE":
			return jsonTypeBlob(args)
		case "JSON_VALID":
			return jsonValidBlob(args)
		case "JSON_QUOTE":
			return jsonQuoteBlob(args[0])
		case "JSON_SET":
			return jsonSetBlob(args, jsonbEditSet, "json_set")
		case "JSON_REPLACE":
			return jsonSetBlob(args, jsonbEditReplace, "json_replace")
		case "JSON_INSERT":
			return jsonSetBlob(args, jsonbEditInsert, "json_insert")
		case "JSON_ARRAY_INSERT":
			return jsonSetBlob(args, jsonbEditArrayInsert, "json_array_insert")
		case "JSON_REMOVE":
			return jsonRemoveBlob(args)
		case "JSON_ARRAY_LENGTH":
			return jsonArrayLengthBlob(args)
		case "JSON_PATCH":
			return jsonPatchBlob(args)
		}
	}
	switch name {
	case "JSON":
		return jsonNormalize(args)
	case "JSON_ERROR_POSITION":
		return jsonErrorPosition(args)
	case "JSON_PRETTY":
		return jsonPretty(args)
	case "JSON_EXTRACT":
		return jsonExtract(args)
	case "JSON_TYPE":
		return jsonType(args)
	case "JSON_VALID":
		return jsonValid(args)
	case "JSON_QUOTE":
		return jsonQuote(args)
	case "JSON_ARRAY":
		return jsonArray(args)
	case "JSON_OBJECT":
		return jsonObject(args)
	case "JSON_SET":
		return jsonSet(args, false, false, "json_set")
	case "JSON_REPLACE":
		return jsonSet(args, true, false, "json_replace")
	case "JSON_INSERT":
		return jsonSet(args, false, true, "json_insert")
	case "JSON_ARRAY_INSERT":
		return jsonSetBlob(args, jsonbEditArrayInsert, "json_array_insert")
	case "JSON_REMOVE":
		return jsonRemove(args)
	case "JSON_ARRAY_LENGTH":
		return jsonArrayLength(args)
	case "JSON_PATCH":
		return jsonPatch(args)

	// jsonb_* functions.
	case "JSONB":
		return jsonbNormalize(args)
	case "JSONB_ARRAY":
		return jsonbArrayFn(args)
	case "JSONB_OBJECT":
		return jsonbObjectFn(args)
	case "JSONB_EXTRACT":
		return jsonbExtractFn(args)
	case "JSONB_SET":
		return jsonbSetFn(args, jsonbEditSet, "jsonb_set")
	case "JSONB_REPLACE":
		return jsonbSetFn(args, jsonbEditReplace, "jsonb_replace")
	case "JSONB_INSERT":
		return jsonbSetFn(args, jsonbEditInsert, "jsonb_insert")
	case "JSONB_ARRAY_INSERT":
		return jsonbSetFn(args, jsonbEditArrayInsert, "jsonb_array_insert")
	case "JSONB_REMOVE":
		return jsonbRemoveFn(args)
	case "JSONB_PATCH":
		return jsonbPatchFn(args)
	case "JSONB_TYPE":
		return jsonTypeBlob(args)
	case "JSONB_ARRAY_LENGTH":
		return jsonArrayLengthBlob(args)
	case "JSONB_VALID":
		return jsonValidBlob(args)
	}
	return format.Value{Kind: format.ValueNull}, nil
}

func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func valueToBytes(v format.Value) []byte {
	switch v.Kind {
	case format.ValueText, format.ValueBlob:
		return v.Bytes
	case format.ValueInt:
		return []byte(strconv.FormatInt(v.Int, 10))
	case format.ValueFloat:
		return []byte(valueToText(v))
	default:
		return nil
	}
}

// asciiUpper and asciiLower implement SQLite's built-in case mapping. Without
// the optional ICU extension SQLite leaves every non-ASCII byte unchanged.
func asciiUpper(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'a' && b[i] <= 'z' {
			b[i] -= 'a' - 'A'
		}
	}
	return string(b)
}

func asciiLower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func printfHelper(args []format.Value) (format.Value, error) {
	// printf() with no arguments, or a NULL format, yields NULL (the
	// reference leaves the result unset).
	if len(args) == 0 || args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	fmtStr := valueToText(args[0])
	formatted, isNull, err := sqlitePrintfErr(fmtStr, args[1:])
	if err != nil {
		return format.Value{}, err
	}
	if isNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(formatted)}, nil
}

// scalarFloat converts values according to the numeric admission rule used by
// SQLite's optional math extension: numeric storage values and fully numeric
// TEXT are accepted; BLOBs and malformed text yield NULL.
func scalarFloat(value format.Value) (float64, bool) {
	switch value.Kind {
	case format.ValueInt:
		return float64(value.Int), true
	case format.ValueFloat:
		return value.Float, true
	case format.ValueText:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(string(value.Bytes)), 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return 0, false
		}
		return parsed, true
	}
	return 0, false
}

func roundHelper(args []format.Value) (format.Value, error) {
	a := args[0]
	if a.Kind == format.ValueNull || (len(args) == 2 && args[1].Kind == format.ValueNull) {
		return format.Value{Kind: format.ValueNull}, nil
	}
	n := int64(0)
	if len(args) == 2 {
		if d, ok := coerceInt(args[1]); ok {
			n = d
		}
	}
	// SQLite clamps the digit count to [0, 30] (negative digits round to
	// the nearest integer).
	if n > 30 {
		n = 30
	}
	if n < 0 {
		n = 0
	}
	var f float64
	switch a.Kind {
	case format.ValueInt:
		f = float64(a.Int)
	case format.ValueFloat:
		f = a.Float
	default:
		f = parseRealPrefix(valueToText(a))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return format.Value{Kind: format.ValueFloat, Float: 0}, nil
		}
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f > 4503599627370496.0 || f < -4503599627370496.0 {
		// No fractional part (or special float): nothing to round.
		return format.Value{Kind: format.ValueFloat, Float: f}, nil
	}
	if n == 0 {
		// (sqlite_int64)(r + (r<0 ? -0.5 : +0.5)): truncation toward zero
		// after adding half away from zero.
		if f < 0 {
			return format.Value{Kind: format.ValueFloat, Float: float64(int64(f - 0.5))}, nil
		}
		return format.Value{Kind: format.ValueFloat, Float: float64(int64(f + 0.5))}, nil
	}
	// Round via "%!.*f" formatting and re-parse, exactly like SQLite.
	text, _ := sqlitePrintf("%!.*f", []format.Value{
		{Kind: format.ValueInt, Int: n},
		{Kind: format.ValueFloat, Float: f},
	})
	rounded, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return format.Value{Kind: format.ValueFloat, Float: f}, nil
	}
	return format.Value{Kind: format.ValueFloat, Float: rounded}, nil
}

func trimHelper(args []format.Value, left, right bool) (format.Value, error) {
	a := args[0]
	if a.Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	s := valueToText(a)
	// SQLite's one-argument trim family removes U+0020 only. It does not use
	// Go's broader whitespace definition (tabs/newlines must be preserved).
	cutset := " "
	if len(args) == 2 {
		if args[1].Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		cutset = valueToText(args[1])
	}
	switch {
	case left && right:
		s = strings.Trim(s, cutset)
	case left:
		s = strings.TrimLeft(s, cutset)
	case right:
		s = strings.TrimRight(s, cutset)
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(s)}, nil
}

// substrHelper implements SQLite's SUBSTR(x, start [, length]) with the
// following idiosyncrasies (ref: sqlite.org/lang_corefunc.html#substr):
//
//   - start is 1-based; start = 1 addresses the first character
//   - start < 0 counts from the end of the string; start = -1 is the last
//     character
//   - start = 0 is treated as start = 1
//   - if length is omitted, all characters from start onward are returned
//   - length < 0 selects |length| characters ending at start-1 (i.e. to
//     the LEFT of start); length = 0 selects the empty string
//
// Bytes for BLOB, runes for TEXT (SQLite treats TEXT as UTF-8 characters
// when substr'ing; we do too).
func substrHelper(args []format.Value) (format.Value, error) {
	a := args[0]
	if a.Kind == format.ValueNull || args[1].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	// Coerce start / length to int.
	start, ok := coerceInt(args[1])
	if !ok {
		return format.Value{Kind: format.ValueNull}, nil
	}
	// SQLite: a NULL length argument makes the whole result NULL.
	if len(args) == 3 && args[2].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	haveLen := len(args) == 3
	length, _ := int64(0), false
	if haveLen {
		l, ok := coerceInt(args[2])
		if !ok {
			return format.Value{Kind: format.ValueNull}, nil
		}
		length = l
	}

	if a.Kind == format.ValueBlob {
		return substrBytes(a.Bytes, start, length, haveLen, format.ValueBlob), nil
	}
	// Everything else uses the text form (SQLite coerces).
	rr := []rune(valueToText(a))
	sub := substrRunes(rr, start, length, haveLen)
	return format.Value{Kind: format.ValueText, Bytes: []byte(string(sub))}, nil
}

// substrBounds computes overflow-safe 0-based [lo, hi) bounds for SUBSTR.
func substrBounds(total, start, length int64, haveLen bool) (int, int) {
	if total <= 0 {
		return 0, 0
	}
	if start == 0 {
		if haveLen {
			if length <= 0 {
				return 0, 0
			}
			length--
		}
		start = 1
	}
	if start < 0 {
		if start < -total {
			if !haveLen {
				return 0, int(total)
			}
			if length <= 0 {
				return 0, 0
			}
			// Since total >= 1 and start >= math.MinInt64, total+start >= math.MinInt64+1
			// so -(total+start) cannot overflow int64.
			skip := -(total + start)
			if length <= skip {
				return 0, 0
			}
			rem := length - skip
			if rem > total {
				rem = total
			}
			return 0, int(rem)
		}
		start = total + start + 1
	}
	pos := start - 1
	if !haveLen {
		if pos >= total {
			return 0, 0
		}
		return int(pos), int(total)
	}
	if length >= 0 {
		if pos >= total {
			return 0, 0
		}
		if length >= total-pos {
			return int(pos), int(total)
		}
		return int(pos), int(pos + length)
	}
	// length < 0 and pos >= 0, so pos+length cannot overflow int64.
	lo := pos + length
	hi := pos
	if lo < 0 {
		lo = 0
	}
	if hi > total {
		hi = total
	}
	if lo >= hi {
		return 0, 0
	}
	return int(lo), int(hi)
}

// substrRunes / substrBytes share substrBounds; kept as two small functions
// rather than one generic to avoid a []rune conversion path for BLOBs.
func substrRunes(s []rune, start, length int64, haveLen bool) []rune {
	i, j := substrBounds(int64(len(s)), start, length, haveLen)
	if i >= j {
		return nil
	}
	return s[i:j]
}

func substrBytes(s []byte, start, length int64, haveLen bool, kind format.ValueKind) format.Value {
	i, j := substrBounds(int64(len(s)), start, length, haveLen)
	out := make([]byte, j-i)
	copy(out, s[i:j])
	return format.Value{Kind: kind, Bytes: out}
}

// coerceInt best-effort converts a Value to an int64 matching SQLite's
// sqlite3_value_int64 rules (saturating float conversion and leading-prefix
// integer parsing).
func coerceInt(v format.Value) (int64, bool) {
	switch v.Kind {
	case format.ValueInt:
		return v.Int, true
	case format.ValueFloat:
		return floatToInt64(v.Float), true
	case format.ValueText, format.ValueBlob:
		return parseIntPrefix(string(v.Bytes)), true
	}
	return 0, false
}

func parseIntFast(s string) (int64, bool) {
	// Very small parser; strconv.ParseInt is fine but avoids scanner cost
	// in tight loops. Use strconv here — cost is negligible.
	return parseInt(s)
}
