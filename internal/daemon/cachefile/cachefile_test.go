package cachefile

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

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
