package exec

// JSONB binary-format support, ported from SQLite 3.53.4 json.c.
//
// A JSONB value is a BLOB whose first byte is the root node. Each node is:
//
//	[ size-code<<4 | opcode ] [ optional size bytes ] [ payload ]
//
// size-code 0..11 encodes the payload size directly in the low nibble
// (1-byte header); 12, 13, 14, 15 select 1-, 2-, 4-, and 8-byte big-endian
// payload sizes (the 8-byte form requires the top 4 bytes to be zero).
// Arrays and objects store their children (and object label/value pairs)
// contiguously in the payload.

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/format"
)

// JSONB node opcodes (must match SQLite's JSONB_* values).
const (
	jsonbNull    = 0
	jsonbTrue    = 1
	jsonbFalse   = 2
	jsonbInt     = 3
	jsonbInt5    = 4 // integer in 0x notation
	jsonbFloat   = 5
	jsonbFloat5  = 6 // float with JSON5 extensions
	jsonbText    = 7 // plain text
	jsonbTextJ   = 8 // text with JSON escapes
	jsonbText5   = 9 // text with JSON5 escapes
	jsonbTextRaw = 10
	jsonbArray   = 11
	jsonbObject  = 12
)

const jsonbMaxDepth = 1000

// jsonbTypeNames mirrors SQLite's jsonbType[] table.
var jsonbTypeNames = [...]string{
	"null", "true", "false", "integer", "integer",
	"real", "real", "text", "text", "text",
	"text", "array", "object", "", "", "",
}

// jsonbPayloadSize decodes the node header at blob[i]: it returns the
// header size n and the payload size sz.
func jsonbPayloadSize(blob []byte, i int) (n, sz int, ok bool) {
	if i >= len(blob) {
		return 0, 0, false
	}
	x := blob[i] >> 4
	switch {
	case x <= 11:
		return 1, int(x), true
	case x == 12:
		if i+1 >= len(blob) {
			return 0, 0, false
		}
		return 2, int(blob[i+1]), true
	case x == 13:
		if i+2 >= len(blob) {
			return 0, 0, false
		}
		return 3, int(blob[i+1])<<8 | int(blob[i+2]), true
	case x == 14:
		if i+4 >= len(blob) {
			return 0, 0, false
		}
		return 5, int(blob[i+1])<<24 | int(blob[i+2])<<16 | int(blob[i+3])<<8 | int(blob[i+4]), true
	default:
		if i+8 >= len(blob) || blob[i+1] != 0 || blob[i+2] != 0 || blob[i+3] != 0 || blob[i+4] != 0 {
			return 0, 0, false
		}
		return 9, int(blob[i+5])<<24 | int(blob[i+6])<<16 | int(blob[i+7])<<8 | int(blob[i+8]), true
	}
}

// jsonbNode returns the opcode and the full node extent for the node at i.
func jsonbNode(blob []byte, i int) (op byte, hdr, sz int, ok bool) {
	if i >= len(blob) {
		return 0, 0, 0, false
	}
	op = blob[i] & 0x0f
	hdr, sz, ok = jsonbPayloadSize(blob, i)
	if ok && i+hdr+sz > len(blob) {
		return op, 0, 0, false
	}
	return op, hdr, sz, ok
}

// jsonbValidOffset validates the whole blob as a JSONB value and returns
// 0 when valid, or the 1-based offset of the first problem (SQLite's
// jsonbValidityCheck convention; jsonb_error_position reports this).
func jsonbValidOffset(blob []byte) int64 {
	n, sz, ok := jsonbPayloadSize(blob, 0)
	if !ok || n+sz != len(blob) {
		return 1
	}
	return jsonbValidityCheck(blob, 0, len(blob), 1)
}

func jsonbValidityCheck(blob []byte, i, iEnd, depth int) int64 {
	if depth > jsonbMaxDepth {
		return int64(i + 1)
	}
	n, sz, ok := jsonbPayloadSize(blob, i)
	if !ok || i+n+sz != iEnd {
		return int64(i + 1)
	}
	op := blob[i] & 0x0f
	switch op {
	case jsonbNull, jsonbTrue, jsonbFalse:
		if n+sz != 1 {
			return int64(i + 1)
		}
		return 0
	case jsonbInt:
		if sz < 1 {
			return int64(i + 1)
		}
		j := i + n
		if blob[j] == '-' {
			j++
			if sz < 2 {
				return int64(i + 1)
			}
		}
		k := i + n + sz
		for j < k {
			if isAsciiDigit(blob[j]) {
				j++
			} else {
				return int64(j + 1)
			}
		}
		return 0
	case jsonbInt5:
		if sz < 3 {
			return int64(i + 1)
		}
		j := i + n
		if blob[j] == '-' {
			if sz < 4 {
				return int64(i + 1)
			}
			j++
		}
		if blob[j] != '0' {
			return int64(i + 1)
		}
		if blob[j+1] != 'x' && blob[j+1] != 'X' {
			return int64(j + 2)
		}
		j += 2
		k := i + n + sz
		for j < k {
			if isHexDigit(blob[j]) {
				j++
			} else {
				return int64(j + 1)
			}
		}
		return 0
	case jsonbFloat, jsonbFloat5:
		seen := 0 // 0 initial, 1 '.' seen, 2 'e' seen
		if sz < 2 {
			return int64(i + 1)
		}
		j := i + n
		k := j + sz
		if blob[j] == '-' {
			j++
			if sz < 3 {
				return int64(i + 1)
			}
		}
		if blob[j] == '.' {
			if op == jsonbFloat {
				return int64(j + 1)
			}
			if !isAsciiDigit(blob[j+1]) {
				return int64(j + 1)
			}
			j += 2
			seen = 1
		} else if blob[j] == '0' && op == jsonbFloat {
			if j+3 > k {
				return int64(j + 1)
			}
			if blob[j+1] != '.' && blob[j+1] != 'e' && blob[j+1] != 'E' {
				return int64(j + 1)
			}
			j++
		}
		for ; j < k; j++ {
			if isAsciiDigit(blob[j]) {
				continue
			}
			if blob[j] == '.' {
				if seen > 0 {
					return int64(j + 1)
				}
				if op == jsonbFloat && (j == k-1 || !isAsciiDigit(blob[j+1])) {
					return int64(j + 1)
				}
				seen = 1
				continue
			}
			if blob[j] == 'e' || blob[j] == 'E' {
				if seen == 2 {
					return int64(j + 1)
				}
				if j == k-1 {
					return int64(j + 1)
				}
				if blob[j+1] == '+' || blob[j+1] == '-' {
					j++
					if j == k-1 {
						return int64(j + 1)
					}
				}
				seen = 2
				continue
			}
			return int64(j + 1)
		}
		if seen == 0 {
			return int64(i + 1)
		}
		return 0
	case jsonbText:
		j := i + n
		k := j + sz
		for j < k {
			if !jsonIsOk[blob[j]] && blob[j] != '\'' {
				return int64(j + 1)
			}
			j++
		}
		return 0
	case jsonbTextJ, jsonbText5:
		j := i + n
		k := j + sz
		for j < k {
			if !jsonIsOk[blob[j]] && blob[j] != '\'' {
				if blob[j] == '"' {
					if op == jsonbTextJ {
						return int64(j + 1)
					}
				} else if blob[j] <= 0x1f {
					// Control characters in JSON5 strings are ok.
					if op == jsonbTextJ {
						return int64(j + 1)
					}
				} else if blob[j] != '\\' || j+1 >= k {
					return int64(j + 1)
				} else if strings.IndexByte("\"\\/bfnrt", blob[j+1]) >= 0 {
					j++
				} else if blob[j+1] == 'u' {
					if j+5 >= k {
						return int64(j + 1)
					}
					if !jsonIs4HexBytes(blob, j+2) {
						return int64(j + 1)
					}
					j++
				} else if op != jsonbText5 {
					return int64(j + 1)
				} else {
					c, szC := jsonUnescapeOneChar(blob, j, k)
					if c == jsonInvalidChar {
						return int64(j + 1)
					}
					j += szC - 1
				}
			}
			j++
		}
		return 0
	case jsonbTextRaw:
		return 0
	case jsonbArray:
		j := i + n
		k := j + sz
		for j < k {
			n, sz, ok := jsonbPayloadSize(blob, j)
			if !ok || j+n+sz > k {
				return int64(j + 1)
			}
			if sub := jsonbValidityCheck(blob, j, j+n+sz, depth+1); sub != 0 {
				return sub
			}
			j += n + sz
		}
		return 0
	case jsonbObject:
		cnt := 0
		j := i + n
		k := j + sz
		for j < k {
			n, sz, ok := jsonbPayloadSize(blob, j)
			if !ok || j+n+sz > k {
				return int64(j + 1)
			}
			if cnt&1 == 0 {
				x := blob[j] & 0x0f
				if x < jsonbText || x > jsonbTextRaw {
					return int64(j + 1)
				}
			}
			if sub := jsonbValidityCheck(blob, j, j+n+sz, depth+1); sub != 0 {
				return sub
			}
			cnt++
			j += n + sz
		}
		if cnt&1 != 0 {
			return int64(j + 1)
		}
		return 0
	default:
		return int64(i + 1)
	}
}

