//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package osvfs

import (
	"os"
	"syscall"
)

// fileReplacementCheck exposes replacement detection + reopen for callers
// that keep a file open across other processes' checkpoint/reset cycles
// (engine/wal live refresh).
type fileReplacementCheck interface {
	// Replaced reports whether the path now refers to a different inode
	// than the open writer fd (i.e. another process unlinked and recreated
	// the file). False on stat errors (treat as not replaced).
	Replaced() bool
	// Reopen re-opens the writer fd (and drops the reader pool) at the
	// current path so subsequent reads observe the new file.
	Reopen() error
}

// Replaced implements fileReplacementCheck.
func (f *File) Replaced() bool {
	f.writeMu.Lock()
	fd := f.writeFd
	if fd == nil {
		f.writeMu.Unlock()
		return false
	}
	fdInfo, err := fd.Stat()
	f.writeMu.Unlock()
	if err != nil {
		return false
	}
	pathInfo, err := os.Stat(f.path)
	if err != nil {
		return false
	}
	ps, ok1 := pathInfo.Sys().(*syscall.Stat_t)
	fs, ok2 := fdInfo.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 {
		return false
	}
	return ps.Dev != fs.Dev || ps.Ino != fs.Ino
}

// Reopen implements fileReplacementCheck.
func (f *File) Reopen() error {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	fd, err := os.OpenFile(f.path, f.osFlags, 0o644)
	if err != nil {
		return err
	}
	if f.writeFd != nil {
		_ = f.writeFd.Close()
	}
	f.writeFd = fd
	f.dirSynced = false
	// Reader-pool fds point at the old inode; drop idle ones and bump poolGen
	// so any currently borrowed reader fds close on return instead of re-pooling.
	f.poolMu.Lock()
	f.poolGen++
	for _, old := range f.pool {
		_ = old.Close()
	}
	f.pool = nil
	f.poolMu.Unlock()
	return nil
}
