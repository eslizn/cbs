package osvfs

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/eslizn/cbs/vfs"
)

// This file implements the process-wide SQLite lock coordination layer.
//
// POSIX fcntl record locks are per-process: two handles to the same file in
// one process never contend at the OS level. SQLite solves this with an
// in-process lock table; CBS mirrors that here. The registry keeps one
// designated lock fd per file (per process), applies the OS byte-range locks
// for the aggregate of all local holders, and blocks a new acquisition until
// it is compatible with every other local holder (or the context expires).
// Cross-process contention is arbitrated by the OS locks, whose byte ranges
// match SQLite's so real SQLite processes contend too.

// SQLite's reserved byte layout (sqlite3.c).
const (
	pendingByte  = 0x40000000 // PENDING_BYTE
	reservedByte = pendingByte + 1
	sharedFirst  = pendingByte + 2
	sharedSize   = 510
)

// lockCompatible[held][requested] mirrors SQLite's lock compatibility:
// multiple SHARED holders are fine, a RESERVED holder admits new readers,
// the PENDING state admits nobody new, and EXCLUSIVE admits nobody.
var lockCompatible = [5][5]bool{
	vfs.NoLock:        {true, true, true, true, true},
	vfs.SharedLock:    {true, true, true, true, false},
	vfs.ReservedLock:  {true, true, false, false, false},
	vfs.PendingLock:   {true, false, false, false, false},
	vfs.ExclusiveLock: {true, false, false, false, false},
}

// lockEntry is the per-file registry state for one process.
type lockEntry struct {
	mu     sync.Mutex
	ch     chan struct{} // closed + replaced on every state change (broadcast)
	owners map[*File]vfs.LockLevel
	// handles tracks every handle that has registered with the entry; refs
	// mirrors len(handles) so the entry (and its lock fd) survives until the
	// last handle closes, even if a registration never completed a lock.
	handles map[*File]struct{}
	lockFd  *os.File // designated fd for OS byte-range locks
	// osLevel is the aggregate lock level last applied to lockFd. The OS
	// byte-range lock state only ever changes through applyOSLocks while
	// holding mu, so it can be reconciled incrementally across transitions.
	osLevel vfs.LockLevel
	refs    int
}

var (
	registryMu sync.Mutex
	registry   = make(map[[2]uint64]*lockEntry) // key: (dev, ino)
)

// registryEntry returns (creating if needed) the lock entry for the file.
// The dedicated lock fd is opened read-write so every lock phase can be
// applied; on read-only files the OS part degrades gracefully.
func registryEntry(file *File) (*lockEntry, error) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if file.lockEnt != nil {
		return file.lockEnt, nil
	}
	key, err := fileKey(file.path)
	if err != nil {
		return nil, err
	}
	if entry, ok := registry[key]; ok {
		// Register the handle once; refs counts handles, not lock
		// acquisitions.
		entry.mu.Lock()
		if _, exists := entry.handles[file]; !exists {
			entry.handles[file] = struct{}{}
			entry.refs++
		}
		entry.mu.Unlock()
		file.lockKey = key
		file.lockEnt = entry
		return entry, nil
	}
	lockFd, err := os.OpenFile(file.path, os.O_RDWR, 0)
	if err != nil {
		// Read-only file: fall back to a read-only fd; write-lock phases
		// will be rejected by the OS and degrade to in-process-only.
		lockFd, err = os.Open(file.path)
		if err != nil {
			return nil, err
		}
	}
	entry := &lockEntry{
		ch:      make(chan struct{}),
		owners:  make(map[*File]vfs.LockLevel),
		handles: make(map[*File]struct{}),
		lockFd:  lockFd,
		refs:    1,
	}
	entry.handles[file] = struct{}{}
	registry[key] = entry
	file.lockKey = key
	file.lockEnt = entry
	return entry, nil
}

// unregister removes one reference; the entry (and its lock fd) is torn
// down when the last local handle closes. If this handle still held a lock
// while other handles remain open, downgrade OS locks and wake local waiters.
func unregister(file *File) {
	registryMu.Lock()
	defer registryMu.Unlock()
	entry := file.lockEnt
	key := file.lockKey
	if entry == nil {
		return
	}
	file.lockEnt = nil
	entry.mu.Lock()
	_, hadOwner := entry.owners[file]
	delete(entry.owners, file)
	if _, exists := entry.handles[file]; exists {
		delete(entry.handles, file)
		entry.refs--
	}
	if entry.refs <= 0 {
		if registry[key] == entry {
			delete(registry, key)
		}
		if entry.lockFd != nil {
			_ = entry.lockFd.Close()
			entry.lockFd = nil
		}
		entry.notifyLocked()
	} else if hadOwner {
		to := aggregateLevel(entry, nil)
		_ = applyOSLocks(entry.lockFd, entry.osLevel, to)
		entry.osLevel = to
		entry.notifyLocked()
	}
	entry.mu.Unlock()
}

// aggregateLevel returns the strongest level held by any local owner.
func aggregateLevel(entry *lockEntry, exclude *File) vfs.LockLevel {
	max := vfs.NoLock
	for file, level := range entry.owners {
		if file == exclude {
			continue
		}
		if level > max {
			max = level
		}
	}
	return max
}

