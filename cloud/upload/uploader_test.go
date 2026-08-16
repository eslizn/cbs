package upload

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
)

// emptyManifest returns a freshly-encoded manifest with one empty db.
func emptyManifest(t *testing.T) (*manifest.Manifest, []byte) {
	t.Helper()
	m := &manifest.Manifest{
		Version:   manifest.Version,
		BlockSize: 4096,
		NameBytes: 24,
		MaxDbID:   1,
		DBs: []manifest.DB{
			{DbID: 1, Version: 1, Name: "test.db"},
		},
	}
	enc, err := m.Encode()
	require.NoError(t, err)
	return m, enc
}

// putManifest seeds the backend with the manifest's encoding and returns
// the etag, copying it onto m so callers can pass m straight into Commit.
func putManifest(t *testing.T, b backend.Backend, m *manifest.Manifest) {
	t.Helper()
	enc, err := m.Encode()
	require.NoError(t, err)
	etag, err := b.Put(context.Background(), manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{ContentLength: int64(len(enc))})
	require.NoError(t, err)
	m.ETag = string(etag)
}

func TestUploader_HappyPath_NewBlocks(t *testing.T) {
	dir := t.TempDir()
	b, err := fsbk.New(dir)
	require.NoError(t, err)

	m, _ := emptyManifest(t)
	putManifest(t, b, m)

	// Compose a 4 KiB block of "hello" repeated.
	block := bytes.Repeat([]byte("helloworld\x00\x00\x00\x00\x00\x00"), 4096/16)
	require.Equal(t, 4096, len(block))

	u := &Uploader{Backend: b}
	out, err := u.Commit(context.Background(), &CommitInput{
		Manifest:          m,
		DBID:              1,
		Dirty:             map[int64][]byte{0: block},
		LogicalBlockCount: 1,
	})
	require.NoError(t, err)

	// New manifest has one new BlockID; etag is fresh.
	require.NotEmpty(t, out.Manifest.ETag)
	require.NotEqual(t, m.ETag, out.Manifest.ETag)
	require.Len(t, out.Manifest.DBs[0].BlocksOrig, 1)
	require.Equal(t, uint32(2), out.Manifest.DBs[0].Version)

	// Block file lives in the backend.
	id := out.Manifest.DBs[0].BlocksOrig[0]
	obj, err := b.Get(context.Background(), id.Filename())
	require.NoError(t, err)
	defer obj.Body.Close()
	got, err := io.ReadAll(obj.Body)
	require.NoError(t, err)
	require.True(t, bytes.Equal(block, got))
}

func TestUploader_HardConflict_SameBlock_BusySnapshot(t *testing.T) {
	dir := t.TempDir()
	b, err := fsbk.New(dir)
	require.NoError(t, err)

	m, _ := emptyManifest(t)
	putManifest(t, b, m)

	// Cloud commits a change to block #0 of db 1 in the meantime --
	// the same block we're about to write. Rebase must hard-conflict.
	conflictBlock := make([]byte, 4096)
	for i := range conflictBlock {
		conflictBlock[i] = 'C'
	}
	cloudID, err := manifest.MakeID(conflictBlock, 24, nil)
	require.NoError(t, err)
	_, err = b.Put(context.Background(), cloudID.Filename(), bytes.NewReader(conflictBlock), backend.PutOptions{})
	require.NoError(t, err)
	cloudM := *m
	cloudM.DBs = []manifest.DB{{
		DbID: 1, Version: 2, Name: "test.db",
		BlocksOrig: []manifest.BlockID{cloudID},
	}}
	enc, _ := cloudM.Encode()
	_, err = b.PutIfMatch(context.Background(), manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{}, backend.ETag(m.ETag))
	require.NoError(t, err)

	// Local commit: also writes block #0 of db 1 -> same blockIdx,
	// rebase row 2 -> ErrSnapshotConflict.
	block := make([]byte, 4096)
	for i := range block {
		block[i] = 'L'
	}
	u := &Uploader{Backend: b}
	_, err = u.Commit(context.Background(), &CommitInput{
		Manifest:          m,
		DBID:              1,
		Dirty:             map[int64][]byte{0: block},
		LogicalBlockCount: 1,
	})
	require.ErrorIs(t, err, ErrSnapshotConflict)
}

