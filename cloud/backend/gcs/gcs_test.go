package gcs

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/stretchr/testify/require"
)

func TestGCSBackendCRUDAndEscaping(t *testing.T) {
	var mu sync.Mutex
	objs := map[string][]byte{}
	etags := map[string]string{}
	seq := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/o"):
			name := r.URL.Query().Get("name")
			require.Empty(t, r.Header.Get("If-Match"), "GCS JSON API must use ifGenerationMatch, not If-Match header")
			if igm := r.URL.Query().Get("ifGenerationMatch"); igm != "" {
				if igm == "0" {
					if _, exists := objs[name]; exists {
						w.WriteHeader(http.StatusPreconditionFailed)
						return
					}
				} else {
					if gen, ok := etags[name]; !ok || gen != igm {
						w.WriteHeader(http.StatusPreconditionFailed)
						return
					}
				}
			}
			body, _ := io.ReadAll(r.Body)
			seq++
			gen := "100" + string(rune('0'+seq))
			objs[name] = body
			etags[name] = gen
			_ = json.NewEncoder(w).Encode(gcsObject{Name: name, Generation: gen, ETag: `"et-` + gen + `"`})

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/o"):
			prefix := r.URL.Query().Get("prefix")
			var items []gcsObject
			for k := range objs {
				if strings.HasPrefix(k, prefix) {
					items = append(items, gcsObject{Name: k, Generation: etags[k], ETag: `"et-` + etags[k] + `"`, Size: "5"})
				}
			}
			_ = json.NewEncoder(w).Encode(gcsListResponse{Items: items})

		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/o/"):
			name := r.URL.Path[strings.Index(r.URL.Path, "/o/")+3:]
			data, ok := objs[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte("missing"))
				return
			}
			if ignm := r.URL.Query().Get("ifGenerationNotMatch"); ignm != "" {
				if ignm == etags[name] {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
			w.Header().Set("X-Goog-Generation", etags[name])
			w.Header().Set("ETag", `"et-`+etags[name]+`"`)
			// Use chunked transfer (flush before write) to test missing Content-Length fallback.
			if fl, ok := w.(http.Flusher); ok {
				w.WriteHeader(http.StatusOK)
				fl.Flush()
			}
			_, _ = w.Write(data)

		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/o/"):
			name := r.URL.Path[strings.Index(r.URL.Path, "/o/")+3:]
			require.Empty(t, r.Header.Get("If-Match"), "GCS JSON API DELETE must use ifGenerationMatch, not If-Match header")
			if strings.HasSuffix(name, "fail500.bcv") {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("server boom"))
				return
			}
			if igm := r.URL.Query().Get("ifGenerationMatch"); igm != "" {
				if gen, ok := etags[name]; !ok || gen != igm {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			if _, ok := objs[name]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(objs, name)
			delete(etags, name)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)

	b, err := New(Config{
		Bucket:     "my-bucket",
		KeyPrefix:  "p&q=1",
		AuthMethod: AccessTokenAuth{Token: "tok"},
	})
	require.NoError(t, err)
	b.storageURL = srv.URL
	b.uploadURL = srv.URL
	b.downloadURL = srv.URL

	ctx := context.Background()
	// Special chars in prefix (& and =) must be query-escaped in name=.
	et1, err := b.Put(ctx, "a+b.bcv", bytes.NewBufferString("hello"), backend.PutOptions{ContentType: "application/octet-stream"})
	require.NoError(t, err)
	require.Equal(t, backend.ETag("1001"), et1)

	// Verify gcsETag fallback when generation is absent.
	require.Equal(t, backend.ETag("raw"), gcsETag("", `"raw"`))

	obj, err := b.Get(ctx, "a+b.bcv")
	require.NoError(t, err)
	got, err := io.ReadAll(obj.Body)
	require.NoError(t, err)
	require.NoError(t, obj.Body.Close())
	require.Equal(t, "hello", string(got))
	require.Equal(t, int64(5), obj.Size)
	require.Equal(t, et1, obj.ETag)

	_, err = b.GetIfNoneMatch(ctx, "a+b.bcv", et1)
	require.ErrorIs(t, err, backend.ErrNotModified)

	obj2, err := b.GetIfNoneMatch(ctx, "a+b.bcv", backend.ETag("9999"))
	require.NoError(t, err)
	require.NoError(t, obj2.Body.Close())
	require.Equal(t, int64(5), obj2.Size)

	_, err = b.PutIfMatch(ctx, "a+b.bcv", bytes.NewBufferString("dup"), backend.PutOptions{}, backend.ETagAny)
	require.ErrorIs(t, err, backend.ErrPreconditionFailed)

	_, err = b.PutIfMatch(ctx, "a+b.bcv", bytes.NewBufferString("bad"), backend.PutOptions{}, backend.ETag(`"9999"`))
	require.ErrorIs(t, err, backend.ErrPreconditionFailed)

	et2, err := b.PutIfMatch(ctx, "a+b.bcv", bytes.NewBufferString("world"), backend.PutOptions{}, et1)
	require.NoError(t, err)
	require.NotEqual(t, et1, et2)

	var listed []string
	for info, lerr := range b.List(ctx, "") {
		require.NoError(t, lerr)
		require.Equal(t, et2, info.ETag)
		listed = append(listed, info.Key)
	}
	require.Equal(t, []string{"a+b.bcv"}, listed)

	// Delete error must preserve server error body (body not closed prematurely).
	err = b.Delete(ctx, "fail500.bcv")
	require.Error(t, err)
	require.Contains(t, err.Error(), "server boom")

	err = b.DeleteIfMatch(ctx, "fail500.bcv", backend.ETag("1001"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "server boom")

	require.ErrorIs(t, b.DeleteIfMatch(ctx, "a+b.bcv", backend.ETag("9999")), backend.ErrPreconditionFailed)
	_, err = b.Put(ctx, "del.bcv", bytes.NewBufferString("bye"), backend.PutOptions{})
	require.NoError(t, err)
	require.NoError(t, b.Delete(ctx, "del.bcv"))
	require.NoError(t, b.DeleteIfMatch(ctx, "a+b.bcv", et2))
	require.NoError(t, b.Delete(ctx, "a+b.bcv"))

	_, err = b.Put(ctx, "nil.bcv", nil, backend.PutOptions{})
	require.NoError(t, err)
	_, err = b.Put(ctx, "errbody.bcv", errBodyReader{}, backend.PutOptions{})
	require.Error(t, err)
}

type errBodyReader struct{}

func (errBodyReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
