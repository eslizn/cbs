// Package driver implements database/sql/driver for the "sqlite" driver.
//
// DSN routing:
//
//	s3://key:secret@region.host/bucket?db=app.db             → CBS S3 backend
//	s3:///path/to/container?db=app.db&mode=rwc                → CBS FS backend (create if missing)
//	tcb://user:password@endpoint/bucket/db[/prefix] → CloudBase
//	gcs://bucket/prefix?db=app.db&access_token=...              → GCS backend
//	azure://account/container/prefix?db=app.db&account_key=...  → Azure backend
//	/path/to/file.db                                          → local SQLite file (default rwc)
//	:memory:                                                  → in-memory database
//	/path/to/file.db?mode=rw                                  → local SQLite (rw, must exist)
//	/path/to/file.db?mode=rwc                                 → local SQLite (rwc, create if missing)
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
	"sync/atomic"
	"time"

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
	mu  sync.Mutex
	// sharedCache holds the block cache shared across all Conns opened from
	// this Connector (keyed lazily once the container block size is known).
	sharedCache sharedBlockCache
}

func (c *Connector) Driver() driver.Driver { return &Driver{} }

func (c *Connector) Connect(ctx context.Context) (conn driver.Conn, err error) {
	defer func() { err = resultError("connect", err) }()
	return openConnWithConnector(ctx, c.dsn, c)
}

// DSN is a parsed connection string.
type DSN struct {
	IsCBS bool // true when the DSN uses a CBS object-storage scheme

	Path string // CBS: container directory or S3 bucket prefix; local: file path
	DB   string // the dbname inside the manifest (CBS only)
	Mode string // "rwc" (default, create if missing) | "rw" (must exist) | "ro" (read-only)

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

	// CBS tuning parameters (optional; zero values keep defaults).
	CacheSlots    int           // max cached block slots (default 64)
	CacheSize     int64         // max cached bytes (overrides CacheSlots when > 0)
	NRequest      int           // parallel block upload/transfer workers (default 10, max 32)
	PollInterval  time.Duration // min interval between implicit manifest checks (default 0)
	AutoUpload    bool          // upload local WAL to cloud on commit (default true)
	autoUploadSet bool
	HTTPTimeout   time.Duration // per-request HTTP client timeout (0 = backend default)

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

// String returns RedactedString so formatting a *DSN never leaks credentials.
func (d *DSN) String() string {
	return d.RedactedString()
}

// RedactedString returns a human-readable summary of d with all secret
// credentials replaced by "REDACTED".
func (d *DSN) RedactedString() string {
	if d == nil {
		return "<nil>"
	}
	if !d.IsCBS {
		if d.Memory {
			return ":memory:"
		}
		return fmt.Sprintf("%s?mode=%s", d.Path, d.Mode)
	}
	var parts []string
	switch {
	case d.GCSBucket != "":
		parts = append(parts, "scheme=gcs", "bucket="+d.GCSBucket)
		if d.GCSAccessToken != "" {
			parts = append(parts, "access_token=REDACTED")
		}
	case d.AzureAccountName != "":
		parts = append(parts, "scheme=azure", "account="+d.AzureAccountName, "container="+d.AzureContainer)
		if d.AzureAccountKey != "" {
			parts = append(parts, "account_key=REDACTED")
		}
	case d.CloudBaseBucketID != "" || d.CloudBaseEnvID != "":
		parts = append(parts, "scheme=tcb", "bucket="+d.CloudBaseBucketID)
		if d.CloudBaseSecretID != "" {
			parts = append(parts, "secret_id="+d.CloudBaseSecretID)
		}
		if d.CloudBaseSecretKey != "" {
			parts = append(parts, "secret_key=REDACTED")
		}
		if d.CloudBaseAccessToken != "" {
			parts = append(parts, "access_token=REDACTED")
		}
	case d.Bucket != "":
		parts = append(parts, "scheme=s3", "endpoint="+d.Endpoint, "bucket="+d.Bucket)
		if d.AWSAccessKeyID != "" {
			parts = append(parts, "access_key_id="+d.AWSAccessKeyID)
		}
		if d.AWSSecretKey != "" {
			parts = append(parts, "secret_key=REDACTED")
		}
		if d.AWSSessionToken != "" {
			parts = append(parts, "session_token=REDACTED")
		}
	default:
		parts = append(parts, "scheme=fs", "path="+d.Path)
	}
	if d.DB != "" {
		parts = append(parts, "db="+d.DB)
	}
	if d.Mode != "" {
		parts = append(parts, "mode="+d.Mode)
	}
	if d.DaemonAuth != "" {
		parts = append(parts, "daemon_auth=REDACTED")
	}
	return strings.Join(parts, " ")
}

// sanitizeURLError strips the raw URL (which may carry embedded secrets)
// from a *url.Error before surfacing it to callers.
func sanitizeURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err
	}
	return err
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
	if strings.HasPrefix(s, "file:") {
		return parseLocalDSN(s)
	}
	if strings.Contains(s, "://") {
		return nil, fmt.Errorf("%w: unsupported storage scheme", ErrInvalidDSN)
	}
	return parseLocalDSN(s)
}

func parseGCSDSN(s string) (*DSN, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDSN, sanitizeURLError(err))
	}
	q := u.Query()
	d := &DSN{IsCBS: true, DB: q.Get("db"), Mode: q.Get("mode"), GCSBucket: u.Host, GCSAccessToken: q.Get("access_token"), CacheDir: q.Get("cache_dir")}
	if d.Mode == "" {
		if q.Get("daemon") != "" {
			d.Mode = "ro"
		} else {
			d.Mode = "rwc"
		}
	}
	if err := validateMode(d.Mode); err != nil {
		return nil, err
	}
	if err := parseDaemonOptions(d, q); err != nil {
		return nil, err
	}
	if err := parseCBSOptions(d, q); err != nil {
		return nil, err
	}
	d.KeyPrefix = strings.Trim(strings.TrimPrefix(u.Path, "/"), "/")
	if d.GCSBucket == "" || d.DB == "" || (d.GCSAccessToken == "" && (d.DaemonDir == "" || d.DaemonAuth == "")) {
		return nil, fmt.Errorf("%w: gcs DSN requires bucket, db and access_token", ErrInvalidDSN)
	}
	return d, nil
}

