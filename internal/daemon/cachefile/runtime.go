package cachefile

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
)

var ErrBlockNotCached = errors.New("cachefile: block is not cached")
var ErrAllBlocksPinned = errors.New("cachefile: all cache blocks are pinned")

// Manager adds the official daemon's in-memory index and lease/LRU policy on
// top of CacheFile. The persistent blocksdb/cachefile pair remains the source
// of truth across daemon restarts.
type Manager struct {
	file       *CacheFile
	mu         sync.Mutex
	maxBytes   int64
	maxSlots   int64
	softLimit  bool
	nextPos    int64
	byID       map[string]*runtimeEntry
	byPos      map[int64]*runtimeEntry
	lru        *list.List // front = MRU, back = LRU
	generation uint64
	inflight   map[string]*ensureFlight
	// acquireReadHook is test-only synchronization for the disk-read race
	// regression. It is nil in production.
	acquireReadHook func()
}

type ensureFlight struct {
	done chan struct{}
	err  error
}

type runtimeEntry struct {
	meta       BlockMeta
	data       []byte
	refs       int
	key        []byte
	elem       *list.Element
	generation uint64
}

// Lease is a read-only reference to a cached block. Release is idempotent and
// must be called when the corresponding SQLite read transaction ends.
type Lease struct {
	manager *Manager
	entry   *runtimeEntry
	Data    []byte
	one     sync.Once
}

func (l *Lease) Position() int64 {
	if l == nil || l.entry == nil {
		return -1
	}
	return l.entry.meta.Position
}

func (l *Lease) Release() {
	if l == nil || l.manager == nil || l.entry == nil {
		return
	}
	l.one.Do(func() {
		var toDelete []int64
		l.manager.mu.Lock()
		if l.entry.refs > 0 {
			l.entry.refs--
		}
		l.manager.touchLocked(l.entry)
		if l.manager.softLimit && int64(len(l.manager.byPos)) > l.manager.maxSlots {
			toDelete = l.manager.shrinkLocked()
		}
		l.manager.mu.Unlock()
		for _, pos := range toDelete {
			_ = l.manager.file.DeletePosition(context.Background(), pos)
		}
	})
}

func lookupKey(blockID, key []byte) string {
	return string(key) + "\x00" + string(blockID)
}

func NewManager(file *CacheFile, maxBytes int64) (*Manager, error) {
	if file == nil {
		return nil, errors.New("cachefile: nil file")
	}
	if maxBytes <= 0 {
		maxBytes = file.blockSize
	}
	m := &Manager{
		file:     file,
		maxBytes: maxBytes,
		maxSlots: maxBytes / file.blockSize,
		byID:     make(map[string]*runtimeEntry),
		byPos:    make(map[int64]*runtimeEntry),
		lru:      list.New(),
		inflight: make(map[string]*ensureFlight),
	}
	if m.maxSlots <= 0 {
		m.maxSlots = 1
	}
	rows, err := file.listBlocks(context.Background())
	if err != nil {
		return nil, err
	}
	for _, meta := range rows {
		if meta.Position >= m.nextPos {
			m.nextPos = meta.Position + 1
		}
		entry := &runtimeEntry{meta: meta}
		m.byPos[meta.Position] = entry
		if len(meta.BlockID) > 0 {
			m.byID[lookupKey(meta.BlockID, nil)] = entry
		}
		entry.elem = m.lru.PushBack(entry)
	}
	for int64(len(m.byPos)) > m.maxSlots {
		el := m.lru.Back()
		e := el.Value.(*runtimeEntry)
		m.lru.Remove(el)
		delete(m.byPos, e.meta.Position)
		if len(e.meta.BlockID) > 0 && m.byID[lookupKey(e.meta.BlockID, e.key)] == e {
			delete(m.byID, lookupKey(e.meta.BlockID, e.key))
		}
		_ = file.DeletePosition(context.Background(), e.meta.Position)
	}
	return m, nil
}

func (m *Manager) Empty() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.byPos) == 0
}

func (m *Manager) SetSoftLimit(on bool) {
	m.mu.Lock()
	m.softLimit = on
	m.mu.Unlock()
}

func (m *Manager) ResizeBlockSize(blockSize int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.file.SetBlockSize(blockSize)
	maxBytes := m.maxBytes
	if maxBytes < blockSize {
		maxBytes = blockSize
	}
	m.maxSlots = maxBytes / blockSize
}

func (m *Manager) Put(ctx context.Context, meta BlockMeta, data []byte) (*Lease, error) {
	return m.put(ctx, meta, data, nil)
}

// PutSecure writes an encrypted daemon-only entry. Its metadata is not
// persisted, matching the official daemon behavior when a secure cache key is
// unavailable after restart.
func (m *Manager) PutSecure(ctx context.Context, meta BlockMeta, data, key []byte) (*Lease, error) {
	return m.put(ctx, meta, data, key)
}

