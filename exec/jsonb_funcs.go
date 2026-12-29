package exec

// SQL-callable JSONB functions and JSONB-aware variants of the text
// JSON functions, ported from SQLite 3.53.4 json.c.

import (
	"errors"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/format"
)

// jsonbArgBlob converts the first function argument into a JSONB blob:
// TEXT (with or without the JSON subtype) is parsed; BLOB is validated
// (a non-JSONB blob falls through to the text interpretation, SQLite
// tag-20240123-a compatibility); NULL yields ok=false; other types are
// cast to text and parsed.
func jsonbArgBlob(v format.Value) (blob []byte, ok bool, err error) {
	switch v.Kind {
	case format.ValueNull:
		return nil, false, nil
	case format.ValueBlob:
		if jsonbValidOffset(v.Bytes) == 0 {
			return append([]byte(nil), v.Bytes...), true, nil
		}
		// Not JSONB: interpret the bytes as JSON text.
		b, err := jsonbFromText(string(v.Bytes))
		if err != nil {
			return nil, false, err
		}
		return b, true, nil
	default:
		text, err := sqliteValueToText(v)
		if err != nil {
			return nil, false, err
		}
		b, err := jsonbFromText(text)
		if err != nil {
			return nil, false, err
		}
		return b, true, nil
	}
}

// sqliteValueToText renders a value the way sqlite3_value_text does.
func sqliteValueToText(v format.Value) (string, error) {
	switch v.Kind {
	case format.ValueNull:
		return "", nil
	case format.ValueInt:
		return strconv.FormatInt(v.Int, 10), nil
	case format.ValueFloat:
		// SQLite's %!.*g with 17 digits renders Inf/NaN as Inf/-Inf/NaN.
		text, _ := sqlitePrintf("%!0.17g", []format.Value{v})
		return text, nil
	case format.ValueText, format.ValueBlob:
		return string(v.Bytes), nil
	}
	return "", nil
}

// jsonbNormalize implements jsonb(X).
func jsonbNormalize(args []format.Value) (format.Value, error) {
	blob, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	return format.Value{Kind: format.ValueBlob, Bytes: blob}, nil
}

// jsonbExtractFn implements jsonb_extract(X, PATH, ...).
func jsonbExtractFn(args []format.Value) (format.Value, error) {
	blob, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	if len(args) == 2 {
		if args[1].Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		node, found, err := jsonbExtractNodes(blob, string(args[1].Bytes))
		if err != nil || !found {
			return format.Value{Kind: format.ValueNull}, err
		}
		return jsonbNodeToValue(node, 0, true)
	}
	// Multiple paths: build a JSONB array of the results.
	payload := make([]byte, 0, 8)
	for i := 1; i < len(args); i++ {
		if args[i].Kind == format.ValueNull {
			payload = append(payload, jsonbNull)
			continue
		}
		node, found, err := jsonbExtractNodes(blob, string(args[i].Bytes))
		if err != nil {
			return format.Value{}, err
		}
		if !found {
			payload = append(payload, jsonbNull)
		} else {
			payload = append(payload, node...)
		}
	}
	arr := jsonbAppendNodeBytes(jsonbArray, len(payload), payload)
	return format.Value{Kind: format.ValueBlob, Bytes: arr}, nil
}

// jsonbSetFn implements jsonb_set / jsonb_insert / jsonb_replace.
func jsonbSetFn(args []format.Value, mode int, fnName string) (format.Value, error) {
	if len(args)%2 == 0 {
		return format.Value{}, errors.New(fnName + "() needs an odd number of arguments")
	}
	blob, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	out, err := jsonbEdits(blob, mode, args)
	if err != nil {
		return format.Value{}, err
	}
	return format.Value{Kind: format.ValueBlob, Bytes: out}, nil
}

// jsonbRemoveFn implements jsonb_remove(X, PATH, ...).
func jsonbRemoveFn(args []format.Value) (format.Value, error) {
	blob, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	paths := make([]string, 0, len(args)-1)
	for _, a := range args[1:] {
		if a.Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		paths = append(paths, string(a.Bytes))
	}
	out, ok2, err := jsonbRemoveEdits(blob, paths)
	if err != nil || !ok2 {
		return format.Value{Kind: format.ValueNull}, err
	}
	return format.Value{Kind: format.ValueBlob, Bytes: out}, nil
}

