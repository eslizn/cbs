package pager

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/wal"
)

// TxMode is the transaction kind passed to Begin.
type TxMode uint8

const (
	TxRead TxMode = iota
	TxWrite
)

// Sentinel write-side errors.
var (
	ErrTxClosed     = errors.New("pager: tx closed")
	ErrTxReadOnly   = errors.New("pager: write on read-only tx")
	ErrWriterBusy   = errors.New("pager: another write tx is active")
	ErrNoWAL        = errors.New("pager: pager opened without WAL; cannot Begin write")
	ErrMaxPageCount = errors.New("pager: maximum page count exceeded")
)

// WriteOpts configures a writeable Pager.
type WriteOpts struct {
	// WAL is the WAL log used to capture dirty pages on commit. nil means
	// "read-only pager" (the default produced by New).
	WAL *wal.File

	// DirectWrite, when true, writes dirty pages directly to the backing
	// file on commit, bypassing WAL framing, checksums, and commit markers.
	// Use only for in-memory databases where durability is irrelevant.
	DirectWrite bool

	// Cache configures the bounded clean-page cache. A zero value uses the
	// default policy (64 slots and 4 MiB).
	Cache CacheConfig

	// MaxPageCount limits allocation beyond the current high-water mark.
	// Zero uses SQLite's maximum page number.
	MaxPageCount PageNo
}

// NewWithWAL is the write-capable constructor. It produces a Pager that:
//
//   - returns the latest committed view via ReadPage (transparently merging
//     committed WAL frames over the main file), and
//   - supports Begin(TxWrite) for write transactions whose dirty pages flow
//     through WAL on Commit.
//
// When opts.DirectWrite is true, WAL may be nil: dirty pages are written
// directly to the backing file on commit. This mode is for in-memory or
// ephemeral databases where crash recovery is unnecessary.
//
// Single-writer: at most one TxWrite may be in flight; concurrent Begin
// returns ErrWriterBusy.
func NewWithWAL(file vfsFile, pageSize, reservedPerPage int, opts WriteOpts) (*WriteablePager, error) {
	if pageSize <= 0 {
		return nil, ErrInvalidPageNo
	}
	return &WriteablePager{
		file:            file,
		pageSize:        pageSize,
		reservedPerPage: reservedPerPage,
		wal:             opts.WAL,
		directWrite:     opts.DirectWrite,
		maxPageCount:    opts.MaxPageCount,
		cacheCfg:        opts.Cache,
		cache:           newPageCache(opts.Cache),
	}, nil
}

// vfsFile is the small subset of vfs.File the pager uses. We avoid importing
// vfs here to keep this file focused on tx semantics; the concrete type
// passed in is always *vfs.File.
type vfsFile interface {
	ReadAt(ctx context.Context, p []byte, off int64) (int, error)
	WriteAt(ctx context.Context, p []byte, off int64) (int, error)
	Truncate(ctx context.Context, size int64) error
	FileSize(ctx context.Context) (int64, error)
	Close() error
}

// WriteablePager is the write-capable pager. It implements the Pager
// interface for reads, plus Begin / Tx for writes.
type WriteablePager struct {
	file            vfsFile
	pageSize        int
	reservedPerPage int
	wal             *wal.File
	// secureDelete zeroes freed page content before it is chained into the
	// freelist (PRAGMA secure_delete, connection-local).
	secureDelete bool
	// bDoTruncate is set by auto-vacuum steps; the committed database size
	// (page-1 header offset 28) shrinks accordingly at commit.
	bDoTruncate  bool
	directWrite  bool
	maxPageCount PageNo
	cacheCfg     CacheConfig

	cache         pageCache // clean page & parsed B-tree page cache
	walCacheMu    sync.Mutex
	walCacheStamp wal.StateStamp
	walCacheInit  bool
	mu            sync.Mutex
	writerTx      *Tx
}

const defaultMaxPageCount = PageNo(^uint32(0) - 1)

// Compile-time: Pager interface satisfied.
var _ Pager = (*WriteablePager)(nil)

// Compile-time: BTreePageCacher interface satisfied.
var _ BTreePageCacher = (*WriteablePager)(nil)

// DirectWriter is an optional capability implemented by pagers that
// support direct-write mode (no WAL). Callers (e.g. the query planner)
// can type-assert pager.Pager against this interface to discover
// whether in-memory optimisations are safe, without depending on the
// concrete WriteablePager type.
type DirectWriter interface {
	IsDirectWrite() bool
}

// Compile-time: DirectWriter and CacheInvalidator satisfied.
var (
	_ DirectWriter     = (*WriteablePager)(nil)
	_ CacheInvalidator = (*WriteablePager)(nil)
)

// SetSecureDelete toggles content zeroing for freed pages.
func (p *WriteablePager) SetSecureDelete(on bool) {
	p.mu.Lock()
	p.secureDelete = on
	p.mu.Unlock()
}

func (p *WriteablePager) isSecureDelete() bool {
	p.mu.Lock()
	on := p.secureDelete
	p.mu.Unlock()
	return on
}

// SetMaxPageCount applies the SQLite maximum page number for future tail
// allocations. Freelist reuse remains allowed below the limit.
func (p *WriteablePager) SetMaxPageCount(max PageNo) {
	if max == 0 {
		max = defaultMaxPageCount
	}
	p.mu.Lock()
	p.maxPageCount = max
	p.mu.Unlock()
}

func (p *WriteablePager) getMaxPageCount() PageNo {
	p.mu.Lock()
	max := p.maxPageCount
	p.mu.Unlock()
	if max == 0 {
		return defaultMaxPageCount
	}
	return max
}

