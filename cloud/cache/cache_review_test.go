package cache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/stretchr/testify/require"
)

type funcGetBackend struct {
	backend.Backend
	getFn func(ctx context.Context, key string) (*backend.Object, error)
}

func (f *funcGetBackend) Get(ctx context.Context, key string) (*backend.Object, error) {
	return f.getFn(ctx, key)
}

func TestCache_LeaderCancelAllowsWaiterRetry(t *testing.T) {
	started := make(chan struct{}, 1)
	var calls atomic.Int32
	c := New(&funcGetBackend{
		getFn: func(ctx context.Context, key string) (*backend.Object, error) {
			n := calls.Add(1)
			if n == 1 {
				started <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &backend.Object{Body: io.NopCloser(bytes.NewReader([]byte("ok-after-retry")))}, nil
		},
	}, Config{MaxSlots: 4})

	id := manifest.BlockID{1, 2, 3, 4}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := c.Get(leaderCtx, id, false)
		leaderDone <- err
	}()

	<-started
	waiterDone := make(chan []byte, 1)
	waiterErr := make(chan error, 1)
	go func() {
		ref, err := c.Get(context.Background(), id, false)
		if err != nil {
			waiterErr <- err
			return
		}
		waiterDone <- append([]byte(nil), ref.Bytes...)
	}()

	// Let waiter join inflight map before canceling leader.
	time.Sleep(15 * time.Millisecond)
	cancelLeader()

	require.ErrorIs(t, <-leaderDone, context.Canceled)
	select {
	case err := <-waiterErr:
		require.NoError(t, err)
	case got := <-waiterDone:
		require.Equal(t, []byte("ok-after-retry"), got)
	case <-time.After(2 * time.Second):
		t.Fatal("waiter timed out")
	}
}

func TestCache_LeaderPanicUnblocksWaiter(t *testing.T) {
	started := make(chan struct{}, 1)
	proceed := make(chan struct{})
	c := New(&funcGetBackend{
		getFn: func(ctx context.Context, key string) (*backend.Object, error) {
			started <- struct{}{}
			<-proceed
			panic("boom")
		},
	}, Config{MaxSlots: 4})

	id := manifest.BlockID{9, 8, 7, 6}
	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		_, _ = c.Get(context.Background(), id, false)
	}()

	<-started
	waiterErr := make(chan error, 1)
	go func() {
		_, err := c.Get(context.Background(), id, false)
		waiterErr <- err
	}()

	time.Sleep(15 * time.Millisecond)
	close(proceed)

	require.Equal(t, "boom", <-panicked)
	select {
	case err := <-waiterErr:
		require.Error(t, err)
		require.False(t, errors.Is(err, context.Canceled))
	case <-time.After(2 * time.Second):
		t.Fatal("waiter deadlocked after leader panic")
	}
}
