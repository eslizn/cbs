package cleanup_test

import (
	"bytes"
	"context"
	"io"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/cleanup"
	"github.com/eslizn/cbs/cloud/manifest"
)

// idHex generates a deterministic 24-byte BlockID from a label.
func idHex(label byte) manifest.BlockID {
	out := make(manifest.BlockID, 24)
	for i := range out {
		out[i] = label
	}
	return out
}

type conflictManifestCAS struct {
	backend.Backend
	cancel  context.CancelFunc
	deletes int
}

func (b *conflictManifestCAS) PutIfMatch(ctx context.Context, key string, body io.Reader,
	opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	if key == manifest.ManifestFile {
		if b.cancel != nil {
			b.cancel()
		}
		return "", backend.ErrPreconditionFailed
	}
	return b.Backend.PutIfMatch(ctx, key, body, opts, ifMatch)
}

func (b *conflictManifestCAS) Delete(ctx context.Context, key string) error {
	if strings.HasSuffix(key, ".bcv") && key != manifest.ManifestFile && key != manifest.KVFile && key != "cleanup.lock" {
		b.deletes++
	}
	return b.Backend.Delete(ctx, key)
}

func putManifest(t *testing.T, b backend.Backend, m *manifest.Manifest) {
	t.Helper()
	enc, err := m.Encode()
	require.NoError(t, err)
	etag, err := b.Put(context.Background(), manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{ContentLength: int64(len(enc))})
	require.NoError(t, err)
	m.ETag = string(etag)
}

func putBlock(t *testing.T, b backend.Backend, id manifest.BlockID) {
	t.Helper()
	body := make([]byte, 16)
	copy(body, id)
	_, err := b.Put(context.Background(), id.Filename(),
		bytes.NewReader(body), backend.PutOptions{ContentLength: int64(len(body))})
	require.NoError(t, err)
}

func TestCleanup_DeletesExpiredDelBlocks(t *testing.T) {
	dir := t.TempDir()
	b, err := fsbk.New(dir)
	require.NoError(t, err)

	live := idHex('L')
	expired := idHex('E')
	putBlock(t, b, live)
	putBlock(t, b, expired)

	now := time.Now()
	expiredEntry := manifest.GCEntry{
		BlockID: expired,
		Time:    uint64(now.Add(-2 * time.Hour).UnixMilli()),
	}
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{
			DbID: 1, Version: 1, Name: "app",
			BlocksOrig: []manifest.BlockID{live},
		}},
		DelBlocks: []manifest.GCEntry{expiredEntry},
	}
	putManifest(t, b, m)

	stats, err := cleanup.Run(context.Background(), b, cleanup.Options{
		Now: func() time.Time { return now },
	})
	require.NoError(t, err)
	require.Equal(t, 1, stats.DelEntriesCleared)

	_, err = b.Get(context.Background(), expired.Filename())
	require.ErrorIs(t, err, backend.ErrNotFound, "expired block must be deleted")
	_, err = b.Get(context.Background(), live.Filename())
	require.NoError(t, err, "live block must remain")
}

func TestCleanup_DoesNotDeleteBlockWhenManifestCASConflicts(t *testing.T) {
	dir := t.TempDir()
	base, err := fsbk.New(dir)
	require.NoError(t, err)

	expired := idHex('C')
	putBlock(t, base, expired)
	now := time.Now()
	putManifest(t, base, &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs:       []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
		DelBlocks: []manifest.GCEntry{{BlockID: expired, Time: uint64(now.Add(-time.Hour).UnixMilli())}},
	})

	ctx, cancel := context.WithCancel(context.Background())
	b := &conflictManifestCAS{Backend: base, cancel: cancel}
	_, err = cleanup.Run(ctx, b, cleanup.Options{Now: func() time.Time { return now }})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 0, b.deletes, "CAS conflict must happen before any block deletion")
	_, err = base.Get(context.Background(), expired.Filename())
	require.NoError(t, err, "block must remain when manifest CAS did not land")
}

func TestCleanup_HonoursGracePeriod(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)

	pending := idHex('P')
	putBlock(t, b, pending)

	now := time.Now()
	pendingEntry := manifest.GCEntry{
		BlockID: pending,
		Time:    uint64(now.Add(-30 * time.Second).UnixMilli()),
	}
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs:       []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
		DelBlocks: []manifest.GCEntry{pendingEntry},
	}
	putManifest(t, b, m)

	stats, err := cleanup.Run(context.Background(), b, cleanup.Options{
		GracePeriod: 60 * time.Second,
		Now:         func() time.Time { return now },
	})
	require.NoError(t, err)
	require.Equal(t, 0, stats.DelEntriesCleared, "still within grace period")

	_, err = b.Get(context.Background(), pending.Filename())
	require.NoError(t, err)
}

