// Package cbs implements vfs.File on top of a CBS (Cloud Backed SQLite)
// container -- a manifest plus immutable cloud blocks.
//
// Read path: ReadAt translates a byte range into one or more block fetches
// via cache. Write path: WriteAt records bytes into per-block dirty buffers;
// missing bytes are lazily fetched and merged. Sync(SyncFull) hands the dirty
// set to upload.Uploader, which PUTs new blocks and PutIfMatches the manifest.
//
// Multi-writer rebase and OCC retry are implemented; see design 10 §4.
//
// The db is logically a contiguous file striped across
// BlockSize-aligned blocks listed in manifest.DBs[*].BlocksOrig.
package cbs

import (
	"context"
	"errors"
	"sync"

	"github.com/eslizn/cbs/cloud/cache"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/cloud/upload"
	"github.com/eslizn/cbs/cloud/upload/state"
	"github.com/eslizn/cbs/vfs"
)

// Sentinel errors.
var (
	ErrNotImplemented = errors.New("cbs: not implemented")
	ErrDBNotFound     = errors.New("cbs: db not found in manifest")
	ErrReadOnly       = errors.New("cbs: file opened read-only")
)

// Snapshot bundles the (manifest, db, cache) tuple a reader needs.
//
// All three values are owned by the caller (typically the connector /
// container layer). Snapshot is immutable: a new manifest after a remote
// commit yields a *new* Snapshot; existing readers continue to see their
// original blocks.
type Snapshot struct {
	Manifest *manifest.Manifest
	DB       *manifest.DB
	Cache    cache.Provider
}

// Options configures an Open call.
type Options struct {
	// ReadOnly forces the file to reject WriteAt / Truncate / Sync(SyncFull)
	// uploads. Default (zero value) is read-only to preserve default behaviour.
	ReadOnly bool

	// Uploader is invoked by Sync(SyncFull) to push dirty blocks + the
	// new manifest to the backend. Must be non-nil when ReadOnly is false.
	Uploader *upload.Uploader

	// Tracker (optional) persists commit-state.json on each Sync upload.
	// nil disables crash-recovery state -- used by tests that want a
	// stateless uploader.
	Tracker *state.Tracker

	// OnCommit is called after a successful upload so the embedder can
	// swap its in-memory snapshot, refresh catalog, etc. The new
	// manifest's ETag is already filled in.
	OnCommit func(newManifest *manifest.Manifest)
}

// File is a vfs.File over a CBS database.
type File struct {
	snap *Snapshot
	opts Options

	mu        sync.Mutex
	lockLevel vfs.LockLevel
	closed    bool

	// dirty maps blockIdx -> the entire BlockSize bytes of the block as it
	// will be after the in-progress transaction commits. Indexed lazily on
	// first WriteAt that touches each block.
	dirty map[int64][]byte

	// logicalSize is the file's logical size in bytes. Starts at FileSize()
	// derived from the manifest; WriteAt past EOF and Truncate adjust it.
	logicalSize int64
	sizeKnown   bool
}

// Open returns a File backed by snap.
func Open(snap *Snapshot, opts Options) (*File, error) {
	if snap == nil || snap.Manifest == nil || snap.DB == nil || snap.Cache == nil {
		return nil, errors.New("cbs: nil snapshot or component")
	}
	if !opts.ReadOnly && opts.Uploader == nil {
		return nil, errors.New("cbs: rw open requires Uploader")
	}
	return &File{
		snap:  snap,
		opts:  opts,
		dirty: make(map[int64][]byte),
	}, nil
}

// OpenReadOnly is a back-compat shorthand kept for tests / read-only
// integrations that don't supply Options. Equivalent to Open(snap, Options{
// ReadOnly: true}).
func OpenReadOnly(snap *Snapshot) (*File, error) {
	return Open(snap, Options{ReadOnly: true})
}

// Compile-time: File satisfies vfs.File.
var _ vfs.File = (*File)(nil)

// FileSize derives the logical db size from the manifest plus any growth
// from this transaction's WriteAt-past-EOF or Truncate.
//
// Note: the *logical* db size as SQLite sees it may be smaller than the
// raw block-aligned size when the last block is partially used. SQLite
// itself reads the exact size from the page-1 header field DBSizePages
// rather than from FileSize, so reporting block-aligned size here is fine
// for the read path.
func (f *File) FileSize(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, vfs.ErrFileClosed
	}
	if f.sizeKnown {
		return f.logicalSize, nil
	}
	bs := int64(f.snap.Manifest.BlockSize)
	return bs * int64(len(f.snap.DB.BlocksOrig)), nil
}

