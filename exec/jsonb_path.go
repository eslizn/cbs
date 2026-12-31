package exec

// JSONB path lookup and edit operations, ported from SQLite 3.53.4
// json.c (jsonLookupStep, jsonInsertIntoBlob, jsonFunctionArgToBlob,
// jsonMergePatch). Edits splice bytes in place so that untouched nodes
// keep their exact original encoding.

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/format"
)

// jsonbPathElem is one path element (mirrors the C path grammar).
type jsonbPathElem struct {
	kind    int // 0 key, 1 index, 2 append marker '#'
	key     []byte
	rawKey  bool
	idx     int64
	fromEnd bool // $[#-N]
}

const (
	jsonbPathKey = iota
	jsonbPathIndex
	jsonbPathAppend
)

// jsonbParsePath parses a path (WITHOUT the leading '$') using the C
// grammar: .key, ."key with \escapes", [N], [#], [#-N].
func jsonbParsePath(z string) ([]jsonbPathElem, error) {
	var out []jsonbPathElem
	pos := 0
	for pos < len(z) {
		switch z[pos] {
		case '.':
			pos++
			if pos >= len(z) {
				return nil, errors.New("bad JSON path")
			}
			if z[pos] == '"' {
				pos++
				start := pos
				raw := true
				for pos < len(z) && z[pos] != '"' {
					if z[pos] == '\\' {
						raw = false
						pos++
						if pos >= len(z) {
							return nil, errors.New("bad JSON path")
						}
					}
					pos++
				}
				if pos >= len(z) {
					return nil, errors.New("bad JSON path")
				}
				key := z[start:pos]
				pos++
				out = append(out, jsonbPathElem{kind: jsonbPathKey, key: []byte(key), rawKey: raw})
			} else {
				start := pos
				for pos < len(z) && z[pos] != '.' && z[pos] != '[' {
					pos++
				}
				if pos == start {
					return nil, errors.New("bad JSON path")
				}
				out = append(out, jsonbPathElem{kind: jsonbPathKey, key: []byte(z[start:pos]), rawKey: true})
			}
		case '[':
			pos++
			if pos < len(z) && z[pos] == '#' {
				pos++
				if pos < len(z) && z[pos] == '-' && pos+1 < len(z) && isAsciiDigit(z[pos+1]) {
					pos++
					start := pos
					for pos < len(z) && isAsciiDigit(z[pos]) {
						pos++
					}
					if pos >= len(z) || z[pos] != ']' {
						return nil, errors.New("bad JSON path")
					}
					n, _ := strconv.ParseInt(z[start:pos], 10, 64)
					pos++
					out = append(out, jsonbPathElem{kind: jsonbPathIndex, idx: n, fromEnd: true})
					continue
				}
				if pos >= len(z) || z[pos] != ']' {
					return nil, errors.New("bad JSON path")
				}
				pos++
				out = append(out, jsonbPathElem{kind: jsonbPathAppend})
				continue
			}
			start := pos
			for pos < len(z) && isAsciiDigit(z[pos]) {
				pos++
			}
			if pos == start {
				return nil, errors.New("bad JSON path")
			}
			idx, _ := strconv.ParseInt(z[start:pos], 10, 64)
			if pos >= len(z) || z[pos] != ']' {
				return nil, errors.New("bad JSON path")
			}
			pos++
			out = append(out, jsonbPathElem{kind: jsonbPathIndex, idx: idx})
		default:
			return nil, errors.New("bad JSON path")
		}
	}
	return out, nil
}

// jsonbLabelEqual compares a path key against an object label, mirroring
// jsonLabelCompare: both raw -> memcmp; otherwise decode both sides.
func jsonbLabelEqual(a []byte, rawA bool, b []byte, rawB bool) bool {
	if rawA && rawB {
		return bytes.Equal(a, b)
	}
	return jsonbLabelEqualEscaped(a, rawA, b, rawB)
}