// IsDirectWrite reports whether this pager uses direct-write mode (no WAL).
// Used by the planner to enable optimizations safe only for in-memory DBs.
func (p *WriteablePager) IsDirectWrite() bool { return p.directWrite }

// CacheMetrics returns a point-in-time snapshot of clean-cache and
// transaction-pinned memory. It is safe to call concurrently with reads.
func (p *WriteablePager) CacheMetrics() CacheMetrics { return p.cache.metrics() }

// InvalidateCache drops all clean cached pages. Callers that swap the backing
// file snapshot externally (such as CBS manifest reload) must call this so
// subsequent reads observe the new backing view.
func (p *WriteablePager) InvalidateCache() {
	p.walCacheMu.Lock()
	p.cache.clear()
	p.walCacheInit = false
	p.walCacheMu.Unlock()
}

func (p *WriteablePager) syncWALCache(ctx context.Context) (wal.StateStamp, error) {
	stamp, err := p.wal.StateStamp(ctx)
	if err != nil {
		return wal.StateStamp{}, err
	}
	p.walCacheMu.Lock()
	if !p.walCacheInit || p.walCacheStamp != stamp {
		p.cache.clear()
		p.walCacheStamp = stamp
		p.walCacheInit = true
	}
	p.walCacheMu.Unlock()
	return stamp, nil
}

func (p *WriteablePager) getWALCached(stamp wal.StateStamp, pgno PageNo) ([]byte, bool) {
	p.walCacheMu.Lock()
	defer p.walCacheMu.Unlock()
	if !p.walCacheInit || p.walCacheStamp != stamp {
		return nil, false
	}
	return p.cache.get(pgno)
}

func (p *WriteablePager) getWALParsedCached(stamp wal.StateStamp, pgno PageNo) *format.BTreePage {
	p.walCacheMu.Lock()
	defer p.walCacheMu.Unlock()
	if !p.walCacheInit || p.walCacheStamp != stamp {
		return nil
	}
	return p.cache.getParsed(pgno)
}

func (p *WriteablePager) putWALCached(stamp wal.StateStamp, pgno PageNo, buf []byte, parsed *format.BTreePage) {
	p.walCacheMu.Lock()
	if p.walCacheInit && p.walCacheStamp == stamp {
		p.cache.putParsed(pgno, buf, parsed)
	}
	p.walCacheMu.Unlock()
}

func (p *WriteablePager) onWALCommit(preStamp, postStamp wal.StateStamp, pgnos []PageNo, dirty map[PageNo][]byte, truncated bool, totalCount PageNo) {
	p.walCacheMu.Lock()
	defer p.walCacheMu.Unlock()
	if p.walCacheInit && p.walCacheStamp == preStamp {
		for _, pgno := range pgnos {
			p.cache.put(pgno, dirty[pgno])
		}
		if truncated {
			p.cache.evictAbove(totalCount)
		}
	} else {
		p.cache.clear()
	}
	p.walCacheStamp = postStamp
	p.walCacheInit = true
}

func (p *WriteablePager) readMainFilePage(ctx context.Context, pgno PageNo) ([]byte, error) {
	off := int64(pgno-1) * int64(p.pageSize)
	buf := make([]byte, p.pageSize)
	n, err := p.file.ReadAt(ctx, buf, off)
	if err != nil {
		return nil, err
	}
	if n != p.pageSize {
		return nil, ErrPageOutOfRange
	}
	return buf, nil
}

// ReadBTreePage implements BTreePageCacher. It returns a cached, pre-parsed
// B-tree page when available, avoiding re-allocation of cell pointer arrays
// on every page access. In WAL mode the cache is validated against the WAL's
// committed StateStamp (frame count, checkpoint sequence, and header salts).
func (p *WriteablePager) ReadBTreePage(ctx context.Context, pgno PageNo) (*format.BTreePage, error) {
	if pgno == 0 {
		return nil, ErrInvalidPageNo
	}
	if p.wal != nil {
		stamp, err := p.syncWALCache(ctx)
		if err != nil {
			return nil, err
		}
		if bp := p.getWALParsedCached(stamp, pgno); bp != nil {
			return bp, nil
		}
		raw, ok := p.getWALCached(stamp, pgno)
		if !ok {
			var walOK bool
			raw, walOK, err = p.wal.Read(ctx, uint32(pgno))
			if err != nil {
				return nil, err
			}
			if !walOK {
				raw, err = p.readMainFilePage(ctx, pgno)
				if err != nil {
					return nil, err
				}
			}
		}
		var hdrOff uint16
		if pgno == 1 {
			hdrOff = format.HeaderSize
		}
		bp, err := format.DecodeBTreePage(raw, uint32(pgno), hdrOff)
		if err != nil {
			return nil, err
		}
		p.putWALCached(stamp, pgno, raw, bp)
		return bp, nil
	}
	return readBTreePageCached(ctx, p.file, pgno, p.pageSize, &p.cache)
}

func (p *WriteablePager) PageSize() int   { return p.pageSize }
func (p *WriteablePager) UsableSize() int { return p.pageSize - p.reservedPerPage }

func (p *WriteablePager) PageCount(ctx context.Context) (PageNo, error) {
	size, err := p.file.FileSize(ctx)
	if err != nil {
		return 0, err
	}
	cnt := PageNo(size / int64(p.pageSize))
	// WAL frames may extend the logical page count beyond the main file:
	// a Tx that allocated new pages and committed put their content into
	// WAL frames; the file is only extended on checkpoint. Take the
	// larger of file-derived and WAL-derived counts. The most recent
	// commit marker's size wins when present: after an auto-vacuum
	// truncation it is smaller than both, and SQLite readers likewise use
	// the wal-index nPage.
	if p.wal != nil {
		_, _ = p.wal.StateStamp(ctx)
		if committed := PageNo(p.wal.CommittedSize()); committed > 0 {
			return committed, nil
		}
		walMax := PageNo(p.wal.MaxPageNo())
		if walMax > cnt {
			cnt = walMax
		}
	}
	return cnt, nil
}

