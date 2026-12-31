package driver

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/kv"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/cloud/upload"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

const (
	minContainerBlockSize = 4096
	maxContainerBlockSize = 64 * 1024 * 1024
	maxContainerOCCTries  = 16
	s3BatchDeleteSize     = 1000
	julianUnixEpochMillis = int64(24405875) * 86400000 / 10
)

// ContainerConfig configures a newly created Cloud Backed SQLite container.
// Zero values fall back to manifest.DefaultBlockSize (4 MiB),
// manifest.DefaultNameBytes (24), and upload.DefaultConcurrency (10).
type ContainerConfig struct {
	BlockSize   uint32
	NameBytes   uint8
	Concurrency int
}

// DatabaseInfo describes an active database inside a CBS container manifest.
type DatabaseInfo struct {
	Name      string
	DbID      uint32
	ParentID  uint32
	Version   uint32
	Blocks    int
	SizeBytes int64
}

var (
	containerBackendForDSN           = backendForDSN
	containerLocalVFS      vfs.VFS   = osvfs.New("")
	containerRandReader    io.Reader = rand.Reader
)

// parseContainerDSN parses a CBS container DSN, allowing db= to be omitted for
// container-level management operations without relaxing ParseDSN for sql.Open.
func parseContainerDSN(raw string) (*DSN, error) {
	if d, err := ParseDSN(raw); err == nil {
		if !d.IsCBS {
			return nil, fmt.Errorf("%w: container operation requires a CBS DSN", ErrInvalidDSN)
		}
		return d, nil
	} else if !strings.HasPrefix(raw, "s3://") && !strings.HasPrefix(raw, "gcs://") && !strings.HasPrefix(raw, "azure://") {
		return nil, err
	} else {
		u, uErr := url.Parse(raw)
		if uErr != nil {
			return nil, err
		}
		q := u.Query()
		if q.Get("db") != "" {
			return nil, err
		}
		q.Set("db", "_container_")
		u.RawQuery = q.Encode()
		d, pErr := ParseDSN(u.String())
		if pErr != nil {
			return nil, pErr
		}
		d.DB = ""
		return d, nil
	}
}

func openContainerBackend(ctx context.Context, dsn string) (*DSN, backend.Backend, error) {
	d, err := parseContainerDSN(dsn)
	if err != nil {
		return nil, nil, err
	}
	bk, err := containerBackendForDSN(ctx, d)
	if err != nil {
		return nil, nil, err
	}
	return d, bk, nil
}

func runParallel(ctx context.Context, concurrency, n int, fn func(context.Context, int) error) error {
	if n <= 0 {
		return nil
	}
	workers := effectiveConcurrency(concurrency)
	if workers > n {
		workers = n
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		next     atomic.Int64
		wg       sync.WaitGroup
		firstErr error
		errOnce  sync.Once
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				idx := int(next.Add(1) - 1)
				if idx >= n || runCtx.Err() != nil {
					return
				}
				if err := fn(runCtx, idx); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

func mutateContainerManifest(ctx context.Context, bk backend.Backend, op string, mutate func(context.Context, *manifest.Manifest) error) error {
	for attempt := 0; attempt < maxContainerOCCTries; attempt++ {
		man, etag, err := upload.FetchManifest(ctx, bk)
		if err != nil {
			return err
		}
		if err := mutate(ctx, man); err != nil {
			return err
		}
		enc, err := man.Encode()
		if err != nil {
			return err
		}
		if _, err := bk.PutIfMatch(ctx, manifest.ManifestFile, bytes.NewReader(enc), backend.PutOptions{
			ContentLength: int64(len(enc)),
		}, etag); err != nil {
			if errors.Is(err, backend.ErrPreconditionFailed) {
				continue
			}
			return err
		}
		return nil
	}
	return fmt.Errorf("cbs: %s exceeded OCC retry limit", op)
}

func validateDBName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: database name cannot be empty", ErrInvalidDSN)
	}
	if len(name) >= manifest.DBNameSize {
		return fmt.Errorf("cbs: database name %q exceeds %d bytes", name, manifest.DBNameSize-1)
	}
	if strings.IndexByte(name, 0) >= 0 {
		return fmt.Errorf("cbs: database name %q contains NUL byte", name)
	}
	return nil
}