func jsonbLabelEqualEscaped(a []byte, rawA bool, b []byte, rawB bool) bool {
	for {
		var cA, cB int
		if len(a) == 0 {
			cA = 0
		} else if rawA || a[0] != '\\' {
			if a[0] < 0x80 {
				cA = int(a[0])
				a = a[1:]
			} else {
				var n int
				cA, n = utf8Decode(a)
				a = a[n:]
			}
		} else {
			var n int
			cA, n = jsonUnescapeOneChar(a, 0, len(a))
			a = a[n:]
		}
		if len(b) == 0 {
			cB = 0
		} else if rawB || b[0] != '\\' {
			if b[0] < 0x80 {
				cB = int(b[0])
				b = b[1:]
			} else {
				var n int
				cB, n = utf8Decode(b)
				b = b[n:]
			}
		} else {
			var n int
			cB, n = jsonUnescapeOneChar(b, 0, len(b))
			b = b[n:]
		}
		if cA != cB {
			return false
		}
		if cA == 0 {
			return true
		}
	}
}

// jsonbLookupResult describes the outcome of a path lookup.
type jsonbLookupResult struct {
	found    bool
	idx      int   // node index when found
	labelIdx int   // label node index when the target is an object value
	arrayIdx int64 // resolved 0-based array index when the final step is an array element
	stack    []int // container node indexes along the path (root first)

	// Append target when the path resolves to a missing object key or to
	// the end of an array (index == count, '#', '#-0'): the container to
	// append into and the byte position inside it.
	appendContainer int
	appendAt        int
	// notFoundKey reports that the failure was a missing object key
	// (appendable); notFoundIndex reports an out-of-range array index
	// (not appendable).
	notFoundKey   bool
	notFoundIndex bool
	pathError     bool
	// typeMismatch reports that a path element was applied to the wrong
	// container kind (e.g. $[0] on an object): no edit, not an append.
	typeMismatch bool
	// missingAt is the path-element index that failed to match (only for
	// notFoundKey).
	missingAt int
}

// jsonbLookup walks elems from iRoot. Mirrors jsonLookupStep.
func jsonbLookup(blob []byte, iRoot int, elems []jsonbPathElem, at int, label int, stack []int) jsonbLookupResult {
	if at == len(elems) {
		return jsonbLookupResult{found: true, idx: iRoot, labelIdx: label, stack: stack}
	}
	e := elems[at]
	n, sz, ok := jsonbPayloadSize(blob, iRoot)
	if !ok {
		return jsonbLookupResult{pathError: true}
	}
	op := blob[iRoot] & 0x0f
	switch e.kind {
	case jsonbPathKey:
		if op != jsonbObject {
			return jsonbLookupResult{typeMismatch: true}
		}
		j := iRoot + n
		iEnd := j + sz
		for j < iEnd {
			ln, lsz, ok := jsonbPayloadSize(blob, j)
			if !ok {
				return jsonbLookupResult{pathError: true}
			}
			lop := blob[j] & 0x0f
			if lop < jsonbText || lop > jsonbTextRaw {
				return jsonbLookupResult{pathError: true}
			}
			k := j + ln
			if k+lsz > iEnd {
				return jsonbLookupResult{pathError: true}
			}
			rawLabel := lop == jsonbText || lop == jsonbTextRaw
			if jsonbLabelEqual(e.key, e.rawKey, blob[k:k+lsz], rawLabel) {
				v := k + lsz
				if v >= iEnd || blob[v]&0x0f > jsonbObject {
					return jsonbLookupResult{pathError: true}
				}
				vn, vsz, ok := jsonbPayloadSize(blob, v)
				if !ok || v+vn+vsz > iEnd {
					return jsonbLookupResult{pathError: true}
				}
				return jsonbLookup(blob, v, elems, at+1, j, append(stack, iRoot))
			}
			j = k + lsz
			jn, jsz, ok := jsonbPayloadSize(blob, j)
			if !ok || j+jn+jsz > iEnd {
				return jsonbLookupResult{pathError: true}
			}
			j += jn + jsz
		}
		if j > iEnd {
			return jsonbLookupResult{pathError: true}
		}
		// Missing key: the pair would be appended at the end of iRoot.
		return jsonbLookupResult{
			notFoundKey:     true,
			appendContainer: iRoot,
			appendAt:        iEnd,
			stack:           append(stack, iRoot),
			missingAt:       at,
		}
	case jsonbPathIndex:
		if op != jsonbArray {
			return jsonbLookupResult{typeMismatch: true}
		}
		kk := e.idx
		if e.fromEnd {
			kk = int64(jsonbArrayCount(blob, iRoot)) - e.idx
			if kk < 0 {
				return jsonbLookupResult{notFoundIndex: true}
			}
		}
		resolvedIdx := kk
		j := iRoot + n
		iEnd := j + sz
		for j < iEnd {
			if kk == 0 {
				res := jsonbLookup(blob, j, elems, at+1, 0, append(stack, iRoot))
				if at+1 == len(elems) && res.found {
					res.arrayIdx = resolvedIdx
				}
				return res
			}
			kk--
			jn, jsz, ok := jsonbPayloadSize(blob, j)
			if !ok {
				return jsonbLookupResult{pathError: true}
			}
			j += jn + jsz
		}
		if j > iEnd {
			return jsonbLookupResult{pathError: true}
		}
		if kk > 0 {
			return jsonbLookupResult{notFoundIndex: true}
		}
		// kk == 0 exactly at the end: the append position.
		return jsonbLookupResult{
			appendContainer: iRoot,
			appendAt:        iEnd,
			stack:           append(stack, iRoot),
			missingAt:       at,
		}
	case jsonbPathAppend:
		if op != jsonbArray {
			return jsonbLookupResult{typeMismatch: true}
		}
		return jsonbLookupResult{
			appendContainer: iRoot,
			appendAt:        iRoot + n + sz,
			stack:           append(stack, iRoot),
			missingAt:       at,
		}
	}
	return jsonbLookupResult{pathError: true}
}