// ---- character classes (SQLite ASCII tables) ---------------------------

// jsonIsSpace is SQLite's jsonIsspace(): only ASCII space, \t, \n, \r.
func jsonIsSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// jsonIsOk lists bytes allowed verbatim in JSON string literals. JSON permits
// all bytes at or above 0x20 except quote and backslash; JSON5 also treats a
// single quote as an escape-sensitive delimiter.
var jsonIsOk = [256]bool{}

func init() {
	for c := 0; c < 256; c++ {
		jsonIsOk[c] = c >= 0x20 && c != '"' && c != '\'' && c != '\\'
	}
}

func isAsciiDigit(c byte) bool { return c >= '0' && c <= '9' }
func isAsciiAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// isId1 reports whether c can start a JSON5 bare identifier (letter or _).
func isId1(c byte) bool { return isAsciiAlpha(c) || c == '_' }

// isId2 reports whether c can continue a JSON5 bare identifier.
func isId2(c byte) bool { return isId1(c) || isAsciiDigit(c) }

// isAsciiAlnum mirrors sqlite3Isalnum (alpha|digit).
func isAsciiAlnum(c byte) bool { return isAsciiAlpha(c) || isAsciiDigit(c) }

func jsonHexToInt(h byte) int {
	switch {
	case h >= '0' && h <= '9':
		return int(h - '0')
	case h >= 'a' && h <= 'f':
		return int(h-'a') + 10
	default:
		return int(h-'A') + 10
	}
}

func jsonIs2HexBytes(z []byte, i int) bool {
	return i+1 < len(z) && isHexDigit(z[i]) && isHexDigit(z[i+1])
}

func jsonIs4HexBytes(z []byte, i int) bool {
	return jsonIs2HexBytes(z, i) && jsonIs2HexBytes(z, i+2)
}

// jsonIs4HexB mirrors jsonIs4HexB: z[i]=='u' followed by exactly 4 hex
// digits. It reports whether the escape sequence is present.
func jsonIs4HexB(z []byte, i int) bool {
	return i+1 < len(z) && z[i] == 'u' && jsonIs4HexBytes(z, i+1)
}

// json5Whitespace returns the number of bytes of JSON5 whitespace (or a
// comment) at the start of z[i:], mirroring SQLite's json5Whitespace().
func json5Whitespace(z []byte, i int) int {
	n := 0
	for {
		var c byte
		if i+n < len(z) {
			c = z[i+n]
		} else {
			return n
		}
		switch c {
		case 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x20:
			n++
			continue
		case '/':
			if i+n+2 < len(z) && z[i+n+1] == '*' && z[i+n+2] != 0 {
				j := i + n + 3
				for ; j < len(z); j++ {
					if z[j] == '/' && z[j-1] == '*' {
						break
					}
				}
				if j >= len(z) {
					return n
				}
				n = j + 1 - i
				continue
			} else if i+n+1 < len(z) && z[i+n+1] == '/' {
				j := i + n + 2
				for ; j < len(z); j++ {
					c := z[j]
					if c == '\n' || c == '\r' {
						break
					}
					if c == 0xe2 && j+2 < len(z) && z[j+1] == 0x80 &&
						(z[j+2] == 0xa8 || z[j+2] == 0xa9) {
						j += 2
						break
					}
				}
				n = j - i
				if i+n < len(z) {
					n++
				}
				continue
			}
			return n
		case 0xc2:
			if i+n+1 < len(z) && z[i+n+1] == 0xa0 {
				n += 2
				continue
			}
			return n
		case 0xe1:
			if i+n+2 < len(z) && z[i+n+1] == 0x9a && z[i+n+2] == 0x80 {
				n += 3
				continue
			}
			return n
		case 0xe2:
			if i+n+2 < len(z) && z[i+n+1] == 0x80 {
				c := z[i+n+2]
				if c >= 0x80 && (c <= 0x8a || c == 0xa8 || c == 0xa9 || c == 0xaf) {
					n += 3
					continue
				}
			} else if i+n+2 < len(z) && z[i+n+1] == 0x81 && z[i+n+2] == 0x9f {
				n += 3
				continue
			}
			return n
		case 0xe3:
			if i+n+2 < len(z) && z[i+n+1] == 0x80 && z[i+n+2] == 0x80 {
				n += 3
				continue
			}
			return n
		case 0xef:
			if i+n+2 < len(z) && z[i+n+1] == 0xbb && z[i+n+2] == 0xbf {
				n += 3
				continue
			}
			return n
		default:
			return n
		}
	}
}

