package osvfs

import (
	"context"
	"errors"

	"github.com/eslizn/cbs/vfs"
)

// errLockBusy is returned when the OS refuses a non-blocking lock upgrade.
// The registry treats it as a transient contention signal.
var errLockBusy = errors.New("osvfs: lock busy")

// errWouldBlock reports an OS-level lock conflict. It is assigned per
// platform (fcntl EACCES/EAGAIN, LockFileEx ERROR_LOCK_VIOLATION) and used
// to distinguish contention from hard errors.
var errWouldBlock = errLockBusy

// Lock advances the SQLite lock state machine and acquires the
// corresponding advisory operating-system lock. The lock layer coordinates
// same-process handles through a per-file registry and applies fcntl /
// LockFileEx byte-range locks matching SQLite's layout, so independent
// connections (and independent processes, including real SQLite) observe
// writer contention.
//
// Transition rules
//
//	NoLock → SharedLock → ReservedLock → PendingLock → ExclusiveLock
//	(monotonic; downgrades to any lower level are allowed via Unlock)
func (f *File) Lock(ctx context.Context, level vfs.LockLevel) error {
	if f.closed.Load() {
		return vfs.ErrFileClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if level > vfs.ExclusiveLock {
		return vfs.ErrInvalidLockTrans
	}

	f.lockMu.Lock()
	defer f.lockMu.Unlock()

	if level <= f.lockLevel {
		// Already at this level or higher; no-op (SQLite VFS callers
		// frequently re-Lock at the same level).
		return nil
	}
	// Only allow strict upgrades along the chain (or direct jump from NoLock).
	if level > f.lockLevel+1 && f.lockLevel != vfs.NoLock {
		return vfs.ErrInvalidLockTrans
	}
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	if err := acquireLock(ctx, f, level); err != nil {
		return err
	}
	f.lockLevel = level
	return nil
}

// Unlock downgrades the lock to level. level must be ≤ current level.
// Unlock ignores context cancellation and writer-fd cancellation (f.closed
// before Close's f.cleaned) so deferred cleanup reliably releases held locks
// even after a request times out, and is a no-op when already at the target.
func (f *File) Unlock(_ context.Context, level vfs.LockLevel) error {
	if f.cleaned.Load() {
		return vfs.ErrFileClosed
	}
	if level > vfs.ExclusiveLock {
		return vfs.ErrInvalidLockTrans
	}

	f.lockMu.Lock()
	defer f.lockMu.Unlock()

	if level > f.lockLevel {
		return vfs.ErrInvalidLockTrans
	}
	if level == f.lockLevel {
		return nil
	}
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	if err := releaseLock(f, level); err != nil {
		return err
	}
	f.lockLevel = level
	return nil
}
