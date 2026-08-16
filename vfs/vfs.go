// Package vfs is the cbs virtual file-system abstraction.
//
// VFS sits between the engine (pager / btree / wal) and the actual storage
// medium (local files, cloud-backed containers). All I/O goes through the
// File interface; the engine is unaware whether bytes live on disk or in
// remote object storage.
//
// All blocking I/O takes a context.Context. Cancellation must be observable:
// see the os subpackage for one approach.
//
// Reference: docs/design/06-vfs.md
package vfs

import (
	"context"
	"time"
)

// LockLevel is one of the five SQLite lock states.
//
// State machine:
//
//	NoLock → SharedLock → ReservedLock → PendingLock → ExclusiveLock
//	(upgrade-only along this chain; downgrade is permitted to any lower level)
type LockLevel uint8

const (
	NoLock        LockLevel = 0
	SharedLock    LockLevel = 1
	ReservedLock  LockLevel = 2
	PendingLock   LockLevel = 3
	ExclusiveLock LockLevel = 4
)

// String returns a human-readable name.
func (l LockLevel) String() string {
	switch l {
	case NoLock:
		return "NoLock"
	case SharedLock:
		return "Shared"
	case ReservedLock:
		return "Reserved"
	case PendingLock:
		return "Pending"
	case ExclusiveLock:
		return "Exclusive"
	default:
		return "<invalid>"
	}
}

// SyncFlags controls how Sync persists data.
type SyncFlags uint32

const (
	SyncNormal   SyncFlags = 0x00002 // data only
	SyncFull     SyncFlags = 0x00003 // data + metadata + parent dir fsync
	SyncDataOnly SyncFlags = 0x00010 // strict data sync (no metadata)
)

// DeviceFlags advertises page-level atomicity guarantees of the storage.
type DeviceFlags uint32

const (
	DCAtomic      DeviceFlags = 0x0001
	DCAtomic512   DeviceFlags = 0x0002
	DCAtomic1K    DeviceFlags = 0x0004
	DCAtomic2K    DeviceFlags = 0x0008
	DCAtomic4K    DeviceFlags = 0x0010
	DCAtomic8K    DeviceFlags = 0x0020
	DCAtomic16K   DeviceFlags = 0x0040
	DCAtomic32K   DeviceFlags = 0x0080
	DCAtomic64K   DeviceFlags = 0x0100
	DCSafeAppend  DeviceFlags = 0x0200
	DCSequential  DeviceFlags = 0x0400
	DCBatchAtomic DeviceFlags = 0x4000
)

// OpenFlags is the bit mask passed to VFS.Open.
type OpenFlags uint32

const (
	OpenReadOnly      OpenFlags = 0x00000001
	OpenReadWrite     OpenFlags = 0x00000002
	OpenCreate        OpenFlags = 0x00000004
	OpenExclusive     OpenFlags = 0x00000010
	OpenDeleteOnClose OpenFlags = 0x00000008
	OpenMainDB        OpenFlags = 0x00000100
	OpenWAL           OpenFlags = 0x00080000
	OpenWALIndex      OpenFlags = 0x00800000
	OpenJournal       OpenFlags = 0x00000800
)

// File is a handle to a single file (or its CBS-mapped equivalent).
//
// Concurrency: ReadAt may be called concurrently with itself; the
// implementation is responsible for honouring ctx cancellation per call
// without disrupting other concurrent calls.
// Write-side methods (WriteAt / Truncate / Sync / Lock / Unlock) are
// expected to be invoked serially on the same File from a single tx
// holding at least ReservedLock.
type File interface {
	ReadAt(ctx context.Context, p []byte, off int64) (int, error)
	WriteAt(ctx context.Context, p []byte, off int64) (int, error)
	Truncate(ctx context.Context, size int64) error
	Sync(ctx context.Context, flags SyncFlags) error
	FileSize(ctx context.Context) (int64, error)

	Lock(ctx context.Context, level LockLevel) error
	Unlock(ctx context.Context, level LockLevel) error

	SectorSize() int
	DeviceCharacteristics() DeviceFlags

	Close() error
}

// VFS is the file-system facade. Implementations provide OS-level file
// access (osvfs) or CBS-mapped block storage (cbs).
type VFS interface {
	// Open opens name with the given flags.
	Open(ctx context.Context, name string, flags OpenFlags) (File, error)
	// Delete removes name. Must be idempotent (no error when absent).
	Delete(ctx context.Context, name string) error
	// Exists reports whether name exists.
	Exists(ctx context.Context, name string) (bool, error)
	// FullPath returns the absolute path for name.
	FullPath(name string) string
	// Randomness fills p with up to len(p) pseudo-random bytes and returns
	// the number of bytes filled.
	Randomness(p []byte) int
	// Sleep pauses for at least d, respecting ctx cancellation.
	Sleep(ctx context.Context, d time.Duration) error
	// CurrentTimeNanos returns the current time in nanoseconds.
	CurrentTimeNanos() int64
}
