package cbs_test

import (
	"context"
	"crypto/md5"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/cache"
	"github.com/eslizn/cbs/cloud/manifest"
	cbsvfs "github.com/eslizn/cbs/vfs/cbs"
)

// BenchmarkReadAt_SequentialBlocks measures cbs.File.ReadAt throughput
// when sweeping a multi-block container in 4 KiB chunks. The cache is
// warm after the first pass; subsequent reads exercise the cache hit
// path at full speed.
func BenchmarkReadAt_SequentialBlocks(b *testing.B) {
	bk, snap := buildContainer(b, 16*1024*1024 /* 16 MiB → 4 blocks */)

	c := cache.New(bk, cache.Config{MaxSlots: 64})
	snap.Cache = c
	f, err := cbsvfs.OpenReadOnly(snap)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()

	const chunkSize = 4096
	buf := make([]byte, chunkSize)
	totalSize := int64(snap.Manifest.BlockSize) * int64(len(snap.DB.BlocksOrig))

	b.SetBytes(int64(chunkSize))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		off := int64(i*chunkSize) % totalSize
		if _, err := f.ReadAt(context.Background(), buf, off); err != nil {
			b.Fatal(err)
		}
	}
}

// buildContainer fabricates an fs container of `size` bytes split into
// 4 MiB blocks, returns the backend + a snapshot pointing at it.
func buildContainer(b *testing.B, size int) (backend.Backend, *cbsvfs.Snapshot) {
	b.Helper()
	dir := b.TempDir()
	bk, err := fsbk.New(dir)
	if err != nil {
		b.Fatal(err)
	}

	const blockSize = 4 * 1024 * 1024
	if size%blockSize != 0 {
		b.Fatalf("size %d not block-aligned", size)
	}
	nBlocks := size / blockSize
	blocks := make([]manifest.BlockID, nBlocks)
	for i := 0; i < nBlocks; i++ {
		body := make([]byte, blockSize)
		// Distinct content per block so MD5-prefixed BlockIDs differ.
		body[0] = byte(i)
		md5sum := md5.Sum(body)
		id := make(manifest.BlockID, 24)
		copy(id[:16], md5sum[:])
		for k := 0; k < 8; k++ {
			id[16+k] = byte(i >> (8 * k))
		}
		blocks[i] = id
		_, err := bk.Put(context.Background(), id.Filename(),
			strings.NewReader(string(body)),
			backend.PutOptions{ContentLength: int64(len(body))})
		if err != nil {
			b.Fatal(err)
		}
	}
	man := &manifest.Manifest{
		Version:   manifest.Version,
		BlockSize: blockSize,
		NameBytes: 24,
		MaxDbID:   1,
		DBs: []manifest.DB{
			{DbID: 1, Version: 1, Name: "bench.db", BlocksOrig: blocks},
		},
	}
	// Persist manifest so anyone else who walks dir can find it (not
	// strictly required for ReadAt, but matches production layout).
	enc, _ := man.Encode()
	if err := os.WriteFile(filepath.Join(dir, manifest.ManifestFile), enc, 0o644); err != nil {
		b.Fatal(err)
	}
	return bk, &cbsvfs.Snapshot{Manifest: man, DB: &man.DBs[0]}
}
