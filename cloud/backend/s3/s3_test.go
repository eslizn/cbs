package s3_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/backend/backendtest"
	"github.com/eslizn/cbs/cloud/backend/s3"
)

// requireS3 returns a fresh Backend configured against an env-supplied
// S3-compatible endpoint, or skips the test if the environment is not
// set up. Recognised env vars (set them in CI / dev shell):
//
//	S3_TEST_ENDPOINT       MinIO/R2 endpoint URL (e.g. http://localhost:9000)
//	S3_TEST_REGION         e.g. us-east-1 (MinIO doesn't care)
//	S3_TEST_BUCKET         existing bucket name
//	S3_TEST_ACCESS_KEY_ID  static creds
//	S3_TEST_SECRET_KEY     static creds
//	S3_TEST_PATH_STYLE     "1" to enable path-style addressing (MinIO needs it)
//
// Each test allocates its own KeyPrefix so parallel runs don't collide.
func requireS3(t *testing.T) *s3.Backend {
	t.Helper()
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	bucket := os.Getenv("S3_TEST_BUCKET")
	if endpoint == "" || bucket == "" {
		t.Skipf("S3_TEST_ENDPOINT / S3_TEST_BUCKET not set; skipping S3 contract tests")
	}

	prefix := uniquePrefix(t)
	cfg := s3.Config{
		Region:         envOr("S3_TEST_REGION", "us-east-1"),
		Bucket:         bucket,
		Endpoint:       endpoint,
		AWSAccessKeyID: os.Getenv("S3_TEST_ACCESS_KEY_ID"),
		AWSSecretKey:   os.Getenv("S3_TEST_SECRET_KEY"),
		UsePathStyle:   os.Getenv("S3_TEST_PATH_STYLE") == "1",
		KeyPrefix:      prefix,
		HTTPTimeout:    30 * time.Second,
	}
	bk, err := s3.New(context.Background(), cfg)
	require.NoError(t, err)

	t.Cleanup(func() {
		// Best-effort cleanup of objects we wrote during the test run.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for info, err := range bk.List(ctx, "") {
			if err != nil {
				return
			}
			_ = bk.Delete(ctx, info.Key)
		}
	})
	return bk
}

func uniquePrefix(t *testing.T) string {
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	return "cbs-test-" + hex.EncodeToString(rnd[:]) + "/"
}

func envOr(key, fallback string) string {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	return v
}

// TestS3_Contract runs the shared backend contract suite against a live
// S3-compatible endpoint. Skipped by default; set S3_TEST_ENDPOINT etc.
func TestS3_Contract(t *testing.T) {
	bk := requireS3(t)
	backendtest.RunContract(t, bk)
}

func TestS3_GetPreservesHTTPMetadataHeaders(t *testing.T) {
	const dateHeader = "Sun, 06 Nov 1994 08:49:37 GMT"
	const modifiedHeader = "Tue, 15 Nov 1994 12:45:26 GMT"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", dateHeader)
		w.Header().Set("Last-Modified", modifiedHeader)
		w.Header().Set("ETag", `"fixture"`)
		w.Header().Set("Content-Length", "7")
		_, _ = io.WriteString(w, "fixture")
	}))
	defer server.Close()

	bk, err := s3.New(context.Background(), s3.Config{
		Region:         "us-east-1",
		Bucket:         "fixture",
		Endpoint:       server.URL,
		UsePathStyle:   true,
		AWSAccessKeyID: "test",
		AWSSecretKey:   "test",
	})
	require.NoError(t, err)
	obj, err := bk.Get(context.Background(), "object")
	require.NoError(t, err)
	defer obj.Body.Close()
	require.Equal(t, dateHeader, obj.HTTPDate)
	require.Equal(t, modifiedHeader, obj.HTTPLastModified)

	obj2, err := bk.GetIfNoneMatch(context.Background(), "object", "other-etag")
	require.NoError(t, err)
	defer obj2.Body.Close()
	require.Equal(t, dateHeader, obj2.HTTPDate)
	require.Equal(t, int64(1994), int64(obj2.Date.Year()))
}