func (m *Manager) put(ctx context.Context, meta BlockMeta, data, key []byte) (*Lease, error) {
	if len(data) > int(m.file.blockSize) {
		return nil, errors.New("cachefile: block exceeds block size")
	}
	m.mu.Lock()
	if meta.Position < 0 && len(meta.BlockID) > 0 {
		if existing := m.byID[lookupKey(meta.BlockID, key)]; existing != nil && existing.data != nil {
			existing.refs++
			m.touchLocked(existing)
			lease := &Lease{manager: m, entry: existing, Data: existing.data}
			m.mu.Unlock()
			return lease, nil
		}
	}
	if meta.Position < 0 {
		if int64(len(m.byPos)) < m.maxSlots {
			meta.Position = m.allocateLocked()
		} else {
			e, err := m.evictOneLocked()
			if err != nil {
				if !m.softLimit {
					m.mu.Unlock()
					return nil, err
				}
				meta.Position = m.allocateLocked()
			} else {
				meta.Position = e.meta.Position
			}
		}
	}
	if old := m.byPos[meta.Position]; old != nil && len(old.meta.BlockID) > 0 {
		oldKey := lookupKey(old.meta.BlockID, old.key)
		if m.byID[oldKey] == old {
			delete(m.byID, oldKey)
		}
	}
	entry := m.byPos[meta.Position]
	if entry == nil {
		entry = &runtimeEntry{meta: BlockMeta{Position: meta.Position}}
		entry.elem = m.lru.PushFront(entry)
		m.byPos[meta.Position] = entry
	} else {
		entry.meta = BlockMeta{Position: meta.Position}
		entry.data = nil
		entry.key = nil
		m.touchLocked(entry)
	}
	m.generation++
	entry.generation = m.generation
	// Pin the reserved slot while writing to disk so it cannot be evicted,
	// without publishing entry.data or m.byID until the disk write succeeds.
	entry.refs++
	m.mu.Unlock()

	rollbackReservation := func() {
		m.mu.Lock()
		if entry.refs > 0 {
			entry.refs--
		}
		entry.meta = BlockMeta{Position: meta.Position}
		entry.data = nil
		entry.key = nil
		m.mu.Unlock()
	}

	if len(key) > 0 {
		// A secure entry cannot leave a plaintext metadata row pointing at an
		// encrypted slot after restart. Official secure entries are therefore
		// process-local and remove any prior persistent slot metadata.
		if err := m.file.DeletePosition(ctx, meta.Position); err != nil {
			rollbackReservation()
			return nil, err
		}
	}
	if err := m.file.PutBlockWithKey(ctx, meta, data, key, len(key) == 0); err != nil {
		rollbackReservation()
		return nil, err
	}

	padded := pad(data, int(m.file.blockSize))
	m.mu.Lock()
	entry.meta = meta
	entry.data = padded
	entry.key = append(entry.key[:0], key...)
	if len(meta.BlockID) > 0 {
		m.byID[lookupKey(meta.BlockID, key)] = entry
	}
	m.touchLocked(entry)
	lease := &Lease{manager: m, entry: entry, Data: entry.data}
	m.mu.Unlock()
	return lease, nil
}

// Acquire returns a lease for a plaintext cached block. A metadata entry may
// exist on disk while its bytes are not resident in memory; it is loaded lazily.
func (m *Manager) Acquire(ctx context.Context, blockID []byte) (*Lease, error) {
	return m.AcquireWithKey(ctx, blockID, nil)
}

// AcquireWithKey returns a lease for a cached block matching both blockID and key.
func (m *Manager) AcquireWithKey(ctx context.Context, blockID, key []byte) (*Lease, error) {
	idKey := lookupKey(blockID, key)
	for {
		m.mu.Lock()
		entry := m.byID[idKey]
		if entry == nil {
			m.mu.Unlock()
			return nil, ErrBlockNotCached
		}
		if entry.data == nil {
			data := make([]byte, m.file.blockSize)
			meta := entry.meta
			ekey := append([]byte(nil), entry.key...)
			generation := entry.generation
			m.mu.Unlock()
			if m.acquireReadHook != nil {
				m.acquireReadHook()
			}
			if err := m.file.GetBlockWithKey(meta, data, ekey); err != nil {
				return nil, err
			}
			m.mu.Lock()
			// The slot may have been evicted and reused while the disk read
			// was in flight. Never install stale bytes into the new entry.
			if current := m.byPos[meta.Position]; current != entry || entry.generation != generation || lookupKey(entry.meta.BlockID, entry.key) != idKey {
				m.mu.Unlock()
				continue
			}
			entry.data = data
		}
		entry.refs++
		m.touchLocked(entry)
		lease := &Lease{manager: m, entry: entry, Data: entry.data}
		m.mu.Unlock()
		return lease, nil
	}
}

// Ensure returns a lease for blockID, fetching it through fetch when it is
// absent from the persistent cache. Concurrent misses for the same blockID
// collapse onto a single fetch call. The returned Position is the official
// cachefile slot to place in READ_REPLY's 1-based block map.
func (m *Manager) Ensure(ctx context.Context, meta BlockMeta, fetch func(context.Context) ([]byte, error)) (*Lease, error) {
	return m.ensureWithKey(ctx, meta, nil, fetch)
}

