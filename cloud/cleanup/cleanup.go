// Package cleanup implements batched garbage collection: walk the
// manifest's DelBlocks list, delete entries whose grace period has
// elapsed, and identify stray blocks (objects in the container that no
// live db references and that aren't already on the delete list) so
// they can be added to DelBlocks for later collection.
//
// Features: synchronous Run entry point; cleanup.lock for cross-process
// exclusion; PutIfMatch retry on concurrent writers (cleanup is itself a
// writer); batch-and-pause to avoid starving application writers.
package cleanup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/manifest"
)

// Sentinel errors.
var (
	// ErrCleanupRunning is returned when the cleanup.lock is already
	// held by another process (and not stale).
	ErrCleanupRunning = errors.New("cleanup: already running")
)

// Options tunes a single Run.
type Options struct {
	// BatchSize caps the number of objects processed per manifest commit.
	// Default 64.
	BatchSize int
	// MaxObjectsPerRun caps the total objects this Run touches before
	// returning. 0 = no upper bound. Default 1024.
	MaxObjectsPerRun int
	// BatchPause is slept between batches so application writers can
	// interleave. Default 50ms.
	BatchPause time.Duration
	// GracePeriod controls how long a DelBlock entry must wait after
	// being scheduled before its block is actually deleted from the
	// backend. Default 60s. Stray blocks discovered via List are scheduled
	// into DelBlocks with the current timestamp (Phase 1) and physically
	// deleted only after GracePeriod elapses (Phase 2).
	GracePeriod time.Duration
	// FindOrphans controls whether Phase 1 scans the container via List to
	// discover unreferenced stray blocks. nil defaults to true (matching
	// SQLITE_BCVCONFIG_FINDORPHANS). Set to false to skip List and collect
	// only DelBlocks entries already tracked in manifest.bcv.
	FindOrphans *bool
	// Concurrency caps parallel deletes when the backend does not implement
	// backend.BatchDeleter (0 → 10, clamped to 32).
	Concurrency int
	// DryRun reports what would happen without mutating anything.
	DryRun bool
	// Now overrides time.Now for grace-period checks. Tests inject a
	// fixed clock.
	Now func() time.Time
	// Progress is invoked once per batch with the current Stats; nil
	// disables progress callbacks.
	Progress func(*Stats)
	// renewInterval overrides the background lock heartbeat interval in tests.
	renewInterval time.Duration
}

// Stats summarises one cleanup Run.
type Stats struct {
	// BatchesProcessed is the number of committed manifest batches (or DryRun passes).
	BatchesProcessed int
	// DelEntriesCleared is the number of expired DelBlocks entries removed from the
	// manifest in Phase 2 (including still-live skipBody entries and already-missing objects).
	DelEntriesCleared int
	// BlocksDeleted is the number of expired unreferenced block objects deleted
	// in Phase 2 (excluding live skipBody entries and deletions returning
	// backend.ErrNotFound; idempotent backends that return nil for missing keys
	// count as deleted), or that would be deleted in DryRun mode.
	BlocksDeleted int
	// StrayBlocksFound is the number of unreferenced objects discovered via List in
	// Phase 1 and scheduled into DelBlocks to wait GracePeriod.
	StrayBlocksFound int
	// StrayBlocksDeleted is the number of strays scheduled during this Run that were
	// subsequently physically deleted in Phase 2 of the same Run (e.g. GracePeriod < 0).
	// Strays collected by a later Run are indistinguishable from normal DelBlocks entries
	// in the manifest format and are counted in DelEntriesCleared and BlocksDeleted.
	StrayBlocksDeleted int
	// ConflictRetries is the number of manifest CAS retries caused by concurrent writers.
	ConflictRetries int
	StartedAt       time.Time
	EndedAt         time.Time
}

// lockMarker is the body of cleanup.lock. The TTL field lets stale locks
// (from a crashed cleanup) be claimed after expiry.
type lockMarker struct {
	OwnerID string
	Until   time.Time
}

const (
	defaultCleanupConcurrency = 10
	maxCleanupConcurrency     = 32
)

func (o Options) findOrphans() bool {
	if o.FindOrphans == nil {
		return true
	}
	return *o.FindOrphans
}

func (o Options) concurrency() int {
	if o.Concurrency <= 0 {
		return defaultCleanupConcurrency
	}
	if o.Concurrency > maxCleanupConcurrency {
		return maxCleanupConcurrency
	}
	return o.Concurrency
}

type orphanScanner struct {
	scanned bool
	queue   []manifest.BlockID
}

