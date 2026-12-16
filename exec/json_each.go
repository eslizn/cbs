package exec

// json_each / json_tree / jsonb_each / jsonb_tree — the JSON
// table-valued functions (SQLite 3.53.4 eponymous virtual tables).
//
// json_each(X[, PATH]) iterates the direct children of the value at PATH
// (one row per object member / array element; a scalar yields one row
// with a NULL key). json_tree(X[, PATH]) walks the whole subtree in
// pre-order, starting at PATH. The jsonb_* variants return composite
// values as JSONB blobs instead of JSON text.
//
// Row layout: key, value, type, atom, id, parent, fullkey, path.

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/vtab"
)

// jsonEachModule implements the four table-valued functions.
type jsonEachModule struct {
	tree bool // json_tree vs json_each
	blob bool // jsonb_*: composite values as blobs
}

func (m *jsonEachModule) Schema() *vtab.Schema {
	return &vtab.Schema{
		Names:    []string{"key", "value", "type", "atom", "id", "parent", "fullkey", "path"},
		Affinity: []string{"", "", "", "", "INTEGER", "INTEGER", "", ""},
	}
}

func init() {
	vtab.TableFuncs["json_each"] = &jsonEachModule{}
	vtab.TableFuncs["json_tree"] = &jsonEachModule{tree: true}
	vtab.TableFuncs["jsonb_each"] = &jsonEachModule{blob: true}
	vtab.TableFuncs["jsonb_tree"] = &jsonEachModule{tree: true, blob: true}
}

func (m *jsonEachModule) OpenFunc(ctx context.Context, args []format.Value) (vtab.Cursor, error) {
	if len(args) == 0 || args[0].Kind == format.ValueNull {
		return &jsonEachCursor{}, nil // zero rows
	}
	blob, ok, err := jsonbArgBlob(args[0])
	if err != nil {
		return nil, err
	}
	if !ok {
		return &jsonEachCursor{}, nil
	}
	if jsonbValidOffset(blob) != 0 {
		return nil, errors.New("malformed JSON")
	}
	rootPath := "$"
	var elems []jsonbPathElem
	if len(args) >= 2 {
		if args[1].Kind == format.ValueNull {
			return &jsonEachCursor{}, nil // zero rows
		}
		rootPath = valueToText(args[1])
	}
	root := 0
	if rootPath != "$" {
		if len(rootPath) == 0 || rootPath[0] != '$' {
			return nil, fmt.Errorf("bad JSON path: '%s'", rootPath)
		}
		elems, err = jsonbParsePath(rootPath[1:])
		if err != nil {
			return nil, fmt.Errorf("bad JSON path: '%s'", rootPath)
		}
		r := jsonbLookup(blob, 0, elems, 0, 0, nil)
		if r.pathError {
			return nil, errors.New("malformed JSON")
		}
		if !r.found {
			return &jsonEachCursor{}, nil // zero rows
		}
		root = r.idx
	}

	cur := &jsonEachCursor{blob: blob, blobMode: m.blob, rootPath: rootPath, root: root}
	if m.tree {
		rootKey, rootParent := jsonTreeRootKeyAndParent(rootPath, elems)
		cur.rows = cur.walkTree(root, int64(root), rootPath, rootParent, -1, rootKey)
	} else {
		cur.rows = cur.walkEach(root, rootPath)
	}
	return cur, nil
}

// jsonEachCursor materializes all rows at open time (the inputs are
// in-memory values) and serves them with rowid = row index.
type jsonEachCursor struct {
	blob     []byte
	blobMode bool
	rootPath string
	root     int
	rows     []jsonEachRow
	idx      int
}

type jsonEachRow struct {
	key     format.Value
	value   format.Value
	typ     string
	atom    format.Value
	id      int64
	parent  format.Value
	fullkey string
	path    string
}

func (c *jsonEachCursor) Next(ctx context.Context) (*vtab.Row, error) {
	if c.idx >= len(c.rows) {
		return nil, nil
	}
	r := c.rows[c.idx]
	c.idx++
	return &vtab.Row{
		RowID: int64(c.idx - 1),
		Values: []format.Value{
			r.key, r.value, {Kind: format.ValueText, Bytes: []byte(r.typ)}, r.atom,
			{Kind: format.ValueInt, Int: r.id}, r.parent,
			{Kind: format.ValueText, Bytes: []byte(r.fullkey)},
			{Kind: format.ValueText, Bytes: []byte(r.path)},
		},
	}, nil
}

