//go:build linux

package osvfs

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Open File Description locks (F_OFD_SETLK, Linux 3.15+) bind SQLite byte-range
// locks to the designated lock fd rather than the process PID, so closing any
// other fd to the same inode in this process never drops held locks while still
// contending with cross-process sqlite3 POSIX locks. On older kernels or
// filesystems that return EINVAL for F_OFD_SETLK, fall back to F_SETLK.

var fcntlFlockFn = unix.FcntlFlock

func setRangeLock(fd *os.File, start int64, length int64, typ int16) error {
	return setRangeLockCmd(fd, unix.F_OFD_SETLK, start, length, typ)
}

func setRangeLockCmd(fd *os.File, cmd int, start int64, length int64, typ int16) error {
	flock := &unix.Flock_t{
		Type:   typ,
		Whence: 0, // SEEK_SET
		Start:  start,
		Len:    length,
	}
	err := fcntlFlockFn(fd.Fd(), cmd, flock)
	if err == syscall.EINVAL && cmd == unix.F_OFD_SETLK {
		err = fcntlFlockFn(fd.Fd(), unix.F_SETLK, flock)
	}
	if err != nil {
		if err == syscall.EACCES || err == syscall.EAGAIN {
			return errWouldBlock
		}
		return err
	}
	return nil
}

func osReadLock(fd *os.File, start, length int64) error {
	return setRangeLock(fd, start, length, unix.F_RDLCK)
}

func osWriteLock(fd *os.File, start, length int64) error {
	return setRangeLock(fd, start, length, unix.F_WRLCK)
}

func osUnlockRange(fd *os.File, start, length int64) error {
	return setRangeLock(fd, start, length, unix.F_UNLCK)
}