// Run executes one cleanup pass over container b. Safe to call from a
// scheduler / cron; returns ErrCleanupRunning if another non-expired
// lock holder is active.
func Run(ctx context.Context, b backend.Backend, opts Options) (*Stats, error) {
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 64
	}
	unbounded := opts.MaxObjectsPerRun < 0
	if unbounded {
		opts.MaxObjectsPerRun = 0
	} else if opts.MaxObjectsPerRun == 0 {
		opts.MaxObjectsPerRun = 1024
	}
	if opts.BatchPause < 0 {
		opts.BatchPause = 0
	} else if opts.BatchPause == 0 {
		opts.BatchPause = 50 * time.Millisecond
	}
	if opts.GracePeriod < 0 {
		opts.GracePeriod = 0
	} else if opts.GracePeriod == 0 {
		opts.GracePeriod = 60 * time.Second
	}

	stats := &Stats{StartedAt: now()}
	scheduledStrays := make(map[string]struct{})
	scanner := &orphanScanner{}
	defer func() { stats.EndedAt = now() }()

	if !opts.DryRun {
		ownerID := fmt.Sprintf("pid-%d-%d", processID(), now().UnixNano())
		release, err := acquireLock(ctx, b, ownerID, now, opts.renewInterval)
		if err != nil {
			return nil, err
		}
		defer release()
	}

	for stats.BatchesProcessed == 0 || unbounded ||
		(opts.MaxObjectsPerRun > 0 && stats.DelEntriesCleared+stats.StrayBlocksFound < opts.MaxObjectsPerRun) {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		processed, conflict, done, err := runOneBatch(ctx, b, opts, stats, scheduledStrays, scanner, now)
		if err != nil {
			return stats, err
		}
		if conflict {
			stats.ConflictRetries++
			select {
			case <-ctx.Done():
				return stats, ctx.Err()
			case <-time.After(opts.BatchPause):
			}
			continue
		}
		stats.BatchesProcessed++
		if opts.Progress != nil {
			opts.Progress(stats)
		}
		if done || processed == 0 {
			break
		}
		// Yield so application writers can squeeze in.
		select {
		case <-ctx.Done():
			return stats, ctx.Err()
		case <-time.After(opts.BatchPause):
		}
	}
	return stats, nil
}