// ReadAt reads len(p) bytes at logical offset off, fetching whichever
// blocks the range crosses. Dirty blocks (this transaction's writes that
// have not yet been Sync'd) shadow the cached / cloud copy.
func (f *File) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, errors.New("cbs: negative offset")
	}

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return 0, vfs.ErrFileClosed
	}
	if len(p) == 0 {
		f.mu.Unlock()
		return 0, nil
	}
	snap := f.snap
	bs := int64(snap.Manifest.BlockSize)
	totalSize := f.totalSizeLocked(snap)
	f.mu.Unlock()

	if off >= totalSize {
		return 0, nil
	}

	written := 0
	cur := off
	end := off + int64(len(p))
	if end > totalSize {
		end = totalSize
	}

	for cur < end {
		blockIdx := cur / bs
		blockOff := cur % bs
		toCopy := bs - blockOff
		if cur+toCopy > end {
			toCopy = end - cur
		}

		// Dirty wins; copy under f.mu to avoid racing with concurrent WriteAt.
		f.mu.Lock()
		dbuf, isDirty := f.dirty[blockIdx]
		if isDirty {
			copy(p[written:written+int(toCopy)], dbuf[blockOff:blockOff+toCopy])
			f.mu.Unlock()
			written += int(toCopy)
			cur += toCopy
			continue
		}
		f.mu.Unlock()

		blocks := snap.DB.BlocksOrig
		if int(blockIdx) >= len(blocks) {
			// Sparse/grown block beyond manifest: zero-fill up to logical EOF.
			clear(p[written : written+int(toCopy)])
			written += int(toCopy)
			cur += toCopy
			continue
		}
		ref, err := snap.Cache.GetBlock(ctx, blocks[blockIdx], false)
		if err != nil {
			return written, err
		}
		// Defensive: backend may return short blocks if storage is
		// corrupt. Treat that as I/O error.
		if int64(len(ref.Data())) < blockOff+toCopy {
			ref.Release()
			return written, errors.New("cbs: short block")
		}
		copy(p[written:written+int(toCopy)], ref.Data()[blockOff:blockOff+toCopy])
		ref.Release()

		written += int(toCopy)
		cur += toCopy
	}
	return written, nil
}

// totalSizeLocked returns the larger of the manifest-derived and the writer-
// extended size. Caller must hold f.mu.
func (f *File) totalSizeLocked(snap *Snapshot) int64 {
	bs := int64(snap.Manifest.BlockSize)
	manSize := bs * int64(len(snap.DB.BlocksOrig))
	if f.sizeKnown {
		return f.logicalSize
	}
	// Account for dirty blocks that grew the file beyond the manifest.
	maxDirty := int64(0)
	for bidx := range f.dirty {
		if (bidx+1)*bs > maxDirty {
			maxDirty = (bidx + 1) * bs
		}
	}
	if maxDirty > manSize {
		return maxDirty
	}
	return manSize
}

// WriteAt records p at logical offset off into per-block dirty buffers.
// The bytes are held in memory until Sync(SyncFull) uploads them.
func (f *File) WriteAt(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if f.opts.ReadOnly {
		return 0, ErrReadOnly
	}
	if off < 0 {
		return 0, errors.New("cbs: negative offset")
	}

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return 0, vfs.ErrFileClosed
	}
	if len(p) == 0 {
		f.mu.Unlock()
		return 0, nil
	}
	snap := f.snap
	f.mu.Unlock()

	bs := int64(snap.Manifest.BlockSize)
	written := 0
	cur := off
	end := off + int64(len(p))

	for cur < end {
		blockIdx := cur / bs
		blockOff := cur % bs
		toCopy := bs - blockOff
		if cur+toCopy > end {
			toCopy = end - cur
		}

		dbuf, err := f.acquireDirty(ctx, snap, blockIdx)
		if err != nil {
			return written, err
		}
		f.mu.Lock()
		copy(dbuf[blockOff:blockOff+toCopy], p[written:written+int(toCopy)])
		f.mu.Unlock()

		written += int(toCopy)
		cur += toCopy
	}

	// Track logical growth.
	f.mu.Lock()
	if !f.sizeKnown {
		f.logicalSize = bs * int64(len(f.snap.DB.BlocksOrig))
		f.sizeKnown = true
	}
	if end > f.logicalSize {
		f.logicalSize = end
	}
	f.mu.Unlock()
	return written, nil
}

