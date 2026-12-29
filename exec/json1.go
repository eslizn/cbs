package exec

import (
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/format"
)

// This file implements the JSON1 text functions with SQLite 3.53
// semantics: JSON5 input, ordered objects with preserved raw text,
// value-vs-JSON result rules, path extraction/mutation and RFC 7396
// patching.

// jKind enumerates JSON node kinds.
type jKind int

const (
	jNull jKind = iota
	jTrue
	jFalse
	jInt
	jReal
	jText
	jArray
	jObject
)

// jKey is one object key: the raw text as written (for json() output)
// and the decoded text (for extraction).
type jKey struct {
	raw     string
	decoded string
}

// jNode is one parsed JSON value. Numbers keep their raw literal text
// (json() re-emits it verbatim); strings keep both raw and decoded forms.
type jNode struct {
	kind jKind
	raw  string // raw literal for numbers; raw (escaped) text for strings
	str  string // decoded text for strings
	i    int64
	f    float64
	keys []jKey
	vals []*jNode
}

func jNullNode() *jNode  { return &jNode{kind: jNull} }
func jTrueNode() *jNode  { return &jNode{kind: jTrue} }
func jFalseNode() *jNode { return &jNode{kind: jFalse} }

// jsonParseError distinguishes "malformed JSON" (bad document) from
// "bad JSON path".
type jsonPathError struct{ path string }

func (e *jsonPathError) Error() string { return "bad JSON path: '" + e.path + "'" }

// jsonParser is a JSON5-capable recursive-descent parser.
type jsonParser struct {
	s      string
	pos    int
	depth  int
	strict bool // strict JSON mode: reject JSON5 constructs
}

// skipWS skips whitespace and JSON5 comments.
func (p *jsonParser) skipWS() {
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			p.pos++
			continue
		}
		if c == '/' && p.pos+1 < len(p.s) {
			if p.strict {
				break
			}
			if p.s[p.pos+1] == '/' {
				p.pos += 2
				for p.pos < len(p.s) && p.s[p.pos] != '\n' {
					p.pos++
				}
				continue
			}
			if p.s[p.pos+1] == '*' {
				p.pos += 2
				for p.pos+1 < len(p.s) && !(p.s[p.pos] == '*' && p.s[p.pos+1] == '/') {
					p.pos++
				}
				p.pos += 2
				continue
			}
		}
		break
	}
}

func (p *jsonParser) err() error {
	return errors.New("malformed JSON")
}

// parseValue parses one JSON value.
func (p *jsonParser) parseValue() (*jNode, error) {
	p.skipWS()
	if p.pos >= len(p.s) {
		return nil, p.err()
	}
	switch c := p.s[p.pos]; {
	case c == '{':
		return p.parseObject()
	case c == '[':
		return p.parseArray()
	case c == '"' || c == '\'':
		return p.parseString()
	case c == 't':
		if strings.HasPrefix(p.s[p.pos:], "true") {
			p.pos += 4
			return jTrueNode(), nil
		}
		return nil, p.err()
	case c == 'f':
		if strings.HasPrefix(p.s[p.pos:], "false") {
			p.pos += 5
			return jFalseNode(), nil
		}
		return nil, p.err()
	case c == 'n':
		if strings.HasPrefix(p.s[p.pos:], "null") {
			p.pos += 4
			return jNullNode(), nil
		}
		if !p.strict && strings.HasPrefix(p.s[p.pos:], "NaN") {
			p.pos += 3
			return jNullNode(), nil
		}
		return nil, p.err()
	case c == 'I':
		if !p.strict && strings.HasPrefix(p.s[p.pos:], "Infinity") {
			p.pos += 8
			return &jNode{kind: jReal, raw: "9e999", f: math.Inf(1)}, nil
		}
		return nil, p.err()
	case c == 'N':
		if !p.strict && strings.HasPrefix(p.s[p.pos:], "NaN") {
			p.pos += 3
			return jNullNode(), nil
		}
		return nil, p.err()
	case c == '+' || c == '-' || c == '.' || (c >= '0' && c <= '9'):
		if p.strict && (c == '+' || c == '.') {
			return nil, p.err()
		}
		return p.parseNumber()
	}
	return nil, p.err()
}

