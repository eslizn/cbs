//go:build windows

package osvfs

import (
	"os"
	"syscall"
	"unsafe"
)

// Windows LockFileEx over SQLite's byte ranges. The whole-file range is
// used for the shared area and single bytes for reserved/pending, matching
// the Unix layout's semantics; LockFileEx requires 32-bit lengths, and the
// offsets exceed 4 GiB only for SHARED_FIRST, so split-range handling is
// applied there.
var (
	lockFileEx   = syscall.NewLazyDLL("kernel32.dll").NewProc("LockFileEx")
	unlockFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("UnlockFileEx")
)

const (
	lockfileExclusiveLock   = 0x2
	lockfileFailImmediately = 0x1
)

func lockRange(fd *os.File, start, length int64, exclusive bool) error {
	handle := fd.Fd()
	flags := uint32(lockfileFailImmediately)
	if exclusive {
		flags |= lockfileExclusiveLock
	}
	// LockFileEx takes the low/high 32 bits of the offset and length.
	lo, hi := uint32(start), uint32(start>>32)
	llenLo, llenHi := uint32(length), uint32(length>>32)
	r1, _, errno := lockFileEx.Call(
		handle, uintptr(flags), 0,
		uintptr(llenLo), uintptr(llenHi),
		uintptr(unsafe.Pointer(&syscall.Overlapped{Offset: lo, OffsetHigh: hi})),
	)
	if r1 == 0 {
		if errno == syscall.Errno(33) { // ERROR_LOCK_VIOLATION
			return errWouldBlock
		}
		return errno
	}
	return nil
}

func unlockRange(fd *os.File, start, length int64) error {
	handle := fd.Fd()
	lo, hi := uint32(start), uint32(start>>32)
	llenLo, llenHi := uint32(length), uint32(length>>32)
	r1, _, errno := unlockFileEx.Call(
		handle, 0,
		uintptr(llenLo), uintptr(llenHi),
		uintptr(unsafe.Pointer(&syscall.Overlapped{Offset: lo, OffsetHigh: hi})),
	)
	if r1 == 0 {
		// Unlocking a range that is not locked is a no-op for fcntl
		// (F_UNLCK); Windows reports ERROR_NOT_LOCKED instead. The lock
		// registry deliberately unlocks ranges conditionally, so treat the
		// "already unlocked" error as success.
		if errno == syscall.Errno(158) {
			return nil
		}
		return errno
	}
	return nil
}

func osReadLock(fd *os.File, start, length int64) error {
	return lockRange(fd, start, length, false)
}

func osWriteLock(fd *os.File, start, length int64) error {
	return lockRange(fd, start, length, true)
}

func osUnlockRange(fd *os.File, start, length int64) error {
	return unlockRange(fd, start, length)
}