func effectiveConcurrency(n int) int {
	if n <= 0 {
		return upload.DefaultConcurrency
	}
	if n > upload.MaxConcurrency {
		return upload.MaxConcurrency
	}
	return n
}

func isPowerOfTwo(v uint32) bool {
	return v > 0 && (v&(v-1)) == 0
}

func isFSContainer(d *DSN) bool {
	return d.Path != "" && d.Bucket == "" && d.GCSBucket == "" && d.AzureContainer == "" && d.CloudBaseBucketID == ""
}

func cloneBlockIDs(src []manifest.BlockID) []manifest.BlockID {
	out := make([]manifest.BlockID, len(src))
	for i, id := range src {
		out[i] = append(manifest.BlockID(nil), id...)
	}
	return out
}

func sqliteJulianMillis(t time.Time) uint64 {
	return uint64(julianUnixEpochMillis + t.UnixMilli())
}

// CreateContainer initializes a new standard-compliant CBS container with an
// empty manifest.bcv (v4) and empty bcv_kv.bcv. NameBytes must lie in [16, 32]
// (manifest.StandardMinNameBytes..manifest.MaxNameBytes).
func CreateContainer(ctx context.Context, dsn string, cfg ContainerConfig) error {
	d, err := parseContainerDSN(dsn)
	if err != nil {
		return err
	}
	blockSize := cfg.BlockSize
	if blockSize == 0 {
		blockSize = manifest.DefaultBlockSize
	}
	if blockSize < minContainerBlockSize || blockSize > maxContainerBlockSize || !isPowerOfTwo(blockSize) {
		return fmt.Errorf("cbs: block size %d must be a power of two between %d and %d", blockSize, minContainerBlockSize, maxContainerBlockSize)
	}
	nameBytes := cfg.NameBytes
	if nameBytes == 0 {
		nameBytes = manifest.DefaultNameBytes
	}
	if int(nameBytes) < manifest.StandardMinNameBytes || int(nameBytes) > manifest.MaxNameBytes {
		return fmt.Errorf("%w: new containers require NameBytes in [%d, %d], got %d",
			manifest.ErrInvalidNameBytes, manifest.StandardMinNameBytes, manifest.MaxNameBytes, nameBytes)
	}
	if isFSContainer(d) {
		if err := os.MkdirAll(d.Path, 0o755); err != nil {
			return err
		}
	}
	bk, err := containerBackendForDSN(ctx, d)
	if err != nil {
		return err
	}
	man := &manifest.Manifest{
		Version:   manifest.Version,
		BlockSize: blockSize,
		NameBytes: uint32(nameBytes),
		MaxDbID:   0,
	}
	enc, _ := man.Encode()
	if _, err := bk.Put(ctx, manifest.ManifestFile, bytes.NewReader(enc), backend.PutOptions{ContentLength: int64(len(enc))}); err != nil {
		return err
	}
	kvData, _ := kv.Serialize(nil)
	if _, err := bk.Put(ctx, manifest.KVFile, bytes.NewReader(kvData), backend.PutOptions{ContentLength: int64(len(kvData))}); err != nil {
		return err
	}
	return nil
}

// DestroyContainer removes every object in the CBS container, deleting
// manifest.bcv last so partial failures leave a discoverable container.
func DestroyContainer(ctx context.Context, dsn string) error {
	d, bk, err := openContainerBackend(ctx, dsn)
	if err != nil {
		return err
	}
	var keys []string
	var hasManifest bool
	for info, err := range bk.List(ctx, "") {
		if err != nil {
			return err
		}
		if info.Key == manifest.ManifestFile {
			hasManifest = true
			continue
		}
		keys = append(keys, info.Key)
	}
	if err := deleteBackendKeys(ctx, bk, keys, d.NRequest); err != nil {
		return err
	}
	if hasManifest {
		if err := bk.Delete(ctx, manifest.ManifestFile); err != nil && !errors.Is(err, backend.ErrNotFound) {
			return err
		}
	}
	return nil
}