// parseObject parses { ... } with optional unquoted keys and trailing
// commas (JSON5).
func (p *jsonParser) parseObject() (*jNode, error) {
	p.depth++
	if p.depth > jsonbMaxDepth {
		return nil, errors.New("JSON nested too deep")
	}
	defer func() { p.depth-- }()
	p.pos++ // '{'
	node := &jNode{kind: jObject}
	for {
		p.skipWS()
		if p.pos >= len(p.s) {
			return nil, p.err()
		}
		if p.s[p.pos] == '}' {
			p.pos++
			return node, nil
		}
		// Key: quoted string or unquoted identifier.
		var key jKey
		switch p.s[p.pos] {
		case '"', '\'':
			if p.strict && p.s[p.pos] == '\'' {
				return nil, p.err()
			}
			raw, decoded, err := p.parseStringRaw()
			if err != nil {
				return nil, err
			}
			key = jKey{raw: raw, decoded: decoded}
		default:
			if p.strict {
				return nil, p.err()
			}
			start := p.pos
			for p.pos < len(p.s) {
				c := p.s[p.pos]
				if c == ':' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',' || c == '}' || c == '/' {
					break
				}
				p.pos++
			}
			if p.pos == start {
				return nil, p.err()
			}
			// JSON5 unquoted keys are re-emitted quoted.
			key = jKey{raw: quoteKey(p.s[start:p.pos]), decoded: p.s[start:p.pos]}
		}
		p.skipWS()
		if p.pos >= len(p.s) || p.s[p.pos] != ':' {
			return nil, p.err()
		}
		p.pos++
		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		node.keys = append(node.keys, key)
		node.vals = append(node.vals, val)
		p.skipWS()
		if p.pos >= len(p.s) {
			return nil, p.err()
		}
		if p.s[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.s[p.pos] == '}' {
			p.pos++
			return node, nil
		}
		return nil, p.err()
	}
}

// parseArray parses [ ... ] with trailing commas (JSON5).
func (p *jsonParser) parseArray() (*jNode, error) {
	p.depth++
	if p.depth > jsonbMaxDepth {
		return nil, errors.New("JSON nested too deep")
	}
	defer func() { p.depth-- }()
	p.pos++ // '['
	node := &jNode{kind: jArray}
	for {
		p.skipWS()
		if p.pos >= len(p.s) {
			return nil, p.err()
		}
		if p.s[p.pos] == ']' {
			p.pos++
			return node, nil
		}
		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		node.vals = append(node.vals, val)
		p.skipWS()
		if p.pos >= len(p.s) {
			return nil, p.err()
		}
		if p.s[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.s[p.pos] == ']' {
			p.pos++
			return node, nil
		}
		return nil, p.err()
	}
}

// parseString parses a quoted string (raw or single-quoted).
func (p *jsonParser) parseString() (*jNode, error) {
	raw, decoded, err := p.parseStringRaw()
	if err != nil {
		return nil, err
	}
	return &jNode{kind: jText, raw: raw, str: decoded}, nil
}

// parseStringRaw returns (rawText, decodedText) for a quoted string.
func (p *jsonParser) parseStringRaw() (string, string, error) {
	if p.strict && p.s[p.pos] == '\'' {
		return "", "", p.err()
	}
	quote := p.s[p.pos]
	start := p.pos
	p.pos++
	var sb strings.Builder
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if c == quote {
			raw := p.s[start : p.pos+1]
			p.pos++
			return raw, sb.String(), nil
		}
		if c == '\\' {
			p.pos++
			if p.pos >= len(p.s) {
				return "", "", p.err()
			}
			e := p.s[p.pos]
			switch e {
			case '"':
				sb.WriteByte('"')
			case '\'':
				sb.WriteByte('\'')
			case '\\':
				sb.WriteByte('\\')
			case '/':
				sb.WriteByte('/')
			case 'b':
				sb.WriteByte('\b')
			case 'f':
				sb.WriteByte('\f')
			case 'n':
				sb.WriteByte('\n')
			case 'r':
				sb.WriteByte('\r')
			case 't':
				sb.WriteByte('\t')
			case 'v':
				sb.WriteByte('\v')
			case '0':
				sb.WriteByte(0)
			case 'x':
				if p.pos+2 < len(p.s) {
					if v, err := strconv.ParseUint(p.s[p.pos+1:p.pos+3], 16, 8); err == nil {
						sb.WriteByte(byte(v))
						p.pos += 2
					} else {
						return "", "", p.err()
					}
				} else {
					return "", "", p.err()
				}
			case 'u':
				if p.pos+4 < len(p.s) {
					v, err := strconv.ParseUint(p.s[p.pos+1:p.pos+5], 16, 32)
					if err != nil {
						return "", "", p.err()
					}
					r := rune(v)
					// Surrogate pair.
					if r >= 0xD800 && r <= 0xDBFF && p.pos+10 < len(p.s) && p.s[p.pos+5] == '\\' && p.s[p.pos+6] == 'u' {
						if v2, err := strconv.ParseUint(p.s[p.pos+7:p.pos+11], 16, 32); err == nil && v2 >= 0xDC00 && v2 <= 0xDFFF {
							r = 0x10000 + (r-0xD800)<<10 + (rune(v2) - 0xDC00)
							p.pos += 6
						}
					}
					sb.WriteRune(r)
					p.pos += 4
				} else {
					return "", "", p.err()
				}
			default:
				return "", "", p.err()
			}
			p.pos++
			continue
		}
		if c < 0x20 {
			return "", "", p.err()
		}
		sb.WriteByte(c)
		p.pos++
	}
	return "", "", p.err()
}

// parseNumber parses a JSON5 number.
func (p *jsonParser) parseNumber() (*jNode, error) {
	start := p.pos
	neg := false
	if p.pos < len(p.s) && (p.s[p.pos] == '+' || p.s[p.pos] == '-') {
		neg = p.s[p.pos] == '-'
		p.pos++
	}
	// -Infinity (JSON5).
	if !p.strict && strings.HasPrefix(p.s[p.pos:], "Infinity") {
		p.pos += 8
		if neg {
			return &jNode{kind: jReal, raw: "-9e999", f: math.Inf(-1)}, nil
		}
		return &jNode{kind: jReal, raw: "9e999", f: math.Inf(1)}, nil
	}
	// Hex / binary / octal (JSON5 only).
	if p.pos+1 < len(p.s) && p.s[p.pos] == '0' && !p.strict {
		switch p.s[p.pos+1] {
		case 'x', 'X':
			end := p.pos + 2
			for end < len(p.s) && isHexDigit(p.s[end]) {
				end++
			}
			if end == p.pos+2 {
				return nil, p.err()
			}
			ival, rval, status := jsonConvertInteger([]byte(p.s[start:end]))
			p.pos = end
			if status == 0 {
				return &jNode{kind: jInt, raw: strconv.FormatInt(ival, 10), i: ival}, nil
			}
			raw, _ := sqlitePrintf("%!0.17g", []format.Value{{Kind: format.ValueFloat, Float: rval}})
			return &jNode{kind: jInt, raw: raw, i: 0, f: rval}, nil
		}
	}
	isInt := true
	digits := 0
	intStart := p.pos
	for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
		p.pos++
		digits++
	}
	// Leading zeros ("01") are rejected in both strict JSON and
	// SQLite's JSON5 subset; a bare "1." is JSON5-only.
	if digits > 1 && p.s[intStart] == '0' {
		return nil, p.err()
	}
	if p.pos < len(p.s) && p.s[p.pos] == '.' {
		isInt = false
		p.pos++
		fracStart := p.pos
		for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
			p.pos++
			digits++
		}
		if p.strict && p.pos == fracStart {
			return nil, p.err()
		}
	}
	if digits == 0 {
		return nil, p.err()
	}
	if p.pos < len(p.s) && (p.s[p.pos] == 'e' || p.s[p.pos] == 'E') {
		isInt = false
		p.pos++
		if p.pos < len(p.s) && (p.s[p.pos] == '+' || p.s[p.pos] == '-') {
			p.pos++
		}
		expDigits := 0
		for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
			p.pos++
			expDigits++
		}
		if expDigits == 0 {
			return nil, p.err()
		}
	}
	raw := p.s[start:p.pos]
	// JSON5-extended spellings are canonicalized in json() output:
	// "+1" → "1", ".5" → "0.5", "1." → "1.0". Standard forms keep their
	// original text.
	if !p.strict {
		if strings.HasPrefix(raw, "+") {
			raw = raw[1:]
		}
		if strings.HasPrefix(raw, ".") {
			raw = "0" + raw
		}
		if strings.HasSuffix(raw, ".") {
			raw += "0"
		}
	}
	if isInt {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return &jNode{kind: jInt, raw: raw, i: v}, nil
		}
		// Integer literal out of int64 range: treat as the nearest
		// IEEE-754 float64 (including ±Inf on overflow) while preserving
		// "integer" json_type per its spelling (SQLite 3.55.0).
		v, _ := strconv.ParseFloat(raw, 64)
		return &jNode{kind: jInt, raw: raw, i: 0, f: v}, nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return nil, p.err()
	}
	return &jNode{kind: jReal, raw: raw, f: f}, nil
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// jsonParse parses a JSON5 document, requiring the whole input to be one
// value with only trailing whitespace/comments.
func jsonParse(s string) (*jNode, error) {
	p := &jsonParser{s: s}
	node, err := p.parseValue()
	if err != nil {
		return nil, err
	}
	p.skipWS()
	if p.pos != len(s) {
		return nil, errors.New("malformed JSON")
	}
	return node, nil
}

