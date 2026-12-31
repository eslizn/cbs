package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
	azurebk "github.com/eslizn/cbs/cloud/backend/azure"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	gcsbk "github.com/eslizn/cbs/cloud/backend/gcs"
	s3bk "github.com/eslizn/cbs/cloud/backend/s3"
	tcbbk "github.com/eslizn/cbs/cloud/backend/tcb"
	"github.com/eslizn/cbs/cloud/cache"
	"github.com/eslizn/cbs/cloud/kv"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/cloud/upload"
	"github.com/eslizn/cbs/cloud/upload/state"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/vfs"
	cbsvfs "github.com/eslizn/cbs/vfs/cbs"
	"github.com/eslizn/cbs/vfs/os"
)

const (
	// CBS directory layout under the backend / cache root.
	cbsStateDir       = ".cbs-state" // per-db commit-state.json directory
	cbsWALDir         = ".cbs-wal"   // per-db WAL directory
	cbsCacheDir       = "cbs-cache"  // default cache root under os.TempDir()
	defaultCacheSlots = 64
)

type sharedBlockCache struct {
	mu       sync.Mutex
	cache    *cache.Cache
	httpLog  *httpLogBuffer
	maxSlots int
}

func (sc *sharedBlockCache) getHTTPLog() *httpLogBuffer {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.httpLog == nil {
		sc.httpLog = newHTTPLogBuffer(defaultHTTPLogMaxEntries, defaultHTTPLogTimeout)
	}
	return sc.httpLog
}

func (sc *sharedBlockCache) getOrCreate(bk backend.Backend, maxSlots int) *cache.Cache {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.httpLog == nil {
		sc.httpLog = newHTTPLogBuffer(defaultHTTPLogMaxEntries, defaultHTTPLogTimeout)
	}
	if sc.cache != nil && sc.maxSlots == maxSlots {
		return sc.cache
	}
	sc.cache = cache.New(bk, cache.Config{MaxSlots: maxSlots, SoftLimit: true})
	sc.maxSlots = maxSlots
	return sc.cache
}

// cbsState bundles the CBS-specific runtime owned by a Conn opened with
// backend=fs or backend=s3 (any CBS container backend). nil for
// local-sqlite Conns.
type cbsState struct {
	backend          backend.Backend
	httpLog          *httpLogBuffer
	cache            *cache.Cache
	provider         cache.Provider
	kvStore          *kv.Store
	uploader         *upload.Uploader
	cbsFile          *cbsvfs.File
	wal              *wal.File
	dbName           string
	daemonClose      func() error
	storage          string
	account          string
	container        string
	autoUpload       bool
	pollInterval     time.Duration
	lastPollAt       time.Time
	nrequest         int
	activePrefetches atomic.Int32
	activeTx         atomic.Int32
	memHighwater     atomic.Int64

	// tracker persists commit-state.json at the granularity of one per
	// (container path, dbName). nil in mode=ro.
	tracker  *state.Tracker
	stateDir string
}

func (s *cbsState) updateMemoryHighwater(used int64) int64 {
	for {
		cur := s.memHighwater.Load()
		if used <= cur {
			return cur
		}
		if s.memHighwater.CompareAndSwap(cur, used) {
			return used
		}
	}
}

// openCBSFs builds the CBS open path on top of an fs backend rooted at
// dsn.Path. dsn.DB selects the database within the manifest; if absent the
// connector creates an empty manifest with a single named db.
func openCBSFs(ctx context.Context, dsn *DSN) (*Conn, error) {
	return openCBSFsWithConnector(ctx, dsn, nil)
}

func openCBSFsWithConnector(ctx context.Context, dsn *DSN, connector *Connector) (*Conn, error) {
	if dsn.Path == "" {
		return nil, fmt.Errorf("%w: fs backend requires path=<dir>", ErrInvalidDSN)
	}
	if dsn.DB == "" {
		return nil, fmt.Errorf("%w: fs backend requires db=<dbname>", ErrInvalidDSN)
	}
	if dsn.Mode != "rw" && dsn.Mode != "rwc" && dsn.Mode != "ro" {
		return nil, fmt.Errorf("%w: fs backend needs mode=ro, rw, or rwc", ErrInvalidDSN)
	}
	if dsn.DaemonDir != "" {
		return openCBSViaDaemon(ctx, dsn, "fs", "", dsn.Path, dsn.DaemonAuth)
	}

	bk, err := fsbk.New(dsn.Path)
	if err != nil {
		return nil, err
	}
	stateDir := filepath.Join(dsn.Path, cbsStateDir)
	walDir := filepath.Join(dsn.Path, cbsWALDir)
	return openCBSContainerWithConnector(ctx, dsn, bk, stateDir, walDir, connector)
}

