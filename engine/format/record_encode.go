package format

import (
	"math"
)

// EncodeRecord serialises one row to SQLite's record format:
//
//	varint(headerSize) || varint(serial_type)* || body*
//
// where headerSize includes its own varint length. EncodeRecord iterates
// once to fixed point on the header-size length (rare in practice -- two
// iterations at most for huge rows).
//
// This is the inverse of DecodeRecord and is shared by the engine writer
// and the cloud/kv full-file rebuild path.
func EncodeRecord(values []Value) []byte {
	serialTypes := make([]SerialType, len(values))
	bodies := make([][]byte, len(values))
	for i, v := range values {
		st, body := EncodeValue(v)
		serialTypes[i] = st
		bodies[i] = body
	}

	stBytes := make([][]byte, len(serialTypes))
	stByteLen := 0
	for i, st := range serialTypes {
		buf := make([]byte, 9)
		n := EncodeVarint(int64(st), buf)
		stBytes[i] = buf[:n]
		stByteLen += n
	}
	hsLen := 1
	for {
		total := hsLen + stByteLen
		probe := make([]byte, 9)
		n := EncodeVarint(int64(total), probe)
		if n == hsLen {
			break
		}
		hsLen = n
	}
	headerSize := hsLen + stByteLen

	out := make([]byte, 0, headerSize+sumLen(bodies))
	hsBuf := make([]byte, 9)
	hsN := EncodeVarint(int64(headerSize), hsBuf)
	out = append(out, hsBuf[:hsN]...)
	for _, b := range stBytes {
		out = append(out, b...)
	}
	for _, b := range bodies {
		out = append(out, b...)
	}
	return out
}

// EncodeValue returns (serialType, body bytes) for v. Picks the smallest
// serial type that fits per the SQLite record format spec.
func EncodeValue(v Value) (SerialType, []byte) {
	switch v.Kind {
	case ValueNull:
		return 0, nil
	case ValueInt:
		i := v.Int
		switch {
		case i == 0:
			return 8, nil
		case i == 1:
			return 9, nil
		case i >= -128 && i <= 127:
			return 1, []byte{byte(int8(i))}
		case i >= -32768 && i <= 32767:
			b := make([]byte, 2)
			b[0] = byte(uint16(int16(i)) >> 8)
			b[1] = byte(uint16(int16(i)))
			return 2, b
		case i >= -1<<23 && i < 1<<23:
			u := uint32(int32(i)) & 0xFFFFFF
			return 3, []byte{byte(u >> 16), byte(u >> 8), byte(u)}
		case i >= -1<<31 && i < 1<<31:
			u := uint32(int32(i))
			return 4, []byte{byte(u >> 24), byte(u >> 16), byte(u >> 8), byte(u)}
		case i >= -1<<47 && i < 1<<47:
			u := uint64(i) & 0xFFFFFFFFFFFF
			return 5, []byte{byte(u >> 40), byte(u >> 32), byte(u >> 24),
				byte(u >> 16), byte(u >> 8), byte(u)}
		default:
			u := uint64(i)
			return 6, []byte{
				byte(u >> 56), byte(u >> 48), byte(u >> 40), byte(u >> 32),
				byte(u >> 24), byte(u >> 16), byte(u >> 8), byte(u),
			}
		}
	case ValueFloat:
		bits := math.Float64bits(v.Float)
		return 7, []byte{
			byte(bits >> 56), byte(bits >> 48), byte(bits >> 40), byte(bits >> 32),
			byte(bits >> 24), byte(bits >> 16), byte(bits >> 8), byte(bits),
		}
	case ValueText:
		return SerialType(13 + 2*uint64(len(v.Bytes))), append([]byte(nil), v.Bytes...)
	case ValueBlob:
		return SerialType(12 + 2*uint64(len(v.Bytes))), append([]byte(nil), v.Bytes...)
	}
	return 0, nil
}

func sumLen(bs [][]byte) int {
	n := 0
	for _, b := range bs {
		n += len(b)
	}
	return n
}