// ---- text -> JSONB ------------------------------------------------------

// jsonbFromText converts JSON text (JSON5 allowed) into the byte-exact
// JSONB encoding SQLite 3.53.4 produces. It is a port of
// jsonTranslateTextToBlob().
func jsonbFromText(s string) ([]byte, error) {
	e := &jsonbEnc{z: []byte(s)}
	i, code := e.translate(0)
	if code == -1 {
		return nil, jsonParseError(s, e.err)
	}
	if i > 0 {
		for i < len(s) && jsonIsSpace(s[i]) {
			i++
		}
		if i < len(s) {
			i += json5Whitespace([]byte(s), i)
			if i < len(s) {
				return nil, jsonParseError(s, i)
			}
		}
	}
	if len(e.blob) == 0 {
		return nil, jsonParseError(s, 0)
	}
	return e.blob, nil
}

func jsonParseError(s string, at int) error {
	if at > len(s) {
		at = len(s)
	}
	return fmt.Errorf("malformed JSON at offset %d", at)
}

type jsonbEnc struct {
	z     []byte
	blob  []byte
	err   int
	depth int
	// t is the number-parse flag bitset (0x01 JSON5, 0x02 FLOAT),
	// mirroring the C translator's local `t`.
	t int
}

// jsonbAppendNode appends a node (header + optional payload).
func (e *jsonbEnc) appendNode(eType byte, szPayload int, payload []byte) {
	switch {
	case szPayload <= 11:
		e.blob = append(e.blob, eType|byte(szPayload<<4))
	case szPayload <= 0xff:
		e.blob = append(e.blob, eType|0xc0, byte(szPayload))
	case szPayload <= 0xffff:
		e.blob = append(e.blob, eType|0xd0, byte(szPayload>>8), byte(szPayload))
	default:
		e.blob = append(e.blob, eType|0xe0,
			byte(szPayload>>24), byte(szPayload>>16), byte(szPayload>>8), byte(szPayload))
	}
	e.blob = append(e.blob, payload...)
}

// jsonbChangePayloadSize rewrites the payload-size field of the node at i
// (port of jsonBlobChangePayloadSize); returns the byte delta.
func (e *jsonbEnc) changePayloadSize(i, szPayload int) int {
	a := e.blob[i]
	szType := a >> 4
	var nExtra int
	switch {
	case szType <= 11:
		nExtra = 0
	case szType == 12:
		nExtra = 1
	case szType == 13:
		nExtra = 2
	case szType == 14:
		nExtra = 4
	default:
		nExtra = 8
	}
	var nNeeded int
	switch {
	case szPayload <= 11:
		nNeeded = 0
	case szPayload <= 0xff:
		nNeeded = 1
	case szPayload <= 0xffff:
		nNeeded = 2
	default:
		nNeeded = 4
	}
	delta := nNeeded - nExtra
	if delta != 0 {
		if delta > 0 {
			e.blob = append(e.blob, make([]byte, delta)...)
			copy(e.blob[i+1+delta:], e.blob[i+1:])
		} else {
			copy(e.blob[i+1:], e.blob[i+1-delta:])
			e.blob = e.blob[:len(e.blob)+delta]
		}
	}
	switch {
	case nNeeded == 0:
		e.blob[i] = (e.blob[i] & 0x0f) | byte(szPayload<<4)
	case nNeeded == 1:
		e.blob[i] = (e.blob[i] & 0x0f) | 0xc0
		e.blob[i+1] = byte(szPayload)
	case nNeeded == 2:
		e.blob[i] = (e.blob[i] & 0x0f) | 0xd0
		e.blob[i+1] = byte(szPayload >> 8)
		e.blob[i+2] = byte(szPayload)
	default:
		e.blob[i] = (e.blob[i] & 0x0f) | 0xe0
		e.blob[i+1] = byte(szPayload >> 24)
		e.blob[i+2] = byte(szPayload >> 16)
		e.blob[i+3] = byte(szPayload >> 8)
		e.blob[i+4] = byte(szPayload)
	}
	return delta
}