func deleteBackendKeys(ctx context.Context, bk backend.Backend, keys []string, concurrency int) error {
	if len(keys) == 0 {
		return nil
	}
	if bd, ok := bk.(backend.BatchDeleter); ok {
		for i := 0; i < len(keys); i += s3BatchDeleteSize {
			end := i + s3BatchDeleteSize
			if end > len(keys) {
				end = len(keys)
			}
			if err := bd.DeleteBatch(ctx, keys[i:end]); err != nil {
				return err
			}
		}
		return nil
	}
	return runParallel(ctx, concurrency, len(keys), func(runCtx context.Context, i int) error {
		if err := bk.Delete(runCtx, keys[i]); err != nil && !errors.Is(err, backend.ErrNotFound) {
			return err
		}
		return nil
	})
}

// ListDatabases returns active (non-deleted) databases recorded in manifest.bcv.
func ListDatabases(ctx context.Context, dsn string) ([]DatabaseInfo, error) {
	_, bk, err := openContainerBackend(ctx, dsn)
	if err != nil {
		return nil, err
	}
	man, _, err := upload.FetchManifest(ctx, bk)
	if err != nil {
		return nil, err
	}
	out := make([]DatabaseInfo, 0, len(man.DBs))
	for i := range man.DBs {
		db := &man.DBs[i]
		if db.Deleted {
			continue
		}
		out = append(out, DatabaseInfo{
			Name:      db.Name,
			DbID:      db.DbID,
			ParentID:  db.ParentID,
			Version:   db.Version,
			Blocks:    len(db.BlocksOrig),
			SizeBytes: int64(len(db.BlocksOrig)) * int64(man.BlockSize),
		})
	}
	return out, nil
}

// readLocalDBWithWAL reads localPath and overlays any committed frames from
// localPath+"-wal" in memory so UploadDatabase never misses uncheckpointed data.
func readLocalDBWithWAL(ctx context.Context, localPath string) ([]byte, *format.DBHeader, error) {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return nil, nil, err
	}
	if len(data) == 0 {
		return data, nil, nil
	}
	if len(data) < format.HeaderSize {
		return nil, nil, fmt.Errorf("cbs: local database %q is smaller than SQLite header (%d bytes)", localPath, len(data))
	}
	hdr, err := format.DecodeDBHeader(data[:format.HeaderSize])
	if err != nil {
		return nil, nil, fmt.Errorf("cbs: decode local database %q header: %w", localPath, err)
	}
	walPath := localPath + "-wal"
	if fi, stErr := os.Stat(walPath); stErr == nil && fi.Size() > 0 {
		wf, oErr := containerLocalVFS.Open(ctx, walPath, vfs.OpenReadOnly)
		if oErr != nil {
			return nil, nil, oErr
		}
		defer wf.Close()
		w, wErr := wal.Open(ctx, wf, int(hdr.PageSize))
		if wErr != nil {
			return nil, nil, wErr
		}
		defer w.Close()
		pageSize := int(hdr.PageSize)
		dbPages := w.CommittedSize()
		if dbPages > 0 {
			wantLen := int(dbPages) * pageSize
			if wantLen > len(data) {
				grown := make([]byte, wantLen)
				copy(grown, data)
				data = grown
			} else if wantLen < len(data) {
				data = data[:wantLen]
			}
		}
		for _, pn := range w.CommittedPages() {
			buf, ok, rErr := w.Read(ctx, pn)
			if rErr != nil {
				return nil, nil, rErr
			}
			if off := int(pn-1) * pageSize; ok && off+pageSize <= len(data) {
				copy(data[off:off+pageSize], buf)
			}
		}
		if dbPages > 0 && len(data) >= format.HeaderSize && binary.BigEndian.Uint32(data[28:32]) != dbPages {
			newChange := binary.BigEndian.Uint32(data[24:28]) + 1
			binary.BigEndian.PutUint32(data[24:28], newChange)
			binary.BigEndian.PutUint32(data[28:32], dbPages)
			binary.BigEndian.PutUint32(data[92:96], newChange)
		}
		if len(data) >= format.HeaderSize {
			hdr, err = format.DecodeDBHeader(data[:format.HeaderSize])
			if err != nil {
				return nil, nil, err
			}
		}
	}
	return data, hdr, nil
}