func openCBSCloudBase(ctx context.Context, dsn *DSN) (*Conn, error) {
	return openCBSCloudBaseWithConnector(ctx, dsn, nil)
}

func openCBSCloudBaseWithConnector(ctx context.Context, dsn *DSN, connector *Connector) (*Conn, error) {
	if dsn.CloudBaseBucketID == "" || dsn.DB == "" {
		return nil, fmt.Errorf("%w: cloudbase backend requires bucket and db", ErrInvalidDSN)
	}
	if dsn.Mode != "rw" && dsn.Mode != "rwc" && dsn.Mode != "ro" {
		return nil, fmt.Errorf("%w: cloudbase backend needs mode=ro, rw, or rwc", ErrInvalidDSN)
	}
	bk, err := tcbbk.New(tcbbk.Config{
		EnvID: dsn.CloudBaseEnvID, BucketID: dsn.CloudBaseBucketID,
		AccessToken: dsn.CloudBaseAccessToken, SecretID: dsn.CloudBaseSecretID,
		SecretKey: dsn.CloudBaseSecretKey, Endpoint: dsn.CloudBaseEndpoint,
		KeyPrefix: dsn.KeyPrefix,
	})
	if err != nil {
		return nil, err
	}
	cacheRoot := dsn.CacheDir
	if cacheRoot == "" {
		cacheRoot = filepath.Join(os.TempDir(), cbsCacheDir)
	}
	containerKey := dsn.CloudBaseBucketID
	if dsn.KeyPrefix != "" {
		containerKey += "_" + sanitiseDirComponent(dsn.KeyPrefix)
	}
	stateDir := filepath.Join(cacheRoot, sanitiseDirComponent(containerKey), cbsStateDir)
	walDir := filepath.Join(cacheRoot, sanitiseDirComponent(containerKey), cbsWALDir)
	return openCBSContainerWithConnector(ctx, dsn, bk, stateDir, walDir, connector)
}

func openCBSGCS(ctx context.Context, dsn *DSN) (*Conn, error) {
	return openCBSGCSWithConnector(ctx, dsn, nil)
}

func openCBSGCSWithConnector(ctx context.Context, dsn *DSN, connector *Connector) (*Conn, error) {
	if dsn.DaemonDir != "" {
		auth := dsn.GCSAccessToken
		if auth == "" {
			auth = dsn.DaemonAuth
		}
		return openCBSViaDaemon(ctx, dsn, "google", "", dsn.GCSBucket, auth)
	}
	bk, err := gcsbk.New(gcsbk.Config{Bucket: dsn.GCSBucket, KeyPrefix: dsn.KeyPrefix, AuthMethod: gcsbk.AccessTokenAuth{Token: dsn.GCSAccessToken}})
	if err != nil {
		return nil, err
	}
	return openCBSRemoteContainerWithConnector(ctx, dsn, bk, "gcs_"+dsn.GCSBucket, connector)
}

func openCBSAzure(ctx context.Context, dsn *DSN) (*Conn, error) {
	return openCBSAzureWithConnector(ctx, dsn, nil)
}

func openCBSAzureWithConnector(ctx context.Context, dsn *DSN, connector *Connector) (*Conn, error) {
	if dsn.DaemonDir != "" {
		auth := dsn.AzureAccountKey
		if auth == "" {
			auth = dsn.DaemonAuth
		}
		return openCBSViaDaemon(ctx, dsn, "azure", dsn.AzureAccountName, dsn.AzureContainer, auth)
	}
	bk, err := azurebk.New(azurebk.Config{AccountName: dsn.AzureAccountName, AccountKey: dsn.AzureAccountKey, Container: dsn.AzureContainer, KeyPrefix: dsn.KeyPrefix})
	if err != nil {
		return nil, err
	}
	return openCBSRemoteContainerWithConnector(ctx, dsn, bk, "azure_"+dsn.AzureAccountName+"_"+dsn.AzureContainer, connector)
}

func openCBSRemoteContainer(ctx context.Context, dsn *DSN, bk backend.Backend, name string) (*Conn, error) {
	return openCBSRemoteContainerWithConnector(ctx, dsn, bk, name, nil)
}