func (m *Manager) EnsureSecure(ctx context.Context, meta BlockMeta, key []byte, fetch func(context.Context) ([]byte, error)) (*Lease, error) {
	return m.ensureWithKey(ctx, meta, key, fetch)
}

func (m *Manager) ensureWithKey(ctx context.Context, meta BlockMeta, key []byte, fetch func(context.Context) ([]byte, error)) (*Lease, error) {
	if len(meta.BlockID) == 0 {
		data, err := fetch(ctx)
		if err != nil {
			return nil, err
		}
		return m.put(ctx, meta, data, key)
	}
	idKey := lookupKey(meta.BlockID, key)
	for {
		if lease, err := m.AcquireWithKey(ctx, meta.BlockID, key); err == nil {
			return lease, nil
		}
		m.mu.Lock()
		if m.inflight == nil {
			m.inflight = make(map[string]*ensureFlight)
		}
		if fl, joined := m.inflight[idKey]; joined {
			m.mu.Unlock()
			select {
			case <-fl.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if fl.err != nil {
				if ctx.Err() == nil && (errors.Is(fl.err, context.Canceled) || errors.Is(fl.err, context.DeadlineExceeded)) {
					continue
				}
				return nil, fl.err
			}
			continue
		}
		fl := &ensureFlight{done: make(chan struct{})}
		m.inflight[idKey] = fl
		m.mu.Unlock()

		var (
			lease *Lease
			err   error
		)
		completed := false
		func() {
			defer func() {
				if !completed {
					m.mu.Lock()
					delete(m.inflight, idKey)
					fl.err = errors.New("cachefile: fetch aborted")
					m.mu.Unlock()
					close(fl.done)
				}
			}()
			var data []byte
			data, err = fetch(ctx)
			if err == nil {
				lease, err = m.put(ctx, meta, data, key)
			}
			m.mu.Lock()
			delete(m.inflight, idKey)
			fl.err = err
			completed = true
			m.mu.Unlock()
			close(fl.done)
		}()
		return lease, err
	}
}

// shrinkLocked removes unpinned LRU overflow entries until slot count is at or
// below maxSlots. Returns positions whose persistent rows should be deleted
// outside m.mu. Caller holds m.mu.
func (m *Manager) shrinkLocked() []int64 {
	var toDelete []int64
	for int64(len(m.byPos)) > m.maxSlots {
		var victim *runtimeEntry
		for el := m.lru.Back(); el != nil; el = el.Prev() {
			e := el.Value.(*runtimeEntry)
			if e.refs == 0 {
				victim = e
				break
			}
		}
		if victim == nil {
			break
		}
		if len(victim.meta.BlockID) > 0 {
			idKey := lookupKey(victim.meta.BlockID, victim.key)
			if m.byID[idKey] == victim {
				delete(m.byID, idKey)
			}
		}
		delete(m.byPos, victim.meta.Position)
		if victim.elem != nil {
			m.lru.Remove(victim.elem)
		}
		toDelete = append(toDelete, victim.meta.Position)
	}
	return toDelete
}

// Position returns the current cachefile slot for a plaintext block without
// acquiring a client lease. It is used to construct an official READ_REPLY map.
func (m *Manager) Position(blockID []byte) (int64, bool) {
	return m.PositionWithKey(blockID, nil)
}

// PositionWithKey returns the current cachefile slot for a block matching key.
func (m *Manager) PositionWithKey(blockID, key []byte) (int64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.byID[lookupKey(blockID, key)]
	if e == nil || e.data == nil {
		return 0, false
	}
	return e.meta.Position, true
}

func (m *Manager) Stats() (slots, resident, pinned int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	slots = len(m.byPos)
	for _, e := range m.byPos {
		if e.data != nil {
			resident++
		}
		if e.refs > 0 {
			pinned++
		}
	}
	return
}

func (m *Manager) allocateLocked() int64 {
	for pos := int64(0); pos < m.nextPos; pos++ {
		if m.byPos[pos] == nil {
			return pos
		}
	}
	pos := m.nextPos
	m.nextPos++
	return pos
}

func (m *Manager) touchLocked(e *runtimeEntry) {
	if e.elem == nil {
		e.elem = m.lru.PushFront(e)
		return
	}
	m.lru.MoveToFront(e.elem)
}

func (m *Manager) evictOneLocked() (*runtimeEntry, error) {
	for el := m.lru.Back(); el != nil; el = el.Prev() {
		e := el.Value.(*runtimeEntry)
		if e.refs != 0 {
			continue
		}
		if len(e.meta.BlockID) > 0 {
			idKey := lookupKey(e.meta.BlockID, e.key)
			if m.byID[idKey] == e {
				delete(m.byID, idKey)
			}
		}
		e.meta.BlockID = nil
		e.meta.Container = nil
		e.data = nil
		e.key = nil
		m.generation++
		e.generation = m.generation
		m.lru.MoveToFront(el)
		return e, nil
	}
	return nil, fmt.Errorf("%w: %d entries", ErrAllBlocksPinned, len(m.byPos))
}

func pad(data []byte, n int) []byte { out := make([]byte, n); copy(out, data); return out }