// DataVersion returns a commit marker for the current database view. WAL
// frame counts avoid adding a page-1 frame to every transaction; direct-write
// databases use the file header counter.
func (p *WriteablePager) DataVersion(ctx context.Context) (int64, error) {
	if p.wal != nil {
		// MxFrame refreshes the WAL header/index once and returns the latest
		// committed frame count without reading page 1 from disk.
		return int64(p.wal.MxFrame()), nil
	}
	page, err := p.ReadPage(ctx, 1)
	if err != nil {
		return 0, err
	}
	header, err := format.DecodeDBHeader(page[:format.HeaderSize])
	if err != nil {
		return 0, err
	}
	return int64(header.FileChangeCounter), nil
}

// readWALPageWithStamp reads pgno against a previously synced WAL StateStamp,
// returning the cached buffer directly on hit without another WAL disk refresh.
func (p *WriteablePager) readWALPageWithStamp(ctx context.Context, stamp wal.StateStamp, pgno PageNo) ([]byte, error) {
	if buf, ok := p.getWALCached(stamp, pgno); ok {
		return buf, nil
	}
	buf, ok, err := p.wal.Read(ctx, uint32(pgno))
	if err != nil {
		return nil, err
	}
	if !ok {
		buf, err = p.readMainFilePage(ctx, pgno)
		if err != nil {
			return nil, err
		}
	}
	p.putWALCached(stamp, pgno, buf, nil)
	return buf, nil
}

// ReadPage returns the latest committed bytes for pgno: WAL takes precedence
// over the main db file, consulting the bounded clean-page cache validated
// against the WAL's StateStamp.
func (p *WriteablePager) ReadPage(ctx context.Context, pgno PageNo) ([]byte, error) {
	if pgno == 0 {
		return nil, ErrInvalidPageNo
	}
	if p.wal != nil {
		stamp, err := p.syncWALCache(ctx)
		if err != nil {
			return nil, err
		}
		buf, err := p.readWALPageWithStamp(ctx, stamp, pgno)
		if err != nil {
			return nil, err
		}
		return append([]byte(nil), buf...), nil
	}
	if p.directWrite {
		buf, err := readPageCached(ctx, p.file, pgno, p.pageSize, &p.cache)
		if err != nil {
			return nil, err
		}
		return append([]byte(nil), buf...), nil
	}
	return p.readMainFilePage(ctx, pgno)
}

// Snapshot returns a read-only, statement-scoped view of the committed WAL.
// It is useful for long scans: the WAL index is refreshed once here instead
// of by every ReadPage call.  The caller must Close the returned Pager when
// the statement finishes.  A nil WAL has no refresh cost, so no snapshot is
// needed and this method returns nil.
func (p *WriteablePager) Snapshot(ctx context.Context) (Pager, error) {
	if p.wal == nil {
		return nil, nil
	}
	snapshot, err := p.wal.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	stamp := snapshot.StateStamp()
	p.walCacheMu.Lock()
	if !p.walCacheInit || p.walCacheStamp != stamp {
		p.cache.clear()
		p.walCacheStamp = stamp
		p.walCacheInit = true
	}
	p.walCacheMu.Unlock()
	return &snapshotPager{pager: p, wal: snapshot, stamp: stamp, cache: newPageCache(p.cacheCfg)}, nil
}

type snapshotPager struct {
	pager *WriteablePager
	wal   *wal.Snapshot
	stamp wal.StateStamp
	cache pageCache
}

func (p *snapshotPager) PageSize() int   { return p.pager.PageSize() }
func (p *snapshotPager) UsableSize() int { return p.pager.UsableSize() }

func (p *snapshotPager) PageCount(ctx context.Context) (PageNo, error) {
	size, err := p.pager.file.FileSize(ctx)
	if err != nil {
		return 0, err
	}
	count := PageNo(size / int64(p.pager.pageSize))
	if committed := PageNo(p.wal.CommittedSize()); committed > 0 {
		return committed, nil
	}
	if max := PageNo(p.wal.MaxPageNo()); max > count {
		return max, nil
	}
	return count, nil
}

func (p *snapshotPager) ReadPage(ctx context.Context, pgno PageNo) ([]byte, error) {
	if pgno == 0 {
		return nil, ErrInvalidPageNo
	}
	if buf, ok := p.pager.getWALCached(p.stamp, pgno); ok {
		return buf, nil
	}
	if buf, ok := p.cache.get(pgno); ok {
		return buf, nil
	}
	buf, ok, err := p.wal.Read(ctx, uint32(pgno))
	if err != nil {
		return nil, err
	}
	if !ok {
		buf, err = p.pager.readMainFilePage(ctx, pgno)
		if err != nil {
			return nil, err
		}
	}
	p.cache.put(pgno, buf)
	p.pager.putWALCached(p.stamp, pgno, buf, nil)
	return buf, nil
}

func (p *snapshotPager) DataVersion(context.Context) (int64, error) {
	return int64(p.wal.MxFrame()), nil
}

// Close releases the statement-scoped WAL index reference without closing
// the parent pager or its file.
func (p *snapshotPager) Close(context.Context) error { return p.wal.Close() }

