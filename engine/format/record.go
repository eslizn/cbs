package format

import (
	"encoding/binary"
	"math"
)

// SerialType encodes the type and on-disk size of one record column.
//
// Reference: https://www.sqlite.org/fileformat2.html#record_format
type SerialType uint64

// IsNull reports whether the serial type encodes a NULL value.
func (s SerialType) IsNull() bool { return s == 0 }

// IsInt reports whether the serial type encodes an integer.
func (s SerialType) IsInt() bool {
	switch s {
	case 1, 2, 3, 4, 5, 6, 8, 9:
		return true
	}
	return false
}

// IsFloat reports whether the serial type encodes a float64.
func (s SerialType) IsFloat() bool { return s == 7 }

// IsBlob reports whether the serial type encodes a BLOB.
func (s SerialType) IsBlob() bool { return s >= 12 && s%2 == 0 }

// IsText reports whether the serial type encodes TEXT (UTF-8/16 according to
// the database's TextEncoding header field).
func (s SerialType) IsText() bool { return s >= 13 && s%2 == 1 }

// Size returns the number of body bytes consumed by this serial type.
func (s SerialType) Size() int {
	switch s {
	case 0:
		return 0
	case 1:
		return 1
	case 2:
		return 2
	case 3:
		return 3
	case 4:
		return 4
	case 5:
		return 6
	case 6:
		return 8
	case 7:
		return 8
	case 8, 9:
		return 0
	case 10, 11:
		// Reserved for internal use; decoders reject.
		return -1
	}
	var n uint64
	if s >= 12 && s%2 == 0 {
		n = (uint64(s) - 12) / 2
	} else {
		n = (uint64(s) - 13) / 2
	}
	if n > math.MaxInt32 {
		return -1
	}
	return int(n)
}

// ValueKind identifies the discriminant for Value.
type ValueKind uint8

const (
	ValueNull ValueKind = iota
	ValueInt
	ValueFloat
	ValueBlob
	ValueText
	// ValueRow is a transient row-value used only during expression
	// evaluation of row comparisons; it is never serialized.
	ValueRow
)

// Value is a typed column value pulled from a record. Bytes is a zero-copy
// slice into the payload buffer for BLOB/TEXT.
type Value struct {
	Kind  ValueKind
	Int   int64
	Float float64
	Bytes []byte  // for BLOB and TEXT (text bytes; encoding is per DBHeader)
	Row   []Value // for ValueRow (expression evaluation only)
	// Subtype marks in-memory values produced by json()/json_extract for
	// embedding in json_array/json_object/json_set. It is never
	// serialized to the database file.
	Subtype byte
}

// JSON subtype used by the JSON1 functions (SQLITE_SUBTYPE 74).
const JSONSubtype = 74

// Record is a parsed record (one row in a table B-Tree leaf, or one entry in
// an index B-Tree leaf). Values reference the original buffer where possible.
type Record struct {
	HeaderSize  uint64
	SerialTypes []SerialType
	Values      []Value
}

// DecodeRecord parses a complete record from buf. The buffer must contain
// the full inline payload (overflow continuation is the caller's
// responsibility -- pass in a contiguous []byte assembled from inline +
// overflow pages first).
//
// Returns the record, total bytes consumed, and an error.
//
// For hot paths (TableScan / IndexLookup), prefer DecodeRecordInto which
// reuses pre-allocated slices to avoid per-row allocations.
func DecodeRecord(buf []byte) (Record, int, error) {
	return decodeRecord(buf, nil, nil)
}

// DecodeRecordInto is like DecodeRecord but decodes into pre-allocated
// slices, reusing their backing arrays to avoid per-row allocation.
// values and types are resized as needed; their capacity grows but
// never shrinks (amortised single-alloc for the scan lifetime).
func DecodeRecordInto(buf []byte, values *[]Value, types *[]SerialType) (Record, int, error) {
	return decodeRecord(buf, values, types)
}

