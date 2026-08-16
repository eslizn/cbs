//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package osvfs

import "os"

// Platforms without an implemented OS lock primitive keep the full
// in-process SQLite lock semantics; only cross-process arbitration is
// missing. Windows uses lock_windows.go instead.

func osReadLock(_ *os.File, _, _ int64) error  { return nil }
func osWriteLock(_ *os.File, _, _ int64) error { return nil }
func osUnlockRange(_ *os.File, _, _ int64) error {
	return nil
}