func openCBSRemoteContainerWithConnector(ctx context.Context, dsn *DSN, bk backend.Backend, name string, connector *Connector) (*Conn, error) {
	cacheRoot := dsn.CacheDir
	if cacheRoot == "" {
		cacheRoot = filepath.Join(os.TempDir(), cbsCacheDir)
	}
	if dsn.KeyPrefix != "" {
		name += "_" + sanitiseDirComponent(dsn.KeyPrefix)
	}
	root := filepath.Join(cacheRoot, sanitiseDirComponent(name))
	return openCBSContainerWithConnector(ctx, dsn, bk, filepath.Join(root, cbsStateDir), filepath.Join(root, cbsWALDir), connector)
}

// openCBSS3 builds the CBS open path on top of the s3 backend.
//
// Local state (commit-state.json + WAL) lives under
// dsn.CacheDir/<bucket>[/<prefix>], or under a per-process tmp dir when
// CacheDir is unset.
func openCBSS3(ctx context.Context, dsn *DSN) (*Conn, error) {
	return openCBSS3WithConnector(ctx, dsn, nil)
}

func openCBSS3WithConnector(ctx context.Context, dsn *DSN, connector *Connector) (*Conn, error) {
	if dsn.Bucket == "" {
		return nil, fmt.Errorf("%w: s3 backend requires bucket=<name>", ErrInvalidDSN)
	}
	if dsn.DB == "" {
		return nil, fmt.Errorf("%w: s3 backend requires db=<dbname>", ErrInvalidDSN)
	}
	if dsn.Mode != "rw" && dsn.Mode != "rwc" && dsn.Mode != "ro" {
		return nil, fmt.Errorf("%w: s3 backend needs mode=ro, rw, or rwc", ErrInvalidDSN)
	}
	if dsn.DaemonDir != "" {
		account, auth, err := daemonS3Attach(dsn)
		if err != nil {
			return nil, fmt.Errorf("%w: encode daemon S3 credentials: %v", ErrInvalidDSN, err)
		}
		return openCBSViaDaemon(ctx, dsn, "s3", account, dsn.Bucket, auth)
	}

	bk, err := s3bk.New(ctx, s3bk.Config{
		Region:          dsn.Region,
		Bucket:          dsn.Bucket,
		Endpoint:        dsn.Endpoint,
		UsePathStyle:    dsn.UsePathStyle,
		KeyPrefix:       dsn.KeyPrefix,
		AWSAccessKeyID:  dsn.AWSAccessKeyID,
		AWSSecretKey:    dsn.AWSSecretKey,
		AWSSessionToken: dsn.AWSSessionToken,
		HTTPTimeout:     dsn.HTTPTimeout,
	})
	if err != nil {
		return nil, err
	}

	stateDir, walDir := cbsS3CacheDirs(dsn)
	return openCBSContainerWithConnector(ctx, dsn, bk, stateDir, walDir, connector)
}

func cbsS3CacheDirs(dsn *DSN) (stateDir, walDir string) {
	cacheRoot := dsn.CacheDir
	if cacheRoot == "" {
		cacheRoot = filepath.Join(os.TempDir(), cbsCacheDir)
	}
	containerKey := sanitiseDirComponent(dsn.Bucket)
	if dsn.KeyPrefix != "" {
		containerKey += "_" + sanitiseDirComponent(dsn.KeyPrefix)
	}
	return filepath.Join(cacheRoot, containerKey, cbsStateDir), filepath.Join(cacheRoot, containerKey, cbsWALDir)
}

// sanitiseDirComponent maps a free-form string into something safe to use
// as a directory name on common filesystems. Only ASCII alphanumerics and
// a tiny set of separators survive; everything else becomes '_'.
func sanitiseDirComponent(s string) string {
	out := make([]byte, 0, len(s))
	for _, c := range []byte(s) {
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '-', c == '.':
			out = append(out, c)
		default:
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "_"
	}
	return string(out)
}

// openCBSContainer is the shared open path for any backend.Backend that
// holds a CBS container. It runs reconcile, loads / inits the manifest,
// constructs cache + uploader + cbs.File, sets up WAL (rw mode), and
// returns a fully wired Conn.
func openCBSContainer(ctx context.Context, dsn *DSN, bk backend.Backend, stateDir, walDir string) (*Conn, error) {
	return openCBSContainerWithConnector(ctx, dsn, bk, stateDir, walDir, nil)
}

func resolveCacheSlots(dsn *DSN, blockSize uint32) int {
	if dsn.CacheSize > 0 && blockSize > 0 {
		slots := int(dsn.CacheSize / int64(blockSize))
		if slots < 1 {
			slots = 1
		}
		return slots
	}
	if dsn.CacheSlots > 0 {
		return dsn.CacheSlots
	}
	return defaultCacheSlots
}