// jsonbChangePayloadSize rewrites the size field of the node at i in
// place, returning the new blob and the byte delta (port of
// jsonBlobChangePayloadSize).
func jsonbChangePayloadSize(blob []byte, i, szPayload int) ([]byte, int) {
	a := blob[i]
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
			blob = append(blob, make([]byte, delta)...)
			copy(blob[i+1+delta:], blob[i+1:])
		} else {
			copy(blob[i+1:], blob[i+1-delta:])
			blob = blob[:len(blob)+delta]
		}
	}
	switch {
	case nNeeded == 0:
		blob[i] = (blob[i] & 0x0f) | byte(szPayload<<4)
	case nNeeded == 1:
		blob[i] = (blob[i] & 0x0f) | 0xc0
		blob[i+1] = byte(szPayload)
	case nNeeded == 2:
		blob[i] = (blob[i] & 0x0f) | 0xd0
		blob[i+1] = byte(szPayload >> 8)
		blob[i+2] = byte(szPayload)
	default:
		blob[i] = (blob[i] & 0x0f) | 0xe0
		blob[i+1] = byte(szPayload >> 24)
		blob[i+2] = byte(szPayload >> 16)
		blob[i+3] = byte(szPayload >> 8)
		blob[i+4] = byte(szPayload)
	}
	return blob, delta
}

// jsonbSplice replaces blob[at:at+delLen] with ins and fixes the payload
// sizes of the containers in fixups (innermost first). Container
// positions are relative to the ORIGINAL blob; each container's header
// lies before the edit point, so positions stay valid as bytes shift.
func jsonbSplice(blob []byte, at, delLen int, ins []byte, fixups []int) []byte {
	out := make([]byte, 0, len(blob)-delLen+len(ins)+8)
	out = append(out, blob[:at]...)
	out = append(out, ins...)
	out = append(out, blob[at+delLen:]...)
	delta := len(ins) - delLen
	for i := len(fixups) - 1; i >= 0; i-- {
		c := fixups[i]
		if c >= len(out) {
			continue
		}
		// The size field may be stale (larger than the current extent);
		// that is exactly what the fixup corrects, so no bounds check.
		n, sz, ok := jsonbPayloadSize(out, c)
		if !ok {
			continue
		}
		_ = n
		var d int
		out, d = jsonbChangePayloadSize(out, c, sz+delta)
		delta += d
	}
	return out
}