// jsonbPatchFn implements jsonb_patch(TARGET, PATCH).
func jsonbPatchFn(args []format.Value) (format.Value, error) {
	target, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	patch, ok, err := jsonbArgBlob(args[1])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	out, err := jsonbMergePatch(target, 0, patch, 0, 0)
	if err != nil {
		return format.Value{}, err
	}
	return format.Value{Kind: format.ValueBlob, Bytes: out}, nil
}

// jsonbArrayFn implements jsonb_array(...): build the text array then
// encode (mirrors jsonReturnStringAsBlob).
func jsonbArrayFn(args []format.Value) (format.Value, error) {
	var sb strings.Builder
	sb.WriteByte('[')
	for i, a := range args {
		if i > 0 {
			sb.WriteByte(',')
		}
		if err := jsonAppendSQLValue(&sb, a); err != nil {
			return format.Value{}, err
		}
	}
	sb.WriteByte(']')
	blob, err := jsonbFromText(sb.String())
	if err != nil {
		return format.Value{}, err
	}
	return format.Value{Kind: format.ValueBlob, Bytes: blob}, nil
}

// jsonbObjectFn implements jsonb_object(NAME, VALUE, ...).
func jsonbObjectFn(args []format.Value) (format.Value, error) {
	if len(args)%2 != 0 {
		return format.Value{}, errors.New("json_object() requires an even number of arguments")
	}
	var sb strings.Builder
	sb.WriteByte('{')
	for i := 0; i < len(args); i += 2 {
		if i > 0 {
			sb.WriteByte(',')
		}
		if args[i].Kind != format.ValueText {
			return format.Value{}, errors.New("json_object() labels must be TEXT")
		}
		sb.WriteString(quoteJSONString(args[i].Bytes))
		sb.WriteByte(':')
		if err := jsonAppendSQLValue(&sb, args[i+1]); err != nil {
			return format.Value{}, err
		}
	}
	sb.WriteByte('}')
	blob, err := jsonbFromText(sb.String())
	if err != nil {
		return format.Value{}, err
	}
	return format.Value{Kind: format.ValueBlob, Bytes: blob}, nil
}

// jsonAppendSQLValue appends the JSON rendering of an SQL value (port of
// jsonAppendSqlValue).
func jsonAppendSQLValue(sb *strings.Builder, v format.Value) error {
	switch v.Kind {
	case format.ValueNull:
		sb.WriteString("null")
	case format.ValueInt:
		sb.WriteString(strconv.FormatInt(v.Int, 10))
	case format.ValueFloat:
		text, _ := sqlitePrintf("%!0.17g", []format.Value{v})
		sb.WriteString(text)
	case format.ValueText:
		if v.Subtype == format.JSONSubtype {
			sb.Write(v.Bytes)
		} else {
			sb.WriteString(quoteJSONString(v.Bytes))
		}
	case format.ValueBlob:
		if jsonbValidOffset(v.Bytes) == 0 {
			text, err := jsonbRenderText(v.Bytes)
			if err != nil {
				return err
			}
			sb.WriteString(text)
		} else {
			return errors.New("JSON cannot hold BLOB values")
		}
	}
	return nil
}

// ---- JSONB-aware variants of the text functions -------------------------

// jsonNormalizeBlob implements json(X) with a JSONB blob argument: render
// the blob as JSON text with the JSON subtype (non-JSONB blobs are
// interpreted as text, tag-20240123-a).
func jsonNormalizeBlob(v format.Value) (format.Value, error) {
	blob, ok, err := jsonbArgBlob(v)
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	text, err := jsonbRenderText(blob)
	if err != nil {
		return format.Value{}, err
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(text), Subtype: format.JSONSubtype}, nil
}

// jsonExtractBlob implements json_extract on a JSONB blob.
func jsonExtractBlob(args []format.Value) (format.Value, error) {
	blob, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	if len(args) == 2 {
		if args[1].Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		node, found, err := jsonbExtractNodes(blob, string(args[1].Bytes))
		if err != nil || !found {
			return format.Value{Kind: format.ValueNull}, err
		}
		return jsonbNodeToValue(node, 0, false)
	}
	// Multiple paths: text JSON array with the JSON subtype.
	var sb strings.Builder
	sb.WriteByte('[')
	for i := 1; i < len(args); i++ {
		if i > 1 {
			sb.WriteByte(',')
		}
		if args[i].Kind == format.ValueNull {
			sb.WriteString("null")
			continue
		}
		node, found, err := jsonbExtractNodes(blob, string(args[i].Bytes))
		if err != nil {
			return format.Value{}, err
		}
		if !found {
			sb.WriteString("null")
			continue
		}
		text, err := jsonbRenderText(node)
		if err != nil {
			return format.Value{}, err
		}
		sb.WriteString(text)
	}
	sb.WriteByte(']')
	return format.Value{Kind: format.ValueText, Bytes: []byte(sb.String()), Subtype: format.JSONSubtype}, nil
}

