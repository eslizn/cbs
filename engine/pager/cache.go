// Package pager — bounded page cache.
package pager

import (
	"container/list"
	"context"
	"sync"

	"github.com/eslizn/cbs/engine/format"
)

// BTreePageCacher is implemented by pagers that can return pre-parsed B-tree
// pages. readBTreePage type-asserts against this interface to avoid re-parsing.
type BTreePageCacher interface {
	ReadBTreePage(ctx context.Context, pgno PageNo) (*format.BTreePage, error)
}

// CacheConfig bounds clean pages retained by a pager. A zero value selects the
// default bounded policy. Both limits apply; a page is retained only when it
// fits in each configured limit.
type CacheConfig struct {
	MaxSlots int
	MaxBytes int64
}

const (
	defaultCacheSlots = 64
	defaultCacheBytes = 4 << 20
)

// CacheMetrics is a point-in-time cache snapshot. Pinned pages are dirty or
// in-flight transaction buffers, which deliberately live outside the clean
// cache and therefore may exceed the clean-cache byte budget.
type CacheMetrics struct {
	Hits, Misses, Evictions uint64
	ResidentSlots           int
	ResidentBytes           int64
	PinnedSlots             int
	PinnedBytes             int64
}

type cacheEntry struct {
	pgno   PageNo
	buf    []byte
	parsed *format.BTreePage
	elem   *list.Element
}

// pageCache is an LRU of clean pages. Its zero value is usable and lazily
// adopts the default policy, preserving compatibility with existing callers.
type pageCache struct {
	mu sync.Mutex

	config   CacheConfig
	pages    map[PageNo]*cacheEntry
	lru      list.List // front is most recently used
	bytes    int64
	pinned   map[PageNo]int
	pinBytes int64

	hits, misses, evictions uint64
}

func newPageCache(config CacheConfig) pageCache {
	return pageCache{config: normalizeCacheConfig(config)}
}

func normalizeCacheConfig(config CacheConfig) CacheConfig {
	if config.MaxSlots <= 0 {
		config.MaxSlots = defaultCacheSlots
	}
	if config.MaxBytes <= 0 {
		config.MaxBytes = defaultCacheBytes
	}
	return config
}

func (pc *pageCache) ensureLocked() {
	pc.config = normalizeCacheConfig(pc.config)
	if pc.pages == nil {
		pc.pages = make(map[PageNo]*cacheEntry)
	}
}

func (pc *pageCache) get(pgno PageNo) ([]byte, bool) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.ensureLocked()
	e, ok := pc.pages[pgno]
	if !ok {
		pc.misses++
		return nil, false
	}
	pc.hits++
	pc.lru.MoveToFront(e.elem)
	return e.buf, true
}

func (pc *pageCache) getParsed(pgno PageNo) *format.BTreePage {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.ensureLocked()
	e, ok := pc.pages[pgno]
	if !ok || e.parsed == nil {
		return nil
	}
	pc.hits++
	pc.lru.MoveToFront(e.elem)
	return e.parsed
}

func (pc *pageCache) put(pgno PageNo, buf []byte) { pc.putParsed(pgno, buf, nil) }

// putParsed stores a raw page and, optionally, its parsed representation.
// Parsed data shares the raw page's accounting: cache capacity is measured by
// page buffers, not a second copy of them.
func (pc *pageCache) putParsed(pgno PageNo, buf []byte, bp *format.BTreePage) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.ensureLocked()
	if old := pc.pages[pgno]; old != nil {
		pc.bytes -= int64(len(old.buf))
		old.buf, old.parsed = buf, bp
		pc.bytes += int64(len(buf))
		pc.lru.MoveToFront(old.elem)
	} else if int64(len(buf)) <= pc.config.MaxBytes && pc.config.MaxSlots > 0 {
		e := &cacheEntry{pgno: pgno, buf: buf, parsed: bp}
		e.elem = pc.lru.PushFront(e)
		pc.pages[pgno] = e
		pc.bytes += int64(len(buf))
	} else {
		return
	}
	pc.evictLocked()
}

