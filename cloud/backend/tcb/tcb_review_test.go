package tcb

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/stretchr/testify/require"
)

func TestCloudBaseEdgeErrorsAndShortTTL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/auth/v1/token/clientCredential":
			w.Header().Set("Content-Type", "application/json")
			// Short TTL (<= 60s) exercises margin = ttl / 2.
			_, _ = w.Write([]byte(`{"access_token":"short-jwt","expires_in":30}`))
		case r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/missing"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/boom"):
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "INTERNAL", "message": "boom"})
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/boom"):
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "INTERNAL", "message": "del-boom"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	b, err := New(Config{
		Endpoint:  server.URL,
		BucketID:  "bucket",
		SecretID:  "cid",
		SecretKey: "csec",
	})
	require.NoError(t, err)

	ctx := context.Background()
	_, err = b.PutIfMatch(ctx, "missing", bytes.NewBufferString("x"), backend.PutOptions{}, backend.ETag("e1"))
	require.ErrorIs(t, err, backend.ErrPreconditionFailed)

	_, err = b.PutIfMatch(ctx, "boom", bytes.NewBufferString("x"), backend.PutOptions{}, backend.ETag("e1"))
	require.Error(t, err)
	require.NotErrorIs(t, err, backend.ErrPreconditionFailed)

	require.ErrorIs(t, b.DeleteIfMatch(ctx, "missing", backend.ETag("e1")), backend.ErrPreconditionFailed)
	require.Error(t, b.Delete(ctx, "boom"))

	// Direct status/code mapping checks.
	require.ErrorIs(t, mapStatusError(http.StatusNotFound, "", ""), backend.ErrNotFound)
	require.ErrorIs(t, mapStatusError(http.StatusNotModified, "", ""), backend.ErrNotModified)
	require.ErrorIs(t, mapStatusError(http.StatusBadRequest, "OBJECT_NOT_EXIST", ""), backend.ErrNotFound)
	require.ErrorIs(t, mapStatusError(http.StatusBadRequest, "OBJECT_ALREADY_EXIST", ""), backend.ErrPreconditionFailed)
	require.Contains(t, mapStatusError(http.StatusBadGateway, "BAD_GW", "oops").Error(), "502")

	_, err = b.GetIfNoneMatch(ctx, "missing", backend.ETagAny)
	require.ErrorIs(t, err, backend.ErrNotFound)
	_, err = b.Put(ctx, "missing", nil, backend.PutOptions{})
	require.Error(t, err)
	_, err = b.Put(ctx, "missing", tcbErrReader{}, backend.PutOptions{})
	require.Error(t, err)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	var listErr error
	for _, lerr := range b.List(canceled, "") {
		listErr = lerr
	}
	require.ErrorIs(t, listErr, context.Canceled)
}

type tcbErrReader struct{}

func (tcbErrReader) Read([]byte) (int, error) { return 0, context.Canceled }