// runOneBatch performs one (load, plan, putifmatch, delete) cycle.
//
// Phase 1 (stray discovery): scans b.List at most once per cleanup.Run and
// buffers candidate orphan IDs in scanner. On each batch, candidates are
// re-checked against the latest manifest live/pending sets before scheduling
// into DelBlocks with the current timestamp.
//
// Phase 2 (expired collection): DelBlocks entries past GracePeriod are removed
// from the manifest via PutIfMatch first, then physically deleted if still
// unreferenced by any live DB.
func runOneBatch(ctx context.Context, b backend.Backend, opts Options, stats *Stats,
	scheduledStrays map[string]struct{}, scanner *orphanScanner, now func() time.Time) (processed int, conflict, done bool, err error) {

	m, eTag, err := loadManifest(ctx, b)
	if err != nil {
		return 0, false, false, err
	}
	m.ETag = string(eTag)

	// Build set of blocks live (referenced by some non-deleted db) and
	// pending (already on the delete list).
	live := make(map[string]struct{})
	for di := range m.DBs {
		if m.DBs[di].Deleted {
			continue
		}
		for _, id := range m.DBs[di].BlocksOrig {
			if id == nil {
				continue
			}
			live[id.String()] = struct{}{}
		}
	}
	pending := make(map[string]struct{})
	for _, e := range m.DelBlocks {
		pending[e.BlockID.String()] = struct{}{}
	}

	type plan struct {
		idx      int // index in m.DelBlocks (-1 for stray scheduled in phase 1)
		entry    manifest.GCEntry
		skipBody bool // true when block is still live (remove stale DelBlocks entry only)
	}
	var batch []plan

	// Phase 2: pull eligible DelBlocks first. Never physically delete a block
	// that is still referenced by a live DB (e.g. via dedup or parent-child sharing).
	for i, e := range m.DelBlocks {
		if len(batch) >= opts.BatchSize {
			break
		}
		if eligible(e, opts.GracePeriod, now) {
			_, alive := live[e.BlockID.String()]
			batch = append(batch, plan{idx: i, entry: e, skipBody: alive})
		}
	}
	// Phase 1: fill remaining batch capacity with newly discovered stray blocks.
	// List is executed at most once per cleanup.Run; remaining candidates stay
	// buffered in scanner.queue and are re-verified against live/pending on
	// subsequent batches.
	if opts.findOrphans() && len(batch) < opts.BatchSize {
		if !scanner.scanned {
			scanner.scanned = true
			for info, lerr := range b.List(ctx, "") {
				if lerr != nil {
					return 0, false, false, lerr
				}
				if !strings.HasSuffix(info.Key, ".bcv") {
					continue
				}
				if info.Key == manifest.ManifestFile || info.Key == manifest.KVFile ||
					info.Key == lockKey {
					continue
				}
				id, perr := manifest.ParseID(info.Key, int(m.NameBytes))
				if perr != nil {
					continue
				}
				key := id.String()
				if _, alive := live[key]; alive {
					continue
				}
				if _, dup := pending[key]; dup {
					continue
				}
				scanner.queue = append(scanner.queue, id)
			}
		}
		nowMs := uint64(now().UnixMilli())
		consumedQueue := 0
		for consumedQueue < len(scanner.queue) && len(batch) < opts.BatchSize {
			id := scanner.queue[consumedQueue]
			consumedQueue++
			key := id.String()
			if _, alive := live[key]; alive {
				continue
			}
			if _, dup := pending[key]; dup {
				continue
			}
			pending[key] = struct{}{}
			batch = append(batch, plan{idx: -1, entry: manifest.GCEntry{
				BlockID: id,
				Time:    nowMs,
			}})
		}
		if !opts.DryRun && consumedQueue > 0 {
			scanner.queue = scanner.queue[consumedQueue:]
		}
	}

	if len(batch) == 0 {
		return 0, false, true, nil
	}

	// Honour MaxObjectsPerRun: trim the batch.
	if opts.MaxObjectsPerRun > 0 {
		room := opts.MaxObjectsPerRun - (stats.DelEntriesCleared + stats.StrayBlocksFound)
		if room <= 0 {
			return 0, false, true, nil
		}
		if len(batch) > room {
			batch = batch[:room]
		}
	}

	if opts.DryRun {
		// Count what we *would* clear/schedule; don't touch backend.
		for _, p := range batch {
			if p.idx >= 0 {
				stats.DelEntriesCleared++
				if !p.skipBody {
					stats.BlocksDeleted++
				}
			} else {
				stats.StrayBlocksFound++
			}
			processed++
		}
		// DryRun is single-shot: there's no manifest mutation that
		// would change the next batch's plan, so further batches
		// would just repeat the same work.
		return processed, false, true, nil
	}

	// Build the new manifest: remove expired DelBlocks entries (Phase 2) and
	// append newly discovered stray blocks (Phase 1). The manifest CAS MUST
	// succeed before any physical block deletion occurs.
	consumed := make(map[int]bool)
	var scheduled []manifest.GCEntry
	for _, p := range batch {
		if p.idx >= 0 {
			consumed[p.idx] = true
		} else {
			scheduled = append(scheduled, p.entry)
		}
	}
	newDel := make([]manifest.GCEntry, 0, len(m.DelBlocks)-len(consumed)+len(scheduled))
	for i, e := range m.DelBlocks {
		if consumed[i] {
			continue
		}
		newDel = append(newDel, e)
	}
	newDel = append(newDel, scheduled...)
	m.DelBlocks = newDel

	enc, err := m.Encode()
	if err != nil {
		return 0, false, false, err
	}
	_, err = b.PutIfMatch(ctx, manifest.ManifestFile, bytes.NewReader(enc),
		backend.PutOptions{ContentLength: int64(len(enc))},
		backend.ETag(m.ETag))
	if err != nil {
		if errors.Is(err, backend.ErrPreconditionFailed) {
			return 0, true, false, nil
		}
		return 0, false, false, err
	}

	// Account Phase 1 strays and gather Phase 2 block keys to delete.
	var deleteTargets []manifest.BlockID
	for _, p := range batch {
		if p.idx < 0 {
			scheduledStrays[p.entry.BlockID.String()] = struct{}{}
			stats.StrayBlocksFound++
			processed++
			continue
		}
		if !p.skipBody {
			deleteTargets = append(deleteTargets, p.entry.BlockID)
		}
		stats.DelEntriesCleared++
		processed++
	}

	deletedIDs, derr := deleteBlocks(ctx, b, deleteTargets, opts.concurrency())
	for _, id := range deletedIDs {
		stats.BlocksDeleted++
		key := id.String()
		if _, wasStray := scheduledStrays[key]; wasStray {
			delete(scheduledStrays, key)
			stats.StrayBlocksDeleted++
		}
	}
	if derr != nil {
		return processed, false, false, derr
	}
	return processed, false, false, nil
}

