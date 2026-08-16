package osvfs

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eslizn/cbs/vfs"
)

// VFS implements vfs.VFS using the local file system.
type VFS struct {
	// Root, if non-empty, is the directory that all relative names resolve
	// against. An empty Root means names are interpreted as-is.
	Root string

	// MaxOpenFDs caps the per-File reader fd pool. Default 32.
	MaxOpenFDs int
}

// New returns a new local-fs VFS rooted at the given directory ("" = no
// rerooting; caller-supplied paths are used verbatim).
func New(root string) *VFS {
	return &VFS{Root: root, MaxOpenFDs: 32}
}

func (v *VFS) maxFDs() int {
	if v.MaxOpenFDs <= 0 {
		return 32
	}
	return v.MaxOpenFDs
}

// Open opens or creates a file according to flags.
func (v *VFS) Open(ctx context.Context, name string, flags vfs.OpenFlags) (vfs.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := v.FullPath(name)

	osFlags := 0
	switch {
	case flags&vfs.OpenReadWrite != 0:
		osFlags = os.O_RDWR
	case flags&vfs.OpenReadOnly != 0:
		osFlags = os.O_RDONLY
	default:
		osFlags = os.O_RDWR
	}
	if flags&vfs.OpenCreate != 0 {
		osFlags |= os.O_CREATE
	}
	if flags&vfs.OpenExclusive != 0 {
		osFlags |= os.O_EXCL
	}

	mode := os.FileMode(0o644)

	// Writer fd: always RW unless caller asked for read-only.
	writeFd, err := os.OpenFile(path, osFlags, mode)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, vfs.ErrNotFound
		}
		return nil, err
	}

	f := &File{
		path:          path,
		writeFd:       writeFd,
		osFlags:       osFlags,
		readOnly:      flags&vfs.OpenReadOnly != 0 && flags&vfs.OpenReadWrite == 0,
		maxFD:         v.maxFDs(),
		deleteOnClose: flags&vfs.OpenDeleteOnClose != 0,
	}
	return f, nil
}

// Delete removes a file. Idempotent: missing file returns nil.
func (v *VFS) Delete(_ context.Context, name string) error {
	err := os.Remove(v.FullPath(name))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Exists reports whether the file exists.
func (v *VFS) Exists(_ context.Context, name string) (bool, error) {
	_, err := os.Stat(v.FullPath(name))
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// FullPath resolves name against Root.
func (v *VFS) FullPath(name string) string {
	if v.Root == "" || filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(v.Root, name)
}

// Randomness fills p with cryptographic random bytes.
func (v *VFS) Randomness(p []byte) int {
	n, _ := rand.Read(p)
	return n
}

// Sleep blocks for d unless ctx is cancelled first.
func (v *VFS) Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CurrentTimeNanos returns wall-clock time in nanoseconds since epoch.
func (v *VFS) CurrentTimeNanos() int64 {
	return time.Now().UnixNano()
}

// File is the per-file handle.
type File struct {
	path string
	// osFlags is the flags the writer fd was opened with, kept so the file
	// can be transparently reopened when another process replaces it (e.g.
	// a WAL checkpoint that deletes and recreates the log).
	osFlags int

	poolMu sync.Mutex
	pool   []*os.File // idle reader fds
	nOut   int32      // currently borrowed reader fds (atomic for cheap reads)
	maxFD  int

	writeMu  sync.Mutex
	writeFd  *os.File
	readOnly bool

	lockMu    sync.Mutex
	lockLevel vfs.LockLevel

	closed        atomic.Bool
	deleteOnClose bool
}

// Close releases all fds and (if requested) deletes the file.
func (f *File) Close() error {
	if !f.closed.CompareAndSwap(false, true) {
		return nil
	}

	var firstErr error
	f.writeMu.Lock()
	if f.writeFd != nil {
		if err := f.writeFd.Close(); err != nil {
			firstErr = err
		}
		f.writeFd = nil
	}
	f.writeMu.Unlock()

	f.poolMu.Lock()
	for _, fd := range f.pool {
		if err := fd.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	f.pool = nil
	f.poolMu.Unlock()

	// Drop the process-wide lock registry reference for this handle.
	unregister(f)

	if f.deleteOnClose {
		if err := os.Remove(f.path); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// borrowReader returns an idle fd from the pool, opening a new one if the
// pool is empty and the cap allows. Otherwise blocks until one is returned
// or ctx is cancelled.
func (f *File) borrowReader(ctx context.Context) (*os.File, error) {
	for {
		if f.closed.Load() {
			return nil, vfs.ErrFileClosed
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		f.poolMu.Lock()
		if n := len(f.pool); n > 0 {
			fd := f.pool[n-1]
			f.pool = f.pool[:n-1]
			atomic.AddInt32(&f.nOut, 1)
			f.poolMu.Unlock()
			return fd, nil
		}
		out := atomic.LoadInt32(&f.nOut)
		if int(out) < f.maxFD {
			atomic.AddInt32(&f.nOut, 1)
			f.poolMu.Unlock()
			fd, err := os.OpenFile(f.path, os.O_RDONLY, 0)
			if err != nil {
				atomic.AddInt32(&f.nOut, -1)
				return nil, err
			}
			return fd, nil
		}
		f.poolMu.Unlock()

		// Pool exhausted; wait briefly and retry. This is intentionally
		// simple; under sustained pressure callers should raise MaxOpenFDs.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// returnReader puts a healthy fd back in the pool.
func (f *File) returnReader(fd *os.File) {
	f.poolMu.Lock()
	defer f.poolMu.Unlock()
	atomic.AddInt32(&f.nOut, -1)
	if f.closed.Load() {
		_ = fd.Close()
		return
	}
	f.pool = append(f.pool, fd)
}

// discardReader closes a reader fd that was already broken (e.g. by ctx
// cancellation) and decrements the out-counter without returning it to the
// pool.
func (f *File) discardReader(fd *os.File) {
	_ = fd.Close()
	atomic.AddInt32(&f.nOut, -1)
}
