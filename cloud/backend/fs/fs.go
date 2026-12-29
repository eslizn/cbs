// Package fs implements backend.Backend on top of a local directory.
//
// Used primarily for tests and offline development. Each "object" is one
// flat file directly under the root directory; key validation rejects path
// separators and traversal.
//
// ETags are derived deterministically from object content + size:
//
//	etag = lower_hex(sha256(content)[:8]) || "-" || lower_hex(size_u64_be)
//
// PutIfMatch is implemented with a per-key process-local mutex plus
// rename-from-tmp. Concurrent writers in the same process serialise
// safely. Cross-process (separate OS processes sharing the same
// directory) relies on rename atomicity of the tmp file; two
// processes racing PutIfMatch may both see a matching ETag and both
// overwrite. This backend is intended for tests and single-writer
// development, not production multi-writer use.
package fs

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"iter"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/eslizn/cbs/cloud/backend"
)

// Backend is a local-directory backend.
type Backend struct {
	root string
}

// processLocks holds a (root, key) -> *sync.Mutex map shared across every
// fs.Backend in the process. Two Backend instances rooted at the same
// directory must serialise their PutIfMatch / DeleteIfMatch / Put / Delete
// against each other, otherwise the read-then-rename window is racy and
// concurrent CBS writers can lose-update each other's manifest commits.
var processLocks = struct {
	sync.Mutex
	m map[string]*sync.Mutex
}{m: make(map[string]*sync.Mutex)}

func processLockFor(root, key string) *sync.Mutex {
	full := root + "\x00" + key
	processLocks.Lock()
	defer processLocks.Unlock()
	mu, ok := processLocks.m[full]
	if !ok {
		mu = &sync.Mutex{}
		processLocks.m[full] = mu
	}
	return mu
}

// New returns a Backend rooted at dir. dir must exist; New does not create
// it implicitly so the caller is in control of the directory's permissions.
func New(dir string) (*Backend, error) {
	st, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, errors.New("fs backend: root is not a directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return &Backend{root: abs}, nil
}

func (b *Backend) Capabilities() backend.Capabilities {
	return backend.Capabilities{
		ConditionalPut:    true,
		ConditionalDelete: true,
		BatchDelete:       false,
	}
}

func (b *Backend) lockFor(key string) *sync.Mutex {
	return processLockFor(b.root, key)
}

// validateKey enforces the CBS naming rules: no slashes, no leading dot,
// no traversal.
func validateKey(key string) error {
	if key == "" {
		return backend.ErrInvalidKey
	}
	if strings.ContainsAny(key, "/\\") {
		return backend.ErrInvalidKey
	}
	if key == "." || key == ".." || strings.HasPrefix(key, ".") {
		return backend.ErrInvalidKey
	}
	return nil
}

func (b *Backend) pathFor(key string) string {
	return filepath.Join(b.root, key)
}

// computeETag returns the deterministic content-derived etag for buf.
func computeETag(content []byte) backend.ETag {
	sum := sha256.Sum256(content)
	var sizeBuf [8]byte
	binary.BigEndian.PutUint64(sizeBuf[:], uint64(len(content)))
	etag := hex.EncodeToString(sum[:8]) + "-" + hex.EncodeToString(sizeBuf[:])
	return backend.ETag(etag)
}

func (b *Backend) readWithETag(key string) ([]byte, backend.ETag, error) {
	data, err := os.ReadFile(b.pathFor(key))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", backend.ErrNotFound
		}
		return nil, "", err
	}
	return data, computeETag(data), nil
}

// Get returns an in-memory copy of the object's bytes wrapped as a Body
// reader. (For fs backend the file is small enough that streaming brings no
// benefit and is harder to make ctx-cancellable correctly.)
func (b *Backend) Get(ctx context.Context, key string) (*backend.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateKey(key); err != nil {
		return nil, err
	}
	f, err := os.Open(b.pathFor(key))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, backend.ErrNotFound
		}
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	etag := computeETag(data)
	modifiedHeader := st.ModTime().UTC().Format(http.TimeFormat)
	return &backend.Object{
		ObjectInfo: backend.ObjectInfo{
			Key:              key,
			Size:             int64(len(data)),
			ETag:             etag,
			Date:             st.ModTime(),
			LastModified:     st.ModTime(),
			HTTPDate:         modifiedHeader,
			HTTPLastModified: modifiedHeader,
		},
		Body: io.NopCloser(bytesReader(data)),
	}, nil
}

// GetIfNoneMatch returns the object only if its current ETag differs from
// ifNoneMatch. If the ETag matches, returns ErrNotModified.
func (b *Backend) GetIfNoneMatch(ctx context.Context, key string, ifNoneMatch backend.ETag) (*backend.Object, error) {
	obj, err := b.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	if obj.ETag == ifNoneMatch {
		_ = obj.Body.Close()
		return nil, backend.ErrNotModified
	}
	return obj, nil
}