// translate parses the element at index i, appending its JSONB encoding.
// Return values mirror jsonTranslateTextToBlob: (next index, 1) on
// success, or (0, 0) at end of input and (-1, -1)..(-5, -5) for the
// syntax-error / '}' / ']' / ',' / ':' markers.
func (e *jsonbEnc) translate(i int) (int, int) {
	z := e.z
	if i >= len(z) {
		return 0, 0
	}
	switch c := z[i]; {
	case c == '{':
		iThis := len(e.blob)
		e.appendNode(jsonbObject, 0, nil)
		e.depth++
		if e.depth > jsonbMaxDepth {
			e.err = i
			return -1, -1
		}
		iStart := len(e.blob)
		j := i + 1
		for ; ; j++ {
			iBlob := len(e.blob)
			x, code := e.translate(j)
			if code <= 0 {
				if code == -2 { // '}' ends the object
					j = e.err
					break
				}
				// Maybe an unquoted JSON5 key.
				j += json5Whitespace(z, j)
				op := byte(jsonbText)
				isUnquoted := j < len(z) && (isId1(z[j]) ||
					(z[j] == '\\' && jsonIs4HexB(z, j+1)))
				if isUnquoted {
					if z[j] == '\\' {
						op = jsonbTextJ
					}
					k := j + 1
					for k < len(z) && ((isId2(z[k]) && json5Whitespace(z, k) == 0) ||
						(z[k] == '\\' && jsonIs4HexB(z, k+1))) {
						if z[k] == '\\' && jsonIs4HexB(z, k+1) {
							op = jsonbTextJ
						}
						k++
					}
					if len(e.blob) != iBlob {
						return -1, -1 // failed key parse must not append
					}
					e.appendNode(op, k-j, z[j:k])
					x = k
					code = 1
				} else {
					if code != -1 {
						e.err = j
					}
					return -1, -1
				}
			}
			if code == 1 && x > 0 {
				// Key must have been encoded as a text node.
				t := e.blob[iBlob] & 0x0f
				if t < jsonbText || t > jsonbTextRaw {
					e.err = j
					return -1, -1
				}
				j = x
				if j < len(z) && z[j] == ':' {
					j++
				} else {
					if j < len(z) && jsonIsSpace(z[j]) {
						j++
						for j < len(z) && jsonIsSpace(z[j]) {
							j++
						}
						if j < len(z) && z[j] == ':' {
							j++
							goto parseObjectValue
						}
					}
					x, code = e.translate(j)
					if code != -5 {
						if code != -1 {
							e.err = j
						}
						return -1, -1
					}
					j = e.err + 1
				}
			parseObjectValue:
				x, code = e.translate(j)
				if code <= 0 {
					if code != -1 {
						e.err = j
					}
					return -1, -1
				}
				j = x
				if j < len(z) && z[j] == ',' {
					continue
				} else if j < len(z) && z[j] == '}' {
					break
				} else {
					if j < len(z) && jsonIsSpace(z[j]) {
						j++
						for j < len(z) && jsonIsSpace(z[j]) {
							j++
						}
						if j < len(z) && z[j] == ',' {
							continue
						} else if j < len(z) && z[j] == '}' {
							break
						}
					}
					x, code = e.translate(j)
					if code == -4 {
						j = e.err
						continue
					}
					if code == -2 {
						j = e.err
						break
					}
				}
				e.err = j
				return -1, -1
			}
			// x<=0 with code -1 handled above; code 0 (EOF) is an error.
			e.err = j
			return -1, -1
		}
		e.changePayloadSize(iThis, len(e.blob)-iStart)
		e.depth--
		return j + 1, 1
	case c == '[':
		iThis := len(e.blob)
		e.appendNode(jsonbArray, 0, nil)
		e.depth++
		if e.depth > jsonbMaxDepth {
			e.err = i
			return -1, -1
		}
		iStart := len(e.blob)
		j := i + 1
		for ; ; j++ {
			x, code := e.translate(j)
			if code <= 0 {
				if code == -3 { // ']' ends the array
					j = e.err
					break
				}
				if code != -1 {
					e.err = j
				}
				return -1, -1
			}
			j = x
			if j < len(z) && z[j] == ',' {
				continue
			} else if j < len(z) && z[j] == ']' {
				break
			} else {
				if j < len(z) && jsonIsSpace(z[j]) {
					j++
					for j < len(z) && jsonIsSpace(z[j]) {
						j++
					}
					if j < len(z) && z[j] == ',' {
						continue
					} else if j < len(z) && z[j] == ']' {
						break
					}
				}
				x, code = e.translate(j)
				if code == -4 {
					j = e.err
					continue
				}
				if code == -3 {
					j = e.err
					break
				}
			}
			e.err = j
			return -1, -1
		}
		e.changePayloadSize(iThis, len(e.blob)-iStart)
		e.depth--
		return j + 1, 1
	case c == '\'' || c == '"':
		cDelim := z[i]
		opcode := byte(jsonbText)
		j := i + 1
		for {
			if j < len(z) && jsonIsOk[z[j]] {
				if j+1 >= len(z) || !jsonIsOk[z[j+1]] {
					j++
				} else if j+2 >= len(z) || !jsonIsOk[z[j+2]] {
					j += 2
				} else {
					j += 3
					continue
				}
			}
			if j >= len(z) {
				e.err = j
				return -1, -1
			}
			c := z[j]
			if c == cDelim {
				break
			} else if c == '\\' {
				j++
				if j >= len(z) {
					e.err = j
					return -1, -1
				}
				c = z[j]
				if c == '"' || c == '\\' || c == '/' || c == 'b' || c == 'f' ||
					c == 'n' || c == 'r' || c == 't' ||
					(c == 'u' && jsonIs4HexBytes(z, j+1)) {
					if opcode == jsonbText {
						opcode = jsonbTextJ
					}
				} else if c == '\'' || c == 'v' || c == '\n' ||
					(c == '0' && (j+1 >= len(z) || !isAsciiDigit(z[j+1]))) ||
					(c == 0xe2 && j+2 < len(z) && z[j+1] == 0x80 &&
						(z[j+2] == 0xa8 || z[j+2] == 0xa9)) ||
					(c == 'x' && jsonIs2HexBytes(z, j+1)) {
					opcode = jsonbText5
				} else if c == '\r' {
					if j+1 < len(z) && z[j+1] == '\n' {
						j++
					}
					opcode = jsonbText5
				} else {
					e.err = j
					return -1, -1
				}
			} else if c <= 0x1f {
				if c == 0 {
					e.err = j
					return -1, -1
				}
				opcode = jsonbText5
			} else if c == '"' {
				opcode = jsonbText5
			}
			j++
		}
		e.appendNode(opcode, j-1-i, z[i+1:j])
		return j + 1, 1
	case c == 't':
		if j := i + 4; j <= len(z) && string(z[i:j]) == "true" &&
			(j >= len(z) || !isAsciiAlnum(z[j])) {
			e.blob = append(e.blob, jsonbTrue)
			return j, 1
		}
		e.err = i
		return -1, -1
	case c == 'f':
		if j := i + 5; j <= len(z) && string(z[i:j]) == "false" &&
			(j >= len(z) || !isAsciiAlnum(z[j])) {
			e.blob = append(e.blob, jsonbFalse)
			return j, 1
		}
		e.err = i
		return -1, -1
	case c == '+':
		e.t = 0
		return e.parseNumber(i)
	case c == '.':
		if i+1 < len(z) && isAsciiDigit(z[i+1]) {
			e.t = 3 // JSON5 | FLOAT
			return e.parseNumber2(i)
		}
		e.err = i
		return -1, -1
	case c == '-' || (c >= '0' && c <= '9'):
		e.t = 0
		return e.parseNumber(i)
	case c == '}':
		e.err = i
		return -2, -2
	case c == ']':
		e.err = i
		return -3, -3
	case c == ',':
		e.err = i
		return -4, -4
	case c == ':':
		e.err = i
		return -5, -5
	case c == 0:
		return 0, 0
	case c == 0x09 || c == 0x0a || c == 0x0d || c == 0x20:
		i += 1
		for i < len(z) && (z[i] == 0x09 || z[i] == 0x0a || z[i] == 0x0d || z[i] == 0x20) {
			i++
		}
		return e.translate(i)
	case c == 0x0b || c == 0x0c || c == '/' || c == 0xc2 || c == 0xe1 ||
		c == 0xe2 || c == 0xe3 || c == 0xef:
		if j := json5Whitespace(z, i); j > 0 {
			return e.translate(i + j)
		}
		e.err = i
		return -1, -1
	case c == 'n':
		if j := i + 4; j <= len(z) && string(z[i:j]) == "null" &&
			(j >= len(z) || !isAsciiAlnum(z[j])) {
			e.blob = append(e.blob, jsonbNull)
			return j, 1
		}
		// fall through to the NaN check
		fallthrough
	default:
		// NaN / Infinity / QNaN / SNan special literals.
		for _, ni := range nanInfNames {
			if c != ni.c1 && c != ni.c2 {
				continue
			}
			if len(z)-i < ni.n || !strings.EqualFold(string(z[i:i+ni.n]), ni.zMatch) {
				continue
			}
			if i+ni.n < len(z) && isAsciiAlnum(z[i+ni.n]) {
				continue
			}
			if ni.eType == jsonbFloat {
				e.appendNode(jsonbFloat, 5, []byte("9e999"))
			} else {
				e.blob = append(e.blob, jsonbNull)
			}
			return i + ni.n, 1
		}
		e.err = i
		return -1, -1
	}
}