func decodeRecord(buf []byte, values *[]Value, types *[]SerialType) (Record, int, error) {
	hdrSize, n, err := DecodeVarint(buf)
	if err != nil {
		return Record{}, 0, err
	}
	if hdrSize <= 0 || uint64(hdrSize) > uint64(len(buf)) {
		return Record{}, 0, ErrInvalidSerialType
	}

	off := uint64(n)
	headerEnd := uint64(hdrSize)

	// Parse all serial types in the header. If a pre-allocated slice is
	// provided, reuse it; otherwise allocate fresh.
	var stypes []SerialType
	if types != nil {
		stypes = (*types)[:0]
	} else {
		stypes = make([]SerialType, 0, 16)
	}
	for off < headerEnd {
		v, n, err := DecodeVarint(buf[off:headerEnd])
		if err != nil {
			return Record{}, 0, err
		}
		if v < 0 || v == 10 || v == 11 {
			return Record{}, 0, ErrInvalidSerialType
		}
		stypes = append(stypes, SerialType(v))
		off += uint64(n)
	}
	if off != headerEnd {
		return Record{}, 0, ErrInvalidSerialType
	}

	// Decode bodies. Reuse Value slice if provided.
	var vals []Value
	if values != nil {
		if cap(*values) >= len(stypes) {
			vals = (*values)[:len(stypes)]
		} else {
			vals = make([]Value, len(stypes))
		}
	} else {
		vals = make([]Value, len(stypes))
	}
	for i, st := range stypes {
		size := st.Size()
		if size < 0 {
			return Record{}, 0, ErrInvalidSerialType
		}
		if off+uint64(size) > uint64(len(buf)) {
			return Record{}, 0, ErrCellOverflow
		}
		body := buf[off : off+uint64(size)]
		v, decodeErr := decodeColumn(st, body)
		if decodeErr != nil {
			return Record{}, 0, decodeErr
		}
		vals[i] = v
		off += uint64(size)
	}

	// Assign back to caller's slices if they're reused.
	if types != nil {
		*types = stypes
	}
	if values != nil {
		*values = vals
	}

	return Record{
		HeaderSize:  uint64(hdrSize),
		SerialTypes: stypes,
		Values:      vals,
	}, int(off), nil
}

func decodeColumn(st SerialType, body []byte) (Value, error) {
	switch st {
	case 0:
		return Value{Kind: ValueNull}, nil
	case 1:
		return Value{Kind: ValueInt, Int: int64(int8(body[0]))}, nil
	case 2:
		return Value{Kind: ValueInt, Int: int64(int16(binary.BigEndian.Uint16(body[:2])))}, nil
	case 3:
		// 24-bit big-endian signed.
		v := uint32(body[0])<<16 | uint32(body[1])<<8 | uint32(body[2])
		// sign-extend
		if v&0x800000 != 0 {
			v |= 0xFF000000
		}
		return Value{Kind: ValueInt, Int: int64(int32(v))}, nil
	case 4:
		return Value{Kind: ValueInt, Int: int64(int32(binary.BigEndian.Uint32(body[:4])))}, nil
	case 5:
		// 48-bit big-endian signed.
		v := uint64(body[0])<<40 | uint64(body[1])<<32 |
			uint64(body[2])<<24 | uint64(body[3])<<16 |
			uint64(body[4])<<8 | uint64(body[5])
		if v&0x800000000000 != 0 {
			v |= 0xFFFF000000000000
		}
		return Value{Kind: ValueInt, Int: int64(v)}, nil
	case 6:
		return Value{Kind: ValueInt, Int: int64(binary.BigEndian.Uint64(body[:8]))}, nil
	case 7:
		bits := binary.BigEndian.Uint64(body[:8])
		return Value{Kind: ValueFloat, Float: math.Float64frombits(bits)}, nil
	case 8:
		return Value{Kind: ValueInt, Int: 0}, nil
	case 9:
		return Value{Kind: ValueInt, Int: 1}, nil
	case 10, 11:
		return Value{}, ErrInvalidSerialType
	}

	if st >= 12 && st%2 == 0 {
		return Value{Kind: ValueBlob, Bytes: body}, nil
	}
	return Value{Kind: ValueText, Bytes: body}, nil
}
