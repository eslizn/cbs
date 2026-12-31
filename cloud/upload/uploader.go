// Package upload implements the CBS commit protocol (single-writer +
// multi-writer rebase). Take the current snapshot's dirty blocks, PUT each
// new block to the backend, then PutIfMatch the new manifest with the
// previous ETag. On 412 (precondition failed), reload the cloud manifest,
// run Rebase, and retry.
//
// When CommitInput.Tracker is non-nil the Uploader writes commit-state.json
// at each step; Done() is called only after the PutIfMatch returns success,
// ensuring the file remains as a tombstone if anything between blocks and
// the manifest PUT crashes.
package upload

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/cloud/upload/state"
)

// Concurrency defaults mirror upstream CloudSQLite's BCV_DEFAULT_NREQUEST and
// BCV_MAX_NREQUEST limits for parallel object storage requests.
const (
	DefaultConcurrency = 10
	MaxConcurrency     = 32
)

// Sentinel errors. Caller maps to driver-level codes.
var (
	ErrSnapshotConflict = errors.New("upload: snapshot conflict (PutIfMatch 412)")
	ErrUnknownState     = errors.New("upload: unknown state after Put")
)

// RetryConfig tunes the OCC retry loop.
type RetryConfig struct {
	MaxAttempts int           // total attempts including the first; 0 → 32
	BackoffBase time.Duration // 0 → 50ms
	BackoffMax  time.Duration // 0 → 800ms
	// rng is a hook for tests so jitter is deterministic. nil → time-seeded.
	rng *rand.Rand
}

func (c RetryConfig) attempts() int {
	if c.MaxAttempts <= 0 {
		return 32
	}
	return c.MaxAttempts
}

func (c RetryConfig) base() time.Duration {
	if c.BackoffBase <= 0 {
		return 50 * time.Millisecond
	}
	return c.BackoffBase
}

func (c RetryConfig) maxBackoff() time.Duration {
	if c.BackoffMax <= 0 {
		return 800 * time.Millisecond
	}
	return c.BackoffMax
}

// Uploader runs the commit protocol against a backend.
type Uploader struct {
	Backend     backend.Backend
	Retry       RetryConfig
	Concurrency int // max parallel block PUTs (0 → DefaultConcurrency, clamped to MaxConcurrency)
}

var appendBlocksFn = (*state.Tracker).AppendBlocks

func (u *Uploader) concurrency() int {
	if u.Concurrency <= 0 {
		return DefaultConcurrency
	}
	if u.Concurrency > MaxConcurrency {
		return MaxConcurrency
	}
	return u.Concurrency
}

// DirtyBlockInfo carries a block's full content plus the byte range
// that was actually modified in this transaction. Start/End are offsets
// within the block (0-indexed, [start, end)). If the whole block is new or
// was fully rewritten, Start=0 and End=blockSize.
type DirtyBlockInfo struct {
	Content    []byte // full block bytes
	DirtyStart int64  // byte offset where dirty region begins
	DirtyEnd   int64  // byte offset where dirty region ends (exclusive)
}

// CommitInput bundles what a single commit needs.
//
// Manifest must be the live (manifest, etag) the caller intends to base its
// new state on; DBID picks the database within that manifest whose blocks
// will be replaced. Dirty maps blockIdx -> 4 MiB block bytes (already merged
// with any unchanged region from cache).
//
// DirtyRanges (optional) maps blockIdx -> (start, end) for partial-block
// dirty tracking. Captured for future range-PUT support; currently
// the full block is always uploaded even when dirty ranges are recorded.
//
// LogicalBlockCount lets a writer that grew the database (Truncate /
// Allocate) override the database's BlocksOrig length. Pass 0 to mean "keep
// the existing length".
//
// Tracker (optional) persists commit-state.json for crash recovery. When
// nil, the uploader runs the stateless flow used by tests.
//
// TxID and WALFrameAtCommit are recorded in the state file when Tracker is
// set; both are advisory metadata for crash recovery and may be zero.
type CommitInput struct {
	Manifest             *manifest.Manifest
	DBID                 uint32
	Dirty                map[int64][]byte
	DirtyRanges          map[int64][2]int64 // blockIdx -> [start, end); nil means full block
	LogicalBlockCount    int
	HasLogicalBlockCount bool

	Tracker          *state.Tracker
	TxID             string
	WALFrameAtCommit uint32
}

