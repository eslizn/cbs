package cleanup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"iter"
	"testing"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/stretchr/testify/require"
)

type stubLockBackend struct {
	backend.Backend
	putIfMatchFn    func(ctx context.Context, key string, body io.Reader, opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error)
	getFn           func(ctx context.Context, key string) (*backend.Object, error)
	deleteFn        func(ctx context.Context, key string) error
	deleteIfMatchFn func(ctx context.Context, key string, ifMatch backend.ETag) error
	listFn          func(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error]
}

func (s *stubLockBackend) PutIfMatch(ctx context.Context, key string, body io.Reader, opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	if s.putIfMatchFn != nil {
		return s.putIfMatchFn(ctx, key, body, opts, ifMatch)
	}
	return s.Backend.PutIfMatch(ctx, key, body, opts, ifMatch)
}

func (s *stubLockBackend) Get(ctx context.Context, key string) (*backend.Object, error) {
	if s.getFn != nil {
		return s.getFn(ctx, key)
	}
	return s.Backend.Get(ctx, key)
}

func (s *stubLockBackend) Delete(ctx context.Context, key string) error {
	if s.deleteFn != nil {
		return s.deleteFn(ctx, key)
	}
	return s.Backend.Delete(ctx, key)
}

func (s *stubLockBackend) DeleteIfMatch(ctx context.Context, key string, ifMatch backend.ETag) error {
	if s.deleteIfMatchFn != nil {
		return s.deleteIfMatchFn(ctx, key, ifMatch)
	}
	return s.Backend.DeleteIfMatch(ctx, key, ifMatch)
}

func (s *stubLockBackend) List(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error] {
	if s.listFn != nil {
		return s.listFn(ctx, prefix)
	}
	return s.Backend.List(ctx, prefix)
}

