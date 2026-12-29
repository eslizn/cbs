// Package value implements SQLite storage-class, affinity, collation, truth,
// and canonical-key semantics shared by execution and storage operators.
package value

import (
	"bytes"
	"encoding/binary"
	"math"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/format"
)

type Affinity uint8

const (
	AffinityNone Affinity = iota
	AffinityInteger
	AffinityReal
	AffinityText
	AffinityBlob
	AffinityNumeric
)

func (a Affinity) String() string {
	switch a {
	case AffinityInteger:
		return "INTEGER"
	case AffinityReal:
		return "REAL"
	case AffinityText:
		return "TEXT"
	case AffinityBlob:
		return "BLOB"
	case AffinityNumeric:
		return "NUMERIC"
	default:
		return "NONE"
	}
}

func AffinityForDeclType(decl string) Affinity {
	d := strings.ToUpper(decl)
	switch {
	case strings.Contains(d, "INT"):
		return AffinityInteger
	case strings.Contains(d, "CHAR"), strings.Contains(d, "CLOB"), strings.Contains(d, "TEXT"):
		return AffinityText
	case d == "" || strings.Contains(d, "BLOB"):
		return AffinityBlob
	case strings.Contains(d, "REAL"), strings.Contains(d, "FLOA"), strings.Contains(d, "DOUB"):
		return AffinityReal
	default:
		return AffinityNumeric
	}
}

// ApplyAffinity applies the lossless conversions allowed by SQLite column
// affinity. A failed or lossy conversion leaves the storage class unchanged.
func ApplyAffinity(v format.Value, affinity Affinity) format.Value {
	if v.Kind == format.ValueNull {
		return v
	}
	switch affinity {
	case AffinityInteger, AffinityNumeric:
		if v.Kind == format.ValueText {
			if numeric, ok := numericText(v.Bytes); ok {
				return numeric
			}
		}
		if v.Kind == format.ValueFloat {
			// SQLite's sqlite3VdbeIntegerAffinity: a REAL that round-trips
			// exactly through int64 is stored as INTEGER, except for the
			// two extreme int64 values.
			if f := v.Float; f >= math.MinInt64 && f < -math.MinInt64 {
				if n := int64(f); float64(n) == f && n > math.MinInt64 && n < math.MaxInt64 {
					return format.Value{Kind: format.ValueInt, Int: n}
				}
			}
		}
	case AffinityReal:
		if v.Kind == format.ValueInt {
			return format.Value{Kind: format.ValueFloat, Float: float64(v.Int)}
		}
		if v.Kind == format.ValueText {
			if numeric, ok := numericText(v.Bytes); ok {
				if numeric.Kind == format.ValueInt {
					return format.Value{Kind: format.ValueFloat, Float: float64(numeric.Int)}
				}
				return numeric
			}
		}
	case AffinityText:
		switch v.Kind {
		case format.ValueInt:
			return format.Value{Kind: format.ValueText, Bytes: []byte(strconv.FormatInt(v.Int, 10))}
		case format.ValueFloat:
			return format.Value{Kind: format.ValueText, Bytes: []byte(strconv.FormatFloat(v.Float, 'g', -1, 64))}
		}
	}
	return v
}

func isSQLiteNumericText(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.' || c == 'e' || c == 'E' {
			continue
		}
		return false
	}
	return len(s) > 0
}

func numericText(raw []byte) (format.Value, bool) {
	s := strings.Trim(string(raw), " \t\n\r\f\v")
	if !isSQLiteNumericText(s) {
		return format.Value{}, false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return format.Value{Kind: format.ValueInt, Int: n}, true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return format.Value{}, false
	}
	if f >= math.MinInt64 && f < -math.MinInt64 {
		n := int64(f)
		if float64(n) == f && n > math.MinInt64 && n < math.MaxInt64 {
			return format.Value{Kind: format.ValueInt, Int: n}, true
		}
	}
	return format.Value{Kind: format.ValueFloat, Float: f}, true
}

type Collation string

const (
	Binary Collation = "BINARY"
	NoCase Collation = "NOCASE"
	RTrim  Collation = "RTRIM"
)

// Compare follows SQLite storage-class ordering: NULL, numeric, TEXT, BLOB.
func Compare(a, b format.Value) int { return CompareCollated(a, b, Binary) }

func CompareCollated(a, b format.Value, collation Collation) int {
	ar, br := storageRank(a), storageRank(b)
	if ar != br {
		if ar < br {
			return -1
		}
		return 1
	}
	switch ar {
	case 0:
		return 0
	case 1:
		return compareNumeric(a, b)
	case 2:
		return compareText(a.Bytes, b.Bytes, collation)
	default:
		return bytes.Compare(a.Bytes, b.Bytes)
	}
}

func storageRank(v format.Value) int {
	switch v.Kind {
	case format.ValueNull:
		return 0
	case format.ValueInt, format.ValueFloat:
		return 1
	case format.ValueText:
		return 2
	default:
		return 3
	}
}

