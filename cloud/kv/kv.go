// Package kv reads and writes container-level key-value metadata from
// the `bcv_kv.bcv` object. The object is itself a complete
// SQLite database file holding a single `kv(i INTEGER PRIMARY KEY,
// k, v)` table; reads and writes run our own engine over an in-memory
// copy of the bytes pulled from / pushed to the backend.
//
// Write path (Put / Delete / Commit) builds the merged row set in memory,
// serializes it via Serialize, and calls PutIfMatch against the backend.
// OCC conflict (412) yields ErrBusySnapshot; caller should Reload and
// retry.
//
// The emptyKV bootstrap (writing a hardcoded empty kv db on a brand-new
// container) is NOT part of this package -- callers see
// ErrNotPresent when the backend lacks bcv_kv.bcv and decide whether
// to seed it.
package kv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/vfs/membuf"
)

// Sentinel errors.
var (
	// ErrNotPresent reports that the backend has no bcv_kv.bcv object.
	// The caller decides whether this is OK (fresh container) or a
	// container-corruption signal.
	ErrNotPresent = errors.New("kv: bcv_kv.bcv not present in container")

	// ErrSchemaMismatch reports that the loaded database does not
	// contain a `kv(i, k, v)` table.
	ErrSchemaMismatch = errors.New("kv: bcv_kv.bcv missing kv(i,k,v) table")

	// ErrKeyNotFound is returned by Get when no row matches.
	ErrKeyNotFound = errors.New("kv: key not found")

	// ErrBusySnapshot is returned by Commit when PutIfMatch returns 412
	// (someone else committed between our Reload and our Commit).
	// Caller should Reload and retry.
	ErrBusySnapshot = errors.New("kv: snapshot conflict; reload and retry")
)

// Store is a read-write view over a bcv_kv.bcv snapshot.
//
// Open downloads the bytes once; subsequent Get / Range calls iterate
// the in-memory db without further network I/O. Reload re-fetches.
//
// Put / Delete buffer mutations into a local map; Commit serialises
// the merged view and PutIfMatches the new bytes. On 412 Commit returns
// ErrBusySnapshot and the dirty buffer is left intact for the caller to
// retry after Reload.
type Store struct {
	backend backend.Backend

	mu sync.RWMutex
	// snapshot holds the most recently loaded view; nil before the first
	// successful Open / Reload.
	snap *snapshot

	// dirty maps key -> value-or-tombstone (nil means delete) recorded
	// since the last Commit/Reload. Reads consult dirty first, then snap.
	dirty            map[string]dirtyEntry
	savepoints       []kvSavepoint
	date             time.Time
	lastModified     time.Time
	httpDate         string
	httpLastModified string
}

type kvSavepoint struct {
	name  string
	dirty map[string]dirtyEntry
}

type dirtyEntry struct {
	value   []byte
	deleted bool
}

// snapshot is the immutable view a single load produced. New Reload
// returns a new *snapshot; existing readers continue to use theirs.
type snapshot struct {
	data     []byte
	etag     backend.ETag
	pgr      pager.Pager
	hdr      *format.DBHeader
	encoding format.TextEncoding
	rootPage uint32 // root of the kv table
}