func openCBSContainerWithConnector(ctx context.Context, dsn *DSN, bk backend.Backend, stateDir, walDir string, connector *Connector) (*Conn, error) {
	safeDB := sanitiseDirComponent(dsn.DB)
	var httpLog *httpLogBuffer
	if connector != nil {
		httpLog = connector.sharedCache.getHTTPLog()
	} else {
		httpLog = newHTTPLogBuffer(defaultHTTPLogMaxEntries, defaultHTTPLogTimeout)
	}
	bk = wrapObservingBackend(bk, httpLog)
	// Reconcile any commit-state.json left over from a prior crash BEFORE
	// we open the manifest -- the reconcile may pick up an etag the
	// open path would otherwise treat as stale.
	writable := modeIsWritable(dsn.Mode)
	allowCreate := modeAllowsCreate(dsn.Mode)
	if writable {
		if err := reconcileOnOpen(ctx, bk, stateDir, safeDB); err != nil {
			return nil, fmt.Errorf("cbs: reconcile: %w", err)
		}
	}

	man, err := loadOrInitManifest(ctx, bk, dsn.DB, allowCreate)
	if err != nil {
		return nil, err
	}
	db := man.FindActiveDBByName(dsn.DB)
	if db == nil {
		return nil, fmt.Errorf("%w: db %q not in container", ErrInvalidDSN, dsn.DB)
	}

	// Share a single SoftLimit LRU block cache across all connections minted by
	// the same Connector so pooled readers/writers do not multiply cache RAM.
	slots := resolveCacheSlots(dsn, man.BlockSize)
	var c *cache.Cache
	if connector != nil {
		c = connector.sharedCache.getOrCreate(bk, slots)
	} else {
		c = cache.New(bk, cache.Config{MaxSlots: slots, SoftLimit: true})
	}
	autoUpload := true
	if dsn.autoUploadSet {
		autoUpload = dsn.AutoUpload
	}
	nreq := dsn.NRequest
	if nreq <= 0 {
		nreq = upload.DefaultConcurrency
	}
	st := &cbsState{
		backend:      bk,
		httpLog:      httpLog,
		cache:        c,
		provider:     c,
		uploader:     &upload.Uploader{Backend: bk, Concurrency: nreq},
		dbName:       dsn.DB,
		stateDir:     stateDir,
		autoUpload:   autoUpload,
		pollInterval: dsn.PollInterval,
		lastPollAt:   time.Now(),
		nrequest:     nreq,
	}
	if dsn.CloudBaseBucketID != "" {
		st.storage, st.container, st.account = "cloudbase", dsn.CloudBaseBucketID, dsn.CloudBaseEnvID
	} else if dsn.GCSBucket != "" {
		st.storage, st.container = "gcs", dsn.GCSBucket
	} else if dsn.AzureContainer != "" {
		st.storage, st.container, st.account = "azure", dsn.AzureContainer, dsn.AzureAccountName
	} else if dsn.Bucket != "" {
		st.storage, st.container, st.account = "s3", dsn.Bucket, dsn.AWSAccessKeyID
	} else {
		st.storage, st.container = "fs", dsn.Path
	}
	if store, kvErr := kv.Open(ctx, bk); kvErr == nil {
		st.kvStore = store
	} else if !errors.Is(kvErr, kv.ErrNotPresent) {
		return nil, fmt.Errorf("cbs: open bcv_kv: %w", kvErr)
	}

	if writable {
		tr, err := state.NewTracker(stateDir, safeDB)
		if err != nil {
			return nil, err
		}
		st.tracker = tr
	}

	snap := &cbsvfs.Snapshot{Manifest: man, DB: db, Cache: st.provider}
	var cf *cbsvfs.File
	cleanupOpen := func() {
		if cf != nil {
			_ = cf.Close()
		}
		if st.tracker != nil {
			_ = st.tracker.Close()
		}
	}
	if !writable {
		cf, err = cbsvfs.OpenReadOnly(snap)
	} else {
		cf, err = cbsvfs.Open(snap, cbsvfs.Options{
			Uploader: st.uploader,
			Tracker:  st.tracker,
		})
	}
	if err != nil {
		cleanupOpen()
		return nil, err
	}
	st.cbsFile = cf

	// Read the db header from the cbs.File. Only manifests with zero blocks
	// represent an uninitialised database; read or decode errors on a
	// non-empty database must fail instead of wiping existing cloud blocks.
	var hdr *format.DBHeader
	if len(db.BlocksOrig) == 0 {
		if !writable {
			cleanupOpen()
			return nil, fmt.Errorf("cbs: db %q is empty (open with mode=rwc to initialise)", dsn.DB)
		}
		hdr, err = initEmptyCBSDB(ctx, cf)
		if err != nil {
			cleanupOpen()
			return nil, err
		}
	} else {
		first := make([]byte, format.HeaderSize)
		if n, readErr := cf.ReadAt(ctx, first, 0); (readErr != nil && !errors.Is(readErr, io.EOF)) || n < format.HeaderSize {
			cleanupOpen()
			return nil, fmt.Errorf("cbs: read db %q header (%d bytes): %w", dsn.DB, n, readErr)
		}
		hdr, err = format.DecodeDBHeader(first)
		if err != nil {
			cleanupOpen()
			return nil, fmt.Errorf("cbs: decode db %q header: %w", dsn.DB, err)
		}
	}

	conn := &Conn{hdr: hdr, cbs: st, management: &localManagementSource{state: st}, runtime: exec.NewRuntime()}

	if writable {
		// WAL is local-only: we never upload it to cloud.
		if err := os.MkdirAll(walDir, 0o700); err != nil {
			cleanupOpen()
			return nil, err
		}
		walPath := filepath.Join(walDir, sanitiseDirComponent(dsn.DB)+"-wal")
		_ = os.Remove(walPath)
		v := osvfs.New("")
		wf, err := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate)
		if err != nil {
			cleanupOpen()
			return nil, err
		}
		w, err := wal.Open(ctx, wf, int(hdr.PageSize))
		if err != nil {
			_ = wf.Close()
			cleanupOpen()
			return nil, err
		}
		wp, err := pager.NewWithWAL(cf, int(hdr.PageSize), int(hdr.ReservedPerPage),
			pager.WriteOpts{WAL: w})
		if err != nil {
			_ = w.Close()
			_ = wf.Close()
			cleanupOpen()
			return nil, err
		}
		conn.pager = wp
		conn.wpager = wp
		conn.wal = w
		st.wal = w
		conn.closer = func() {
			_ = wp.Close(context.Background())
			_ = w.Close()
			_ = wf.Close()
			_ = cf.Close()
			if st.tracker != nil {
				_ = st.tracker.Close()
			}
		}
	} else {
		pgr, err := pager.New(cf, hdr)
		if err != nil {
			cleanupOpen()
			return nil, err
		}
		conn.pager = pgr
		conn.closer = func() {
			_ = pgr.Close(context.Background())
			_ = cf.Close()
			if st.tracker != nil {
				_ = st.tracker.Close()
			}
		}
	}

	cat, err := loadCatalog(ctx, conn.pager, hdr, conn.vtabShadowStore())
	if err != nil {
		conn.closer()
		return nil, err
	}
	conn.catalog = cat
	installManagementTables(conn.catalog, conn.management)
	installKVTable(conn.catalog, st.kvStore)
	return conn, nil
}