func readOptionalBody(body io.Reader) ([]byte, error) {
	if body == nil {
		return nil, nil
	}
	return io.ReadAll(body)
}

func readListedFile(path string) (os.FileInfo, []byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(path)
	return info, data, err
}

// Put writes content (consuming body fully) and returns the new ETag.
func (b *Backend) Put(ctx context.Context, key string, body io.Reader, _ backend.PutOptions) (backend.ETag, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateKey(key); err != nil {
		return "", err
	}

	mu := b.lockFor(key)
	mu.Lock()
	defer mu.Unlock()

	data, err := readOptionalBody(body)
	if err != nil {
		return "", err
	}
	return b.commitWrite(key, data)
}

// PutIfMatch writes content only if the current object's ETag equals
// ifMatch. ifMatch == ETagAny means "only create if absent".
func (b *Backend) PutIfMatch(ctx context.Context, key string, body io.Reader, _ backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateKey(key); err != nil {
		return "", err
	}

	mu := b.lockFor(key)
	mu.Lock()
	defer mu.Unlock()

	curData, curEtag, err := b.readWithETag(key)
	if ifMatch == backend.ETagAny {
		// Caller wants "only create if absent".
		if err == nil {
			return "", backend.ErrPreconditionFailed
		}
		if !errors.Is(err, backend.ErrNotFound) {
			return "", err
		}
	} else {
		// Caller wants "only update if etag matches".
		if err != nil {
			if errors.Is(err, backend.ErrNotFound) {
				return "", backend.ErrPreconditionFailed
			}
			return "", err
		}
		if curEtag != ifMatch {
			return "", backend.ErrPreconditionFailed
		}
	}
	_ = curData

	data, err := readOptionalBody(body)
	if err != nil {
		return "", err
	}
	return b.commitWrite(key, data)
}

// commitWrite atomically replaces the object via tmp + rename + dir fsync.
func (b *Backend) commitWrite(key string, data []byte) (backend.ETag, error) {
	final := b.pathFor(key)
	tmp, err := os.CreateTemp(b.root, "."+key+".tmp-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", err
	}
	if err := os.Rename(tmpName, final); err != nil {
		cleanup()
		return "", err
	}
	// fsync parent dir so the rename is durable.
	dir, err := os.Open(b.root)
	if err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return computeETag(data), nil
}

// Delete removes the object. Missing object is not an error.
func (b *Backend) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	mu := b.lockFor(key)
	mu.Lock()
	defer mu.Unlock()
	err := os.Remove(b.pathFor(key))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// DeleteIfMatch removes the object only if its current ETag equals ifMatch.
func (b *Backend) DeleteIfMatch(ctx context.Context, key string, ifMatch backend.ETag) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	mu := b.lockFor(key)
	mu.Lock()
	defer mu.Unlock()

	_, curEtag, err := b.readWithETag(key)
	if err != nil {
		if errors.Is(err, backend.ErrNotFound) {
			return backend.ErrPreconditionFailed
		}
		return err
	}
	if curEtag != ifMatch {
		return backend.ErrPreconditionFailed
	}
	if err := os.Remove(b.pathFor(key)); err != nil {
		return err
	}
	return nil
}

// List walks the root directory and yields entries whose keys begin with
// prefix.
func (b *Backend) List(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error] {
	return func(yield func(backend.ObjectInfo, error) bool) {
		entries, err := os.ReadDir(b.root)
		if err != nil {
			yield(backend.ObjectInfo{}, err)
			return
		}
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				yield(backend.ObjectInfo{}, err)
				return
			}
			name := e.Name()
			if e.IsDir() || strings.HasPrefix(name, ".") {
				continue
			}
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			info, data, err := readListedFile(b.pathFor(name))
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				yield(backend.ObjectInfo{}, err)
				return
			}
			obj := backend.ObjectInfo{
				Key:          name,
				Size:         info.Size(),
				ETag:         computeETag(data),
				LastModified: info.ModTime(),
			}
			if !yield(obj, nil) {
				return
			}
		}
	}
}

// bytesReader returns an io.Reader over a []byte with O(1) Reset semantics.
// We avoid importing bytes here to keep the file's dep list minimal.
func bytesReader(b []byte) io.Reader {
	return &readSeekerWrap{data: b}
}

type readSeekerWrap struct {
	data []byte
	pos  int
}

func (r *readSeekerWrap) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

// Compile-time: Backend satisfies backend.Backend.
var _ backend.Backend = (*Backend)(nil)
