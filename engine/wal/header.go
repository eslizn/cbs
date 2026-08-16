// Package wal implements byte-level encode/decode for the SQLite WAL format
// (the original WAL mode introduced in SQLite 3.7.0).
//
// References:
//   - https://www.sqlite.org/walformat.html
//
// Layout:
//
//	[ 0..32)            WAL header
//	[32..32+frameSize)  frame 1 (24-byte header + page_size payload)
//	[next..)            frame 2 ...
//
// Multi-byte integers in WAL files are big-endian. The Magic field signals
// which byte order the cksum_v1 word reader should use; we accept both
// little- and big-endian cksum streams during recovery and always emit
// little-endian (MagicLE) on output.
package wal

import (
	"encoding/binary"
	"errors"
)

// Header constants.
const (
	HeaderSize      = 32
	FrameHeaderSize = 24

	// FormatVersion is the only WAL v2 number we recognise. SQLite has used
	// 3007000 (= 3.7.0) since WAL was introduced.
	FormatVersion uint32 = 3007000

	// MagicLE indicates that cksum_v1 reads 32-bit words little-endian; MagicBE
	// indicates big-endian. We always emit MagicLE on amd64/arm64 hosts; both
	// are accepted on input.
	MagicLE uint32 = 0x377F0682
	MagicBE uint32 = 0x377F0683
)

// Sentinel errors.
var (
	ErrShortBuffer        = errors.New("wal: buffer too short")
	ErrInvalidMagic       = errors.New("wal: invalid magic")
	ErrUnsupportedVersion = errors.New("wal: unsupported format version")
	ErrChecksumMismatch   = errors.New("wal: checksum mismatch")
	ErrSaltMismatch       = errors.New("wal: frame salt does not match header")
	ErrFrameLengthMod8    = errors.New("wal: cksum input must be a multiple of 8 bytes")
)

// Header is the parsed 32-byte WAL header.
type Header struct {
	Magic         uint32 // MagicLE or MagicBE
	FormatVersion uint32 // must equal FormatVersion (3007000)
	PageSize      uint32 // must equal main db page_size
	CheckpointSeq uint32
	Salt1         uint32
	Salt2         uint32
	HeaderCksum1  uint32
	HeaderCksum2  uint32
}

// FrameHeader is the per-frame 24-byte header.
//
// CommitSize == 0 marks a "non-commit" frame (intermediate page write).
// CommitSize > 0 is the final frame of a transaction; its value is the new
// db page count.
type FrameHeader struct {
	PageNo     uint32
	CommitSize uint32
	Salt1      uint32 // copy of header salt
	Salt2      uint32
	Cksum1     uint32
	Cksum2     uint32
}

// DecodeHeader parses 32 bytes into a Header. It enforces FormatVersion and
// the header self-checksum.
func DecodeHeader(buf []byte) (*Header, error) {
	if len(buf) < HeaderSize {
		return nil, ErrShortBuffer
	}
	h := &Header{
		Magic:         binary.BigEndian.Uint32(buf[0:4]),
		FormatVersion: binary.BigEndian.Uint32(buf[4:8]),
		PageSize:      binary.BigEndian.Uint32(buf[8:12]),
		CheckpointSeq: binary.BigEndian.Uint32(buf[12:16]),
		Salt1:         binary.BigEndian.Uint32(buf[16:20]),
		Salt2:         binary.BigEndian.Uint32(buf[20:24]),
		HeaderCksum1:  binary.BigEndian.Uint32(buf[24:28]),
		HeaderCksum2:  binary.BigEndian.Uint32(buf[28:32]),
	}
	if h.Magic != MagicLE && h.Magic != MagicBE {
		return nil, ErrInvalidMagic
	}
	if h.FormatVersion != FormatVersion {
		return nil, ErrUnsupportedVersion
	}
	// Verify self-checksum: cksum_v1 over [0..24) using the magic-derived
	// byte order.
	c := Checksum{}
	c.Update(buf[:24], byteOrderForMagic(h.Magic))
	if c.S1 != h.HeaderCksum1 || c.S2 != h.HeaderCksum2 {
		return nil, ErrChecksumMismatch
	}
	return h, nil
}

// Encode writes the header into buf (must be at least HeaderSize bytes),
// computing and storing the self-checksum at offsets 24..32.
func (h *Header) Encode(buf []byte) error {
	if len(buf) < HeaderSize {
		return ErrShortBuffer
	}
	binary.BigEndian.PutUint32(buf[0:4], h.Magic)
	binary.BigEndian.PutUint32(buf[4:8], h.FormatVersion)
	binary.BigEndian.PutUint32(buf[8:12], h.PageSize)
	binary.BigEndian.PutUint32(buf[12:16], h.CheckpointSeq)
	binary.BigEndian.PutUint32(buf[16:20], h.Salt1)
	binary.BigEndian.PutUint32(buf[20:24], h.Salt2)

	// Compute and store self-checksum.
	c := Checksum{}
	c.Update(buf[:24], byteOrderForMagic(h.Magic))
	h.HeaderCksum1 = c.S1
	h.HeaderCksum2 = c.S2
	binary.BigEndian.PutUint32(buf[24:28], h.HeaderCksum1)
	binary.BigEndian.PutUint32(buf[28:32], h.HeaderCksum2)
	return nil
}

// DecodeFrameHeader parses 24 bytes of a frame header (cksum NOT verified;
// callers chain via Checksum.Update over (frame_header[0..8] || page) and
// compare against (Cksum1, Cksum2)).
func DecodeFrameHeader(buf []byte) (FrameHeader, error) {
	if len(buf) < FrameHeaderSize {
		return FrameHeader{}, ErrShortBuffer
	}
	return FrameHeader{
		PageNo:     binary.BigEndian.Uint32(buf[0:4]),
		CommitSize: binary.BigEndian.Uint32(buf[4:8]),
		Salt1:      binary.BigEndian.Uint32(buf[8:12]),
		Salt2:      binary.BigEndian.Uint32(buf[12:16]),
		Cksum1:     binary.BigEndian.Uint32(buf[16:20]),
		Cksum2:     binary.BigEndian.Uint32(buf[20:24]),
	}, nil
}

// EncodeFrameHeader writes 24 bytes of frame header into buf.
func (fh FrameHeader) Encode(buf []byte) error {
	if len(buf) < FrameHeaderSize {
		return ErrShortBuffer
	}
	binary.BigEndian.PutUint32(buf[0:4], fh.PageNo)
	binary.BigEndian.PutUint32(buf[4:8], fh.CommitSize)
	binary.BigEndian.PutUint32(buf[8:12], fh.Salt1)
	binary.BigEndian.PutUint32(buf[12:16], fh.Salt2)
	binary.BigEndian.PutUint32(buf[16:20], fh.Cksum1)
	binary.BigEndian.PutUint32(buf[20:24], fh.Cksum2)
	return nil
}

// FrameSize returns 24 + pageSize -- one full WAL frame on disk.
func FrameSize(pageSize int) int { return FrameHeaderSize + pageSize }

// FrameOffset returns the byte offset of frame i (0-based) in a WAL file
// using pageSize-byte pages.
func FrameOffset(pageSize int, i uint32) int64 {
	return int64(HeaderSize) + int64(i)*int64(FrameSize(pageSize))
}

func byteOrderForMagic(magic uint32) binary.ByteOrder {
	if magic == MagicBE {
		return binary.BigEndian
	}
	return binary.LittleEndian
}