func TestCleanup_ConflictPauseDeleteErrAndLockEdges(t *testing.T) {
	ctx := context.Background()
	now := func() time.Time { return time.Unix(1_700_000_000, 0) }
	boom := errors.New("storage down")

	// 1. Conflict pause + retry succeeds on 2nd attempt.
	baseFS, err := fsbk.New(t.TempDir())
	require.NoError(t, err)
	blk := make(manifest.BlockID, 24)
	blk[0] = 0x55
	_, err = baseFS.Put(ctx, blk.Filename(), bytes.NewReader([]byte("x")), backend.PutOptions{ContentLength: 1})
	require.NoError(t, err)
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24,
		DelBlocks: []manifest.GCEntry{{BlockID: blk, Time: 1}},
	}
	raw, err := m.Encode()
	require.NoError(t, err)
	_, err = baseFS.Put(ctx, manifest.ManifestFile, bytes.NewReader(raw), backend.PutOptions{ContentLength: int64(len(raw))})
	require.NoError(t, err)

	conflicts := 0
	bRetry := &stubLockBackend{
		Backend: baseFS,
		putIfMatchFn: func(ctx context.Context, key string, body io.Reader, opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
			if key == manifest.ManifestFile && conflicts == 0 {
				conflicts++
				return "", backend.ErrPreconditionFailed
			}
			return baseFS.PutIfMatch(ctx, key, body, opts, ifMatch)
		},
	}
	st, err := Run(ctx, bRetry, Options{BatchPause: time.Millisecond, GracePeriod: time.Second, Now: now})
	require.NoError(t, err)
	require.Equal(t, 1, st.ConflictRetries)
	require.Equal(t, 1, st.DelEntriesCleared)

	// 2. Delete returning non-ErrNotFound surfaces error.
	m2 := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24,
		DelBlocks: []manifest.GCEntry{{BlockID: blk, Time: 1}},
	}
	raw2, err := m2.Encode()
	require.NoError(t, err)
	_, err = baseFS.Put(ctx, manifest.ManifestFile, bytes.NewReader(raw2), backend.PutOptions{ContentLength: int64(len(raw2))})
	require.NoError(t, err)
	bDelErr := &stubLockBackend{
		Backend:  baseFS,
		deleteFn: func(context.Context, string) error { return boom },
	}
	_, err = Run(ctx, bDelErr, Options{BatchPause: time.Millisecond, GracePeriod: time.Second, Now: now})
	require.ErrorIs(t, err, boom)

	// 2b. Manifest PutIfMatch returning non-precondition error surfaces error.
	_, err = baseFS.Put(ctx, manifest.ManifestFile, bytes.NewReader(raw2), backend.PutOptions{ContentLength: int64(len(raw2))})
	require.NoError(t, err)
	bPutErr := &stubLockBackend{
		Backend: baseFS,
		putIfMatchFn: func(ctx context.Context, key string, body io.Reader, opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
			if key == manifest.ManifestFile {
				return "", boom
			}
			return baseFS.PutIfMatch(ctx, key, body, opts, ifMatch)
		},
	}
	_, err = Run(ctx, bPutErr, Options{BatchPause: time.Millisecond, GracePeriod: time.Second, Now: now})
	require.ErrorIs(t, err, boom)

	// 2c. Empty DB with missing ParentID decodes cleanly (Decode skips diff resolution when nBlkOrig==0)
	//     but fails m.Encode() with ErrParentNotFound in runOneBatch (cleanup.go:301-302).
	mBadEnc := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs:       []manifest.DB{{DbID: 1, Version: 1, Name: "d.db"}},
		DelBlocks: []manifest.GCEntry{{BlockID: blk, Time: 1}},
	}
	rawBadEnc, err := mBadEnc.Encode()
	require.NoError(t, err)
	// Patch DB[0].ParentID (header[24+4 : 24+8]) to 99.
	rawBadEnc[28], rawBadEnc[29], rawBadEnc[30], rawBadEnc[31] = 0, 0, 0, 99
	_, err = baseFS.Put(ctx, manifest.ManifestFile, bytes.NewReader(rawBadEnc), backend.PutOptions{ContentLength: int64(len(rawBadEnc))})
	require.NoError(t, err)
	_, err = Run(ctx, baseFS, Options{BatchPause: time.Millisecond, GracePeriod: time.Second, Now: now})
	require.ErrorIs(t, err, manifest.ErrParentNotFound)

	// 3. acquireLock edge branches.
	_, err = acquireLock(ctx, &stubLockBackend{
		putIfMatchFn: func(context.Context, string, io.Reader, backend.PutOptions, backend.ETag) (backend.ETag, error) {
			return "", boom
		},
	}, "o1", now, 0)
	require.ErrorIs(t, err, boom)

	// Get returns ErrNotFound 5 times -> hits retry continue + final ErrCleanupRunning.
	_, err = acquireLock(ctx, &stubLockBackend{
		putIfMatchFn: func(context.Context, string, io.Reader, backend.PutOptions, backend.ETag) (backend.ETag, error) {
			return "", backend.ErrPreconditionFailed
		},
		getFn: func(context.Context, string) (*backend.Object, error) {
			return nil, backend.ErrNotFound
		},
	}, "o1", now, 0)
	require.ErrorIs(t, err, ErrCleanupRunning)

	// Get returns non-NotFound error.
	_, err = acquireLock(ctx, &stubLockBackend{
		putIfMatchFn: func(context.Context, string, io.Reader, backend.PutOptions, backend.ETag) (backend.ETag, error) {
			return "", backend.ErrPreconditionFailed
		},
		getFn: func(context.Context, string) (*backend.Object, error) {
			return nil, boom
		},
	}, "o1", now, 0)
	require.ErrorIs(t, err, boom)

	expiredObj := func() *backend.Object {
		return &backend.Object{
			ObjectInfo: backend.ObjectInfo{ETag: "old-etag"},
			Body:       io.NopCloser(bytes.NewReader(encodeMarker(lockMarker{OwnerID: "old", Until: now().Add(-time.Minute)}))),
		}
	}

	// Expired lock: DeleteIfMatch PreconditionFailed -> ErrCleanupRunning.
	_, err = acquireLock(ctx, &stubLockBackend{
		putIfMatchFn: func(context.Context, string, io.Reader, backend.PutOptions, backend.ETag) (backend.ETag, error) {
			return "", backend.ErrPreconditionFailed
		},
		getFn: func(context.Context, string) (*backend.Object, error) { return expiredObj(), nil },
		deleteIfMatchFn: func(context.Context, string, backend.ETag) error {
			return backend.ErrPreconditionFailed
		},
	}, "o1", now, 0)
	require.ErrorIs(t, err, ErrCleanupRunning)

	// Expired lock: DeleteIfMatch other error.
	_, err = acquireLock(ctx, &stubLockBackend{
		putIfMatchFn: func(context.Context, string, io.Reader, backend.PutOptions, backend.ETag) (backend.ETag, error) {
			return "", backend.ErrPreconditionFailed
		},
		getFn:           func(context.Context, string) (*backend.Object, error) { return expiredObj(), nil },
		deleteIfMatchFn: func(context.Context, string, backend.ETag) error { return boom },
	}, "o1", now, 0)
	require.ErrorIs(t, err, boom)

	// Expired lock: second PutIfMatch PreconditionFailed -> ErrCleanupRunning.
	_, err = acquireLock(ctx, &stubLockBackend{
		putIfMatchFn: func(context.Context, string, io.Reader, backend.PutOptions, backend.ETag) (backend.ETag, error) {
			return "", backend.ErrPreconditionFailed
		},
		getFn:           func(context.Context, string) (*backend.Object, error) { return expiredObj(), nil },
		deleteIfMatchFn: func(context.Context, string, backend.ETag) error { return nil },
	}, "o1", now, 0)
	require.ErrorIs(t, err, ErrCleanupRunning)

	// Expired lock: second PutIfMatch other error.
	putCalls := 0
	_, err = acquireLock(ctx, &stubLockBackend{
		putIfMatchFn: func(context.Context, string, io.Reader, backend.PutOptions, backend.ETag) (backend.ETag, error) {
			putCalls++
			if putCalls == 1 {
				return "", backend.ErrPreconditionFailed
			}
			return "", boom
		},
		getFn:           func(context.Context, string) (*backend.Object, error) { return expiredObj(), nil },
		deleteIfMatchFn: func(context.Context, string, backend.ETag) error { return nil },
	}, "o1", now, 0)
	require.ErrorIs(t, err, boom)
}

