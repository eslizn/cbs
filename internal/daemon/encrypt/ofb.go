// Package encrypt implements the AES-128 OFB transform used by the pinned
// CloudSQLite bcvencrypt.c implementation.
package encrypt

import (
	"crypto/aes"
	"encoding/binary"
	"errors"
)

const KeySize = 16

// Transform applies the official cache-file transform in place. It is
// symmetric: applying it twice with the same key and cache offset restores the
// original bytes. The nonce is 16 zero bytes with the little-endian cache
// offset XORed into bytes 8..15, matching bcvIntEncrypt/bcvIntDecrypt.
func Transform(key []byte, cacheOffset int64, data []byte) error {
	if len(key) != KeySize {
		return errors.New("cloudsqlite encrypt: AES-128 key required")
	}
	if len(data)%aes.BlockSize != 0 {
		return errors.New("cloudsqlite encrypt: data must be AES block aligned")
	}
	// The pinned C implementation uses native-endian BCVGETU32/BCVPUTU32
	// words around the Rijndael tables. CloudSQLite's supported builds are
	// little-endian, so adapt each 32-bit word to crypto/aes byte order.
	nativeKey := reverseWords(key)
	nonce := make([]byte, aes.BlockSize)
	binary.LittleEndian.PutUint64(nonce[8:], uint64(cacheOffset))
	stream := make([]byte, aes.BlockSize)
	input := make([]byte, aes.BlockSize)
	blockCipher, err := aes.NewCipher(nativeKey)
	if err != nil {
		return err
	}
	for off := 0; off < len(data); off += aes.BlockSize {
		if off == 0 {
			copy(input, nonce)
		} else {
			copy(input, stream)
		}
		reverseWordsInPlace(input)
		blockCipher.Encrypt(input, input)
		copy(stream, input)
		reverseWordsInPlace(stream)
		for i := 0; i < aes.BlockSize; i++ {
			data[off+i] ^= stream[i]
		}
	}
	return nil
}

func reverseWords(in []byte) []byte {
	out := append([]byte(nil), in...)
	reverseWordsInPlace(out)
	return out
}

func reverseWordsInPlace(v []byte) {
	for i := 0; i+4 <= len(v); i += 4 {
		v[i], v[i+1], v[i+2], v[i+3] = v[i+3], v[i+2], v[i+1], v[i]
	}
}