// jsonRender renders a node back to JSON text (json() semantics: raw
// numbers and raw string escapes preserved, keys quoted with their raw
// text).
func jsonRender(n *jNode) string {
	var sb strings.Builder
	jsonRenderTo(&sb, n)
	return sb.String()
}

func jsonRenderTo(sb *strings.Builder, n *jNode) {
	switch n.kind {
	case jNull:
		sb.WriteString("null")
	case jTrue:
		sb.WriteString("true")
	case jFalse:
		sb.WriteString("false")
	case jInt, jReal:
		sb.WriteString(n.raw)
	case jText:
		sb.WriteString(n.raw)
	case jArray:
		sb.WriteByte('[')
		for i, v := range n.vals {
			if i > 0 {
				sb.WriteByte(',')
			}
			jsonRenderTo(sb, v)
		}
		sb.WriteByte(']')
	case jObject:
		sb.WriteByte('{')
		for i := range n.keys {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(n.keys[i].raw)
			sb.WriteByte(':')
			jsonRenderTo(sb, n.vals[i])
		}
		sb.WriteByte('}')
	}
}

// jsonNodeToValue converts a node to the SQL value returned by
// json_extract: text decoded and unquoted, true/false as 1/0, null as
// NULL, numbers numeric; objects/arrays as JSON text with the JSON
// subtype.
func jsonNodeToValue(n *jNode) format.Value {
	switch n.kind {
	case jNull:
		return format.Value{Kind: format.ValueNull}
	case jTrue:
		return format.Value{Kind: format.ValueInt, Int: 1}
	case jFalse:
		return format.Value{Kind: format.ValueInt, Int: 0}
	case jInt:
		if n.raw != "" {
			// Out-of-int64-range integer literals keep f; the value
			// surfaces as REAL like the reference.
			if n.f != 0 || n.raw == "0" || n.raw == "-0" {
				if n.f == 0 && n.i == 0 {
					return format.Value{Kind: format.ValueInt, Int: 0}
				}
				if n.f != 0 && n.i == 0 {
					return format.Value{Kind: format.ValueFloat, Float: n.f}
				}
			}
		}
		return format.Value{Kind: format.ValueInt, Int: n.i}
	case jReal:
		return format.Value{Kind: format.ValueFloat, Float: n.f}
	case jText:
		return format.Value{Kind: format.ValueText, Bytes: []byte(n.str)}
	case jArray, jObject:
		return format.Value{Kind: format.ValueText, Bytes: []byte(jsonRender(n)), Subtype: format.JSONSubtype}
	}
	return format.Value{Kind: format.ValueNull}
}

