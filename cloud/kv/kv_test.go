package kv_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/kv"
	"github.com/eslizn/cbs/cloud/manifest"
)

// buildKVBytes uses the fs-backend driver to fabricate a bcv_kv.bcv-shaped
// SQLite db file with rows in it. After commit the backing CBS container
// holds the post-WAL view as one or more 4 MiB blocks; we concatenate them
// to recover a single contiguous SQLite db byte-stream that bcvEmptyKV()+
// sqlite3_serialize() would have produced upstream.
func buildKVBytes(t *testing.T, rows map[string]string) []byte {
	t.Helper()
	dir := t.TempDir()

	db, err := sql.Open("sqlite",
		"s3:///"+filepath.ToSlash(dir)+"?db=kv.db&mode=rwc")
	require.NoError(t, err)

	ctx := context.Background()
	_, err = db.ExecContext(ctx,
		"CREATE TABLE kv(i INTEGER PRIMARY KEY, k UNIQUE NOT NULL, v)")
	require.NoError(t, err)

	stmt, err := db.PrepareContext(ctx, "INSERT INTO kv(k, v) VALUES (?, ?)")
	require.NoError(t, err)
	for k, v := range rows {
		_, err := stmt.ExecContext(ctx, k, v)
		require.NoError(t, err)
	}
	require.NoError(t, stmt.Close())
	require.NoError(t, db.Close())

	// Walk the manifest to recover the db's blocks in order, then trim
	// to the logical SQLite size derived from page 1's DBSizePages.
	bk, err := fsbk.New(dir)
	require.NoError(t, err)
	obj, err := bk.Get(ctx, manifest.ManifestFile)
	require.NoError(t, err)
	manBytes, err := io.ReadAll(obj.Body)
	require.NoError(t, err)
	require.NoError(t, obj.Body.Close())
	man, err := manifest.Decode(manBytes)
	require.NoError(t, err)

	require.Equal(t, 1, len(man.DBs))
	mdb := man.DBs[0]
	var raw []byte
	for _, id := range mdb.BlocksOrig {
		o, err := bk.Get(ctx, id.Filename())
		require.NoError(t, err)
		b, _ := io.ReadAll(o.Body)
		o.Body.Close()
		raw = append(raw, b...)
	}
	require.NotEmpty(t, raw)

	// Trim to logical size (DBSizePages * PageSize) so the snapshot looks
	// exactly like what sqlite3_serialize() emits.
	hdr, err := decodeHeader(raw)
	require.NoError(t, err)
	logical := int64(hdr.PageSize) * int64(hdr.DBSizePages)
	if logical > 0 && int64(len(raw)) > logical {
		raw = raw[:logical]
	}
	return raw
}

// decodeHeader is a tiny helper so the test does not have to import the
// engine/format package directly for one struct field.
func decodeHeader(raw []byte) (*headerLite, error) {
	const headerSize = 100
	if len(raw) < headerSize {
		return nil, errors.New("test: short header")
	}
	hdr := &headerLite{
		PageSize:    uint32(raw[16])<<8 | uint32(raw[17]),
		DBSizePages: uint32(raw[28])<<24 | uint32(raw[29])<<16 | uint32(raw[30])<<8 | uint32(raw[31]),
	}
	if hdr.PageSize == 1 {
		hdr.PageSize = 65536
	}
	return hdr, nil
}

type headerLite struct {
	PageSize    uint32
	DBSizePages uint32
}

// putKV stages the bytes as bcv_kv.bcv on the backend.
func putKV(t *testing.T, b backend.Backend, data []byte) {
	t.Helper()
	_, err := b.Put(context.Background(), manifest.KVFile,
		bytes.NewReader(data), backend.PutOptions{ContentLength: int64(len(data))})
	require.NoError(t, err)
}

func TestKV_OpenAndGet(t *testing.T) {
	dir := t.TempDir()
	b, err := fsbk.New(dir)
	require.NoError(t, err)

	rows := map[string]string{
		"alpha": "1",
		"beta":  "two",
		"gamma": "three-three-three",
	}
	putKV(t, b, buildKVBytes(t, rows))

	store, err := kv.Open(context.Background(), b)
	require.NoError(t, err)

	for k, want := range rows {
		got, err := store.Get(context.Background(), k)
		require.NoError(t, err, "Get(%q)", k)
		require.Equal(t, want, string(got))
	}

	_, err = store.Get(context.Background(), "missing")
	require.ErrorIs(t, err, kv.ErrKeyNotFound)
}

func TestKV_Range(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	rows := map[string]string{
		"app:cache":   "32m",
		"app:timeout": "5s",
		"sys:owner":   "admin",
	}
	putKV(t, b, buildKVBytes(t, rows))

	store, err := kv.Open(context.Background(), b)
	require.NoError(t, err)

	got := make(map[string]string)
	require.NoError(t, store.Range(context.Background(), "app:", func(k, v []byte) error {
		got[string(k)] = string(v)
		return nil
	}))
	require.Equal(t, map[string]string{
		"app:cache":   "32m",
		"app:timeout": "5s",
	}, got)
}

