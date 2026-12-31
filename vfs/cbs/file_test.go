package cbs

import (
	"bytes"
	"context"
	"crypto/md5"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/cache"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/cloud/upload"
	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/vfs"
)

// buildContainer takes a sqlite3-CLI golden file, slices it into BlockSize
// chunks, uploads each chunk to a fresh fs backend with content-addressable
// IDs (>=24 bytes uses MD5+random; here we use 24 for stability), and
// constructs an in-memory Manifest pointing at those blocks.
//
// Returns the backend, manifest, and the original db bytes for cross-check.
func buildContainer(t *testing.T, dbName string, blockSize uint32, nameBytes int) (backend.Backend, *manifest.Manifest, []byte) {
	t.Helper()

	dbBytes, err := os.ReadFile(filepath.Join("..", "..", "engine", "format", "testdata", dbName))
	require.NoError(t, err)

	// Pad to a multiple of blockSize so block N maps to a fixed range.
	padded := make([]byte, ((len(dbBytes)+int(blockSize)-1)/int(blockSize))*int(blockSize))
	copy(padded, dbBytes)

	dir := t.TempDir()
	b, err := fsbk.New(dir)
	require.NoError(t, err)

	// Slice + upload.
	nBlocks := uint32(len(padded)) / blockSize
	blocks := make([]manifest.BlockID, nBlocks)
	for i := uint32(0); i < nBlocks; i++ {
		chunk := padded[i*blockSize : (i+1)*blockSize]

		// Construct a deterministic ID: MD5 prefix + 8-byte index suffix.
		// This satisfies BlockID.Validate(24) and avoids collisions across
		// blocks with identical content (e.g. all-zero padding) by varying
		// the suffix.
		md5sum := md5.Sum(chunk)
		id := make(manifest.BlockID, nameBytes)
		copy(id[:16], md5sum[:])
		// Suffix: 8 bytes encoding the block index (so duplicates differ).
		for k := 0; k < 8; k++ {
			id[16+k] = byte(i >> (8 * k))
		}
		blocks[i] = id

		_, err := b.Put(context.Background(), id.Filename(),
			strings.NewReader(string(chunk)), backend.PutOptions{})
		require.NoError(t, err)
	}

	man := &manifest.Manifest{
		Version:   manifest.Version,
		BlockSize: blockSize,
		NameBytes: uint32(nameBytes),
		MaxDbID:   1,
		DBs: []manifest.DB{
			{
				DbID:       1,
				Version:    1,
				Name:       dbName,
				BlocksOrig: blocks,
			},
		},
	}
	return b, man, dbBytes
}

// readWithCursor opens a snapshot, decodes the DBHeader from page 1 via
// pager + btree, and runs a full scan over the user table 't', returning
// the rowIDs and a count.
func scanUserTable(t *testing.T, snap *Snapshot) (rowids []int64) {
	t.Helper()
	f, err := OpenReadOnly(snap)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	first := make([]byte, format.HeaderSize)
	_, err = f.ReadAt(context.Background(), first, 0)
	require.NoError(t, err)
	hdr, err := format.DecodeDBHeader(first)
	require.NoError(t, err)

	p, err := pager.New(f, hdr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close(context.Background()) })

	encoding := hdr.TextEncoding
	if encoding == 0 {
		encoding = format.UTF8
	}
	fetch := func(pgno uint32) ([]byte, error) {
		return p.ReadPage(context.Background(), pager.PageNo(pgno))
	}
	entries, err := format.LoadSchema(fetch, encoding, hdr.PageSize, uint32(hdr.ReservedPerPage))
	require.NoError(t, err)
	require.Len(t, entries, 1)

	cur := btree.NewTableCursor(p, pager.PageNo(entries[0].RootPage))
	defer cur.Close()

	require.NoError(t, cur.First(context.Background()))
	for cur.Valid() {
		rowids = append(rowids, cur.RowID())
		require.NoError(t, cur.Next(context.Background()))
	}
	return
}

