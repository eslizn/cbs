// Package backendtest provides a portable contract test suite used by every
// backend.Backend implementation. Importing this package is only sensible in
// _test.go files.
package backendtest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend"
)

// RunContract drives a Backend through the suite of behaviours all
// implementations must satisfy.
func RunContract(t *testing.T, b backend.Backend) {
	t.Helper()
	ctx := context.Background()

	t.Run("get missing", func(t *testing.T) {
		_, err := b.Get(ctx, "nonexistent")
		require.ErrorIs(t, err, backend.ErrNotFound)
	})

	t.Run("put then get", func(t *testing.T) {
		etag1, err := b.Put(ctx, "k1", strings.NewReader("hello"), backend.PutOptions{})
		require.NoError(t, err)
		require.NotEmpty(t, etag1)

		obj, err := b.Get(ctx, "k1")
		require.NoError(t, err)
		body, err := io.ReadAll(obj.Body)
		require.NoError(t, err)
		require.NoError(t, obj.Body.Close())
		require.Equal(t, "hello", string(body))
		require.Equal(t, etag1, obj.ETag)
		require.Equal(t, int64(5), obj.Size)
	})

	t.Run("get-if-none-match", func(t *testing.T) {
		etag, err := b.Put(ctx, "k_inm", strings.NewReader("x"), backend.PutOptions{})
		require.NoError(t, err)

		obj, err := b.GetIfNoneMatch(ctx, "k_inm", etag)
		require.ErrorIs(t, err, backend.ErrNotModified)
		require.Nil(t, obj)

		obj, err = b.GetIfNoneMatch(ctx, "k_inm", backend.ETag("definitely-different-etag"))
		require.NoError(t, err)
		require.NotNil(t, obj)
		_ = obj.Body.Close()
	})

	t.Run("put-if-match conditional", func(t *testing.T) {
		etag1, err := b.PutIfMatch(ctx, "k_oc", strings.NewReader("v1"), backend.PutOptions{}, backend.ETagAny)
		require.NoError(t, err)
		require.NotEmpty(t, etag1)

		_, err = b.PutIfMatch(ctx, "k_oc", strings.NewReader("v2"), backend.PutOptions{}, backend.ETagAny)
		require.ErrorIs(t, err, backend.ErrPreconditionFailed)

		_, err = b.PutIfMatch(ctx, "k_oc", strings.NewReader("v3"), backend.PutOptions{}, backend.ETag("wrong"))
		require.ErrorIs(t, err, backend.ErrPreconditionFailed)

		etag2, err := b.PutIfMatch(ctx, "k_oc", strings.NewReader("v3"), backend.PutOptions{}, etag1)
		require.NoError(t, err)
		require.NotEqual(t, etag1, etag2)
	})

	t.Run("delete idempotent", func(t *testing.T) {
		_, err := b.Put(ctx, "k_del", strings.NewReader("d"), backend.PutOptions{})
		require.NoError(t, err)
		require.NoError(t, b.Delete(ctx, "k_del"))
		require.NoError(t, b.Delete(ctx, "k_del"))
	})

	t.Run("delete-if-match", func(t *testing.T) {
		etag, err := b.Put(ctx, "k_doc", strings.NewReader("x"), backend.PutOptions{})
		require.NoError(t, err)
		err = b.DeleteIfMatch(ctx, "k_doc", backend.ETag("wrong"))
		require.ErrorIs(t, err, backend.ErrPreconditionFailed)
		require.NoError(t, b.DeleteIfMatch(ctx, "k_doc", etag))
		_, err = b.Get(ctx, "k_doc")
		require.ErrorIs(t, err, backend.ErrNotFound)
	})

	t.Run("list with prefix", func(t *testing.T) {
		for _, k := range []string{"prefix_a", "prefix_b", "other"} {
			_, err := b.Put(ctx, k, strings.NewReader(k), backend.PutOptions{})
			require.NoError(t, err)
		}
		var found []string
		for info, err := range b.List(ctx, "prefix_") {
			require.NoError(t, err)
			found = append(found, info.Key)
		}
		require.Len(t, found, 2)
		require.Contains(t, found, "prefix_a")
		require.Contains(t, found, "prefix_b")
	})

	t.Run("invalid key rejected", func(t *testing.T) {
		_, err := b.Put(ctx, "../escape", strings.NewReader("x"), backend.PutOptions{})
		require.ErrorIs(t, err, backend.ErrInvalidKey)
		_, err = b.Put(ctx, "with/slash", strings.NewReader("x"), backend.PutOptions{})
		require.ErrorIs(t, err, backend.ErrInvalidKey)
		_, err = b.Put(ctx, "", strings.NewReader("x"), backend.PutOptions{})
		require.ErrorIs(t, err, backend.ErrInvalidKey)
	})

	t.Run("concurrent put-if-match", func(t *testing.T) {
		etag, err := b.Put(ctx, "k_concurrent", strings.NewReader("seed"), backend.PutOptions{})
		require.NoError(t, err)

		const G = 16
		var wg sync.WaitGroup
		var winners atomic.Int32
		for i := 0; i < G; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := b.PutIfMatch(ctx, "k_concurrent",
					bytes.NewReader([]byte("x")),
					backend.PutOptions{}, etag)
				if err == nil {
					winners.Add(1)
					return
				}
				if !errors.Is(err, backend.ErrPreconditionFailed) {
					t.Errorf("unexpected error: %v", err)
				}
			}()
		}
		wg.Wait()
		require.Equal(t, int32(1), winners.Load(), "exactly one writer wins")
	})
}