func TestCollectManifestVersions(t *testing.T) {
	ctx := context.Background()
	b := &stubLockBackend{
		listFn: func(context.Context, string) iter.Seq2[backend.ObjectInfo, error] {
			return func(yield func(backend.ObjectInfo, error) bool) {
				items := []string{
					"other.bcv",
					manifest.ManifestFile + ".",
					manifest.ManifestFile + ".1.tmp",
					manifest.ManifestFile + ".abc",
					manifest.ManifestFile + ".999999999999999999999",
					manifest.ManifestFile + ".42",
					manifest.ManifestFile + ".7",
				}
				for _, k := range items {
					if !yield(backend.ObjectInfo{Key: k}, nil) {
						return
					}
				}
			}
		},
	}
	entries, err := CollectManifestVersions(ctx, b)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, int64(42), entries[0].Version)
	require.Equal(t, int64(7), entries[1].Version)

	boom := errors.New("list failed")
	bErr := &stubLockBackend{
		listFn: func(context.Context, string) iter.Seq2[backend.ObjectInfo, error] {
			return func(yield func(backend.ObjectInfo, error) bool) {
				yield(backend.ObjectInfo{}, boom)
			}
		},
	}
	_, err = CollectManifestVersions(ctx, bErr)
	require.ErrorIs(t, err, boom)
}