// loadOrInitManifest reads manifest.bcv from the backend; if absent and
// allowCreate is true, writes a fresh manifest holding one empty db named dbName.
func loadOrInitManifest(ctx context.Context, b backend.Backend, dbName string, allowCreate bool) (*manifest.Manifest, error) {
	const maxAttempts = 5
	for attempt := 0; attempt < maxAttempts; attempt++ {
		man, err := tryLoadOrInitManifest(ctx, b, dbName, allowCreate)
		if err == nil {
			return man, nil
		}
		if errors.Is(err, backend.ErrPreconditionFailed) {
			// concurrent open / db-init race; retry against fresh state.
			continue
		}
		return nil, err
	}
	return nil, fmt.Errorf("cbs: manifest init churn (>=%d concurrent opens)", maxAttempts)
}

// tryLoadOrInitManifest is one attempt of loadOrInitManifest. On
// concurrent races it returns backend.ErrPreconditionFailed so the
// outer loop can retry.
func tryLoadOrInitManifest(ctx context.Context, b backend.Backend, dbName string, allowCreate bool) (*manifest.Manifest, error) {
	obj, err := b.Get(ctx, manifest.ManifestFile)
	if err == nil {
		defer obj.Body.Close()
		buf, err := io.ReadAll(obj.Body)
		if err != nil {
			return nil, err
		}
		man, err := manifest.Decode(buf)
		if err != nil {
			return nil, err
		}
		man.ETag = string(obj.ETag)
		// Auto-create the db row if missing when allowCreate is true (mode=rwc).
		// Use PutIfMatch so concurrent opens don't trample each other's MaxDbID.
		if allowCreate && man.FindActiveDBByName(dbName) == nil {
			man.MaxDbID++
			man.DBs = append(man.DBs, manifest.DB{
				DbID: man.MaxDbID, Version: 1, Name: dbName,
			})
			enc, err := man.Encode()
			if err != nil {
				return nil, err
			}
			newETag, err := b.PutIfMatch(ctx, manifest.ManifestFile,
				bytes.NewReader(enc),
				backend.PutOptions{ContentLength: int64(len(enc))},
				backend.ETag(man.ETag))
			if err != nil {
				return nil, err // PreconditionFailed propagates to outer retry
			}
			man.ETag = string(newETag)
		}
		return man, nil
	}
	if !errors.Is(err, backend.ErrNotFound) {
		return nil, err
	}
	if !allowCreate {
		return nil, fmt.Errorf("cbs: container has no manifest (open mode=rwc to create)")
	}
	man := &manifest.Manifest{
		Version:   manifest.Version,
		BlockSize: manifest.DefaultBlockSize,
		NameBytes: manifest.DefaultNameBytes,
		MaxDbID:   1,
		DBs: []manifest.DB{
			{DbID: 1, Version: 1, Name: dbName},
		},
	}
	enc, err := man.Encode()
	if err != nil {
		return nil, err
	}
	newETag, err := b.PutIfMatch(ctx, manifest.ManifestFile,
		bytes.NewReader(enc),
		backend.PutOptions{ContentLength: int64(len(enc))},
		backend.ETagAny)
	if err != nil {
		return nil, err // PreconditionFailed → outer retry GETs the manifest someone else wrote
	}
	man.ETag = string(newETag)
	// Bootstrap bcv_kv.bcv: a fresh container needs a valid empty KV
	// file so future Cleanup / OCC code can read it without ErrNotFound
	// branches everywhere.
	if err := bootstrapEmptyKV(ctx, b); err != nil {
		return nil, fmt.Errorf("cbs: bootstrap bcv_kv: %w", err)
	}
	return man, nil
}