// jsonbValueToNode converts an SQL value into a JSONB node blob (port of
// jsonFunctionArgToBlob).
func jsonbValueToNode(v format.Value) ([]byte, error) {
	switch v.Kind {
	case format.ValueNull:
		return []byte{jsonbNull}, nil
	case format.ValueInt:
		s := strconv.FormatInt(v.Int, 10)
		return jsonbAppendNodeBytes(jsonbInt, len(s), []byte(s)), nil
	case format.ValueFloat:
		if math.IsNaN(v.Float) {
			return []byte{jsonbNull}, nil
		}
		text, _ := sqlitePrintf("%!0.17g", []format.Value{v})
		if strings.HasPrefix(text, "Inf") {
			return jsonbAppendNodeBytes(jsonbFloat, 5, []byte("9e999")), nil
		}
		if strings.HasPrefix(text, "-Inf") {
			return jsonbAppendNodeBytes(jsonbFloat, 6, []byte("-9e999")), nil
		}
		return jsonbAppendNodeBytes(jsonbFloat, len(text), []byte(text)), nil
	case format.ValueText:
		if v.Subtype == format.JSONSubtype {
			return jsonbFromText(string(v.Bytes))
		}
		return jsonbAppendNodeBytes(jsonbTextRaw, len(v.Bytes), v.Bytes), nil
	case format.ValueBlob:
		if jsonbValidOffset(v.Bytes) == 0 {
			return append([]byte(nil), v.Bytes...), nil
		}
		return nil, errors.New("JSON cannot hold BLOB values")
	}
	return []byte{jsonbNull}, nil
}

// jsonbAppendNodeBytes builds a single node (header + payload).
func jsonbAppendNodeBytes(eType byte, szPayload int, payload []byte) []byte {
	out := make([]byte, 0, szPayload+5)
	switch {
	case szPayload <= 11:
		out = append(out, eType|byte(szPayload<<4))
	case szPayload <= 0xff:
		out = append(out, eType|0xc0, byte(szPayload))
	case szPayload <= 0xffff:
		out = append(out, eType|0xd0, byte(szPayload>>8), byte(szPayload))
	default:
		out = append(out, eType|0xe0,
			byte(szPayload>>24), byte(szPayload>>16), byte(szPayload>>8), byte(szPayload))
	}
	return append(out, payload...)
}

// jsonbLabelNode encodes a label node for insertion (TEXTRAW for raw
// keys, TEXT5 for keys with escapes — mirroring jsonLookupStep).
func jsonbLabelNode(e jsonbPathElem) []byte {
	op := byte(jsonbTextRaw)
	if !e.rawKey {
		op = jsonbText5
	}
	return jsonbAppendNodeBytes(op, len(e.key), e.key)
}

// jsonbBuildSubstructure builds the bytes to insert for the remaining
// path elements starting at elems[at], wrapping value (port of
// jsonCreateEditSubstructure). ok is false when a nested array index is
// non-zero (cannot synthesize sparse arrays).
func jsonbBuildSubstructure(elems []jsonbPathElem, at int, value []byte) ([]byte, bool, error) {
	if at == len(elems) {
		return value, true, nil
	}
	e := elems[at]
	inner, ok, err := jsonbBuildSubstructure(elems, at+1, value)
	if err != nil || !ok {
		return nil, false, err
	}
	switch e.kind {
	case jsonbPathKey:
		label := jsonbLabelNode(e)
		payload := make([]byte, 0, len(label)+len(inner))
		payload = append(payload, label...)
		payload = append(payload, inner...)
		return jsonbAppendNodeBytes(jsonbObject, len(payload), payload), true, nil
	case jsonbPathAppend:
		return jsonbAppendNodeBytes(jsonbArray, len(inner), inner), true, nil
	default:
		if e.idx == 0 {
			return jsonbAppendNodeBytes(jsonbArray, len(inner), inner), true, nil
		}
		return nil, false, nil
	}
}

// jsonbEditModes mirror JEDIT_*.
const (
	jsonbEditSet         = 0 // jsonb_set: insert or overwrite
	jsonbEditReplace     = 1 // jsonb_replace: overwrite only
	jsonbEditInsert      = 2 // jsonb_insert: insert only
	jsonbEditRemove      = 3 // jsonb_remove
	jsonbEditArrayInsert = 4 // jsonb_array_insert: insert before array element
)

func notArrayElementErr(path string) error {
	return fmt.Errorf("not an array element: '%s'", strings.ReplaceAll(path, "'", "''"))
}