func parseAzureDSN(s string) (*DSN, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDSN, sanitizeURLError(err))
	}
	q := u.Query()
	d := &DSN{IsCBS: true, DB: q.Get("db"), Mode: q.Get("mode"), AzureAccountName: u.Host, AzureAccountKey: q.Get("account_key"), CacheDir: q.Get("cache_dir")}
	if d.Mode == "" {
		if q.Get("daemon") != "" {
			d.Mode = "ro"
		} else {
			d.Mode = "rwc"
		}
	}
	if err := validateMode(d.Mode); err != nil {
		return nil, err
	}
	if err := parseDaemonOptions(d, q); err != nil {
		return nil, err
	}
	if err := parseCBSOptions(d, q); err != nil {
		return nil, err
	}
	d.AzureContainer, d.KeyPrefix = splitPathFirstSegment(u.Path)
	if d.AzureAccountName == "" || d.AzureContainer == "" || d.DB == "" || (d.AzureAccountKey == "" && (d.DaemonDir == "" || d.DaemonAuth == "")) {
		return nil, fmt.Errorf("%w: azure DSN requires account, container, db and account_key", ErrInvalidDSN)
	}
	return d, nil
}

// parseCloudBaseDSN handles:
// tcb://[secret-id:secret-key@]<endpoint>/<bucket-id>/<db>[/<key-prefix>]
func parseCloudBaseDSN(s string) (*DSN, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDSN, sanitizeURLError(err))
	}
	q := u.Query()
	d := &DSN{IsCBS: true, Mode: q.Get("mode")}
	if d.Mode == "" {
		d.Mode = "rwc"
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
	if err := parseCBSOptions(d, q); err != nil {
		return nil, err
	}
	return d, nil
}

// parseCBSDSN handles s3://... URLs (CBS container protocol).
func parseCBSDSN(s string) (*DSN, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDSN, sanitizeURLError(err))
	}
	q := u.Query()
	d := &DSN{IsCBS: true, DB: q.Get("db")}
	d.Mode = q.Get("mode")
	if d.Mode == "" {
		if q.Get("daemon") != "" {
			d.Mode = "ro"
		} else {
			d.Mode = "rwc"
		}
	}
	return parseNewDSN(d, u, q)
}

// parseLocalDSN handles plain file paths, file: URIs, and :memory:.
func parseLocalDSN(s string) (*DSN, error) {
	path := s
	mode := "rwc"
	idx := strings.IndexByte(s, '?')
	hasQuery := idx >= 0
	if hasQuery {
		path = s[:idx]
		for _, kv := range strings.Split(s[idx+1:], "&") {
			switch kv {
			case "mode=rw":
				mode = "rw"
			case "mode=rwc":
				mode = "rwc"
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
	isFileURI := false
	if strings.HasPrefix(path, "file://") {
		isFileURI = true
		rest := strings.TrimPrefix(path, "file://")
		switch {
		case strings.HasPrefix(rest, "/"):
			path = rest
		case strings.HasPrefix(strings.ToLower(rest), "localhost/"):
			path = rest[len("localhost"):]
		default:
			return nil, fmt.Errorf("%w: unsupported file URI host", ErrInvalidDSN)
		}
		path = normalizeCBSFSPath(path)
	} else if strings.HasPrefix(path, "file:") {
		isFileURI = true
		path = strings.TrimPrefix(path, "file:")
	}
	if isFileURI {
		u, err := url.PathUnescape(path)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid file URI path escape: %v", ErrInvalidDSN, err)
		}
		path = u
	} else if hasQuery {
		if u, err := url.PathUnescape(path); err == nil {
			path = u
		}
	}
	if path == ":memory:" {
		return &DSN{Path: ":memory:", Mode: "rwc", Memory: true}, nil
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
	if err := parseCBSOptions(d, q); err != nil {
		return nil, err
	}
	return d, nil
}

func parseCBSOptions(d *DSN, q url.Values) error {
	d.AutoUpload = true
	if raw := strings.TrimSpace(q.Get("cache_slots")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return fmt.Errorf("%w: invalid cache_slots %q", ErrInvalidDSN, raw)
		}
		d.CacheSlots = v
	}
	if raw := strings.TrimSpace(q.Get("cache_size")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v <= 0 {
			return fmt.Errorf("%w: invalid cache_size %q", ErrInvalidDSN, raw)
		}
		d.CacheSize = v
	}
	if raw := strings.TrimSpace(q.Get("nrequest")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return fmt.Errorf("%w: invalid nrequest %q", ErrInvalidDSN, raw)
		}
		if v > 32 {
			v = 32
		}
		d.NRequest = v
	}
	if raw := strings.TrimSpace(q.Get("poll_interval")); raw != "" {
		dur, err := parseDurationOrUnit(raw, time.Millisecond)
		if err != nil || dur < 0 {
			return fmt.Errorf("%w: invalid poll_interval %q", ErrInvalidDSN, raw)
		}
		d.PollInterval = dur
	}
	if raw := strings.TrimSpace(q.Get("autoupload")); raw != "" {
		switch strings.ToLower(raw) {
		case "1", "true", "on", "yes":
			d.AutoUpload = true
			d.autoUploadSet = true
		case "0", "false", "off", "no":
			d.AutoUpload = false
			d.autoUploadSet = true
		default:
			return fmt.Errorf("%w: invalid autoupload %q", ErrInvalidDSN, raw)
		}
	}
	if raw := strings.TrimSpace(q.Get("http_timeout")); raw != "" {
		dur, err := parseDurationOrUnit(raw, time.Second)
		if err != nil || dur < 0 {
			return fmt.Errorf("%w: invalid http_timeout %q", ErrInvalidDSN, raw)
		}
		d.HTTPTimeout = dur
	}
	return nil
}

func parseDurationOrUnit(raw string, unit time.Duration) (time.Duration, error) {
	if d, err := time.ParseDuration(raw); err == nil {
		return d, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, err
	}
	return time.Duration(n) * unit, nil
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
	d.AWSSessionToken = q.Get("session_token")
	d.CacheDir = q.Get("cache_dir")
	if err := parseDaemonOptions(d, q); err != nil {
		return nil, err
	}
	if err := parseCBSOptions(d, q); err != nil {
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
	case "ro", "rw", "rwc":
		return nil
	}
	return fmt.Errorf("%w: unknown mode %q (want ro/rw/rwc)", ErrInvalidDSN, mode)
}

func modeIsWritable(mode string) bool {
	return mode == "rw" || mode == "rwc"
}

func modeAllowsCreate(mode string) bool {
	return mode == "rwc"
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
	localFile       vfs.File
	memFile         *membuf.File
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

	// inPrepare tracks active PrepareContext invocations on this connection so
	// reentrant DDL (e.g. from a virtual table callback) is blocked (SQLite 3.55.0).
	inPrepare atomic.Int32
	// defensive mirrors SQLITE_DBCONFIG_DEFENSIVE (default false, matching
	// SQLite's library default). When enabled, shadow tables are protected
	// from direct CREATE INDEX / ALTER TABLE / DROP TABLE / CREATE TRIGGER.
	defensive atomic.Bool
	// activeMu guards activeWriters, tracking tables currently being written
	// by DML statements on this connection so concurrent DDL is rejected.
	activeMu           sync.Mutex
	activeWriters      map[string]int
	daemonReadLocks    int
	skipNextStmtReload bool
}

func (c *Conn) isDaemon() bool {
	return c.cbs != nil && c.cbs.backend == nil && c.cbs.cbsFile != nil
}

func (c *Conn) acquireDaemonReadLockLocked(ctx context.Context) error {
	if !c.isDaemon() {
		return nil
	}
	if c.daemonReadLocks == 0 {
		if err := c.cbs.cbsFile.Lock(ctx, vfs.SharedLock); err != nil {
			return err
		}
	}
	c.daemonReadLocks++
	return nil
}

func (c *Conn) releaseDaemonReadLockLocked() {
	if !c.isDaemon() || c.daemonReadLocks == 0 {
		return
	}
	c.daemonReadLocks--
	if c.daemonReadLocks == 0 {
		_ = c.cbs.cbsFile.Unlock(context.Background(), vfs.NoLock)
	}
}

func (c *Conn) acquireDaemonReadLock(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.acquireDaemonReadLockLocked(ctx)
}

func (c *Conn) releaseDaemonReadLock() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releaseDaemonReadLockLocked()
}