// bootstrapEmptyKV writes an empty bcv_kv.bcv to b iff the object does not
// exist. Concurrent bootstrap is harmless: PutIfMatch with ETagAny ensures
// only one writer creates the file; the loser sees PreconditionFailed and
// treats it as "already there".
func bootstrapEmptyKV(ctx context.Context, b backend.Backend) error {
	data, err := kv.Serialize(nil)
	if err != nil {
		return err
	}
	_, err = b.PutIfMatch(ctx, manifest.KVFile, bytes.NewReader(data),
		backend.PutOptions{ContentLength: int64(len(data))},
		backend.ETagAny)
	if err == nil {
		return nil
	}
	if errors.Is(err, backend.ErrPreconditionFailed) {
		return nil // someone else won the bootstrap race
	}
	return err
}

func putManifest(ctx context.Context, b backend.Backend, m *manifest.Manifest) error {
	enc, err := m.Encode()
	if err != nil {
		return err
	}
	etag, err := b.Put(ctx, manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{ContentLength: int64(len(enc))})
	if err != nil {
		return err
	}
	m.ETag = string(etag)
	return nil
}

// initEmptyCBSDB seeds page 1 of an empty CBS db with a minimal SQLite-
// compatible header + an empty sqlite_schema leaf. Mirrors initEmptyDB but
// targets the cbs.File path.
func initEmptyCBSDB(ctx context.Context, f *cbsvfs.File) (*format.DBHeader, error) {
	const pageSize = format.DefaultPageSize
	hdr := &format.DBHeader{
		PageSize:        pageSize,
		WriteVersion:    format.FileFormatWAL,
		ReadVersion:     format.FileFormatWAL,
		ReservedPerPage: 0,
		SchemaFormat:    4,
		TextEncoding:    format.UTF8,
	}
	page := make([]byte, pageSize)
	if err := hdr.Encode(page[:format.HeaderSize]); err != nil {
		return nil, err
	}
	page[format.HeaderSize] = byte(format.LeafTable)
	ps := uint16(pageSize)
	page[format.HeaderSize+5] = byte(ps >> 8)
	page[format.HeaderSize+6] = byte(ps)
	if _, err := f.WriteAt(ctx, page, 0); err != nil {
		return nil, err
	}
	if err := f.Sync(ctx, vfs.SyncFull); err != nil {
		return nil, err
	}
	first := make([]byte, format.HeaderSize)
	if _, err := f.ReadAt(ctx, first, 0); err != nil {
		return nil, err
	}
	return format.DecodeDBHeader(first)
}