// jsonbEdit applies one path/value edit (port of the edit paths of
// jsonLookupStep + jsonInsertIntoBlob).
func jsonbEdit(blob []byte, path string, value []byte, mode int) ([]byte, error) {
	// Path must start with '$'.
	if len(path) == 0 || path[0] != '$' {
		return nil, fmt.Errorf("bad JSON path: '%s'", path)
	}
	elems, err := jsonbParsePath(path[1:])
	if err != nil {
		return nil, fmt.Errorf("bad JSON path: '%s'", path)
	}
	if len(elems) == 0 {
		// "$": whole-document replace for set/replace; error for array_insert; no-op otherwise.
		if mode == jsonbEditSet || mode == jsonbEditReplace {
			return append([]byte(nil), value...), nil
		}
		if mode == jsonbEditArrayInsert {
			return nil, notArrayElementErr(path)
		}
		return blob, nil
	}
	r := jsonbLookup(blob, 0, elems, 0, 0, nil)
	if r.pathError {
		return nil, errors.New("malformed JSON")
	}
	if !r.found {
		if r.notFoundIndex || r.typeMismatch {
			return blob, nil // no edit
		}
		if mode == jsonbEditRemove || mode == jsonbEditReplace {
			return blob, nil
		}
		if mode == jsonbEditArrayInsert && elems[len(elems)-1].kind == jsonbPathKey {
			return nil, notArrayElementErr(path)
		}
		// Append at the container end.
		var ins []byte
		if r.notFoundKey {
			// Object: [label of the missing key][substructure of the
			// remaining tail].
			label := jsonbLabelNode(elems[r.missingAt])
			inner, ok, err := jsonbBuildSubstructure(elems, r.missingAt+1, value)
			if err != nil {
				return nil, err
			}
			if !ok {
				return blob, nil
			}
			ins = make([]byte, 0, len(label)+len(inner))
			ins = append(ins, label...)
			ins = append(ins, inner...)
		} else {
			// Array end: build only the remaining tail after the append element.
			sub, ok, err := jsonbBuildSubstructure(elems, r.missingAt+1, value)
			if err != nil {
				return nil, err
			}
			if !ok {
				return blob, nil
			}
			ins = sub
		}
		return jsonbSplice(blob, r.appendAt, 0, ins, r.stack), nil
	}
	// Found: apply the edit at r.idx.
	switch mode {
	case jsonbEditSet, jsonbEditReplace:
		_, n, sz, ok := jsonbNode(blob, r.idx)
		if !ok {
			return nil, errors.New("malformed JSON")
		}
		return jsonbSplice(blob, r.idx, n+sz, value, r.stack), nil
	case jsonbEditInsert:
		return blob, nil // exists: no-op
	case jsonbEditArrayInsert:
		if r.labelIdx > 0 || elems[len(elems)-1].kind == jsonbPathKey {
			return nil, notArrayElementErr(path)
		}
		return jsonbSplice(blob, r.idx, 0, value, r.stack), nil
	case jsonbEditRemove:
		start := r.idx
		end := r.idx + nodeSpan(blob, r.idx)
		if r.labelIdx > 0 {
			start = r.labelIdx
		}
		return jsonbSplice(blob, start, end-start, nil, r.stack), nil
	}
	return blob, nil
}

// jsonbEdits applies a sequence of (path, value) edits (port of
// jsonInsertIntoBlob's loop).
func jsonbEdits(blob []byte, mode int, args []format.Value) ([]byte, error) {
	cur := blob
	for i := 1; i+1 < len(args); i += 2 {
		if args[i].Kind == format.ValueNull {
			continue
		}
		path := string(args[i].Bytes)
		v, err := jsonbValueToNode(args[i+1])
		if err != nil {
			return nil, err
		}
		cur, err = jsonbEdit(cur, path, v, mode)
		if err != nil {
			return nil, err
		}
	}
	return cur, nil
}

