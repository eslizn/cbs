package manifest

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"io"
	"strings"
)

// BlockID is a content-addressable identifier for one ~4 MiB cloud block.
//
// Length must lie in [MinNameBytes, MaxNameBytes]; the recommended default
// is 24 (DefaultNameBytes) so that the leading 16 bytes carry an MD5 of the
// plaintext block content (see MakeID below).
type BlockID []byte

// Validate checks that the ID has exactly nameBytes bytes.
func (b BlockID) Validate(nameBytes int) error {
	if nameBytes < MinNameBytes || nameBytes > MaxNameBytes {
		return ErrInvalidNameBytes
	}
	if len(b) != nameBytes {
		return ErrInvalidBlockID
	}
	return nil
}

// String returns the upper-case hex form (without the .bcv suffix).
func (b BlockID) String() string {
	return strings.ToUpper(hex.EncodeToString(b))
}

// Filename returns "<UPPER_HEX(b)>.bcv", the on-disk / cloud object key for
// the block. This matches the upstream bcvBlockidToText (bcvutil.c:1173).
func (b BlockID) Filename() string {
	return strings.ToUpper(hex.EncodeToString(b)) + ".bcv"
}

// ParseID parses a strict upstream-style filename of the form
//
//	<UPPER_HEX>.bcv
//
// where the hex portion encodes exactly nameBytes bytes. Lower-case hex,
// missing suffix, or wrong length all return ErrInvalidBlockID.
//
// This mirrors the strictness of bcvfsNameToBlockid (blockcachevfs.c:4444).
func ParseID(s string, nameBytes int) (BlockID, error) {
	if nameBytes < MinNameBytes || nameBytes > MaxNameBytes {
		return nil, ErrInvalidNameBytes
	}
	const suffix = ".bcv"
	if !strings.HasSuffix(s, suffix) {
		return nil, ErrInvalidBlockID
	}
	hexPart := s[:len(s)-len(suffix)]
	if len(hexPart) != nameBytes*2 {
		return nil, ErrInvalidBlockID
	}
	// Strict upper-case requirement: reject lower-case hex even though
	// hex.DecodeString would accept it, to match upstream behaviour.
	for _, c := range hexPart {
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'F') {
			continue
		}
		return nil, ErrInvalidBlockID
	}
	out, err := hex.DecodeString(hexPart)
	if err != nil {
		return nil, ErrInvalidBlockID
	}
	return BlockID(out), nil
}

// MakeID generates a new block ID for content (which is the *plaintext*
// block bytes).
//
//   - if nameBytes >= MinMD5NameBytes (24): aBlk[0:16] = MD5(content),
//     aBlk[16:nameBytes] = random bytes. This enables container-wide
//     content de-duplication: two blocks with identical content collide
//     on the MD5 prefix and are recognised as duplicates by the upload
//     path before any PUT.
//
//   - else (12..23 bytes): aBlk = random(nameBytes). No automatic dedup;
//     dedup only happens via explicit database-copy parent linkage.
//
// rnd is the random source. Pass nil for crypto/rand. Tests may inject a
// deterministic source.
func MakeID(content []byte, nameBytes int, rnd io.Reader) (BlockID, error) {
	if nameBytes < MinNameBytes || nameBytes > MaxNameBytes {
		return nil, ErrInvalidNameBytes
	}
	out := make([]byte, nameBytes)
	if rnd == nil {
		rnd = rand.Reader
	}

	if nameBytes >= MinMD5NameBytes {
		sum := md5.Sum(content)
		copy(out[:16], sum[:])
		if nameBytes > 16 {
			if _, err := io.ReadFull(rnd, out[16:]); err != nil {
				return nil, err
			}
		}
		return out, nil
	}

	if _, err := io.ReadFull(rnd, out); err != nil {
		return nil, err
	}
	return out, nil
}
