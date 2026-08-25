// Package driver implements database/sql/driver for the "sqlite" driver.
//
// DSN routing:
//
//	s3://key:secret@region.host/bucket?db=app.db             → CBS S3 backend
//	s3:///path/to/container?db=app.db&mode=rw                 → CBS FS backend
//	tcb://user:password@endpoint/bucket/db[/prefix] → CloudBase
//	gcs://bucket/prefix?db=app.db&access_token=...              → GCS backend
//	azure://account/container/prefix?db=app.db&account_key=...  → Azure backend
//	/path/to/file.db                                          → local SQLite file
//	:memory:                                                  → in-memory database
//	/path/to/file.db?mode=rw                                  → local SQLite (rw)
//
// For CBS backends (s3:// prefix), the driver runs the full container
// protocol with manifest.bcv, block-level storage, and OCC commit/retry.
// For local SQLite paths, it opens the file directly via the OS VFS.
package driver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	sqlparser "github.com/eslizn/cbs/sql/parser"
	"github.com/eslizn/cbs/vfs"
	"github.com/eslizn/cbs/vfs/membuf"
	"github.com/eslizn/cbs/vfs/os"
	"github.com/eslizn/cbs/vtab"
)

// Sentinel errors.
var (
	ErrUnsupported = errors.New("cbs: unsupported feature or statement type")
	ErrInvalidDSN  = errors.New("cbs: invalid DSN")
	ErrConnClosed  = errors.New("cbs: connection closed")
)

// Register attaches the driver to database/sql under name.
func Register(name string) {
	sql.Register(name, &Driver{})
}

// Driver implements driver.Driver and driver.DriverContext.
type Driver struct{}

// Compile-time assertions.
var (
	_ driver.Driver        = (*Driver)(nil)
	_ driver.DriverContext = (*Driver)(nil)
)

func (d *Driver) Open(name string) (conn driver.Conn, err error) {
	defer func() { err = resultError("open", err) }()
	c, err := newConnector(name)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

func (d *Driver) OpenConnector(name string) (connector driver.Connector, err error) {
	defer func() { err = resultError("open connector", err) }()
	return newConnector(name)
}

// Connector is a parsed DSN ready to mint Conns.
type Connector struct {
	dsn *DSN
}

func (c *Connector) Driver() driver.Driver { return &Driver{} }

func (c *Connector) Connect(ctx context.Context) (conn driver.Conn, err error) {
	defer func() { err = resultError("connect", err) }()
	return openConn(ctx, c.dsn)
}

// DSN is a parsed connection string.
type DSN struct {
	IsCBS bool // true when the DSN uses a CBS object-storage scheme

	Path string // CBS: container directory or S3 bucket prefix; local: file path
	DB   string // the dbname inside the manifest (CBS only)
	Mode string // "rw" (default) | "ro"; "rwc" is accepted as SQLite-compatible rw/create

	// S3-only.
	Bucket          string
	Region          string
	Endpoint        string
	UsePathStyle    bool
	KeyPrefix       string
	AWSAccessKeyID  string
	AWSSecretKey    string
	AWSSessionToken string

	// CloudBase-only.
	CloudBaseEnvID       string
	CloudBaseBucketID    string
	CloudBaseAccessToken string
	CloudBaseSecretID    string
	CloudBaseSecretKey   string
	CloudBaseEndpoint    string
	GCSBucket            string
	GCSAccessToken       string
	AzureAccountName     string
	AzureAccountKey      string
	AzureContainer       string

	// CacheDir holds the local commit-state.json + WAL. Defaults to a
	// derived path when empty.
	CacheDir string

	// DaemonDir enables the official read-only daemon path. It points at the
	// daemon's shared cache directory containing portnumber.bcv and
	// cachefile.bcv. Daemon connections never create a local WAL or upload.
	DaemonDir    string
	DaemonAlias  string
	DaemonAuth   string
	DaemonSecure bool

	// Memory indicates whether this DSN should use an in-memory VFS
	// instead of real filesystem I/O. Set by parseLocalDSN for :memory:.
	Memory bool
}

// ParseDSN parses a connection string. s3:// and tcb:// are CBS
// containers; other values are local SQLite paths.
//
//	s3://key:secret@region.host/bucket?db=app.db          → CBS S3
//	s3:///path/to/container?db=app.db&mode=rw              → CBS FS
//	tcb://user:password@endpoint/bucket/db → CloudBase
//	gcs://bucket?db=app.db&access_token=...                 → GCS
//	azure://account/container?db=app.db&account_key=...    → Azure
//	/path/to/file.db                                       → local SQLite
//	:memory:                                               → in-memory
func ParseDSN(s string) (*DSN, error) {
	if strings.HasPrefix(s, "tcb://") {
		return parseCloudBaseDSN(s)
	}
	if strings.HasPrefix(s, "gcs://") {
		return parseGCSDSN(s)
	}
	if strings.HasPrefix(s, "azure://") {
		return parseAzureDSN(s)
	}
	if strings.HasPrefix(s, "s3://") {
		return parseCBSDSN(s)
	}
	if strings.Contains(s, "://") {
		return nil, fmt.Errorf("%w: unsupported storage scheme", ErrInvalidDSN)
	}
	return parseLocalDSN(s)
}

func parseGCSDSN(s string) (*DSN, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDSN, err)
	}
	q := u.Query()
	d := &DSN{IsCBS: true, DB: q.Get("db"), Mode: q.Get("mode"), GCSBucket: u.Host, GCSAccessToken: q.Get("access_token"), CacheDir: q.Get("cache_dir")}
	if d.Mode == "" {
		d.Mode = "rw"
	} else if d.Mode == "rwc" {
		d.Mode = "rw"
	}
	if err := validateMode(d.Mode); err != nil {
		return nil, err
	}
	d.KeyPrefix = strings.Trim(strings.TrimPrefix(u.Path, "/"), "/")
	if d.GCSBucket == "" || d.DB == "" || d.GCSAccessToken == "" {
		return nil, fmt.Errorf("%w: gcs DSN requires bucket, db and access_token", ErrInvalidDSN)
	}
	return d, nil
}

func parseAzureDSN(s string) (*DSN, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDSN, err)
	}
	q := u.Query()
	d := &DSN{IsCBS: true, DB: q.Get("db"), Mode: q.Get("mode"), AzureAccountName: u.Host, AzureAccountKey: q.Get("account_key"), CacheDir: q.Get("cache_dir")}
	if d.Mode == "" {
		d.Mode = "rw"
	} else if d.Mode == "rwc" {
		d.Mode = "rw"
	}
	if err := validateMode(d.Mode); err != nil {
		return nil, err
	}
	d.AzureContainer, d.KeyPrefix = splitPathFirstSegment(u.Path)
	if d.AzureAccountName == "" || d.AzureContainer == "" || d.DB == "" || d.AzureAccountKey == "" {
		return nil, fmt.Errorf("%w: azure DSN requires account, container, db and account_key", ErrInvalidDSN)
	}
	return d, nil
}

// parseCloudBaseDSN handles:
// tcb://[secret-id:secret-key@]<endpoint>/<bucket-id>/<db>[/<key-prefix>]
func parseCloudBaseDSN(s string) (*DSN, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDSN, err)
	}
	q := u.Query()
	d := &DSN{IsCBS: true, Mode: q.Get("mode")}
	if d.Mode == "" {
		d.Mode = "rw"
	} else if d.Mode == "rwc" {
		d.Mode = "rw"
	}
	if err := validateMode(d.Mode); err != nil {
		return nil, err
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%w: tcb DSN requires endpoint", ErrInvalidDSN)
	}
	parts := splitPathSegments(u.Path)
	legacyPath := false
	if q.Get("env_id") == "" && len(parts) >= 1 && bucketEnvID(u.Hostname()) != "" {
		// Short form: tcb://<bucket-id>/<db>[/<prefix>]. The bucket embeds
		// the environment ID, so the default gateway can be derived.
		d.CloudBaseBucketID, d.DB = u.Hostname(), parts[0]
		if len(parts) > 1 {
			d.KeyPrefix = strings.Join(parts[1:], "/")
		}
		d.CloudBaseEnvID = bucketEnvID(d.CloudBaseBucketID)
		d.CloudBaseEndpoint = "https://" + d.CloudBaseEnvID + ".api.tcloudbasegateway.com"
	} else if q.Get("env_id") == "" && len(parts) >= 2 {
		d.CloudBaseBucketID, d.DB = parts[0], parts[1]
		if len(parts) > 2 {
			d.KeyPrefix = strings.Join(parts[2:], "/")
		}
	} else {
		// Keep accepting the original query-based shape for compatibility.
		legacyPath = true
		d.CloudBaseEnvID = q.Get("env_id")
		d.DB = q.Get("db")
		d.CloudBaseBucketID, d.KeyPrefix = splitPathFirstSegment(u.Path)
	}
	if d.CloudBaseEndpoint == "" {
		d.CloudBaseEndpoint = "https://" + u.Host
	}
	if u.User != nil {
		user := u.User.Username()
		password, hasPassword := u.User.Password()
		if !hasPassword || password == "" {
			return nil, fmt.Errorf("%w: tcb URI userinfo requires a password/token", ErrInvalidDSN)
		}
		if user == "" {
			d.CloudBaseAccessToken = password
		} else {
			d.CloudBaseSecretID, d.CloudBaseSecretKey = user, password
		}
	}
	// The default gateway embeds EnvID in its hostname. A bare host without
	// env_id remains accepted as the compact tcb://<env-id>/... form.
	if legacyPath && d.CloudBaseEnvID == "" {
		const suffix = ".api.tcloudbasegateway.com"
		if strings.HasSuffix(u.Hostname(), suffix) {
			d.CloudBaseEnvID = strings.TrimSuffix(u.Hostname(), suffix)
		} else if !strings.Contains(u.Hostname(), ".") {
			d.CloudBaseEnvID = u.Hostname()
			d.CloudBaseEndpoint = ""
		}
	}
	if endpoint := q.Get("endpoint"); endpoint != "" {
		d.CloudBaseEndpoint = endpoint
	}
	if d.CloudBaseBucketID == "" || d.DB == "" {
		return nil, fmt.Errorf("%w: tcb DSN requires /bucket/db path", ErrInvalidDSN)
	}
	if d.CloudBaseEnvID == "" {
		d.CloudBaseEnvID = bucketEnvID(d.CloudBaseBucketID)
	}
	if d.CloudBaseAccessToken == "" {
		d.CloudBaseAccessToken = q.Get("access_token")
	}
	if d.CloudBaseAccessToken == "" && (d.CloudBaseSecretID == "" || d.CloudBaseSecretKey == "") {
		return nil, fmt.Errorf("%w: tcb DSN requires token or SecretID/SecretKey", ErrInvalidDSN)
	}
	d.CacheDir = q.Get("cache_dir")
	d.AWSSessionToken = q.Get("session_token")
	return d, nil
}

// parseCBSDSN handles s3://... URLs (CBS container protocol).
func parseCBSDSN(s string) (*DSN, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDSN, err)
	}
	q := u.Query()
	d := &DSN{IsCBS: true, DB: q.Get("db")}
	d.Mode = q.Get("mode")
	if d.Mode == "" {
		if q.Get("daemon") != "" {
			d.Mode = "ro"
		} else {
			d.Mode = "rw"
		}
	} else if d.Mode == "rwc" {
		d.Mode = "rw"
	}
	return parseNewDSN(d, u, q)
}

// parseLocalDSN handles plain file paths and :memory:.
func parseLocalDSN(s string) (*DSN, error) {
	path := s
	mode := "rw"
	if idx := strings.IndexByte(s, '?'); idx >= 0 {
		path = s[:idx]
		for _, kv := range strings.Split(s[idx+1:], "&") {
			switch kv {
			case "mode=rw", "mode=rwc":
				mode = "rw"
			case "mode=ro":
				mode = "ro"
			case "":
				// ignore empty segments (e.g. trailing &)
			default:
				if strings.HasPrefix(kv, "mode=") {
					return nil, fmt.Errorf("%w: unknown mode %q (want ro/rw/rwc)", ErrInvalidDSN, kv[len("mode="):])
				}
			}
		}
	}
	if path == ":memory:" {
		return &DSN{Path: ":memory:", Mode: "rw", Memory: true}, nil
	}
	if err := validateMode(mode); err != nil {
		return nil, err
	}
	return &DSN{Path: path, Mode: mode}, nil
}