// jsonbRemoveEdits applies a sequence of remove paths (port of
// jsonRemoveFunc). A "$" path returns NULL (signaled by ok=false).
func jsonbRemoveEdits(blob []byte, paths []string) ([]byte, bool, error) {
	cur := blob
	for _, path := range paths {
		if len(path) == 0 || path[0] != '$' {
			return nil, false, fmt.Errorf("bad JSON path: '%s'", path)
		}
		if len(path) == 1 {
			return nil, false, nil // json_remove(j, '$') returns NULL
		}
		elems, err := jsonbParsePath(path[1:])
		if err != nil {
			return nil, false, fmt.Errorf("bad JSON path: '%s'", path)
		}
		r := jsonbLookup(cur, 0, elems, 0, 0, nil)
		if r.pathError {
			return nil, false, errors.New("malformed JSON")
		}
		if !r.found {
			continue // no-op
		}
		start := r.idx
		end := r.idx + nodeSpan(cur, r.idx)
		if r.labelIdx > 0 {
			start = r.labelIdx
		}
		cur = jsonbSplice(cur, start, end-start, nil, r.stack)
	}
	return cur, true, nil
}

// jsonbExtractValues extracts path results: found nodes are returned as
// (nodeBytes, ok) — scalars as their raw node bytes, composites as their
// subtree bytes; missing paths yield ok=false.
func jsonbExtractNodes(blob []byte, path string) ([]byte, bool, error) {
	if len(path) == 0 || path[0] != '$' {
		return nil, false, fmt.Errorf("bad JSON path: '%s'", path)
	}
	elems, err := jsonbParsePath(path[1:])
	if err != nil {
		return nil, false, fmt.Errorf("bad JSON path: '%s'", path)
	}
	r := jsonbLookup(blob, 0, elems, 0, 0, nil)
	if r.pathError {
		return nil, false, errors.New("malformed JSON")
	}
	if !r.found {
		return nil, false, nil
	}
	_, n, sz, ok := jsonbNode(blob, r.idx)
	if !ok {
		return nil, false, errors.New("malformed JSON")
	}
	return append([]byte(nil), blob[r.idx:r.idx+n+sz]...), true, nil
}

