package fault_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/backend/fault"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
)

func newFSBackend(t *testing.T) backend.Backend {
	t.Helper()
	bk, err := fsbk.New(t.TempDir())
	require.NoError(t, err)
	return bk
}

func TestFault_InjectsOnNthCall(t *testing.T) {
	bk := fault.New(newFSBackend(t))
	injected := errors.New("injected error")

	// Inject on 2nd Put call.
	bk.Inject(injected).On("Put").AtCall(2).Add()

	ctx := context.Background()
	body := strings.NewReader("hello")

	// 1st call: should pass through.
	etag, err := bk.Put(ctx, "key1", body, backend.PutOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, etag)

	// 2nd call: should inject.
	body2 := strings.NewReader("world")
	_, err = bk.Put(ctx, "key2", body2, backend.PutOptions{})
	require.ErrorIs(t, err, injected)

	require.Equal(t, 2, bk.CallCount("Put"))
}

func TestFault_MultipleRules(t *testing.T) {
	bk := fault.New(newFSBackend(t))
	ctx := context.Background()

	e1 := errors.New("fail-put-1")
	e2 := errors.New("fail-delete-1")
	bk.Inject(e1).On("Put").AtCall(1).Add()
	bk.Inject(e2).On("Delete").AtCall(1).Add()

	// Both fault on first call of respective methods.
	_, err := bk.Put(ctx, "k", strings.NewReader("x"), backend.PutOptions{})
	require.ErrorIs(t, err, e1)

	err = bk.Delete(ctx, "k")
	require.ErrorIs(t, err, e2)
}

func TestFault_Reset(t *testing.T) {
	bk := fault.New(newFSBackend(t))
	bk.Inject(errors.New("fail")).On("Put").AtCall(1).Add()
	bk.Reset()

	ctx := context.Background()
	_, err := bk.Put(ctx, "k", strings.NewReader("x"), backend.PutOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, bk.CallCount("Put"))
}

func TestFault_DelegatesToInner(t *testing.T) {
	inner := newFSBackend(t)
	bk := fault.New(inner)

	ctx := context.Background()
	// Put something.
	etag, err := bk.Put(ctx, "obj", strings.NewReader("data"), backend.PutOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, etag)

	// Get it back.
	obj, err := bk.Get(ctx, "obj")
	require.NoError(t, err)
	defer obj.Body.Close()

	// Capabilities delegated.
	caps := bk.Capabilities()
	require.True(t, caps.ConditionalPut)
}

func TestFault_GetIfNoneMatch(t *testing.T) {
	bk := fault.New(newFSBackend(t))
	ctx := context.Background()

	// Object doesn't exist: GetIfNoneMatch with ETagAny should succeed (no object).
	errNotFound := errors.New("not-found")
	bk.Inject(errNotFound).On("GetIfNoneMatch").AtCall(1).Add()

	_, err := bk.GetIfNoneMatch(ctx, "missing", backend.ETagAny)
	require.ErrorIs(t, err, errNotFound)
}

func TestFault_PutIfMatchInjection(t *testing.T) {
	bk := fault.New(newFSBackend(t))
	ctx := context.Background()

	// Create an object first.
	etag, err := bk.Put(ctx, "obj", strings.NewReader("v1"), backend.PutOptions{})
	require.NoError(t, err)

	// Inject precondition failure on 1st PutIfMatch.
	bk.Inject(backend.ErrPreconditionFailed).On("PutIfMatch").AtCall(1).Add()

	_, err = bk.PutIfMatch(ctx, "obj", strings.NewReader("v2"), backend.PutOptions{}, etag)
	require.ErrorIs(t, err, backend.ErrPreconditionFailed)

	// 2nd call should work normally.
	require.Equal(t, 1, bk.CallCount("PutIfMatch"))
}