func compareNumeric(a, b format.Value) int {
	if a.Kind == format.ValueInt && b.Kind == format.ValueInt {
		return cmpInt(a.Int, b.Int)
	}
	if a.Kind == format.ValueFloat && b.Kind == format.ValueFloat {
		return cmpFloat(a.Float, b.Float)
	}
	if a.Kind == format.ValueInt {
		return compareIntFloat(a.Int, b.Float)
	}
	return -compareIntFloat(b.Int, a.Float)
}

// compareIntFloat mirrors SQLite's sqlite3IntFloatCompare without converting
// the integer to float first, preserving all 64-bit boundary distinctions.
func compareIntFloat(i int64, f float64) int {
	if math.IsNaN(f) {
		return 1
	}
	if f < float64(math.MinInt64) {
		return 1
	}
	// 2^63 is exactly representable and must be handled before int64(f).
	if f >= 9223372036854775808.0 {
		return -1
	}
	fi := int64(f)
	if i < fi {
		return -1
	}
	if i > fi {
		return 1
	}
	if float64(fi) < f {
		return -1
	}
	if float64(fi) > f {
		return 1
	}
	return 0
}

func cmpInt(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func cmpFloat(a, b float64) int {
	if math.IsNaN(a) {
		if math.IsNaN(b) {
			return 0
		}
		return -1
	}
	if math.IsNaN(b) {
		return 1
	}
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func compareText(a, b []byte, collation Collation) int {
	switch Collation(strings.ToUpper(string(collation))) {
	case NoCase:
		n := len(a)
		if len(b) < n {
			n = len(b)
		}
		for i := 0; i < n; i++ {
			aa, bb := asciiFold(a[i]), asciiFold(b[i])
			if aa < bb {
				return -1
			}
			if aa > bb {
				return 1
			}
		}
		return cmpInt(int64(len(a)), int64(len(b)))
	case RTrim:
		a = bytes.TrimRight(a, " ")
		b = bytes.TrimRight(b, " ")
	}
	return bytes.Compare(a, b)
}

func asciiFold(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// Truth returns SQLite boolean coercion. null is true only for SQL NULL.
func Truth(v format.Value) (truth, null bool) {
	if v.Kind == format.ValueNull {
		return false, true
	}
	switch v.Kind {
	case format.ValueInt:
		return v.Int != 0, false
	case format.ValueFloat:
		return !math.IsNaN(v.Float) && v.Float != 0, false
	case format.ValueText, format.ValueBlob:
		f := parseLeadingReal(string(v.Bytes))
		return !math.IsNaN(f) && f != 0, false
	default:
		return false, false
	}
}

func parseLeadingReal(s string) float64 {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == '\f' || s[i] == '\v') {
		i++
	}
	start := i
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	hasDigit := false
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		hasDigit = true
		i++
	}
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			hasDigit = true
			i++
		}
	}
	if !hasDigit {
		return 0
	}
	end := i
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < len(s) && (s[j] == '+' || s[j] == '-') {
			j++
		}
		expStart := j
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if j > expStart {
			end = j
		}
	}
	f, _ := strconv.ParseFloat(s[start:end], 64)
	return f
}

// Key encodes a tuple for DISTINCT/GROUP BY/set membership. Numeric values
// that compare equal (for example 1 and 1.0, or -0.0 and 0) share a key.
func Key(values []format.Value) string {
	buf := make([]byte, 0, len(values)*12)
	for _, v := range values {
		buf = appendKey(buf, v)
	}
	return string(buf)
}

// JoinKey is Key with SQL equality's NULL-never-matches rule.
func JoinKey(values []format.Value) (string, bool) {
	for _, v := range values {
		if v.Kind == format.ValueNull {
			return "", false
		}
	}
	return Key(values), true
}

func appendKey(buf []byte, v format.Value) []byte {
	switch v.Kind {
	case format.ValueNull:
		return append(buf, 0)
	case format.ValueInt:
		buf = append(buf, 1)
		return appendUint64(buf, uint64(v.Int))
	case format.ValueFloat:
		if v.Float == 0 {
			buf = append(buf, 1)
			return appendUint64(buf, 0)
		}
		if !math.IsNaN(v.Float) && v.Float >= math.MinInt64 && v.Float < -math.MinInt64 {
			i := int64(v.Float)
			if float64(i) == v.Float {
				buf = append(buf, 1)
				return appendUint64(buf, uint64(i))
			}
		}
		buf = append(buf, 2)
		bits := math.Float64bits(v.Float)
		if math.IsNaN(v.Float) {
			bits = 0x7ff8000000000000
		}
		return appendUint64(buf, bits)
	case format.ValueText:
		buf = append(buf, 3)
	case format.ValueBlob:
		buf = append(buf, 4)
	}
	buf = appendUint64(buf, uint64(len(v.Bytes)))
	return append(buf, v.Bytes...)
}

func appendUint64(buf []byte, n uint64) []byte {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], n)
	return append(buf, raw[:]...)
}
