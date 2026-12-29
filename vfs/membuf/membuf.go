// Package membuf provides a vfs.File over an in-memory []byte buffer.
//
// Read-only files are created with New; read-write files are created
// with NewRW. ReadAt is concurrent-safe. WriteAt / Truncate / Sync
// operate on the in-memory buffer with no disk I/O. Lock state follows
// the standard SQLite five-level state machine.
//
// Used by the cloud/kv subsystem (read-only bcv_kv.bcv) and by the
// :memory: connection path (read-write memfile).
package membuf

import (
	"context"
	"errors"
	"sync"

	"github.com/eslizn/cbs/vfs"
)

// ErrReadOnly is returned by mutating operations on a read-only File.
var ErrReadOnly = errors.New("membuf: file is read-only")

// File is a vfs.File backed by a single []byte buffer. Two modes:
//
//   - Read-only (New): WriteAt / Truncate return ErrReadOnly.
//   - Read-write (NewRW): WriteAt grows the buffer as needed; Truncate
//     shrinks or zero-extends.
type File struct {
	data []byte
	rw   bool // true for read-write files

	mu        sync.RWMutex
	lockLevel vfs.LockLevel
	closed    bool
}

// New wraps data as a read-only File. The slice is captured by reference;
// callers must not mutate it after handing it to New.
func New(data []byte) *File {
	return &File{data: data}
}

// NewRW creates a read-write in-memory file of the given initial size.
// The buffer auto-grows on writes beyond the current size.
func NewRW(size int64) *File {
	return &File{data: make([]byte, size), rw: true}
}

// Compile-time: File satisfies vfs.File.
var _ vfs.File = (*File)(nil)

func (f *File) FileSize(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.closed {
		return 0, vfs.ErrFileClosed
	}
	return int64(len(f.data)), nil
}

func (f *File) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, errors.New("membuf: negative offset")
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.closed {
		return 0, vfs.ErrFileClosed
	}
	if off >= int64(len(f.data)) {
		return 0, nil
	}
	n := copy(p, f.data[off:])
	return n, nil
}

func (f *File) WriteAt(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !f.rw {
		return 0, ErrReadOnly
	}
	if off < 0 {
		return 0, errors.New("membuf: negative offset")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, vfs.ErrFileClosed
	}
	need := off + int64(len(p))
	if need > int64(len(f.data)) {
		f.grow(need)
	}
	n := copy(f.data[off:], p)
	return n, nil
}

func (f *File) Truncate(ctx context.Context, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !f.rw {
		return ErrReadOnly
	}
	if size < 0 {
		return errors.New("membuf: negative truncate size")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return vfs.ErrFileClosed
	}
	if size <= int64(len(f.data)) {
		clear(f.data[size:])
		f.data = f.data[:size]
	} else {
		f.grow(size)
	}
	return nil
}

func (f *File) Sync(ctx context.Context, _ vfs.SyncFlags) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.closed {
		return vfs.ErrFileClosed
	}
	return nil // no-op: everything is in memory
}

func (f *File) SectorSize() int { return 4096 }

func (f *File) DeviceCharacteristics() vfs.DeviceFlags {
	return vfs.DCAtomic | vfs.DCSequential | vfs.DCBatchAtomic
}

func (f *File) Lock(ctx context.Context, level vfs.LockLevel) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if level > vfs.ExclusiveLock {
		return vfs.ErrInvalidLockTrans
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return vfs.ErrFileClosed
	}
	if level <= f.lockLevel {
		return nil
	}
	if level > f.lockLevel+1 && f.lockLevel != vfs.NoLock {
		return vfs.ErrInvalidLockTrans
	}
	f.lockLevel = level
	return nil
}

func (f *File) Unlock(_ context.Context, level vfs.LockLevel) error {
	if level > vfs.ExclusiveLock {
		return vfs.ErrInvalidLockTrans
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return vfs.ErrFileClosed
	}
	if level > f.lockLevel {
		return vfs.ErrInvalidLockTrans
	}
	f.lockLevel = level
	return nil
}

func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// grow extends f.data to at least targetLen bytes.
// Uses power-of-two growth with 4 MiB cap to avoid excessive copies for
// WAL-heavy write workloads. Must be called with f.mu held.
func (f *File) grow(targetLen int64) {
	if targetLen <= int64(cap(f.data)) {
		oldLen := len(f.data)
		f.data = f.data[:targetLen]
		clear(f.data[oldLen:])
		return
	}
	// Start at 64 KiB, double until we cover targetLen, cap at 4 MiB per growth.
	newCap := int64(cap(f.data))
	if newCap < 64*1024 {
		newCap = 64 * 1024
	}
	for newCap < targetLen {
		newCap *= 2
		if newCap > 4*1024*1024 {
			break
		}
	}
	if newCap < targetLen {
		newCap = targetLen
	}
	bigger := make([]byte, targetLen, newCap)
	copy(bigger, f.data)
	f.data = bigger
}
