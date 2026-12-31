package cleanup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"iter"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
)

type renewSpyBackend struct {
	backend.Backend
	lockPuts atomic.Int32
	failAt   int32
}

func (r *renewSpyBackend) PutIfMatch(ctx context.Context, key string, body io.Reader,
	opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	if key == lockKey && ifMatch != backend.ETagAny {
		n := r.lockPuts.Add(1)
		if r.failAt > 0 && n >= r.failAt {
			return "", backend.ErrPreconditionFailed
		}
	}
	return r.Backend.PutIfMatch(ctx, key, body, opts, ifMatch)
}

type errListDeleteBackend struct {
	backend.Backend
	listErr error
	delErr  error
}

func (e *errListDeleteBackend) List(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error] {
	if e.listErr != nil {
		return func(yield func(backend.ObjectInfo, error) bool) {
			yield(backend.ObjectInfo{}, e.listErr)
		}
	}
	return e.Backend.List(ctx, prefix)
}

func (e *errListDeleteBackend) Delete(ctx context.Context, key string) error {
	if e.delErr != nil {
		return e.delErr
	}
	return e.Backend.Delete(ctx, key)
}

func TestAcquireLock_RenewsHeartbeatAndReleasesLatestETag(t *testing.T) {
	base, err := fsbk.New(t.TempDir())
	require.NoError(t, err)
	spy := &renewSpyBackend{Backend: base}

	now := time.Unix(1_700_000_000, 0)
	release, err := acquireLock(context.Background(), spy, "owner-1", func() time.Time { return now }, 10*time.Millisecond)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return spy.lockPuts.Load() >= 1
	}, 2*time.Second, 5*time.Millisecond, "lock heartbeat should renew")

	release()
	_, err = base.Get(context.Background(), lockKey)
	require.ErrorIs(t, err, backend.ErrNotFound, "release must delete lock using latest renewed ETag")

	// Renewal failure stops heartbeat goroutine cleanly.
	spyFail := &renewSpyBackend{Backend: base, failAt: 1}
	releaseFail, err := acquireLock(context.Background(), spyFail, "owner-2", func() time.Time { return now }, 10*time.Millisecond)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return spyFail.lockPuts.Load() >= 1
	}, 2*time.Second, 5*time.Millisecond)
	releaseFail()

	// Context cancellation stops heartbeat goroutine cleanly before release closes stopCh.
	ctxCancel, cancel := context.WithCancel(context.Background())
	releaseCancel, err := acquireLock(ctxCancel, base, "owner-3", func() time.Time { return now }, time.Hour)
	require.NoError(t, err)
	cancel()
	time.Sleep(20 * time.Millisecond)
	releaseCancel()
	_, err = base.Get(context.Background(), lockKey)
	require.ErrorIs(t, err, backend.ErrNotFound)
}

func TestCleanupInternalEdges(t *testing.T) {
	ctx := context.Background()
	require.Equal(t, maxCleanupConcurrency, (Options{Concurrency: maxCleanupConcurrency + 10}).concurrency())

	base, err := fsbk.New(t.TempDir())
	require.NoError(t, err)
	m := &manifest.Manifest{Version: manifest.Version, BlockSize: 4096, NameBytes: 16}
	enc, err := m.Encode()
	require.NoError(t, err)
	_, err = base.Put(ctx, manifest.ManifestFile, bytes.NewReader(enc), backend.PutOptions{ContentLength: int64(len(enc))})
	require.NoError(t, err)
	// Non-hex .bcv file must be ignored by orphan scanner.
	_, err = base.Put(ctx, "not-a-block.bcv", bytes.NewReader([]byte("x")), backend.PutOptions{ContentLength: 1})
	require.NoError(t, err)
	_, err = Run(ctx, base, Options{GracePeriod: 0})
	require.NoError(t, err)

	// List error bubbles out of runBatch.
	listErr := errors.New("list boom")
	_, err = Run(ctx, &errListDeleteBackend{Backend: base, listErr: listErr}, Options{GracePeriod: 0})
	require.ErrorIs(t, err, listErr)

	// deleteBlocks handles concurrency <= 0 and parallel delete errors.
	delErr := errors.New("del boom")
	ids := []manifest.BlockID{bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{2}, 16)}
	_, err = deleteBlocks(ctx, &errListDeleteBackend{Backend: base, delErr: delErr}, ids, 0)
	require.ErrorIs(t, err, delErr)
}
