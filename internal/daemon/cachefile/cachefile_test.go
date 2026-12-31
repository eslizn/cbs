package cachefile

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/eslizn/cbs"
)

func openTestDB(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?mode=rwc")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func TestOfficialCacheFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(context.Background(), dir, 4096, openTestDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	meta := BlockMeta{Position: 3, BlockID: []byte{1, 2, 3}, Database: 7, DBPos: 2, DBVersion: 4}
	if err := c.PutBlock(context.Background(), meta, []byte("payload")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4096)
	if err := c.GetBlock(meta, got); err != nil {
		t.Fatal(err)
	}
	if string(got[:7]) != "payload" {
		t.Fatalf("block data = %q", got[:7])
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, DatabaseName)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, DataName)); err != nil {
		t.Fatal(err)
	}
}

func TestManagerRestoresMetadataAndReusesUnpinnedSlots(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(context.Background(), dir, 16, openTestDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	m, err := NewManager(c, 32)
	if err != nil {
		t.Fatal(err)
	}
	first, err := m.Put(context.Background(), BlockMeta{Position: -1, BlockID: []byte{1}}, []byte("one"))
	if err != nil {
		t.Fatal(err)
	}
	first.Release()
	second, err := m.Put(context.Background(), BlockMeta{Position: -1, BlockID: []byte{2}}, []byte("two"))
	if err != nil {
		t.Fatal(err)
	}
	second.Release()
	if slots, resident, _ := m.Stats(); slots != 2 || resident != 2 {
		t.Fatalf("stats = %d/%d", slots, resident)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	c, err = Open(context.Background(), dir, 16, openTestDB)
	if err != nil {
		t.Fatal(err)
	}
	m, err = NewManager(c, 32)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := m.Acquire(context.Background(), []byte{2})
	if err != nil {
		t.Fatal(err)
	}
	if string(lease.Data[:3]) != "two" {
		t.Fatalf("restored data = %q", lease.Data[:3])
	}
	lease.Release()
}

func TestManagerAcquireReturnsPersistentReadError(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(context.Background(), dir, 16, openTestDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	m, err := NewManager(c, 16)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := m.Put(context.Background(), BlockMeta{Position: -1, BlockID: []byte{1}}, []byte("one"))
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, DataName)); err != nil {
		t.Fatal(err)
	}

	c, err = Open(context.Background(), dir, 16, openTestDB)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m, err = NewManager(c, 16)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Acquire(context.Background(), []byte{1}); err == nil {
		t.Fatal("Acquire succeeded with a missing persistent cache block")
	}
}

func TestManagerAcquireDiscardsStaleReadAfterSlotReuse(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(context.Background(), dir, 16, openTestDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	m, err := NewManager(c, 16)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := m.Put(context.Background(), BlockMeta{Position: -1, BlockID: []byte{1}}, []byte("one"))
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	c, err = Open(context.Background(), dir, 16, openTestDB)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m, err = NewManager(c, 16)
	if err != nil {
		t.Fatal(err)
	}
	readStarted := make(chan struct{})
	allowRead := make(chan struct{})
	m.acquireReadHook = func() {
		close(readStarted)
		<-allowRead
	}
	result := make(chan error, 1)
	go func() {
		_, acquireErr := m.Acquire(context.Background(), []byte{1})
		result <- acquireErr
	}()
	<-readStarted
	replacement, err := m.Put(context.Background(), BlockMeta{Position: -1, BlockID: []byte{2}}, []byte("two"))
	if err != nil {
		t.Fatal(err)
	}
	replacement.Release()
	close(allowRead)
	if err := <-result; !errors.Is(err, ErrBlockNotCached) {
		t.Fatalf("Acquire after slot reuse = %v, want ErrBlockNotCached", err)
	}
}

func TestManagerRejectsEvictingPinnedSlots(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(context.Background(), dir, 16, openTestDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	m, err := NewManager(c, 16)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := m.Put(context.Background(), BlockMeta{Position: -1, BlockID: []byte{1}}, []byte("one"))
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if _, err := m.Put(context.Background(), BlockMeta{Position: -1, BlockID: []byte{2}}, []byte("two")); err == nil {
		t.Fatal("put evicted pinned slot")
	}
}

func TestSecureCacheFileDoesNotStorePlaintext(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(context.Background(), dir, 16, openTestDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	defer c.Close()
	if err := c.SetKey([]byte("0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	meta := BlockMeta{Position: 0, BlockID: []byte{9}}
	if err := c.PutBlock(context.Background(), meta, []byte("secret")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, DataName))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw[:6]) == "secret" {
		t.Fatal("plaintext was written to secure cache")
	}
	got := make([]byte, 16)
	if err := c.GetBlock(meta, got); err != nil {
		t.Fatal(err)
	}
	if string(got[:6]) != "secret" {
		t.Fatalf("decrypted data = %q", got[:6])
	}
}

func TestManagerSoftLimitAndSingleflight(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c, err := Open(ctx, dir, 16, openTestDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	m, err := NewManager(c, 16)
	if err != nil {
		t.Fatal(err)
	}
	m.SetSoftLimit(true)

	// Pin base slot 1, then insert a second block -> softLimit allocates overflow slot.
	l1, err := m.Put(ctx, BlockMeta{Position: -1, BlockID: []byte{1}}, []byte("one"))
	if err != nil {
		t.Fatalf("put block 1: %v", err)
	}
	l2, err := m.Put(ctx, BlockMeta{Position: -1, BlockID: []byte{2}}, []byte("two"))
	if err != nil {
		t.Fatalf("put block 2 under softLimit: %v", err)
	}
	slots, _, pinned := m.Stats()
	if slots < 2 || pinned != 2 {
		t.Fatalf("expected >= 2 slots and 2 pinned under softLimit, got slots=%d pinned=%d", slots, pinned)
	}
	l2.Release()
	l1.Release()
	slotsAfter, _, pinnedAfter := m.Stats()
	if slotsAfter != 1 || pinnedAfter != 0 {
		t.Fatalf("expected shrink to 1 slot and 0 pinned after release, got slots=%d pinned=%d", slotsAfter, pinnedAfter)
	}

	// Concurrent Ensure calls for the same block ID coalesce into a single fetch.
	var fetches atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var wg sync.WaitGroup
	errsCh := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, eErr := m.Ensure(ctx, BlockMeta{Position: -1, BlockID: []byte{9}}, func(context.Context) ([]byte, error) {
				fetches.Add(1)
				once.Do(func() { close(started) })
				select {
				case <-release:
				case <-time.After(2 * time.Second):
				}
				return []byte("singleflight-ok"), nil
			})
			if eErr != nil {
				errsCh <- eErr
				return
			}
			l.Release()
		}()
	}
	<-started
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errsCh)
	for e := range errsCh {
		t.Fatalf("Ensure error: %v", e)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("Ensure singleflight fetched %d times, want 1", got)
	}

	// Empty BlockID bypasses singleflight (put error and fetch error).
	if _, err := m.Ensure(ctx, BlockMeta{Position: -1}, func(context.Context) ([]byte, error) {
		return []byte("no-id"), nil
	}); err == nil || !strings.Contains(err.Error(), "block identity is required") {
		t.Fatalf("Ensure empty BlockID err = %v, want block identity is required", err)
	}
	wantErr := errors.New("fetch-boom")
	if _, err := m.Ensure(ctx, BlockMeta{Position: -1}, func(context.Context) ([]byte, error) {
		return nil, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("Ensure empty BlockID error = %v, want %v", err, wantErr)
	}

	// Nil inflight map initializes lazily; waiter sees ctx cancel and non-canceled leader error.
	m.mu.Lock()
	m.inflight = nil
	m.mu.Unlock()
	leadStarted := make(chan struct{})
	leadRelease := make(chan struct{})
	leadErrCh := make(chan error, 1)
	go func() {
		_, err := m.Ensure(ctx, BlockMeta{Position: -1, BlockID: []byte{10}}, func(context.Context) ([]byte, error) {
			close(leadStarted)
			<-leadRelease
			return nil, wantErr
		})
		leadErrCh <- err
	}()
	<-leadStarted
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := m.Ensure(cancelCtx, BlockMeta{Position: -1, BlockID: []byte{10}}, func(context.Context) ([]byte, error) {
		return []byte("never"), nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter cancel err = %v, want context.Canceled", err)
	}
	waiterErrCh := make(chan error, 1)
	go func() {
		_, err := m.Ensure(ctx, BlockMeta{Position: -1, BlockID: []byte{10}}, func(context.Context) ([]byte, error) {
			return []byte("never"), nil
		})
		waiterErrCh <- err
	}()
	time.Sleep(15 * time.Millisecond)
	close(leadRelease)
	if err := <-leadErrCh; !errors.Is(err, wantErr) {
		t.Fatalf("leader err = %v, want %v", err, wantErr)
	}
	if err := <-waiterErrCh; !errors.Is(err, wantErr) {
		t.Fatalf("waiter err = %v, want %v", err, wantErr)
	}

	// Waiter retries when leader fails with context.Canceled while waiter ctx is live.
	lead2Started := make(chan struct{})
	lead2Release := make(chan struct{})
	lead2ErrCh := make(chan error, 1)
	go func() {
		_, err := m.Ensure(ctx, BlockMeta{Position: -1, BlockID: []byte{11}}, func(context.Context) ([]byte, error) {
			close(lead2Started)
			<-lead2Release
			return nil, context.Canceled
		})
		lead2ErrCh <- err
	}()
	<-lead2Started
	retryDone := make(chan error, 1)
	go func() {
		l, err := m.Ensure(ctx, BlockMeta{Position: -1, BlockID: []byte{11}}, func(context.Context) ([]byte, error) {
			return []byte("retry-ok"), nil
		})
		if l != nil {
			l.Release()
		}
		retryDone <- err
	}()
	time.Sleep(15 * time.Millisecond)
	close(lead2Release)
	if err := <-lead2ErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("lead2 err = %v, want context.Canceled", err)
	}
	if err := <-retryDone; err != nil {
		t.Fatalf("retry waiter err = %v", err)
	}

	// Panic in fetch clears inflight and notifies waiters via defer.
	func() {
		defer func() { _ = recover() }()
		_, _ = m.Ensure(ctx, BlockMeta{Position: -1, BlockID: []byte{12}}, func(context.Context) ([]byte, error) {
			panic("boom")
		})
	}()

	// shrinkLocked breaks cleanly when every overflow slot is pinned.
	p1, err := m.Put(ctx, BlockMeta{Position: -1, BlockID: []byte{20}}, []byte("p1"))
	if err != nil {
		t.Fatal(err)
	}
	p2, err := m.Put(ctx, BlockMeta{Position: -1, BlockID: []byte{21}}, []byte("p2"))
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	deleted := m.shrinkLocked()
	m.mu.Unlock()
	if len(deleted) != 0 {
		t.Fatalf("shrinkLocked evicted pinned slots: %v", deleted)
	}
	p2.Release()
	p1.Release()
}
