package pager

import (
	"testing"

	"github.com/eslizn/cbs/engine/format"
)

func TestPageCacheEvictionUsesLRUAndRespectsSlotBudget(t *testing.T) {
	pc := newPageCache(CacheConfig{MaxSlots: 2, MaxBytes: 64})
	pc.put(1, make([]byte, 16))
	pc.put(2, make([]byte, 16))
	if _, ok := pc.get(1); !ok {
		t.Fatal("page 1 missing before eviction")
	}
	pc.put(3, make([]byte, 16))
	if _, ok := pc.get(2); ok {
		t.Fatal("least-recently-used page retained")
	}
	if _, ok := pc.get(1); !ok {
		t.Fatal("recently used page evicted")
	}
	if _, ok := pc.get(3); !ok {
		t.Fatal("new page missing")
	}
	m := pc.metrics()
	if m.ResidentSlots != 2 || m.ResidentBytes != 32 || m.Evictions != 1 {
		t.Fatalf("metrics = %+v", m)
	}
	if m.Hits != 3 || m.Misses != 1 {
		t.Fatalf("hit/miss metrics = %+v", m)
	}
}

func TestPageCacheBudgetBoundsResidentMemory(t *testing.T) {
	pc := newPageCache(CacheConfig{MaxSlots: 8, MaxBytes: 32})
	pc.put(1, make([]byte, 16))
	pc.put(2, make([]byte, 16))
	pc.put(3, make([]byte, 16))
	m := pc.metrics()
	if m.ResidentBytes > 32 || m.ResidentSlots > 8 {
		t.Fatalf("budget exceeded: %+v", m)
	}
	if m.Evictions != 1 {
		t.Fatalf("evictions = %d, want 1", m.Evictions)
	}

	pc.put(4, make([]byte, 33))
	m = pc.metrics()
	if m.ResidentBytes > 32 || m.ResidentSlots > 8 {
		t.Fatalf("oversized page retained: %+v", m)
	}
	if _, ok := pc.get(4); ok {
		t.Fatal("oversized page was cached")
	}
}

func TestPageCacheDirtyPinnedAccountingIsSeparateFromBudget(t *testing.T) {
	pc := newPageCache(CacheConfig{MaxSlots: 1, MaxBytes: 8})
	pc.put(1, make([]byte, 8))
	pc.pinDirty(7, 64)
	pc.pinDirty(8, 32)
	m := pc.metrics()
	if m.ResidentBytes != 8 || m.PinnedSlots != 2 || m.PinnedBytes != 96 {
		t.Fatalf("metrics = %+v", m)
	}
	pc.replacePinned(map[PageNo][]byte{9: make([]byte, 12)})
	m = pc.metrics()
	if m.PinnedSlots != 1 || m.PinnedBytes != 12 {
		t.Fatalf("replaced pins = %+v", m)
	}
	pc.resetPinned()
	m = pc.metrics()
	if m.PinnedSlots != 0 || m.PinnedBytes != 0 {
		t.Fatalf("pins leaked: %+v", m)
	}
}

func TestPageCacheStealClonesWhenParsed(t *testing.T) {
	pc := newPageCache(CacheConfig{MaxSlots: 4, MaxBytes: 256})
	orig := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	bp := &format.BTreePage{Raw: orig}
	pc.putParsed(1, orig, bp)

	stolen := pc.steal(1)
	if stolen == nil {
		t.Fatal("expected stolen slice")
	}
	stolen[0] = 0xFF
	if bp.Raw[0] != 1 {
		t.Fatalf("stealing cached page with parsed BTreePage mutated published Raw slice")
	}
}