// ReadBTreePage preserves the optional pager cache interface used by B-tree
// cursors, sharing the parent pager's warm WAL cache whenever the snapshot
// matches the current WAL StateStamp.
func (p *snapshotPager) ReadBTreePage(ctx context.Context, pgno PageNo) (*format.BTreePage, error) {
	if pgno == 0 {
		return nil, ErrInvalidPageNo
	}
	if page := p.pager.getWALParsedCached(p.stamp, pgno); page != nil {
		return page, nil
	}
	if page := p.cache.getParsed(pgno); page != nil {
		return page, nil
	}
	raw, err := p.ReadPage(ctx, pgno)
	if err != nil {
		return nil, err
	}
	var hdrOff uint16
	if pgno == 1 {
		hdrOff = format.HeaderSize
	}
	page, err := format.DecodeBTreePage(raw, uint32(pgno), hdrOff)
	if err != nil {
		return nil, err
	}
	p.cache.putParsed(pgno, raw, page)
	p.pager.putWALCached(p.stamp, pgno, raw, page)
	return page, nil
}

// Close releases the underlying file. The caller still owns wal (Open'd
// separately) and is responsible for Closing it.
func (p *WriteablePager) Close(ctx context.Context) error {
	_ = ctx
	return p.file.Close()
}

// Begin starts a transaction. TxRead is always allowed and lock-free.
// TxWrite requires WAL (or DirectWrite) and is exclusive within this Pager.
func (p *WriteablePager) Begin(ctx context.Context, mode TxMode) (*Tx, error) {
	if mode == TxWrite {
		if p.wal == nil && !p.directWrite {
			return nil, ErrNoWAL
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.writerTx != nil {
			return nil, ErrWriterBusy
		}
		t := &Tx{
			pager:      p,
			mode:       TxWrite,
			dirty:      make(map[PageNo][]byte),
			dirtySince: make(map[PageNo]uint64),
			pageVer:    make(map[PageNo]uint64),
			movedRoots: make(map[uint32]uint32),
			freed:      make(map[PageNo]struct{}),
		}
		p.writerTx = t
		return t, nil
	}
	view, err := p.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	return &Tx{pager: p, mode: TxRead, readPager: view}, nil
}

// Tx is a (read or write) transaction handle.
type Tx struct {
	pager *WriteablePager
	mode  TxMode
	// readPager is a statement-independent snapshot held by TxRead.  It is
	// nil for direct-write/no-WAL pagers and all write transactions.
	readPager Pager

	mu     sync.Mutex
	closed bool

	// Write-only state.
	dirty map[PageNo][]byte
	// clean caches pages read by a write transaction before they become
	// dirty.  A write transaction has a stable committed base view, so B-tree
	// navigation can reuse these buffers instead of re-reading WAL frames.
	clean        map[PageNo][]byte
	walStamp     wal.StateStamp
	walStampInit bool
	// seq is a per-tx monotonic counter advanced at every savepoint and at
	// every dirty-page (re)write. It orders savepoint frames against page
	// writes so snapshots can be taken lazily (copy-on-write).
	seq uint64
	// dirtySince records the seq at which each dirty page first entered the
	// dirty set. RollbackTo uses it to decide whether a page existed at the
	// target savepoint.
	dirtySince map[PageNo]uint64
	// pageVer records the seq at which each dirty page was last rewritten.
	pageVer map[PageNo]uint64
	// allocated tracks new pages allocated during this tx so that a commit
	// extends the implicit logical page count appropriately.
	allocated    PageNo
	savepoints   []savepointFrame
	savedPool    [][]byte
	statementSeq uint64

	// Freelist state, snapshotted from the committed page-1 header at first
	// use and mutated as pages are freed and reused inside this transaction.
	freelistTrunk uint32
	freelistCount uint32
	freelistInit  bool
	freed         map[PageNo]struct{}

	// Auto-vacuum flags, snapshotted from the page-1 header at first use.
	autoVacuum bool
	incrVacuum bool

	// truncateTo, when non-zero, is the committed database size in pages
	// after an auto-vacuum step; Commit records it in the WAL commit
	// marker and the page-1 header.
	truncateTo PageNo

	// movedRoots records root-page relocations done by auto-vacuum so the
	// DDL layer can update sqlite_schema.rootpage after commit.
	movedRoots map[uint32]uint32
}

// IsWrite reports whether this transaction may modify pages.
func (t *Tx) IsWrite() bool { return t != nil && t.mode == TxWrite }

// savepointFrame snapshots write-transaction state under a case-insensitive
// name. Instead of deep-copying every dirty page at creation, frames use
// copy-on-write: they record the transaction sequence at creation and lazily
// save a page's original content the first time it is rewritten afterwards.
// This keeps per-statement statement-savepoints O(pages touched) instead of
// O(dirty pages), which matters for explicit transactions that execute many
// small statements.
type savepointFrame struct {
	name    string
	version uint64 // t.seq at creation; higher version means newer frame
	// saved holds pre-rewrite content for pages first rewritten after this
	// frame was created. RollbackTo restores from it.
	saved     map[PageNo][]byte
	allocated PageNo

	freelistTrunk uint32
	freelistCount uint32
	freelistInit  bool
	autoVacuum    bool
	incrVacuum    bool
	truncateTo    PageNo
	movedRoots    map[uint32]uint32
	freed         map[PageNo]struct{}
}

// Savepoint snapshots write-transaction state under a case-insensitive name.
// Duplicate names are allowed and resolve to the most recent frame.
//
// Snapshots are taken lazily (copy-on-write): a frame only copies a dirty
// page's bytes when the page is next fetched via DirtyPage and rewritten.
// Callers must therefore re-fetch a page via DirtyPage after creating a
// savepoint before mutating its buffer; buffers obtained before the
// savepoint must not be retained and mutated across the savepoint call.
func (t *Tx) Savepoint(name string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrTxClosed
	}
	if t.mode != TxWrite {
		return ErrTxReadOnly
	}
	t.seq++
	var movedSnap map[uint32]uint32
	if len(t.movedRoots) > 0 {
		movedSnap = make(map[uint32]uint32, len(t.movedRoots))
		for k, v := range t.movedRoots {
			movedSnap[k] = v
		}
	}
	var freedSnap map[PageNo]struct{}
	if len(t.freed) > 0 {
		freedSnap = make(map[PageNo]struct{}, len(t.freed))
		for k := range t.freed {
			freedSnap[k] = struct{}{}
		}
	}
	t.savepoints = append(t.savepoints, savepointFrame{
		name: strings.ToLower(name), version: t.seq, allocated: t.allocated,
		freelistTrunk: t.freelistTrunk, freelistCount: t.freelistCount,
		freelistInit: t.freelistInit, autoVacuum: t.autoVacuum, incrVacuum: t.incrVacuum,
		truncateTo: t.truncateTo, movedRoots: movedSnap, freed: freedSnap,
	})
	return nil
}