// jsonTypeName returns the json_type() name for a node.
func jsonTypeName(n *jNode) string {
	switch n.kind {
	case jNull:
		return "null"
	case jTrue:
		return "true"
	case jFalse:
		return "false"
	case jInt:
		return "integer"
	case jReal:
		return "real"
	case jText:
		return "text"
	case jArray:
		return "array"
	case jObject:
		return "object"
	}
	return "null"
}

// ---- path handling -----------------------------------------------------

// jPathElement is one parsed path element.
type jPathElement struct {
	kind int // 0 = object key, 1 = array index, 2 = append marker
	key  string
	idx  int64
}

const (
	jPathKey = iota
	jPathIndex
	jPathAppend
	jPathFromEnd
)

// jsonParsePath parses a JSON path. Returns elements; '$' root yields
// zero elements.
func jsonParsePath(path string) ([]jPathElement, error) {
	if path == "" || path[0] != '$' {
		return nil, &jsonPathError{path}
	}
	if path == "$" {
		return nil, nil
	}
	var out []jPathElement
	pos := 1
	for pos < len(path) {
		c := path[pos]
		switch c {
		case '.':
			pos++
			if pos >= len(path) {
				return nil, &jsonPathError{path}
			}
			if path[pos] == '"' || path[pos] == '\'' {
				// quoted key
				q := path[pos]
				pos++
				var sb strings.Builder
				closed := false
				for pos < len(path) {
					ch := path[pos]
					if ch == '\\' && pos+1 < len(path) {
						sb.WriteByte(path[pos+1])
						pos += 2
						continue
					}
					if ch == q {
						pos++
						closed = true
						break
					}
					sb.WriteByte(ch)
					pos++
				}
				if !closed {
					return nil, &jsonPathError{path}
				}
				out = append(out, jPathElement{kind: jPathKey, key: sb.String()})
			} else {
				start := pos
				for pos < len(path) && path[pos] != '.' && path[pos] != '[' {
					pos++
				}
				if pos == start {
					return nil, &jsonPathError{path}
				}
				out = append(out, jPathElement{kind: jPathKey, key: path[start:pos]})
			}
		case '[':
			pos++
			if pos < len(path) && path[pos] == '#' {
				pos++
				if pos < len(path) && path[pos] == '-' && pos+1 < len(path) && path[pos+1] >= '0' && path[pos+1] <= '9' {
					pos++
					start := pos
					for pos < len(path) && path[pos] >= '0' && path[pos] <= '9' {
						pos++
					}
					if pos >= len(path) || path[pos] != ']' {
						return nil, &jsonPathError{path}
					}
					n, err := strconv.ParseInt(path[start:pos], 10, 64)
					if err != nil {
						return nil, &jsonPathError{path}
					}
					pos++
					out = append(out, jPathElement{kind: jPathFromEnd, idx: n})
					continue
				}
				if pos >= len(path) || path[pos] != ']' {
					return nil, &jsonPathError{path}
				}
				pos++
				out = append(out, jPathElement{kind: jPathAppend})
				continue
			}
			neg := false
			if pos < len(path) && path[pos] == '-' {
				neg = true
				pos++
			}
			start := pos
			for pos < len(path) && path[pos] >= '0' && path[pos] <= '9' {
				pos++
			}
			if pos == start {
				return nil, &jsonPathError{path}
			}
			idx, err := strconv.ParseInt(path[start:pos], 10, 64)
			if err != nil {
				return nil, &jsonPathError{path}
			}
			if neg {
				return nil, &jsonPathError{path}
			}
			if pos >= len(path) || path[pos] != ']' {
				return nil, &jsonPathError{path}
			}
			pos++
			out = append(out, jPathElement{kind: jPathIndex, idx: idx})
		default:
			return nil, &jsonPathError{path}
		}
	}
	return out, nil
}

// jsonGetPath extracts the value at path (nil when missing).
func jsonGetPath(n *jNode, elems []jPathElement) *jNode {
	cur := n
	for _, e := range elems {
		if cur == nil {
			return nil
		}
		switch e.kind {
		case jPathKey:
			if cur.kind != jObject {
				return nil
			}
			idx := -1
			for i := range cur.keys {
				if cur.keys[i].decoded == e.key {
					idx = i
					break
				}
			}
			if idx < 0 {
				return nil
			}
			cur = cur.vals[idx]
		case jPathIndex:
			if cur.kind != jArray {
				return nil
			}
			if e.idx < 0 || e.idx >= int64(len(cur.vals)) {
				return nil
			}
			cur = cur.vals[e.idx]
		case jPathFromEnd:
			if cur.kind != jArray {
				return nil
			}
			i := int64(len(cur.vals)) - e.idx
			if i < 0 || i >= int64(len(cur.vals)) {
				return nil
			}
			cur = cur.vals[i]
		case jPathAppend:
			return nil
		}
	}
	return cur
}