func TestCBSFile_ReadAt_BasicRanges(t *testing.T) {
	// Use blockSize == pageSize so block layout is trivial: each block holds
	// exactly one SQLite page; the scan should still work.
	b, man, raw := buildContainer(t, "single-int.db", 4096, 24)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}

	f, err := OpenReadOnly(snap)
	require.NoError(t, err)
	defer f.Close()

	size, err := f.FileSize(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(len(raw)), size,
		"single-int.db is exactly two 4 KiB pages so block-aligned size matches")

	// Read first 16 bytes -> magic.
	out := make([]byte, 16)
	n, err := f.ReadAt(context.Background(), out, 0)
	require.NoError(t, err)
	require.Equal(t, 16, n)
	require.Equal(t, []byte("SQLite format 3\x00"), out)

	// Cross-block read.
	out = make([]byte, 8192)
	n, err = f.ReadAt(context.Background(), out, 0)
	require.NoError(t, err)
	require.Equal(t, 8192, n)
	require.Equal(t, raw[:8192], out)
}

func TestCBSFile_FullScan_SingleInt(t *testing.T) {
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	snap := &Snapshot{
		Manifest: man, DB: &man.DBs[0],
		Cache: cache.New(b, cache.Config{MaxSlots: 4}),
	}
	rowids := scanUserTable(t, snap)
	require.Equal(t, []int64{1}, rowids)
}

func TestCBSFile_FullScan_MultiRow(t *testing.T) {
	// Block size matches page size: each page is its own block.
	b, man, _ := buildContainer(t, "multi-row.db", 4096, 24)
	snap := &Snapshot{
		Manifest: man, DB: &man.DBs[0],
		Cache: cache.New(b, cache.Config{MaxSlots: 8}),
	}
	rowids := scanUserTable(t, snap)
	require.Len(t, rowids, 100)
	for i := 0; i < 100; i++ {
		require.Equal(t, int64(i+1), rowids[i])
	}
}

func TestCBSFile_FullScan_MultiPage_LargeBlock(t *testing.T) {
	// 1500-row table file is 36 KiB; with a 16 KiB block, blocks span
	// multiple pages each, exercising the BlockSize > PageSize path.
	b, man, raw := buildContainer(t, "multi-page.db", 16384, 24)
	require.LessOrEqual(t, len(raw), 16384*3)
	snap := &Snapshot{
		Manifest: man, DB: &man.DBs[0],
		Cache: cache.New(b, cache.Config{MaxSlots: 4}),
	}
	rowids := scanUserTable(t, snap)
	require.Len(t, rowids, 1500)
	require.Equal(t, int64(1), rowids[0])
	require.Equal(t, int64(1500), rowids[1499])
}

func TestCBSFile_FullScan_PageSize512_BlockSize4K(t *testing.T) {
	// page-512.db has 512-byte pages. Use 4 KiB blocks so each block holds
	// 8 pages: ReadAt for any single page must extract a 512-byte slice
	// from the cached block.
	b, man, raw := buildContainer(t, "page-512.db", 4096, 24)
	require.LessOrEqual(t, len(raw), 4096)
	snap := &Snapshot{
		Manifest: man, DB: &man.DBs[0],
		Cache: cache.New(b, cache.Config{MaxSlots: 2}),
	}
	rowids := scanUserTable(t, snap)
	require.Equal(t, []int64{1}, rowids)
}

func TestCBSFile_ReadAt_BeyondEOF(t *testing.T) {
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}
	f, _ := OpenReadOnly(snap)
	defer f.Close()

	out := make([]byte, 1024)
	// Read at the exact size: returns 0, nil.
	size, _ := f.FileSize(context.Background())
	n, err := f.ReadAt(context.Background(), out, size)
	require.NoError(t, err)
	require.Equal(t, 0, n)
}

