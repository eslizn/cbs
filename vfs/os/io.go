package osvfs

import (
	"context"
	"os"
	"sync/atomic"

	"github.com/eslizn/cbs/vfs"
)

// atomicBool is a tiny alias to keep the watcher goroutines readable.
type atomicBool = atomic.Bool

// ReadAt reads len(p) bytes at off using a borrowed reader fd. ctx
// cancellation closes only the borrowed fd, leaving other concurrent ReadAt
// calls untouched .
func (f *File) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if f.closed.Load() {
		return 0, vfs.ErrFileClosed
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	fd, gen, err := f.borrowReader(ctx)
	if err != nil {
		return 0, err
	}

	if ctx.Done() == nil {
		n, err := fd.ReadAt(p, off)
		f.returnReader(fd, gen)
		return n, err
	}

	// Cancellation watcher: closing fd forces pread64 to return EBADF.
	//
	// We use stopCh to make the wakeup deterministic: ReadAt's main path
	// closes stopCh, then waits on watcherDone. This way, when ReadAt
	// proceeds past the wait, we know the watcher will not (cannot) close
	// the fd anymore, so it is safe to either discard (cancelled) or return
	// the fd to the pool.
	stopCh := make(chan struct{})
	watcherDone := make(chan struct{})
	var fdClosed atomicBool
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			fdClosed.Store(true)
			_ = fd.Close()
		case <-stopCh:
		}
	}()

	n, err := fd.ReadAt(p, off)
	close(stopCh)
	<-watcherDone

	if fdClosed.Load() {
		// Watcher closed the fd; do not return it to the pool.
		f.discardReader(fd)
		// Prefer ctx.Err() when available, since EBADF here is the
		// consequence of cancellation, not a real I/O failure.
		if cerr := ctx.Err(); cerr != nil {
			return n, cerr
		}
		return n, err
	}

	if err != nil {
		// Read error short of cancellation: the fd itself is fine
		// (e.g. read past EOF). Return it to the pool.
		f.returnReader(fd, gen)
		return n, err
	}
	f.returnReader(fd, gen)
	return n, nil
}

// WriteAt writes len(p) bytes at off through the writer fd. Cancellation
// closes the writer fd and marks the file as no longer usable.
func (f *File) WriteAt(ctx context.Context, p []byte, off int64) (int, error) {
	if f.closed.Load() {
		return 0, vfs.ErrFileClosed
	}
	if f.readOnly {
		return 0, os.ErrPermission
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	fd := f.writeFd
	if fd == nil {
		return 0, vfs.ErrFileClosed
	}
	if ctx.Done() == nil {
		return fd.WriteAt(p, off)
	}

	stopCh := make(chan struct{})
	watcherDone := make(chan struct{})
	var fdClosed atomicBool
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			fdClosed.Store(true)
			_ = fd.Close()
		case <-stopCh:
		}
	}()

	n, err := fd.WriteAt(p, off)
	close(stopCh)
	<-watcherDone

	if fdClosed.Load() {
		f.writeFd = nil
		f.closed.Store(true)
		if cerr := ctx.Err(); cerr != nil {
			return n, cerr
		}
		return n, err
	}
	return n, err
}

// Truncate adjusts the file size to size. Same cancellation semantics as
// WriteAt: cancellation invalidates the writer fd.
func (f *File) Truncate(ctx context.Context, size int64) error {
	if f.closed.Load() {
		return vfs.ErrFileClosed
	}
	if f.readOnly {
		return os.ErrPermission
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	fd := f.writeFd
	if fd == nil {
		return vfs.ErrFileClosed
	}
	if ctx.Done() == nil {
		return fd.Truncate(size)
	}
	stopCh := make(chan struct{})
	watcherDone := make(chan struct{})
	var fdClosed atomicBool
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			fdClosed.Store(true)
			_ = fd.Close()
		case <-stopCh:
		}
	}()
	err := fd.Truncate(size)
	close(stopCh)
	<-watcherDone

	if fdClosed.Load() {
		f.writeFd = nil
		f.closed.Store(true)
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return err
	}
	return err
}

// Sync flushes pending writes. Honours SyncFull by also fsyncing the parent
// directory (so a rename / new-file becomes durable).
func (f *File) Sync(ctx context.Context, flags vfs.SyncFlags) error {
	if f.closed.Load() {
		return vfs.ErrFileClosed
	}
	if f.readOnly {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	fd := f.writeFd
	if fd == nil {
		return vfs.ErrFileClosed
	}
	if err := fd.Sync(); err != nil {
		return err
	}
	if flags&vfs.SyncFull == vfs.SyncFull && !f.dirSynced {
		// fsync parent dir once per opened/reopened inode.
		dir, err := os.Open(parentDir(f.path))
		if err != nil {
			return err
		}
		defer dir.Close()
		_ = dir.Sync()
		f.dirSynced = true
	}
	return nil
}

// FileSize returns the current file size in bytes. It stats the open
// descriptor rather than the path so a file unlinked or replaced by another
// process (e.g. a WAL checkpoint) keeps reporting its own size.
func (f *File) FileSize(ctx context.Context) (int64, error) {
	if f.closed.Load() {
		return 0, vfs.ErrFileClosed
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	fd := f.writeFd
	if fd == nil {
		return 0, vfs.ErrFileClosed
	}
	st, err := fd.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// SectorSize returns 4096 (typical block-device sector for ext4 / page size
// for SQLite).
func (f *File) SectorSize() int { return 4096 }

// DeviceCharacteristics advertises sequential-friendly + 4K-atomic.
func (f *File) DeviceCharacteristics() vfs.DeviceFlags {
	return vfs.DCAtomic | vfs.DCSequential
}

func parentDir(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' || p[i] == '\\' {
			if i == 0 {
				return p[:1]
			}
			return p[:i]
		}
	}
	return "."
}