// jsonSetPath sets (or creates) the value at path. replace=true when the
// target may be overwritten; insert semantics (skip existing targets)
// are handled by the caller. Returns (root, ok).
func jsonSetPath(root *jNode, elems []jPathElement, val *jNode) (*jNode, bool) {
	if len(elems) == 0 {
		return val, true
	}
	return jsonSetRec(root, elems, val, 0)
}

func jsonSetRec(cur *jNode, elems []jPathElement, val *jNode, depth int) (*jNode, bool) {
	e := elems[depth]
	last := depth == len(elems)-1
	switch e.kind {
	case jPathKey:
		if cur.kind != jObject {
			return cur, false
		}
		idx := -1
		for i := range cur.keys {
			if cur.keys[i].decoded == e.key {
				idx = i
				break
			}
		}
		if idx < 0 {
			if last {
				cur.keys = append(cur.keys, jKey{raw: quoteKey(e.key), decoded: e.key})
				cur.vals = append(cur.vals, val)
				return cur, true
			}
			// Create an intermediate container (array if the next step appends at 0/#,
			// object otherwise) and attach it only if the remaining path succeeds.
			next := elems[depth+1]
			var child *jNode
			if (next.kind == jPathIndex && next.idx == 0) ||
				next.kind == jPathAppend ||
				(next.kind == jPathFromEnd && next.idx == 0) {
				child = &jNode{kind: jArray}
			} else {
				child = &jNode{kind: jObject}
			}
			newChild, ok := jsonSetRec(child, elems, val, depth+1)
			if !ok {
				return cur, false
			}
			cur.keys = append(cur.keys, jKey{raw: quoteKey(e.key), decoded: e.key})
			cur.vals = append(cur.vals, newChild)
			return cur, true
		}
		child := cur.vals[idx]
		if last {
			cur.vals[idx] = val
			return cur, true
		}
		newChild, ok := jsonSetRec(child, elems, val, depth+1)
		if !ok {
			return cur, false
		}
		cur.vals[idx] = newChild
		return cur, true
	case jPathIndex:
		if cur.kind != jArray {
			return cur, false
		}
		if e.idx < 0 {
			return cur, false
		}
		if e.idx > int64(len(cur.vals)) {
			// Indices past the end (beyond append position) are no-ops;
			// idx == len appends.
			return cur, false
		}
		if e.idx == int64(len(cur.vals)) {
			if last {
				cur.vals = append(cur.vals, val)
				return cur, true
			}
			next := elems[depth+1]
			var child *jNode
			if (next.kind == jPathIndex && next.idx == 0) ||
				next.kind == jPathAppend ||
				(next.kind == jPathFromEnd && next.idx == 0) {
				child = &jNode{kind: jArray}
			} else {
				child = &jNode{kind: jObject}
			}
			newChild, ok := jsonSetRec(child, elems, val, depth+1)
			if !ok {
				return cur, false
			}
			cur.vals = append(cur.vals, newChild)
			return cur, true
		}
		child := cur.vals[e.idx]
		if last {
			cur.vals[e.idx] = val
			return cur, true
		}
		newChild, ok := jsonSetRec(child, elems, val, depth+1)
		if !ok {
			return cur, false
		}
		cur.vals[e.idx] = newChild
		return cur, true
	case jPathFromEnd:
		if cur.kind != jArray {
			return cur, false
		}
		i := int64(len(cur.vals)) - e.idx
		if i == int64(len(cur.vals)) {
			if last {
				cur.vals = append(cur.vals, val)
				return cur, true
			}
			next := elems[depth+1]
			var child *jNode
			if (next.kind == jPathIndex && next.idx == 0) ||
				next.kind == jPathAppend ||
				(next.kind == jPathFromEnd && next.idx == 0) {
				child = &jNode{kind: jArray}
			} else {
				child = &jNode{kind: jObject}
			}
			newChild, ok := jsonSetRec(child, elems, val, depth+1)
			if !ok {
				return cur, false
			}
			cur.vals = append(cur.vals, newChild)
			return cur, true
		}
		if i < 0 || i >= int64(len(cur.vals)) {
			return cur, false
		}
		child := cur.vals[i]
		if last {
			cur.vals[i] = val
			return cur, true
		}
		newChild, ok := jsonSetRec(child, elems, val, depth+1)
		if !ok {
			return cur, false
		}
		cur.vals[i] = newChild
		return cur, true
	case jPathAppend:
		if cur.kind != jArray {
			return cur, false
		}
		if last {
			cur.vals = append(cur.vals, val)
			return cur, true
		}
		next := elems[depth+1]
		var child *jNode
		if (next.kind == jPathIndex && next.idx == 0) ||
			next.kind == jPathAppend ||
			(next.kind == jPathFromEnd && next.idx == 0) {
			child = &jNode{kind: jArray}
		} else {
			child = &jNode{kind: jObject}
		}
		newChild, ok := jsonSetRec(child, elems, val, depth+1)
		if !ok {
			return cur, false
		}
		cur.vals = append(cur.vals, newChild)
		return cur, true
	}
	return cur, false
}

// jsonRemovePath removes the value at path. Returns (root, ok).
func jsonRemovePath(root *jNode, elems []jPathElement) (*jNode, bool) {
	if len(elems) == 0 {
		return nil, true
	}
	return jsonRemoveRec(root, elems, 0)
}