func (c *Conn) applyCBSSnapshot(ctx context.Context, mCloud *manifest.Manifest) error {
	newDB := mCloud.FindActiveDBByName(c.cbs.dbName)
	if newDB == nil {
		return fmt.Errorf("cbs: db %q removed by another writer", c.cbs.dbName)
	}
	prevSnap := c.cbs.cbsFile.CurrentSnapshot()
	dbChanged := prevSnap == nil || prevSnap.DB == nil ||
		prevSnap.DB.DbID != newDB.DbID ||
		prevSnap.DB.Version != newDB.Version ||
		!slices.EqualFunc(prevSnap.DB.BlocksOrig, newDB.BlocksOrig, func(a, b manifest.BlockID) bool { return bytes.Equal(a, b) })

	newSnap := &cbsvfs.Snapshot{
		Manifest: mCloud,
		DB:       newDB,
		Cache:    c.cbs.provider,
	}
	if err := c.cbs.cbsFile.SwapSnapshot(newSnap); err != nil {
		return err
	}
	if inv, ok := c.pager.(pager.CacheInvalidator); ok {
		inv.InvalidateCache()
	}
	if c.wpager != nil {
		c.wpager.InvalidateCache()
	}

	if c.cbs.cache != nil {
		keep := make(map[string]bool)
		for di := range mCloud.DBs {
			for _, id := range mCloud.DBs[di].BlocksOrig {
				keep[id.String()] = true
			}
		}
		c.cbs.cache.Retain(keep)
	}
	if c.cbs.kvStore != nil {
		_ = c.cbs.kvStore.Reload(ctx)
	} else if store, kvErr := kv.Open(ctx, c.cbs.backend); kvErr == nil {
		c.cbs.kvStore = store
	}
	if !dbChanged {
		return nil
	}
	if page, err := c.pager.ReadPage(ctx, 1); err == nil && len(page) >= format.HeaderSize {
		if hdr, err := format.DecodeDBHeader(page[:format.HeaderSize]); err == nil {
			c.hdr = hdr
		}
	}
	_ = c.reloadCatalog(ctx, c.pager, false)
	return nil
}

// drainWALToCBS drains every committed WAL frame onto the backing
// cbs.File, then triggers an upload + Reset of the WAL. Refreshes the
// pager / catalog after the upload so subsequent reads see the new view.
//
// Caller must hold the connection's mu.
func (c *Conn) drainWALToCBS(ctx context.Context) error {
	if c.cbs == nil || c.wal == nil {
		return nil
	}
	pages := c.wal.CommittedPages()
	if len(pages) == 0 && c.cbs.cbsFile.DirtyCount() == 0 {
		return nil
	}
	abortDrain := func(err error) error {
		c.cbs.cbsFile.DiscardDirty()
		_ = c.wal.Reset(ctx)
		if c.wpager != nil {
			c.wpager.InvalidateCache()
		}
		if errors.Is(err, upload.ErrSnapshotConflict) || errors.Is(err, vfs.ErrBusySnapshot) || errors.Is(err, backend.ErrPreconditionFailed) {
			if mCloud, _, fetchErr := upload.FetchManifest(ctx, c.cbs.backend); fetchErr == nil {
				_ = c.applyCBSSnapshot(ctx, mCloud)
			}
		}
		return err
	}
	pageSize := int(c.hdr.PageSize)
	dbPages := c.wal.CommittedSize()
	var (
		wrotePage1 bool
		page1Buf   []byte
	)
	for _, pn := range pages {
		if dbPages > 0 && uint32(pn) > dbPages {
			continue
		}
		buf, ok, err := c.wal.Read(ctx, pn)
		if err != nil {
			return abortDrain(err)
		}
		if !ok {
			continue
		}
		off := int64(pn-1) * int64(pageSize)
		if _, err := c.cbs.cbsFile.WriteAt(ctx, buf, off); err != nil {
			return abortDrain(err)
		}
		if pn == 1 {
			wrotePage1 = true
			page1Buf = append([]byte(nil), buf...)
		}
	}
	if dbPages > 0 && pageSize >= format.HeaderSize {
		if !wrotePage1 {
			page1Buf = make([]byte, pageSize)
			if _, rErr := c.cbs.cbsFile.ReadAt(ctx, page1Buf, 0); rErr != nil {
				return abortDrain(rErr)
			}
		}
		if len(page1Buf) == pageSize && binary.BigEndian.Uint32(page1Buf[28:32]) != dbPages {
			newChange := binary.BigEndian.Uint32(page1Buf[24:28]) + 1
			binary.BigEndian.PutUint32(page1Buf[24:28], newChange)
			binary.BigEndian.PutUint32(page1Buf[28:32], dbPages)
			binary.BigEndian.PutUint32(page1Buf[92:96], newChange)
			if _, wErr := c.cbs.cbsFile.WriteAt(ctx, page1Buf, 0); wErr != nil {
				return abortDrain(wErr)
			}
			c.hdr.DBSizePages = dbPages
			c.hdr.FileChangeCounter = newChange
			c.hdr.VersionValidFor = newChange
		}
	}
	if dbPages > 0 {
		wantSize := int64(dbPages) * int64(pageSize)
		if curSize, err := c.cbs.cbsFile.FileSize(ctx); err == nil && curSize > wantSize {
			if err := c.cbs.cbsFile.Truncate(ctx, wantSize); err != nil {
				return abortDrain(err)
			}
		}
	}
	if err := c.cbs.cbsFile.Sync(ctx, vfs.SyncFull); err != nil {
		return abortDrain(err)
	}
	c.cbs.lastPollAt = time.Now()
	if err := c.wal.Reset(ctx); err != nil {
		return err
	}
	if c.wpager != nil {
		c.wpager.InvalidateCache()
	}
	return nil
}