func TestUploader_AutoRebase_OnSoftConflict(t *testing.T) {
	// Cloud bumps MaxDbID (added a new db) -- no overlap with our
	// changes. Uploader must auto-rebase on 412 and succeed.
	dir := t.TempDir()
	b, err := fsbk.New(dir)
	require.NoError(t, err)

	m, _ := emptyManifest(t)
	putManifest(t, b, m)
	beginETag := m.ETag

	cloudM := *m
	cloudM.MaxDbID = 2
	cloudM.DBs = append([]manifest.DB(nil), m.DBs...)
	cloudM.DBs = append(cloudM.DBs, manifest.DB{DbID: 2, Version: 1, Name: "logs"})
	enc, _ := cloudM.Encode()
	_, err = b.PutIfMatch(context.Background(), manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{}, backend.ETag(beginETag))
	require.NoError(t, err)

	block := make([]byte, 4096)
	u := &Uploader{Backend: b}
	out, err := u.Commit(context.Background(), &CommitInput{
		Manifest:          m,
		DBID:              1,
		Dirty:             map[int64][]byte{0: block},
		LogicalBlockCount: 1,
	})
	require.NoError(t, err)
	require.Len(t, out.Manifest.DBs, 2, "both dbs preserved after rebase")
	require.NotEqual(t, beginETag, out.Manifest.ETag)
}

func TestUploader_DedupesIdenticalBlocks(t *testing.T) {
	dir := t.TempDir()
	b, err := fsbk.New(dir)
	require.NoError(t, err)

	// Seed manifest with one block already present in the manifest.
	block := bytes.Repeat([]byte("ABCDEFGH"), 4096/8)
	id, err := manifest.MakeID(block, 24, strings.NewReader("0123456789012345678901234567890123456789"))
	require.NoError(t, err)
	_, err = b.Put(context.Background(), id.Filename(), bytes.NewReader(block), backend.PutOptions{})
	require.NoError(t, err)

	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "test.db", BlocksOrig: []manifest.BlockID{id}}},
	}
	putManifest(t, b, m)

	// Re-commit: dirty[0] = same content. Uploader should reuse id (dedupe
	// via MD5 prefix) and not Put a new block.
	u := &Uploader{Backend: b}
	out, err := u.Commit(context.Background(), &CommitInput{
		Manifest:          m,
		DBID:              1,
		Dirty:             map[int64][]byte{0: block},
		LogicalBlockCount: 1,
	})
	require.NoError(t, err)

	gotID := out.Manifest.DBs[0].BlocksOrig[0]
	require.True(t, bytes.Equal(id, gotID), "expected dedupe to reuse the existing BlockID")

	// Backend still only has manifest + one block.
	count := 0
	for range b.List(context.Background(), "") {
		count++
	}
	require.Equal(t, 2, count, "manifest + 1 block")
}

func TestUploader_NilInputs(t *testing.T) {
	u := &Uploader{Backend: nil}
	_, err := u.Commit(context.Background(), nil)
	require.Error(t, err)
}

func TestUploader_ContextCancel(t *testing.T) {
	dir := t.TempDir()
	b, err := fsbk.New(dir)
	require.NoError(t, err)
	m, _ := emptyManifest(t)
	putManifest(t, b, m)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	u := &Uploader{Backend: b}
	_, err = u.Commit(ctx, &CommitInput{
		Manifest: m, DBID: 1,
		Dirty:             map[int64][]byte{0: make([]byte, 4096)},
		LogicalBlockCount: 1,
	})
	require.True(t, errors.Is(err, context.Canceled), "want ctx canceled, got %v", err)
}