// CommitOutput is the post-commit snapshot.
type CommitOutput struct {
	Manifest *manifest.Manifest // new view, BlockID + Version + ETag updated
}

// Commit runs the CBS commit flow:
//
//  1. for each dirty block: synthesise BlockID (MD5+random when nameBytes>=24),
//     dedupe against existing manifest blocks with identical content, otherwise
//     backend.Put unconditionally (no If-Match, since BlockID is content-derived
//     and Put on the same key is idempotent).
//  2. construct the new manifest: copy the old, replace BlocksOrig[blkIdx] with
//     the new BlockID for every dirty block; bump db.Version.
//  3. backend.PutIfMatch("manifest.bcv", newBytes, oldEtag).
//
// On 412 returns ErrSnapshotConflict; caller should reload and rebase.
//
// Returns the new manifest with its post-commit ETag stamped in place; the
// caller is responsible for swapping its in-memory snapshot.
func (u *Uploader) Commit(ctx context.Context, in *CommitInput) (*CommitOutput, error) {
	if in == nil || in.Manifest == nil {
		return nil, errors.New("upload: nil input or manifest")
	}
	if u.Backend == nil {
		return nil, errors.New("upload: nil backend")
	}
	src := in.Manifest
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	db := src.FindDBByID(in.DBID)
	if db == nil {
		return nil, fmt.Errorf("upload: db id %d not in manifest", in.DBID)
	}

	// Clone manifest deeply. We only need to clone the slice spines for the
	// fields we mutate; BlocksOrig per db is replaced wholesale below.
	newM := &manifest.Manifest{
		Version:   src.Version,
		BlockSize: src.BlockSize,
		NameBytes: src.NameBytes,
		MaxDbID:   src.MaxDbID,
		// IfMatch precondition for the first PutIfMatch attempt; rebase
		// updates this to MCloud.ETag on retry.
		ETag: src.ETag,
	}
	newM.DBs = make([]manifest.DB, len(src.DBs))
	copy(newM.DBs, src.DBs)
	newM.DelBlocks = append([]manifest.GCEntry(nil), src.DelBlocks...)

	// Rebuild target db's BlocksOrig: start from the current view extended
	// to LogicalBlockCount when callers grew the db.
	targetIdx := -1
	for i := range newM.DBs {
		if newM.DBs[i].DbID == in.DBID {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return nil, fmt.Errorf("upload: db id %d disappeared during clone", in.DBID)
	}
	tdb := &newM.DBs[targetIdx]
	cur := append([]manifest.BlockID(nil), tdb.BlocksOrig...)
	if in.LogicalBlockCount > len(cur) {
		extra := in.LogicalBlockCount - len(cur)
		cur = append(cur, make([]manifest.BlockID, extra)...)
	} else if ((in.HasLogicalBlockCount && in.LogicalBlockCount >= 0) || in.LogicalBlockCount > 0) && in.LogicalBlockCount < len(cur) {
		cur = cur[:in.LogicalBlockCount]
	}

	// Pre-compute existing-content -> BlockID map for content dedup. Cheap
	// at small scale; may be promoted to a long-lived per-container index.
	existing := buildContentIndex(newM)

	// Write commit-state.json with the targetGen we are about to
	// attempt. We do this BEFORE any block PUT so that a crash during
	// block upload leaves enough information for crash recovery.
	if in.Tracker != nil {
		// Compute targetGen: post-commit (iMaxDbId, [(dbId, version+1)]
		// for the touched db; existing versions for the others).
		gen := state.TargetGen{IMaxDbID: src.MaxDbID}
		for i := range src.DBs {
			ver := src.DBs[i].Version
			if src.DBs[i].DbID == in.DBID {
				ver++
			}
			gen.DBVersion = append(gen.DBVersion, state.DBVersionEntry{
				DBID: src.DBs[i].DbID, Version: ver,
			})
		}
		if err := in.Tracker.Begin(ctx, in.TxID, src.ETag, gen, in.WALFrameAtCommit); err != nil {
			return nil, fmt.Errorf("upload: tracker.Begin: %w", err)
		}
	}

	type pendingUpload struct {
		bidx    int64
		id      manifest.BlockID
		content []byte
	}
	var toUpload []pendingUpload
	var plannedUploads []state.BlockUpload
	planUploadOrDedupe := func(bidx int64, content []byte) (manifest.BlockID, error) {
		newID, err := chooseOrGenerateID(content, existing, int(src.NameBytes))
		if err != nil {
			return nil, err
		}
		if !existing.has(newID) {
			existing.add(newID, content)
			toUpload = append(toUpload, pendingUpload{bidx: bidx, id: newID, content: content})
			plannedUploads = append(plannedUploads, state.BlockUpload{
				ID:       strings.ToUpper(hex.EncodeToString(newID)),
				BlockIdx: uint32(bidx),
				DBID:     in.DBID,
			})
		}
		return newID, nil
	}

	// Plan each dirty block (or dedupe) sequentially so BlockID allocation and
	// content-addressed deduplication remain deterministic.
	for bidx, content := range in.Dirty {
		if int(bidx) < 0 {
			return nil, fmt.Errorf("upload: negative block index %d", bidx)
		}
		// Extend cur on-demand; Dirty may write past current EOF.
		for int(bidx) >= len(cur) {
			cur = append(cur, nil)
		}
		newID, err := planUploadOrDedupe(bidx, content)
		if err != nil {
			return nil, err
		}
		cur[int(bidx)] = newID
	}

	// Materialize a zero-filled block for any sparse/grown holes in cur so
	// manifest.Encode never fails with ErrInvalidBlockID on nil slots.
	var zeroID manifest.BlockID
	for i := range cur {
		if len(cur[i]) != 0 {
			continue
		}
		if zeroID == nil {
			id, err := planUploadOrDedupe(int64(i), make([]byte, src.BlockSize))
			if err != nil {
				return nil, err
			}
			zeroID = id
		}
		cur[i] = zeroID
	}

	// Record intended uploads in a single atomic rewrite BEFORE issuing parallel
	// PUTs so crash recovery reconciles any partially uploaded blocks on hard kill.
	if in.Tracker != nil && len(plannedUploads) > 0 {
		if err := appendBlocksFn(in.Tracker, ctx, plannedUploads); err != nil {
			return nil, fmt.Errorf("upload: tracker.AppendBlocks: %w", err)
		}
	}

	if len(toUpload) > 0 {
		workers := u.concurrency()
		if workers > len(toUpload) {
			workers = len(toUpload)
		}
		if workers == 1 {
			for _, item := range toUpload {
				if err := putBlock(ctx, u.Backend, item.id, item.content); err != nil {
					return nil, err
				}
			}
		} else {
			pctx, cancel := context.WithCancel(ctx)
			defer cancel()
			work := make(chan pendingUpload, len(toUpload))
			for _, item := range toUpload {
				work <- item
			}
			close(work)
			var wg sync.WaitGroup
			var errOnce sync.Once
			var firstErr error
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for item := range work {
						if pctx.Err() != nil {
							return
						}
						if err := putBlock(pctx, u.Backend, item.id, item.content); err != nil {
							errOnce.Do(func() {
								firstErr = err
								cancel()
							})
							return
						}
					}
				}()
			}
			wg.Wait()
			if firstErr != nil {
				return nil, firstErr
			}
		}
	}

	tdb.BlocksOrig = cur
	tdb.Version++
	appendRetiredBlocks(newM, db.BlocksOrig, time.Now())

	// Encode + PutIfMatch + tombstone. On 412 we reload + rebase up to
	// RetryConfig.MaxAttempts.
	if in.Tracker != nil {
		if err := in.Tracker.MarkManifestPutStarted(ctx); err != nil {
			return nil, fmt.Errorf("upload: tracker.MarkManifestPutStarted: %w", err)
		}
	}

	finalM, finalETag, err := u.putManifestWithRebase(ctx, src, newM, in)
	if err != nil {
		// state file kept in place: reconcile cleans strays on next open.
		return nil, err
	}
	finalM.ETag = string(finalETag)
	if in.Tracker != nil {
		if err := in.Tracker.MarkManifestPutDone(ctx, string(finalETag)); err != nil {
			return nil, fmt.Errorf("upload: tracker.MarkManifestPutDone: %w", err)
		}
		if err := in.Tracker.Done(ctx); err != nil {
			return nil, fmt.Errorf("upload: tracker.Done: %w", err)
		}
	}
	return &CommitOutput{Manifest: finalM}, nil
}