// UploadDatabase uploads a local SQLite database file into the container under
// remoteDB using fixed-size blocks, MD5 deduplication (when NameBytes >= 24),
// parallel PUTs, and OCC PutIfMatch on manifest.bcv.
func UploadDatabase(ctx context.Context, dsn, localPath, remoteDB string) error {
	if err := validateDBName(remoteDB); err != nil {
		return err
	}
	d, bk, err := openContainerBackend(ctx, dsn)
	if err != nil {
		return err
	}
	data, hdr, err := readLocalDBWithWAL(ctx, localPath)
	if err != nil {
		return err
	}
	return mutateContainerManifest(ctx, bk, fmt.Sprintf("upload database %q", remoteDB), func(ctx context.Context, man *manifest.Manifest) error {
		if man.FindActiveDBByName(remoteDB) != nil {
			return fmt.Errorf("cbs: database %q already exists", remoteDB)
		}
		if hdr != nil && (man.BlockSize < uint32(hdr.PageSize) || man.BlockSize%uint32(hdr.PageSize) != 0) {
			return fmt.Errorf("%w: block_size=%d page_size=%d", manifest.ErrBlockSizePageSize, man.BlockSize, hdr.PageSize)
		}
		bs := int(man.BlockSize)
		nBlocks := (len(data) + bs - 1) / bs
		var md5Index map[[md5.Size]byte]manifest.BlockID
		if int(man.NameBytes) >= manifest.MinMD5NameBytes {
			md5Index = make(map[[md5.Size]byte]manifest.BlockID)
			for di := range man.DBs {
				for _, id := range man.DBs[di].BlocksOrig {
					if len(id) >= md5.Size {
						var sum [md5.Size]byte
						copy(sum[:], id[:md5.Size])
						md5Index[sum] = id
					}
				}
			}
		}

		type pendingPut struct {
			id      manifest.BlockID
			content []byte
		}
		blockIDs := make([]manifest.BlockID, nBlocks)
		var toUpload []pendingPut
		for i := 0; i < nBlocks; i++ {
			blk := make([]byte, bs)
			start := i * bs
			end := start + bs
			if end > len(data) {
				end = len(data)
			}
			copy(blk, data[start:end])

			if md5Index != nil {
				sum := md5.Sum(blk)
				if existing, ok := md5Index[sum]; ok {
					blockIDs[i] = append(manifest.BlockID(nil), existing...)
					continue
				}
			}
			id, idErr := manifest.MakeID(blk, int(man.NameBytes), containerRandReader)
			if idErr != nil {
				return idErr
			}
			if md5Index != nil {
				var sum [md5.Size]byte
				copy(sum[:], id[:md5.Size])
				md5Index[sum] = id
			}
			blockIDs[i] = id
			toUpload = append(toUpload, pendingPut{id: id, content: blk})
		}

		if err := runParallel(ctx, d.NRequest, len(toUpload), func(runCtx context.Context, i int) error {
			p := toUpload[i]
			_, putErr := bk.Put(runCtx, p.id.Filename(), bytes.NewReader(p.content), backend.PutOptions{
				ContentLength: int64(len(p.content)),
			})
			return putErr
		}); err != nil {
			return err
		}

		man.MaxDbID++
		man.DBs = append(man.DBs, manifest.DB{
			DbID:       man.MaxDbID,
			Version:    1,
			Name:       remoteDB,
			BlocksOrig: blockIDs,
		})
		return nil
	})
}