// Open loads bcv_kv.bcv from b and parses it. Returns ErrNotPresent if the
// object does not exist.
func Open(ctx context.Context, b backend.Backend) (*Store, error) {
	s := &Store{backend: b, dirty: make(map[string]dirtyEntry)}
	if err := s.Reload(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Reload re-fetches bcv_kv.bcv. Other goroutines holding refs from a
// previous Get / Range continue to see their old snapshot; callers wanting
// the new one must re-issue the read.
//
// Reload also drops any uncommitted Put/Delete buffer; call Commit before
// Reload if you wanted those writes preserved.
func (s *Store) Reload(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	obj, err := s.backend.Get(ctx, manifest.KVFile)
	if err != nil {
		if errors.Is(err, backend.ErrNotFound) {
			return ErrNotPresent
		}
		return err
	}
	defer obj.Body.Close()
	data, err := io.ReadAll(obj.Body)
	if err != nil {
		return err
	}
	snap, err := buildSnapshot(ctx, data, obj.ETag)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.snap = snap
	s.dirty = make(map[string]dirtyEntry)
	s.savepoints = nil
	s.date = obj.Date
	s.lastModified = obj.LastModified
	s.httpDate = obj.HTTPDate
	s.httpLastModified = obj.HTTPLastModified
	s.mu.Unlock()
	return nil
}

// Metadata returns the current object ETag and HTTP metadata for the official
// bcv_kv_meta virtual table. Raw headers are retained when the backend exposes
// them; the parsed times remain the portable fallback.
func (s *Store) Metadata() (backend.ETag, string, string, time.Time, time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.snap == nil {
		return "", s.httpDate, s.httpLastModified, s.date, s.lastModified
	}
	return s.snap.etag, s.httpDate, s.httpLastModified, s.date, s.lastModified
}

// ETag returns the ETag of the currently-loaded snapshot. Empty before any
// successful Open / Reload.
func (s *Store) ETag() backend.ETag {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.snap == nil {
		return ""
	}
	return s.snap.etag
}

// Get returns the value for key, or ErrKeyNotFound. Walks the kv table
// linearly (no index lookup yet); kv is small by design. Dirty (uncommitted)
// writes shadow the snapshot.
func cloneDirtyMap(src map[string]dirtyEntry) map[string]dirtyEntry {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]dirtyEntry, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneBytesPreserveEmpty(src []byte) []byte {
	if src == nil {
		return nil
	}
	out := make([]byte, len(src))
	copy(out, src)
	return out
}

func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	s.mu.RLock()
	snap := s.snap
	d, hasDirty := s.dirty[key]
	s.mu.RUnlock()
	if snap == nil {
		return nil, ErrNotPresent
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if hasDirty {
		if d.deleted {
			return nil, ErrKeyNotFound
		}
		return cloneBytesPreserveEmpty(d.value), nil
	}

	target := []byte(key)
	var found []byte
	matched := false
	err := snap.scan(ctx, func(k, v []byte) (bool, error) {
		if bytes.Equal(k, target) {
			found = cloneBytesPreserveEmpty(v)
			matched = true
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, ErrKeyNotFound
	}
	return found, nil
}

// Range iterates over rows whose key starts with prefix, calling fn for
// each (k, v). The byte slices alias the snapshot buffer; copy if you
// retain them. fn may return false (or err) to stop iteration early; a
// false stop returns nil to the caller.
//
// Dirty (uncommitted) writes shadow the snapshot: a key set or deleted
// in the dirty buffer is yielded with its dirty value (or skipped, if
// deleted) regardless of the snapshot row.
func (s *Store) Range(ctx context.Context, prefix string, fn func(k, v []byte) error) error {
	s.mu.RLock()
	snap := s.snap
	dirty := cloneDirtyMap(s.dirty)
	s.mu.RUnlock()
	if snap == nil {
		return ErrNotPresent
	}
	pre := []byte(prefix)

	// First yield dirty entries (sorted) so the caller sees stable order.
	dirtyKeys := make([]string, 0, len(dirty))
	for k, e := range dirty {
		if e.deleted {
			continue
		}
		if !bytes.HasPrefix([]byte(k), pre) {
			continue
		}
		dirtyKeys = append(dirtyKeys, k)
	}
	sort.Strings(dirtyKeys)
	yielded := make(map[string]bool, len(dirtyKeys))
	for _, k := range dirtyKeys {
		if err := fn([]byte(k), cloneBytesPreserveEmpty(dirty[k].value)); err != nil {
			return err
		}
		yielded[k] = true
	}

	// Then yield snapshot rows that aren't shadowed by a dirty entry.
	return snap.scan(ctx, func(k, v []byte) (bool, error) {
		if !bytes.HasPrefix(k, pre) {
			return true, nil
		}
		ks := string(k)
		if _, ok := dirty[ks]; ok {
			return true, nil
		}
		if yielded[ks] {
			return true, nil
		}
		if err := fn(k, v); err != nil {
			return false, err
		}
		return true, nil
	})
}

// Len reports the number of rows in the kv table. Dirty writes are
// considered: deleted keys subtract, new keys add.
func (s *Store) Len(ctx context.Context) (int, error) {
	s.mu.RLock()
	snap := s.snap
	dirty := cloneDirtyMap(s.dirty)
	s.mu.RUnlock()
	if snap == nil {
		return 0, ErrNotPresent
	}
	count := 0
	seen := make(map[string]struct{})
	err := snap.scan(ctx, func(k, _ []byte) (bool, error) {
		ks := string(k)
		seen[ks] = struct{}{}
		if d, ok := dirty[ks]; ok {
			if d.deleted {
				return true, nil
			}
		}
		count++
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	for k, e := range dirty {
		if e.deleted {
			continue
		}
		if _, snapHas := seen[k]; !snapHas {
			count++
		}
	}
	return count, nil
}

// Put records key=value into the dirty buffer. The change is not visible
// to other processes until Commit.
func (s *Store) Put(_ context.Context, key string, value []byte) error {
	if key == "" {
		return errors.New("kv: empty key")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dirty == nil {
		s.dirty = make(map[string]dirtyEntry)
	}
	s.dirty[key] = dirtyEntry{value: cloneBytesPreserveEmpty(value)}
	return nil
}

// Delete records a tombstone for key into the dirty buffer.
func (s *Store) Delete(_ context.Context, key string) error {
	if key == "" {
		return errors.New("kv: empty key")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dirty == nil {
		s.dirty = make(map[string]dirtyEntry)
	}
	s.dirty[key] = dirtyEntry{deleted: true}
	return nil
}

// HasPendingWrites reports whether there are uncommitted Put/Delete
// operations waiting on a Commit.
func (s *Store) HasPendingWrites() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.dirty) > 0
}

// Discard drops any uncommitted Put/Delete buffer and active savepoints
// against the current in-memory snapshot without performing backend I/O.
func (s *Store) Discard() {
	s.mu.Lock()
	s.dirty = make(map[string]dirtyEntry)
	s.savepoints = nil
	s.mu.Unlock()
}

// Savepoint snapshots the uncommitted dirty buffer under name.
func (s *Store) Savepoint(name string) {
	s.mu.Lock()
	s.savepoints = append(s.savepoints, kvSavepoint{
		name:  name,
		dirty: cloneDirtyMap(s.dirty),
	})
	s.mu.Unlock()
}

// RollbackTo restores the dirty buffer to the named savepoint, keeping the
// savepoint itself on the stack (matching SQLite ROLLBACK TO semantics).
func (s *Store) RollbackTo(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.savepoints) - 1; i >= 0; i-- {
		if strings.EqualFold(s.savepoints[i].name, name) {
			restored := cloneDirtyMap(s.savepoints[i].dirty)
			if restored == nil {
				restored = make(map[string]dirtyEntry)
			}
			s.dirty = restored
			s.savepoints = s.savepoints[:i+1]
			return
		}
	}
}

// Release removes the named savepoint and any inner savepoints from the stack.
func (s *Store) Release(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.savepoints) - 1; i >= 0; i-- {
		if strings.EqualFold(s.savepoints[i].name, name) {
			s.savepoints = s.savepoints[:i]
			return
		}
	}
}

// Commit serialises the merged (snapshot ∪ dirty) view and PutIfMatches
// it back to the backend. On success the dirty buffer is cleared and the
// snapshot is reloaded.
//
// On 412 returns ErrBusySnapshot; the dirty buffer is preserved so the
// caller can Reload and retry.
func (s *Store) Commit(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snap == nil {
		return ErrNotPresent
	}
	if len(s.dirty) == 0 {
		s.savepoints = nil
		return nil
	}

	// Build the merged row set: snapshot rows minus tombstones plus dirty
	// values. We iterate the snapshot under the write lock; this is fine
	// because Commit is the only place that mutates dirty.
	merged := make(map[string][]byte)
	if err := s.snap.scan(ctx, func(k, v []byte) (bool, error) {
		merged[string(k)] = cloneBytesPreserveEmpty(v)
		return true, nil
	}); err != nil {
		return err
	}
	for k, e := range s.dirty {
		if e.deleted {
			delete(merged, k)
			continue
		}
		merged[k] = e.value
	}

	rows := make([]Row, 0, len(merged))
	for k, v := range merged {
		rows = append(rows, Row{Key: []byte(k), Value: v})
	}
	data, err := Serialize(rows)
	if err != nil {
		return err
	}

	etag, err := s.backend.PutIfMatch(ctx, manifest.KVFile,
		bytes.NewReader(data),
		backend.PutOptions{ContentLength: int64(len(data))},
		s.snap.etag)
	if err != nil {
		if errors.Is(err, backend.ErrPreconditionFailed) {
			return ErrBusySnapshot
		}
		return err
	}

	// Rebuild snapshot from the in-memory bytes we just uploaded. Use
	// context.Background() because the cloud commit already succeeded.
	newSnap, err := buildSnapshot(context.Background(), data, etag)
	if err != nil {
		return err
	}
	s.snap = newSnap
	s.dirty = make(map[string]dirtyEntry)
	s.savepoints = nil
	now := time.Now().UTC()
	httpNow := now.Format("Mon, 02 Jan 2006 15:04:05 GMT")
	s.date = now
	s.lastModified = now
	s.httpDate = httpNow
	s.httpLastModified = httpNow
	return nil
}

// scan walks the kv table, calling visit for each (k, v). visit returns
// (continue, err); a non-nil err aborts.
func (s *snapshot) scan(ctx context.Context, visit func(k, v []byte) (bool, error)) error {
	cur := btree.NewTableCursor(s.pgr, pager.PageNo(s.rootPage))
	defer cur.Close()

	if err := cur.First(ctx); err != nil {
		return err
	}
	for cur.Valid() {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec, _, err := format.DecodeRecord(cur.Payload())
		if err != nil {
			return err
		}
		// kv schema: (i, k, v). i is INTEGER PRIMARY KEY which SQLite
		// stores as NULL in the record (the value is rowid). So Values[1]
		// is k and Values[2] is v.
		if len(rec.Values) < 3 {
			return ErrSchemaMismatch
		}
		k := decodeKeyBytes(rec.Values[1], s.encoding)
		v := decodeValBytes(rec.Values[2])
		cont, err := visit(k, v)
		if err != nil {
			return err
		}
		if !cont {
			return nil
		}
		if err := cur.Next(ctx); err != nil {
			if errors.Is(err, btree.ErrCursorEOF) {
				break
			}
			return err
		}
	}
	return nil
}

// buildSnapshot constructs an in-memory engine view over data.
func buildSnapshot(ctx context.Context, data []byte, etag backend.ETag) (*snapshot, error) {
	if len(data) < format.HeaderSize {
		return nil, fmt.Errorf("kv: bcv_kv.bcv too short (%d bytes)", len(data))
	}
	hdr, err := format.DecodeDBHeader(data[:format.HeaderSize])
	if err != nil {
		return nil, fmt.Errorf("kv: parse header: %w", err)
	}
	if int(hdr.PageSize) > len(data) {
		return nil, fmt.Errorf("kv: page size %d exceeds buffer %d", hdr.PageSize, len(data))
	}
	encoding := hdr.TextEncoding
	if encoding == 0 {
		encoding = format.UTF8
	}

	f := membuf.New(data)
	pgr, err := pager.New(f, hdr)
	if err != nil {
		return nil, err
	}
	fetch := func(pgno uint32) ([]byte, error) {
		return pgr.ReadPage(ctx, pager.PageNo(pgno))
	}
	entries, err := format.LoadSchema(fetch, encoding, hdr.PageSize, uint32(hdr.ReservedPerPage))
	if err != nil {
		return nil, fmt.Errorf("kv: load schema: %w", err)
	}
	rootPage := uint32(0)
	for _, e := range entries {
		if e.Type == "table" && e.Name == "kv" {
			rootPage = e.RootPage
			break
		}
	}
	if rootPage == 0 {
		return nil, ErrSchemaMismatch
	}
	return &snapshot{
		data:     data,
		etag:     etag,
		pgr:      pgr,
		hdr:      hdr,
		encoding: encoding,
		rootPage: rootPage,
	}, nil
}

// decodeKeyBytes returns the raw key bytes. UTF-16 schemas are converted
// to UTF-8; UTF-8 / BLOB pass through unchanged.
func decodeKeyBytes(v format.Value, encoding format.TextEncoding) []byte {
	switch v.Kind {
	case format.ValueText:
		if encoding == format.UTF16LE || encoding == format.UTF16BE {
			s := utf16ToString(v.Bytes, encoding == format.UTF16BE)
			return []byte(s)
		}
		return v.Bytes
	case format.ValueBlob:
		return v.Bytes
	}
	return nil
}

// decodeValBytes returns v.Bytes for TEXT/BLOB; for INTEGER / FLOAT it
// returns a textual representation (caller can parse). NULL → nil.
func decodeValBytes(v format.Value) []byte {
	switch v.Kind {
	case format.ValueNull:
		return nil
	case format.ValueText, format.ValueBlob:
		return v.Bytes
	case format.ValueInt:
		return []byte(fmt.Sprintf("%d", v.Int))
	case format.ValueFloat:
		return []byte(fmt.Sprintf("%g", v.Float))
	}
	return nil
}

// utf16ToString decodes a SQLite UTF-16 BLOB. We avoid pulling
// unicode/utf16 + golang.org/x/text -- bcv_kv strings are ASCII-ish
// keys in practice, and a minimal BMP-only decoder suffices.
func utf16ToString(b []byte, bigEndian bool) string {
	if len(b)%2 != 0 {
		return ""
	}
	runes := make([]rune, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		var c uint16
		if bigEndian {
			c = uint16(b[i])<<8 | uint16(b[i+1])
		} else {
			c = uint16(b[i+1])<<8 | uint16(b[i])
		}
		runes = append(runes, rune(c))
	}
	return string(runes)
}
