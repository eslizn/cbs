// Package fault provides a fault-injecting Backend wrapper for resilience
// testing (error injection). It delegates all operations to an inner
// Backend and can selectively inject errors based on operation type and
// call count.
//
// Usage:
//
//	fb := fault.New(fsBackend)
//	fb.Inject(backend.ErrPreconditionFailed).On("PutIfMatch").AtCall(2)
//	// 2nd PutIfMatch call will return ErrPreconditionFailed
package fault

import (
	"context"
	"fmt"
	"io"
	"iter"
	"sync"

	"github.com/eslizn/cbs/cloud/backend"
)

// Backend wraps an inner Backend and injects faults.
type Backend struct {
	inner    backend.Backend
	mu       sync.Mutex
	rules    []rule
	callNums map[string]int // method → cumulative call count
}

// rule describes one fault injection.
type rule struct {
	method string // "Get", "Put", "PutIfMatch", "Delete", etc.
	callN  int    // 1-based call number to trigger on
	err    error  // error to inject
}

// New creates a fault-injecting backend wrapping inner.
func New(inner backend.Backend) *Backend {
	return &Backend{
		inner:    inner,
		callNums: make(map[string]int),
	}
}

// Builder builds a fault injection rule with a fluent API.
type Builder struct {
	b  *Backend
	ru rule
}

// Inject starts building a fault injection for the given error.
func (b *Backend) Inject(err error) *Builder {
	return &Builder{b: b, ru: rule{err: err}}
}

// On restricts the injection to a specific method name.
func (bb *Builder) On(method string) *Builder {
	bb.ru.method = method
	return bb
}

// AtCall sets the 1-based call number that triggers the fault.
func (bb *Builder) AtCall(n int) *Builder {
	bb.ru.callN = n
	return bb
}

// Add registers the rule and returns the Backend for chaining.
func (bb *Builder) Add() *Backend {
	if bb.ru.method == "" {
		panic("fault: On() must be called before Add()")
	}
	if bb.ru.callN <= 0 {
		panic("fault: AtCall() must be called with n > 0 before Add()")
	}
	bb.b.mu.Lock()
	defer bb.b.mu.Unlock()
	bb.b.rules = append(bb.b.rules, bb.ru)
	return bb.b
}

// Reset clears all injection rules and call counters.
func (b *Backend) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rules = nil
	b.callNums = make(map[string]int)
}

// CallCount returns how many times a method was called.
func (b *Backend) CallCount(method string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.callNums[method]
}

func (b *Backend) nextCall(method string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.callNums[method]++
	n := b.callNums[method]
	// Check all matching rules.
	for _, r := range b.rules {
		if r.method == method && r.callN == n {
			return -1 // signal fault
		}
	}
	return n
}

func (b *Backend) injectError(method string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.rules {
		if r.method == method && r.callN == b.callNums[method] {
			// Wrap so callers can use errors.Is.
			return r.err
		}
	}
	return nil
}

func (b *Backend) maybeInject(method string) error {
	if b.nextCall(method) == -1 {
		return b.injectError(method)
	}
	return nil
}

// Capabilities delegates to inner.
func (b *Backend) Capabilities() backend.Capabilities {
	return b.inner.Capabilities()
}

// List delegates to inner (fault injection not supported for iterators).
func (b *Backend) List(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error] {
	b.maybeInject("List") // record the call but don't block
	return b.inner.List(ctx, prefix)
}

// Get with optional fault injection.
func (b *Backend) Get(ctx context.Context, key string) (*backend.Object, error) {
	if err := b.maybeInject("Get"); err != nil {
		return nil, err
	}
	return b.inner.Get(ctx, key)
}

// GetIfNoneMatch with optional fault injection.
func (b *Backend) GetIfNoneMatch(ctx context.Context, key string, ifNoneMatch backend.ETag) (*backend.Object, error) {
	if err := b.maybeInject("GetIfNoneMatch"); err != nil {
		return nil, err
	}
	return b.inner.GetIfNoneMatch(ctx, key, ifNoneMatch)
}

// Put with optional fault injection.
func (b *Backend) Put(ctx context.Context, key string, body io.Reader, opts backend.PutOptions) (backend.ETag, error) {
	if err := b.maybeInject("Put"); err != nil {
		return "", err
	}
	// Ensure body is consumed on inject path (caller may rely on it).
	if body != nil {
		_, _ = io.Copy(io.Discard, body)
	}
	return b.inner.Put(ctx, key, body, opts)
}

// PutIfMatch with optional fault injection.
func (b *Backend) PutIfMatch(ctx context.Context, key string, body io.Reader, opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	// Check before consuming body.
	if err := b.maybeInject("PutIfMatch"); err != nil {
		if body != nil {
			_, _ = io.Copy(io.Discard, body)
		}
		return "", err
	}
	return b.inner.PutIfMatch(ctx, key, body, opts, ifMatch)
}

// Delete with optional fault injection.
func (b *Backend) Delete(ctx context.Context, key string) error {
	if err := b.maybeInject("Delete"); err != nil {
		return err
	}
	return b.inner.Delete(ctx, key)
}

// DeleteIfMatch with optional fault injection.
func (b *Backend) DeleteIfMatch(ctx context.Context, key string, ifMatch backend.ETag) error {
	if err := b.maybeInject("DeleteIfMatch"); err != nil {
		return err
	}
	return b.inner.DeleteIfMatch(ctx, key, ifMatch)
}

// Compile-time interface check.
var _ backend.Backend = (*Backend)(nil)

// FaultError wraps an injected error so tests can detect injection.
type FaultError struct {
	Method string
	Err    error
}

func (e *FaultError) Error() string {
	return fmt.Sprintf("fault injected: %s → %v", e.Method, e.Err)
}

func (e *FaultError) Unwrap() error {
	return e.Err
}