func TestCBSFile_ReadAt_PartialAtTail(t *testing.T) {
	b, man, raw := buildContainer(t, "single-int.db", 4096, 24)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}
	f, _ := OpenReadOnly(snap)
	defer f.Close()

	size, _ := f.FileSize(context.Background())
	out := make([]byte, 100)
	n, err := f.ReadAt(context.Background(), out, size-50)
	require.NoError(t, err)
	require.Equal(t, 50, n)
	require.Equal(t, raw[size-50:size], out[:50])
}

func TestCBSFile_LockStateMachine(t *testing.T) {
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}
	f, _ := OpenReadOnly(snap)
	defer f.Close()

	ctx := context.Background()
	require.NoError(t, f.Lock(ctx, vfs.SharedLock))
	require.NoError(t, f.Lock(ctx, vfs.ReservedLock))
	require.NoError(t, f.Lock(ctx, vfs.PendingLock))
	require.NoError(t, f.Lock(ctx, vfs.ExclusiveLock))
	require.NoError(t, f.Unlock(ctx, vfs.SharedLock))
	// Invalid jump: SharedLock -> Exclusive skipping Reserved+Pending.
	require.ErrorIs(t, f.Lock(ctx, vfs.ExclusiveLock), vfs.ErrInvalidLockTrans)
}

func TestCBSFile_WriteUnsupported(t *testing.T) {
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}
	f, _ := OpenReadOnly(snap)
	defer f.Close()

	_, err := f.WriteAt(context.Background(), []byte("x"), 0)
	require.ErrorIs(t, err, ErrReadOnly)
	require.ErrorIs(t, f.Truncate(context.Background(), 0), ErrReadOnly)

	// Sync no-op.
	require.NoError(t, f.Sync(context.Background(), vfs.SyncFull))
}

func TestCBSFile_AfterClose(t *testing.T) {
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}
	f, _ := OpenReadOnly(snap)
	require.NoError(t, f.Close())

	out := make([]byte, 1)
	_, err := f.ReadAt(context.Background(), out, 0)
	require.ErrorIs(t, err, vfs.ErrFileClosed)
}

func TestCBSFile_RoundTripBytes(t *testing.T) {
	// Read every byte of single-int.db via cbs.File and compare to the
	// original bytes.
	b, man, raw := buildContainer(t, "single-int.db", 4096, 24)
	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}
	f, _ := OpenReadOnly(snap)
	defer f.Close()

	out := make([]byte, len(raw))
	n, err := f.ReadAt(context.Background(), out, 0)
	require.NoError(t, err)
	require.Equal(t, len(raw), n)
	require.True(t, bytes.Equal(raw, out))
}

// --- M2 write path ------------------------------------------------------

func TestCBSFile_Write_DirtyAccumulates(t *testing.T) {
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	// We need the manifest's etag for the uploader; encode + Put.
	enc, err := man.Encode()
	require.NoError(t, err)
	etag, err := b.Put(context.Background(), manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{})
	require.NoError(t, err)
	man.ETag = string(etag)

	c := cache.New(b, cache.Config{MaxSlots: 4})
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: c}

	u := &upload.Uploader{Backend: b}
	committed := 0
	f, err := Open(snap, Options{
		Uploader: u,
		OnCommit: func(*manifest.Manifest) { committed++ },
	})
	require.NoError(t, err)
	defer f.Close()

	// WriteAt then ReadAt sees the dirty bytes immediately.
	patch := []byte("PATCH")
	_, err = f.WriteAt(context.Background(), patch, 100)
	require.NoError(t, err)

	out := make([]byte, 5)
	n, err := f.ReadAt(context.Background(), out, 100)
	require.NoError(t, err)
	require.Equal(t, 5, n)
	require.True(t, bytes.Equal(patch, out))

	// Sync(SyncFull) -> uploads, OnCommit fires.
	require.NoError(t, f.Sync(context.Background(), vfs.SyncFull))
	require.Equal(t, 1, committed)

	// New BlockID lives in the backend.
	newSnap := f.CurrentSnapshot()
	require.NotEmpty(t, newSnap.Manifest.ETag)
	require.NotEqual(t, etag, backend.ETag(newSnap.Manifest.ETag))
	require.Len(t, newSnap.DB.BlocksOrig, 2,
		"single-int.db is 8 KiB so two 4 KiB blocks")

	obj, err := b.Get(context.Background(), newSnap.DB.BlocksOrig[0].Filename())
	require.NoError(t, err)
	defer obj.Body.Close()
	got, err := io.ReadAll(obj.Body)
	require.NoError(t, err)
	require.Equal(t, "PATCH", string(got[100:105]))
}