func jsonRemoveRec(cur *jNode, elems []jPathElement, depth int) (*jNode, bool) {
	e := elems[depth]
	last := depth == len(elems)-1
	switch e.kind {
	case jPathKey:
		if cur.kind != jObject {
			return cur, false
		}
		idx := -1
		for i := range cur.keys {
			if cur.keys[i].decoded == e.key {
				idx = i
				break
			}
		}
		if idx < 0 {
			return cur, false
		}
		if last {
			cur.keys = append(cur.keys[:idx], cur.keys[idx+1:]...)
			cur.vals = append(cur.vals[:idx], cur.vals[idx+1:]...)
			return cur, true
		}
		newChild, ok := jsonRemoveRec(cur.vals[idx], elems, depth+1)
		if !ok {
			return cur, false
		}
		cur.vals[idx] = newChild
		return cur, true
	case jPathIndex:
		if cur.kind != jArray {
			return cur, false
		}
		if e.idx < 0 || e.idx >= int64(len(cur.vals)) {
			return cur, false
		}
		if last {
			cur.vals = append(cur.vals[:e.idx], cur.vals[e.idx+1:]...)
			return cur, true
		}
		newChild, ok := jsonRemoveRec(cur.vals[e.idx], elems, depth+1)
		if !ok {
			return cur, false
		}
		cur.vals[e.idx] = newChild
		return cur, true
	case jPathFromEnd:
		if cur.kind != jArray {
			return cur, false
		}
		i := int64(len(cur.vals)) - e.idx
		if i < 0 || i >= int64(len(cur.vals)) {
			return cur, false
		}
		if last {
			cur.vals = append(cur.vals[:i], cur.vals[i+1:]...)
			return cur, true
		}
		newChild, ok := jsonRemoveRec(cur.vals[i], elems, depth+1)
		if !ok {
			return cur, false
		}
		cur.vals[i] = newChild
		return cur, true
	}
	return cur, false
}

// quoteKey renders a key or string literal with JSON escaping (RFC 8259).
func quoteKey(k string) string {
	return quoteJSONString([]byte(k))
}

// ---- SQL-value conversion ---------------------------------------------

// jsonValueFromSQL converts an SQL value into a JSON node. Text values
// with the JSON subtype are embedded as parsed JSON.
func jsonValueFromSQL(v format.Value) (*jNode, error) {
	switch v.Kind {
	case format.ValueNull:
		return jNullNode(), nil
	case format.ValueInt:
		return &jNode{kind: jInt, raw: strconv.FormatInt(v.Int, 10), i: v.Int}, nil
	case format.ValueFloat:
		return &jNode{kind: jReal, raw: formatFloatShort(v.Float), f: v.Float}, nil
	case format.ValueText:
		if v.Subtype == format.JSONSubtype {
			n, err := jsonParse(string(v.Bytes))
			if err != nil {
				return nil, err
			}
			return n, nil
		}
		return &jNode{kind: jText, raw: quoteKey(string(v.Bytes)), str: string(v.Bytes)}, nil
	case format.ValueBlob:
		if jsonbValidOffset(v.Bytes) == 0 {
			if text, err := jsonbRenderText(v.Bytes); err == nil {
				return jsonParse(text)
			}
		}
		return nil, errors.New("JSON cannot hold BLOB values")
	}
	return jNullNode(), nil
}

// formatFloatShort renders a float like SQLite's json renderer
// (sqlite3_value_text: %!0.17g with the forced decimal point).
func formatFloatShort(f float64) string {
	text, _ := sqlitePrintf("%!0.17g", []format.Value{{Kind: format.ValueFloat, Float: f}})
	return text
}

// ---- public JSON functions ---------------------------------------------

// jsonNormalize implements json(X).
func jsonNormalize(args []format.Value) (format.Value, error) {
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	n, err := jsonParse(valueToText(args[0]))
	if err != nil {
		return format.Value{}, err
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(jsonRender(n)), Subtype: format.JSONSubtype}, nil
}

// jsonErrorPosition implements json_error_position(X).
func jsonErrorPosition(args []format.Value) (format.Value, error) {
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	s := valueToText(args[0])
	if _, err := jsonParse(s); err != nil {
		// Find the first error position: the parser stops where the
		// error occurred. SQLite reports the 1-based character offset
		// (jsonErrorFunc: char offset + 1).
		p := &jsonParser{s: s}
		if _, perr := p.parseValue(); perr != nil {
			pos := p.pos
			if pos > len(s) {
				pos = len(s)
			}
			return format.Value{Kind: format.ValueInt, Int: int64(jsonCharOffset(s, pos)) + 1}, nil
		}
		return format.Value{Kind: format.ValueInt, Int: int64(jsonCharOffset(s, len(s))) + 1}, nil
	}
	return format.Value{Kind: format.ValueInt, Int: 0}, nil
}

// jsonCharOffset converts a byte offset into a UTF-8 character offset.
func jsonCharOffset(s string, pos int) int {
	n := 0
	for i := 0; i < pos && i < len(s); i++ {
		if s[i]&0xc0 != 0x80 {
			n++
		}
	}
	return n
}

// jsonPretty implements json_pretty(X).
func jsonPretty(args []format.Value) (format.Value, error) {
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	n, err := jsonParse(valueToText(args[0]))
	if err != nil {
		return format.Value{}, err
	}
	var sb strings.Builder
	jsonPrettyTo(&sb, n, 0)
	out := sb.String()
	if len(args) > 1 && args[1].Kind == format.ValueText {
		out = replacePrettyIndent(out, string(args[1].Bytes))
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(out)}, nil
}