// BeginStatement creates an automatic statement savepoint and returns its
// private name.
func (t *Tx) BeginStatement() (string, error) {
	t.mu.Lock()
	t.statementSeq++
	name := fmt.Sprintf("__cbs_statement_%d", t.statementSeq)
	t.mu.Unlock()
	return name, t.Savepoint(name)
}

// RollbackTo restores a named frame and discards nested frames while leaving
// the target active, matching SQLite ROLLBACK TO semantics.
func (t *Tx) RollbackTo(name string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrTxClosed
	}
	index := t.findSavepoint(name)
	if index < 0 {
		return fmt.Errorf("pager: no such savepoint: %s", name)
	}
	frame := &t.savepoints[index]
	newDirty := make(map[PageNo][]byte, len(t.dirty))
	for pgno, buf := range t.dirty {
		if t.dirtySince[pgno] > frame.version {
			// Page was not dirty when the savepoint was taken: drop it.
			delete(t.dirtySince, pgno)
			delete(t.pageVer, pgno)
			continue
		}
		if t.pageVer[pgno] > frame.version {
			// Page was rewritten after the savepoint: restore a fresh copy of
			// the captured content so subsequent rewrites cannot mutate frame.saved.
			if saved, ok := frame.saved[pgno]; ok {
				buf = append([]byte(nil), saved...)
			}
			t.pageVer[pgno] = frame.version
		}
		newDirty[pgno] = buf
	}
	t.dirty = newDirty
	t.pager.cache.replacePinned(t.dirty)
	t.allocated = frame.allocated
	t.freelistTrunk = frame.freelistTrunk
	t.freelistCount = frame.freelistCount
	t.freelistInit = frame.freelistInit
	t.autoVacuum = frame.autoVacuum
	t.incrVacuum = frame.incrVacuum
	t.truncateTo = frame.truncateTo
	t.movedRoots = make(map[uint32]uint32, len(frame.movedRoots))
	for k, v := range frame.movedRoots {
		t.movedRoots[k] = v
	}
	t.freed = make(map[PageNo]struct{}, len(frame.freed))
	for k := range frame.freed {
		t.freed[k] = struct{}{}
	}
	t.savepoints = t.savepoints[:index+1]
	return nil
}

// Release removes a named frame and every savepoint nested within it.
func (t *Tx) Release(name string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrTxClosed
	}
	index := t.findSavepoint(name)
	if index < 0 {
		return fmt.Errorf("pager: no such savepoint: %s", name)
	}
	for i := index; i < len(t.savepoints); i++ {
		for _, buf := range t.savepoints[i].saved {
			if len(t.savedPool) < 16 {
				t.savedPool = append(t.savedPool, buf)
			}
		}
		t.savepoints[i].saved = nil
	}
	t.savepoints = t.savepoints[:index]
	return nil
}

func (t *Tx) RollbackStatement(name string) error {
	if err := t.RollbackTo(name); err != nil {
		return err
	}
	return t.Release(name)
}

func (t *Tx) findSavepoint(name string) int {
	name = strings.ToLower(name)
	for i := len(t.savepoints) - 1; i >= 0; i-- {
		if t.savepoints[i].name == name {
			return i
		}
	}
	return -1
}

// saveRewrittenLocked preserves pgno's current bytes for every active
// savepoint created since the page was last rewritten. The caller mutates
// the buffer immediately after this returns, so each saved copy represents
// the page content at the corresponding savepoint.
func (t *Tx) saveRewrittenLocked(pgno PageNo, buf []byte) {
	last := t.pageVer[pgno]
	for i := len(t.savepoints) - 1; i >= 0; i-- {
		f := &t.savepoints[i]
		if f.version < last {
			break // older frames predate the last rewrite; no capture needed
		}
		if _, ok := f.saved[pgno]; ok {
			continue
		}
		if f.saved == nil {
			f.saved = make(map[PageNo][]byte)
		}
		var dup []byte
		if n := len(t.savedPool); n > 0 && len(t.savedPool[n-1]) == len(buf) {
			dup = t.savedPool[n-1]
			t.savedPool = t.savedPool[:n-1]
			copy(dup, buf)
		} else {
			dup = append([]byte(nil), buf...)
		}
		f.saved[pgno] = dup
	}
}

// Page returns the current snapshot bytes for pgno: dirty wins over WAL
// wins over main file.
//
// Page returns a read-only snapshot of the page. Callers must not mutate the
// returned buffer — use DirtyPage for write access. The snapshot is copied
// even for dirty pages so a read-side helper cannot accidentally mutate the
// transaction's write set through an alias.
func (t *Tx) Page(ctx context.Context, pgno PageNo) ([]byte, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pageLocked(ctx, pgno)
}

