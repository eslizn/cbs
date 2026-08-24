//go:build !aix && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package cachefile

import (
	"os"
	"path/filepath"
)

func acquireDirectoryLock(dir string, _ bool) (*os.File, error) {
	return os.OpenFile(filepath.Join(dir, "daemon.lock.bcv"), os.O_RDWR|os.O_CREATE, 0o600)
}

func releaseDirectoryLock(f *os.File) error {
	if f == nil {
		return nil
	}
	return f.Close()
}
