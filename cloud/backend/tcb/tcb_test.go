package tcb

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/stretchr/testify/require"
)

type fakeStorage struct {
	sync.Mutex
	objects map[string][]byte
}

func (f *fakeStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 4 || parts[0] != "v1" || parts[1] != "storages" || parts[2] != "object" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if parts[3] == "list" {
		f.list(w, r)
		return
	}
	key := strings.Join(parts[4:], "/")
	if parts[3] == "authenticated" {
		key = strings.Join(parts[5:], "/")
	}
	if parts[3] == "info" && len(parts) > 4 {
		key = strings.Join(parts[6:], "/")
	}
	value, exists := f.objects[key]
	etag := fmt.Sprintf("etag-%d", len(value))
	switch r.Method {
	case http.MethodHead:
		if !exists {
			f.error(w, 404, "OBJECT_NOT_EXIST")
			return
		}
		w.Header().Set("ETag", `"`+etag+`"`)
		w.Header().Set("Content-Length", fmt.Sprint(len(value)))
	case http.MethodGet:
		if !exists {
			f.error(w, 404, "OBJECT_NOT_EXIST")
			return
		}
		if strings.Trim(r.Header.Get("If-None-Match"), `"`) == etag {
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", `"`+etag+`"`)
		w.Header().Set("Content-Length", fmt.Sprint(len(value)))
		_, _ = w.Write(value)
	case http.MethodPost:
		if _, exists := f.objects[key]; exists && r.Header.Get("X-Upsert") != "true" {
			f.error(w, 409, "OBJECT_ALREADY_EXIST")
			return
		}
		body, _ := io.ReadAll(r.Body)
		f.objects[key] = body
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": key, "Key": key})
	case http.MethodDelete:
		if !exists {
			f.error(w, 404, "OBJECT_NOT_EXIST")
			return
		}
		delete(f.objects, key)
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeStorage) list(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Prefix string `json:"prefix"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	objects := make([]map[string]any, 0)
	for key, value := range f.objects {
		if strings.HasPrefix(key, request.Prefix) {
			objects = append(objects, map[string]any{"name": key, "size": len(value), "etag": fmt.Sprintf("etag-%d", len(value))})
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"objects": objects, "folders": []any{}, "hasNext": false})
}

func (f *fakeStorage) error(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": code})
}

func newTestBackend(t *testing.T, fake *fakeStorage) backend.Backend {
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	b, err := New(Config{Endpoint: server.URL, BucketID: "bucket", AccessToken: "token"})
	require.NoError(t, err)
	return b
}

func TestCloudBasePGStorageCRUD(t *testing.T) {
	b := newTestBackend(t, &fakeStorage{objects: make(map[string][]byte)})
	etag, err := b.Put(t.Context(), "manifest", bytes.NewBufferString("hello"), backend.PutOptions{ContentType: "application/octet-stream"})
	require.NoError(t, err)
	require.Equal(t, backend.ETag("etag-5"), etag)
	obj, err := b.Get(t.Context(), "manifest")
	require.NoError(t, err)
	body, err := io.ReadAll(obj.Body)
	require.NoError(t, err)
	require.NoError(t, obj.Body.Close())
	require.Equal(t, "hello", string(body))
	_, err = b.GetIfNoneMatch(t.Context(), "manifest", etag)
	require.ErrorIs(t, err, backend.ErrNotModified)
	var listed []string
	for info, err := range b.List(t.Context(), "") {
		require.NoError(t, err)
		listed = append(listed, info.Key)
	}
	require.Equal(t, []string{"manifest"}, listed)
	require.NoError(t, b.Delete(t.Context(), "manifest"))
	// Backend.Delete is idempotent when the object is already absent.
	require.NoError(t, b.Delete(t.Context(), "manifest"))
}

func TestCloudBasePGStoragePutOverwrites(t *testing.T) {
	b := newTestBackend(t, &fakeStorage{objects: make(map[string][]byte)})
	etag1, err := b.Put(t.Context(), "manifest", bytes.NewBufferString("v1"), backend.PutOptions{})
	require.NoError(t, err)
	etag2, err := b.Put(t.Context(), "manifest", bytes.NewBufferString("v2-longer"), backend.PutOptions{})
	require.NoError(t, err)
	require.NotEqual(t, etag1, etag2)
	obj, err := b.Get(t.Context(), "manifest")
	require.NoError(t, err)
	body, err := io.ReadAll(obj.Body)
	require.NoError(t, err)
	require.NoError(t, obj.Body.Close())
	require.Equal(t, "v2-longer", string(body))
	// PutIfMatch(ETagAny) stays create-only: overwriting an existing key fails.
	_, err = b.PutIfMatch(t.Context(), "manifest", bytes.NewBufferString("v3"), backend.PutOptions{}, backend.ETagAny)
	require.ErrorIs(t, err, backend.ErrPreconditionFailed)
}
func TestCloudBasePGStorageClientCredentialsConcurrent(t *testing.T) {
	fake := &fakeStorage{objects: make(map[string][]byte)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/v1/token/clientCredential" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"jwt-token","expires_in":3600}`))
			return
		}
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	b, err := New(Config{Endpoint: server.URL, BucketID: "bucket", SecretID: "sid", SecretKey: "sk"})
	require.NoError(t, err)

	const workers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			key := fmt.Sprintf("obj-%d", n)
			_, putErr := b.Put(t.Context(), key, bytes.NewBufferString("x"), backend.PutOptions{})
			_, getErr := b.Get(t.Context(), key)
			mu.Lock()
			if putErr != nil {
				errs = append(errs, putErr)
			}
			if getErr != nil {
				errs = append(errs, getErr)
			}
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	require.Empty(t, errs)
}
func TestCloudBasePGStorageConditionsAreBestEffort(t *testing.T) {
	b := newTestBackend(t, &fakeStorage{objects: make(map[string][]byte)})
	require.False(t, b.Capabilities().ConditionalPut)
	require.False(t, b.Capabilities().ConditionalDelete)
	etag, err := b.Put(t.Context(), "manifest", bytes.NewBufferString("v1"), backend.PutOptions{})
	require.NoError(t, err)
	_, err = b.PutIfMatch(t.Context(), "manifest", bytes.NewBufferString("v2"), backend.PutOptions{}, backend.ETag("wrong"))
	require.ErrorIs(t, err, backend.ErrPreconditionFailed)
	require.NoError(t, b.DeleteIfMatch(t.Context(), "manifest", etag))
}