func TestCleanup_FindsSchedulesAndDeletesStrayBlocksTwoPhase(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)

	live := idHex('L')
	stray := idHex('S')
	putBlock(t, b, live)
	putBlock(t, b, stray)

	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{
			DbID: 1, Version: 1, Name: "app",
			BlocksOrig: []manifest.BlockID{live},
		}},
	}
	putManifest(t, b, m)

	t0 := time.Unix(1_700_000_000, 0)
	// Phase 1: discover stray and schedule it into DelBlocks without deleting body.
	stats1, err := cleanup.Run(context.Background(), b, cleanup.Options{
		GracePeriod: 60 * time.Second,
		Now:         func() time.Time { return t0 },
	})
	require.NoError(t, err)
	require.Equal(t, 1, stats1.StrayBlocksFound)
	require.Equal(t, 0, stats1.DelEntriesCleared)
	require.Equal(t, 0, stats1.BlocksDeleted)
	require.Equal(t, 0, stats1.StrayBlocksDeleted)
	_, err = b.Get(context.Background(), stray.Filename())
	require.NoError(t, err, "phase 1 must NOT delete stray before grace period")

	// Still inside grace period: nothing cleared yet.
	statsMid, err := cleanup.Run(context.Background(), b, cleanup.Options{
		GracePeriod: 60 * time.Second,
		Now:         func() time.Time { return t0.Add(30 * time.Second) },
	})
	require.NoError(t, err)
	require.Equal(t, 0, statsMid.StrayBlocksFound)
	require.Equal(t, 0, statsMid.DelEntriesCleared)
	_, err = b.Get(context.Background(), stray.Filename())
	require.NoError(t, err)

	// Phase 2: after grace period elapses, stray is deleted from manifest and backend.
	stats2, err := cleanup.Run(context.Background(), b, cleanup.Options{
		GracePeriod: 60 * time.Second,
		Now:         func() time.Time { return t0.Add(61 * time.Second) },
	})
	require.NoError(t, err)
	require.Equal(t, 1, stats2.DelEntriesCleared)
	require.Equal(t, 1, stats2.BlocksDeleted)
	require.Equal(t, 0, stats2.StrayBlocksDeleted)
	_, err = b.Get(context.Background(), stray.Filename())
	require.ErrorIs(t, err, backend.ErrNotFound)
	_, err = b.Get(context.Background(), live.Filename())
	require.NoError(t, err)
}

func TestCleanup_DryRun(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	stray := idHex('S')
	putBlock(t, b, stray)
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
	}
	putManifest(t, b, m)

	stats, err := cleanup.Run(context.Background(), b, cleanup.Options{DryRun: true})
	require.NoError(t, err)
	require.Equal(t, 1, stats.StrayBlocksFound)
	require.Equal(t, 0, stats.DelEntriesCleared)

	_, err = b.Get(context.Background(), stray.Filename())
	require.NoError(t, err, "DryRun must not actually delete")
}

func TestCleanup_LockExclusion(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
	}
	putManifest(t, b, m)

	// Plant a non-expired lock.
	now := time.Now()
	body := []byte(`9999999999999` + "\nimpostor")
	_, err := b.Put(context.Background(), "cleanup.lock",
		bytes.NewReader(body), backend.PutOptions{})
	require.NoError(t, err)

	_, err = cleanup.Run(context.Background(), b, cleanup.Options{
		Now: func() time.Time { return now },
	})
	require.ErrorIs(t, err, cleanup.ErrCleanupRunning)
}

func TestCleanup_StaleLockStolen(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
	}
	putManifest(t, b, m)

	// Plant an EXPIRED lock (Until = 1 second after epoch).
	body := []byte(`1000` + "\ndead-process")
	_, err := b.Put(context.Background(), "cleanup.lock",
		bytes.NewReader(body), backend.PutOptions{})
	require.NoError(t, err)

	now := time.Now()
	stats, err := cleanup.Run(context.Background(), b, cleanup.Options{
		Now: func() time.Time { return now },
	})
	require.NoError(t, err)
	require.NotNil(t, stats)
}