func deleteBlocks(ctx context.Context, b backend.Backend, ids []manifest.BlockID, concurrency int) ([]manifest.BlockID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if bd, ok := b.(backend.BatchDeleter); ok && b.Capabilities().BatchDelete {
		keys := make([]string, len(ids))
		for i, id := range ids {
			keys[i] = id.Filename()
		}
		if err := bd.DeleteBatch(ctx, keys); err == nil {
			return ids, nil
		}
		// Fall back to per-key deletes so we know exactly which keys succeeded.
	}
	if concurrency <= 0 {
		concurrency = defaultCleanupConcurrency
	}
	if concurrency > len(ids) {
		concurrency = len(ids)
	}
	if concurrency == 1 {
		var deleted []manifest.BlockID
		for _, id := range ids {
			derr := b.Delete(ctx, id.Filename())
			if derr != nil && !errors.Is(derr, backend.ErrNotFound) {
				return deleted, derr
			}
			if derr == nil {
				deleted = append(deleted, id)
			}
		}
		return deleted, nil
	}
	type delResult struct {
		id      manifest.BlockID
		deleted bool
		err     error
	}
	results := make([]delResult, len(ids))
	work := make(chan int, len(ids))
	for i := range ids {
		work <- i
	}
	close(work)
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range work {
				id := ids[idx]
				derr := b.Delete(ctx, id.Filename())
				if derr != nil && !errors.Is(derr, backend.ErrNotFound) {
					results[idx] = delResult{id: id, err: derr}
					continue
				}
				results[idx] = delResult{id: id, deleted: derr == nil}
			}
		}()
	}
	wg.Wait()
	var deleted []manifest.BlockID
	var firstErr error
	for _, r := range results {
		if r.deleted {
			deleted = append(deleted, r.id)
		}
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
	}
	return deleted, firstErr
}

func eligible(e manifest.GCEntry, grace time.Duration, now func() time.Time) bool {
	if e.Time == 0 {
		return true
	}
	t := time.UnixMilli(int64(e.Time))
	return now().Sub(t) >= grace
}

func loadManifest(ctx context.Context, b backend.Backend) (*manifest.Manifest, backend.ETag, error) {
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
	return m, obj.ETag, nil
}

const lockKey = "cleanup.lock"
const defaultLockTTL = 5 * time.Minute

// acquireLock claims cleanup.lock. ETagAny ensures only one writer
// can create it; if it already exists we check whether the previous
// owner's marker has expired and steal it if so.
//
// Returns a release closure that stops background TTL renewal and conditionally
// deletes only our own lock (by its latest ETag) so a slow runner whose lock
// expired cannot delete a successor's lock.
func acquireLock(ctx context.Context, b backend.Backend, ownerID string,
	now func() time.Time, renewOverride time.Duration) (func(), error) {

	startRelease := func(initialETag backend.ETag) func() {
		var mu sync.Mutex
		curETag := initialETag
		stopCh := make(chan struct{})
		doneCh := make(chan struct{})
		interval := renewOverride
		if interval <= 0 {
			interval = defaultLockTTL / 3
		}
		go func() {
			defer close(doneCh)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-ctx.Done():
					return
				case <-ticker.C:
					mu.Lock()
					etag := curETag
					mu.Unlock()
					body := encodeMarker(lockMarker{OwnerID: ownerID, Until: now().Add(defaultLockTTL)})
					newETag, rerr := b.PutIfMatch(ctx, lockKey, bytes.NewReader(body),
						backend.PutOptions{ContentLength: int64(len(body))}, etag)
					if rerr != nil {
						return
					}
					mu.Lock()
					curETag = newETag
					mu.Unlock()
				}
			}
		}()
		return func() {
			close(stopCh)
			<-doneCh
			mu.Lock()
			etag := curETag
			mu.Unlock()
			_ = b.DeleteIfMatch(context.Background(), lockKey, etag)
		}
	}

	encoded := encodeMarker(lockMarker{OwnerID: ownerID, Until: now().Add(defaultLockTTL)})
	for attempt := 0; attempt < 5; attempt++ {
		etag, err := b.PutIfMatch(ctx, lockKey, bytes.NewReader(encoded),
			backend.PutOptions{ContentLength: int64(len(encoded))},
			backend.ETagAny)
		if err == nil {
			return startRelease(etag), nil
		}
		if !errors.Is(err, backend.ErrPreconditionFailed) {
			return nil, err
		}

		// Lock exists. Check expiry.
		obj, gerr := b.Get(ctx, lockKey)
		if gerr != nil {
			if errors.Is(gerr, backend.ErrNotFound) {
				// raced with release; retry.
				continue
			}
			return nil, gerr
		}
		body, _ := io.ReadAll(obj.Body)
		_ = obj.Body.Close()
		prev := decodeMarker(body)
		if now().Before(prev.Until) {
			return nil, ErrCleanupRunning
		}
		// Stale: replace via DeleteIfMatch + PutIfMatch ETagAny so we don't
		// race with another challenger.
		if err := b.DeleteIfMatch(ctx, lockKey, obj.ETag); err != nil {
			if errors.Is(err, backend.ErrPreconditionFailed) {
				return nil, ErrCleanupRunning
			}
			return nil, err
		}
		etag, err = b.PutIfMatch(ctx, lockKey, bytes.NewReader(encoded),
			backend.PutOptions{ContentLength: int64(len(encoded))},
			backend.ETagAny)
		if err != nil {
			if errors.Is(err, backend.ErrPreconditionFailed) {
				return nil, ErrCleanupRunning
			}
			return nil, err
		}
		return startRelease(etag), nil
	}
	return nil, ErrCleanupRunning
}