// acquireDirty returns the dirty buffer for blockIdx, materialising it on
// first touch. New blocks beyond the current EOF are zero-filled.
func (f *File) acquireDirty(ctx context.Context, snap *Snapshot, blockIdx int64) ([]byte, error) {
	f.mu.Lock()
	if buf, ok := f.dirty[blockIdx]; ok {
		f.mu.Unlock()
		return buf, nil
	}
	f.mu.Unlock()

	bs := int(snap.Manifest.BlockSize)
	buf := make([]byte, bs)

	// Seed with the current cached / cloud bytes so partial-block writes
	// preserve unchanged regions.
	blocks := snap.DB.BlocksOrig
	if int(blockIdx) < len(blocks) {
		ref, err := snap.Cache.GetBlock(ctx, blocks[blockIdx], false)
		if err != nil {
			return nil, err
		}
		copy(buf, ref.Data())
		ref.Release()
	}

	f.mu.Lock()
	// Re-check: another goroutine may have populated the buffer while we
	// fetched. If so, drop ours and use theirs.
	if existing, ok := f.dirty[blockIdx]; ok {
		f.mu.Unlock()
		return existing, nil
	}
	f.dirty[blockIdx] = buf
	f.mu.Unlock()
	return buf, nil
}

// Truncate adjusts the logical size. Shrinking discards trailing dirty
// blocks; growing leaves the new bytes zero (subsequent ReadAt fills with
// zeros for blocks past existing manifest entries).
func (f *File) Truncate(ctx context.Context, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.opts.ReadOnly {
		return ErrReadOnly
	}
	if size < 0 {
		return errors.New("cbs: negative truncate size")
	}

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return vfs.ErrFileClosed
	}
	snap := f.snap
	bs := int64(snap.Manifest.BlockSize)
	tailOff := size % bs
	_, tailDirty := f.dirty[size/bs]
	needFetch := tailOff != 0 && !tailDirty && int(size/bs) < len(snap.DB.BlocksOrig)
	f.mu.Unlock()

	if needFetch {
		if _, err := f.acquireDirty(ctx, snap, size/bs); err != nil {
			return err
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return vfs.ErrFileClosed
	}
	f.logicalSize = size
	f.sizeKnown = true
	// Discard dirty blocks past the new EOF (rounded up to next block).
	maxBlock := (size + bs - 1) / bs
	for bidx := range f.dirty {
		if bidx >= maxBlock {
			delete(f.dirty, bidx)
		}
	}
	// If shrinking into the middle of an existing block, zero its tail.
	if tailOff != 0 {
		if dbuf, ok := f.dirty[size/bs]; ok {
			clear(dbuf[tailOff:])
		}
	}
	return nil
}

// Sync commits the dirty set when SyncFull is requested. Partial Sync
// (SyncNormal / SyncDataOnly) is a no-op: the upload protocol is "all or
// nothing" at SyncFull boundaries.
func (f *File) Sync(ctx context.Context, flags vfs.SyncFlags) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return vfs.ErrFileClosed
	}
	if f.opts.ReadOnly {
		return nil
	}
	if flags != vfs.SyncFull {
		// Lower flags do not commit; we conservatively no-op.
		return nil
	}
	return f.flush(ctx)
}