func jsonPrettyTo(sb *strings.Builder, n *jNode, indent int) {
	pad := strings.Repeat("    ", indent)
	childPad := strings.Repeat("    ", indent+1)
	switch n.kind {
	case jArray:
		if len(n.vals) == 0 {
			sb.WriteString("[]")
			return
		}
		sb.WriteString("[\n")
		for i, v := range n.vals {
			sb.WriteString(childPad)
			jsonPrettyTo(sb, v, indent+1)
			if i < len(n.vals)-1 {
				sb.WriteByte(',')
			}
			sb.WriteByte('\n')
		}
		sb.WriteString(pad)
		sb.WriteByte(']')
	case jObject:
		if len(n.keys) == 0 {
			sb.WriteString("{}")
			return
		}
		sb.WriteString("{\n")
		for i := range n.keys {
			sb.WriteString(childPad)
			sb.WriteString(n.keys[i].raw)
			sb.WriteString(": ")
			jsonPrettyTo(sb, n.vals[i], indent+1)
			if i < len(n.keys)-1 {
				sb.WriteByte(',')
			}
			sb.WriteByte('\n')
		}
		sb.WriteString(pad)
		sb.WriteByte('}')
	default:
		jsonRenderTo(sb, n)
	}
}

// jsonQuote implements json_quote(X).
func jsonQuote(args []format.Value) (format.Value, error) {
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueText, Bytes: []byte("null")}, nil
	}
	switch args[0].Kind {
	case format.ValueInt:
		return format.Value{Kind: format.ValueText, Bytes: []byte(strconv.FormatInt(args[0].Int, 10))}, nil
	case format.ValueFloat:
		return format.Value{Kind: format.ValueText, Bytes: []byte(formatFloatShort(args[0].Float))}, nil
	case format.ValueText:
		if args[0].Subtype == format.JSONSubtype {
			// A JSON-subtype value is quoted as-is (already JSON text).
			return format.Value{Kind: format.ValueText, Bytes: args[0].Bytes}, nil
		}
		return format.Value{Kind: format.ValueText, Bytes: []byte(quoteKey(string(args[0].Bytes)))}, nil
	case format.ValueBlob:
		return format.Value{}, errors.New("JSON cannot hold BLOB values")
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte("null")}, nil
}

// jsonArrayLength implements json_array_length(X[, PATH]).
func jsonArrayLength(args []format.Value) (format.Value, error) {
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	n, err := jsonParse(valueToText(args[0]))
	if err != nil {
		return format.Value{}, err
	}
	if len(args) == 2 {
		if args[1].Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		elems, err := jsonParsePath(valueToText(args[1]))
		if err != nil {
			return format.Value{}, err
		}
		n = jsonGetPath(n, elems)
		if n == nil {
			return format.Value{Kind: format.ValueNull}, nil
		}
	}
	if n.kind != jArray {
		return format.Value{Kind: format.ValueInt, Int: 0}, nil
	}
	return format.Value{Kind: format.ValueInt, Int: int64(len(n.vals))}, nil
}

// jsonExtract implements json_extract(X, PATH, ...).
func jsonExtract(args []format.Value) (format.Value, error) {
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	n, err := jsonParse(valueToText(args[0]))
	if err != nil {
		return format.Value{}, err
	}
	// JSON5 "value" mode: preserve scalar numbers as parsed.
	if len(args) == 2 {
		if args[1].Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		elems, err := jsonParsePath(valueToText(args[1]))
		if err != nil {
			return format.Value{}, err
		}
		got := jsonGetPath(n, elems)
		if got == nil {
			return format.Value{Kind: format.ValueNull}, nil
		}
		return jsonNodeToValue(got), nil
	}
	// Multiple paths: JSON array of results.
	arr := &jNode{kind: jArray}
	for i := 1; i < len(args); i++ {
		if args[i].Kind == format.ValueNull {
			arr.vals = append(arr.vals, jNullNode())
			continue
		}
		elems, err := jsonParsePath(valueToText(args[i]))
		if err != nil {
			return format.Value{}, err
		}
		got := jsonGetPath(n, elems)
		if got == nil {
			arr.vals = append(arr.vals, jNullNode())
		} else {
			arr.vals = append(arr.vals, got)
		}
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(jsonRender(arr)), Subtype: format.JSONSubtype}, nil
}

// jsonType implements json_type(X[, PATH]).
func jsonType(args []format.Value) (format.Value, error) {
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	n, err := jsonParse(valueToText(args[0]))
	if err != nil {
		return format.Value{}, err
	}
	if len(args) == 2 {
		if args[1].Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		elems, err := jsonParsePath(valueToText(args[1]))
		if err != nil {
			return format.Value{}, err
		}
		n = jsonGetPath(n, elems)
		if n == nil {
			return format.Value{Kind: format.ValueNull}, nil
		}
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(jsonTypeName(n))}, nil
}

// jsonValid implements json_valid(X[, FLAGS]).
func jsonValid(args []format.Value) (format.Value, error) {
	return jsonValidImpl(args)
}