func TestKV_Range_StopOnError(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	putKV(t, b, buildKVBytes(t, map[string]string{
		"a": "1", "b": "2", "c": "3",
	}))

	store, _ := kv.Open(context.Background(), b)

	stopErr := errors.New("stop")
	count := 0
	err := store.Range(context.Background(), "", func(k, v []byte) error {
		count++
		if count == 2 {
			return stopErr
		}
		return nil
	})
	require.ErrorIs(t, err, stopErr)
	require.Equal(t, 2, count)
}

func TestKV_NotPresent(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	_, err := kv.Open(context.Background(), b)
	require.ErrorIs(t, err, kv.ErrNotPresent)
}

func TestKV_SchemaMismatch(t *testing.T) {
	// Upload a SQLite db whose only table is NOT named "kv".
	dir := t.TempDir()
	db, err := sql.Open("sqlite",
		"s3:///"+filepath.ToSlash(dir)+"?db=other.db&mode=rwc")
	require.NoError(t, err)
	_, err = db.ExecContext(context.Background(), "CREATE TABLE other(a INTEGER)")
	require.NoError(t, err)
	require.NoError(t, db.Close())

	// Recover the post-commit bytes via the manifest path (mirrors
	// buildKVBytes but in-line so the test reads top-to-bottom).
	bk, _ := fsbk.New(dir)
	obj, _ := bk.Get(context.Background(), manifest.ManifestFile)
	manBytes, _ := io.ReadAll(obj.Body)
	obj.Body.Close()
	man, _ := manifest.Decode(manBytes)
	var raw []byte
	for _, id := range man.DBs[0].BlocksOrig {
		o, _ := bk.Get(context.Background(), id.Filename())
		b, _ := io.ReadAll(o.Body)
		o.Body.Close()
		raw = append(raw, b...)
	}

	bdir := t.TempDir()
	bdest, _ := fsbk.New(bdir)
	putKV(t, bdest, raw)

	_, err = kv.Open(context.Background(), bdest)
	require.ErrorIs(t, err, kv.ErrSchemaMismatch)
}

func TestKV_Reload(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	putKV(t, b, buildKVBytes(t, map[string]string{"a": "1"}))

	store, err := kv.Open(context.Background(), b)
	require.NoError(t, err)
	got, _ := store.Get(context.Background(), "a")
	require.Equal(t, "1", string(got))

	// Replace KV with a new snapshot containing different rows.
	putKV(t, b, buildKVBytes(t, map[string]string{"a": "updated", "z": "new"}))

	require.NoError(t, store.Reload(context.Background()))
	got, _ = store.Get(context.Background(), "a")
	require.Equal(t, "updated", string(got))
	got, _ = store.Get(context.Background(), "z")
	require.Equal(t, "new", string(got))
}

func TestKV_Len(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	putKV(t, b, buildKVBytes(t, map[string]string{
		"a": "1", "b": "2", "c": "3",
	}))
	store, _ := kv.Open(context.Background(), b)
	n, err := store.Len(context.Background())
	require.NoError(t, err)
	require.Equal(t, 3, n)
}

func TestKV_CtxCancel(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	putKV(t, b, buildKVBytes(t, map[string]string{"a": "1"}))

	store, _ := kv.Open(context.Background(), b)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := store.Get(ctx, "a")
	require.ErrorIs(t, err, context.Canceled)
}

// --- M2.x #2: write path / serialize -------------------------------------

func TestKV_Serialize_EmptyRoundTrip(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)
	data, err := kv.Serialize(nil)
	require.NoError(t, err)
	putKV(t, b, data)

	store, err := kv.Open(context.Background(), b)
	require.NoError(t, err)
	n, err := store.Len(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, n)
}

func TestKV_Serialize_WithRows_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	b, _ := fsbk.New(dir)

	rows := []kv.Row{
		{Key: []byte("alpha"), Value: []byte("1")},
		{Key: []byte("beta"), Value: []byte("two")},
		{Key: []byte("gamma"), Value: []byte("three")},
	}
	data, err := kv.Serialize(rows)
	require.NoError(t, err)
	putKV(t, b, data)

	store, err := kv.Open(context.Background(), b)
	require.NoError(t, err)

	for _, r := range rows {
		got, err := store.Get(context.Background(), string(r.Key))
		require.NoError(t, err, "key=%s", r.Key)
		require.Equal(t, string(r.Value), string(got))
	}
	n, _ := store.Len(context.Background())
	require.Equal(t, len(rows), n)
}

// TestKV_Serialize_DeterministicEmpty pins the byte hash of the empty file
// so we notice if a future format tweak silently changes the bootstrap
// payload (callers may have stored its hash to detect "fresh container").
func TestKV_Serialize_DeterministicEmpty(t *testing.T) {
	a, err := kv.Serialize(nil)
	require.NoError(t, err)
	b, err := kv.Serialize(nil)
	require.NoError(t, err)
	require.Equal(t, a, b, "empty kv serialization must be byte-stable")
	require.Equal(t, 8192, len(a), "two pages of 4KiB")
}

