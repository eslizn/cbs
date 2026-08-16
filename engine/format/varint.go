package format

// SQLite "varint" is a big-endian variable-length integer of up to 9 bytes.
//
//   - bytes 0..7: high bit is continuation flag, low 7 bits are payload
//   - byte 8 (the 9th byte): all 8 bits are payload (no continuation flag)
//
// Total payload width: 7*8 + 8 = 64 bits, fits a signed int64.
//
// References:
//   - https://www.sqlite.org/fileformat2.html#varint
//   - SQLite source: src/util.c (sqlite3GetVarint)

const maxVarintBytes = 9

// DecodeVarint decodes a SQLite varint from buf starting at offset 0.
// Returns the decoded value, the number of bytes consumed, and an error if
// the buffer is too short.
//
// The returned value is the int64 reinterpretation of the unsigned 64-bit
// payload (matching SQLite's serialization of i64 row IDs etc.).
//
// Hot path optimized for 1-2 byte varints, which cover the vast majority
// of B-tree metadata (page types, cell counts, offsets, small row IDs).
func DecodeVarint(buf []byte) (int64, int, error) {
	if len(buf) == 0 {
		return 0, 0, ErrShortVarint
	}

	// Fast path: single-byte varint (high bit clear).
	b0 := buf[0]
	if b0 < 0x80 {
		return int64(b0), 1, nil
	}

	// Fast path: two-byte varint — extremely common for B-tree cell counts,
	// offsets, and small page numbers.
	if len(buf) < 2 {
		return 0, 0, ErrShortVarint
	}
	b1 := buf[1]
	if b1 < 0x80 {
		return int64(b0&0x7F)<<7 | int64(b1), 2, nil
	}

	// Three or more bytes: use the general loop unrolled for the common
	// 3-4 byte case to avoid loop overhead.
	var result uint64 = uint64(b0&0x7F)<<7 | uint64(b1&0x7F)

	// Byte 2 (third byte).
	if len(buf) < 3 {
		return 0, 0, ErrShortVarint
	}
	b2 := buf[2]
	result = (result << 7) | uint64(b2&0x7F)
	if b2 < 0x80 {
		return int64(result), 3, nil
	}

	// Byte 3 (fourth byte) — common for page numbers.
	if len(buf) < 4 {
		return 0, 0, ErrShortVarint
	}
	b3 := buf[3]
	result = (result << 7) | uint64(b3&0x7F)
	if b3 < 0x80 {
		return int64(result), 4, nil
	}

	// Remaining bytes 4..7 + possible 8th byte.
	for i := 4; i < 8; i++ {
		if i >= len(buf) {
			return 0, 0, ErrShortVarint
		}
		b := buf[i]
		result = (result << 7) | uint64(b&0x7F)
		if b < 0x80 {
			return int64(result), i + 1, nil
		}
	}

	// 9th byte: all 8 bits are payload.
	if len(buf) < 9 {
		return 0, 0, ErrShortVarint
	}
	result = (result << 8) | uint64(buf[8])
	return int64(result), 9, nil
}

// EncodeVarint writes v as a SQLite varint into buf. Returns the number of
// bytes written. The caller must ensure buf has at least VarintSize(v) bytes
// of capacity; otherwise EncodeVarint panics.
func EncodeVarint(v int64, buf []byte) int {
	uv := uint64(v)

	// Determine the size first; this matches the SQLite reference and makes
	// the encoding loop straightforward.
	size := VarintSize(v)

	if size == 9 {
		// Bytes 0..7 each carry 7 payload bits with high bit set.
		// Byte 8 carries the low 8 bits straight.
		buf[8] = byte(uv & 0xFF)
		uv >>= 8
		for i := 7; i >= 0; i-- {
			buf[i] = byte(uv&0x7F) | 0x80
			uv >>= 7
		}
		return 9
	}

	// Sizes 1..8: terminating byte (last) has high bit clear; preceding
	// bytes have high bit set.
	for i := size - 1; i >= 0; i-- {
		b := byte(uv & 0x7F)
		if i != size-1 {
			b |= 0x80
		}
		buf[i] = b
		uv >>= 7
	}
	return size
}

// VarintSize returns the number of bytes required to encode v as a SQLite
// varint, in the range [1, 9].
func VarintSize(v int64) int {
	uv := uint64(v)
	switch {
	case uv < 1<<7:
		return 1
	case uv < 1<<14:
		return 2
	case uv < 1<<21:
		return 3
	case uv < 1<<28:
		return 4
	case uv < 1<<35:
		return 5
	case uv < 1<<42:
		return 6
	case uv < 1<<49:
		return 7
	case uv < 1<<56:
		return 8
	default:
		return 9
	}
}