// jsonbMergePatch applies an RFC 7396 merge patch on JSONB blobs (port
// of jsonMergePatch). Returns the new target blob.
//
// The target's payload-size fields are left stale during the edits and
// fixed bottom-up: each level tracks the running byte delta and, at the
// end, rewrites its own size field as (stale size + delta) — exactly the
// C's pParse->delta + jsonAfterEditSizeAdjust scheme. Untouched pairs
// keep their exact original bytes.
func jsonbMergePatch(target []byte, iTarget int, patch []byte, iPatch int, depth int) ([]byte, error) {
	if depth > jsonbMaxDepth {
		return nil, errors.New("JSON nested too deep")
	}
	_, psz, ok := jsonbPayloadSize(patch, iPatch)
	if !ok || iPatch+psz > len(patch) {
		return nil, errors.New("malformed JSON")
	}
	pOp := patch[iPatch] & 0x0f
	if pOp != jsonbObject {
		// Patch is not an object: replace the target node with the
		// patch's node bytes verbatim (algorithm line 02-03).
		_, tn, tsz, ok := jsonbNode(target, iTarget)
		if !ok {
			return nil, errors.New("malformed JSON")
		}
		_, nn, ssz, ok := jsonbNode(patch, iPatch)
		if !ok {
			return nil, errors.New("malformed JSON")
		}
		return jsonbSplice(target, iTarget, tn+tsz, patch[iPatch:iPatch+nn+ssz], nil), nil
	}
	delta := 0
	tOp := target[iTarget] & 0x0f
	if tOp != jsonbObject {
		// Target is not an object: clear its payload, keep the header
		// size nibble (stale), set the opcode to OBJECT (line 05-06).
		_, tn, tsz, ok := jsonbNode(target, iTarget)
		if !ok {
			return nil, errors.New("malformed JSON")
		}
		target = jsonbSplice(target, iTarget+tn, tsz, nil, nil)
		target[iTarget] = (target[iTarget] & 0xf0) | jsonbObject
		delta -= tsz
	}
	tRoot := iTarget
	tRootN, tRootSz, ok := jsonbPayloadSize(target, tRoot)
	if !ok {
		return nil, errors.New("malformed JSON")
	}
	tStart0 := tRoot + tRootN
	tEnd0 := tStart0 + tRootSz

	pn, _, ok := jsonbPayloadSize(patch, iPatch)
	if !ok {
		return nil, errors.New("malformed JSON")
	}
	pCur := iPatch + pn
	pEnd := pCur + psz

	for pCur < pEnd {
		// Patch label node.
		pln, plsz, ok := jsonbPayloadSize(patch, pCur)
		if !ok || pCur+pln+plsz >= pEnd {
			return nil, errors.New("malformed JSON")
		}
		lop := patch[pCur] & 0x0f
		if lop < jsonbText || lop > jsonbTextRaw {
			return nil, errors.New("malformed JSON")
		}
		labelStart := pCur
		pLabel := pCur + pln
		pv := pLabel + plsz
		pvn, pvsz, ok := jsonbPayloadSize(patch, pv)
		if !ok || pv+pvn+pvsz > pEnd {
			return nil, errors.New("malformed JSON")
		}
		pValueEnd := pv + pvn + pvsz
		pCur = pValueEnd

		rawPLabel := lop == jsonbText || lop == jsonbTextRaw

		// Find a matching label in the target object. tEnd is the stale
		// payload end plus the running delta.
		tCur := tStart0
		tEndCur := tEnd0 + delta
		match := false
		var tLabel, tValue, tValueEndAt int
		for tCur < tEndCur {
			tln, tlsz, ok := jsonbPayloadSize(target, tCur)
			if !ok || target[tCur]&0x0f < jsonbText || target[tCur]&0x0f > jsonbTextRaw {
				return nil, errors.New("malformed JSON")
			}
			tl := tCur + tln
			if tl+tlsz >= tEndCur {
				return nil, errors.New("malformed JSON")
			}
			tv := tl + tlsz
			tvn, tvsz, ok := jsonbPayloadSize(target, tv)
			if !ok || tv+tvn+tvsz > tEndCur {
				return nil, errors.New("malformed JSON")
			}
			rawTLabel := target[tCur]&0x0f == jsonbText || target[tCur]&0x0f == jsonbTextRaw
			if jsonbLabelEqual(patch[pLabel:pLabel+plsz], rawPLabel, target[tl:tl+tlsz], rawTLabel) {
				match = true
				tLabel = tCur
				tValue = tv
				tValueEndAt = tv + tvn + tvsz
				break
			}
			tCur = tv + tvn + tvsz
		}
		pvOp := patch[pv] & 0x0f
		if match {
			if pvOp == jsonbNull {
				// Delete the whole pair (line 09-10).
				target = jsonbSplice(target, tLabel, tValueEndAt-tLabel, nil, nil)
				delta -= tValueEndAt - tLabel
			} else {
				// Recurse into the target value (line 12).
				before := len(target)
				var err error
				target, err = jsonbMergePatch(target, tValue, patch, pv, depth+1)
				if err != nil {
					return nil, err
				}
				delta += len(target) - before
			}
		} else if pvOp > jsonbNull {
			// Append the patch pair (lines 13-17).
			at := tEnd0 + delta
			if pvOp == jsonbObject {
				ins := append([]byte(nil), patch[labelStart:pLabel]...)
				ins = append(ins, patch[pLabel:pLabel+plsz]...)
				ins = append(ins, jsonbObject)
				target = jsonbSplice(target, at, 0, ins, nil)
				delta += len(ins)
				// Recurse into the fresh empty-object node.
				fresh := at + len(ins) - 1
				before := len(target)
				var err error
				target, err = jsonbMergePatch(target, fresh, patch, pv, depth+1)
				if err != nil {
					return nil, err
				}
				delta += len(target) - before
			} else {
				ins := append([]byte(nil), patch[labelStart:pValueEnd]...)
				target = jsonbSplice(target, at, 0, ins, nil)
				delta += len(ins)
			}
		}
	}
	// Fix the target object's payload size by the running delta
	// (jsonAfterEditSizeAdjust): stale size + delta. The stale size may
	// exceed the current extent, so read it without bounds checks.
	if delta != 0 && tRoot < len(target) {
		_, sz, ok := jsonbPayloadSize(target, tRoot)
		if ok {
			target, _ = jsonbChangePayloadSize(target, tRoot, sz+delta)
		}
	}
	return target, nil
}
