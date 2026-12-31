// Package cache caches CBS blocks (default 4 MiB each) in memory.
//
// Uses in-memory LRU + Pin/Unpin (transactions ref-count blocks they
// rely on so cleanup / LRU cannot evict them out from under an active
// reader). singleflight collapses concurrent Get for the same BlockID into
// one backend round-trip.
//
// On-disk cache persistence is not yet implemented.
package cache

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"io"
	"sync"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/manifest"
)

// Sentinel errors.
var (
	ErrSlotExhausted = errors.New("cache: all slots pinned by active transactions")
	ErrPinNotHeld    = errors.New("cache: unpin without prior pin")
)

// Config tunes the cache.
type Config struct {
	// MaxSlots caps the number of distinct blocks held in memory. Default 256
	// (~ 1 GiB at 4 MiB block).
	MaxSlots int
	// SoftLimit allows temporary growth beyond MaxSlots when all resident
	// slots are pinned, shrinking back to MaxSlots as pins are released.
	SoftLimit bool
}

// Cache holds CBS blocks in RAM keyed by BlockID hex string.
type Cache struct {
	cfg     Config
	backend backend.Backend

	mu    sync.Mutex
	byKey map[string]*entry
	lru   *list.List // MRU at front, LRU at back; element value is *entry

	// inflight collapses concurrent Get for the same BlockID. Entries here
	// are protected by mu; blocked Get callers wait outside the lock on
	// a per-key done channel.
	inflight map[string]*flight
}

// BlockRef is a read-only block view with an explicit lifetime. A daemon
// provider uses the same contract to release a remote cache lease; the local
// cache uses it to release an in-process pin.
type BlockRef interface {
	Data() []byte
	Release()
}

// Provider supplies cached CBS blocks. The provider boundary is intentionally
// narrower than Backend: daemon mode proxies block reads and leases here,
// while manifest/OCC/upload operations remain in the owning client/VFS.
type Provider interface {
	GetBlock(ctx context.Context, id manifest.BlockID, pin bool) (BlockRef, error)
}

// ReadLifecycle is implemented by daemon-backed providers. Local providers
// may omit it; vfs/cbs then keeps its existing local lock behavior.
type ReadLifecycle interface {
	BeginRead(ctx context.Context) error
	EndRead(ctx context.Context) error
}

type entry struct {
	id       manifest.BlockID
	keyHex   string
	bytes    []byte
	pinCount int32 // when > 0, may not be evicted
	lruElem  *list.Element
}

type flight struct {
	done chan struct{}
	data []byte
	err  error
}

// New constructs a Cache. backend is used to fetch missing blocks.
func New(b backend.Backend, cfg Config) *Cache {
	if cfg.MaxSlots <= 0 {
		cfg.MaxSlots = 256
	}
	return &Cache{
		cfg:      cfg,
		backend:  b,
		byKey:    make(map[string]*entry, cfg.MaxSlots),
		lru:      list.New(),
		inflight: make(map[string]*flight),
	}
}

// PageRef hands a caller a (possibly pinned) read-only view of a block.
type PageRef struct {
	cache  *Cache
	entry  *entry
	pinned bool

	// Bytes is the block contents. The underlying buffer is shared with
	// other readers; callers must not mutate.
	Bytes []byte
}

// Data returns the immutable block bytes held by this reference.
func (r *PageRef) Data() []byte { return r.Bytes }

// GetBlock adapts the local in-process cache to the provider contract.
func (c *Cache) GetBlock(ctx context.Context, id manifest.BlockID, pin bool) (BlockRef, error) {
	return c.Get(ctx, id, pin)
}

var _ Provider = (*Cache)(nil)

// Release returns the page to the cache. If the ref was pinned, decrements
// the pin count.
func (r *PageRef) Release() {
	if r == nil || r.entry == nil {
		return
	}
	if r.pinned {
		r.cache.unpin(r.entry)
	}
	r.entry = nil
	r.Bytes = nil
}