// jsonTypeBlob implements json_type on a JSONB blob (with optional path).
func jsonTypeBlob(args []format.Value) (format.Value, error) {
	blob, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	if len(args) == 2 {
		if args[1].Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		node, found, err := jsonbExtractNodes(blob, string(args[1].Bytes))
		if err != nil {
			return format.Value{}, err
		}
		if !found {
			return format.Value{Kind: format.ValueNull}, nil
		}
		blob = node
	}
	if len(blob) == 0 {
		return format.Value{Kind: format.ValueNull}, nil
	}
	op := blob[0] & 0x0f
	if int(op) >= len(jsonbTypeNames) || jsonbTypeNames[op] == "" {
		return format.Value{}, errors.New("malformed JSON")
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(jsonbTypeNames[op])}, nil
}

// jsonArrayLengthBlob implements json_array_length on a JSONB blob.
func jsonArrayLengthBlob(args []format.Value) (format.Value, error) {
	blob, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	if len(args) == 2 {
		if args[1].Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		node, found, err := jsonbExtractNodes(blob, string(args[1].Bytes))
		if err != nil {
			return format.Value{}, err
		}
		if !found {
			return format.Value{Kind: format.ValueNull}, nil
		}
		blob = node
	}
	if len(blob) == 0 || blob[0]&0x0f != jsonbArray {
		return format.Value{Kind: format.ValueInt, Int: 0}, nil
	}
	return format.Value{Kind: format.ValueInt, Int: int64(jsonbArrayCount(blob, 0))}, nil
}

// jsonQuoteBlob implements json_quote on a JSONB blob: the JSON text.
// Non-JSONB blobs error (jsonAppendSqlValue semantics).
func jsonQuoteBlob(v format.Value) (format.Value, error) {
	if jsonbValidOffset(v.Bytes) != 0 {
		return format.Value{}, errors.New("JSON cannot hold BLOB values")
	}
	text, err := jsonbRenderText(v.Bytes)
	if err != nil {
		return format.Value{}, err
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(text)}, nil
}

// jsonPrettyBlob implements json_pretty on a JSONB blob.
func jsonPrettyBlob(args []format.Value) (format.Value, error) {
	indent := "    "
	if len(args) == 2 && args[1].Kind == format.ValueText {
		indent = string(args[1].Bytes)
	}
	blob, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	if indent == "    " {
		text, err := jsonbRenderPretty(blob)
		if err != nil {
			return format.Value{}, err
		}
		return format.Value{Kind: format.ValueText, Bytes: []byte(text)}, nil
	}
	// Custom indent: render the blob as text, then re-indent with the
	// text pretty printer (json_pretty's indent argument only changes
	// the indentation string, not the layout).
	text, err := jsonbRenderText(blob)
	if err != nil {
		return format.Value{}, err
	}
	n, err := jsonParse(text)
	if err != nil {
		return format.Value{}, err
	}
	var sb strings.Builder
	jsonPrettyTo(&sb, n, 0)
	// json_pretty(x, indent) replaces the leading spaces of each line.
	out := replacePrettyIndent(sb.String(), indent)
	return format.Value{Kind: format.ValueText, Bytes: []byte(out)}, nil
}