// reconcileOnOpen runs crash recovery when opening a container. If a stale
// commit-state.json sits in stateDir for dbName, it inspects the cloud
// manifest and either:
//
//   - case A/B (commit landed): delete the state file and proceed.
//   - case C/D (commit aborted): best-effort delete stray blocks, then
//     delete the state file.
//   - case Unknown (manifestPutStarted=true): conservatively treat as
//     aborted.
//
// Failures are tolerated up to the policy point; only filesystem errors
// propagate.
func reconcileOnOpen(ctx context.Context, b backend.Backend, stateDir, dbName string) error {
	res, err := state.Reconcile(ctx, b, stateDir, dbName)
	if err != nil {
		return err
	}
	if res.Outcome == state.OutcomeNoState {
		return nil
	}

	switch res.Outcome {
	case state.OutcomeCommitLanded:
		// Caller's manifest GET in loadOrInitManifest will pick up
		// the post-commit etag automatically; nothing else to fix.
	case state.OutcomeCommitAborted, state.OutcomeUnknown:
		// best-effort stray cleanup using the cloud manifest as
		// reference. Errors are swallowed -- the periodic cleanup
		// process will pick up anything missed.
		_ = state.CleanupStrayBlocks(ctx, b, res.State, res.CloudManifest)
	}

	tr, err := state.NewTracker(stateDir, dbName)
	if err != nil {
		return err
	}
	defer tr.Close()
	return tr.Done(ctx)
}

// reloadIfStale forces an immediate manifest check against the backend.
// Caller must hold c.mu.
func (c *Conn) reloadIfStale(ctx context.Context) error {
	return c.reloadIfStaleOpts(ctx, true)
}

// reloadIfStaleOpts conditionally checks manifest.bcv using GetIfNoneMatch
// (304 fast path) and swaps in the new view if changed. Implicit SQL-boundary
// calls pass force=false to respect pollInterval; explicit PRAGMA bcv_poll /
// Poll() calls pass force=true.
//
// Clean writable connections (no open tx, zero local WAL frames, zero dirty
// cbsFile blocks) also refresh here so pooled writers start from the latest
// cloud snapshot instead of forcing avoidable OCC rebases.
//
// Caller must hold c.mu.
func (c *Conn) reloadIfStaleOpts(ctx context.Context, force bool) error {
	if c.cbs == nil || c.cbs.backend == nil {
		return nil
	}
	if c.openTx != nil || c.stmtTx != nil {
		return nil
	}
	if c.wpager != nil {
		if (c.wal != nil && c.wal.MxFrame() > 0) || c.cbs.cbsFile.DirtyCount() > 0 {
			return nil
		}
	}
	if !force && c.cbs.pollInterval > 0 && !c.cbs.lastPollAt.IsZero() && time.Since(c.cbs.lastPollAt) < c.cbs.pollInterval {
		return nil
	}
	cur := c.cbs.cbsFile.CurrentSnapshot()
	if cur == nil {
		return nil
	}
	mCloud, _, changed, err := upload.FetchManifestIfChanged(ctx, c.cbs.backend, cur.Manifest.ETag)
	if err != nil {
		if force {
			return err
		}
		return nil // stale-tolerant on implicit SQL boundaries
	}
	c.cbs.lastPollAt = time.Now()
	if !changed {
		return nil
	}
	return c.applyCBSSnapshot(ctx, mCloud)
}
