// Copyright coverage-gap tests for driver open paths, DSN backend selection
// and manifest bootstrap. These exercise branches introduced by the
// CloudBase/GCS/Azure backends (ee331ce) that previously had no coverage.
package driver

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"iter"
	"sync"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/kv"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

func TestInternal_CTASExprAffinity(t *testing.T) {
	col := &ast.ColumnRef{Column: "a"}
	resolved := &ast.ColumnRef{Column: "a", Resolved: &ast.ResolvedColumn{Affinity: uint8(analyzer.AffinityInteger)}}
	cases := []struct {
		expr ast.Expr
		want analyzer.Affinity
	}{
		{col, analyzer.AffinityNone},
		{resolved, analyzer.AffinityInteger},
		{&ast.CollateExpr{Expr: resolved, Name: "NOCASE"}, analyzer.AffinityInteger},
		{&ast.ParenExpr{Expr: resolved}, analyzer.AffinityInteger},
		{&ast.FuncCall{Name: "CAST", Args: []ast.Expr{col, &ast.Literal{Kind: ast.LitString, Str: "TEXT"}}}, analyzer.AffinityText},
		{&ast.FuncCall{Name: "CAST", Args: []ast.Expr{col, &ast.Literal{Kind: ast.LitInt, Int: 1}}}, analyzer.AffinityNone},
		{&ast.FuncCall{Name: "CAST", Args: []ast.Expr{col}}, analyzer.AffinityNone},
		{&ast.FuncCall{Name: "LOWER", Args: []ast.Expr{col}}, analyzer.AffinityNone},
		{&ast.Literal{Kind: ast.LitInt, Int: 1}, analyzer.AffinityNone},
	}
	for _, c := range cases {
		if got := ctasExprAffinity(c.expr); got != c.want {
			t.Fatalf("ctasExprAffinity(%T) = %v, want %v", c.expr, got, c.want)
		}
	}
}

func TestOpenCBSBackendDSNErrors(t *testing.T) {
	ctx := context.Background()
	// CloudBase requires bucket and db.
	if _, err := openCBSCloudBase(ctx, &DSN{}); !errors.Is(err, ErrInvalidDSN) {
		t.Fatalf("cloudbase empty DSN: %v", err)
	}
	if _, err := openCBSCloudBase(ctx, &DSN{CloudBaseBucketID: "b", DB: "d", Mode: "weird"}); !errors.Is(err, ErrInvalidDSN) {
		t.Fatalf("cloudbase bad mode: %v", err)
	}
	// tcb.New requires EnvID or an Endpoint.
	if _, err := openCBSCloudBase(ctx, &DSN{CloudBaseBucketID: "b", DB: "d", Mode: "rw"}); err == nil {
		t.Fatal("cloudbase without endpoint/env succeeded")
	}
	// GCS requires a bucket.
	if _, err := openCBSGCS(ctx, &DSN{}); err == nil {
		t.Fatal("gcs empty DSN succeeded")
	}
	// Azure requires account, key and container.
	if _, err := openCBSAzure(ctx, &DSN{}); err == nil {
		t.Fatal("azure empty DSN succeeded")
	}
	if _, err := openCBSAzure(ctx, &DSN{AzureAccountName: "a"}); err == nil {
		t.Fatal("azure missing key/container succeeded")
	}
	// S3 requires bucket, db and mode.
	if _, err := openCBSS3(ctx, &DSN{}); !errors.Is(err, ErrInvalidDSN) {
		t.Fatalf("s3 empty DSN: %v", err)
	}
	if _, err := openCBSS3(ctx, &DSN{Bucket: "b"}); !errors.Is(err, ErrInvalidDSN) {
		t.Fatalf("s3 missing db: %v", err)
	}
	if _, err := openCBSS3(ctx, &DSN{Bucket: "b", DB: "d", Mode: "weird"}); !errors.Is(err, ErrInvalidDSN) {
		t.Fatalf("s3 bad mode: %v", err)
	}
}

func TestBackendForDSNBranches(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		dsn  *DSN
		want string
	}{
		{&DSN{CloudBaseBucketID: "b", CloudBaseEnvID: "e", CloudBaseAccessToken: "t"}, "*tcb.Backend"},
		{&DSN{GCSBucket: "b", GCSAccessToken: "t"}, "*gcs.Backend"},
		{&DSN{AzureContainer: "c", AzureAccountName: "a", AzureAccountKey: "k"}, "*azure.Backend"},
		{&DSN{Bucket: "b", Region: "us-east-1", AWSAccessKeyID: "k", AWSSecretKey: "s"}, "*s3.Backend"},
		{&DSN{Path: t.TempDir()}, "*fs.Backend"},
	}
	for _, c := range cases {
		bk, err := backendForDSN(ctx, c.dsn)
		if err != nil {
			t.Fatalf("backendForDSN(%+v): %v", c.dsn, err)
		}
		if got := fmt.Sprintf("%T", bk); got != c.want {
			t.Fatalf("backendForDSN(%+v) = %s, want %s", c.dsn, got, c.want)
		}
	}
}