// pageLocked is Page for callers that already hold t.mu.
func (t *Tx) pageLocked(ctx context.Context, pgno PageNo) ([]byte, error) {
	if t.closed {
		return nil, ErrTxClosed
	}
	if t.mode == TxWrite {
		if buf, ok := t.dirty[pgno]; ok {
			return append([]byte(nil), buf...), nil
		}
	}
	if t.readPager != nil {
		return t.readPager.ReadPage(ctx, pgno)
	}
	return t.readCleanLocked(ctx, pgno)
}

// pageForReader is the internal read facade used by Tx.AsReader.  B-tree
// cursors only read these buffers, so a write transaction may safely expose
// its dirty page directly.  Tx.Page remains the public defensive-copy API.
func (t *Tx) pageForReader(ctx context.Context, pgno PageNo) ([]byte, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, ErrTxClosed
	}
	if t.mode == TxWrite {
		if buf, ok := t.dirty[pgno]; ok {
			return buf, nil
		}
	}
	if t.readPager != nil {
		return t.readPager.ReadPage(ctx, pgno)
	}
	return t.readCleanLocked(ctx, pgno)
}

func (t *Tx) readCleanLocked(ctx context.Context, pgno PageNo) ([]byte, error) {
	var (
		buf []byte
		err error
	)
	if t.mode == TxWrite {
		if cached, ok := t.clean[pgno]; ok {
			return cached, nil
		}
		if t.pager.wal != nil && pgno != 0 {
			if !t.walStampInit {
				if t.walStamp, err = t.pager.syncWALCache(ctx); err != nil {
					return nil, err
				}
				t.walStampInit = true
			}
			buf, err = t.pager.readWALPageWithStamp(ctx, t.walStamp, pgno)
		} else {
			buf, err = t.pager.ReadPage(ctx, pgno)
		}
	} else {
		buf, err = t.pager.ReadPage(ctx, pgno)
	}
	if err != nil {
		return nil, err
	}
	if t.mode == TxWrite {
		if t.clean == nil {
			t.clean = make(map[PageNo][]byte)
		}
		t.clean[pgno] = buf
	}
	return buf, nil
}

// DirtyPage returns a writeable copy of pgno's bytes. Subsequent calls
// return the same buffer (so callers can mutate in place); on Commit the
// buffer is written to WAL (or directly to file in direct-write mode).
//
// Savepoints snapshot dirty pages lazily on the next DirtyPage fetch, so a
// buffer must be re-fetched after a Savepoint call before it is mutated;
// do not retain a buffer across Savepoint and mutate it afterwards.
func (t *Tx) DirtyPage(ctx context.Context, pgno PageNo) ([]byte, error) {
	if t.mode != TxWrite {
		return nil, ErrTxReadOnly
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, ErrTxClosed
	}
	return t.dirtyPageLocked(ctx, pgno)
}

// PageVersion returns the monotonic within-transaction rewrite version for
// pgno, or 0 if pgno has not been dirtied in this transaction.
func (t *Tx) PageVersion(pgno PageNo) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pageVer[pgno]
}

// allocDirtySlotLocked allocates a zeroed dirty buffer for pgno, snapshotting
// any pre-existing dirty image into active savepoints and preserving dirtySince
// so ROLLBACK TO an earlier savepoint restores pre-truncation dirty pages.
func (t *Tx) allocDirtySlotLocked(pgno PageNo) []byte {
	buf := make([]byte, t.pager.pageSize)
	t.seq++
	if old, ok := t.dirty[pgno]; ok {
		t.saveRewrittenLocked(pgno, old)
	} else {
		t.dirtySince[pgno] = t.seq
		t.pager.cache.pinDirty(pgno, len(buf))
	}
	t.dirty[pgno] = buf
	delete(t.freed, pgno)
	t.pageVer[pgno] = t.seq
	return buf
}

// dirtyPageLocked is DirtyPage for callers that already hold t.mu.
func (t *Tx) dirtyPageLocked(ctx context.Context, pgno PageNo) ([]byte, error) {
	if buf, ok := t.dirty[pgno]; ok {
		// The caller will mutate buf in place. Preserve the current content
		// for every active savepoint created since the last rewrite.
		t.saveRewrittenLocked(pgno, buf)
		t.seq++
		t.pageVer[pgno] = t.seq
		return buf, nil
	}
	// DirectWrite mode: steal from page cache to avoid copy overhead.
	// The cache entry is removed (ownership transfers to us) and the
	// buffer becomes our dirty copy — no make+copy needed.
	if t.pager.directWrite {
		if buf := t.pager.cache.steal(pgno); buf != nil {
			t.dirty[pgno] = buf
			t.seq++
			t.dirtySince[pgno] = t.seq
			t.pageVer[pgno] = t.seq
			t.pager.cache.pinDirty(pgno, len(buf))
			return buf, nil
		}
	}
	src, err := t.readCleanLocked(ctx, pgno)
	if err != nil {
		return nil, err
	}
	if !t.pager.directWrite {
		t.pager.cache.del(pgno)
	}
	delete(t.clean, pgno)
	dup := make([]byte, len(src))
	copy(dup, src)
	t.dirty[pgno] = dup
	t.seq++
	t.dirtySince[pgno] = t.seq
	t.pageVer[pgno] = t.seq
	t.pager.cache.pinDirty(pgno, len(dup))
	return dup, nil
}

// readPageNoWAL is just ReadPage; named to be explicit about the chain.
// (Both committed WAL frames and main file may contribute the source.)
func (p *WriteablePager) readPageNoWAL(ctx context.Context, pgno PageNo) ([]byte, error) {
	return p.ReadPage(ctx, pgno)
}

