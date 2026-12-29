package azure

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/stretchr/testify/require"
)

func testAccountKey() string {
	return base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
}

func TestAzureSharedKeySignature_SpecCompliant(t *testing.T) {
	key := testAccountKey()
	b, err := New(Config{
		AccountName: "myacct",
		AccountKey:  key,
		Container:   "mycont",
	})
	require.NoError(t, err)

	// Verify GET blob signature: x-ms-date uses GMT, no extra blank line between
	// CanonicalizedHeaders and CanonicalizedResource.
	req, err := b.buildRequest(context.Background(), http.MethodGet, "dir/obj.bcv", nil, nil, nil)
	require.NoError(t, err)
	date := req.Header.Get("x-ms-date")
	require.True(t, strings.HasSuffix(date, " GMT"), "x-ms-date must use GMT: %q", date)

	wantSTS := strings.Join([]string{
		"GET", "", "", "", "", "", "", "", "", "", "", "",
		"x-ms-date:" + date,
		"x-ms-version:2020-04-08",
		"/myacct/mycont/dir/obj.bcv",
	}, "\n")
	rawKey, _ := base64.StdEncoding.DecodeString(key)
	mac := hmac.New(sha256.New, rawKey)
	mac.Write([]byte(wantSTS))
	wantAuth := "SharedKey myacct:" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	require.Equal(t, wantAuth, req.Header.Get("Authorization"))

	// Verify List Blobs URL has no trailing slash and query params are sorted
	// as name:decoded_value lines.
	params := url.Values{
		"restype": {"container"},
		"comp":    {"list"},
		"prefix":  {"a/b c"},
	}
	listReq, err := b.buildRequest(context.Background(), http.MethodGet, "", nil, nil, params)
	require.NoError(t, err)
	require.Equal(t, "/mycont", listReq.URL.Path)

	listDate := listReq.Header.Get("x-ms-date")
	wantListSTS := strings.Join([]string{
		"GET", "", "", "", "", "", "", "", "", "", "", "",
		"x-ms-date:" + listDate,
		"x-ms-version:2020-04-08",
		"/myacct/mycont",
		"comp:list",
		"prefix:a/b c",
		"restype:container",
	}, "\n")
	mac2 := hmac.New(sha256.New, rawKey)
	mac2.Write([]byte(wantListSTS))
	wantListAuth := "SharedKey myacct:" + base64.StdEncoding.EncodeToString(mac2.Sum(nil))
	require.Equal(t, wantListAuth, listReq.Header.Get("Authorization"))
}