func TestS3_MapErr409ConflictToPreconditionFailed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `<Error><Code>ConditionalRequestConflict</Code></Error>`)
	}))
	defer server.Close()

	bk, err := s3.New(context.Background(), s3.Config{
		Region:         "us-east-1",
		Bucket:         "fixture",
		Endpoint:       server.URL,
		UsePathStyle:   true,
		AWSAccessKeyID: "test",
		AWSSecretKey:   "test",
	})
	require.NoError(t, err)
	_, err = bk.PutIfMatch(context.Background(), "manifest.bcv", io.NopCloser(http.NoBody), backend.PutOptions{}, backend.ETagAny)
	require.ErrorIs(t, err, backend.ErrPreconditionFailed)
}

func TestS3_DisableSSLTimeoutAndDeleteIfMatchHeader(t *testing.T) {
	var deleteIfMatch string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			deleteIfMatch = r.Header.Get("If-Match")
			w.WriteHeader(http.StatusPreconditionFailed)
		}
	}))
	defer server.Close()

	// DisableSSL rewrites https:// and scheme-less endpoints to http:// while keeping http:// intact.
	httpsEndpoint := "https://" + server.Listener.Addr().String()
	bk, err := s3.New(context.Background(), s3.Config{
		Region:         "us-east-1",
		Bucket:         "fixture",
		Endpoint:       httpsEndpoint,
		DisableSSL:     true,
		UsePathStyle:   true,
		HTTPTimeout:    2 * time.Second,
		AWSAccessKeyID: "test",
		AWSSecretKey:   "test",
	})
	require.NoError(t, err)
	err = bk.DeleteIfMatch(context.Background(), "cleanup-lock.bcv", "e1")
	require.ErrorIs(t, err, backend.ErrPreconditionFailed)
	require.Equal(t, `"e1"`, deleteIfMatch)

	// Scheme-less endpoint with DisableSSL also resolves to http://.
	bkBare, err := s3.New(context.Background(), s3.Config{
		Region:         "us-east-1",
		Bucket:         "fixture",
		Endpoint:       server.Listener.Addr().String(),
		DisableSSL:     true,
		UsePathStyle:   true,
		AWSAccessKeyID: "test",
		AWSSecretKey:   "test",
	})
	require.NoError(t, err)
	require.ErrorIs(t, bkBare.DeleteIfMatch(context.Background(), "cleanup-lock.bcv", "e1"), backend.ErrPreconditionFailed)

	// Explicit http:// endpoint with DisableSSL stays http://.
	bkHTTP, err := s3.New(context.Background(), s3.Config{
		Region:         "us-east-1",
		Bucket:         "fixture",
		Endpoint:       server.URL,
		DisableSSL:     true,
		UsePathStyle:   true,
		AWSAccessKeyID: "test",
		AWSSecretKey:   "test",
	})
	require.NoError(t, err)
	require.ErrorIs(t, bkHTTP.DeleteIfMatch(context.Background(), "cleanup-lock.bcv", "e1"), backend.ErrPreconditionFailed)
}

type s3ErrReader struct{}

func (s3ErrReader) Read([]byte) (int, error) { return 0, http.ErrBodyReadAfterClose }

