package wal

import "encoding/binary"

// Checksum is SQLite's "cksum_v1": a Fletcher-style two-state accumulator
// over 32-bit words.
//
//	for i in 0, 8, 16, ..., len(data)-8:
//	    s1 += word32(data[i..i+4]) + s2
//	    s2 += word32(data[i+4..i+8]) + s1
//
// data length must be a multiple of 8 bytes; the byte order in which 32-bit
// words are read is dictated by the WAL header magic (LE or BE).
type Checksum struct {
	S1 uint32
	S2 uint32
}

// Update folds buf into the checksum. buf must have len % 8 == 0; otherwise
// trailing bytes < 8 are ignored (matching upstream behaviour, which also
// only ever feeds aligned chunks).
func (c *Checksum) Update(buf []byte, order binary.ByteOrder) {
	for i := 0; i+8 <= len(buf); i += 8 {
		c.S1 += order.Uint32(buf[i:i+4]) + c.S2
		c.S2 += order.Uint32(buf[i+4:i+8]) + c.S1
	}
}

// Reset zeroes the accumulator.
func (c *Checksum) Reset() { c.S1, c.S2 = 0, 0 }