func (c *jsonEachCursor) Close(ctx context.Context) error { return nil }

// walkEach builds the json_each rows for the children of the node at
// root (or a single row for a scalar).
func (c *jsonEachCursor) walkEach(root int, rootPath string) []jsonEachRow {
	op, n, sz, ok := jsonbNode(c.blob, root)
	if !ok {
		return nil
	}
	switch op {
	case jsonbObject:
		var rows []jsonEachRow
		j := root + n
		iEnd := j + sz
		for j < iEnd {
			ln, lsz, ok := jsonbPayloadSize(c.blob, j)
			if !ok {
				return rows
			}
			label := j + ln
			v := label + lsz
			vn, vsz, ok := jsonbPayloadSize(c.blob, v)
			if !ok {
				return rows
			}
			key, err := jsonbNodeToValue(c.blob, j, false)
			if err != nil {
				return rows
			}
			rows = append(rows, c.valueRow(key, v, int64(j),
				rootPath+jsonbPathName(c.blob, j), rootPath, false))
			j = v + vn + vsz
		}
		return rows
	case jsonbArray:
		var rows []jsonEachRow
		j := root + n
		iEnd := j + sz
		idx := int64(0)
		for j < iEnd {
			rows = append(rows, c.valueRow(
				format.Value{Kind: format.ValueInt, Int: idx},
				j, int64(j), fmt.Sprintf("%s[%d]", rootPath, idx), rootPath, true))
			idx++
			j += nodeSpan(c.blob, j)
		}
		return rows
	default:
		// Scalar root: a single row with a NULL key.
		val, err := jsonbNodeToValue(c.blob, root, c.blobMode)
		if err != nil {
			return nil
		}
		atom := format.Value{Kind: format.ValueNull}
		if op < jsonbArray {
			atom = val
		}
		return []jsonEachRow{{
			key:     format.Value{Kind: format.ValueNull},
			value:   val,
			typ:     jsonbTypeNames[op],
			atom:    atom,
			id:      int64(root),
			parent:  format.Value{Kind: format.ValueNull},
			fullkey: rootPath,
			path:    rootPath,
		}}
	}
}

// valueRow builds one child row (json_each) or is reused by the tree
// walker via walkTree.
func (c *jsonEachCursor) valueRow(key format.Value, valueIdx int, id int64, fullkey, path string, arrayElem bool) jsonEachRow {
	op, _, _, ok := jsonbNode(c.blob, valueIdx)
	if !ok {
		op = 0
	}
	val, err := jsonbNodeToValue(c.blob, valueIdx, c.blobMode)
	if err != nil {
		val = format.Value{Kind: format.ValueNull}
	}
	atom := format.Value{Kind: format.ValueNull}
	if op < jsonbArray {
		atom = val
	}
	return jsonEachRow{
		key:     key,
		value:   val,
		typ:     jsonbTypeNames[op],
		atom:    atom,
		id:      id,
		parent:  format.Value{Kind: format.ValueNull},
		fullkey: fullkey,
		path:    path,
	}
}

// walkTree builds the json_tree rows in pre-order starting at the node
// at position node whose row id is id. fullkey is the document-root path
// of the current node; path is the parent's fullkey. parentID is the
// parent row's id (-1 for the root row).
func (c *jsonEachCursor) walkTree(node int, id int64, fullkey, path string, parentID int64, key format.Value) []jsonEachRow {
	op, n, sz, ok := jsonbNode(c.blob, node)
	if !ok {
		return nil
	}
	var rows []jsonEachRow
	val, err := jsonbNodeToValue(c.blob, node, c.blobMode)
	if err != nil {
		val = format.Value{Kind: format.ValueNull}
	}
	atom := format.Value{Kind: format.ValueNull}
	if op < jsonbArray {
		atom = val
	}
	parent := format.Value{Kind: format.ValueNull}
	if parentID >= 0 {
		parent = format.Value{Kind: format.ValueInt, Int: parentID}
	}
	rows = append(rows, jsonEachRow{
		key:     key,
		value:   val,
		typ:     jsonbTypeNames[op],
		atom:    atom,
		id:      id,
		parent:  parent,
		fullkey: fullkey,
		path:    path,
	})
	switch op {
	case jsonbObject:
		j := node + n
		iEnd := j + sz
		for j < iEnd {
			ln, lsz, ok := jsonbPayloadSize(c.blob, j)
			if !ok {
				return rows
			}
			label := j + ln
			v := label + lsz
			key, err := jsonbNodeToValue(c.blob, j, false)
			if err != nil {
				return rows
			}
			childPath := fullkey + jsonbPathName(c.blob, j)
			rows = append(rows, c.walkTree(v, int64(j), childPath, fullkey, id, key)...)
			j = v + nodeSpan(c.blob, v)
		}
	case jsonbArray:
		j := node + n
		iEnd := j + sz
		idx := int64(0)
		for j < iEnd {
			childPath := fmt.Sprintf("%s[%d]", fullkey, idx)
			rows = append(rows, c.walkTree(j, int64(j), childPath, fullkey, id,
				format.Value{Kind: format.ValueInt, Int: idx})...)
			idx++
			j += nodeSpan(c.blob, j)
		}
	}
	return rows
}