func TestS3_Batch2Regressions(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut:
			w.Header().Set("ETag", `"put-etag"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.RawQuery == "list-type=2&prefix=sub%2F":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><IsTruncated>true</IsTruncated><Contents><Key>sub/a.bcv</Key><Size>0</Size><ETag>"e1"</ETag></Contents></ListBucketResult>`))
		case r.Method == http.MethodGet:
			w.Header().Set("ETag", `"get-etag"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete:
			// Simulate concurrent object deletion between HeadObject and DeleteObject.
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	bk, err := s3.New(ctx, s3.Config{
		Region:         "us-east-1",
		Bucket:         "fixture",
		KeyPrefix:      "/sub/",
		Endpoint:       server.URL,
		UsePathStyle:   true,
		AWSAccessKeyID: "test",
		AWSSecretKey:   "test",
	})
	require.NoError(t, err)

	_, err = bk.Put(ctx, "a.bcv", nil, backend.PutOptions{})
	require.NoError(t, err)
	_, err = bk.Put(ctx, "a.bcv", s3ErrReader{}, backend.PutOptions{})
	require.Error(t, err)

	obj, err := bk.GetIfNoneMatch(ctx, "a.bcv", backend.ETagAny)
	require.NoError(t, err)
	require.NoError(t, obj.Body.Close())

	require.ErrorIs(t, bk.DeleteIfMatch(ctx, "a.bcv", "e1"), backend.ErrPreconditionFailed)

	var keys []string
	for info, lerr := range bk.List(ctx, "") {
		require.NoError(t, lerr)
		keys = append(keys, info.Key)
	}
	require.Equal(t, []string{"a.bcv"}, keys)
}

func TestS3_SeekerPutAndDeleteBatch(t *testing.T) {
	ctx := context.Background()
	var deleteCalls atomic.Int32
	var deletedCounts []int
	var mode string
	var gotPutBody string
	var gotPutIfMatch string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			gotPutBody = string(b)
			gotPutIfMatch = r.Header.Get("If-Match")
			w.Header().Set("ETag", `"etag-1"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			deleteCalls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Objects []struct {
					Key string `xml:"Key"`
				} `xml:"Object"`
			}
			_ = xml.Unmarshal(raw, &req)
			deletedCounts = append(deletedCounts, len(req.Objects))
			w.Header().Set("Content-Type", "application/xml")
			switch mode {
			case "nosuchkey":
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><DeleteResult><Error><Key>sub/k0</Key><Code>NoSuchKey</Code><Message>missing</Message></Error></DeleteResult>`)
			case "itemerr":
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><DeleteResult><Error><Key>sub/k1</Key><Code>AccessDenied</Code><Message>denied</Message></Error></DeleteResult>`)
			case "rpcerr":
				w.WriteHeader(http.StatusInternalServerError)
			default:
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><DeleteResult></DeleteResult>`)
			}
		}
	}))
	defer server.Close()

	bk, err := s3.New(ctx, s3.Config{
		Region:         "us-east-1",
		Bucket:         "fixture",
		KeyPrefix:      "sub",
		Endpoint:       server.URL,
		UsePathStyle:   true,
		AWSAccessKeyID: "test",
		AWSSecretKey:   "test",
	})
	require.NoError(t, err)
	require.True(t, bk.Capabilities().BatchDelete)

	// Seeker fast path (*bytes.Reader) on Put and PutIfMatch.
	_, err = bk.Put(ctx, "seek.bcv", bytes.NewReader([]byte("hello-seeker")), backend.PutOptions{ContentType: "application/octet-stream"})
	require.NoError(t, err)
	require.Equal(t, "hello-seeker", gotPutBody)

	_, err = bk.PutIfMatch(ctx, "seek.bcv", bytes.NewReader([]byte("cond-seeker")), backend.PutOptions{}, "e0")
	require.NoError(t, err)
	require.Equal(t, "cond-seeker", gotPutBody)
	require.Equal(t, `"e0"`, gotPutIfMatch)

	// Non-seeker io.Reader fallback.
	_, err = bk.Put(ctx, "noseek.bcv", io.NopCloser(bytes.NewReader([]byte("fallback"))), backend.PutOptions{})
	require.NoError(t, err)
	require.Equal(t, "fallback", gotPutBody)

	// Empty DeleteBatch is a no-op.
	require.NoError(t, bk.DeleteBatch(ctx, nil))
	require.Equal(t, int32(0), deleteCalls.Load())

	// Invalid key fails before any RPC.
	require.ErrorIs(t, bk.DeleteBatch(ctx, []string{"good.bcv", "../bad"}), backend.ErrInvalidKey)
	require.Equal(t, int32(0), deleteCalls.Load())

	// >1000 keys splits into two DeleteObjects RPCs (1000 + 5).
	many := make([]string, 1005)
	for i := range many {
		many[i] = fmt.Sprintf("k%d", i)
	}
	require.NoError(t, bk.DeleteBatch(ctx, many))
	require.Equal(t, int32(2), deleteCalls.Load())
	require.Equal(t, []int{1000, 5}, deletedCounts)

	// NoSuchKey item errors are treated as idempotent success.
	mode = "nosuchkey"
	require.NoError(t, bk.DeleteBatch(ctx, []string{"k0"}))

	// Non-NoSuchKey item error surfaces with prefix stripped.
	mode = "itemerr"
	err = bk.DeleteBatch(ctx, []string{"k1"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "s3 delete k1: AccessDenied: denied")

	// RPC error propagates.
	mode = "rpcerr"
	require.Error(t, bk.DeleteBatch(ctx, []string{"k2"}))
}