func (c *Conn) maybeReloadIfStale(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.skipNextStmtReload {
		c.skipNextStmtReload = false
		return nil
	}
	return c.reloadIfStaleOpts(ctx, false)
}

// SetDefensive toggles SQLITE_DBCONFIG_DEFENSIVE mode on this connection.
func (c *Conn) SetDefensive(on bool) {
	c.defensive.Store(on)
}

// Defensive reports whether SQLITE_DBCONFIG_DEFENSIVE mode is enabled.
func (c *Conn) Defensive() bool {
	return c.defensive.Load()
}

func (c *Conn) beginWriteTable(name string) func() {
	key := strings.ToLower(name)
	c.activeMu.Lock()
	if c.activeWriters == nil {
		c.activeWriters = make(map[string]int)
	}
	c.activeWriters[key]++
	c.activeMu.Unlock()
	return func() {
		c.activeMu.Lock()
		if n := c.activeWriters[key]; n <= 1 {
			delete(c.activeWriters, key)
		} else {
			c.activeWriters[key] = n - 1
		}
		c.activeMu.Unlock()
	}
}

func (c *Conn) guardDDL(targetTable string) error {
	if c.inPrepare.Load() > 0 {
		return errs.New(errs.Locked, "database schema is locked")
	}
	if targetTable != "" {
		key := strings.ToLower(targetTable)
		c.activeMu.Lock()
		writing := c.activeWriters[key] > 0
		c.activeMu.Unlock()
		if writing {
			return errs.New(errs.Locked, fmt.Sprintf("database table is locked: %s", targetTable))
		}
	}
	return nil
}

func (c *Conn) isShadowTable(name string) bool {
	if c.catalog == nil || name == "" {
		return false
	}
	for _, tbl := range c.catalog.Tables() {
		if !tbl.Virtual || tbl.VirtualTbl == nil {
			continue
		}
		if so, ok := tbl.VirtualTbl.(vtab.ShadowOwner); ok {
			for _, sh := range so.ShadowTables() {
				if strings.EqualFold(sh, name) {
					return true
				}
			}
		}
	}
	return false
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
	if c.wal != nil {
		if after := int64(c.wal.CurrentStamp().MxFrame); after > before {
			c.dataVersionOwnFrames += after - before
		}
		return
	}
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
	return openConnWithConnector(ctx, d, nil)
}

func openConnWithConnector(ctx context.Context, d *DSN, connector *Connector) (*Conn, error) {
	if !d.IsCBS {
		if d.Memory {
			return OpenMemory(ctx)
		}
		mode := d.Mode
		if mode == "" {
			mode = "rwc"
		}
		return OpenLocalFile(ctx, d.Path, mode)
	}
	if d.CloudBaseBucketID != "" {
		return openCBSCloudBaseWithConnector(ctx, d, connector)
	}
	if d.GCSBucket != "" {
		return openCBSGCSWithConnector(ctx, d, connector)
	}
	if d.AzureContainer != "" {
		return openCBSAzureWithConnector(ctx, d, connector)
	}
	if d.Bucket != "" {
		return openCBSS3WithConnector(ctx, d, connector)
	}
	return openCBSFsWithConnector(ctx, d, connector)
}