// jsonTreeRootKeyAndParent returns the (key, path) pair for the root row of
// json_tree(doc, rootPath), matching SQLite's jsonEachOpenTree rules.
func jsonTreeRootKeyAndParent(rootPath string, elems []jsonbPathElem) (format.Value, string) {
	if rootPath == "$" || len(elems) == 0 {
		return format.Value{Kind: format.ValueNull}, "$"
	}
	last := elems[len(elems)-1]
	if last.kind == jsonbPathKey {
		// Split at the '.' introducing the final key component.
		dotPos := jsonPathLastKeyDot(rootPath)
		parent := "$"
		if dotPos > 0 {
			parent = rootPath[:dotPos]
		}
		keyBytes := last.key
		if !last.rawKey {
			keyBytes = jsonbUnescapeBytes(last.key)
		}
		return format.Value{Kind: format.ValueText, Bytes: keyBytes}, parent
	}
	tail := rootPath[1:]
	if len(tail) > 0 && tail[0] == '.' {
		return format.Value{Kind: format.ValueText, Bytes: []byte(tail[1:])}, "$"
	}
	if len(tail) > 0 && tail[0] == '[' {
		end := 1
		for end < len(tail) && tail[end] >= '0' && tail[end] <= '9' {
			end++
		}
		if end > 1 {
			if idx, err := strconv.ParseInt(tail[1:end], 10, 64); err == nil {
				return format.Value{Kind: format.ValueInt, Int: idx}, "$"
			}
		}
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(tail)}, "$"
}

// jsonPathLastKeyDot returns the index of the '.' starting the final key
// component in a validated JSON path, respecting quoted keys.
func jsonPathLastKeyDot(path string) int {
	lastDot := -1
	pos := 1 // skip '$'
	for pos < len(path) {
		switch path[pos] {
		case '.':
			lastDot = pos
			pos++
			if pos < len(path) && path[pos] == '"' {
				pos++
				for pos < len(path) && path[pos] != '"' {
					if path[pos] == '\\' && pos+1 < len(path) {
						pos += 2
						continue
					}
					pos++
				}
				if pos < len(path) {
					pos++
				}
			} else {
				for pos < len(path) && path[pos] != '.' && path[pos] != '[' {
					pos++
				}
			}
		case '[':
			for pos < len(path) && path[pos] != ']' {
				pos++
			}
			if pos < len(path) {
				pos++
			}
		default:
			pos++
		}
	}
	return lastDot
}

func jsonbUnescapeBytes(src []byte) []byte {
	out := make([]byte, 0, len(src))
	for i := 0; i < len(src); {
		if src[i] == '\\' {
			r, n := jsonUnescapeOneChar(src, i, len(src))
			out = append(out, string(rune(r))...)
			i += n
			continue
		}
		out = append(out, src[i])
		i++
	}
	return out
}

// jsonbPathName renders the path element for an object label node
// (mirrors jsonAppendPathName: quoted when the label is not a plain
// identifier).
func jsonbPathName(blob []byte, labelIdx int) string {
	ln, lsz, ok := jsonbPayloadSize(blob, labelIdx)
	if !ok || labelIdx+ln+lsz > len(blob) {
		return ""
	}
	label := blob[labelIdx+ln : labelIdx+ln+lsz]
	if op := blob[labelIdx] & 0x0f; op == jsonbTextJ || op == jsonbText5 {
		label = jsonbUnescapeBytes(label)
	}
	needQuote := len(label) == 0 || !isAsciiAlpha(label[0])
	if !needQuote {
		for _, c := range label {
			if !isAsciiAlnum(c) {
				needQuote = true
				break
			}
		}
	}
	if needQuote {
		return "." + strconv.Quote(string(label))
	}
	return "." + string(label)
}
