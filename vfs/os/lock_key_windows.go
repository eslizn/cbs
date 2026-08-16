//go:build windows

package osvfs

import (
	"os"
	"path/filepath"
)

// fileKey on Windows falls back to the canonical absolute path (Windows has
// no portable inode; paths are case-insensitive, so lowercase them).
func fileKey(path string) (key [2]uint64, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return key, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return key, err
	}
	_ = info
	h := fnv1a(abs)
	return [2]uint64{h, uint64(len(abs))}, nil
}

func fnv1a(s string) uint64 {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		h ^= uint64(c)
		h *= 1099511628211
	}
	return h
}