// OpenLocalFile opens a local SQLite database file directly, without the
// CBS container protocol. Used by the sqlite3 driver. The path is the
// absolute filesystem path; mode should be "ro", "rw" (must exist), or "rwc"
// (create if missing).
func OpenLocalFile(ctx context.Context, path, mode string) (*Conn, error) {
	return openLocalFileWithReserve(ctx, path, mode, 0)
}

func openLocalFileWithReserve(ctx context.Context, path, mode string, reserve uint8) (*Conn, error) {
	var flags vfs.OpenFlags
	switch mode {
	case "ro":
		flags = vfs.OpenReadOnly
	case "rw":
		flags = vfs.OpenReadWrite
	case "rwc":
		flags = vfs.OpenReadWrite | vfs.OpenCreate
	default:
		return nil, validateMode(mode)
	}
	v := osvfs.New("")
	f, err := v.Open(ctx, path, flags)
	if err != nil {
		return nil, err
	}
	writable := modeIsWritable(mode)
	pristine := writable
	first := make([]byte, format.HeaderSize)
	n, err := f.ReadAt(ctx, first, 0)
	if err != nil && !writable {
		_ = f.Close()
		return nil, err
	}
	var hdr *format.DBHeader
	if writable && (err != nil || n < format.HeaderSize) {
		hdr, err = initEmptyDBWithReserve(ctx, f, reserve)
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
		if writable {
			// A header already existed on disk: the database is not
			// fresh, so PRAGMA auto_vacuum can no longer take effect.
			pristine = false
		}
	}

	c := &Conn{hdr: hdr, runtime: exec.NewRuntime(), databasePath: path, pristine: pristine}
	if writable {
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
		c.localFile = f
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
	if writable && c.wal != nil && c.localFile != nil {
		c.mu.Lock()
		c.maybeAutoCheckpointLocalWAL(ctx)
		c.mu.Unlock()
	}
	return c, nil
}

type walCheckpointMode int

const (
	checkpointPassive walCheckpointMode = iota
	checkpointFull
	checkpointRestart
	checkpointTruncate
	checkpointNoop
)

func parseCheckpointMode(raw string) walCheckpointMode {
	s := strings.ToUpper(strings.Trim(strings.TrimSpace(raw), "'\""))
	switch s {
	case "FULL":
		return checkpointFull
	case "RESTART":
		return checkpointRestart
	case "TRUNCATE":
		return checkpointTruncate
	case "NOOP":
		return checkpointNoop
	default:
		return checkpointPassive
	}
}

func (c *Conn) checkpointLocalWAL(ctx context.Context, mode walCheckpointMode) (busy, logFrames, checkpointed int64, err error) {
	if c.wal == nil {
		return 0, -1, -1, nil
	}
	if mode == checkpointNoop {
		return 0, int64(c.wal.MxFrame()), 0, nil
	}
	if c.cbs != nil {
		if c.wal.MxFrame() > 0 {
			if dErr := c.drainWALToCBS(ctx); dErr != nil {
				return 0, 0, 0, dErr
			}
		}
		return 0, 0, 0, nil
	}
	if c.localFile == nil {
		return 0, 0, 0, nil
	}
	logFrames = int64(c.wal.MxFrame())
	if logFrames == 0 {
		if mode == checkpointTruncate && c.openTx == nil && c.stmtTx == nil && c.wal.ActiveSnapshots() == 0 {
			if rErr := c.wal.ResetWithTruncate(ctx, true); rErr != nil {
				return 0, 0, 0, rErr
			}
		}
		return 0, 0, 0, nil
	}
	if c.openTx != nil || c.stmtTx != nil || c.wal.ActiveSnapshots() > 0 {
		return 1, logFrames, 0, nil
	}

	pages := c.wal.CommittedPages()
	sort.Slice(pages, func(i, j int) bool { return pages[i] < pages[j] })
	dbPages := c.wal.CommittedSize()
	pageSize := int(c.hdr.PageSize)

	var (
		wrotePage1 bool
		page1Buf   []byte
	)
	for _, pn := range pages {
		if dbPages > 0 && pn > dbPages {
			continue
		}
		buf, ok, rErr := c.wal.Read(ctx, pn)
		if rErr != nil {
			return 0, logFrames, 0, rErr
		}
		if !ok {
			continue
		}
		off := int64(pn-1) * int64(pageSize)
		if _, wErr := c.localFile.WriteAt(ctx, buf, off); wErr != nil {
			return 0, logFrames, 0, wErr
		}
		if pn == 1 {
			wrotePage1 = true
			page1Buf = append([]byte(nil), buf...)
		}
	}

	// Synchronize Page 1 header DBSizePages / FileChangeCounter / VersionValidFor
	// so external SQLite readers (e.g. sqlite3 CLI) agree on file size after WAL reset.
	targetPages := dbPages
	if targetPages == 0 && pageSize > 0 {
		if sz, szErr := c.localFile.FileSize(ctx); szErr == nil && sz >= int64(pageSize) {
			targetPages = uint32(sz / int64(pageSize))
		}
	}
	if targetPages > 0 && pageSize >= format.HeaderSize {
		if !wrotePage1 {
			page1Buf = make([]byte, pageSize)
			if _, rErr := c.localFile.ReadAt(ctx, page1Buf, 0); rErr != nil {
				return 0, logFrames, 0, rErr
			}
		}
		if len(page1Buf) == pageSize {
			curDBSize := binary.BigEndian.Uint32(page1Buf[28:32])
			if !wrotePage1 || curDBSize != targetPages {
				curChange := binary.BigEndian.Uint32(page1Buf[24:28])
				newChange := curChange + 1
				binary.BigEndian.PutUint32(page1Buf[24:28], newChange)
				binary.BigEndian.PutUint32(page1Buf[28:32], targetPages)
				binary.BigEndian.PutUint32(page1Buf[92:96], newChange)
				if _, wErr := c.localFile.WriteAt(ctx, page1Buf, 0); wErr != nil {
					return 0, logFrames, 0, wErr
				}
				c.hdr.DBSizePages = targetPages
				c.hdr.FileChangeCounter = newChange
				c.hdr.VersionValidFor = newChange
			}
		}
	}

	if dbPages > 0 {
		wantSize := int64(dbPages) * int64(pageSize)
		if curSize, szErr := c.localFile.FileSize(ctx); szErr == nil && curSize > wantSize {
			if tErr := c.localFile.Truncate(ctx, wantSize); tErr != nil {
				return 0, logFrames, 0, tErr
			}
		}
	}

	// Strictly sync main DB file BEFORE resetting/truncating the WAL so a crash
	// mid-checkpoint preserves the full WAL for idempotent replay.
	if sErr := c.localFile.Sync(ctx, vfs.SyncFull); sErr != nil {
		return 0, logFrames, 0, sErr
	}

	prevDV, _ := c.dataVersion(ctx)
	if rErr := c.wal.ResetWithTruncate(ctx, mode == checkpointTruncate); rErr != nil {
		return 0, logFrames, 0, rErr
	}
	if c.wpager != nil {
		c.wpager.InvalidateCache()
	}
	c.dataVersionOwnFrames = -prevDV
	return 0, logFrames, logFrames, nil
}

func (c *Conn) maybeAutoCheckpointLocalWAL(ctx context.Context) {
	if c.cbs != nil || c.wal == nil || c.localFile == nil {
		return
	}
	if c.openTx != nil || c.stmtTx != nil || c.wal.ActiveSnapshots() > 0 {
		return
	}
	threshold := int64(1000)
	if v, ok := c.runtime.Pragma("wal_autocheckpoint"); ok {
		threshold = v.Int
	}
	if threshold <= 0 {
		return
	}
	if int64(c.wal.MxFrame()) >= threshold {
		_, _, _, _ = c.checkpointLocalWAL(ctx, checkpointTruncate)
	}
}

// OpenMemory creates an in-memory database backed entirely by membuf.File
// buffers — no disk I/O, no temp files, no CBS container protocol. Used for
// the :memory: DSN.
//
// Uses DirectWrite mode: dirty pages are written straight to the membuf
// on commit, bypassing WAL framing, checksums, and commit markers. Since
// the database is ephemeral (process-scoped), crash recovery is irrelevant.
func OpenMemory(ctx context.Context) (*Conn, error) {
	return openMemoryWithReserve(ctx, 0)
}

func openMemoryWithReserve(ctx context.Context, reserve uint8) (*Conn, error) {
	// Main database file in memory, pre-sized to one page.
	mf := membuf.NewRW(format.DefaultPageSize)

	hdr, err := initEmptyDBWithReserve(ctx, mf, reserve)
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
		memFile: mf,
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
	return initEmptyDBWithReserve(ctx, f, 0)
}

func initEmptyDBWithReserve(ctx context.Context, f vfs.File, reserve uint8) (*format.DBHeader, error) {
	const pageSize = format.DefaultPageSize
	hdr := &format.DBHeader{
		PageSize:        pageSize,
		WriteVersion:    format.FileFormatWAL,
		ReadVersion:     format.FileFormatWAL,
		ReservedPerPage: reserve,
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
		// CellContentStart = usable page size (pageSize - reserve).
		ps := uint16(pageSize - int(reserve))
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

// isClosed reports whether the connection has been closed, safely acquiring c.mu.
func (c *Conn) isClosed() bool {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	return closed
}

// activeReadPager returns the pager view that observes uncommitted writes of
// the current statement or explicit transaction, falling back to c.pager.
func (c *Conn) activeReadPager() pager.Pager {
	if c.stmtTx != nil {
		return c.stmtTx.AsReader()
	}
	if c.openTx != nil && c.wpager != nil {
		return c.openTx.AsReader()
	}
	return c.pager
}

// reloadCatalog reloads the connection's catalog from source while preserving
// connection-scoped TEMP tables/views, ATTACHed databases, management/KV
// virtual tables, and optionally live virtual table instances.
func (c *Conn) reloadCatalog(ctx context.Context, source pager.Pager, preserveVtab bool) error {
	newCat, err := loadCatalog(ctx, source, c.hdr, c.vtabShadowStore())
	if err != nil {
		return err
	}
	if c.catalog != nil {
		newCat.TempTables = c.catalog.TempTables
		newCat.TempViews = c.catalog.TempViews
		if preserveVtab {
			for _, old := range c.catalog.Tables() {
				if old.Virtual && old.VirtualTbl != nil {
					if nt := newCat.Lookup(old.Name); nt != nil && nt.Virtual {
						nt.VirtualTbl = old.VirtualTbl
					}
				}
			}
		}
	}
	if len(c.attached) > 0 {
		newCat.AttachedDBs = make(map[string]*analyzer.Catalog, len(c.attached))
		for k, adb := range c.attached {
			if adb != nil && adb.catalog != nil {
				newCat.AttachedDBs[k] = adb.catalog
			}
		}
	}
	installManagementTables(newCat, c.management)
	if c.cbs != nil {
		installKVTable(newCat, c.cbs.kvStore)
	}
	c.catalog = newCat
	c.schemaVersion++
	return nil
}

// ReadHandle returns a pager facade that includes dirty (uncommitted)
// pages of the current statement or explicit transaction.
func (st connVtabStore) ReadHandle() pager.Pager {
	return st.c.activeReadPager()
}

// ShadowRoot returns the btree root page of a shadow table.
func (st connVtabStore) ShadowRoot(name string) (int64, bool) {
	tbl := st.c.catalog.Lookup(name)
	if tbl == nil || tbl.Virtual {
		return 0, false
	}
	return int64(tbl.RootPage), true
}

// ExternalContentLayout resolves physical column indices and content_rowid
// layout for an FTS5 external content table.
func (st connVtabStore) ExternalContentLayout(tblName string, cols []string, rowidCol string) (int64, []int, int, bool) {
	tbl := st.c.catalog.Lookup(tblName)
	if tbl == nil || tbl.Virtual || tbl.WithoutRowID {
		return 0, nil, 0, false
	}
	alias := analyzer.RowIDAlias(tbl)
	diskOrd := make([]int, len(tbl.Columns))
	nextOrd := 0
	for i, col := range tbl.Columns {
		if col.Generated != nil && !col.GeneratedStored {
			diskOrd[i] = -2
			continue
		}
		diskOrd[i] = nextOrd
		nextOrd++
	}
	resolveCol := func(name string) int {
		for i, col := range tbl.Columns {
			if strings.EqualFold(col.Name, name) {
				if i == alias {
					return -1
				}
				return diskOrd[i]
			}
		}
		if strings.EqualFold(name, "rowid") || strings.EqualFold(name, "_rowid_") || strings.EqualFold(name, "oid") {
			return -1
		}
		return -2
	}
	rowidIdx := -1
	if rowidCol != "" {
		rowidIdx = resolveCol(rowidCol)
	}
	colIdxs := make([]int, len(cols))
	for i, c := range cols {
		colIdxs[i] = resolveCol(c)
	}
	return int64(tbl.RootPage), colIdxs, rowidIdx, true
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
	c.inPrepare.Add(1)
	defer c.inPrepare.Add(-1)
	if err := c.reloadIfStaleOpts(ctx, false); err != nil {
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
		out.nArgs = countDeleteParams(s)
	case *ast.ExplainStmt:
		out.nArgs = countExplainParams(s)
	case *ast.CreateTableStmt:
		if s.AsSelect != nil {
			out.nArgs = countParamsQuery(s.AsSelect)
		}
	case *ast.DropTableStmt, *ast.DropIndexStmt, *ast.DropViewStmt, *ast.DropTriggerStmt, *ast.CreateIndexStmt, *ast.AlterTableStmt, *ast.CreateViewStmt, *ast.CreateTriggerStmt, *ast.BeginStmt, *ast.CommitStmt, *ast.RollbackStmt, *ast.SavepointStmt, *ast.PragmaStmt, *ast.VacuumStmt, *ast.CreateVirtualTableStmt, *ast.AttachStmt, *ast.DetachStmt, *ast.AnalyzeStmt, *ast.ReindexStmt:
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
	prevCat, prevAtt := s.catalog, s.attached
	s.catalog = s.conn.catalog
	s.attached = s.conn.attached
	// Re-analyze SELECT / UNION queries against current catalog.
	switch p := parsed.(type) {
	case *ast.SelectStmt:
		a, err := analyzer.Analyze(p, s.conn.catalog)
		if err != nil {
			s.catalog = prevCat
			s.attached = prevAtt
			return err
		}
		s.stmt = p
		s.a = a
		s.raw = parsed
		s.nArgs = countParams(p)
	case *ast.UnionStmt:
		s.union = p
		s.raw = parsed
		s.nArgs = countUnionParams(p)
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
			s.nArgs = countDeleteParams(p)
		case *ast.CreateTableStmt:
			if p.AsSelect != nil {
				s.nArgs = countParamsQuery(p.AsSelect)
			}
		}
	}
	// Update snapshot.
	s.schemaVersion = s.conn.schemaVersion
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
	if c.openTx != nil {
		_ = c.rollbackOpenTx(context.Background())
	}
	if c.cbs == nil && c.wal != nil && c.localFile != nil && c.wal.MxFrame() > 0 && c.wal.ActiveSnapshots() == 0 {
		c.maybeAutoCheckpointLocalWAL(context.Background())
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
	if c.cbs != nil && c.clientName != "" && bcvClientFromContext(ctx) == "" {
		ctx = withBCVClient(ctx, c.clientName)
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
			if err := c.acquireDaemonReadLockLocked(ctx); err != nil {
				return nil, fmt.Errorf("cbs: BEGIN read-only: %w", err)
			}
			c.openTx = &pager.Tx{}
		}
		if c.cbs != nil {
			c.cbs.activeTx.Store(1)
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
	if c.cbs != nil {
		c.cbs.activeTx.Store(1)
	}
	c.runtime.PushTransaction("transaction")
	return &Tx{conn: c}, nil
}

func (c *Conn) Ping(ctx context.Context) (err error) {
	defer func() { err = resultError("ping", err) }()
	if c.isClosed() {
		return ErrConnClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// IsValid implements driver.Validator for database/sql connection pooling.
func (c *Conn) IsValid() bool {
	return !c.isClosed()
}

// ResetSession implements driver.SessionResetter. Pooled connections keep
// session-scoped state (SQL-level transactions/savepoints, PRAGMAs, TEMP
// tables, and ATTACHed databases, matching SQLite drivers), while closed
// connections are rejected with driver.ErrBadConn.
func (c *Conn) ResetSession(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.isClosed() {
		return driver.ErrBadConn
	}
	return nil
}

// CheckNamedValue implements driver.NamedValueChecker so Go scalar types,
// driver.Valuer, and time.Time are validated and normalized cleanly.
func (c *Conn) CheckNamedValue(nv *driver.NamedValue) error {
	v, err := driver.DefaultParameterConverter.ConvertValue(nv.Value)
	if err != nil {
		return err
	}
	nv.Value = v
	return nil
}

var (
	_ driver.Validator         = (*Conn)(nil)
	_ driver.SessionResetter   = (*Conn)(nil)
	_ driver.NamedValueChecker = (*Conn)(nil)
)

func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (rows driver.Rows, err error) {
	defer func() { err = resultError("query", err) }()
	st, err := c.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.skipNextStmtReload = true
	c.mu.Unlock()
	rows, err = st.(*Stmt).QueryContext(ctx, args)
	c.mu.Lock()
	c.skipNextStmtReload = false
	c.mu.Unlock()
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

// pragmaCatalog resolves the catalog targeted by a PRAGMA's optional schema
// qualifier (e.g. PRAGMA aux.index_info(idx)). Unknown schemas return nil.
func (s *Stmt) pragmaCatalog(pragma *ast.PragmaStmt) *analyzer.Catalog {
	if pragma.Schema == "" || strings.EqualFold(pragma.Schema, "main") {
		return s.catalog
	}
	adb, ok := s.conn.attached[strings.ToLower(pragma.Schema)]
	if !ok || adb == nil {
		return nil
	}
	return adb.catalog
}

// pragmaTable resolves the table named by a PRAGMA argument, honoring an
// optional attached-database qualifier (PRAGMA aux.table_info(g)). Unknown
// schemas return nil, matching SQLite's empty result for missing tables.
func (s *Stmt) pragmaTable(pragma *ast.PragmaStmt) *analyzer.Table {
	cat := s.pragmaCatalog(pragma)
	if cat == nil {
		return nil
	}
	return cat.Lookup(pragma.Value)
}

func (s *Stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (rows driver.Rows, err error) {
	defer func() { err = resultError("step query", err) }()
	if s.conn.isClosed() {
		return nil, ErrConnClosed
	}
	if s.conn.cbs != nil && s.conn.clientName != "" && bcvClientFromContext(ctx) == "" {
		ctx = withBCVClient(ctx, s.conn.clientName)
	}
	if err := s.conn.maybeReloadIfStale(ctx); err != nil {
		return nil, err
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
			maxErrors := 0
			if pragma.Value != "" {
				if n, err := strconv.Atoi(strings.TrimSpace(pragma.Value)); err == nil && n > 0 {
					maxErrors = n
				}
			}
			problems := exec.CheckIntegrity(ctx, s.conn.activeReadPager(), s.conn.hdr, s.catalog, eval, name == "quick_check", maxErrors)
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
			if jm, ok := s.conn.runtime.Pragma("journal_mode"); ok && strings.ToLower(string(jm.Bytes)) != "wal" {
				return &multiRowRows{cols: []string{"busy", "log", "checkpointed"}, rows: [][]driver.Value{{int64(0), int64(-1), int64(-1)}}}, nil
			}
			s.conn.mu.Lock()
			busy, logFrames, checkpointed, cpErr := s.conn.checkpointLocalWAL(ctx, parseCheckpointMode(pragma.Value))
			s.conn.mu.Unlock()
			if cpErr != nil {
				return nil, cpErr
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
			if err := s.execBCVPragma(ctx, name); err != nil {
				return nil, err
			}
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
			page, err := s.conn.activeReadPager().ReadPage(ctx, 1)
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
			page, err := s.conn.activeReadPager().ReadPage(ctx, 1)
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
			cols := []string{"cid", "name", "type", "notnull", "dflt_value", "pk"}
			if xinfo {
				cols = append(cols, "hidden")
			}
			return &multiRowRows{cols: cols, rows: pragmaTableInfoRows(s.pragmaTable(pragma), xinfo)}, nil
		}
		if name == "index_list" && pragma.Value != "" {
			return &multiRowRows{
				cols: []string{"seq", "name", "unique", "origin", "partial"},
				rows: pragmaIndexListRows(s.pragmaTable(pragma)),
			}, nil
		}
		if name == "foreign_key_list" && pragma.Value != "" {
			cat := s.pragmaCatalog(pragma)
			var fkRows [][]driver.Value
			if cat != nil {
				fkRows = pragmaForeignKeyListRows(cat, cat.Lookup(pragma.Value))
			}
			return &multiRowRows{
				cols: []string{"id", "seq", "table", "from", "to", "on_update", "on_delete", "match"},
				rows: fkRows,
			}, nil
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
			xinfo := name == "index_xinfo"
			cols := []string{"seqno", "cid", "name"}
			if xinfo {
				cols = []string{"seqno", "cid", "name", "desc", "coll", "key"}
			}
			var idxRows [][]driver.Value
			if cat := s.pragmaCatalog(pragma); cat != nil {
				idxRows = pragmaIndexInfoRows(cat, pragma.Value, xinfo)
			}
			return &multiRowRows{cols: cols, rows: idxRows}, nil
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
				if strings.EqualFold(table.Name, "sqlite_schema") || strings.EqualFold(table.Name, "sqlite_master") {
					continue
				}
				result = append(result, []driver.Value{"main", table.Name, "table", int64(len(table.Columns)), boolToInt64(table.WithoutRowID), boolToInt64(table.Strict)})
			}
			for _, view := range views {
				result = append(result, []driver.Value{"main", view.Name, "view", int64(len(view.Columns)), int64(0), int64(0)})
			}
			for _, table := range s.catalog.TempTables {
				result = append(result, []driver.Value{"temp", table.Name, "table", int64(len(table.Columns)), boolToInt64(table.WithoutRowID), boolToInt64(table.Strict)})
			}
			for _, view := range s.catalog.TempViews {
				result = append(result, []driver.Value{"temp", view.Name, "view", int64(len(view.Columns)), int64(0), int64(0)})
			}
			sort.Slice(result, func(i, j int) bool {
				li, lj := strings.ToLower(result[i][1].(string)), strings.ToLower(result[j][1].(string))
				if li != lj {
					return li < lj
				}
				return result[i][0].(string) < result[j][0].(string)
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
			page, headerErr := s.conn.activeReadPager().ReadPage(ctx, pager.PageNo(1))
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
			count, countErr := s.conn.activeReadPager().PageCount(ctx)
			if countErr != nil {
				return nil, countErr
			}
			return &multiRowRows{cols: []string{"page_count"}, rows: [][]driver.Value{{int64(count)}}}, nil
		}
		if name == "page_size" || name == "encoding" {
			if pragma.Value != "" {
				return nil, fmt.Errorf("%w: PRAGMA %s is read-only", ErrUnsupported, pragma.Name)
			}
			page, headerErr := s.conn.activeReadPager().ReadPage(ctx, pager.PageNo(1))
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
			_ = it.Close(context.Background())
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
		_ = it.Close(context.Background())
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
		if s.conn.isDaemon() {
			if err := s.conn.acquireDaemonReadLock(ctx); err != nil {
				return nil, nil, err
			}
			released := false
			return s.conn.pager, func() {
				if !released {
					released = true
					s.conn.releaseDaemonReadLock()
				}
			}, nil
		}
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
	max := 0
	countWalkQuery(newParamWalker(&max), q, &max)
	return max
}

// countParams scans a SELECT for the largest positional placeholder index.
func countParams(s *ast.SelectStmt) int {
	max := 0
	countWalkSelect(newParamWalker(&max), s, &max)
	return max
}

// newParamWalker returns a recursive AST expression walker that records the
// highest positional placeholder index into max.
func newParamWalker(max *int) func(ast.Expr) {
	var walker func(e ast.Expr)
	walker = func(e ast.Expr) {
		switch v := e.(type) {
		case nil:
			return
		case *ast.Param:
			if v.Index > *max {
				*max = v.Index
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
		case *ast.CollateExpr:
			walker(v.Expr)
		case *ast.RowExpr:
			for _, x := range v.Values {
				walker(x)
			}
		case *ast.FuncCall:
			for _, a := range v.Args {
				walker(a)
			}
			walker(v.Filter)
			for _, ot := range v.OrderBy {
				walker(ot.Expr)
			}
			if v.Over != nil {
				for _, p := range v.Over.PartitionBy {
					walker(p)
				}
				for _, ot := range v.Over.OrderBy {
					walker(ot.Expr)
				}
				if v.Over.Frame != nil {
					walker(v.Over.Frame.Start.N)
					walker(v.Over.Frame.End.N)
				}
			}
		case *ast.CaseExpr:
			walker(v.CaseExpr)
			for i := range v.Whens {
				walker(v.Whens[i].When)
				walker(v.Whens[i].Then)
			}
			walker(v.Else)
		case *ast.IsDistinctFromExpr:
			walker(v.Left)
			walker(v.Right)
		case *ast.ExistsExpr:
			countWalkQuery(walker, v.Query, max)
		case *ast.SubqueryExpr:
			countWalkQuery(walker, v.Query, max)
		case *ast.InSubqueryExpr:
			walker(v.Expr)
			countWalkQuery(walker, v.Query, max)
		}
	}
	return walker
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
	err = r.it.Close(context.Background())
	if r.closePager != nil {
		r.closePager()
	}
	return err
}

func (r *Rows) Next(dest []driver.Value) (err error) {
	defer func() { err = resultError("step row", err) }()
	if r.closed {
		return io.EOF
	}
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
	if t.conn.wpager == nil || !tx.IsWrite() {
		return t.conn.commitReadOnlyTx(context.Background(), tx)
	}
	ctx := context.Background()
	if err := t.conn.validateForeignKeys(ctx, tx); err != nil {
		// database/sql discards the Tx after a failed Commit and returns the
		// Conn to the pool, so roll back the transaction here to avoid leaking
		// openTx across subsequent pool uses.
		_ = t.conn.rollbackOpenTx(ctx)
		return err
	}
	before, _ := t.conn.pager.DataVersion(ctx)
	return t.conn.finishWriteCommit(ctx, tx, before, "cbs: COMMIT failed")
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
	return t.conn.rollbackOpenTx(context.Background())
}

// countWalkWith walks all CTE queries in a WITH clause.
func countWalkWith(walker func(ast.Expr), w *ast.WithClause, max *int) {
	if w == nil {
		return
	}
	for _, cte := range w.CTEs {
		countWalkQuery(walker, cte.Query, max)
		if cte.RecursiveQuery != nil {
			countWalkQuery(walker, cte.RecursiveQuery, max)
		}
	}
}

// countWalkFromItem walks FROM items (joins, subqueries, VALUES, table functions).
func countWalkFromItem(walker func(ast.Expr), fi ast.FromItem, max *int) {
	switch v := fi.(type) {
	case *ast.TableRef:
		for _, arg := range v.Args {
			walker(arg)
		}
	case *ast.SubqueryRef:
		countWalkQuery(walker, v.Query, max)
	case *ast.ValuesRef:
		for _, row := range v.Rows {
			for _, e := range row {
				walker(e)
			}
		}
	case *ast.JoinExpr:
		countWalkFromItem(walker, v.Left, max)
		countWalkFromItem(walker, v.Right, max)
		if v.On != nil {
			walker(v.On)
		}
	case *ast.ParenJoinRef:
		countWalkFromItem(walker, v.Inner, max)
	}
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
		countWalkWith(walker, q.With, max)
	}
}

// countWalkSelect walks a SELECT for parameter placeholders using the
// provided walker function. Used by countParams to recurse into subqueries.
func countWalkSelect(walker func(ast.Expr), s *ast.SelectStmt, max *int) {
	countWalkWith(walker, s.With, max)
	for _, rc := range s.Cols {
		if rc.Expr != nil {
			walker(rc.Expr)
		}
	}
	countWalkFromItem(walker, s.From, max)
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
