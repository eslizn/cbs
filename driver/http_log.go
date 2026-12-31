package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"sync"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
)

const (
	defaultHTTPLogMaxEntries = 1000
	defaultHTTPLogTimeout    = 3600 * time.Second
)

type bcvClientContextKey struct{}

func withBCVClient(ctx context.Context, client string) context.Context {
	if client == "" {
		return ctx
	}
	return context.WithValue(ctx, bcvClientContextKey{}, client)
}

func bcvClientFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(bcvClientContextKey{}).(string); ok {
		return v
	}
	return ""
}

type localHTTPLogEntry struct {
	id       int64
	start    time.Time
	end      time.Time
	method   string
	client   string
	logmsg   string
	uri      string
	httpcode int
}

type httpLogBuffer struct {
	mu      sync.Mutex
	nextID  int64
	max     int
	timeout time.Duration
	entries []localHTTPLogEntry
}

func newHTTPLogBuffer(maxEntries int, timeout time.Duration) *httpLogBuffer {
	if maxEntries <= 0 {
		maxEntries = defaultHTTPLogMaxEntries
	}
	if timeout == 0 {
		timeout = defaultHTTPLogTimeout
	}
	return &httpLogBuffer{
		max:     maxEntries,
		timeout: timeout,
	}
}

func (b *httpLogBuffer) pruneLocked(now time.Time) {
	if b.timeout > 0 && len(b.entries) > 0 {
		cutoff := now.Add(-b.timeout)
		drop := 0
		for drop < len(b.entries) && b.entries[drop].end.Before(cutoff) {
			drop++
		}
		if drop > 0 {
			b.entries = b.entries[drop:]
		}
	}
	if b.max > 0 && len(b.entries) > b.max {
		b.entries = b.entries[len(b.entries)-b.max:]
	}
}

func (b *httpLogBuffer) record(method, client, uri string, start, end time.Time, err error) {
	if b == nil {
		return
	}
	code, msg := backendErrToHTTP(err)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextID++
	b.entries = append(b.entries, localHTTPLogEntry{
		id:       b.nextID,
		start:    start,
		end:      end,
		method:   method,
		client:   client,
		logmsg:   msg,
		uri:      uri,
		httpcode: code,
	})
	b.pruneLocked(end)
}

func (b *httpLogBuffer) snapshot(now time.Time) []localHTTPLogEntry {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pruneLocked(now)
	out := make([]localHTTPLogEntry, len(b.entries))
	copy(out, b.entries)
	return out
}

func backendErrToHTTP(err error) (code int, msg string) {
	switch {
	case err == nil:
		return 200, ""
	case errors.Is(err, backend.ErrNotModified):
		return 304, ""
	case errors.Is(err, backend.ErrNotFound):
		return 404, err.Error()
	case errors.Is(err, backend.ErrPreconditionFailed):
		return 412, err.Error()
	default:
		return 500, err.Error()
	}
}

type observingBackend struct {
	inner backend.Backend
	log   *httpLogBuffer
}

type observingBatchBackend struct {
	*observingBackend
	batch backend.BatchDeleter
}

// wrapObservingBackend wraps inner so daemonless CBS operations populate
// bcv_http_log. BatchDeleter is exposed only when inner implements it so
// capability checks stay accurate across FS and S3 backends.
func wrapObservingBackend(inner backend.Backend, log *httpLogBuffer) backend.Backend {
	if inner == nil || log == nil {
		return inner
	}
	ob := &observingBackend{inner: inner, log: log}
	if bd, ok := inner.(backend.BatchDeleter); ok {
		return &observingBatchBackend{observingBackend: ob, batch: bd}
	}
	return ob
}

func (o *observingBackend) List(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error] {
	start := time.Now()
	client := bcvClientFromContext(ctx)
	seq := o.inner.List(ctx, prefix)
	return func(yield func(backend.ObjectInfo, error) bool) {
		var listErr error
		for info, err := range seq {
			if err != nil {
				listErr = err
			}
			if !yield(info, err) {
				break
			}
		}
		o.log.record("LIST", client, prefix, start, time.Now(), listErr)
	}
}

func (o *observingBackend) Get(ctx context.Context, key string) (*backend.Object, error) {
	start := time.Now()
	obj, err := o.inner.Get(ctx, key)
	o.log.record("GET", bcvClientFromContext(ctx), key, start, time.Now(), err)
	return obj, err
}

func (o *observingBackend) GetIfNoneMatch(ctx context.Context, key string, ifNoneMatch backend.ETag) (*backend.Object, error) {
	start := time.Now()
	obj, err := o.inner.GetIfNoneMatch(ctx, key, ifNoneMatch)
	o.log.record("GET", bcvClientFromContext(ctx), key, start, time.Now(), err)
	return obj, err
}

func (o *observingBackend) Put(ctx context.Context, key string, data io.Reader, opts backend.PutOptions) (backend.ETag, error) {
	start := time.Now()
	etag, err := o.inner.Put(ctx, key, data, opts)
	o.log.record("PUT", bcvClientFromContext(ctx), key, start, time.Now(), err)
	return etag, err
}

func (o *observingBackend) PutIfMatch(ctx context.Context, key string, data io.Reader, opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	start := time.Now()
	etag, err := o.inner.PutIfMatch(ctx, key, data, opts, ifMatch)
	o.log.record("PUT", bcvClientFromContext(ctx), key, start, time.Now(), err)
	return etag, err
}

func (o *observingBackend) Delete(ctx context.Context, key string) error {
	start := time.Now()
	err := o.inner.Delete(ctx, key)
	o.log.record("DELETE", bcvClientFromContext(ctx), key, start, time.Now(), err)
	return err
}

func (o *observingBackend) DeleteIfMatch(ctx context.Context, key string, ifMatch backend.ETag) error {
	start := time.Now()
	err := o.inner.DeleteIfMatch(ctx, key, ifMatch)
	o.log.record("DELETE", bcvClientFromContext(ctx), key, start, time.Now(), err)
	return err
}

func (o *observingBackend) Capabilities() backend.Capabilities {
	return o.inner.Capabilities()
}

func (o *observingBatchBackend) DeleteBatch(ctx context.Context, keys []string) error {
	start := time.Now()
	err := o.batch.DeleteBatch(ctx, keys)
	uri := ""
	if len(keys) == 1 {
		uri = keys[0]
	} else if len(keys) > 1 {
		uri = fmt.Sprintf("%s (+%d)", keys[0], len(keys)-1)
	}
	o.log.record("DELETE", bcvClientFromContext(ctx), uri, start, time.Now(), err)
	return err
}

var (
	_ backend.Backend      = (*observingBackend)(nil)
	_ backend.BatchDeleter = (*observingBatchBackend)(nil)
)
