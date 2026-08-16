// Package faultvfs wraps a vfs.VFS with deterministic failure injection
// for crash-recovery tests. It is test-only infrastructure: production
// code never imports it.
package faultvfs

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/eslizn/cbs/vfs"
)

// Injector holds the armed failure conditions. It is safe for concurrent
// use; tests typically arm a condition, run the operation under test, and
// disarm.
type Injector struct {
	// FailSync makes every Sync call fail while true.
	FailSync atomic.Bool

	// FailWrites makes every WriteAt call fail while true.
	FailWrites atomic.Bool

	// FailReads makes every ReadAt call fail while true.
	FailReads atomic.Bool

	// FailWriteRange fails writes whose byte range overlaps [From, To).
	FailWriteRange atomic.Bool
	RangeFrom      atomic.Int64
	RangeTo        atomic.Int64

	// Fails counts injected failures (atomic).
	Fails atomic.Int64
}

// VFS is a vfs.VFS whose opened files carry the injector.
type VFS struct {
	inner vfs.VFS
	inj   *Injector
}

// New wraps inner with the given injector.
func New(inner vfs.VFS, inj *Injector) *VFS {
	return &VFS{inner: inner, inj: inj}
}

// Open implements vfs.VFS.
func (v *VFS) Open(ctx context.Context, path string, flags vfs.OpenFlags) (vfs.File, error) {
	f, err := v.inner.Open(ctx, path, flags)
	if err != nil {
		return nil, err
	}
	return &File{File: f, inj: v.inj}, nil
}

// File wraps a vfs.File with the injector's failure conditions.
type File struct {
	vfs.File
	inj *Injector
}

var errInjected = errors.New("faultvfs: injected failure")

// Sync fails while FailSync is armed.
func (f *File) Sync(ctx context.Context, flags vfs.SyncFlags) error {
	if f.inj.FailSync.Load() {
		f.inj.Fails.Add(1)
		return errInjected
	}
	return f.File.Sync(ctx, flags)
}

// WriteAt fails while FailWrites is armed or the range overlaps the armed
// write range.
func (f *File) WriteAt(ctx context.Context, p []byte, off int64) (int, error) {
	if f.inj.FailWrites.Load() {
		f.inj.Fails.Add(1)
		return 0, errInjected
	}
	if f.inj.FailWriteRange.Load() {
		from := f.inj.RangeFrom.Load()
		to := f.inj.RangeTo.Load()
		if off < to && off+int64(len(p)) > from {
			f.inj.Fails.Add(1)
			return 0, errInjected
		}
	}
	return f.File.WriteAt(ctx, p, off)
}

// ReadAt fails while FailReads is armed.
func (f *File) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if f.inj.FailReads.Load() {
		f.inj.Fails.Add(1)
		return 0, errInjected
	}
	return f.File.ReadAt(ctx, p, off)
}