// replacePrettyIndent swaps each default 4-space indent unit for the
// custom indent string (json_pretty(x, indent) semantics).
func replacePrettyIndent(text, indent string) string {
	if indent == "    " {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, ln := range lines {
		n := 0
		for strings.HasPrefix(ln[n:], "    ") {
			n += 4
		}
		if n > 0 {
			var sb strings.Builder
			for j := 0; j < n/4; j++ {
				sb.WriteString(indent)
			}
			lines[i] = sb.String() + ln[n:]
		}
	}
	return strings.Join(lines, "\n")
}

// jsonValidBlob implements json_valid on a blob input (default flags
// are 1). A valid JSONB blob returns 0 unless flag 4 (superficial) or 8
// (strict) is set; a non-JSONB blob falls through to the text
// interpretation (SQLite tag-20240123-a compatibility).
func jsonValidBlob(args []format.Value) (format.Value, error) {
	return jsonValidImpl(args)
}

// jsonValidImpl implements json_valid / jsonb_valid for both text and BLOB
// inputs, coercing FLAGS with SQLite's integer conversion rules.
func jsonValidImpl(args []format.Value) (format.Value, error) {
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	flags := int64(1)
	if len(args) == 2 {
		if args[1].Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		switch args[1].Kind {
		case format.ValueInt:
			flags = args[1].Int
		case format.ValueFloat:
			flags = floatToInt64(args[1].Float)
		case format.ValueText, format.ValueBlob:
			flags = parseIntPrefix(string(args[1].Bytes))
		default:
			flags = 0
		}
		if flags < 1 || flags > 15 {
			return format.Value{}, errors.New("FLAGS parameter to json_valid() must be between 1 and 15")
		}
	}
	if args[0].Kind == format.ValueBlob && jsonbValidOffset(args[0].Bytes) == 0 {
		if flags&12 != 0 {
			return format.Value{Kind: format.ValueInt, Int: 1}, nil
		}
		return format.Value{Kind: format.ValueInt, Int: 0}, nil
	}
	if flags&3 == 0 {
		return format.Value{Kind: format.ValueInt, Int: 0}, nil
	}
	s := valueToText(args[0])
	if _, err := jsonParse(s); err != nil {
		return format.Value{Kind: format.ValueInt, Int: 0}, nil
	}
	if flags&2 == 0 && !jsonStrictValid(s) {
		return format.Value{Kind: format.ValueInt, Int: 0}, nil
	}
	return format.Value{Kind: format.ValueInt, Int: 1}, nil
}

// jsonErrorPositionBlob implements json_error_position on a JSONB blob:
// a valid JSONB blob gets the full validity check; a non-JSONB blob is
// interpreted as text (tag-20240123-a) and its parse error position is
// reported.
func jsonErrorPositionBlob(v format.Value) (format.Value, error) {
	if jsonbValidOffset(v.Bytes) == 0 {
		return format.Value{Kind: format.ValueInt, Int: 0}, nil
	}
	s := string(v.Bytes)
	if _, err := jsonParse(s); err != nil {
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

// jsonSetBlob applies set/insert/replace edits to a JSONB blob and
// renders the result as text (the text function on a blob input).
func jsonSetBlob(args []format.Value, mode int, fnName string) (format.Value, error) {
	if len(args)%2 == 0 {
		return format.Value{}, errors.New(fnName + "() needs an odd number of arguments")
	}
	blob, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	out, err := jsonbEdits(blob, mode, args)
	if err != nil {
		return format.Value{}, err
	}
	text, err := jsonbRenderText(out)
	if err != nil {
		return format.Value{}, err
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(text), Subtype: format.JSONSubtype}, nil
}

// jsonRemoveBlob applies remove paths to a JSONB blob and renders the
// result as text.
func jsonRemoveBlob(args []format.Value) (format.Value, error) {
	blob, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	paths := make([]string, 0, len(args)-1)
	for _, a := range args[1:] {
		if a.Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		paths = append(paths, string(a.Bytes))
	}
	out, ok2, err := jsonbRemoveEdits(blob, paths)
	if err != nil || !ok2 {
		return format.Value{Kind: format.ValueNull}, err
	}
	text, err := jsonbRenderText(out)
	if err != nil {
		return format.Value{}, err
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(text), Subtype: format.JSONSubtype}, nil
}

// jsonPatchBlob applies a merge patch to a JSONB blob and renders the
// result as text.
func jsonPatchBlob(args []format.Value) (format.Value, error) {
	target, ok, err := jsonbArgBlob(args[0])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	patch, ok, err := jsonbArgBlob(args[1])
	if err != nil || !ok {
		return format.Value{Kind: format.ValueNull}, err
	}
	out, err := jsonbMergePatch(target, 0, patch, 0, 0)
	if err != nil {
		return format.Value{}, err
	}
	text, err := jsonbRenderText(out)
	if err != nil {
		return format.Value{}, err
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(text), Subtype: format.JSONSubtype}, nil
}
