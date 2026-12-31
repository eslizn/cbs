package cache

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
)

// newFSBackendWithBlocks creates an fs backend in a tmp dir and pre-loads
// it with len(blocks) entries; key for block i is the hex filename of
// makeID(i).
func newFSBackendWithBlocks(t *testing.T, nameBytes int, blocks ...[]byte) (backend.Backend, []manifest.BlockID) {
	t.Helper()
	dir := t.TempDir()
	b, err := fsbk.New(dir)
	require.NoError(t, err)

	ids := make([]manifest.BlockID, len(blocks))
	for i, content := range blocks {
		id := make(manifest.BlockID, nameBytes)
		// deterministic id: 0x?? repeated, where ?? is i+1 (so they differ)
		for j := range id {
			id[j] = byte(i + 1)
		}
		ids[i] = id
		_, err := b.Put(context.Background(), id.Filename(),
			strings.NewReader(string(content)), backend.PutOptions{})
		require.NoError(t, err)
	}
	return b, ids
}

func TestCache_GetCacheMissThenHit(t *testing.T) {
	b, ids := newFSBackendWithBlocks(t, 16, []byte("alpha"), []byte("beta"))
	c := New(b, Config{MaxSlots: 4})

	// Miss path.
	r1, err := c.Get(context.Background(), ids[0], false)
	require.NoError(t, err)
	require.Equal(t, "alpha", string(r1.Bytes))
	r1.Release()

	// Hit path: same byte slice address may or may not be reused, but
	// content matches.
	r2, err := c.Get(context.Background(), ids[0], false)
	require.NoError(t, err)
	require.Equal(t, "alpha", string(r2.Bytes))
	r2.Release()

	slots, _ := c.Stats()
	require.Equal(t, 1, slots)
}

func TestCache_LRUEvicts(t *testing.T) {
	b, ids := newFSBackendWithBlocks(t, 16,
		[]byte("a"), []byte("b"), []byte("c"), []byte("d"))
	c := New(b, Config{MaxSlots: 2})

	// Fill: a, b
	r, _ := c.Get(context.Background(), ids[0], false)
	r.Release()
	r, _ = c.Get(context.Background(), ids[1], false)
	r.Release()
	slots, _ := c.Stats()
	require.Equal(t, 2, slots)

	// Re-touch a so b is the LRU.
	r, _ = c.Get(context.Background(), ids[0], false)
	r.Release()

	// Insert c -> evict b.
	r, _ = c.Get(context.Background(), ids[2], false)
	r.Release()
	slots, _ = c.Stats()
	require.Equal(t, 2, slots)

	// b should now miss again -> backend hit (verifiable via cache size + a fresh slot).
	r, err := c.Get(context.Background(), ids[1], false)
	require.NoError(t, err)
	require.Equal(t, "b", string(r.Bytes))
	r.Release()
}

func TestCache_PinPreventsEviction(t *testing.T) {
	b, ids := newFSBackendWithBlocks(t, 16,
		[]byte("a"), []byte("b"), []byte("c"))
	c := New(b, Config{MaxSlots: 1})

	// Pin a.
	r1, err := c.Get(context.Background(), ids[0], true)
	require.NoError(t, err)
	defer r1.Release()

	// Try to insert b: cache is full and the only slot is pinned.
	_, err = c.Get(context.Background(), ids[1], false)
	require.ErrorIs(t, err, ErrSlotExhausted)

	// After releasing a, b can be inserted.
	r1.Release()
	r2, err := c.Get(context.Background(), ids[1], false)
	require.NoError(t, err)
	r2.Release()
}

func TestCache_Singleflight(t *testing.T) {
	// Wrap fs backend to count Get calls.
	rawBackend, ids := newFSBackendWithBlocks(t, 16, []byte("payload"))
	cb := &countingBackend{Backend: rawBackend}
	c := New(cb, Config{MaxSlots: 4})

	const G = 32
	var wg sync.WaitGroup
	for i := 0; i < G; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := c.Get(context.Background(), ids[0], false)
			require.NoError(t, err)
			require.Equal(t, "payload", string(r.Bytes))
			r.Release()
		}()
	}
	wg.Wait()

	require.Equal(t, int32(1), cb.gets.Load(),
		"singleflight should collapse %d concurrent Get into 1 backend call", G)
}

// countingBackend is a thin wrapper that records Get calls.
type countingBackend struct {
	backend.Backend
	gets atomic.Int32
}

func (c *countingBackend) Get(ctx context.Context, key string) (*backend.Object, error) {
	c.gets.Add(1)
	return c.Backend.Get(ctx, key)
}

func TestCache_CtxCancelMid(t *testing.T) {
	b, ids := newFSBackendWithBlocks(t, 16, []byte("hi"))
	c := New(b, Config{MaxSlots: 4})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.Get(ctx, ids[0], false)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCache_BackendErrorPropagates(t *testing.T) {
	b, _ := newFSBackendWithBlocks(t, 16) // empty
	c := New(b, Config{MaxSlots: 4})

	id := make(manifest.BlockID, 16)
	for i := range id {
		id[i] = 0xFF
	}
	_, err := c.Get(context.Background(), id, false)
	require.ErrorIs(t, err, backend.ErrNotFound)
}

func TestCache_SoftLimitOverflowAndShrink(t *testing.T) {
	b, ids := newFSBackendWithBlocks(t, 16, []byte("a"), []byte("b"), []byte("c"))
	c := New(b, Config{MaxSlots: 1, SoftLimit: true})
	require.Equal(t, 1, c.MaxSlots())

	r1, err := c.Get(context.Background(), ids[0], true)
	require.NoError(t, err)
	require.True(t, c.Has(ids[0].String()))
	require.Equal(t, 1, c.Len())

	// All slots pinned, SoftLimit allows temporary growth above MaxSlots.
	r2, err := c.Get(context.Background(), ids[1], true)
	require.NoError(t, err)
	require.Equal(t, 2, c.Len())
	r3p, err := c.Get(context.Background(), ids[2], true)
	require.NoError(t, err)
	require.Equal(t, 3, c.Len())

	// Releasing one pin shrinks to 2; the remaining 2 are pinned so shrinkLocked stops.
	r1.Release()
	require.Equal(t, 2, c.Len())
	r2.Release()
	require.Equal(t, 1, c.Len())
	r3p.Release()
	require.Equal(t, 1, c.Len())

	// Inserting a third entry evicts the unpinned slot instead of growing.
	r3, err := c.Get(context.Background(), ids[2], false)
	require.NoError(t, err)
	r3.Release()
	require.Equal(t, 1, c.Len())
	require.True(t, c.Has(ids[2].String()))
}
