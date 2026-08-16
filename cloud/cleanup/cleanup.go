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
	"strings"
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
	// backend. Default 60s. Stray blocks (Time==0) are eligible
	// immediately.
	GracePeriod time.Duration
	// DryRun reports what would happen without mutating anything.
	DryRun bool
	// Now overrides time.Now for grace-period checks. Tests inject a
	// fixed clock.
	Now func() time.Time
	// Progress is invoked once per batch with the current Stats; nil
	// disables progress callbacks.
	Progress func(*Stats)
}

// Stats summarises one cleanup Run.
type Stats struct {
	BatchesProcessed   int
	DelEntriesCleared  int
	StrayBlocksFound   int
	StrayBlocksDeleted int
	ConflictRetries    int
	StartedAt          time.Time
	EndedAt            time.Time
}

// lockMarker is the body of cleanup.lock. The TTL field lets stale locks
// (from a crashed cleanup) be claimed after expiry.
type lockMarker struct {
	OwnerID string
	Until   time.Time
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
	if opts.MaxObjectsPerRun < 0 {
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
	defer func() { stats.EndedAt = now() }()

	if !opts.DryRun {
		ownerID := fmt.Sprintf("pid-%d-%d", processID(), now().UnixNano())
		release, err := acquireLock(ctx, b, ownerID, now)
		if err != nil {
			return nil, err
		}
		defer release()
	}

	for stats.BatchesProcessed == 0 || (opts.MaxObjectsPerRun > 0 &&
		stats.DelEntriesCleared+stats.StrayBlocksDeleted < opts.MaxObjectsPerRun) {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		processed, conflict, done, err := runOneBatch(ctx, b, opts, stats, now)
		if err != nil {
			return stats, err
		}
		if conflict {
			stats.ConflictRetries++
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

// runOneBatch performs one (load, plan, delete, putifmatch) cycle.
//
// Returns:
//
//	processed: number of objects deleted in this batch
//	conflict:  true if PutIfMatch lost the race; caller should retry
//	done:      true if there's nothing left to clean up
//	err:       transient or fatal error
func runOneBatch(ctx context.Context, b backend.Backend, opts Options, stats *Stats,
	now func() time.Time) (processed int, conflict, done bool, err error) {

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
		idx   int // index in m.DelBlocks (-1 for stray)
		entry manifest.GCEntry
	}
	var batch []plan

	// Pull eligible DelBlocks first.
	for i, e := range m.DelBlocks {
		if len(batch) >= opts.BatchSize {
			break
		}
		if eligible(e, opts.GracePeriod, now) {
			batch = append(batch, plan{idx: i, entry: e})
		}
	}
	// Then fill with stray blocks discovered via List, capped to
	// BatchSize total.
	if len(batch) < opts.BatchSize {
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
			batch = append(batch, plan{idx: -1, entry: manifest.GCEntry{
				BlockID: id,
				Time:    0,
			}})
			stats.StrayBlocksFound++
			if len(batch) >= opts.BatchSize {
				break
			}
		}
	}

	if len(batch) == 0 {
		return 0, false, true, nil
	}

	// Honour MaxObjectsPerRun: trim the batch.
	if opts.MaxObjectsPerRun > 0 {
		room := opts.MaxObjectsPerRun - (stats.DelEntriesCleared + stats.StrayBlocksDeleted)
		if room <= 0 {
			return 0, false, true, nil
		}
		if len(batch) > room {
			batch = batch[:room]
		}
	}

	if opts.DryRun {
		// Count what we *would* clear/delete; don't touch backend.
		for _, p := range batch {
			if p.idx >= 0 {
				stats.DelEntriesCleared++
			} else {
				stats.StrayBlocksDeleted++
			}
			processed++
		}
		// DryRun is single-shot: there's no manifest mutation that
		// would change the next batch's plan, so further batches
		// would just repeat the same work.
		return processed, false, true, nil
	}

	// Build the new manifest. DelBlocks must be removed from the manifest
	// before their physical blocks are deleted: if a concurrent writer
	// re-references one of them, a failed CAS must not leave that writer
	// pointing at an already-deleted block. Stray blocks have no manifest
	// mutation and can be deleted directly below.
	consumed := make(map[int]bool)
	for _, p := range batch {
		if p.idx >= 0 {
			consumed[p.idx] = true
		}
	}
	if len(consumed) > 0 {
		newDel := make([]manifest.GCEntry, 0, len(m.DelBlocks)-len(consumed))
		for i, e := range m.DelBlocks {
			if consumed[i] {
				continue
			}
			newDel = append(newDel, e)
		}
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
	}

	// Delete the actual blocks after the manifest CAS. A delete failure is
	// safe: the block is now unreferenced and a later stray-block scan can
	// retry it. Missing blocks are already in the desired state.
	for _, p := range batch {
		if derr := b.Delete(ctx, p.entry.BlockID.Filename()); derr != nil {
			if !errors.Is(derr, backend.ErrNotFound) {
				return processed, false, false, derr
			}
		}
		if p.idx >= 0 {
			stats.DelEntriesCleared++
		} else {
			stats.StrayBlocksDeleted++
		}
		processed++
	}
	return processed, false, false, nil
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

const lockKey = "cleanup-lock.bcv"
const defaultLockTTL = 5 * time.Minute

// acquireLock claims cleanup-lock.bcv. ETagAny ensures only one writer
// can create it; if it already exists we check whether the previous
// owner's marker has expired and steal it if so.
//
// Returns a release closure that deletes the lock; callers must defer
// it.
func acquireLock(ctx context.Context, b backend.Backend, ownerID string,
	now func() time.Time) (func(), error) {

	encoded := encodeMarker(lockMarker{OwnerID: ownerID, Until: now().Add(defaultLockTTL)})
	_, err := b.PutIfMatch(ctx, lockKey, bytes.NewReader(encoded),
		backend.PutOptions{ContentLength: int64(len(encoded))},
		backend.ETagAny)
	if err == nil {
		return func() { _ = b.Delete(context.Background(), lockKey) }, nil
	}
	if !errors.Is(err, backend.ErrPreconditionFailed) {
		return nil, err
	}

	// Lock exists. Check expiry.
	obj, gerr := b.Get(ctx, lockKey)
	if gerr != nil {
		if errors.Is(gerr, backend.ErrNotFound) {
			// raced; try once more.
			return acquireLock(ctx, b, ownerID, now)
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
	_, err = b.PutIfMatch(ctx, lockKey, bytes.NewReader(encoded),
		backend.PutOptions{ContentLength: int64(len(encoded))},
		backend.ETagAny)
	if err != nil {
		if errors.Is(err, backend.ErrPreconditionFailed) {
			return nil, ErrCleanupRunning
		}
		return nil, err
	}
	return func() { _ = b.Delete(context.Background(), lockKey) }, nil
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
// and returns entries older than the most recent ManifestKeepVersions that
// should be deleted.
func CollectManifestVersions(ctx context.Context, b backend.Backend) ([]ManifestGCEntry, error) {
	var entries []ManifestGCEntry
	for info, err := range b.List(ctx, "") {
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(info.Key, manifest.ManifestFile) {
			continue
		}
		// Extract version from filename suffix, e.g. "manifest.bcv.00042".
		parts := strings.Split(info.Key, ".")
		if len(parts) < 3 {
			continue
		}
		var ver int64
		if _, scanErr := fmt.Sscanf(parts[len(parts)-1], "%d", &ver); scanErr != nil {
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
