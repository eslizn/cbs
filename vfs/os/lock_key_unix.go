//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package osvfs

import (
	"errors"
	"os"
	"syscall"
)

// fileKey derives the registry key from the file's (device, inode) identity.
func fileKey(path string) (key [2]uint64, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return key, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return key, errors.New("osvfs: unsupported platform stat")
	}
	return [2]uint64{uint64(stat.Dev), uint64(stat.Ino)}, nil
}