// parseNewDSN infers the backend from the URI structure:
//   - no host → fs (container directory + db= param)
//   - host present → s3 (bucket from first path segment)
func parseNewDSN(d *DSN, u *url.URL, q url.Values) (*DSN, error) {
	if err := validateMode(d.Mode); err != nil {
		return nil, err
	}
	if u.Host != "" {
		return parseNewS3(d, u, q)
	}
	// No host: fs backend.
	if u.Path == "" || u.Path == "/" {
		return nil, fmt.Errorf("%w: path required", ErrInvalidDSN)
	}
	if d.DB == "" {
		return nil, fmt.Errorf("%w: fs backend requires db=<dbname>", ErrInvalidDSN)
	}
	d.Path = normalizeCBSFSPath(u.Path)
	if err := parseDaemonOptions(d, q); err != nil {
		return nil, err
	}
	return d, nil
}

func parseDaemonOptions(d *DSN, q url.Values) error {
	d.DaemonDir = q.Get("daemon")
	if d.DaemonDir == "" {
		return nil
	}
	if d.Mode != "ro" {
		return fmt.Errorf("%w: daemon mode requires mode=ro", ErrInvalidDSN)
	}
	d.DaemonAlias = q.Get("alias")
	d.DaemonAuth = q.Get("auth")
	d.DaemonSecure = q.Get("secure") == "1" || strings.EqualFold(q.Get("secure"), "true")
	return nil
}

// normalizeCBSFSPath converts the fs-backend path from the s3:// URL into a
// filesystem path. On Windows, url.Parse keeps the leading slash of
// s3:///C:/dir, which the OS cannot open; strip it when the remainder is a
// drive-letter path.
func normalizeCBSFSPath(p string) string {
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && isDriveLetter(p[1]) && p[2] == ':' {
		return p[1:]
	}
	return p
}

func isDriveLetter(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// parseNewS3 handles the S3 URI format:
//
//	s3://key:secret@s3.region.amazonaws.com/bucket?db=app.db
//	s3://key:secret@s3.region.amazonaws.com/bucket/prefix?db=app.db
func parseNewS3(d *DSN, u *url.URL, q url.Values) (*DSN, error) {
	// S3 backend inferred from host
	d.Endpoint = u.Host
	d.Bucket, d.KeyPrefix = splitPathFirstSegment(u.Path)
	if d.Bucket == "" {
		return nil, fmt.Errorf("%w: s3 DSN requires bucket in path", ErrInvalidDSN)
	}
	d.Region = inferRegion(u.Host, q)
	d.UsePathStyle = q.Get("path_style") == "1"
	if u.User != nil {
		d.AWSAccessKeyID = u.User.Username()
		if pw, ok := u.User.Password(); ok {
			d.AWSSecretKey = pw
		}
	}
	d.CacheDir = q.Get("cache_dir")
	if err := parseDaemonOptions(d, q); err != nil {
		return nil, err
	}
	if d.DB == "" {
		return nil, fmt.Errorf("%w: s3 requires db=<dbname>", ErrInvalidDSN)
	}
	return d, nil
}

// splitPathFirstSegment splits a URL path into (first, remainder).
//
//	"/bucket/prefix/a" → ("bucket", "prefix/a")
//	"/bucket"          → ("bucket", "")
func splitPathFirstSegment(p string) (first, rest string) {
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return "", ""
	}
	if idx := strings.IndexByte(p, '/'); idx >= 0 {
		return p[:idx], p[idx+1:]
	}
	return p, ""
}

func splitPathSegments(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	parts := strings.Split(p, "/")
	for i := range parts {
		if parts[i] == "" {
			return nil
		}
	}
	return parts
}