// acquireLock grants file the given level once it is compatible with every
// other local holder, applying the OS byte-range locks for the new
// aggregate. The caller (File.Lock) already enforced per-handle transition
// rules.
func acquireLock(ctx context.Context, file *File, level vfs.LockLevel) error {
	entry, err := registryEntry(file)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	for {
		blocked := false
		for owner, held := range entry.owners {
			if owner == file {
				continue
			}
			if !lockCompatible[held][level] {
				blocked = true
				break
			}
		}
		if !blocked {
			break
		}
		ch := entry.ch
		entry.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
		entry.mu.Lock()
	}
	prevLevel, hadPrev := entry.owners[file]
	restoreOwnerLocked := func() {
		if hadPrev {
			entry.owners[file] = prevLevel
		} else {
			delete(entry.owners, file)
		}
		entry.notifyLocked()
	}
	entry.owners[file] = level
	// The OS byte-range lock may be held by another PROCESS; F_SETLK is
	// non-blocking, so poll until it succeeds or the context expires. The
	// in-process compatibility wait above already serialized local owners.
	for {
		from := entry.osLevel
		to := aggregateLevel(entry, nil)
		err := applyOSLocks(entry.lockFd, from, to)
		if err == nil {
			entry.osLevel = to
			break
		}
		if !errors.Is(err, errWouldBlock) {
			restoreOwnerLocked()
			entry.mu.Unlock()
			return err
		}
		ch := entry.ch
		entry.mu.Unlock()
		timer := time.NewTimer(time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			entry.mu.Lock()
			restoreOwnerLocked()
			entry.mu.Unlock()
			return ctx.Err()
		case <-ch:
			timer.Stop()
			entry.mu.Lock()
		case <-timer.C:
			entry.mu.Lock()
		}
	}
	entry.notifyLocked()
	entry.mu.Unlock()
	return nil
}

// releaseLock downgrades file to level (≤ its current level) and re-applies
// the OS locks for the new aggregate.
func releaseLock(file *File, level vfs.LockLevel) error {
	registryMu.Lock()
	entry := file.lockEnt
	registryMu.Unlock()
	if entry == nil {
		key, err := fileKey(file.path)
		if err != nil {
			return err
		}
		registryMu.Lock()
		entry = registry[key]
		registryMu.Unlock()
		if entry == nil {
			return nil
		}
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	from := entry.osLevel
	if level == vfs.NoLock {
		delete(entry.owners, file)
	} else {
		entry.owners[file] = level
	}
	to := aggregateLevel(entry, nil)
	if err := applyOSLocks(entry.lockFd, from, to); err != nil {
		return err
	}
	entry.osLevel = to
	entry.notifyLocked()
	return nil
}

// notifyLocked broadcasts a state change. Caller holds entry.mu.
func (entry *lockEntry) notifyLocked() {
	close(entry.ch)
	entry.ch = make(chan struct{})
}

// applyOSLocks transitions the OS byte-range locks from the currently
// applied aggregate (from) to the target aggregate (to) on the dedicated
// lock fd. Ranges are only touched when their membership changes between
// the two levels, so repeated transitions stay idempotent on both fcntl
// (Linux, where re-locking a held range is a no-op) and LockFileEx
// (Windows, where re-locking an overlapping range fails even on the same
// handle).
func applyOSLocks(fd *os.File, from, to vfs.LockLevel) error {
	if fd == nil {
		return nil
	}
	// Downgrade the shared range first: an EXCLUSIVE holder must drop its
	// write lock before a lower level re-acquires the range as a read lock.
	if from >= vfs.ExclusiveLock && to < vfs.ExclusiveLock {
		if err := osUnlockRange(fd, sharedFirst, sharedSize); err != nil {
			return err
		}
	}
	if from >= vfs.PendingLock && to < vfs.PendingLock {
		if err := osUnlockRange(fd, pendingByte, 1); err != nil {
			return err
		}
	}
	if from >= vfs.ReservedLock && to < vfs.ReservedLock {
		if err := osUnlockRange(fd, reservedByte, 1); err != nil {
			return err
		}
	}
	if from >= vfs.SharedLock && to < vfs.SharedLock {
		if err := osUnlockRange(fd, sharedFirst, sharedSize); err != nil {
			return err
		}
	}
	if to >= vfs.ExclusiveLock && from < vfs.ExclusiveLock {
		// Promote the shared range read lock to a write lock. POSIX fcntl
		// converts the lock in place; Windows LockFileEx rejects re-locking
		// an overlapping range even from the same handle, so the read lock
		// is released first. Restore the read lock if write lock contention
		// blocks promotion so held SHARED ownership is never lost mid-poll.
		if from >= vfs.SharedLock {
			if err := osUnlockRange(fd, sharedFirst, sharedSize); err != nil {
				return err
			}
		}
		if err := osWriteLock(fd, sharedFirst, sharedSize); err != nil {
			if from >= vfs.SharedLock {
				_ = osReadLock(fd, sharedFirst, sharedSize)
			}
			return err
		}
	} else if to >= vfs.SharedLock && from < vfs.SharedLock {
		if err := osReadLock(fd, sharedFirst, sharedSize); err != nil {
			return err
		}
	}
	if to >= vfs.ReservedLock && from < vfs.ReservedLock {
		if err := osWriteLock(fd, reservedByte, 1); err != nil {
			return err
		}
	}
	if to >= vfs.PendingLock && from < vfs.PendingLock {
		if err := osWriteLock(fd, pendingByte, 1); err != nil {
			return err
		}
	}
	// A downgrade from EXCLUSIVE to a level that still includes SHARED
	// re-acquires the range as a read lock.
	if to >= vfs.SharedLock && to < vfs.ExclusiveLock && from >= vfs.ExclusiveLock {
		if err := osReadLock(fd, sharedFirst, sharedSize); err != nil {
			return err
		}
	}
	return nil
}