// nanInfNames mirrors SQLite's aNanInfName[] (order matters: "inf" is
// tried before "infinity" and rejected by the alnum check when followed
// by "inity").
var nanInfNames = []struct {
	c1, c2 byte
	n      int
	eType  byte
	zMatch string
}{
	{'i', 'I', 3, jsonbFloat, "inf"},
	{'i', 'I', 8, jsonbFloat, "infinity"},
	{'n', 'N', 3, jsonbNull, "NaN"},
	{'q', 'Q', 4, jsonbNull, "QNaN"},
	{'s', 'S', 4, jsonbNull, "SNaN"},
}

// parseNumber parses a number starting at i (port of the parse_number
// label of jsonTranslateTextToBlob).
func (e *jsonbEnc) parseNumber(i int) (int, int) {
	z := e.z
	t := e.t
	c := z[i]

	if c <= '0' {
		if c == '0' {
			if i+2 < len(z) && (z[i+1] == 'x' || z[i+1] == 'X') && isHexDigit(z[i+2]) {
				t = 1
				j := i + 3
				for j < len(z) && isHexDigit(z[j]) {
					j++
				}
				return e.parseNumberFinish(i, j, t)
			} else if i+1 < len(z) && isAsciiDigit(z[i+1]) {
				e.err = i + 1
				return -1, -1
			}
		} else {
			if i+1 >= len(z) || !isAsciiDigit(z[i+1]) {
				// JSON5 allows "+Infinity"/"-Infinity" (any case, also
				// "+inf"/"-inf").
				if i+1 < len(z) && (z[i+1] == 'I' || z[i+1] == 'i') &&
					i+4 <= len(z) && strings.EqualFold(string(z[i+1:i+4]), "inf") {
					if c == '-' {
						e.appendNode(jsonbFloat, 6, []byte("-9e999"))
					} else {
						e.appendNode(jsonbFloat, 5, []byte("9e999"))
					}
					n := 4
					if i+9 <= len(z) && strings.EqualFold(string(z[i+4:i+9]), "inity") {
						n = 9
					}
					return i + n, 1
				}
				if i+1 < len(z) && z[i+1] == '.' {
					t |= 1
					e.t = t
					return e.parseNumber2(i)
				}
				e.err = i
				return -1, -1
			}
			if z[i+1] == '0' {
				if i+2 < len(z) && isAsciiDigit(z[i+2]) {
					e.err = i + 1
					return -1, -1
				} else if i+3 < len(z) && (z[i+2] == 'x' || z[i+2] == 'X') && isHexDigit(z[i+3]) {
					t |= 1
					j := i + 4
					for j < len(z) && isHexDigit(z[j]) {
						j++
					}
					return e.parseNumberFinish(i, j, t)
				}
			}
		}
	}
	return e.parseNumber2(i)
}

// parseNumber2 continues the number scan after the first digit/./sign
// (port of the parse_number_2 label).
func (e *jsonbEnc) parseNumber2(i int) (int, int) {
	z := e.z
	t := e.t
	seenE := false
	j := i + 1
	for ; j < len(z); j++ {
		c := z[j]
		if isAsciiDigit(c) {
			continue
		}
		if c == '.' {
			if t&0x02 != 0 {
				e.err = j
				return -1, -1
			}
			t |= 0x02
			continue
		}
		if c == 'e' || c == 'E' {
			if z[j-1] < '0' {
				if z[j-1] == '.' && j-2 >= i && isAsciiDigit(z[j-2]) {
					t |= 0x01
				} else {
					e.err = j
					return -1, -1
				}
			}
			if seenE {
				e.err = j
				return -1, -1
			}
			t |= 0x02
			seenE = true
			if j+1 >= len(z) {
				e.err = j
				return -1, -1
			}
			c = z[j+1]
			if c == '+' || c == '-' {
				j++
				if j+1 >= len(z) {
					e.err = j
					return -1, -1
				}
				c = z[j+1]
			}
			if c < '0' || c > '9' {
				e.err = j
				return -1, -1
			}
			continue
		}
		break
	}
	if z[j-1] < '0' {
		if z[j-1] == '.' && j-2 >= i && isAsciiDigit(z[j-2]) {
			t |= 0x01
		} else {
			e.err = j - 1
			return -1, -1
		}
	}
	return e.parseNumberFinish(i, j, t)
}

func (e *jsonbEnc) parseNumberFinish(i, j, t int) (int, int) {
	z := e.z
	start := i
	if z[i] == '+' {
		start++
	}
	e.appendNode(byte(jsonbInt+t), j-start, z[start:j])
	return j, 1
}

// ---- JSONB -> text ------------------------------------------------------

// jsonbRenderText renders the JSONB blob as JSON text (port of
// jsonTranslateBlobToText). Returns an error for malformed input.
func jsonbRenderText(blob []byte) (string, error) {
	var sb strings.Builder
	if err := jsonbRenderTextTo(&sb, blob, 0); err != nil {
		return "", err
	}
	return sb.String(), nil
}