// legacyStmt is a driver.Stmt without the context-aware extensions, so
// execStmt/queryStmt take their fallback path.
type legacyStmt struct {
	execFn  func([]driver.Value) (driver.Result, error)
	queryFn func([]driver.Value) (driver.Rows, error)
}

func (s *legacyStmt) Close() error  { return nil }
func (s *legacyStmt) NumInput() int { return -1 }
func (s *legacyStmt) Exec(args []driver.Value) (driver.Result, error) {
	if s.execFn == nil {
		return nil, errors.New("unexpected Exec")
	}
	return s.execFn(args)
}
func (s *legacyStmt) Query(args []driver.Value) (driver.Rows, error) {
	if s.queryFn == nil {
		return nil, errors.New("unexpected Query")
	}
	return s.queryFn(args)
}

func TestExecQueryStmtFallback(t *testing.T) {
	ctx := context.Background()
	args := []driver.NamedValue{{Ordinal: 1, Value: int64(7)}, {Ordinal: 2, Value: "x"}}
	var got []driver.Value
	stmt := &legacyStmt{
		execFn: func(v []driver.Value) (driver.Result, error) {
			got = v
			return nil, nil
		},
		queryFn: func(v []driver.Value) (driver.Rows, error) {
			got = v
			return nil, nil
		},
	}
	if _, err := execStmt(ctx, stmt, args); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != int64(7) || got[1] != "x" {
		t.Fatalf("execStmt fallback values = %#v", got)
	}
	if _, err := queryStmt(ctx, stmt, args); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != int64(7) || got[1] != "x" {
		t.Fatalf("queryStmt fallback values = %#v", got)
	}
}

// fakeBackend is a minimal in-memory backend.Backend used to drive the
// manifest bootstrap branches without network access.
type fakeBackend struct {
	mu          sync.Mutex
	objects     map[string][]byte
	etags       map[string]string
	getErr      error
	pimFailures int
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{objects: map[string][]byte{}, etags: map[string]string{}}
}

func (f *fakeBackend) List(context.Context, string) iter.Seq2[backend.ObjectInfo, error] {
	return func(func(backend.ObjectInfo, error) bool) {}
}

func (f *fakeBackend) Get(ctx context.Context, key string) (*backend.Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	data, ok := f.objects[key]
	if !ok {
		return nil, backend.ErrNotFound
	}
	return &backend.Object{
		ObjectInfo: backend.ObjectInfo{Key: key, ETag: backend.ETag(f.etags[key])},
		Body:       io.NopCloser(bytes.NewReader(data)),
	}, nil
}

func (f *fakeBackend) GetIfNoneMatch(context.Context, string, backend.ETag) (*backend.Object, error) {
	return nil, backend.ErrUnsupportedCapab
}

func (f *fakeBackend) Put(ctx context.Context, key string, body io.Reader, _ backend.PutOptions) (backend.ETag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	f.objects[key] = data
	f.etags[key] = fmt.Sprintf("etag-%d", len(f.objects))
	return backend.ETag(f.etags[key]), nil
}