func (pc *pageCache) evictLocked() {
	for (len(pc.pages) > pc.config.MaxSlots || pc.bytes > pc.config.MaxBytes) && pc.lru.Len() != 0 {
		e := pc.lru.Back().Value.(*cacheEntry)
		delete(pc.pages, e.pgno)
		pc.lru.Remove(e.elem)
		pc.bytes -= int64(len(e.buf))
		pc.evictions++
	}
}

// steal removes a clean page and transfers its buffer to a writer.
func (pc *pageCache) steal(pgno PageNo) []byte {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if e := pc.pages[pgno]; e != nil {
		delete(pc.pages, pgno)
		pc.lru.Remove(e.elem)
		pc.bytes -= int64(len(e.buf))
		if e.parsed != nil {
			dup := make([]byte, len(e.buf))
			copy(dup, e.buf)
			return dup
		}
		return e.buf
	}
	return nil
}

func (pc *pageCache) del(pgno PageNo) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if e := pc.pages[pgno]; e != nil {
		delete(pc.pages, pgno)
		pc.lru.Remove(e.elem)
		pc.bytes -= int64(len(e.buf))
	}
}

func (pc *pageCache) evictAbove(maxPgno PageNo) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	for pgno, e := range pc.pages {
		if pgno > maxPgno {
			delete(pc.pages, pgno)
			pc.lru.Remove(e.elem)
			pc.bytes -= int64(len(e.buf))
		}
	}
}

func (pc *pageCache) clear() {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.pages = nil
	pc.lru.Init()
	pc.bytes = 0
}

// pinDirty records transaction-owned bytes. They cannot be evicted as clean
// cache entries, and are reported separately so callers can enforce the
// resident-memory invariant of clean budget plus pinned transaction pages.
func (pc *pageCache) pinDirty(pgno PageNo, bytes int) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.pinned == nil {
		pc.pinned = make(map[PageNo]int)
	}
	if old, ok := pc.pinned[pgno]; ok {
		pc.pinBytes -= int64(old)
	}
	pc.pinned[pgno] = bytes
	pc.pinBytes += int64(bytes)
}

func (pc *pageCache) resetPinned() {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.pinned = nil
	pc.pinBytes = 0
}

func (pc *pageCache) replacePinned(pages map[PageNo][]byte) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.pinned = make(map[PageNo]int, len(pages))
	pc.pinBytes = 0
	for pgno, buf := range pages {
		pc.pinned[pgno] = len(buf)
		pc.pinBytes += int64(len(buf))
	}
}

func (pc *pageCache) metrics() CacheMetrics {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return CacheMetrics{Hits: pc.hits, Misses: pc.misses, Evictions: pc.evictions, ResidentSlots: len(pc.pages), ResidentBytes: pc.bytes, PinnedSlots: len(pc.pinned), PinnedBytes: pc.pinBytes}
}

// readPageCached is like the raw file read but consults the cache first.
func readPageCached(ctx context.Context, file vfsFile, pgno PageNo, pageSize int, pc *pageCache) ([]byte, error) {
	if buf, ok := pc.get(pgno); ok {
		return buf, nil
	}
	off := int64(pgno-1) * int64(pageSize)
	buf := make([]byte, pageSize)
	n, err := file.ReadAt(ctx, buf, off)
	if err != nil {
		return nil, err
	}
	if n != pageSize {
		return nil, ErrInvalidPageNo
	}
	pc.put(pgno, buf)
	return buf, nil
}

func readBTreePageCached(ctx context.Context, file vfsFile, pgno PageNo, pageSize int, pc *pageCache) (*format.BTreePage, error) {
	if bp := pc.getParsed(pgno); bp != nil {
		return bp, nil
	}
	raw, err := readPageCached(ctx, file, pgno, pageSize, pc)
	if err != nil {
		return nil, err
	}
	var hdrOff uint16
	if pgno == 1 {
		hdrOff = format.HeaderSize
	}
	bp, err := format.DecodeBTreePage(raw, uint32(pgno), hdrOff)
	if err != nil {
		return nil, err
	}
	pc.putParsed(pgno, raw, bp)
	return bp, nil
}