// flush hands the dirty set to the uploader and swaps in the new snapshot
// on success. dirty is *cleared* whether the upload succeeds or not -- on
// failure the engine's pager is expected to roll back its own state and
// re-issue the work.
func (f *File) flush(ctx context.Context) error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return vfs.ErrFileClosed
	}
	snap := f.snap
	dirty := f.dirty
	// Compute dirty ranges before clearing the dirty map.
	dirtyRanges := make(map[int64][2]int64, len(dirty))
	for bidx, buf := range dirty {
		start, end, ok := dirtyRangeForBlock(buf, snap, bidx)
		if ok {
			dirtyRanges[bidx] = [2]int64{start, end}
		}
	}
	f.dirty = make(map[int64][]byte)
	logicalSize := f.logicalSize
	sizeKnown := f.sizeKnown
	f.sizeKnown = false
	f.logicalSize = 0
	bs := int64(snap.Manifest.BlockSize)
	curBlocks := len(snap.DB.BlocksOrig)
	f.mu.Unlock()

	// Compute target block count: enough to cover the largest dirty block
	// or the truncate size.
	logicalBlocks := 0
	if sizeKnown {
		logicalBlocks = int((logicalSize + bs - 1) / bs)
	}
	for bidx := range dirty {
		if int(bidx)+1 > logicalBlocks {
			logicalBlocks = int(bidx) + 1
		}
	}

	// Nothing to do: no dirty blocks AND the logical size still matches the
	// current manifest's block count (so no Truncate-only shrink either).
	if len(dirty) == 0 && (!sizeKnown || logicalBlocks == curBlocks) {
		return nil
	}

	out, err := f.opts.Uploader.Commit(ctx, &upload.CommitInput{
		Manifest:             snap.Manifest,
		DBID:                 snap.DB.DbID,
		Dirty:                dirty,
		DirtyRanges:          dirtyRanges,
		LogicalBlockCount:    logicalBlocks,
		HasLogicalBlockCount: sizeKnown,
		Tracker:              f.opts.Tracker,
	})
	if err != nil {
		return err
	}

	// Swap snapshot. The new DB pointer must reference the cloned manifest
	// (FindDBByID returns a stable pointer into newM.DBs).
	newDB := out.Manifest.FindDBByID(snap.DB.DbID)
	if newDB == nil {
		return errors.New("cbs: post-commit manifest is missing our db")
	}
	f.mu.Lock()
	f.snap = &Snapshot{
		Manifest: out.Manifest,
		DB:       newDB,
		Cache:    f.snap.Cache,
	}
	f.mu.Unlock()

	if f.opts.OnCommit != nil {
		f.opts.OnCommit(out.Manifest)
	}
	return nil
}

// Snapshot returns the File's current (manifest, db) view. Useful for tests
// and for the embedder to refresh after Sync.
func (f *File) CurrentSnapshot() *Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap
}

// SwapSnapshot replaces the File's view with snap. Used by the driver
// when it has detected the cloud manifest moved (other writer committed)
// and wants subsequent ReadAt / WriteAt to see the new state.
//
// Caller is responsible for ensuring no in-flight transaction holds
// dirty pages when calling SwapSnapshot -- the dirty buffer is dropped.
func (f *File) SwapSnapshot(snap *Snapshot) error {
	if snap == nil || snap.Manifest == nil || snap.DB == nil || snap.Cache == nil {
		return errors.New("cbs: nil snapshot or component")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return vfs.ErrFileClosed
	}
	if len(f.dirty) > 0 {
		return errors.New("cbs: cannot swap snapshot with dirty pages outstanding")
	}
	f.snap = snap
	f.sizeKnown = false
	f.logicalSize = 0
	return nil
}

// dirtyRange returns the byte range [start, end) within the given block that
// has actually been modified in this transaction. If the block is not dirty,
// returns (0, 0, false). The returned range may be adjusted to page-size
// boundaries for alignment with SQLite's page writes.
//
// If the full block was overwritten (e.g. new block beyond EOF), returns
// (0, blockSize, true).
func (f *File) dirtyRange(blockIdx int64) (int64, int64, bool) {
	f.mu.Lock()
	buf, ok := f.dirty[blockIdx]
	snap := f.snap
	f.mu.Unlock()
	if !ok {
		return 0, 0, false
	}

	bs := int64(snap.Manifest.BlockSize)
	blocks := snap.DB.BlocksOrig

	// If block is beyond original BlocksOrig, the whole block is new.
	if int(blockIdx) >= len(blocks) {
		return 0, bs, true
	}

	// Compare dirty buffer against original block content to find the
	// actually-modified range.
	// We cannot easily load the original block here (no cache access without
	// context), so we report full-block dirty if the block exists in BlocksOrig.
	// In practice, partial-block detection can be refined later.
	if len(buf) > 0 {
		return 0, int64(len(buf)), true
	}
	return 0, 0, false
}

// DirtyBlocks returns a copy of the current dirty block index set.
func (f *File) DirtyBlocks() map[int64][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[int64][]byte, len(f.dirty))
	for k, v := range f.dirty {
		clone := make([]byte, len(v))
		copy(clone, v)
		out[k] = clone
	}
	return out
}

