// Package backend defines the cloud storage abstraction used by cbs
// container code (manifest, blocks, kv).
//
// Implementations supply the seven operations needed for CBS protocol:
// List, Get, GetIfNoneMatch, Put, PutIfMatch, Delete, DeleteIfMatch. ETag
// semantics are opaque per backend; the only contract is "same content same
// etag, suitable for If-Match conditional writes".
package backend

import (
	"context"
	"errors"
	"io"
	"iter"
	"time"
)

// ETag is an opaque conditional-write token.
//
// **Opacity contract**: callers must NOT parse ETag content, compute MD5
// over it, or compare against object content hashes. SSE-KMS and similar
// features can break "ETag == MD5" assumptions silently. The only
// guarantee is: same object same content → same ETag, usable as IfMatch.
type ETag string

// ETagAny passed to PutIfMatch means "If-None-Match: *", i.e. "succeed only
// if the object does not exist".
const ETagAny ETag = ""

// ObjectInfo is metadata for a single object returned by List.
type ObjectInfo struct {
	Key          string
	Size         int64
	ETag         ETag
	Date         time.Time // HTTP Date when the backend exposes it
	LastModified time.Time
	// HTTPDate and HTTPLastModified preserve the source header values when
	// the transport exposes them. Backends without raw response headers may
	// provide canonical RFC 1123 values derived from Date/LastModified.
	HTTPDate         string
	HTTPLastModified string
}

// Object combines info with a streaming Body. Callers must Close Body.
type Object struct {
	ObjectInfo
	Body io.ReadCloser
}

// PutOptions tunes a single Put / PutIfMatch call.
type PutOptions struct {
	ContentType   string // default "application/octet-stream"
	ContentLength int64  // < 0 → backend may chunk-encode
}

// Capabilities advertises optional behaviours.
type Capabilities struct {
	ConditionalPut    bool
	ConditionalDelete bool
	BatchDelete       bool
}

// Backend is the storage facade that all CBS cloud providers implement.
type Backend interface {
	// List enumerates objects whose key starts with prefix. Yields
	// (ObjectInfo, error) pairs; a non-nil error terminates iteration.
	List(ctx context.Context, prefix string) iter.Seq2[ObjectInfo, error]

	// Get returns the object at key. Returns ErrNotFound if absent.
	Get(ctx context.Context, key string) (*Object, error)
	// GetIfNoneMatch returns the object only if its ETag differs from
	// ifNoneMatch. Returns ErrNotModified if the ETag matches.
	GetIfNoneMatch(ctx context.Context, key string, ifNoneMatch ETag) (*Object, error)

	// Put writes body to key unconditionally. Returns the new ETag.
	Put(ctx context.Context, key string, body io.Reader, opts PutOptions) (ETag, error)
	// PutIfMatch writes body only if the current object's ETag equals
	// ifMatch. ifMatch == ETagAny means "only create if absent". Returns
	// ErrPreconditionFailed on mismatch.
	PutIfMatch(ctx context.Context, key string, body io.Reader, opts PutOptions, ifMatch ETag) (ETag, error)

	// Delete removes the object at key. Missing object is not an error.
	Delete(ctx context.Context, key string) error
	// DeleteIfMatch removes the object only if its ETag equals ifMatch.
	// Returns ErrPreconditionFailed on mismatch.
	DeleteIfMatch(ctx context.Context, key string, ifMatch ETag) error

	// Capabilities reports which optional features the backend supports.
	Capabilities() Capabilities
}

// BatchDeleter is an optional extension implemented by backends (such as S3)
// that support multi-object deletion in a single RPC.
type BatchDeleter interface {
	DeleteBatch(ctx context.Context, keys []string) error
}

// Sentinel errors. Callers use errors.Is.
var (
	ErrNotFound           = errors.New("backend: not found")
	ErrNotModified        = errors.New("backend: not modified")
	ErrPreconditionFailed = errors.New("backend: precondition failed")
	ErrUnsupportedCapab   = errors.New("backend: capability not supported")
	ErrInvalidKey         = errors.New("backend: invalid key")
)
