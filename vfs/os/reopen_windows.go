//go:build windows

package osvfs

import "os"

// fileReplacementCheck exposes replacement detection + reopen for callers
// that keep a file open across other processes' checkpoint/reset cycles
// (engine/wal live refresh).
type fileReplacementCheck interface {
	// Replaced reports whether the path now refers to a different file
	// than the open writer fd (i.e. another process unlinked and recreated
	// the file). False on stat errors (treat as not replaced).
	Replaced() bool
	// Reopen re-opens the writer fd (and drops the reader pool) at the
	// current path so subsequent reads observe the new file.
	Reopen() error
}

// Replaced implements fileReplacementCheck. Windows stat results carry
// no inode identity, so replacement cannot be detected cheaply; report
// false (callers treat it as "not replaced").
func (f *File) Replaced() bool { return false }

// Reopen implements fileReplacementCheck.
func (f *File) Reopen() error {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	if f.writeFd != nil {
		_ = f.writeFd.Close()
		f.writeFd = nil
	}
	fd, err := os.OpenFile(f.path, f.osFlags, 0o644)
	if err != nil {
		return err
	}
	f.writeFd = fd
	f.dirSynced = false
	// Reader-pool fds point at the old file; drop them (re-opened lazily).
	f.poolMu.Lock()
	f.poolGen++
	for _, old := range f.pool {
		_ = old.Close()
	}
	f.pool = nil
	f.poolMu.Unlock()
	return nil
}