// DownloadDatabase downloads remoteDB from the CBS container to localPath in
// parallel, normalizes Page 1 header bytes 18/19 to rollback journal mode (1, 1)
// for standalone sqlite3 CLI interoperability, and truncates to exact DBSizePages.
func DownloadDatabase(ctx context.Context, dsn, remoteDB, localPath string) error {
	d, bk, err := openContainerBackend(ctx, dsn)
	if err != nil {
		return err
	}
	man, _, err := upload.FetchManifest(ctx, bk)
	if err != nil {
		return err
	}
	db := man.FindActiveDBByName(remoteDB)
	if db == nil {
		return fmt.Errorf("cbs: database %q not found", remoteDB)
	}
	dir := filepath.Dir(localPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".cbs-download-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	vf, err := containerLocalVFS.Open(ctx, tmpPath, vfs.OpenReadWrite)
	if err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	cleanupTmp := func() {
		_ = vf.Close()
		_ = os.Remove(tmpPath)
	}

	bs := int64(man.BlockSize)
	nBlocks := len(db.BlocksOrig)
	var firstHdr []byte
	var hdrMu sync.Mutex
	if nBlocks > 0 {
		if err := runParallel(ctx, d.NRequest, nBlocks, func(runCtx context.Context, idx int) error {
			obj, gErr := bk.Get(runCtx, db.BlocksOrig[idx].Filename())
			if gErr != nil {
				return gErr
			}
			buf, rErr := io.ReadAll(obj.Body)
			_ = obj.Body.Close()
			if rErr != nil {
				return rErr
			}
			if idx == 0 && len(buf) >= format.HeaderSize {
				buf[18] = 1
				buf[19] = 1
				hdrMu.Lock()
				firstHdr = append([]byte(nil), buf[:format.HeaderSize]...)
				hdrMu.Unlock()
			}
			_, wErr := vf.WriteAt(runCtx, buf, int64(idx)*bs)
			return wErr
		}); err != nil {
			cleanupTmp()
			return err
		}
		if len(firstHdr) == format.HeaderSize {
			if hdr, dErr := format.DecodeDBHeader(firstHdr); dErr == nil && hdr.DBSizePages > 0 {
				exact := int64(hdr.DBSizePages) * int64(hdr.PageSize)
				total := int64(nBlocks) * bs
				if exact > 0 && exact < total {
					if tErr := vf.Truncate(ctx, exact); tErr != nil {
						cleanupTmp()
						return tErr
					}
				}
			}
		}
	}

	if err := vf.Sync(ctx, vfs.SyncFull); err != nil {
		cleanupTmp()
		return err
	}
	if err := vf.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, localPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// CopyDatabase performs a zero-block-copy instant clone inside manifest.bcv.
func CopyDatabase(ctx context.Context, dsn, srcDB, dstDB string) error {
	if err := validateDBName(dstDB); err != nil {
		return err
	}
	_, bk, err := openContainerBackend(ctx, dsn)
	if err != nil {
		return err
	}
	return mutateContainerManifest(ctx, bk, fmt.Sprintf("copy database %q -> %q", srcDB, dstDB), func(_ context.Context, man *manifest.Manifest) error {
		src := man.FindActiveDBByName(srcDB)
		if src == nil {
			return fmt.Errorf("cbs: no such database: %s", srcDB)
		}
		if man.FindActiveDBByName(dstDB) != nil {
			return fmt.Errorf("cbs: database %q already exists", dstDB)
		}
		man.MaxDbID++
		man.DBs = append(man.DBs, manifest.DB{
			DbID:       man.MaxDbID,
			ParentID:   src.DbID,
			Version:    1,
			Name:       dstDB,
			BlocksOrig: cloneBlockIDs(src.BlocksOrig),
		})
		return nil
	})
}

// DeleteDatabase removes dbName from manifest.bcv and queues only blocks not
// referenced by any remaining active database into DelBlocks.
func DeleteDatabase(ctx context.Context, dsn, dbName string) error {
	_, bk, err := openContainerBackend(ctx, dsn)
	if err != nil {
		return err
	}
	return mutateContainerManifest(ctx, bk, fmt.Sprintf("delete database %q", dbName), func(_ context.Context, man *manifest.Manifest) error {
		targetIdx := -1
		for i := range man.DBs {
			if !man.DBs[i].Deleted && man.DBs[i].Name == dbName {
				targetIdx = i
				break
			}
		}
		if targetIdx < 0 {
			return fmt.Errorf("cbs: no such database: %s", dbName)
		}
		target := man.DBs[targetIdx]

		referenced := make(map[string]bool)
		for i := range man.DBs {
			if i == targetIdx || man.DBs[i].Deleted {
				continue
			}
			for _, id := range man.DBs[i].BlocksOrig {
				referenced[id.String()] = true
			}
		}
		inDel := make(map[string]bool, len(man.DelBlocks))
		for _, entry := range man.DelBlocks {
			inDel[entry.BlockID.String()] = true
		}
		nowTS := sqliteJulianMillis(time.Now())
		for _, id := range target.BlocksOrig {
			key := id.String()
			if referenced[key] || inDel[key] {
				continue
			}
			inDel[key] = true
			man.DelBlocks = append(man.DelBlocks, manifest.GCEntry{
				BlockID: append(manifest.BlockID(nil), id...),
				Time:    nowTS,
			})
		}

		// Detach children whose ParentID pointed to the removed DB so
		// manifest.Encode emits their full block array without ErrParentNotFound.
		for i := range man.DBs {
			if man.DBs[i].ParentID == target.DbID {
				man.DBs[i].ParentID = 0
			}
		}
		man.DBs = append(man.DBs[:targetIdx], man.DBs[targetIdx+1:]...)
		return nil
	})
}

// Poll refreshes a CBS connection's manifest snapshot immediately.
func (c *Conn) Poll(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrConnClosed
	}
	if c.cbs == nil {
		return fmt.Errorf("%w: Poll requires a CBS connection", ErrUnsupported)
	}
	if c.openTx != nil || c.stmtTx != nil || (c.wal != nil && c.wal.MxFrame() > 0) {
		return errs.New(errs.Busy, "database is busy")
	}
	if p, ok := c.cbs.provider.(interface{ Poll(context.Context) error }); ok {
		return p.Poll(withBCVClient(ctx, c.clientName))
	}
	return c.reloadIfStaleOpts(withBCVClient(ctx, c.clientName), true)
}

// Upload drains committed local WAL frames and dirty CBS blocks to the container.
func (c *Conn) Upload(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrConnClosed
	}
	if c.cbs == nil {
		return fmt.Errorf("%w: Upload requires a CBS connection", ErrUnsupported)
	}
	if c.wpager == nil {
		return errs.New(errs.ReadOnly, "attempt to write a readonly database")
	}
	if c.openTx != nil || c.stmtTx != nil {
		return errs.New(errs.Busy, "cannot upload from within a transaction")
	}
	return c.drainWALToCBS(withBCVClient(ctx, c.clientName))
}