// DirtyRange returns the byte range modified in the given dirty block.
// start and end are byte offsets within the block [0, blockSize).
// ok is false if the block is not dirty.
func (f *File) DirtyRange(blockIdx int64) (start int64, end int64, ok bool) {
	return f.dirtyRange(blockIdx)
}

// DirtyCount reports the number of uncommitted dirty blocks held in memory.
func (f *File) DirtyCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.dirty)
}

// IsBlockDirty reports whether blockIdx has an uncommitted dirty buffer.
func (f *File) IsBlockDirty(blockIdx int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.dirty[blockIdx]
	return ok
}

// dirtyRangeForBlock computes the byte range [start, end) within a dirty
// block buffer that actually differs from the original block. It references
// the snapshot's BlocksOrig to find the original BlockID.
func dirtyRangeForBlock(buf []byte, snap *Snapshot, blockIdx int64) (start int64, end int64, ok bool) {
	if len(buf) == 0 {
		return 0, 0, false
	}
	bs := int64(len(buf))
	blocks := snap.DB.BlocksOrig

	// If beyond original blocks, the whole block is new.
	if int(blockIdx) >= len(blocks) {
		return 0, bs, true
	}

	// We can't load the original block here (no context), so report full-block dirty
	// as a conservative default when the block exists in BlocksOrig.
	if blocks[blockIdx] != nil {
		return 0, bs, true
	}

	// Block didn't exist before (zero block), whole thing is new.
	return 0, bs, true
}

// SectorSize returns SQLite page size as the CBS "atomic unit". The pager
// uses this for SQLite's internal alignment logic; it does not affect
// correctness of our block-level operations.
func (f *File) SectorSize() int { return 4096 }

// DeviceCharacteristics advertises block-level atomicity and sequential
// preference. Cloud blocks are immutable once written, so atomic writes are
// inherent.
func (f *File) DeviceCharacteristics() vfs.DeviceFlags {
	return vfs.DCAtomic | vfs.DCSequential
}

// DiscardDirty drops any uncommitted dirty blocks and logical-size overrides,
// reverting the File view to its current committed snapshot.
func (f *File) DiscardDirty() {
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.dirty)
	f.sizeKnown = false
	f.logicalSize = 0
}

// Lock advances the in-memory lock state machine. CBS containers use
// optimistic concurrency at the manifest layer (not file locks) for
// cross-process / cross-writer coordination, so this is purely a
// session-local state record.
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
	if level >= vfs.SharedLock && f.lockLevel < vfs.SharedLock {
		if lifecycle, ok := f.snap.Cache.(cache.ReadLifecycle); ok {
			if err := lifecycle.BeginRead(ctx); err != nil {
				return err
			}
		}
	}
	f.lockLevel = level
	return nil
}

// Unlock downgrades the lock to level. level must be ≤ current level.
func (f *File) Unlock(ctx context.Context, level vfs.LockLevel) error {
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
	if level == vfs.NoLock && f.lockLevel >= vfs.SharedLock {
		if lifecycle, ok := f.snap.Cache.(cache.ReadLifecycle); ok {
			if err := lifecycle.EndRead(ctx); err != nil {
				return err
			}
		}
	}
	f.lockLevel = level
	return nil
}

// Close releases any cache pins this File still holds (none in read-only mode) and
// marks the File closed.
func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	var endErr error
	if f.lockLevel >= vfs.SharedLock {
		if lifecycle, ok := f.snap.Cache.(cache.ReadLifecycle); ok {
			endErr = lifecycle.EndRead(context.Background())
		}
		f.lockLevel = vfs.NoLock
	}
	return endErr
}

// ReplaceContent replaces the entire logical file content in memory by slicing
// data into BlockSize-byte zero-padded dirty buffers, avoiding redundant reads
// of superseded cloud blocks during in-place compaction (e.g. VACUUM).
func (f *File) ReplaceContent(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.opts.ReadOnly {
		return ErrReadOnly
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return vfs.ErrFileClosed
	}
	bs := int(f.snap.Manifest.BlockSize)
	next := make(map[int64][]byte)
	for off, bidx := 0, int64(0); off < len(data); off, bidx = off+bs, bidx+1 {
		buf := make([]byte, bs)
		copy(buf, data[off:])
		next[bidx] = buf
	}
	f.dirty = next
	f.logicalSize = int64(len(data))
	f.sizeKnown = true
	return nil
}
