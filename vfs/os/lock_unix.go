//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package osvfs

import (
	"os"
	"syscall"
	"unsafe"
)

// POSIX fcntl record locks on SQLite's byte ranges, so real SQLite
// processes and CBS processes contend on the same locks.

func setRangeLock(fd *os.File, start int64, length int64, typ int16) error {
	flock := &syscall.Flock_t{
		Type:   typ,
		Whence: 0, // SEEK_SET
		Start:  start,
		Len:    length,
	}
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd.Fd(), uintptr(syscall.F_SETLK), uintptr(unsafe.Pointer(flock)))
	if errno != 0 {
		if errno == syscall.EACCES || errno == syscall.EAGAIN {
			return errWouldBlock
		}
		return errno
	}
	return nil
}

func osReadLock(fd *os.File, start, length int64) error {
	return setRangeLock(fd, start, length, syscall.F_RDLCK)
}

func osWriteLock(fd *os.File, start, length int64) error {
	return setRangeLock(fd, start, length, syscall.F_WRLCK)
}

func osUnlockRange(fd *os.File, start, length int64) error {
	return setRangeLock(fd, start, length, syscall.F_UNLCK)
}