// Get returns the bytes for id. cache miss triggers backend.Get under a
// singleflight gate; concurrent callers wait on the same flight and share
// the result.
//
// pin==true ref-counts the block so it cannot be evicted until Release.
// Use pin during a transaction; bare Get (pin=false) is fine for one-shot
// reads where you immediately copy out.
func (c *Cache) Get(ctx context.Context, id manifest.BlockID, pin bool) (*PageRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := id.String()

	c.mu.Lock()
	if e, ok := c.byKey[key]; ok {
		c.touchLocked(e)
		if pin {
			e.pinCount++
		}
		c.mu.Unlock()
		return &PageRef{cache: c, entry: e, pinned: pin, Bytes: e.bytes}, nil
	}

	// Not cached: enter or join the flight.
	fl, joined := c.inflight[key]
	if !joined {
		fl = &flight{done: make(chan struct{})}
		c.inflight[key] = fl
	}
	c.mu.Unlock()

	if joined {
		// Wait for the leader to finish. Honour ctx cancellation.
		select {
		case <-fl.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if fl.err != nil {
			// If the leader failed because its own context was canceled/expired
			// while our context is still active, retry as a fresh Get.
			if ctx.Err() == nil && (errors.Is(fl.err, context.Canceled) || errors.Is(fl.err, context.DeadlineExceeded)) {
				return c.Get(ctx, id, pin)
			}
			return nil, fl.err
		}
		// Look the entry up again -- the leader inserted it.
		c.mu.Lock()
		e, ok := c.byKey[key]
		if !ok {
			c.mu.Unlock()
			// Entry was evicted between leader-finish and our re-lookup.
			// Retry with a fresh Get; recursion depth is bounded since the
			// re-fetch can only race with another concurrent caller.
			return c.Get(ctx, id, pin)
		}
		c.touchLocked(e)
		if pin {
			e.pinCount++
		}
		c.mu.Unlock()
		return &PageRef{cache: c, entry: e, pinned: pin, Bytes: e.bytes}, nil
	}

	// Leader: do the actual fetch. Always remove inflight entry and close fl.done
	// even if c.fetch panics so waiters never deadlock.
	completed := false
	defer func() {
		if !completed {
			c.mu.Lock()
			delete(c.inflight, key)
			fl.err = errors.New("cache: fetch aborted")
			c.mu.Unlock()
			close(fl.done)
		}
	}()
	data, err := c.fetch(ctx, id)
	c.mu.Lock()
	delete(c.inflight, key)
	if err != nil {
		fl.err = err
		completed = true
		c.mu.Unlock()
		close(fl.done)
		return nil, err
	}
	fl.data = data
	// Insert into cache, evicting if needed.
	e, evictErr := c.insertLocked(id, key, data)
	if evictErr != nil {
		fl.err = evictErr
		completed = true
		c.mu.Unlock()
		close(fl.done)
		return nil, evictErr
	}
	if pin {
		e.pinCount++
	}
	completed = true
	c.mu.Unlock()
	close(fl.done)
	return &PageRef{cache: c, entry: e, pinned: pin, Bytes: e.bytes}, nil
}

// MaxSlots returns the configured (or defaulted) slot limit.
func (c *Cache) MaxSlots() int { return c.cfg.MaxSlots }

// Len reports the number of cached block entries.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.byKey)
}

// Has reports whether the block identified by hexKey is currently resident in cache.
func (c *Cache) Has(hexKey string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.byKey[hexKey]
	return ok
}

// Stats reports current cache occupancy. For tests / observability.
func (c *Cache) Stats() (slots, pinned int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.byKey {
		slots++
		if e.pinCount > 0 {
			pinned++
		}
	}
	return slots, pinned
}

// Retain drops every cached entry whose hex key is not in keep AND whose
// pinCount is 0. Pinned entries are left in place even if absent from
// keep -- the caller must wait for the active reader to Release before
// the slot frees, but Retain doesn't fail.
//
// Used by the driver after a snapshot refresh: blocks no longer
// referenced by the new manifest are stale and must be evicted so a
// future Cache.Get returns the cloud's latest content.
func (c *Cache) Retain(keep map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.byKey {
		if keep[k] {
			continue
		}
		if e.pinCount > 0 {
			continue
		}
		c.lru.Remove(e.lruElem)
		delete(c.byKey, k)
	}
}

// internal helpers ---------------------------------------------------------

func (c *Cache) fetch(ctx context.Context, id manifest.BlockID) ([]byte, error) {
	obj, err := c.backend.Get(ctx, id.Filename())
	if err != nil {
		return nil, err
	}
	defer obj.Body.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, obj.Body); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// insertLocked adds (id, data) to the cache, evicting LRU non-pinned entries
// while at or above capacity. When SoftLimit is enabled and every slot is
// pinned, the entry is inserted temporarily above MaxSlots and shrunk back on
// subsequent unpins/inserts. Caller holds c.mu.
func (c *Cache) insertLocked(id manifest.BlockID, key string, data []byte) (*entry, error) {
	for len(c.byKey) >= c.cfg.MaxSlots {
		if err := c.evictOneLocked(); err != nil {
			if c.cfg.SoftLimit {
				break
			}
			return nil, err
		}
	}
	e := &entry{
		id:     append(manifest.BlockID(nil), id...), // own copy
		keyHex: key,
		bytes:  data,
	}
	e.lruElem = c.lru.PushFront(e)
	c.byKey[key] = e
	return e, nil
}

// shrinkLocked evicts unpinned LRU entries while above MaxSlots. Caller holds c.mu.
func (c *Cache) shrinkLocked() {
	for len(c.byKey) > c.cfg.MaxSlots {
		if err := c.evictOneLocked(); err != nil {
			return
		}
	}
}

// evictOneLocked removes the least-recently used entry whose pinCount is 0.
// Returns ErrSlotExhausted if every entry is pinned.
func (c *Cache) evictOneLocked() error {
	for el := c.lru.Back(); el != nil; el = el.Prev() {
		e := el.Value.(*entry)
		if e.pinCount == 0 {
			c.lru.Remove(el)
			delete(c.byKey, e.keyHex)
			return nil
		}
	}
	return ErrSlotExhausted
}

func (c *Cache) touchLocked(e *entry) {
	c.lru.MoveToFront(e.lruElem)
}

func (c *Cache) unpin(e *entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.pinCount <= 0 {
		// Defensive: should not happen with disciplined Release calls.
		return
	}
	e.pinCount--
	if c.cfg.SoftLimit && len(c.byKey) > c.cfg.MaxSlots {
		c.shrinkLocked()
	}
}