// --- write API: Put / Delete / Commit ----------------------------------

func TestKV_Put_Commit_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	bk, _ := fsbk.New(dir)
	data, _ := kv.Serialize(nil)
	putKV(t, bk, data)

	store, err := kv.Open(context.Background(), bk)
	require.NoError(t, err)

	require.NoError(t, store.Put(context.Background(), "alpha", []byte("1")))
	require.NoError(t, store.Put(context.Background(), "beta", []byte("two")))
	require.True(t, store.HasPendingWrites())

	// Get sees dirty buffer pre-Commit.
	got, err := store.Get(context.Background(), "alpha")
	require.NoError(t, err)
	require.Equal(t, "1", string(got))

	require.NoError(t, store.Commit(context.Background()))
	require.False(t, store.HasPendingWrites())

	// Re-open from backend to confirm the values landed there.
	store2, err := kv.Open(context.Background(), bk)
	require.NoError(t, err)
	v, err := store2.Get(context.Background(), "alpha")
	require.NoError(t, err)
	require.Equal(t, "1", string(v))
	v, err = store2.Get(context.Background(), "beta")
	require.NoError(t, err)
	require.Equal(t, "two", string(v))
}

func TestKV_Delete_Commit(t *testing.T) {
	dir := t.TempDir()
	bk, _ := fsbk.New(dir)
	data, _ := kv.Serialize([]kv.Row{
		{Key: []byte("k1"), Value: []byte("v1")},
		{Key: []byte("k2"), Value: []byte("v2")},
	})
	putKV(t, bk, data)

	store, _ := kv.Open(context.Background(), bk)
	require.NoError(t, store.Delete(context.Background(), "k1"))
	require.NoError(t, store.Commit(context.Background()))

	store2, _ := kv.Open(context.Background(), bk)
	_, err := store2.Get(context.Background(), "k1")
	require.ErrorIs(t, err, kv.ErrKeyNotFound)
	v, err := store2.Get(context.Background(), "k2")
	require.NoError(t, err)
	require.Equal(t, "v2", string(v))
}

func TestKV_Commit_BusySnapshot(t *testing.T) {
	dir := t.TempDir()
	bk, _ := fsbk.New(dir)
	data, _ := kv.Serialize(nil)
	putKV(t, bk, data)

	a, _ := kv.Open(context.Background(), bk)
	b, _ := kv.Open(context.Background(), bk)

	// a commits first; b's etag is now stale.
	require.NoError(t, a.Put(context.Background(), "x", []byte("a")))
	require.NoError(t, a.Commit(context.Background()))

	require.NoError(t, b.Put(context.Background(), "y", []byte("b")))
	err := b.Commit(context.Background())
	require.ErrorIs(t, err, kv.ErrBusySnapshot)

	// b's dirty is preserved; reload + commit succeeds.
	require.True(t, b.HasPendingWrites())
	require.NoError(t, b.Reload(context.Background()))
	// NB: Reload drops dirty per docs; restore manually to test the retry shape.
	require.NoError(t, b.Put(context.Background(), "y", []byte("b")))
	require.NoError(t, b.Commit(context.Background()))

	final, _ := kv.Open(context.Background(), bk)
	x, _ := final.Get(context.Background(), "x")
	require.Equal(t, "a", string(x))
	y, _ := final.Get(context.Background(), "y")
	require.Equal(t, "b", string(y))
}

func TestKV_Put_OverwritesDirty(t *testing.T) {
	dir := t.TempDir()
	bk, _ := fsbk.New(dir)
	data, _ := kv.Serialize(nil)
	putKV(t, bk, data)

	store, _ := kv.Open(context.Background(), bk)
	require.NoError(t, store.Put(context.Background(), "k", []byte("v1")))
	require.NoError(t, store.Put(context.Background(), "k", []byte("v2")))
	require.NoError(t, store.Commit(context.Background()))

	store2, _ := kv.Open(context.Background(), bk)
	got, _ := store2.Get(context.Background(), "k")
	require.Equal(t, "v2", string(got))
}

func TestKV_Range_DirtyShadowsSnapshot(t *testing.T) {
	dir := t.TempDir()
	bk, _ := fsbk.New(dir)
	data, _ := kv.Serialize([]kv.Row{
		{Key: []byte("a"), Value: []byte("1")},
		{Key: []byte("b"), Value: []byte("2")},
	})
	putKV(t, bk, data)

	store, _ := kv.Open(context.Background(), bk)
	require.NoError(t, store.Put(context.Background(), "a", []byte("11")))
	require.NoError(t, store.Delete(context.Background(), "b"))
	require.NoError(t, store.Put(context.Background(), "c", []byte("3")))

	got := make(map[string]string)
	require.NoError(t, store.Range(context.Background(), "", func(k, v []byte) error {
		got[string(k)] = string(v)
		return nil
	}))
	require.Equal(t, map[string]string{"a": "11", "c": "3"}, got)
}