func TestCleanup_BatchSize_Splits(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)

	// 5 stray blocks.
	for i := byte('A'); i <= 'E'; i++ {
		putBlock(t, b, idHex(i))
	}
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
	}
	putManifest(t, b, m)

	t0 := time.Unix(1_700_000_000, 0)
	var batchCount int
	stats, err := cleanup.Run(context.Background(), b, cleanup.Options{
		BatchSize:        2,
		MaxObjectsPerRun: 0, // default 1024
		BatchPause:       1 * time.Millisecond,
		GracePeriod:      60 * time.Second,
		Now:              func() time.Time { return t0 },
		Progress: func(s *cleanup.Stats) {
			batchCount = s.BatchesProcessed
		},
	})
	require.NoError(t, err)
	require.Equal(t, 5, stats.StrayBlocksFound)
	require.GreaterOrEqual(t, batchCount, 3, "at least 3 batches for 5 strays at BatchSize=2")

	// Phase 2 after grace period deletes all 5 scheduled entries in batches.
	stats2, err := cleanup.Run(context.Background(), b, cleanup.Options{
		BatchSize:        2,
		MaxObjectsPerRun: 0,
		BatchPause:       1 * time.Millisecond,
		GracePeriod:      60 * time.Second,
		Now:              func() time.Time { return t0.Add(61 * time.Second) },
	})
	require.NoError(t, err)
	require.Equal(t, 5, stats2.DelEntriesCleared)
}

func TestCleanup_Idempotent_NothingToDo(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
	}
	putManifest(t, b, m)

	stats, err := cleanup.Run(context.Background(), b, cleanup.Options{})
	require.NoError(t, err)
	require.Equal(t, 0, stats.StrayBlocksDeleted)
	require.Equal(t, 0, stats.DelEntriesCleared)
}

func TestCleanup_LockReleasedAfterRun(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
	}
	putManifest(t, b, m)

	_, err := cleanup.Run(context.Background(), b, cleanup.Options{})
	require.NoError(t, err)

	// lock should be gone.
	_, err = b.Get(context.Background(), "cleanup.lock")
	require.ErrorIs(t, err, backend.ErrNotFound)
}

// silence unused imports if the test file shrinks later.
var _ = io.EOF
var _ = strings.NewReader

func TestCleanup_StatsBlocksDeletedAndSameRunStrayDeletion(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1_700_000_000, 0)
	expiredTs := uint64(t0.Add(-2 * time.Minute).UnixMilli())

	// 1. Same-run stray scheduling + deletion (GracePeriod < 0).
	dir1 := t.TempDir()
	b1Raw, err := fsbk.New(dir1)
	require.NoError(t, err)
	live := idHex('L')
	stray := idHex('S')
	expired := idHex('E')
	missing := idHex('M')
	putBlock(t, b1Raw, live)
	putBlock(t, b1Raw, stray)
	putBlock(t, b1Raw, expired)
	m1 := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{
			DbID: 1, Version: 1, Name: "app",
			BlocksOrig: []manifest.BlockID{live},
		}},
		DelBlocks: []manifest.GCEntry{
			{BlockID: expired, Time: expiredTs},
			{BlockID: missing, Time: expiredTs},
			{BlockID: live, Time: expiredTs},
		},
	}
	putManifest(t, b1Raw, m1)

	b1 := notFoundDeleteBackend{Backend: b1Raw, missingKey: missing.Filename()}
	stats, err := cleanup.Run(ctx, b1, cleanup.Options{
		GracePeriod: -1,
		BatchPause:  -1,
		Now:         func() time.Time { return t0 },
	})
	require.NoError(t, err)
	require.Equal(t, 1, stats.StrayBlocksFound)
	require.Equal(t, 4, stats.DelEntriesCleared)
	require.Equal(t, 2, stats.BlocksDeleted)
	require.Equal(t, 1, stats.StrayBlocksDeleted)

	_, err = b1Raw.Get(ctx, live.Filename())
	require.NoError(t, err)
	_, err = b1Raw.Get(ctx, stray.Filename())
	require.ErrorIs(t, err, backend.ErrNotFound)
	_, err = b1Raw.Get(ctx, expired.Filename())
	require.ErrorIs(t, err, backend.ErrNotFound)

	// 2. DryRun with expired deletable, expired live (skipBody), and stray.
	dir2 := t.TempDir()
	b2, err := fsbk.New(dir2)
	require.NoError(t, err)
	putBlock(t, b2, live)
	putBlock(t, b2, stray)
	putBlock(t, b2, expired)
	m2 := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{
			DbID: 1, Version: 1, Name: "app",
			BlocksOrig: []manifest.BlockID{live},
		}},
		DelBlocks: []manifest.GCEntry{
			{BlockID: expired, Time: expiredTs},
			{BlockID: live, Time: expiredTs},
		},
	}
	putManifest(t, b2, m2)

	dryStats, err := cleanup.Run(ctx, b2, cleanup.Options{
		DryRun:      true,
		GracePeriod: 60 * time.Second,
		Now:         func() time.Time { return t0 },
	})
	require.NoError(t, err)
	require.Equal(t, 2, dryStats.DelEntriesCleared)
	require.Equal(t, 1, dryStats.BlocksDeleted)
	require.Equal(t, 1, dryStats.StrayBlocksFound)
	require.Equal(t, 0, dryStats.StrayBlocksDeleted)

	_, err = b2.Get(ctx, expired.Filename())
	require.NoError(t, err)
	_, err = b2.Get(ctx, stray.Filename())
	require.NoError(t, err)
}