// bucketEnvID extracts the environment portion from a CloudBase bucket ID:
// <numeric-prefix>-<env-id>-<numeric-suffix>.
func bucketEnvID(bucket string) string {
	first := strings.IndexByte(bucket, '-')
	last := strings.LastIndexByte(bucket, '-')
	if first <= 0 || last <= first || last == len(bucket)-1 || !allDigits(bucket[:first]) || !allDigits(bucket[last+1:]) {
		return ""
	}
	return bucket[first+1 : last]
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// inferRegion extracts the AWS region from an S3 hostname or falls back to the
// region query parameter.
//
//	s3.us-east-1.amazonaws.com → "us-east-1"
//	minio.local:9000           → "" (let SDK auto-detect)
func inferRegion(host string, q url.Values) string {
	if r := q.Get("region"); r != "" {
		return r
	}
	// s3.<region>.amazonaws.com
	host = strings.TrimSuffix(host, ".")
	parts := strings.SplitN(host, ".", 3)
	if len(parts) == 3 && parts[0] == "s3" && strings.Contains(parts[2], "amazonaws") {
		return parts[1]
	}
	return ""
}

func validateMode(mode string) error {
	switch mode {
	case "ro", "rw":
		return nil
	}
	return fmt.Errorf("%w: unknown mode %q (want ro/rw/rwc)", ErrInvalidDSN, mode)
}

func newConnector(s string) (*Connector, error) {
	d, err := ParseDSN(s)
	if err != nil {
		return nil, err
	}
	return &Connector{dsn: d}, nil
}

// ---- Conn ---------------------------------------------------------------

// Conn is a single cbs connection.
type Conn struct {
	mu                   sync.Mutex
	pager                pager.Pager
	wpager               *pager.WriteablePager // non-nil when mode=rw
	wal                  *wal.File             // non-nil when mode=rw
	catalog              *analyzer.Catalog
	hdr                  *format.DBHeader
	closer               func()
	closed               bool
	runtime              *exec.Runtime
	dataVersionOwnFrames int64
	// databasePath is the SQLite-visible filename for the main schema. It is
	// empty for in-memory and CBS-backed databases, matching SQLite's
	// database_list contract for non-file databases.
	databasePath string

	// pristine is true while the database file was created by this
	// connection's open and nothing has committed yet — the window in
	// which SQLite's PRAGMA auto_vacuum can still take effect (SQLite
	// defers header creation until the first write; CBS writes it at
	// open).
	pristine         bool
	suppressTriggers bool // VACUUM rebuild: copy rows without firing triggers

	// schemaVersion is bumped every time catalog is replaced (via
	// reloadIfStale or after a schema-changing DDL commit). Prepared
	// statements capture the current version and auto-reprepare on exec
	// if it has changed — matching sqlite3_prepare_v2 schema_cookie.
	schemaVersion uint64

	// cbs is non-nil when the conn was opened against a CBS container
	// (fs or s3 backend). It owns the cloud-side state (backend, cache,
	// uploader) and the cbsvfs.File that sits under the pager. After every
	// successful write tx, the conn drains committed WAL frames to the
	// CBS file so the next pager commit can upload them.
	cbs             *cbsState
	openTx          *pager.Tx // explicit transaction; nil when not in a BEGIN block
	stmtTx          *pager.Tx // current statement's write tx (set inside withTx)
	savepoints      []string
	savepointOwnsTx bool

	// vtabStore is the ShadowStore injected into persistent virtual-table
	// modules (RTree, later FTS5). It joins the statement transaction so
	// shadow-table writes are atomic with the statement.
	vtabStore  vtab.ShadowStore
	management vtab.ManagementSource
	clientName string

	// attached databases keyed by attached name (lowercase).
	attached map[string]*attachedDB
	// attachOrder records the ATTACH order of attached names, mirroring
	// SQLite's database_list sequence numbering.
	attachOrder []string
}

func (c *Conn) dataVersion(ctx context.Context) (int64, error) {
	raw, err := c.pager.DataVersion(ctx)
	if err != nil {
		return 0, err
	}
	value := raw - c.dataVersionOwnFrames
	if value < 0 {
		value = 0
	}
	return value, nil
}

func (c *Conn) recordOwnCommit(ctx context.Context, before int64) {
	after, err := c.pager.DataVersion(ctx)
	if err == nil && after > before {
		c.dataVersionOwnFrames += after - before
	}
}

// attachedDB holds the pager and catalog for an ATTACHed database.
type attachedDB struct {
	pager   pager.Pager
	catalog *analyzer.Catalog
	hdr     *format.DBHeader
	closer  func()
	path    string
	name    string // attached name as typed (database_list reports it verbatim)
}

var (
	_ driver.Conn               = (*Conn)(nil)
	_ driver.ConnPrepareContext = (*Conn)(nil)
	_ driver.QueryerContext     = (*Conn)(nil)
	_ driver.ExecerContext      = (*Conn)(nil)
	_ driver.Pinger             = (*Conn)(nil)
	_ driver.ConnBeginTx        = (*Conn)(nil)
)

func openConn(ctx context.Context, d *DSN) (*Conn, error) {
	if !d.IsCBS {
		if d.Memory {
			return OpenMemory(ctx)
		}
		mode := d.Mode
		if mode == "" {
			mode = "rw"
		}
		return OpenLocalFile(ctx, d.Path, mode)
	}
	if d.CloudBaseBucketID != "" {
		return openCBSCloudBase(ctx, d)
	}
	if d.GCSBucket != "" {
		return openCBSGCS(ctx, d)
	}
	if d.AzureContainer != "" {
		return openCBSAzure(ctx, d)
	}
	if d.Bucket != "" {
		return openCBSS3(ctx, d)
	}
	return openCBSFs(ctx, d)
}

// OpenLocalFile opens a local SQLite database file directly, without the
// CBS container protocol. Used by the sqlite3 driver. The path is the
// absolute filesystem path; mode should be "rw" or "ro".
func OpenLocalFile(ctx context.Context, path, mode string) (*Conn, error) {
	v := osvfs.New("")
	flags := vfs.OpenReadOnly
	if mode == "rw" {
		flags = vfs.OpenReadWrite | vfs.OpenCreate
	}
	f, err := v.Open(ctx, path, flags)
	if err != nil {
		return nil, err
	}
	pristine := mode == "rw"
	first := make([]byte, format.HeaderSize)
	n, err := f.ReadAt(ctx, first, 0)
	if err != nil && mode != "rw" {
		_ = f.Close()
		return nil, err
	}
	var hdr *format.DBHeader
	if mode == "rw" && (err != nil || n < format.HeaderSize) {
		hdr, err = initEmptyDB(ctx, f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
	} else {
		hdr, err = format.DecodeDBHeader(first)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if mode == "rw" {
			// A header already existed on disk: the database is not
			// fresh, so PRAGMA auto_vacuum can no longer take effect.
			pristine = false
		}
	}

	c := &Conn{hdr: hdr, runtime: exec.NewRuntime(), databasePath: path, pristine: pristine}
	if mode == "rw" {
		walPath := path + "-wal"
		wf, err := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		w, err := wal.Open(ctx, wf, int(hdr.PageSize))
		if err != nil {
			_ = wf.Close()
			_ = f.Close()
			return nil, err
		}
		wp, err := pager.NewWithWAL(f, int(hdr.PageSize), int(hdr.ReservedPerPage),
			pager.WriteOpts{WAL: w})
		if err != nil {
			_ = w.Close()
			_ = wf.Close()
			_ = f.Close()
			return nil, err
		}
		c.pager = wp
		c.wpager = wp
		c.wal = w
		c.closer = func() {
			_ = wp.Close(context.Background())
			_ = w.Close()
			_ = wf.Close()
		}
	} else {
		// Read-only: discover a -wal file if one exists so reads observe
		// committed frames written by other processes (live refresh).
		walPath := path + "-wal"
		opened := false
		if exists, err := v.Exists(ctx, walPath); err == nil && exists {
			if wf, err := v.Open(ctx, walPath, vfs.OpenReadOnly); err == nil {
				if w, err := wal.Open(ctx, wf, int(hdr.PageSize)); err == nil {
					if wp, err := pager.NewWithWAL(f, int(hdr.PageSize), int(hdr.ReservedPerPage),
						pager.WriteOpts{WAL: w}); err == nil {
						c.pager = wp
						c.closer = func() {
							_ = wp.Close(context.Background())
							_ = w.Close()
							_ = wf.Close()
						}
						opened = true
					} else {
						_ = w.Close()
						_ = wf.Close()
					}
				} else {
					_ = wf.Close()
				}
			}
		}
		if !opened {
			pgr, err := pager.New(f, hdr)
			if err != nil {
				_ = f.Close()
				return nil, err
			}
			c.pager = pgr
			c.closer = func() { _ = pgr.Close(context.Background()) }
		}
	}

	cat, err := loadCatalog(ctx, c.pager, hdr, c.vtabShadowStore())
	if err != nil {
		c.closer()
		return nil, err
	}
	c.catalog = cat
	return c, nil
}

// OpenMemory creates an in-memory database backed entirely by membuf.File
// buffers — no disk I/O, no temp files, no CBS container protocol. Used for
// the :memory: DSN.
//
// Uses DirectWrite mode: dirty pages are written straight to the membuf
// on commit, bypassing WAL framing, checksums, and commit markers. Since
// the database is ephemeral (process-scoped), crash recovery is irrelevant.
func OpenMemory(ctx context.Context) (*Conn, error) {
	// Main database file in memory, pre-sized to one page.
	mf := membuf.NewRW(format.DefaultPageSize)

	hdr, err := initEmptyDB(ctx, mf)
	if err != nil {
		_ = mf.Close()
		return nil, err
	}

	wp, err := pager.NewWithWAL(mf, int(hdr.PageSize), int(hdr.ReservedPerPage),
		pager.WriteOpts{DirectWrite: true})
	if err != nil {
		_ = mf.Close()
		return nil, err
	}

	c := &Conn{
		hdr:     hdr,
		pager:   wp,
		wpager:  wp,
		runtime: exec.NewRuntime(),
		closer: func() {
			_ = wp.Close(context.Background())
			_ = mf.Close()
		},
	}

	cat, err := loadCatalog(ctx, c.pager, hdr, c.vtabShadowStore())
	if err != nil {
		c.closer()
		return nil, err
	}
	c.catalog = cat
	return c, nil
}

// initEmptyDB writes the minimal SQLite-compatible db header + a single
// empty LeafTable root at page 1, suitable as sqlite_schema. Used when a
// rw-mode connection opens a brand-new file.
func initEmptyDB(ctx context.Context, f vfs.File) (*format.DBHeader, error) {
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
	// Initialise sqlite_schema (page 1) as empty leaf b-tree, header at
	// offset 100.
	{
		raw := page
		// Mimic NewLeafPage with header offset 100.
		raw[format.HeaderSize] = byte(format.LeafTable)
		// CellContentStart = pageSize → encoded as 0x10 0x00 in BE u16.
		ps := uint16(pageSize)
		raw[format.HeaderSize+5] = byte(ps >> 8)
		raw[format.HeaderSize+6] = byte(ps)
	}
	if _, err := f.WriteAt(ctx, page, 0); err != nil {
		return nil, err
	}
	if err := f.Sync(ctx, vfs.SyncFull); err != nil {
		return nil, err
	}
	return hdr, nil
}

// vtabShadowStore returns the connection's ShadowStore, creating it on
// first use. The store reflects the current statement/transaction state
// (see connVtabStore).
func (c *Conn) vtabShadowStore() vtab.ShadowStore {
	if c.vtabStore == nil {
		c.vtabStore = connVtabStore{c: c}
	}
	return c.vtabStore
}

// connVtabStore adapts a Conn to vtab.ShadowStore.
type connVtabStore struct{ c *Conn }

// ReadHandle returns a pager facade that includes dirty (uncommitted)
// pages of the current statement or explicit transaction.
func (st connVtabStore) ReadHandle() pager.Pager {
	if st.c.stmtTx != nil {
		return st.c.stmtTx.AsReader()
	}
	if st.c.openTx != nil {
		return st.c.openTx.AsReader()
	}
	return st.c.pager
}

// ShadowRoot returns the btree root page of a shadow table.
func (st connVtabStore) ShadowRoot(name string) (int64, bool) {
	tbl := st.c.catalog.Lookup(name)
	if tbl == nil || tbl.Virtual {
		return 0, false
	}
	return int64(tbl.RootPage), true
}

// WithTx runs fn inside a write transaction. During statement execution
// the statement transaction is reused (so shadow writes are atomic with
// the statement); inside an explicit transaction its transaction is used;
// otherwise a dedicated transaction is started and committed.
func (st connVtabStore) WithTx(ctx context.Context, fn func(ctx context.Context, tx *pager.Tx) error) error {
	if st.c.stmtTx != nil {
		return fn(ctx, st.c.stmtTx)
	}
	if st.c.openTx != nil {
		return fn(ctx, st.c.openTx)
	}
	if st.c.wpager == nil {
		return errors.New("cbs: connection is read-only (mode=ro); reopen with mode=rw")
	}
	tx, err := st.c.wpager.Begin(ctx, pager.TxWrite)
	if err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit(ctx)
}

// vtabHiddenColumns exposes a virtual table's hidden columns (FTS5: the
// table-name cursor-id column and rank) to the analyzer so they resolve
// in queries while staying out of SELECT * and DML column lists.
func vtabHiddenColumns(tbl interface{}) []analyzer.Column {
	hc, ok := tbl.(vtab.HiddenColumner)
	if !ok {
		return nil
	}
	names := hc.HiddenColumns()
	if len(names) == 0 {
		return nil
	}
	cols := make([]analyzer.Column, len(names))
	for i, name := range names {
		aff := analyzer.AffinityInteger
		if strings.EqualFold(name, "rank") {
			aff = analyzer.AffinityReal
		}
		cols[i] = analyzer.Column{Name: name, Affinity: aff}
	}
	return cols
}

func loadCatalog(ctx context.Context, pgr pager.Pager, hdr *format.DBHeader, store vtab.ShadowStore) (*analyzer.Catalog, error) {
	encoding := hdr.TextEncoding
	if encoding == 0 {
		encoding = format.UTF8
	}
	fetch := func(pgno uint32) ([]byte, error) {
		return pgr.ReadPage(ctx, pager.PageNo(pgno))
	}
	entries, err := format.LoadSchema(fetch, encoding, hdr.PageSize, uint32(hdr.ReservedPerPage))
	if err != nil {
		return nil, err
	}
	cat := analyzer.NewCatalog()
	// First pass: tables. Indexes need the table to be in the catalog
	// before they can resolve column names.
	for _, e := range entries {
		if e.Type != "table" {
			continue
		}
		// Virtual tables: recreate the module instance from the stored
		// CREATE VIRTUAL TABLE statement.
		if vt, vmod, vcols, ok := loadVirtualTable(e.SQL); ok {
			if st, ok := vt.(vtab.Storer); ok && store != nil {
				st.SetStore(store)
			}
			cat.AddTable(&analyzer.Table{
				Name:          e.Name,
				SQL:           e.SQL,
				Columns:       vcols,
				HiddenColumns: vtabHiddenColumns(vt),
				Virtual:       true,
				VirtualTbl:    vt,
				VirtualMod:    vmod,
			})
			continue
		}
		cols, constraints, create := parseTableSchema(e.SQL)
		if len(cols) == 0 {
			continue
		}
		table := &analyzer.Table{
			Name: e.Name, SQL: e.SQL,
			Columns:     cols,
			RootPage:    e.RootPage,
			Constraints: constraints,
		}
		for _, column := range cols {
			if column.AutoIncrement {
				table.AutoIncrement = true
				break
			}
		}
		if create != nil {
			table.WithoutRowID = create.WithoutRowid
			table.Strict = create.Strict
		}
		cat.AddTable(table)
	}
	// Second pass: indexes. Constraint indexes have NULL SQL, so rebuild their
	// key programs from the CREATE TABLE metadata before explicit indexes.
	for _, e := range entries {
		if e.Type != "index" || e.SQL != "" {
			continue
		}
		t := cat.Lookup(e.TableName)
		if t == nil {
			continue
		}
		for ordinal, spec := range catalogAutoIndexSpecs(t) {
			if e.Name != fmt.Sprintf("sqlite_autoindex_%s_%d", t.Name, ordinal+1) {
				continue
			}
			cat.AttachIndex(&analyzer.Index{
				Name: e.Name, Table: t.Name, Columns: spec.columns, RootPage: e.RootPage,
				Unique: true, PrimaryKey: spec.primaryKey, Origin: spec.origin,
				Conflict: spec.conflict, Keys: spec.keys,
			})
			break
		}
	}
	for _, e := range entries {
		if e.Type != "index" {
			continue
		}
		if e.SQL == "" {
			continue
		}
		statements, err := sqlparser.Parse(e.SQL)
		if err != nil || len(statements) != 1 {
			continue
		}
		createIndex, ok := statements[0].(*ast.CreateIndexStmt)
		if !ok || len(createIndex.Keys) == 0 {
			continue
		}
		t := cat.Lookup(createIndex.Table)
		if t == nil {
			continue
		}
		// Resolve key terms → ordinals (-2 for expression keys, matching
		// SQLite's index_xinfo cid for expressions).
		colOrdinals := make([]int, 0, len(createIndex.Keys))
		ok = true
		for _, key := range createIndex.Keys {
			if key.Column == "" {
				colOrdinals = append(colOrdinals, -2)
				continue
			}
			idx := -1
			for i, c := range t.Columns {
				if equalFold(c.Name, key.Column) {
					idx = i
					break
				}
			}
			if idx < 0 {
				ok = false
				break
			}
			colOrdinals = append(colOrdinals, idx)
		}
		if !ok {
			continue
		}
		cat.AttachIndex(&analyzer.Index{
			Name:     createIndex.Name,
			Table:    createIndex.Table,
			Columns:  colOrdinals,
			RootPage: e.RootPage,
			Unique:   createIndex.Unique,
			Origin:   "c",
			Keys:     createIndex.Keys, Where: createIndex.Where, SQL: e.SQL,
		})
	}
	// Third pass: views. Parse each view's SQL to extract the SELECT AST.
	for _, e := range entries {
		if e.Type != "view" {
			continue
		}
		stmts, err := sqlparser.Parse(e.SQL)
		if err != nil || len(stmts) != 1 {
			continue
		}
		createView, ok := stmts[0].(*ast.CreateViewStmt)
		if !ok {
			continue
		}
		columns := append([]string(nil), createView.Columns...)
		// A view without an explicit column-name list inherits the names of
		// its SELECT output. Derive them while loading the catalog so schema
		// introspection does not depend on whether the connection was reopened.
		if len(columns) == 0 {
			if analyzed, analyzeErr := analyzer.AnalyzeQuery(createView.Query, cat); analyzeErr == nil {
				columns = append(columns, analyzed.OutputNames...)
			}
		}
		cat.AddView(&analyzer.View{
			Name: e.Name, Columns: columns, SQL: e.SQL, Stmt: createView.Query,
		})
	}
	// Fourth pass: triggers.
	for _, e := range entries {
		if e.Type != "trigger" {
			continue
		}
		stmts, err := sqlparser.Parse(e.SQL)
		if err != nil || len(stmts) != 1 {
			continue
		}
		ct, ok := stmts[0].(*ast.CreateTriggerStmt)
		if !ok {
			continue
		}
		cat.AddTrigger(&analyzer.TriggerInfo{
			Name:  e.Name,
			Table: e.TableName,
			SQL:   e.SQL,
			Stmt:  ct,
		})
	}
	// Register sqlite_schema itself as a queryable table. Its data lives in
	// the B-tree rooted at page 1.  Column layout (format ≥2):
	//   type TEXT, name TEXT, tbl_name TEXT, rootpage INTEGER, sql TEXT
	cat.AddTable(&analyzer.Table{
		Name: "sqlite_schema",
		Columns: []analyzer.Column{
			{Name: "type", Affinity: analyzer.AffinityText},
			{Name: "name", Affinity: analyzer.AffinityText},
			{Name: "tbl_name", Affinity: analyzer.AffinityText},
			{Name: "rootpage", Affinity: analyzer.AffinityInteger},
			{Name: "sql", Affinity: analyzer.AffinityText},
		},
		RootPage: 1,
	})
	// sqlite_master is the legacy name SQLite keeps as an alias of
	// sqlite_schema (SQLite 3.33+; both refer to the same schema b-tree).
	// GORM's migrator introspects tables/columns/indexes through
	// sqlite_master, so expose the same read-only view under both names.
	cat.AddTable(&analyzer.Table{
		Name: "sqlite_master",
		Columns: []analyzer.Column{
			{Name: "type", Affinity: analyzer.AffinityText},
			{Name: "name", Affinity: analyzer.AffinityText},
			{Name: "tbl_name", Affinity: analyzer.AffinityText},
			{Name: "rootpage", Affinity: analyzer.AffinityInteger},
			{Name: "sql", Affinity: analyzer.AffinityText},
		},
		RootPage: 1,
	})
	return cat, nil
}

// ---- Stmt / Rows --------------------------------------------------------

// Stmt is a prepared statement: parsed + analyzed query.
//
// It caches the catalog snapshot and schema version at prepare time.
// On execution, if the connection's schema version has advanced, the
// statement transparently re-prepares — matching sqlite3_prepare_v2's
// schema_cookie / sqlite3_step auto-reprepare contract.
type Stmt struct {
	conn   *Conn
	src    string
	raw    ast.Stmt           // any kind of statement
	stmt   *ast.SelectStmt    // non-nil iff raw is SelectStmt
	a      *analyzer.Analyzed // non-nil iff stmt != nil
	union  *ast.UnionStmt     // non-nil iff raw is UnionStmt
	retIns *ast.InsertStmt
	retUpd *ast.UpdateStmt
	retDel *ast.DeleteStmt
	nArgs  int

	// Snapshot of conn state at prepare time. If conn.schemaVersion has
	// advanced, the stmt auto-reprepares before execution.
	schemaVersion uint64
	catalog       *analyzer.Catalog
	attached      map[string]*attachedDB

	// === Prepared statement cache ===
	// Pre-compiled DML executors to avoid per-exec re-compilation.
	// Populated at Prepare time, invalidated on schema change (reprepare).
	cachedInserts []cachedInsert // one per table (usually just one)
}

// cachedInsert holds pre-resolved column mappings and pre-compiled
// expressions for an INSERT statement. Reused across Exec calls to
// eliminate per-exec column resolution and expression compilation.
type cachedInsert struct {
	tbl         *analyzer.Table
	cols        []int             // resolved column ordinals
	rowExprs    [][]exec.Eval     // pre-compiled per-row expressions
	defaultExpr map[int]exec.Eval // default value evals for missing cols
	isValues    bool              // true for INSERT...VALUES (not SELECT)
}

var (
	_ driver.Stmt             = (*Stmt)(nil)
	_ driver.StmtQueryContext = (*Stmt)(nil)
	_ driver.StmtExecContext  = (*Stmt)(nil)
)

func (c *Conn) PrepareContext(ctx context.Context, query string) (stmt driver.Stmt, err error) {
	defer func() { err = resultError("prepare", err) }()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrConnClosed
	}
	if err := c.reloadIfStale(ctx); err != nil {
		return nil, err
	}
	stmts, err := sqlparser.Parse(query)
	if err != nil {
		return nil, err
	}
	if len(stmts) != 1 {
		return nil, fmt.Errorf("%w: expected exactly one statement", ErrUnsupported)
	}
	st := stmts[0]
	out := &Stmt{
		conn:          c,
		src:           query,
		raw:           st,
		schemaVersion: c.schemaVersion,
		catalog:       c.catalog,
		attached:      c.attached,
	}
	switch s := st.(type) {
	case *ast.SelectStmt:
		a, err := analyzer.Analyze(s, c.catalog)
		if err != nil {
			return nil, err
		}
		out.stmt = s
		out.a = a
		out.nArgs = countParams(s)
	case *ast.InsertStmt:
		if len(s.Returning) > 0 {
			out.retIns = s
		}
		out.nArgs = countInsertParams(s)
		// Pre-compile INSERT so Exec reuses column mapping and evals.
		out.prepareInsert(s)
	case *ast.UpdateStmt:
		if len(s.Returning) > 0 {
			out.retUpd = s
		}
		out.nArgs = countUpdateParams(s)
	case *ast.DeleteStmt:
		if len(s.Returning) > 0 {
			out.retDel = s
		}
		if s.Where != nil {
			out.nArgs = countExprParams(s.Where)
		}
	case *ast.ExplainStmt:
		out.nArgs = countExplainParams(s)
	case *ast.CreateTableStmt, *ast.DropTableStmt, *ast.DropIndexStmt, *ast.DropViewStmt, *ast.DropTriggerStmt, *ast.CreateIndexStmt, *ast.AlterTableStmt, *ast.CreateViewStmt, *ast.CreateTriggerStmt, *ast.BeginStmt, *ast.CommitStmt, *ast.RollbackStmt, *ast.SavepointStmt, *ast.PragmaStmt, *ast.VacuumStmt, *ast.CreateVirtualTableStmt, *ast.AttachStmt, *ast.DetachStmt, *ast.AnalyzeStmt, *ast.ReindexStmt:
		// no params
	case *ast.UnionStmt:
		out.union = s
		out.nArgs = countUnionParams(s)
	default:
		return nil, fmt.Errorf("%w: unsupported statement type %T", ErrUnsupported, s)
	}
	return out, nil
}

func (c *Conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

// ensureCurrent checks whether the connection's schema has changed since
// this statement was prepared. If so, it re-parses and re-analyzes the
// original SQL under the connection lock — matching sqlite3_step's
// schema_cookie auto-reprepare contract.
func (s *Stmt) ensureCurrent() error {
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	if s.schemaVersion == s.conn.schemaVersion {
		return nil
	}
	// Re-parse original SQL.
	stmts, err := sqlparser.Parse(s.src)
	if err != nil {
		return err
	}
	if len(stmts) != 1 {
		return fmt.Errorf("%w: expected exactly one statement", ErrUnsupported)
	}
	parsed := stmts[0]
	// Re-analyze SELECT / UNION queries against current catalog.
	switch p := parsed.(type) {
	case *ast.SelectStmt:
		a, err := analyzer.Analyze(p, s.conn.catalog)
		if err != nil {
			return err
		}
		s.stmt = p
		s.a = a
		s.raw = parsed
	case *ast.UnionStmt:
		s.union = p
		s.raw = parsed
	default:
		// DML/DDL: clear SELECT/UNION-specific analysis state (stale
		// after re-parse) and update raw. Return-path fields
		// (retIns/retUpd/retDel) are re-derived from the new raw by
		// the caller's QueryContext/ExecContext dispatch.
		s.raw = parsed
		s.stmt = nil
		s.a = nil
		s.union = nil
		// Re-derive RETURNING fields and param count from re-parsed AST.
		s.retIns = nil
		s.retUpd = nil
		s.retDel = nil
		switch p := parsed.(type) {
		case *ast.InsertStmt:
			if len(p.Returning) > 0 {
				s.retIns = p
			}
			s.nArgs = countInsertParams(p)
			s.cachedInserts = nil
			s.prepareInsert(p)
		case *ast.UpdateStmt:
			if len(p.Returning) > 0 {
				s.retUpd = p
			}
			s.nArgs = countUpdateParams(p)
		case *ast.DeleteStmt:
			if len(p.Returning) > 0 {
				s.retDel = p
			}
			if p.Where != nil {
				s.nArgs = countExprParams(p.Where)
			}
		}
	}
	// Update snapshot.
	s.schemaVersion = s.conn.schemaVersion
	s.catalog = s.conn.catalog
	s.attached = s.conn.attached
	return nil
}

// triggersFor returns the triggers attached to a table, unless trigger
// execution is suppressed. VACUUM's rebuild must copy rows without firing
// triggers (SQLite VACUUM likewise never fires them), so the copy path
// sets suppressTriggers on the destination connection.
func (c *Conn) triggersFor(tableName string) []*analyzer.TriggerInfo {
	if c.suppressTriggers {
		return nil
	}
	return c.catalog.TriggersFor(tableName)
}

func (c *Conn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	// Clean up attached databases.
	for name, adb := range c.attached {
		if adb.closer != nil {
			adb.closer()
		}
		delete(c.attached, name)
		c.runtime.Detach(name)
	}
	// Drop all TEMP tables (connection-scoped, auto-cleanup).
	if c.catalog != nil && c.catalog.TempTables != nil {
		for name := range c.catalog.TempTables {
			delete(c.catalog.TempTables, name)
		}
	}
	if c.closer != nil {
		c.closer()
	}
	return nil
}

func (c *Conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *Conn) BeginTx(ctx context.Context, opts driver.TxOptions) (txOut driver.Tx, err error) {
	defer func() { err = resultError("begin", err) }()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrConnClosed
	}
	if c.openTx != nil {
		return nil, errors.New("cbs: transaction already open")
	}
	if opts.ReadOnly {
		// Bind read-only transactions to a pager read snapshot when WAL is
		// present.  Read-only connections have no WAL and retain the sentinel
		// solely to prevent nested BEGIN.
		if c.wpager != nil {
			tx, err := c.wpager.Begin(ctx, pager.TxRead)
			if err != nil {
				return nil, fmt.Errorf("cbs: BEGIN read-only: %w", err)
			}
			c.openTx = tx
		} else {
			c.openTx = &pager.Tx{}
		}
		c.runtime.PushTransaction("transaction")
		return &Tx{conn: c}, nil
	}
	if c.wpager == nil {
		return nil, errors.New("cbs: cannot BEGIN on read-only connection; use &TxOptions{ReadOnly: true}")
	}
	if queryOnly, _ := c.runtime.Pragma("query_only"); queryOnly.Int != 0 {
		return nil, errs.New(errs.ReadOnly, "attempt to write a readonly database")
	}
	tx, err := c.wpager.Begin(ctx, pager.TxWrite)
	if err != nil {
		return nil, fmt.Errorf("cbs: BEGIN failed: %w", err)
	}
	c.openTx = tx
	c.runtime.PushTransaction("transaction")
	return &Tx{conn: c}, nil
}

func (c *Conn) Ping(ctx context.Context) (err error) {
	defer func() { err = resultError("ping", err) }()
	if c.closed {
		return ErrConnClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (rows driver.Rows, err error) {
	defer func() { err = resultError("query", err) }()
	st, err := c.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	rows, err = st.(*Stmt).QueryContext(ctx, args)
	_ = st.Close()
	return rows, err
}

// ---- Stmt methods -------------------------------------------------------

func (s *Stmt) Close() error  { return nil }
func (s *Stmt) NumInput() int { return s.nArgs }

func (s *Stmt) Query(args []driver.Value) (driver.Rows, error) {
	named := make([]driver.NamedValue, len(args))
	for i, v := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return s.QueryContext(context.Background(), named)
}

// pragmaTable resolves the table named by a PRAGMA argument, honoring an
// optional attached-database qualifier (PRAGMA aux.table_info(g)). Unknown
// schemas return nil, matching SQLite's empty result for missing tables.
func (s *Stmt) pragmaTable(pragma *ast.PragmaStmt) *analyzer.Table {
	if pragma.Schema == "" || strings.EqualFold(pragma.Schema, "main") {
		return s.catalog.Lookup(pragma.Value)
	}
	adb, ok := s.conn.attached[strings.ToLower(pragma.Schema)]
	if !ok || adb == nil {
		return nil
	}
	return adb.catalog.Lookup(pragma.Value)
}

func (s *Stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (rows driver.Rows, err error) {
	defer func() { err = resultError("step query", err) }()
	if s.conn.closed {
		return nil, ErrConnClosed
	}
	if err := s.ensureCurrent(); err != nil {
		return nil, err
	}
	params, err := bindParams(args)
	if err != nil {
		return nil, err
	}
	eval := exec.NewEvalContext(ctx, params, s.conn.runtime)
	if pragma, ok := s.raw.(*ast.PragmaStmt); ok {
		name := strings.ToLower(pragma.Name)
		if name == "integrity_check" || name == "quick_check" {
			problems := integrityCheck(ctx, s.conn.pager, s.conn.hdr, s.catalog)
			rows := make([][]driver.Value, 0, len(problems)+1)
			if len(problems) == 0 {
				rows = append(rows, []driver.Value{"ok"})
			} else {
				for _, p := range problems {
					rows = append(rows, []driver.Value{p})
				}
			}
			return &multiRowRows{cols: []string{name}, rows: rows}, nil
		}
		if name == "journal_mode" || name == "synchronous" || name == "locking_mode" || name == "cache_size" {
			return pragmaStorageValue(s.conn.runtime, name, pragma.Value), nil
		}
		if name == "wal_checkpoint" {
			// In WAL mode a checkpoint returns the frame counts; on a
			// rollback-journal database SQLite reports log=-1,
			// checkpointed=-1.
			busy, logFrames, checkpointed := int64(0), int64(0), int64(0)
			if mode, ok := s.conn.runtime.Pragma("journal_mode"); !ok || string(mode.Bytes) != "wal" {
				logFrames, checkpointed = -1, -1
			}
			return &multiRowRows{cols: []string{"busy", "log", "checkpointed"}, rows: [][]driver.Value{{busy, logFrames, checkpointed}}}, nil
		}
		if name == "busy_timeout" {
			if pragma.Value != "" {
				if v, err := strconv.ParseInt(pragma.Value, 10, 64); err == nil && v >= 0 {
					s.conn.runtime.SetPragma(name, format.Value{Kind: format.ValueInt, Int: v})
				}
			}
			value, _ := s.conn.runtime.Pragma(name)
			return &multiRowRows{cols: []string{name}, rows: [][]driver.Value{{value.Int}}}, nil
		}
		if name == "bcv_blocksize" {
			if s.conn.cbs == nil || s.conn.cbs.cbsFile == nil {
				return &multiRowRows{cols: []string{name}, rows: [][]driver.Value{{int64(0)}}}, nil
			}
			snap := s.conn.cbs.cbsFile.CurrentSnapshot()
			if snap == nil {
				return &multiRowRows{cols: []string{name}, rows: [][]driver.Value{{int64(0)}}}, nil
			}
			return &multiRowRows{cols: []string{name}, rows: [][]driver.Value{{int64(snap.Manifest.BlockSize)}}}, nil
		}
		if name == "bcv_client" {
			if pragma.Value != "" {
				value := strings.Trim(pragma.Value, "'\"")
				s.conn.clientName = value
				if s.conn.cbs != nil {
					if setter, ok := s.conn.cbs.provider.(interface {
						SetClient(context.Context, string) error
					}); ok {
						if err := setter.SetClient(ctx, value); err != nil {
							return nil, err
						}
					}
				}
			}
			return &multiRowRows{cols: []string{name}, rows: [][]driver.Value{{s.conn.clientName}}}, nil
		}
		if name == "bcv_poll" || name == "bcv_upload" {
			return &multiRowRows{cols: []string{}, rows: [][]driver.Value{}}, nil
		}
		if name == "data_version" {
			version, err := s.conn.dataVersion(ctx)
			if err != nil {
				return nil, err
			}
			return &multiRowRows{cols: []string{name}, rows: [][]driver.Value{{version}}}, nil
		}
		if rows := pragmaCompatibilityValue(s.conn.runtime, name, pragma.Value); rows != nil {
			return rows, nil
		}
		if name == "freelist_count" {
			page, err := s.conn.pager.ReadPage(ctx, 1)
			if err != nil {
				return nil, err
			}
			header, err := format.DecodeDBHeader(page[:format.HeaderSize])
			if err != nil {
				return nil, err
			}
			return &multiRowRows{cols: []string{"freelist_count"}, rows: [][]driver.Value{{int64(header.FreelistPages)}}}, nil
		}
		if name == "secure_delete" {
			value := int64(0)
			// SQLite's assignment form sets and reports the new value.
			if pragma.Value != "" {
				v, err := pragmaSecureDelete(pragma.Value)
				if err != nil {
					return nil, fmt.Errorf("invalid value for PRAGMA %s: %q", pragma.Name, pragma.Value)
				}
				value = v
				s.conn.runtime.SetPragma(name, format.Value{Kind: format.ValueInt, Int: v})
				if s.conn.wpager != nil {
					s.conn.wpager.SetSecureDelete(v != 0)
				}
			} else if v, ok := s.conn.runtime.Pragma(name); ok {
				value = v.Int
			}
			return &multiRowRows{cols: []string{name}, rows: [][]driver.Value{{value}}}, nil
		}
		if name == "auto_vacuum" {
			// The mode is a database property stored in the page-1 header
			// (bytes 52-55 flag, 64-67 incremental flag), not a
			// connection-local setting.
			source := s.conn.pager
			if s.conn.openTx != nil {
				source = s.conn.openTx.AsReader()
			}
			page, err := source.ReadPage(ctx, 1)
			if err != nil {
				return nil, err
			}
			mode := int64(0)
			if binary.BigEndian.Uint32(page[52:56]) != 0 {
				mode = 1
				if binary.BigEndian.Uint32(page[64:68]) != 0 {
					mode = 2
				}
			}
			return &multiRowRows{cols: []string{"auto_vacuum"}, rows: [][]driver.Value{{mode}}}, nil
		}
		if name == "incremental_vacuum" {
			// SQLite's assignment form runs the vacuum steps and reports
			// the remaining limit in one row per step.
			limit := int64(0x7fffffff)
			if pragma.Value != "" {
				if n, err := strconv.ParseInt(pragma.Value, 10, 64); err == nil && n > 0 {
					limit = n
				}
			}
			if s.conn.wpager == nil {
				return &multiRowRows{cols: []string{"incremental_vacuum"}}, nil
			}
			var rows [][]driver.Value
			_, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
				for i := int64(0); i < limit; i++ {
					done, err := tx.IncrementalVacuumStep(ctx)
					if err != nil {
						return nil, false, err
					}
					if done {
						break
					}
					// One row per successful step with the remaining
					// limit, matching the reference's VDBE loop.
					rows = append(rows, []driver.Value{limit - i})
				}
				return &ExecResult{}, false, nil
			})
			if err != nil {
				return nil, err
			}
			return &multiRowRows{cols: []string{"incremental_vacuum"}, rows: rows}, nil
		}
		if (name == "table_info" || name == "table_xinfo") && pragma.Value != "" {
			xinfo := name == "table_xinfo"
			table := s.pragmaTable(pragma)
			if table == nil {
				cols := []string{"cid", "name", "type", "notnull", "dflt_value", "pk"}
				if xinfo {
					cols = append(cols, "hidden")
				}
				return &multiRowRows{cols: cols}, nil
			}
			primaryKeyOrdinals := tablePrimaryKeyOrdinals(table)
			rows := make([][]driver.Value, 0, len(table.Columns))
			for i, column := range table.Columns {
				pk := primaryKeyOrdinals[i]
				notNull := column.NotNull
				// WITHOUT ROWID primary-key columns are implicitly NOT
				// NULL (SQLite reports notnull=1 for them).
				if table.WithoutRowID && pk > 0 {
					notNull = true
				}
				entry := []driver.Value{int64(i), column.Name, column.DeclType, boolToInt64(notNull), defaultValueSQL(column.Default), pk}
				if xinfo {
					hidden := int64(0)
					if column.Generated != nil {
						hidden = 2
						if column.GeneratedStored {
							hidden = 3
						}
					}
					entry = append(entry, hidden)
				}
				rows = append(rows, entry)
			}
			cols := []string{"cid", "name", "type", "notnull", "dflt_value", "pk"}
			if xinfo {
				cols = append(cols, "hidden")
			}
			return &multiRowRows{cols: cols, rows: rows}, nil
		}
		if name == "index_list" && pragma.Value != "" {
			table := s.pragmaTable(pragma)
			rows := make([][]driver.Value, 0)
			if table != nil {
				// WITHOUT ROWID tables always declare a primary key and
				// expose its autoindex.
				if table.WithoutRowID {
					rows = append(rows, []driver.Value{int64(0), "sqlite_autoindex_" + table.Name + "_1", int64(1), "pk", int64(0)})
				}
				// SQLite exposes the most recently created index first, including
				// implicit indexes that predate later explicit ones.
				for i := len(table.Indexes) - 1; i >= 0; i-- {
					index := table.Indexes[i]
					origin := index.Origin
					if origin == "" {
						origin = "c"
					}
					partial := int64(0)
					if index.Where != nil {
						partial = 1
					}
					rows = append(rows, []driver.Value{int64(len(table.Indexes) - 1 - i), index.Name, boolToInt64(index.Unique), origin, partial})
				}
			}
			return &multiRowRows{cols: []string{"seq", "name", "unique", "origin", "partial"}, rows: rows}, nil
		}
		if name == "foreign_key_list" && pragma.Value != "" {
			table := s.pragmaTable(pragma)
			rows := make([][]driver.Value, 0)
			if table != nil {
				fkID := 0
				for _, constraint := range table.Constraints {
					if constraint.Kind != analyzer.ConstraintForeignKey {
						continue
					}
					parentColumns := constraint.FCols
					if len(parentColumns) == 0 {
						parent := s.catalog.Lookup(constraint.FTable)
						if parent != nil {
							for _, column := range parent.Columns {
								if column.PrimaryKey {
									parentColumns = append(parentColumns, column.Name)
								}
							}
						}
					}
					for seq, from := range constraint.Cols {
						to := ""
						if seq < len(parentColumns) {
							to = parentColumns[seq]
						}
						// SQLite accepts MATCH names but implements MATCH SIMPLE for
						// all of them, and foreign_key_list reports that effective
						// mode as NONE (including explicit MATCH SIMPLE).
						match := "NONE"
						rows = append(rows, []driver.Value{int64(fkID), int64(seq), constraint.FTable, from, to, fkActionName(constraint.OnUpdate), fkActionName(constraint.OnDelete), match})
					}
					fkID++
				}
			}
			return &multiRowRows{cols: []string{"id", "seq", "table", "from", "to", "on_update", "on_delete", "match"}, rows: rows}, nil
		}
		if name == "foreign_key_check" {
			if s.conn.wpager == nil {
				return nil, fmt.Errorf("%w: PRAGMA foreign_key_check on read-only pager", ErrUnsupported)
			}
			tx := s.conn.openTx
			owned := false
			if tx == nil {
				var beginErr error
				tx, beginErr = s.conn.wpager.Begin(ctx, pager.TxRead)
				if beginErr != nil {
					return nil, beginErr
				}
				owned = true
			}
			if owned {
				defer tx.Rollback()
			}
			violations, checkErr := exec.ForeignKeyViolations(ctx, tx, exec.WrapCatalog(s.catalog), pragma.Value)
			if checkErr != nil {
				return nil, checkErr
			}
			result := make([][]driver.Value, len(violations))
			for i, violation := range violations {
				result[i] = []driver.Value{violation.Table, violation.RowID, violation.Parent, int64(violation.FKID)}
			}
			return &multiRowRows{cols: []string{"table", "rowid", "parent", "fkid"}, rows: result}, nil
		}
		if (name == "index_info" || name == "index_xinfo") && pragma.Value != "" {
			var index *analyzer.Index
			for _, table := range s.catalog.Tables() {
				for _, candidate := range table.Indexes {
					if strings.EqualFold(candidate.Name, pragma.Value) {
						index = candidate
						break
					}
				}
				if index != nil {
					break
				}
				// WITHOUT ROWID tables expose their primary-key autoindex.
				if table.WithoutRowID && strings.EqualFold(pragma.Value, "sqlite_autoindex_"+table.Name+"_1") {
					ordinals := tablePrimaryKeyOrdinals(table)
					cols := make([]int, 0, len(ordinals))
					// PK ordinal 1 first, then 2, ...
					for pos := 1; pos <= len(ordinals); pos++ {
						for i, ordinal := range ordinals {
							if int(ordinal) == pos {
								cols = append(cols, i)
							}
						}
					}
					index = &analyzer.Index{Name: pragma.Value, Table: table.Name, Columns: cols, Unique: true, Origin: "pk"}
					break
				}
			}
			if name == "index_info" {
				rows := make([][]driver.Value, 0)
				if index != nil {
					table := s.catalog.Lookup(index.Table)
					for seq, ordinal := range index.Columns {
						if table != nil && ordinal >= 0 && ordinal < len(table.Columns) {
							rows = append(rows, []driver.Value{int64(seq), int64(ordinal), table.Columns[ordinal].Name})
						}
					}
				}
				return &multiRowRows{cols: []string{"seqno", "cid", "name"}, rows: rows}, nil
			}
			rows := make([][]driver.Value, 0)
			if index != nil {
				table := s.catalog.Lookup(index.Table)
				for seq, ordinal := range index.Columns {
					desc, collate := int64(0), "BINARY"
					var name any
					if table != nil && ordinal >= 0 && ordinal < len(table.Columns) {
						name = table.Columns[ordinal].Name
						collate = table.Columns[ordinal].Collation
					}
					if seq < len(index.Keys) {
						if index.Keys[seq].Desc {
							desc = 1
						}
						if index.Keys[seq].Collate != "" {
							collate = index.Keys[seq].Collate
						}
						if index.Keys[seq].Expr != nil && index.Keys[seq].Column == "" {
							ordinal = -2
							name = nil
						}
					}
					if collate == "" {
						collate = "BINARY"
					}
					if ordinal < 0 && name == nil && !(seq < len(index.Keys) && index.Keys[seq].Column == "" && index.Keys[seq].Expr != nil) {
						continue
					}
					cid := int64(ordinal)
					if seq < len(index.Keys) && index.Keys[seq].Column == "" && index.Keys[seq].Expr != nil {
						cid = -2
					}
					rows = append(rows, []driver.Value{int64(seq), cid, name, desc, collate, int64(1)})
				}
				// Rowid tables append the rowid as an auxiliary (non-key) field
				// to every secondary index record. SQLite exposes that physical
				// suffix through index_xinfo with cid=-1 and key=0.
				// WITHOUT ROWID tables append the primary-key columns instead.
				if table != nil && !table.WithoutRowID {
					rows = append(rows, []driver.Value{int64(len(index.Columns)), int64(-1), nil, int64(0), "BINARY", int64(0)})
				}
				if table != nil && table.WithoutRowID && index.Origin != "pk" {
					pkOrdinals := make([]int, 0)
					for i, column := range table.Columns {
						if column.PrimaryKey {
							pkOrdinals = append(pkOrdinals, i)
						}
					}
					for _, constraint := range table.Constraints {
						if constraint.Kind != analyzer.ConstraintPrimaryKey {
							continue
						}
						pkOrdinals = pkOrdinals[:0]
						keys := constraint.Keys
						if len(keys) == 0 {
							for _, name := range constraint.Cols {
								keys = append(keys, ast.IndexKey{Column: name})
							}
						}
						for _, key := range keys {
							for i, column := range table.Columns {
								if strings.EqualFold(column.Name, key.Column) {
									pkOrdinals = append(pkOrdinals, i)
									break
								}
							}
						}
						break
					}
					seq := len(index.Columns)
					for _, ordinal := range pkOrdinals {
						if ordinal < 0 || ordinal >= len(table.Columns) {
							continue
						}
						collate := table.Columns[ordinal].Collation
						if collate == "" {
							collate = "BINARY"
						}
						rows = append(rows, []driver.Value{int64(seq), int64(ordinal), table.Columns[ordinal].Name, int64(0), collate, int64(0)})
						seq++
					}
				}
			}
			return &multiRowRows{cols: []string{"seqno", "cid", "name", "desc", "coll", "key"}, rows: rows}, nil
		}
		if (name == "user_version" || name == "application_id" || name == "schema_version") && pragma.Value != "" {
			// Assignment form: write the header field and return no rows.
			if err := s.writeHeaderVersion(ctx, name, pragma.Value); err != nil {
				return nil, err
			}
			return &multiRowRows{cols: []string{}, rows: [][]driver.Value{}}, nil
		}
		if pragma.Value != "" {
			return nil, fmt.Errorf("%w: PRAGMA %s", ErrUnsupported, pragma.Name)
		}
		if name == "database_list" {
			rows := [][]driver.Value{{int64(0), "main", s.conn.databasePath}}
			aliases := make([]string, 0, len(s.conn.attached))
			for alias := range s.conn.attached {
				aliases = append(aliases, alias)
			}
			sort.Strings(aliases)
			// SQLite reserves seq 1 for the temp schema (its row is only
			// shown when it holds objects) and numbers attached
			// databases from seq 2 in ATTACH order.
			order := s.conn.attachOrder
			if len(order) == 0 {
				order = aliases // fallback for connections opened before
				sort.Strings(order)
			}
			for i, alias := range order {
				path := ""
				display := alias
				if attached := s.conn.attached[alias]; attached != nil {
					path = attached.path
					if attached.name != "" {
						display = attached.name
					}
				}
				rows = append(rows, []driver.Value{int64(i + 2), display, path})
			}
			return &multiRowRows{cols: []string{"seq", "name", "file"}, rows: rows}, nil
		}
		if name == "pragma_list" {
			// Keep this list deterministic and aligned with the pinned
			// compatibility profile. Unsupported and out-of-scope pragmas are
			// listed too, matching SQLite's introspection contract: listing a
			// pragma does not imply that every backend-specific effect exists.
			names := []string{
				"analysis_limit", "application_id", "auto_vacuum", "automatic_index", "busy_timeout",
				"cache_size", "cache_spill", "case_sensitive_like", "cell_size_check", "checkpoint_fullfsync",
				"collation_list", "compile_options", "data_store_directory", "data_version", "database_list",
				"defer_foreign_keys", "empty_result_callbacks", "encoding", "foreign_key_check", "foreign_key_list",
				"foreign_keys", "freelist_count", "full_column_names", "fullfsync", "function_list",
				"hard_heap_limit", "ignore_check_constraints", "incremental_vacuum", "index_info", "index_list",
				"index_xinfo", "integrity_check", "journal_mode", "journal_size_limit", "legacy_alter_table",
				"legacy_file_format", "locking_mode", "max_page_count", "mmap_size", "module_list", "optimize",
				"page_count", "page_size", "pragma_list", "query_only", "quick_check", "read_uncommitted",
				"recursive_triggers", "reverse_unordered_selects", "schema_version", "secure_delete",
				"short_column_names", "shrink_memory", "soft_heap_limit", "stats", "synchronous", "table_info",
				"table_list", "table_xinfo", "temp_store", "temp_store_directory", "threads", "trusted_schema",
				"user_version", "wal_autocheckpoint", "wal_checkpoint", "writable_schema",
			}
			rows := make([][]driver.Value, len(names))
			for i, pragmaName := range names {
				rows[i] = []driver.Value{pragmaName}
			}
			return &multiRowRows{cols: []string{"name"}, rows: rows}, nil
		}
		if name == "table_list" {
			// SQLite reports its own schema tables too.
			result := [][]driver.Value{
				{"main", "sqlite_schema", "table", int64(5), int64(0), int64(0)},
				{"temp", "sqlite_temp_schema", "table", int64(5), int64(0), int64(0)},
			}
			tables := append([]*analyzer.Table(nil), s.catalog.Tables()...)
			sort.Slice(tables, func(i, j int) bool { return strings.ToLower(tables[i].Name) < strings.ToLower(tables[j].Name) })
			views := append([]*analyzer.View(nil), s.catalog.Views()...)
			sort.Slice(views, func(i, j int) bool { return strings.ToLower(views[i].Name) < strings.ToLower(views[j].Name) })
			for _, table := range tables {
				result = append(result, []driver.Value{"main", table.Name, "table", int64(len(table.Columns)), boolToInt64(table.WithoutRowID), boolToInt64(table.Strict)})
			}
			for _, view := range views {
				result = append(result, []driver.Value{"main", view.Name, "view", int64(len(view.Columns)), int64(0), int64(0)})
			}
			sort.Slice(result, func(i, j int) bool {
				return strings.ToLower(result[i][1].(string)) < strings.ToLower(result[j][1].(string))
			})
			return &multiRowRows{cols: []string{"schema", "name", "type", "ncol", "wr", "strict"}, rows: result}, nil
		}
		if name == "compile_options" {
			options := []string{
				"COMPILER=gc", "THREADSAFE=1", "ENABLE_COLUMN_METADATA",
				"ENABLE_FTS3", "ENABLE_FTS4", "ENABLE_FTS5", "ENABLE_MATH_FUNCTIONS",
				"ENABLE_RTREE", "ENABLE_UPDATE_DELETE_LIMIT", "OMIT_LOAD_EXTENSION",
			}
			rows := make([][]driver.Value, len(options))
			for i, option := range options {
				rows[i] = []driver.Value{option}
			}
			return &multiRowRows{cols: []string{"compile_options"}, rows: rows}, nil
		}
		if name == "collation_list" {
			return &multiRowRows{cols: []string{"seq", "name"}, rows: [][]driver.Value{{int64(0), "RTRIM"}, {int64(1), "NOCASE"}, {int64(2), "BINARY"}}}, nil
		}
		if name == "module_list" {
			modules := make([]string, 0, len(vtab.Registry))
			for module := range vtab.Registry {
				modules = append(modules, module)
			}
			sort.Strings(modules)
			rows := make([][]driver.Value, len(modules))
			for i, module := range modules {
				rows[i] = []driver.Value{module}
			}
			return &multiRowRows{cols: []string{"name"}, rows: rows}, nil
		}
		if name == "function_list" {
			// SQLite exposes one row for each registered implementation. CBS has
			// no extension loading, so this is the stable built-in scalar set.
			functions := exec.BuiltinScalars()
			rows := make([][]driver.Value, 0, len(functions))
			for _, function := range functions {
				narg := function.MaxArgs
				if function.MinArgs != function.MaxArgs {
					narg = -1
				}
				flags := int64(0)
				if exec.IsDeterministicScalar(function.Name) {
					// SQLITE_FUNC_SLOCHNG | SQLITE_DETERMINISTIC (matches
					// the pinned reference build's flag values).
					flags = 0x200500
				} else {
					// SQLITE_FUNC_SLOCHNG for non-deterministic builtins.
					flags = 0x200000
				}
				rows = append(rows, []driver.Value{strings.ToLower(function.Name), int64(1), "s", "utf8", int64(narg), flags})
			}
			return &multiRowRows{cols: []string{"name", "builtin", "type", "enc", "narg", "flags"}, rows: rows}, nil
		}
		if name == "user_version" || name == "application_id" || name == "schema_version" {
			source := s.conn.pager
			if s.conn.openTx != nil {
				source = s.conn.openTx.AsReader()
			}
			page, headerErr := source.ReadPage(ctx, pager.PageNo(1))
			if headerErr != nil {
				return nil, headerErr
			}
			header, headerErr := format.DecodeDBHeader(page[:format.HeaderSize])
			if headerErr != nil {
				return nil, headerErr
			}
			value := int64(int32(header.UserVersion))
			switch name {
			case "application_id":
				value = int64(int32(header.ApplicationID))
			case "schema_version":
				value = int64(int32(header.SchemaCookie))
			}
			return &multiRowRows{cols: []string{name}, rows: [][]driver.Value{{value}}}, nil
		}
		if name == "page_count" {
			if pragma.Value != "" {
				return nil, fmt.Errorf("%w: PRAGMA %s is read-only", ErrUnsupported, pragma.Name)
			}
			source := s.conn.pager
			if s.conn.openTx != nil {
				source = s.conn.openTx.AsReader()
			}
			count, countErr := source.PageCount(ctx)
			if countErr != nil {
				return nil, countErr
			}
			return &multiRowRows{cols: []string{"page_count"}, rows: [][]driver.Value{{int64(count)}}}, nil
		}
		if name == "page_size" || name == "encoding" {
			if pragma.Value != "" {
				return nil, fmt.Errorf("%w: PRAGMA %s is read-only", ErrUnsupported, pragma.Name)
			}
			source := s.conn.pager
			if s.conn.openTx != nil {
				source = s.conn.openTx.AsReader()
			}
			page, headerErr := source.ReadPage(ctx, pager.PageNo(1))
			if headerErr != nil {
				return nil, headerErr
			}
			header, headerErr := format.DecodeDBHeader(page[:format.HeaderSize])
			if headerErr != nil {
				return nil, headerErr
			}
			if name == "page_size" {
				return &multiRowRows{cols: []string{"page_size"}, rows: [][]driver.Value{{int64(header.PageSize)}}}, nil
			}
			encoding := "UTF-8"
			switch header.TextEncoding {
			case format.UTF16LE:
				encoding = "UTF-16le"
			case format.UTF16BE:
				encoding = "UTF-16be"
			}
			return &multiRowRows{cols: []string{"encoding"}, rows: [][]driver.Value{{encoding}}}, nil
		}
		if name != "foreign_keys" && name != "defer_foreign_keys" && name != "query_only" &&
			name != "case_sensitive_like" && name != "recursive_triggers" && name != "secure_delete" &&
			name != "busy_timeout" && name != "ignore_check_constraints" && name != "read_uncommitted" &&
			name != "short_column_names" && name != "full_column_names" {
			// SQLite silently ignores unknown pragmas (no rows, no
			// columns).
			return &multiRowRows{cols: []string{}, rows: [][]driver.Value{}}, nil
		}
		if name == "case_sensitive_like" {
			// SQLite keeps this pragma for compatibility; reading it
			// returns no rows and no columns.
			return &multiRowRows{cols: []string{}, rows: [][]driver.Value{}}, nil
		}
		value, exists := s.conn.runtime.Pragma(name)
		if !exists {
			value = format.Value{Kind: format.ValueInt}
		}
		return &multiRowRows{cols: []string{name}, rows: [][]driver.Value{{value.Int}}}, nil
	}
	// UNION query.
	if s.retIns != nil {
		return s.execReturningInsert(ctx, s.retIns, eval)
	}
	if s.retUpd != nil {
		return s.execReturningUpdate(ctx, s.retUpd, eval)
	}
	if s.retDel != nil {
		return s.execReturningDelete(ctx, s.retDel, eval)
	}
	if s.union != nil {
		unionA, err := analyzer.AnalyzeQuery(s.union, s.catalog)
		if err != nil {
			return nil, fmt.Errorf("compound: %w", err)
		}
		queryPager, closePager, err := s.queryPager(ctx)
		if err != nil {
			return nil, err
		}
		if err := prepareExistsSubqueries(s.catalog, queryPager, s.attached, unionA, eval); err != nil {
			closePager()
			return nil, err
		}
		it, err := buildPlan(queryPager, s.attached, unionA, eval, nil)
		if err != nil {
			closePager()
			return nil, err
		}
		if err := it.Open(ctx); err != nil {
			closePager()
			return nil, err
		}
		cols := make([]string, len(unionA.OutputNames))
		copy(cols, unionA.OutputNames)
		return &Rows{ctx: ctx, it: it, cols: cols, closePager: closePager}, nil
	}
	// EXPLAIN / EXPLAIN QUERY PLAN return a documented operator tree.
	if explain, ok := s.raw.(*ast.ExplainStmt); ok {
		return s.queryExplain(ctx, explain, params)
	}
	if s.a == nil {
		return nil, fmt.Errorf("%w: cannot query statement type %T", ErrUnsupported, s.raw)
	}

	queryPager, closePager, err := s.queryPager(ctx)
	if err != nil {
		return nil, err
	}
	if err := prepareExistsSubqueries(s.catalog, queryPager, s.attached, s.a, eval); err != nil {
		closePager()
		return nil, err
	}
	it, err := buildPlan(queryPager, s.attached, s.a, eval, nil)
	if err != nil {
		closePager()
		return nil, err
	}
	if err := it.Open(ctx); err != nil {
		closePager()
		return nil, err
	}
	cols := queryColumnNames(s.a, s.conn.runtime)
	return &Rows{ctx: ctx, it: it, cols: cols, timeCols: queryTimeCols(s.a), closePager: closePager}, nil
}

// queryPager returns the page view used by an ordinary SELECT.  An explicit
// transaction already owns its read view; autocommit file queries instead
// capture the WAL index once and keep it for the Rows lifetime.
func (s *Stmt) queryPager(ctx context.Context) (pager.Pager, func(), error) {
	if s.conn.stmtTx != nil {
		return s.conn.stmtTx.AsReader(), func() {}, nil
	}
	if s.conn.openTx != nil {
		if s.conn.wpager != nil {
			return s.conn.openTx.AsReader(), func() {}, nil
		}
		return s.conn.pager, func() {}, nil
	}
	if s.conn.wpager == nil {
		return s.conn.pager, func() {}, nil
	}
	view, err := s.conn.wpager.Snapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	if view == nil {
		return s.conn.pager, func() {}, nil
	}
	return view, func() { _ = view.Close(context.Background()) }, nil
}

// pragmaCompatibilityValue implements connection-level SQLite pragmas whose
// value is part of the observable contract even when the corresponding
// optimizer/storage tuning is a no-op for CBS.
func pragmaCompatibilityValue(runtime *exec.Runtime, name, assignment string) *multiRowRows {
	defaults := map[string]int64{
		"analysis_limit": 0, "automatic_index": 1, "data_version": 1,
		"journal_size_limit": -1, "legacy_alter_table": 0,
		"max_page_count": 4294967294, "optimize": 0, "reverse_unordered_selects": 0,
		"stats": 0, "wal_autocheckpoint": 1000,
	}
	if _, ok := defaults[name]; !ok {
		return nil
	}
	if assignment != "" && name != "optimize" && name != "stats" {
		v, err := strconv.ParseInt(assignment, 10, 64)
		if err != nil && (name == "automatic_index" || name == "legacy_alter_table" || name == "reverse_unordered_selects") {
			v, err = pragmaBool(assignment)
		}
		if err != nil || v < 0 {
			return nil
		}
		runtime.SetPragma(name, format.Value{Kind: format.ValueInt, Int: v})
		return &multiRowRows{cols: []string{}, rows: [][]driver.Value{}}
	}
	if assignment != "" {
		return &multiRowRows{cols: []string{}, rows: [][]driver.Value{}}
	}
	value, ok := runtime.Pragma(name)
	if !ok {
		value = format.Value{Kind: format.ValueInt, Int: defaults[name]}
	}
	if name == "optimize" || name == "stats" {
		return &multiRowRows{cols: []string{}, rows: [][]driver.Value{}}
	}
	return &multiRowRows{cols: []string{name}, rows: [][]driver.Value{{value.Int}}}
}

func queryColumnNames(analyzed *analyzer.Analyzed, runtime *exec.Runtime) []string {
	cols := append([]string(nil), analyzed.OutputNames...)
	shortNames := true
	fullNames := false
	if value, ok := runtime.Pragma("short_column_names"); ok {
		shortNames = value.Int != 0
	}
	if value, ok := runtime.Pragma("full_column_names"); ok {
		fullNames = value.Int != 0
	}
	for i, result := range analyzed.OutputCols {
		if i >= len(cols) || result.Alias != "" {
			continue
		}
		ref, ok := result.Expr.(*ast.ColumnRef)
		if !ok || ref.Resolved == nil || ref.Resolved.Outer {
			continue
		}
		name := ref.Resolved.Name
		if name == "" {
			name = cols[i]
		}
		if ref.Resolved.TableIndex >= 0 && ref.Resolved.TableIndex < len(analyzed.Sources) {
			tableName := analyzed.Sources[ref.Resolved.TableIndex].Name
			if fullNames || !shortNames {
				cols[i] = tableName + "." + name
			}
		} else if fullNames || !shortNames {
			cols[i] = name
		}
	}
	return cols
}

// defaultValueSQL renders the literal subset retained losslessly in catalog
// metadata for PRAGMA table_info's dflt_value column.
func defaultValueSQL(expression ast.Expr) any {
	if expression == nil {
		return nil
	}
	if unary, ok := expression.(*ast.UnaryOp); ok && (unary.Op == "+" || unary.Op == "-") {
		if literal, ok := unary.Expr.(*ast.Literal); ok && (literal.Kind == ast.LitInt || literal.Kind == ast.LitFloat) {
			value := defaultValueSQL(literal)
			if text, ok := value.(string); ok {
				return unary.Op + text
			}
		}
		return nil
	}
	literal, ok := expression.(*ast.Literal)
	if !ok {
		return nil
	}
	switch literal.Kind {
	case ast.LitNull:
		return "NULL"
	case ast.LitInt, ast.LitTrue, ast.LitFalse:
		return strconv.FormatInt(literal.Int, 10)
	case ast.LitFloat:
		return strconv.FormatFloat(literal.Float, 'g', -1, 64)
	case ast.LitString:
		return "'" + strings.ReplaceAll(literal.Str, "'", "''") + "'"
	case ast.LitBlob:
		return "X'" + fmt.Sprintf("%X", []byte(literal.Str)) + "'"
	}
	return nil
}

func boolToInt64(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

func fkActionName(action ast.FKAction) string {
	switch action {
	case ast.FKCascade:
		return "CASCADE"
	case ast.FKRestrict:
		return "RESTRICT"
	case ast.FKSetNull:
		return "SET NULL"
	case ast.FKSetDefault:
		return "SET DEFAULT"
	default:
		return "NO ACTION"
	}
}

// tablePrimaryKeyOrdinals returns SQLite's 1-based primary-key ordering for
// PRAGMA table_info. It covers both column constraints and table constraints.
func tablePrimaryKeyOrdinals(table *analyzer.Table) map[int]int64 {
	ordinals := make(map[int]int64)
	for i, column := range table.Columns {
		if column.PrimaryKey {
			ordinals[i] = 1
		}
	}
	for _, constraint := range table.Constraints {
		if constraint.Kind != analyzer.ConstraintPrimaryKey {
			continue
		}
		keys := constraint.Keys
		if len(keys) == 0 {
			keys = make([]ast.IndexKey, len(constraint.Cols))
			for i, name := range constraint.Cols {
				keys[i].Column = name
			}
		}
		for position, key := range keys {
			for i, column := range table.Columns {
				if strings.EqualFold(column.Name, key.Column) {
					ordinals[i] = int64(position + 1)
					break
				}
			}
		}
	}
	return ordinals
}

func bindParams(args []driver.NamedValue) ([]format.Value, error) {
	out := make([]format.Value, 0, len(args))
	for _, a := range args {
		v, err := convertGoValue(a.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func convertGoValue(v any) (format.Value, error) {
	switch x := v.(type) {
	case nil:
		return format.Value{Kind: format.ValueNull}, nil
	case int64:
		return format.Value{Kind: format.ValueInt, Int: x}, nil
	case bool:
		if x {
			return format.Value{Kind: format.ValueInt, Int: 1}, nil
		}
		return format.Value{Kind: format.ValueInt, Int: 0}, nil
	case float64:
		return format.Value{Kind: format.ValueFloat, Float: x}, nil
	case string:
		return format.Value{Kind: format.ValueText, Bytes: []byte(x)}, nil
	case []byte:
		return format.Value{Kind: format.ValueBlob, Bytes: append([]byte(nil), x...)}, nil
	case time.Time:
		// SQLite has no native time type; bind like mattn/go-sqlite3 as a
		// text timestamp so values interoperate with sqlite3 CLI and other
		// drivers (mattn stores SQLiteTimestampFormats[0]).
		return format.Value{Kind: format.ValueText, Bytes: []byte(x.Format(sqliteTimestampFormats[0]))}, nil
	}
	return format.Value{}, fmt.Errorf("%w: unsupported parameter type %T", ErrUnsupported, v)
}

// countParamsQuery scans a query expression (SELECT or compound) for the
// largest positional placeholder index.
func countParamsQuery(q ast.Query) int {
	switch q := q.(type) {
	case *ast.SelectStmt:
		return countParams(q)
	case *ast.UnionStmt:
		max := 0
		members, _ := q.Members()
		for _, m := range members {
			max = maxInt(max, countParams(m))
		}
		var walker func(e ast.Expr)
		walker = func(e ast.Expr) {
			if p, ok := e.(*ast.Param); ok && p.Index > max {
				max = p.Index
			}
		}
		for _, ot := range q.OrderBy {
			walker(ot.Expr)
		}
		if q.Limit != nil {
			walker(q.Limit)
		}
		if q.Offset != nil {
			walker(q.Offset)
		}
		return max
	}
	return 0
}

// countParams scans a SELECT for the largest positional placeholder index.
func countParams(s *ast.SelectStmt) int {
	max := 0
	var walker func(e ast.Expr)
	walker = func(e ast.Expr) {
		switch v := e.(type) {
		case *ast.Param:
			if v.Index > max {
				max = v.Index
			}
		case *ast.UnaryOp:
			walker(v.Expr)
		case *ast.BinaryOp:
			walker(v.Left)
			walker(v.Right)
		case *ast.IsNullExpr:
			walker(v.Expr)
		case *ast.InListExpr:
			walker(v.Expr)
			for _, x := range v.Values {
				walker(x)
			}
		case *ast.BetweenExpr:
			walker(v.Expr)
			walker(v.Lower)
			walker(v.Upper)
		case *ast.LikeExpr:
			walker(v.Expr)
			walker(v.Pattern)
			walker(v.Escape)
		case *ast.MatchExpr:
			walker(v.Expr)
			walker(v.Pattern)
		case *ast.ParenExpr:
			walker(v.Expr)
		case *ast.FuncCall:
			for _, a := range v.Args {
				walker(a)
			}
		case *ast.CaseExpr:
			for i := range v.Whens {
				walker(v.Whens[i].When)
				walker(v.Whens[i].Then)
			}
			if v.Else != nil {
				walker(v.Else)
			}
		case *ast.IsDistinctFromExpr:
			walker(v.Left)
			walker(v.Right)
		case *ast.ExistsExpr:
			countWalkQuery(walker, v.Query, &max)
		case *ast.SubqueryExpr:
			countWalkQuery(walker, v.Query, &max)
		}
	}
	for _, rc := range s.Cols {
		if rc.Expr != nil {
			walker(rc.Expr)
		}
	}
	if s.Where != nil {
		walker(s.Where)
	}
	for _, g := range s.GroupBy {
		walker(g)
	}
	if s.Having != nil {
		walker(s.Having)
	}
	for _, ot := range s.OrderBy {
		walker(ot.Expr)
	}
	if s.Limit != nil {
		walker(s.Limit)
	}
	if s.Offset != nil {
		walker(s.Offset)
	}
	return max
}

// ---- Rows ---------------------------------------------------------------

// Rows is the result set.
type Rows struct {
	ctx  context.Context
	it   exec.Iterator
	cols []string
	// timeCols[i] marks output column i as a SQLite timestamp/datetime/
	// date column, whose TEXT/INTEGER values are surfaced as time.Time
	// (mirroring mattn/go-sqlite3's decltype-driven conversion).
	timeCols   []bool
	closePager func()
	closed     bool
}

var _ driver.Rows = (*Rows)(nil)

func (r *Rows) Columns() []string { return r.cols }

func (r *Rows) Close() (err error) {
	defer func() { err = resultError("close rows", err) }()
	if r.closed {
		return nil
	}
	r.closed = true
	err = r.it.Close(r.ctx)
	if r.closePager != nil {
		r.closePager()
	}
	return err
}

func (r *Rows) Next(dest []driver.Value) (err error) {
	defer func() { err = resultError("step row", err) }()
	row, err := r.it.Next(r.ctx)
	if err != nil {
		return err
	}
	if row == nil {
		if err := r.Close(); err != nil {
			return err
		}
		return io.EOF
	}
	for i, v := range row.Values {
		if i >= len(dest) {
			break
		}
		if i < len(r.timeCols) && r.timeCols[i] {
			dest[i] = datetimeToGo(v)
			continue
		}
		dest[i] = valueToGo(v)
	}
	return nil
}

// ---- Tx -----------------------------------------------------------------

// Tx implements driver.Tx for explicit transactions (BEGIN/COMMIT/ROLLBACK).
type Tx struct{ conn *Conn }

func (t *Tx) Commit() (err error) {
	defer func() { err = resultError("commit", err) }()
	t.conn.mu.Lock()
	defer t.conn.mu.Unlock()
	tx := t.conn.openTx
	if tx == nil {
		return errors.New("cbs: no transaction to commit")
	}
	// Read-only transactions only release their captured read view.  They
	// must not validate/write/drain WAL state as part of COMMIT.
	if !tx.IsWrite() {
		if err := tx.Commit(context.Background()); err != nil {
			return fmt.Errorf("cbs: COMMIT read-only: %w", err)
		}
		t.conn.openTx = nil
		t.conn.clearTransactionRuntime()
		return nil
	}
	ctx := context.Background()
	if err := t.conn.validateForeignKeys(ctx, tx); err != nil {
		return err
	}
	before, _ := t.conn.pager.DataVersion(ctx)
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("cbs: COMMIT failed: %w", err)
	}
	t.conn.recordOwnCommit(ctx, before)
	t.conn.openTx = nil
	t.conn.clearTransactionRuntime()
	if t.conn.cbs != nil {
		if err := t.conn.drainWALToCBS(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (c *Conn) validateForeignKeys(ctx context.Context, tx *pager.Tx) error {
	enabled, _ := c.runtime.Pragma("foreign_keys")
	if enabled.Int == 0 {
		return nil
	}
	if err := exec.ValidateForeignKeys(ctx, tx, exec.WrapCatalog(c.catalog)); err != nil {
		return fmt.Errorf("cbs: COMMIT failed: %w", err)
	}
	return nil
}

func (t *Tx) Rollback() (err error) {
	defer func() { err = resultError("rollback", err) }()
	t.conn.mu.Lock()
	defer t.conn.mu.Unlock()
	if t.conn.openTx == nil {
		return errors.New("cbs: no transaction to rollback")
	}
	// Read-only transactions are no-ops.
	if t.conn.wpager != nil {
		_ = t.conn.openTx.Rollback()
	}
	t.conn.openTx = nil
	t.conn.clearTransactionRuntime()
	return nil
}

// countWalkQuery walks a query expression (plain SELECT or compound) for
// parameter placeholders using the provided walker function.
func countWalkQuery(walker func(ast.Expr), q ast.Query, max *int) {
	switch q := q.(type) {
	case *ast.SelectStmt:
		countWalkSelect(walker, q, max)
	case *ast.UnionStmt:
		members, _ := q.Members()
		for _, m := range members {
			countWalkSelect(walker, m, max)
		}
		for _, ot := range q.OrderBy {
			walker(ot.Expr)
		}
		if q.Limit != nil {
			walker(q.Limit)
		}
		if q.Offset != nil {
			walker(q.Offset)
		}
		if q.With != nil {
			for _, cte := range q.With.CTEs {
				countWalkQuery(walker, cte.Query, max)
				if cte.RecursiveQuery != nil {
					countWalkQuery(walker, cte.RecursiveQuery, max)
				}
			}
		}
	}
}

// countWalkSelect walks a SELECT for parameter placeholders using the
// provided walker function. Used by countParams to recurse into subqueries.
func countWalkSelect(walker func(ast.Expr), s *ast.SelectStmt, max *int) {
	for _, rc := range s.Cols {
		if rc.Expr != nil {
			walker(rc.Expr)
		}
	}
	if s.Where != nil {
		walker(s.Where)
	}
	for _, g := range s.GroupBy {
		walker(g)
	}
	if s.Having != nil {
		walker(s.Having)
	}
	for _, ot := range s.OrderBy {
		walker(ot.Expr)
	}
	if s.Limit != nil {
		walker(s.Limit)
	}
	if s.Offset != nil {
		walker(s.Offset)
	}
	if s.With != nil {
		for _, cte := range s.With.CTEs {
			countWalkQuery(walker, cte.Query, max)
			if cte.RecursiveQuery != nil {
				countWalkQuery(walker, cte.RecursiveQuery, max)
			}
		}
	}
}

// integrityCheck walks the database structure and reports problems:
// header sanity, page accounting, and a full b-tree traversal of every
// table and index root page. A clean database yields no problems.
func integrityCheck(ctx context.Context, pg pager.Pager, hdr *format.DBHeader, cat *analyzer.Catalog) []string {
	var problems []string
	if hdr.PageSize < 512 || hdr.PageSize > 65536 || hdr.PageSize&(hdr.PageSize-1) != 0 {
		problems = append(problems, fmt.Sprintf("Page size is %d - should be a power of two between 512 and 65536", hdr.PageSize))
	}
	// Walk every table and index root page.
	indexRoots := make(map[pager.PageNo]bool)
	tableRoots := make(map[pager.PageNo]bool)
	tableRoots[1] = true // sqlite_schema
	for _, tbl := range cat.Tables() {
		if tbl.RootPage > 0 {
			tableRoots[pager.PageNo(tbl.RootPage)] = true
		}
		for _, idx := range tbl.Indexes {
			if idx.RootPage > 0 {
				indexRoots[pager.PageNo(idx.RootPage)] = true
			}
		}
	}
	for root := range tableRoots {
		cur := btree.NewTableCursor(pg, root)
		if err := cur.First(ctx); err != nil {
			problems = append(problems, fmt.Sprintf("Page %d: btree open failed: %v", root, err))
			continue
		}
		count := 0
		for cur.Valid() {
			count++
			if err := cur.Next(ctx); err != nil {
				problems = append(problems, fmt.Sprintf("Page %d: btree traversal failed at row %d: %v", root, count, err))
				break
			}
		}
		cur.Close()
	}
	for root := range indexRoots {
		cur := btree.NewIndexCursor(pg, root)
		if err := cur.First(ctx); err != nil {
			problems = append(problems, fmt.Sprintf("Page %d: index btree open failed: %v", root, err))
			continue
		}
		count := 0
		for cur.Valid() {
			count++
			if err := cur.Next(ctx); err != nil {
				problems = append(problems, fmt.Sprintf("Page %d: index traversal failed at row %d: %v", root, count, err))
				break
			}
		}
		cur.Close()
	}
	// Freelist consistency.
	if hdr.FreelistPages > 0 && hdr.FreelistTrunk != 0 {
		if _, err := pg.ReadPage(ctx, pager.PageNo(hdr.FreelistTrunk)); err != nil {
			problems = append(problems, fmt.Sprintf("unable to read freelist trunk page %d", hdr.FreelistTrunk))
		}
	}
	return problems
}

// loadVirtualTable recreates a virtual table from its stored
// CREATE VIRTUAL TABLE statement. Returns the module instance, module
// name and columns, or ok=false when the statement is not a virtual
// table.
func loadVirtualTable(sql string) (vtab.Table, string, []analyzer.Column, bool) {
	upper := strings.ToUpper(strings.TrimSpace(sql))
	if !strings.HasPrefix(upper, "CREATE VIRTUAL TABLE") {
		return nil, "", nil, false
	}
	stmts, err := sqlparser.Parse(sql)
	if err != nil || len(stmts) != 1 {
		return nil, "", nil, false
	}
	cvt, ok := stmts[0].(*ast.CreateVirtualTableStmt)
	if !ok {
		return nil, "", nil, false
	}
	mod, ok := vtab.Registry[strings.ToLower(cvt.Module)]
	if !ok {
		return nil, "", nil, false
	}
	args := append([]string{cvt.Name}, cvt.Args...)
	tbl, err := mod.Create(args)
	if err != nil {
		return nil, "", nil, false
	}
	sch := tbl.Schema()
	cols := make([]analyzer.Column, len(sch.Names))
	for i, name := range sch.Names {
		aff := analyzer.AffinityText
		if i < len(sch.Affinity) {
			switch strings.ToUpper(sch.Affinity[i]) {
			case "INTEGER":
				aff = analyzer.AffinityInteger
			case "REAL":
				aff = analyzer.AffinityReal
			case "BLOB":
				aff = analyzer.AffinityBlob
			}
		}
		cols[i] = analyzer.Column{Name: name, Affinity: aff}
	}
	return tbl, strings.ToLower(cvt.Module), cols, true
}