// Allocate returns a freshly-zeroed page. Free pages from the freelist are
// reused first; only when the freelist is empty is a page appended beyond
// the current high-water mark. Allocated pages are dirty by definition.
func (t *Tx) Allocate(ctx context.Context) (PageNo, []byte, error) {
	if t.mode != TxWrite {
		return 0, nil, ErrTxReadOnly
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return 0, nil, ErrTxClosed
	}
	if err := t.ensureFreelist(ctx); err != nil {
		return 0, nil, err
	}
	if pgno, ok, err := t.popFreePage(ctx); err != nil {
		return 0, nil, err
	} else if ok {
		buf, err := t.dirtyPageLocked(ctx, pgno)
		if err != nil {
			return 0, nil, err
		}
		clear(buf)
		return pgno, buf, nil
	}
	count, err := t.pager.PageCount(ctx)
	if err != nil {
		return 0, nil, err
	}
	curSize := count + t.allocated
	if t.truncateTo != 0 {
		curSize = t.truncateTo
	}
	nextPg := curSize + 1
	needPtrmap := t.autoVacuum && ptrmapPageno(uint32(t.pager.pageSize), uint32(t.pager.UsableSize()), nextPg) == nextPg
	need := uint64(1)
	if needPtrmap {
		need = 2
	}
	max := t.pager.getMaxPageCount()
	if uint64(curSize)+need > uint64(max) {
		return 0, nil, ErrMaxPageCount
	}
	pgno := nextPg
	// In auto-vacuum databases the pointer-map pages are reserved: when
	// the next page would be a ptrmap page, allocate it too so the caller
	// gets a real data page (SQLite's allocateFromTail). The new ptrmap
	// page itself is created zeroed in the dirty set.
	if needPtrmap {
		t.allocDirtySlotLocked(pgno)
		pgno++
	}
	if t.truncateTo != 0 {
		t.truncateTo = pgno
	} else {
		t.allocated = pgno - count
	}
	buf := t.allocDirtySlotLocked(pgno)
	return pgno, buf, nil
}

// Commit writes dirty pages to stable storage and closes the tx.
//
// With WAL: writes frames, then commits. With DirectWrite: writes dirty
// pages straight to the backing file (no framing, no checksums, no fsync).
func (t *Tx) Commit(ctx context.Context) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return ErrTxClosed
	}
	if t.mode != TxWrite {
		t.closed = true
		readPager := t.readPager
		t.readPager = nil
		t.mu.Unlock()
		if readPager != nil {
			return readPager.Close(ctx)
		}
		return nil
	}

	// Full-mode auto-vacuum relocates the tail pages before anything is
	// framed; it mutates dirty pages and the header while we still hold
	// the tx lock.
	if err := t.autoVacuumCommitLocked(ctx); err != nil {
		t.mu.Unlock()
		t.abortCommit()
		return err
	}
	totalCount, err := t.pager.PageCount(ctx)
	if err != nil {
		t.mu.Unlock()
		t.abortCommit()
		return err
	}
	totalCount += t.allocated
	truncated := t.truncateTo != 0
	if truncated {
		totalCount = t.truncateTo
		for pgno := range t.dirty {
			if pgno > totalCount {
				delete(t.dirty, pgno)
			}
		}
	}
	if err := t.defragmentDirtyBTreePagesLocked(); err != nil {
		t.mu.Unlock()
		t.abortCommit()
		return err
	}
	// Snapshot dirty pages so we can release the tx mu for any IO.
	dirty := t.dirty
	t.dirty = nil
	t.clean = nil
	// Keep the page-1 header's database-size field (offset 28) in sync
	// with the committed size: readers that derive the size from the
	// header (rather than the WAL commit records) must not see a stale
	// value after an auto-vacuum truncation.
	if buf, ok := dirty[1]; ok {
		binary.BigEndian.PutUint32(buf[28:32], uint32(totalCount))
	}
	t.mu.Unlock()

	if len(dirty) == 0 && !truncated {
		return t.finalize()
	}

	// Direct-write path: write dirty pages straight to the backing file.
	// No WAL framing — in-memory / ephemeral databases don't need crash recovery.
	if t.pager.directWrite {
		pgnos := make([]PageNo, 0, len(dirty))
		for pgno := range dirty {
			pgnos = append(pgnos, pgno)
		}
		sortPageNos(pgnos)
		ps := int64(t.pager.pageSize)
		for _, pgno := range pgnos {
			off := int64(pgno-1) * ps
			if _, err := t.pager.file.WriteAt(ctx, dirty[pgno], off); err != nil {
				t.abortCommit()
				return err
			}
			// Cache raw bytes. Parsed BTreePage is lazily cached on
			// first read to avoid up-front parse overhead at commit time.
			t.pager.cache.put(pgno, dirty[pgno])
		}
		if truncated {
			if err := t.pager.file.Truncate(ctx, int64(totalCount)*ps); err != nil {
				t.abortCommit()
				return err
			}
			t.pager.cache.evictAbove(totalCount)
		}
		return t.finalize()
	}

	// WAL path: frame each dirty page + commit marker.
	w := t.pager.wal
	if w == nil {
		t.abortCommit()
		return ErrNoWAL
	}
	preStamp := w.CurrentStamp()
	pgnos := make([]PageNo, 0, len(dirty))
	for pgno := range dirty {
		pgnos = append(pgnos, pgno)
	}
	sortPageNos(pgnos)

	frames := make([]wal.Frame, len(pgnos))
	for i, pgno := range pgnos {
		frames[i] = wal.Frame{PageNo: uint32(pgno), Content: dirty[pgno]}
	}
	var expectedStamp *wal.StateStamp
	if t.walStampInit {
		stamp := t.walStamp
		expectedStamp = &stamp
	}
	if _, err := w.CommitFramesExpected(ctx, frames, uint32(totalCount), expectedStamp); err != nil {
		w.Rollback()
		t.abortCommit()
		return err
	}
	t.pager.onWALCommit(preStamp, w.CurrentStamp(), pgnos, dirty, truncated, totalCount)
	return t.finalize()
}