// Prefetch warms the local block cache for every block of the current database.
func (c *Conn) Prefetch(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrConnClosed
	}
	if c.cbs == nil {
		c.mu.Unlock()
		return fmt.Errorf("%w: Prefetch requires a CBS connection", ErrUnsupported)
	}
	st := c.cbs
	snap := st.cbsFile.CurrentSnapshot()
	c.mu.Unlock()

	st.activePrefetches.Add(1)
	defer st.activePrefetches.Add(-1)

	prefetchCtx := withBCVClient(ctx, "prefetch")
	if p, ok := st.provider.(interface{ Prefetch(context.Context) error }); ok {
		return p.Prefetch(prefetchCtx)
	}
	if snap == nil || snap.DB == nil || len(snap.DB.BlocksOrig) == 0 {
		return nil
	}
	return runParallel(prefetchCtx, st.nrequest, len(snap.DB.BlocksOrig), func(runCtx context.Context, i int) error {
		ref, err := st.cache.GetBlock(runCtx, snap.DB.BlocksOrig[i], false)
		if err != nil {
			return err
		}
		ref.Release()
		return nil
	})
}

// Revert discards un-uploaded local modifications (dirty CBS blocks and local
// WAL frames) and reloads the connection state from the current cloud snapshot.
func (c *Conn) Revert(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrConnClosed
	}
	if c.cbs == nil {
		return fmt.Errorf("%w: Revert requires a CBS connection", ErrUnsupported)
	}
	if c.openTx != nil || c.stmtTx != nil {
		return errs.New(errs.Busy, "cannot revert from within a transaction")
	}
	c.cbs.cbsFile.DiscardDirty()
	if c.wal != nil {
		if err := c.wal.Reset(ctx); err != nil {
			return err
		}
	}
	if inv, ok := c.pager.(pager.CacheInvalidator); ok {
		inv.InvalidateCache()
	}
	if c.wpager != nil {
		c.wpager.InvalidateCache()
	}
	if page, err := c.pager.ReadPage(ctx, 1); err == nil && len(page) >= format.HeaderSize {
		if hdr, err := format.DecodeDBHeader(page[:format.HeaderSize]); err == nil {
			c.hdr = hdr
		}
	}
	return c.reloadCatalog(ctx, c.pager, false)
}