// putManifestWithRebase tries PutIfMatch up to RetryConfig.MaxAttempts
// times. On 412 it reloads the cloud manifest, rebases m1 atop it, and
// retries with the cloud's etag as the new IfMatch. Hard conflicts /
// retry exhaustion → ErrSnapshotConflict.
//
// The returned manifest is the one that successfully landed in the
// backend; etag is the new server-side etag.
//
// Rebase semantics across retries: each successful Rebase produces an
// m1 that already incorporates everything in MCloud, so the *next*
// rebase iteration must use that MCloud as its m0 baseline. Otherwise
// we'd treat MCloud's additions as "local creations" and fall into
// row 4-style false hard conflicts.
func (u *Uploader) putManifestWithRebase(ctx context.Context, m0, m1 *manifest.Manifest,
	in *CommitInput) (*manifest.Manifest, backend.ETag, error) {

	maxAttempts := u.Retry.attempts()
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		encoded, err := m1.Encode()
		if err != nil {
			return nil, "", err
		}
		// Record the target-manifest hash before issuing PutIfMatch.
		// Reconcile uses this for the §9.4 HEAD-based escalation when
		// the writer crashed mid-PUT.
		if in.Tracker != nil {
			h := sha256.Sum256(encoded)
			if err := in.Tracker.SetTargetManifestHash(ctx,
				hex.EncodeToString(h[:])); err != nil {
				return nil, "", fmt.Errorf("upload: tracker.SetTargetManifestHash: %w", err)
			}
		}
		etag, err := u.Backend.PutIfMatch(ctx, manifest.ManifestFile,
			bytes.NewReader(encoded),
			backend.PutOptions{ContentLength: int64(len(encoded))},
			backend.ETag(m1.ETag))
		if err == nil {
			return m1, etag, nil
		}
		if !errors.Is(err, backend.ErrPreconditionFailed) {
			return nil, "", err
		}

		// 412: reload cloud, rebase, retry.
		mCloud, eCloud, ferr := fetchManifest(ctx, u.Backend)
		if ferr != nil {
			return nil, "", ferr
		}
		mCloud.ETag = string(eCloud)

		rebased, rerr := Rebase(m0, m1, mCloud)
		if rerr != nil {
			// Terminal conflict (e.g. tombstoned DB, row-6 hard conflict):
			// not retryable — return immediately to the caller. This is
			// already wrapped as ErrSnapshotConflict by Rebase.
			return nil, "", rerr
		}
		m1 = rebased
		// New baseline for the next attempt: anything MCloud already
		// has is no longer "local-only" -- it's been merged into m1.
		m0 = mCloud

		// Update tracker so reconcile sees the new targetGen if we crash.
		if in.Tracker != nil {
			gen := state.TargetGen{IMaxDbID: m1.MaxDbID}
			for i := range m1.DBs {
				gen.DBVersion = append(gen.DBVersion, state.DBVersionEntry{
					DBID: m1.DBs[i].DbID, Version: m1.DBs[i].Version,
				})
			}
			// Preserve the block upload ledger across the OCC retry. Those
			// blocks were already PUT and must remain available to reconcile
			// if the process crashes before the retried manifest PUT.
			if rerr := in.Tracker.Rebase(ctx, in.TxID, m1.ETag, gen, in.WALFrameAtCommit); rerr != nil {
				return nil, "", rerr
			}
			if rerr := in.Tracker.MarkManifestPutStarted(ctx); rerr != nil {
				return nil, "", rerr
			}
		}

		// Backoff before next attempt: base * 2^attempt + jitter,
		// capped to BackoffMax. ctx.Done aborts immediately.
		if err := u.sleepBackoff(ctx, attempt); err != nil {
			return nil, "", err
		}
	}
	return nil, "", ErrSnapshotConflict
}