// encodeMarker / decodeMarker use a tiny ad-hoc binary form so the
// cleanup lock is human-inspectable but also small (2x int64 + a pid
// string). We avoid JSON to keep dependencies minimal.
func encodeMarker(m lockMarker) []byte {
	// "<until-unixmilli>\n<ownerID>"
	return []byte(fmt.Sprintf("%d\n%s", m.Until.UnixMilli(), m.OwnerID))
}

// ManifestKeepVersions is the number of recent manifest versions to keep.
// Versions beyond this count are eligible for garbage collection.
const ManifestKeepVersions = 10

// ManifestGCEntry describes a manifest version file to clean.
type ManifestGCEntry struct {
	Filename string
	Version  int64
}

// CollectManifestVersions scans the backend for manifest version files
// and returns entries matching "manifest.bcv.<digits>".
func CollectManifestVersions(ctx context.Context, b backend.Backend) ([]ManifestGCEntry, error) {
	prefix := manifest.ManifestFile + "."
	var entries []ManifestGCEntry
	for info, err := range b.List(ctx, prefix) {
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(info.Key, prefix) {
			continue
		}
		suffix := strings.TrimPrefix(info.Key, prefix)
		if suffix == "" || strings.Contains(suffix, ".") {
			continue
		}
		allDigits := true
		for i := 0; i < len(suffix); i++ {
			if suffix[i] < '0' || suffix[i] > '9' {
				allDigits = false
				break
			}
		}
		if !allDigits {
			continue
		}
		ver, perr := strconv.ParseInt(suffix, 10, 64)
		if perr != nil {
			continue
		}
		entries = append(entries, ManifestGCEntry{
			Filename: info.Key,
			Version:  ver,
		})
	}
	return entries, nil
}

// RunManifestGC deletes old manifest versions, keeping the most recent N=10.
// Deleted manifests are removed from the backend. Returns the number deleted.
func RunManifestGC(ctx context.Context, b backend.Backend, dryRun bool) (int, error) {
	entries, err := CollectManifestVersions(ctx, b)
	if err != nil {
		return 0, err
	}
	if len(entries) <= ManifestKeepVersions {
		return 0, nil
	}
	// Sort by version descending.
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Version > entries[j].Version
	})
	// Keep first ManifestKeepVersions, delete the rest.
	deleted := 0
	for _, e := range entries[ManifestKeepVersions:] {
		if dryRun {
			deleted++
			continue
		}
		if derr := b.Delete(ctx, e.Filename); derr != nil {
			if !errors.Is(derr, backend.ErrNotFound) {
				return deleted, derr
			}
		}
		deleted++
	}
	return deleted, nil
}

func decodeMarker(buf []byte) lockMarker {
	line := string(buf)
	nl := strings.IndexByte(line, '\n')
	if nl < 0 {
		return lockMarker{}
	}
	var until int64
	_, _ = fmt.Sscanf(line[:nl], "%d", &until)
	return lockMarker{
		OwnerID: line[nl+1:],
		Until:   time.UnixMilli(until),
	}
}