type notFoundDeleteBackend struct {
	backend.Backend
	missingKey string
}

func (b notFoundDeleteBackend) Delete(ctx context.Context, key string) error {
	if key == b.missingKey {
		return backend.ErrNotFound
	}
	return b.Backend.Delete(ctx, key)
}

type spyCleanupBackend struct {
	backend.Backend
	listCalls  int
	batchCalls int
	batchErr   error
}

func (s *spyCleanupBackend) List(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error] {
	s.listCalls++
	return s.Backend.List(ctx, prefix)
}

func (s *spyCleanupBackend) Capabilities() backend.Capabilities {
	c := s.Backend.Capabilities()
	c.BatchDelete = true
	return c
}

func (s *spyCleanupBackend) DeleteBatch(ctx context.Context, keys []string) error {
	s.batchCalls++
	if s.batchErr != nil {
		return s.batchErr
	}
	for _, k := range keys {
		if err := s.Backend.Delete(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

func TestCleanup_SinglePassListFindOrphansAndBatchDelete(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1_700_000_000, 0)

	// 1. Single-pass List across multiple batches (> BatchSize strays).
	dir := t.TempDir()
	base, err := fsbk.New(dir)
	require.NoError(t, err)
	for i := byte(1); i <= 70; i++ {
		putBlock(t, base, idHex(i))
	}
	putManifest(t, base, &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
	})
	spy := &spyCleanupBackend{Backend: base}
	stats, err := cleanup.Run(ctx, spy, cleanup.Options{
		BatchSize:   16,
		BatchPause:  -1,
		GracePeriod: 60 * time.Second,
		Now:         func() time.Time { return t0 },
	})
	require.NoError(t, err)
	require.Equal(t, 70, stats.StrayBlocksFound)
	require.Equal(t, 1, spy.listCalls, "List must run at most once per cleanup.Run")

	// 2. FindOrphans=false skips List completely and uses BatchDeleter in Phase 2.
	noFind := false
	stats2, err := cleanup.Run(ctx, spy, cleanup.Options{
		BatchSize:   32,
		BatchPause:  -1,
		GracePeriod: 60 * time.Second,
		FindOrphans: &noFind,
		Now:         func() time.Time { return t0.Add(61 * time.Second) },
	})
	require.NoError(t, err)
	require.Equal(t, 1, spy.listCalls, "FindOrphans=false must not call List")
	require.Equal(t, 70, stats2.DelEntriesCleared)
	require.Equal(t, 70, stats2.BlocksDeleted)
	require.Equal(t, 3, spy.batchCalls)

	// 3. BatchDeleter error falls back to per-key deletes safely.
	dir2 := t.TempDir()
	base2, err := fsbk.New(dir2)
	require.NoError(t, err)
	e1, e2 := idHex(0xA1), idHex(0xA2)
	putBlock(t, base2, e1)
	putBlock(t, base2, e2)
	oldTs := uint64(t0.Add(-2 * time.Minute).UnixMilli())
	putManifest(t, base2, &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
		DelBlocks: []manifest.GCEntry{
			{BlockID: e1, Time: oldTs},
			{BlockID: e2, Time: oldTs},
		},
	})
	spyFallback := &spyCleanupBackend{Backend: base2, batchErr: backend.ErrUnsupportedCapab}
	stats3, err := cleanup.Run(ctx, spyFallback, cleanup.Options{
		BatchPause:  -1,
		FindOrphans: &noFind,
		Concurrency: 2,
		GracePeriod: 60 * time.Second,
		Now:         func() time.Time { return t0 },
	})
	require.NoError(t, err)
	require.Equal(t, 1, spyFallback.batchCalls)
	require.Equal(t, 2, stats3.BlocksDeleted)
}