func (u *Uploader) sleepBackoff(ctx context.Context, attempt int) error {
	base := u.Retry.base()
	max := u.Retry.maxBackoff()
	delay := base
	for i := 0; i < attempt && delay < max; i++ {
		if delay > max/2 {
			delay = max
			break
		}
		delay *= 2
	}
	var jitter time.Duration
	if u.Retry.rng != nil {
		jitter = time.Duration(u.Retry.rng.Int63n(int64(base)))
	} else {
		// crypto-quality jitter not needed; default math/rand is fine
		// and we don't seed because that's what callers would expect.
		jitter = time.Duration(rand.Int63n(int64(base)))
	}
	delay += jitter
	if delay > max {
		delay = max
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// FetchManifest reads + decodes the manifest from b. Public so that
// driver-level reload-on-begin can share the parsing logic.
//
// The returned Manifest's ETag field is filled in from the live
// backend response.
func FetchManifest(ctx context.Context, b backend.Backend) (*manifest.Manifest, backend.ETag, error) {
	return fetchManifest(ctx, b)
}

// FetchManifestIfChanged conditionally fetches manifest.bcv using
// GetIfNoneMatch. When the cloud ETag matches knownETag, returns
// (nil, backend.ETag(knownETag), false, nil) without downloading or decoding.
func FetchManifestIfChanged(ctx context.Context, b backend.Backend, knownETag string) (*manifest.Manifest, backend.ETag, bool, error) {
	if knownETag == "" {
		m, etag, err := fetchManifest(ctx, b)
		if err != nil {
			return nil, "", false, err
		}
		return m, etag, true, nil
	}
	obj, err := b.GetIfNoneMatch(ctx, manifest.ManifestFile, backend.ETag(knownETag))
	if err != nil {
		if errors.Is(err, backend.ErrNotModified) {
			return nil, backend.ETag(knownETag), false, nil
		}
		if errors.Is(err, backend.ErrUnsupportedCapab) {
			m, etag, fErr := fetchManifest(ctx, b)
			if fErr != nil {
				return nil, "", false, fErr
			}
			if string(etag) == knownETag {
				return nil, etag, false, nil
			}
			return m, etag, true, nil
		}
		return nil, "", false, err
	}
	defer obj.Body.Close()
	buf, err := io.ReadAll(obj.Body)
	if err != nil {
		return nil, "", false, err
	}
	m, err := manifest.Decode(buf)
	if err != nil {
		return nil, "", false, err
	}
	m.ETag = string(obj.ETag)
	return m, obj.ETag, true, nil
}

// fetchManifest reads + decodes the manifest from b. Same shape as the
// state.fetchManifest helper but lives here so the upload package
// doesn't import state for this read-only call.
func fetchManifest(ctx context.Context, b backend.Backend) (*manifest.Manifest, backend.ETag, error) {
	obj, err := b.Get(ctx, manifest.ManifestFile)
	if err != nil {
		return nil, "", err
	}
	defer obj.Body.Close()
	buf, err := io.ReadAll(obj.Body)
	if err != nil {
		return nil, "", err
	}
	m, err := manifest.Decode(buf)
	if err != nil {
		return nil, "", err
	}
	m.ETag = string(obj.ETag)
	return m, obj.ETag, nil
}

// putBlock streams content to the backend with the BlockID's filename.
func putBlock(ctx context.Context, b backend.Backend, id manifest.BlockID, content []byte) error {
	_, err := b.Put(ctx, id.Filename(), bytes.NewReader(content),
		backend.PutOptions{ContentLength: int64(len(content))})
	return err
}

// chooseOrGenerateID returns either an existing BlockID with identical MD5
// (content dedup, when nameBytes>=24) or a freshly minted one.
func chooseOrGenerateID(content []byte, existing *contentIndex, nameBytes int) (manifest.BlockID, error) {
	if nameBytes >= manifest.MinMD5NameBytes {
		sum := md5.Sum(content)
		if id, ok := existing.byMD5[sum]; ok {
			return id, nil
		}
	}
	return manifest.MakeID(content, nameBytes, nil)
}

// contentIndex is a tiny in-memory map of MD5(content)->BlockID built from
// the manifest's existing live blocks.
type contentIndex struct {
	byMD5 map[[16]byte]manifest.BlockID
	byKey map[string]struct{}
}

func buildContentIndex(m *manifest.Manifest) *contentIndex {
	// We don't actually have the block contents here -- only their IDs. The
	// MD5 prefix of an ID *is* MD5(content) for nameBytes>=24, so we can map
	// id[:16] -> id directly without fetching from backend.
	// Exclude Deleted DBs and blocks scheduled in DelBlocks so new writes
	// never deduplicate against blocks cleanup may delete.
	pendingDel := make(map[string]struct{}, len(m.DelBlocks))
	for _, gc := range m.DelBlocks {
		if gc.BlockID != nil {
			pendingDel[gc.BlockID.String()] = struct{}{}
		}
	}
	idx := &contentIndex{
		byMD5: make(map[[16]byte]manifest.BlockID),
		byKey: make(map[string]struct{}),
	}
	for di := range m.DBs {
		if m.DBs[di].Deleted {
			continue
		}
		for _, id := range m.DBs[di].BlocksOrig {
			if id == nil {
				continue
			}
			key := id.String()
			if _, deleting := pendingDel[key]; deleting {
				continue
			}
			idx.byKey[key] = struct{}{}
			if len(id) >= 16 {
				var k [16]byte
				copy(k[:], id[:16])
				if _, ok := idx.byMD5[k]; !ok {
					idx.byMD5[k] = id
				}
			}
		}
	}
	return idx
}

// appendRetiredBlocks adds any block IDs from oldBlocks that are no longer
// referenced by any live (non-deleted) database in m and not already queued in
// m.DelBlocks, stamping them with now for two-phase GC grace-period handling.
func appendRetiredBlocks(m *manifest.Manifest, oldBlocks []manifest.BlockID, now time.Time) {
	if len(oldBlocks) == 0 {
		return
	}
	live := make(map[string]struct{})
	for di := range m.DBs {
		if m.DBs[di].Deleted {
			continue
		}
		for _, id := range m.DBs[di].BlocksOrig {
			if len(id) > 0 {
				live[id.String()] = struct{}{}
			}
		}
	}
	pending := make(map[string]struct{}, len(m.DelBlocks))
	for _, gc := range m.DelBlocks {
		pending[gc.BlockID.String()] = struct{}{}
	}
	nowMs := uint64(now.UnixMilli())
	for _, oldID := range oldBlocks {
		if len(oldID) == 0 {
			continue
		}
		key := oldID.String()
		if _, alive := live[key]; alive {
			continue
		}
		if _, queued := pending[key]; queued {
			continue
		}
		m.DelBlocks = append(m.DelBlocks, manifest.GCEntry{
			BlockID: append(manifest.BlockID(nil), oldID...),
			Time:    nowMs,
		})
		pending[key] = struct{}{}
	}
}

func (c *contentIndex) has(id manifest.BlockID) bool {
	_, ok := c.byKey[id.String()]
	return ok
}

func (c *contentIndex) add(id manifest.BlockID, _ []byte) {
	c.byKey[id.String()] = struct{}{}
	if len(id) >= 16 {
		var k [16]byte
		copy(k[:], id[:16])
		if _, ok := c.byMD5[k]; !ok {
			c.byMD5[k] = id
		}
	}
}