func TestCBSFile_Write_Truncate_DiscardsTrailingBlocks(t *testing.T) {
	b, man, _ := buildContainer(t, "multi-row.db", 4096, 24)
	enc, _ := man.Encode()
	etag, _ := b.Put(context.Background(), manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{})
	man.ETag = string(etag)

	snap := &Snapshot{
		Manifest: man, DB: &man.DBs[0],
		Cache: cache.New(b, cache.Config{MaxSlots: 8}),
	}
	u := &upload.Uploader{Backend: b}
	f, err := Open(snap, Options{Uploader: u})
	require.NoError(t, err)
	defer f.Close()

	// Touch the last block (dirty), then Truncate to drop it.
	bs := int64(man.BlockSize)
	lastBlock := int64(len(man.DBs[0].BlocksOrig)) - 1
	_, err = f.WriteAt(context.Background(), []byte("X"), lastBlock*bs)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(context.Background(), lastBlock*bs))

	require.NoError(t, f.Sync(context.Background(), vfs.SyncFull))
	newSnap := f.CurrentSnapshot()
	require.Equal(t, int(lastBlock), len(newSnap.DB.BlocksOrig),
		"truncate must shrink BlocksOrig")
}

func TestCBSFile_Write_NoDirty_NoUpload(t *testing.T) {
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	enc, _ := man.Encode()
	etag, _ := b.Put(context.Background(), manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{})
	man.ETag = string(etag)

	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: cache.New(b, cache.Config{MaxSlots: 4})}
	u := &upload.Uploader{Backend: b}
	committed := 0
	f, err := Open(snap, Options{Uploader: u, OnCommit: func(*manifest.Manifest) { committed++ }})
	require.NoError(t, err)
	defer f.Close()

	// Sync without any writes is a no-op.
	require.NoError(t, f.Sync(context.Background(), vfs.SyncFull))
	require.Equal(t, 0, committed)
}

func TestCBSFile_ReplaceContent(t *testing.T) {
	ctx := context.Background()
	b, man, _ := buildContainer(t, "single-int.db", 4096, 24)
	snap := &Snapshot{Manifest: man, DB: &man.DBs[0], Cache: cache.New(b, cache.Config{MaxSlots: 4})}

	ro, err := OpenReadOnly(snap)
	require.NoError(t, err)
	require.ErrorIs(t, ro.ReplaceContent(ctx, []byte("x")), ErrReadOnly)
	require.NoError(t, ro.Close())

	u := &upload.Uploader{Backend: b}
	rw, err := Open(snap, Options{Uploader: u})
	require.NoError(t, err)

	payload := append(bytes.Repeat([]byte{'A'}, 4096), []byte("tail")...)
	require.NoError(t, rw.ReplaceContent(ctx, payload))
	sz, err := rw.FileSize(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(len(payload)), sz)
	got := make([]byte, 4)
	n, err := rw.ReadAt(ctx, got, 4096)
	require.NoError(t, err)
	require.Equal(t, 4, n)
	require.Equal(t, "tail", string(got))

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, rw.ReplaceContent(cctx, payload), context.Canceled)

	require.NoError(t, rw.Close())
	require.ErrorIs(t, rw.ReplaceContent(ctx, payload), vfs.ErrFileClosed)
}