func (f *fakeBackend) PutIfMatch(ctx context.Context, key string, body io.Reader, _ backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pimFailures > 0 {
		f.pimFailures--
		return "", backend.ErrPreconditionFailed
	}
	cur, exists := f.etags[key]
	if ifMatch == backend.ETagAny {
		if exists {
			return "", backend.ErrPreconditionFailed
		}
	} else if !exists || cur != string(ifMatch) {
		return "", backend.ErrPreconditionFailed
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	f.objects[key] = data
	f.etags[key] = fmt.Sprintf("etag-%d", len(f.objects))
	return backend.ETag(f.etags[key]), nil
}

func (f *fakeBackend) Delete(ctx context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
	delete(f.etags, key)
	return nil
}

func (f *fakeBackend) DeleteIfMatch(context.Context, string, backend.ETag) error {
	return backend.ErrUnsupportedCapab
}

func (f *fakeBackend) Capabilities() backend.Capabilities {
	return backend.Capabilities{}
}

func TestLoadOrInitManifestBranches(t *testing.T) {
	ctx := context.Background()

	// Existing manifest loads as-is.
	f := newFakeBackend()
	man0 := &manifest.Manifest{Version: manifest.Version, BlockSize: 4096, NameBytes: 16, MaxDbID: 1, DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app.db"}}}
	enc, err := man0.Encode()
	if err != nil {
		t.Fatal(err)
	}
	f.objects[manifest.ManifestFile] = enc
	f.etags[manifest.ManifestFile] = "etag-m"
	got, err := tryLoadOrInitManifest(ctx, f, "app.db", false)
	if err != nil || got.MaxDbID != 1 || got.ETag != "etag-m" {
		t.Fatalf("load existing = %+v, %v", got, err)
	}

	// rw open of a manifest missing the db appends the db row.
	got, err = tryLoadOrInitManifest(ctx, f, "other.db", true)
	if err != nil || got.FindDBByName("other.db") == nil || got.MaxDbID != 2 {
		t.Fatalf("load with db-add = %+v, %v", got, err)
	}

	// A corrupt manifest propagates the decode error.
	bad := newFakeBackend()
	bad.objects[manifest.ManifestFile] = []byte("garbage")
	bad.etags[manifest.ManifestFile] = "etag-bad"
	if _, err := tryLoadOrInitManifest(ctx, bad, "app.db", false); err == nil {
		t.Fatal("corrupt manifest accepted")
	}

	// Non-NotFound Get errors propagate.
	boom := newFakeBackend()
	boom.getErr = errors.New("boom")
	if _, err := tryLoadOrInitManifest(ctx, boom, "app.db", false); err == nil {
		t.Fatal("get error swallowed")
	}

	// Missing manifest in ro mode is an error.
	empty := newFakeBackend()
	if _, err := tryLoadOrInitManifest(ctx, empty, "app.db", false); err == nil {
		t.Fatal("ro open of empty container succeeded")
	}

	// Missing manifest in rw mode bootstraps manifest and kv.
	fresh := newFakeBackend()
	got, err = tryLoadOrInitManifest(ctx, fresh, "app.db", true)
	if err != nil || got.FindDBByName("app.db") == nil {
		t.Fatalf("rw bootstrap = %+v, %v", got, err)
	}
	if _, ok := fresh.objects[manifest.KVFile]; !ok {
		t.Fatal("kv bootstrap missing")
	}

	// bootstrapEmptyKV tolerates losing the create race.
	race := newFakeBackend()
	race.objects[manifest.KVFile] = []byte("x")
	race.etags[manifest.KVFile] = "etag-k"
	if err := bootstrapEmptyKV(ctx, race); err != nil {
		t.Fatalf("bootstrap race = %v", err)
	}

	// loadOrInitManifest retries once on precondition churn.
	retry := newFakeBackend()
	retry.pimFailures = 1
	got, err = loadOrInitManifest(ctx, retry, "app.db", true)
	if err != nil || got.FindDBByName("app.db") == nil {
		t.Fatalf("retry bootstrap = %+v, %v", got, err)
	}

	// Persistent precondition churn eventually fails the open.
	churn := newFakeBackend()
	churn.pimFailures = 100
	if _, err := loadOrInitManifest(ctx, churn, "app.db", true); err == nil {
		t.Fatal("manifest churn not detected")
	}

	// kv.Open reports ErrNotPresent for a container without bcv_kv.bcv.
	if _, err := kv.Open(ctx, empty); !errors.Is(err, kv.ErrNotPresent) {
		t.Fatalf("kv.Open empty = %v", err)
	}
}

func TestOpenCBSRemoteContainerPaths(t *testing.T) {
	ctx := context.Background()
	// ro open of an empty container fails fast after the remote path
	// computation, covering cache-dir selection and key-prefix sanitising.
	plain := newFakeBackend()
	if _, err := openCBSRemoteContainer(ctx, &DSN{Mode: "ro", DB: "app.db"}, plain, "gcs_bucket"); err == nil {
		t.Fatal("ro open of empty container succeeded")
	}
	prefixed := newFakeBackend()
	dsn := &DSN{Mode: "ro", DB: "app.db", KeyPrefix: "p/ä", CacheDir: t.TempDir()}
	if _, err := openCBSRemoteContainer(ctx, dsn, prefixed, "gcs_bucket"); err == nil {
		t.Fatal("ro open of empty prefixed container succeeded")
	}

	// ro open of a manifest that declares a db with no blocks: the db is
	// empty, which ro mode rejects after building the read-only file.
	man := &manifest.Manifest{Version: manifest.Version, BlockSize: 4096, NameBytes: 16, MaxDbID: 1, DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app.db"}}}
	enc, err := man.Encode()
	if err != nil {
		t.Fatal(err)
	}
	withMan := newFakeBackend()
	withMan.objects[manifest.ManifestFile] = enc
	withMan.etags[manifest.ManifestFile] = "etag-m"
	if _, err := openCBSRemoteContainer(ctx, &DSN{Mode: "ro", DB: "app.db"}, withMan, "gcs_bucket"); err == nil {
		t.Fatal("ro open of empty db succeeded")
	}
}
func TestParseGCSAzureDSNEdges(t *testing.T) {
	// rwc is preserved distinct from rw for both schemes.
	d, err := ParseDSN("gcs://bucket/a/b?db=app.db&access_token=t&mode=rwc")
	if err != nil || d.Mode != "rwc" || d.KeyPrefix != "a/b" {
		t.Fatalf("gcs rwc DSN = %+v, %v", d, err)
	}
	d, err = ParseDSN("azure://acct/cont/pfx?db=app.db&account_key=k&mode=rwc")
	if err != nil || d.Mode != "rwc" || d.AzureContainer != "cont" || d.KeyPrefix != "pfx" {
		t.Fatalf("azure rwc DSN = %+v, %v", d, err)
	}
	// Invalid modes are rejected.
	if _, err := ParseDSN("gcs://bucket/a?db=app.db&access_token=t&mode=x"); err == nil {
		t.Fatal("gcs bad mode accepted")
	}
	if _, err := ParseDSN("azure://a/c?db=app.db&account_key=k&mode=x"); err == nil {
		t.Fatal("azure bad mode accepted")
	}
	// Missing required pieces are rejected.
	if _, err := ParseDSN("gcs://?db=app.db&access_token=t"); err == nil {
		t.Fatal("gcs missing bucket accepted")
	}
	if _, err := ParseDSN("gcs://b/x?access_token=t"); err == nil {
		t.Fatal("gcs missing db accepted")
	}
	if _, err := ParseDSN("gcs://b/x?db=app.db"); err == nil {
		t.Fatal("gcs missing token accepted")
	}
	if _, err := ParseDSN("azure://a?db=app.db&account_key=k"); err == nil {
		t.Fatal("azure missing container accepted")
	}
	if _, err := ParseDSN("azure://a/c?account_key=k"); err == nil {
		t.Fatal("azure missing db accepted")
	}
	if _, err := ParseDSN("azure://a/c?db=app.db"); err == nil {
		t.Fatal("azure missing key accepted")
	}
	// Unsupported schemes are rejected before local-path parsing.
	if _, err := ParseDSN("gs://bucket/db?db=app.db"); err == nil {
		t.Fatal("unsupported scheme accepted")
	}
}
func TestBucketEnvIDInvalidShapes(t *testing.T) {
	for _, bucket := range []string{"nobucket", "-env-123", "123-env", "abc-env-123", "123-"} {
		if got := bucketEnvID(bucket); got != "" {
			t.Fatalf("bucketEnvID(%q) = %q, want empty", bucket, got)
		}
	}
}

func TestParseCloudBaseDSNLegacyShapes(t *testing.T) {
	// env_id query form routes through the legacy path.
	d, err := ParseDSN("tcb://gateway.example.com/bucket?env_id=e&db=app.db&access_token=t")
	if err != nil || d.CloudBaseEnvID != "e" || d.CloudBaseBucketID != "bucket" || d.DB != "app.db" {
		t.Fatalf("legacy env_id DSN = %+v, %v", d, err)
	}
	// A gateway-suffixed host without env_id derives the environment.
	d, err = ParseDSN("tcb://arsenal-6ghsckkw675119b3.api.tcloudbasegateway.com/bucket?db=app.db&access_token=t")
	if err != nil || d.CloudBaseEnvID != "arsenal-6ghsckkw675119b3" {
		t.Fatalf("gateway-suffixed DSN = %+v, %v", d, err)
	}
	// A bare single-label host without env_id is treated as the env id.
	d, err = ParseDSN("tcb://env123/bucket?db=app.db&access_token=t")
	if err != nil || d.CloudBaseEnvID != "env123" || d.CloudBaseEndpoint != "" {
		t.Fatalf("bare-host DSN = %+v, %v", d, err)
	}
	// An explicit endpoint query overrides the derived gateway.
	d, err = ParseDSN("tcb://:token@env123/bucket?db=app.db&endpoint=https://custom.example")
	if err != nil || d.CloudBaseEndpoint != "https://custom.example" {
		t.Fatalf("endpoint override DSN = %+v, %v", d, err)
	}
}