// defragmentDirtyBTreePagesLocked resolves the temporary fragmentation marker
// left by PageBuilder.DeleteCell. It runs at transaction commit, after statement
// iterators have closed, so compacting cells cannot invalidate an active cursor.
func (t *Tx) defragmentDirtyBTreePagesLocked() error {
	for pgno, raw := range t.dirty {
		if t.IsPtrmapPage(pgno) {
			continue
		}
		if _, isFreed := t.freed[pgno]; isFreed {
			continue
		}
		headerOffset := uint16(0)
		if pgno == 1 {
			headerOffset = format.HeaderSize
		}
		if int(headerOffset) >= len(raw) {
			continue
		}
		pageType := format.PageType(raw[headerOffset])
		if pageType != format.LeafTable && pageType != format.InteriorTable && pageType != format.LeafIndex && pageType != format.InteriorIndex {
			continue
		}
		bt, err := format.DecodeBTreePage(raw, uint32(pgno), headerOffset)
		if err != nil {
			return err
		}
		if bt.FirstFreeblock == 0 && bt.FragmentedFree == 0 {
			continue
		}
		if err := format.LoadPageBuilder(bt, raw).Defragment(uint32(t.pager.pageSize), uint32(t.pager.reservedPerPage)); err != nil {
			return err
		}
	}
	return nil
}

// Rollback discards dirty pages without WAL-Append.
func (t *Tx) Rollback() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return ErrTxClosed
	}
	t.dirty = nil
	t.clean = nil
	t.savedPool = nil
	t.pager.cache.resetPinned()
	t.closed = true
	mode := t.mode
	readPager := t.readPager
	t.readPager = nil
	t.mu.Unlock()
	if readPager != nil {
		_ = readPager.Close(context.Background())
	}
	if mode == TxWrite {
		t.pager.mu.Lock()
		t.pager.writerTx = nil
		t.pager.mu.Unlock()
	}
	return nil
}

// finalize releases the writer slot and marks closed.
func (t *Tx) finalize() error {
	t.mu.Lock()
	t.closed = true
	t.clean = nil
	t.savedPool = nil
	mode := t.mode
	readPager := t.readPager
	t.readPager = nil
	t.mu.Unlock()
	if readPager != nil {
		if err := readPager.Close(context.Background()); err != nil {
			return err
		}
	}
	if mode == TxWrite {
		t.pager.cache.resetPinned()
		t.pager.mu.Lock()
		t.pager.writerTx = nil
		t.pager.mu.Unlock()
	}
	return nil
}

// abortCommit closes a write transaction after an I/O or preparation failure.
// Commit takes ownership of the dirty map before doing I/O, so leaving the Tx
// open here would retain the writer slot and pinned cache pages indefinitely.
// The caller must not reuse a transaction after Commit returns an error.
func (t *Tx) abortCommit() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	t.clean = nil
	t.savedPool = nil
	readPager := t.readPager
	t.readPager = nil
	t.mu.Unlock()
	if readPager != nil {
		_ = readPager.Close(context.Background())
	}
	t.pager.cache.resetPinned()
	if t.mode == TxWrite {
		t.pager.mu.Lock()
		if t.pager.writerTx == t {
			t.pager.writerTx = nil
		}
		t.pager.mu.Unlock()
	}
}

// PagerPageSize returns the pager's physical page size.
func (t *Tx) PagerPageSize() uint32 { return uint32(t.pager.pageSize) }

// PagerReserved returns the reserved bytes per page.
func (t *Tx) PagerReserved() int { return t.pager.reservedPerPage }

// AsReader returns a Pager-shaped facade whose ReadPage reflects the tx's
// current dirty state. Useful when reusing read-side helpers (cursors,
// schema loader) inside an active write transaction.
func (t *Tx) AsReader() Pager { return &txReader{tx: t} }

type txReader struct{ tx *Tx }

func (r *txReader) PageSize() int   { return r.tx.pager.PageSize() }
func (r *txReader) UsableSize() int { return r.tx.pager.UsableSize() }
func (r *txReader) PageCount(ctx context.Context) (PageNo, error) {
	source := Pager(r.tx.pager)
	r.tx.mu.Lock()
	if r.tx.truncateTo != 0 {
		cnt := r.tx.truncateTo
		r.tx.mu.Unlock()
		return cnt, nil
	}
	if r.tx.readPager != nil {
		source = r.tx.readPager
	}
	r.tx.mu.Unlock()
	cnt, err := source.PageCount(ctx)
	if err != nil {
		return 0, err
	}
	r.tx.mu.Lock()
	cnt += r.tx.allocated
	r.tx.mu.Unlock()
	return cnt, nil
}
func (r *txReader) ReadPage(ctx context.Context, pgno PageNo) ([]byte, error) {
	return r.tx.pageForReader(ctx, pgno)
}
func (r *txReader) DataVersion(ctx context.Context) (int64, error) {
	r.tx.mu.Lock()
	defer r.tx.mu.Unlock()
	if r.tx.readPager != nil {
		return r.tx.readPager.DataVersion(ctx)
	}
	return r.tx.pager.DataVersion(ctx)
}
func (r *txReader) Close(_ context.Context) error { return nil }

// sortPageNos is a tiny in-place ascending sort (avoids importing sort
// into this file).
func sortPageNos(s []PageNo) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