func TestAzureBackendCRUDAndList(t *testing.T) {
	var mu sync.Mutex
	objs := map[string][]byte{}
	etags := map[string]string{}
	seq := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		require.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "SharedKey acct:"))
		if r.URL.Query().Get("comp") == "list" {
			require.Equal(t, "/cont", r.URL.Path)
			if r.URL.Query().Get("prefix") == "pfx/errread" {
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("short"))
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			if r.URL.Query().Get("marker") == "" {
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><EnumerationResults><Blobs><Blob><Name>pfx/a.bcv</Name><Properties><Content-Length>5</Content-Length><Etag>"e1"</Etag><Last-Modified>Mon, 02 Jan 2006 15:04:05 GMT</Last-Modified></Properties></Blob></Blobs><NextMarker>page2</NextMarker></EnumerationResults>`))
				return
			}
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><EnumerationResults><Blobs><Blob><Name>pfx/b.bcv</Name><Properties><Content-Length>6</Content-Length><Etag>"e2"</Etag><Last-Modified>Mon, 02 Jan 2006 15:04:05 GMT</Last-Modified></Properties></Blob></Blobs><NextMarker></NextMarker></EnumerationResults>`))
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/cont/")
		switch r.Method {
		case http.MethodPut:
			if r.Header.Get("If-None-Match") == "*" {
				if _, exists := objs[key]; exists {
					w.WriteHeader(http.StatusConflict)
					return
				}
			}
			if im := r.Header.Get("If-Match"); im != "" {
				if et, ok := etags[key]; !ok || `"`+et+`"` != im {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			body, _ := io.ReadAll(r.Body)
			seq++
			et := "etag-" + string(rune('0'+seq))
			objs[key] = body
			etags[key] = et
			w.Header().Set("ETag", `"`+et+`"`)
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			if strings.HasSuffix(key, "boom.bcv") {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("err"))
				return
			}
			data, ok := objs[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if inm := r.Header.Get("If-None-Match"); inm != "" && inm == `"`+etags[key]+`"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"`+etags[key]+`"`)
			// Deliberately omit Content-Length (chunked via Flush) to exercise fallback.
			if fl, ok := w.(http.Flusher); ok {
				w.WriteHeader(http.StatusOK)
				fl.Flush()
			}
			_, _ = w.Write(data)
		case http.MethodDelete:
			if im := r.Header.Get("If-Match"); im != "" {
				if et, ok := etags[key]; !ok || `"`+et+`"` != im {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			if _, ok := objs[key]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(objs, key)
			delete(etags, key)
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(srv.Close)

	b, err := New(Config{
		AccountName: "acct",
		AccountKey:  testAccountKey(),
		Container:   "cont",
		KeyPrefix:   "pfx",
	})
	require.NoError(t, err)
	b.baseURL = srv.URL

	ctx := context.Background()
	et1, err := b.Put(ctx, "a.bcv", bytes.NewBufferString("hello"), backend.PutOptions{ContentType: "application/octet-stream"})
	require.NoError(t, err)
	require.NotEmpty(t, et1)

	obj, err := b.Get(ctx, "a.bcv")
	require.NoError(t, err)
	got, err := io.ReadAll(obj.Body)
	require.NoError(t, err)
	require.NoError(t, obj.Body.Close())
	require.Equal(t, "hello", string(got))
	require.Equal(t, int64(5), obj.Size)

	_, err = b.Get(ctx, "boom.bcv")
	require.Error(t, err)

	_, err = b.GetIfNoneMatch(ctx, "a.bcv", et1)
	require.ErrorIs(t, err, backend.ErrNotModified)

	_, err = b.GetIfNoneMatch(ctx, "missing.bcv", et1)
	require.ErrorIs(t, err, backend.ErrNotFound)

	_, err = b.GetIfNoneMatch(ctx, "boom.bcv", et1)
	require.Error(t, err)

	obj2, err := b.GetIfNoneMatch(ctx, "a.bcv", backend.ETag("other"))
	require.NoError(t, err)
	require.NoError(t, obj2.Body.Close())
	require.Equal(t, int64(5), obj2.Size)

	_, err = b.PutIfMatch(ctx, "a.bcv", bytes.NewBufferString("dup"), backend.PutOptions{}, backend.ETagAny)
	require.ErrorIs(t, err, backend.ErrPreconditionFailed)

	et2, err := b.PutIfMatch(ctx, "a.bcv", bytes.NewBufferString("world!"), backend.PutOptions{}, et1)
	require.NoError(t, err)
	require.NotEqual(t, et1, et2)

	var listed []string
	for info, lerr := range b.List(ctx, "") {
		require.NoError(t, lerr)
		listed = append(listed, info.Key)
		require.False(t, info.LastModified.IsZero())
	}
	require.Equal(t, []string{"a.bcv", "b.bcv"}, listed)

	var listErr error
	for _, lerr := range b.List(ctx, "errread") {
		if lerr != nil {
			listErr = lerr
			break
		}
	}
	require.Error(t, listErr)

	require.ErrorIs(t, b.DeleteIfMatch(ctx, "a.bcv", backend.ETag("wrong")), backend.ErrPreconditionFailed)
	require.NoError(t, b.DeleteIfMatch(ctx, "a.bcv", et2))
	require.NoError(t, b.Delete(ctx, "a.bcv")) // idempotent 404
	_, err = b.Get(ctx, "a.bcv")
	require.ErrorIs(t, err, backend.ErrNotFound)

	_, err = b.Put(ctx, "nil.bcv", nil, backend.PutOptions{})
	require.NoError(t, err)
	objNil, err := b.GetIfNoneMatch(ctx, "nil.bcv", backend.ETagAny)
	require.NoError(t, err)
	require.NoError(t, objNil.Body.Close())
}
