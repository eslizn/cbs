//go:build windows

package cachefile

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

const directoryLockLength = 1

func acquireDirectoryLock(dir string, exclusive bool) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "daemon.lock.bcv"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, directoryLockLength, 0, &windows.Overlapped{}); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func releaseDirectoryLock(f *os.File) error {
	if f == nil {
		return nil
	}
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, directoryLockLength, 0, &windows.Overlapped{})
	return f.Close()
}