func jsonbRenderTextTo(sb *strings.Builder, blob []byte, i int) error {
	n, sz, ok := jsonbPayloadSize(blob, i)
	if !ok || i+n+sz > len(blob) {
		return errors.New("malformed JSON")
	}
	op := blob[i] & 0x0f
	payload := blob[i+n : i+n+sz]
	switch op {
	case jsonbNull:
		sb.WriteString("null")
	case jsonbTrue:
		sb.WriteString("true")
	case jsonbFalse:
		sb.WriteString("false")
	case jsonbInt, jsonbFloat:
		if sz == 0 {
			return errors.New("malformed JSON")
		}
		sb.Write(payload)
	case jsonbInt5:
		if sz == 0 {
			return errors.New("malformed JSON")
		}
		// Hex integer -> decimal; overflow renders 9.0e999. The payload
		// is "0x..." with an optional sign; digits start at offset 2.
		k := 2
		neg := false
		if payload[0] == '-' {
			neg = true
			k++
		} else if payload[0] == '+' {
			k++
		}
		var u uint64
		overflow := false
		for ; k < len(payload); k++ {
			if !isHexDigit(payload[k]) {
				return errors.New("malformed JSON")
			}
			if u>>60 != 0 {
				overflow = true
			} else {
				u = u*16 + uint64(jsonHexToInt(payload[k]))
			}
		}
		if overflow {
			sb.WriteString("9.0e999")
		} else if neg {
			sb.WriteString("-")
			sb.WriteString(strconv.FormatUint(u, 10))
		} else {
			sb.WriteString(strconv.FormatUint(u, 10))
		}
	case jsonbFloat5:
		if sz == 0 {
			return errors.New("malformed JSON")
		}
		k := 0
		if payload[0] == '-' {
			sb.WriteByte('-')
			if len(payload) <= 1 {
				return errors.New("malformed JSON")
			}
			k = 1
		}
		if payload[k] == '.' {
			sb.WriteByte('0')
		}
		for ; k < len(payload); k++ {
			sb.WriteByte(payload[k])
			if payload[k] == '.' && (k+1 == len(payload) || !isAsciiDigit(payload[k+1])) {
				sb.WriteByte('0')
			}
		}
	case jsonbText, jsonbTextJ:
		sb.WriteByte('"')
		sb.Write(payload)
		sb.WriteByte('"')
	case jsonbText5:
		if err := jsonbRenderText5(sb, payload); err != nil {
			return err
		}
	case jsonbTextRaw:
		sb.WriteString(quoteJSONString(payload))
	case jsonbArray:
		sb.WriteByte('[')
		j := i + n
		iEnd := j + sz
		for j < iEnd {
			if err := jsonbRenderTextTo(sb, blob, j); err != nil {
				return err
			}
			j += nodeSpan(blob, j)
			if j < iEnd {
				sb.WriteByte(',')
			}
		}
		if j > iEnd {
			return errors.New("malformed JSON")
		}
		sb.WriteByte(']')
	case jsonbObject:
		x := 0
		sb.WriteByte('{')
		j := i + n
		iEnd := j + sz
		for j < iEnd {
			if err := jsonbRenderTextTo(sb, blob, j); err != nil {
				return err
			}
			j += nodeSpan(blob, j)
			if j < iEnd {
				if x&1 == 1 {
					sb.WriteByte(',')
				} else {
					sb.WriteByte(':')
				}
			}
			x++
		}
		if x&1 != 0 || j > iEnd {
			return errors.New("malformed JSON")
		}
		sb.WriteByte('}')
	default:
		return errors.New("malformed JSON")
	}
	return nil
}

// nodeSpan returns the total byte extent (header+payload) of the node at i.
func nodeSpan(blob []byte, i int) int {
	n, sz, ok := jsonbPayloadSize(blob, i)
	if !ok {
		return 1
	}
	return n + sz
}

// jsonbRenderText5 renders a TEXT5 payload (port of the JSONB_TEXT5 case
// of jsonTranslateBlobToText).
func jsonbRenderText5(sb *strings.Builder, z []byte) error {
	sb.WriteByte('"')
	sz2 := len(z)
	zIn := z
	for sz2 > 0 {
		k := 0
		for k < sz2 && (jsonIsOk[zIn[k]] || zIn[k] == '\'') {
			k++
		}
		if k > 0 {
			sb.Write(zIn[:k])
			if k >= sz2 {
				break
			}
			zIn = zIn[k:]
			sz2 -= k
		}
		if zIn[0] == '"' {
			sb.WriteString(`\"`)
			zIn = zIn[1:]
			sz2--
			continue
		}
		if zIn[0] <= 0x1f {
			appendControlChar(sb, zIn[0])
			zIn = zIn[1:]
			sz2--
			continue
		}
		if zIn[0] != '\\' || sz2 < 2 {
			return errors.New("malformed JSON")
		}
		switch zIn[1] {
		case '\'':
			sb.WriteByte('\'')
		case 'v':
			sb.WriteString(`\u000b`)
		case 'x':
			if sz2 < 4 {
				return errors.New("malformed JSON")
			}
			sb.WriteString(`\u00`)
			sb.Write(zIn[2:4])
			zIn = zIn[2:]
			sz2 -= 2
		case '0':
			sb.WriteString(`\u0000`)
		case '\r':
			if sz2 > 2 && zIn[2] == '\n' {
				zIn = zIn[1:]
				sz2--
			}
		case '\n':
			// ignored
		case 0xe2:
			if sz2 < 4 || zIn[2] != 0x80 || (zIn[3] != 0xa8 && zIn[3] != 0xa9) {
				return errors.New("malformed JSON")
			}
			zIn = zIn[2:]
			sz2 -= 2
		default:
			sb.Write(zIn[:2])
		}
		zIn = zIn[2:]
		sz2 -= 2
	}
	sb.WriteByte('"')
	return nil
}

// appendControlChar renders a control character escape (\b \t \n \f \r or
// \u00xx), mirroring jsonAppendControlChar.
func appendControlChar(sb *strings.Builder, c byte) {
	var special [32]byte
	special['\b'] = 'b'
	special['\t'] = 't'
	special['\n'] = 'n'
	special['\f'] = 'f'
	special['\r'] = 'r'
	if s := special[c]; s != 0 {
		sb.WriteByte('\\')
		sb.WriteByte(s)
		return
	}
	sb.WriteString(`\u00`)
	const hex = "0123456789abcdef"
	sb.WriteByte(hex[c>>4])
	sb.WriteByte(hex[c&0xf])
}