// jsonStrictValid reports whether s is strict JSON (no JSON5).
func jsonStrictValid(s string) bool {
	sp := &jsonParser{s: s}
	sp.strict = true
	n, err := sp.parseValue()
	if err != nil {
		return false
	}
	sp.skipWS()
	if sp.pos != len(s) || n == nil {
		return false
	}
	return true
}

// jsonSet implements json_set/json_replace/json_insert.
func jsonSet(args []format.Value, replace, insert bool, fnName string) (format.Value, error) {
	if len(args)%2 == 0 {
		return format.Value{}, errors.New(fnName + "() needs an odd number of arguments")
	}
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	n, err := jsonParse(valueToText(args[0]))
	if err != nil {
		return format.Value{}, err
	}
	for i := 1; i+1 < len(args); i += 2 {
		if args[i].Kind == format.ValueNull {
			return format.Value{}, errors.New("malformed JSON path")
		}
		elems, err := jsonParsePath(valueToText(args[i]))
		if err != nil {
			return format.Value{}, err
		}
		val, err := jsonValueFromSQL(args[i+1])
		if err != nil {
			return format.Value{}, err
		}
		if insert {
			// json_insert only creates new paths.
			if jsonGetPath(n, elems) != nil {
				continue
			}
		}
		if replace {
			// json_replace only updates existing paths (including root '$').
			if jsonGetPath(n, elems) == nil {
				continue
			}
		}
		newRoot, ok := jsonSetPath(n, elems, val)
		if !ok {
			continue
		}
		n = newRoot
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(jsonRender(n)), Subtype: format.JSONSubtype}, nil
}

// jsonRemove implements json_remove(X, PATH, ...).
func jsonRemove(args []format.Value) (format.Value, error) {
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	n, err := jsonParse(valueToText(args[0]))
	if err != nil {
		return format.Value{}, err
	}
	for i := 1; i < len(args); i++ {
		if args[i].Kind == format.ValueNull {
			return format.Value{}, errors.New("malformed JSON path")
		}
		elems, err := jsonParsePath(valueToText(args[i]))
		if err != nil {
			return format.Value{}, err
		}
		newRoot, ok := jsonRemovePath(n, elems)
		if !ok {
			continue
		}
		if newRoot == nil {
			return format.Value{Kind: format.ValueNull}, nil
		}
		n = newRoot
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(jsonRender(n)), Subtype: format.JSONSubtype}, nil
}

// jsonArray implements json_array(...).
func jsonArray(args []format.Value) (format.Value, error) {
	arr := &jNode{kind: jArray}
	for _, a := range args {
		n, err := jsonValueFromSQL(a)
		if err != nil {
			return format.Value{}, err
		}
		arr.vals = append(arr.vals, n)
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(jsonRender(arr)), Subtype: format.JSONSubtype}, nil
}

// jsonObject implements json_object(...).
func jsonObject(args []format.Value) (format.Value, error) {
	if len(args)%2 != 0 {
		return format.Value{}, errors.New("json_object() requires an even number of arguments")
	}
	node := &jNode{kind: jObject}
	for i := 0; i < len(args); i += 2 {
		keyVal := args[i]
		if keyVal.Kind != format.ValueText {
			return format.Value{}, errors.New("json_object() labels must be TEXT")
		}
		key := string(keyVal.Bytes)
		val, err := jsonValueFromSQL(args[i+1])
		if err != nil {
			return format.Value{}, err
		}
		node.keys = append(node.keys, jKey{raw: quoteKey(key), decoded: key})
		node.vals = append(node.vals, val)
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(jsonRender(node)), Subtype: format.JSONSubtype}, nil
}

// jsonPatch implements json_patch(TARGET, PATCH) per RFC 7396.
func jsonPatch(args []format.Value) (format.Value, error) {
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	if args[1].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	target, err := jsonParse(valueToText(args[0]))
	if err != nil {
		return format.Value{}, err
	}
	patch, err := jsonParse(valueToText(args[1]))
	if err != nil {
		return format.Value{}, err
	}
	result := jsonPatchNode(target, patch)
	return format.Value{Kind: format.ValueText, Bytes: []byte(jsonRender(result)), Subtype: format.JSONSubtype}, nil
}

func jsonPatchNode(target, patch *jNode) *jNode {
	if patch.kind == jObject {
		if target.kind != jObject {
			target = &jNode{kind: jObject}
		}
		for i := range patch.keys {
			key := patch.keys[i].decoded
			idx := -1
			for j := range target.keys {
				if target.keys[j].decoded == key {
					idx = j
					break
				}
			}
			patchVal := patch.vals[i]
			if patchVal.kind == jNull {
				if idx >= 0 {
					target.keys = append(target.keys[:idx], target.keys[idx+1:]...)
					target.vals = append(target.vals[:idx], target.vals[idx+1:]...)
				}
				continue
			}
			if idx < 0 {
				if patchVal.kind == jObject {
					patchVal = jsonPatchNode(&jNode{kind: jObject}, patchVal)
				}
				target.keys = append(target.keys, jKey{raw: quoteKey(key), decoded: key})
				target.vals = append(target.vals, patchVal)
			} else {
				target.vals[idx] = jsonPatchNode(target.vals[idx], patchVal)
			}
		}
		return target
	}
	if patch.kind == jArray {
		if target.kind == jArray {
			return &jNode{kind: jArray, vals: append([]*jNode(nil), patch.vals...)}
		}
		return patch
	}
	return patch
}