// quoteJSONString renders raw bytes as a JSON string literal (port of
// jsonAppendString).
func quoteJSONString(z []byte) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for _, c := range z {
		switch c {
		case '"':
			sb.WriteString(`\"`)
		case '\\':
			sb.WriteString(`\\`)
		case '\b':
			sb.WriteString(`\b`)
		case '\f':
			sb.WriteString(`\f`)
		case '\n':
			sb.WriteString(`\n`)
		case '\r':
			sb.WriteString(`\r`)
		case '\t':
			sb.WriteString(`\t`)
		default:
			if c <= 0x1f {
				sb.WriteString(`\u00`)
				const hex = "0123456789abcdef"
				sb.WriteByte(hex[c>>4])
				sb.WriteByte(hex[c&0xf])
			} else {
				sb.WriteByte(c)
			}
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

// ---- JSONB value extraction ---------------------------------------------

const jsonInvalidChar = 0x99999

// jsonUnescapeOneChar decodes the escape sequence starting at z[j] (j < k).
// Returns the code point and the number of bytes consumed (port of
// jsonUnescapeOneChar).
func jsonUnescapeOneChar(z []byte, j, k int) (int, int) {
	if k-j < 2 {
		return jsonInvalidChar, k - j
	}
	switch z[j+1] {
	case 'u':
		if k-j < 6 {
			return jsonInvalidChar, k - j
		}
		v := jsonHex4(z[j+2:])
		if v&0xfc00 == 0xd800 && k-j >= 12 && z[j+6] == '\\' && z[j+7] == 'u' &&
			(jsonHex4(z[j+8:])&0xfc00) == 0xdc00 {
			vlo := jsonHex4(z[j+8:])
			return ((v & 0x3ff) << 10) + (vlo & 0x3ff) + 0x10000, 12
		}
		return v, 6
	case 'b':
		return '\b', 2
	case 'f':
		return '\f', 2
	case 'n':
		return '\n', 2
	case 'r':
		return '\r', 2
	case 't':
		return '\t', 2
	case 'v':
		return '\v', 2
	case '0':
		if k-j > 2 && isAsciiDigit(z[j+2]) {
			return jsonInvalidChar, 2
		}
		return 0, 2
	case '\'', '"', '/', '\\':
		return int(z[j+1]), 2
	case 'x':
		if k-j < 4 {
			return jsonInvalidChar, k - j
		}
		return jsonHexToInt(z[j+2])<<4 | jsonHexToInt(z[j+3]), 4
	case 0xe2, '\r', '\n':
		nSkip := jsonBytesToBypass(z, j, k)
		if nSkip == 0 {
			return jsonInvalidChar, k - j
		}
		if nSkip == k-j {
			return 0, k - j
		}
		if z[j+nSkip] == '\\' {
			c, n := jsonUnescapeOneChar(z, j+nSkip, k)
			return c, nSkip + n
		}
		// Read one UTF-8 character.
		c, sz := utf8Decode(z[j+nSkip : k])
		return c, nSkip + sz
	default:
		return jsonInvalidChar, 2
	}
}

func jsonHex4(z []byte) int {
	return jsonHexToInt(z[0])<<12 | jsonHexToInt(z[1])<<8 |
		jsonHexToInt(z[2])<<4 | jsonHexToInt(z[3])
}

// jsonBytesToBypass counts leading line-continuation escapes (port of
// jsonBytesToBypass).
func jsonBytesToBypass(z []byte, j, k int) int {
	i := 0
	for i+1 < k-j {
		if z[j+i] != '\\' {
			return i
		}
		if z[j+i+1] == '\n' {
			i += 2
			continue
		}
		if z[j+i+1] == '\r' {
			if i+2 < k-j && z[j+i+2] == '\n' {
				i += 3
			} else {
				i += 2
			}
			continue
		}
		if z[j+i+1] == 0xe2 && i+3 < k-j && z[j+i+2] == 0x80 &&
			(z[j+i+3] == 0xa8 || z[j+i+3] == 0xa9) {
			i += 4
			continue
		}
		break
	}
	return i
}

// utf8Decode reads one UTF-8 code point (replacement char on invalid
// input), returning the code point and its byte length.
func utf8Decode(z []byte) (int, int) {
	if len(z) == 0 {
		return 0xfffd, 0
	}
	c := z[0]
	switch {
	case c < 0x80:
		return int(c), 1
	case c&0xe0 == 0xc0:
		if len(z) < 2 || z[1]&0xc0 != 0x80 {
			return 0xfffd, 1
		}
		return int(c&0x1f)<<6 | int(z[1]&0x3f), 2
	case c&0xf0 == 0xe0:
		if len(z) < 3 || z[1]&0xc0 != 0x80 || z[2]&0xc0 != 0x80 {
			return 0xfffd, 1
		}
		return int(c&0x0f)<<12 | int(z[1]&0x3f)<<6 | int(z[2]&0x3f), 3
	case c&0xf8 == 0xf0:
		if len(z) < 4 || z[1]&0xc0 != 0x80 || z[2]&0xc0 != 0x80 || z[3]&0xc0 != 0x80 {
			return 0xfffd, 1
		}
		return int(c&0x07)<<18 | int(z[1]&0x3f)<<12 | int(z[2]&0x3f)<<6 | int(z[3]&0x3f), 4
	default:
		return 0xfffd, 1
	}
}

// jsonbUnescapeText decodes a TEXTJ/TEXT5 payload into raw text (port of
// the TEXT5/TEXTJ case of jsonReturnFromBlob).
func jsonbUnescapeText(payload []byte) string {
	out := make([]byte, 0, len(payload))
	i := 0
	for i < len(payload) {
		c := payload[i]
		if c == '\\' {
			v, szEscape := jsonUnescapeOneChar(payload, i, len(payload))
			switch {
			case v <= 0x7f:
				out = append(out, byte(v))
			case v <= 0x7ff:
				out = append(out, byte(0xc0|(v>>6)), byte(0x80|(v&0x3f)))
			case v < 0x10000:
				out = append(out, byte(0xe0|(v>>12)), byte(0x80|((v>>6)&0x3f)), byte(0x80|(v&0x3f)))
			case v == jsonInvalidChar:
				// silently ignore illegal unicode
			default:
				out = append(out, byte(0xf0|(v>>18)), byte(0x80|((v>>12)&0x3f)),
					byte(0x80|((v>>6)&0x3f)), byte(0x80|(v&0x3f)))
			}
			i += szEscape
		} else {
			out = append(out, c)
			i++
		}
	}
	return string(out)
}

// jsonbNodeToValue converts the JSONB node at i into an SQL value,
// mirroring jsonReturnFromBlob: scalars become their SQL value (text
// unquoted, escapes decoded), composites become JSON text with the JSON
// subtype when modeJSON, or the raw subtree blob when modeBlob.
func jsonbNodeToValue(blob []byte, i int, modeBlob bool) (format.Value, error) {
	n, sz, ok := jsonbPayloadSize(blob, i)
	if !ok || i+n+sz > len(blob) {
		return format.Value{}, errors.New("malformed JSON")
	}
	op := blob[i] & 0x0f
	payload := blob[i+n : i+n+sz]
	switch op {
	case jsonbNull:
		if sz != 0 {
			return format.Value{}, errors.New("malformed JSON")
		}
		return format.Value{Kind: format.ValueNull}, nil
	case jsonbTrue:
		if sz != 0 {
			return format.Value{}, errors.New("malformed JSON")
		}
		return format.Value{Kind: format.ValueInt, Int: 1}, nil
	case jsonbFalse:
		if sz != 0 {
			return format.Value{}, errors.New("malformed JSON")
		}
		return format.Value{Kind: format.ValueInt, Int: 0}, nil
	case jsonbInt, jsonbInt5:
		return jsonbIntToValue(payload, op)
	case jsonbFloat, jsonbFloat5:
		if sz == 0 {
			return format.Value{}, errors.New("malformed JSON")
		}
		f, err := strconv.ParseFloat(string(payload), 64)
		if err != nil {
			return format.Value{}, errors.New("malformed JSON")
		}
		return format.Value{Kind: format.ValueFloat, Float: f}, nil
	case jsonbText, jsonbTextRaw:
		return format.Value{Kind: format.ValueText, Bytes: append([]byte(nil), payload...)}, nil
	case jsonbTextJ, jsonbText5:
		return format.Value{Kind: format.ValueText, Bytes: []byte(jsonbUnescapeText(payload))}, nil
	case jsonbArray, jsonbObject:
		if modeBlob {
			return format.Value{Kind: format.ValueBlob, Bytes: append([]byte(nil), blob[i:i+n+sz]...)}, nil
		}
		text, err := jsonbRenderText(blob[i : i+n+sz])
		if err != nil {
			return format.Value{}, err
		}
		return format.Value{Kind: format.ValueText, Bytes: []byte(text), Subtype: format.JSONSubtype}, nil
	default:
		return format.Value{}, errors.New("malformed JSON")
	}
}

// jsonbIntToValue converts an INT/INT5 payload, mirroring the INT case of
// jsonReturnFromBlob (including hex-to-float edge cases).
func jsonbIntToValue(payload []byte, op byte) (format.Value, error) {
	sz := len(payload)
	if sz == 0 {
		return format.Value{}, errors.New("malformed JSON")
	}
	bNeg := false
	start := 0
	if payload[0] == '-' {
		if sz < 2 {
			return format.Value{}, errors.New("malformed JSON")
		}
		start = 1
		bNeg = true
	}
	body := payload[start:]
	if op == jsonbInt5 {
		// Hex literal. Mirror sqlite3DecOrHexToI64: >16 significant hex
		// digits overflow (rc=2 -> double); non-hex is malformed.
		u, sig, err := parseHex(body)
		if err != nil {
			return format.Value{}, errors.New("malformed JSON")
		}
		if sig > 16 {
			f, ferr := strconv.ParseFloat(string(payload), 64)
			if ferr != nil {
				return format.Value{}, errors.New("malformed JSON")
			}
			return format.Value{Kind: format.ValueFloat, Float: f}, nil
		}
		iRes := int64(u) // bit pattern, may be negative for high-bit set
		if iRes < 0 {
			// 16 significant digits with the high bit set: positive
			// value too large for SQLite integer -> float.
			r := math.Float64frombits(u)
			if bNeg {
				r = -r
			}
			return format.Value{Kind: format.ValueFloat, Float: r}, nil
		}
		if bNeg {
			iRes = -iRes
		}
		return format.Value{Kind: format.ValueInt, Int: iRes}, nil
	}
	// Decimal.
	s := string(body)
	if s == "" {
		return format.Value{}, errors.New("malformed JSON")
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			// rc==3 (positive overflow) with '-' -> SMALLEST_INT64;
			// otherwise convert via float.
			if bNeg {
				return format.Value{Kind: format.ValueInt, Int: math.MinInt64}, nil
			}
			f, ferr := strconv.ParseFloat(string(payload), 64)
			if ferr != nil {
				return format.Value{}, errors.New("malformed JSON")
			}
			return format.Value{Kind: format.ValueFloat, Float: f}, nil
		}
		return format.Value{}, errors.New("malformed JSON")
	}
	if bNeg {
		v = -v
	}
	return format.Value{Kind: format.ValueInt, Int: v}, nil
}

// parseHex parses a 0x-prefixed hex integer (leading zeros skipped).
func parseHex(z []byte) (u uint64, sigDigits int, err error) {
	if len(z) < 2 || z[0] != '0' || (z[1] != 'x' && z[1] != 'X') {
		return 0, 0, errors.New("malformed JSON")
	}
	i := 2
	for i < len(z) && z[i] == '0' {
		i++
	}
	for ; i < len(z); i++ {
		if !isHexDigit(z[i]) {
			return 0, 0, errors.New("malformed JSON")
		}
		u = u*16 + uint64(jsonHexToInt(z[i]))
		sigDigits++
	}
	return u, sigDigits, nil
}

// jsonbArrayCount returns the number of elements in the array node at i.
func jsonbArrayCount(blob []byte, i int) int {
	n, sz, ok := jsonbPayloadSize(blob, i)
	if !ok || blob[i]&0x0f != jsonbArray {
		return 0
	}
	count := 0
	j := i + n
	iEnd := j + sz
	for j < iEnd {
		nn, ssz, ok := jsonbPayloadSize(blob, j)
		if !ok {
			return count
		}
		j += nn + ssz
		count++
	}
	return count
}

// ---- JSONB pretty printing ----------------------------------------------

// jsonbRenderPretty renders the blob with SQLite's json_pretty layout
// (2-space indent per level; port of jsonTranslateBlobToPrettyText).
func jsonbRenderPretty(blob []byte) (string, error) {
	var sb strings.Builder
	if err := jsonbPrettyTo(&sb, blob, 0, 0); err != nil {
		return "", err
	}
	return sb.String(), nil
}

func jsonbPrettyTo(sb *strings.Builder, blob []byte, i, indent int) error {
	n, sz, ok := jsonbPayloadSize(blob, i)
	if !ok || i+n+sz > len(blob) {
		return errors.New("malformed JSON")
	}
	op := blob[i] & 0x0f
	switch op {
	case jsonbArray:
		sb.WriteByte('[')
		j := i + n
		iEnd := j + sz
		if j < iEnd {
			sb.WriteByte('\n')
			indent++
			for {
				prettyIndent(sb, indent)
				if err := jsonbPrettyTo(sb, blob, j, indent); err != nil {
					return err
				}
				j += nodeSpan(blob, j)
				if j >= iEnd {
					break
				}
				sb.WriteString(",\n")
			}
			sb.WriteByte('\n')
			indent--
			prettyIndent(sb, indent)
		}
		sb.WriteByte(']')
	case jsonbObject:
		sb.WriteByte('{')
		j := i + n
		iEnd := j + sz
		if j < iEnd {
			sb.WriteByte('\n')
			indent++
			for {
				prettyIndent(sb, indent)
				if err := jsonbRenderTextTo(sb, blob, j); err != nil {
					return err
				}
				j += nodeSpan(blob, j)
				sb.WriteString(": ")
				if err := jsonbPrettyTo(sb, blob, j, indent); err != nil {
					return err
				}
				j += nodeSpan(blob, j)
				if j >= iEnd {
					break
				}
				sb.WriteString(",\n")
			}
			sb.WriteByte('\n')
			indent--
			prettyIndent(sb, indent)
		}
		sb.WriteByte('}')
	default:
		return jsonbRenderTextTo(sb, blob, i)
	}
	return nil
}

func prettyIndent(sb *strings.Builder, indent int) {
	for i := 0; i < indent; i++ {
		sb.WriteString("    ")
	}
}
