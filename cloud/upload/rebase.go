// Rebase logic: merge a local intended commit M1 (built atop M0) with a cloud
// state M_cloud that has moved past M0 since we read it. The result is a
// new manifest M1' that the caller may attempt to PutIfMatch with
// E_cloud as the IfMatch precondition.
//
// Hard conflicts (two concurrent transactions touching the same physical
// block within the same db, schema-page (#1) double-write, dbname
// collision, dbId clash) surface as ErrSnapshotConflict; the caller maps
// that to SQLITE_BUSY_SNAPSHOT.
//
// Implements decision table rows 1, 2, 3, 6, 7, 9, 10, 12 plus a
// conservative interpretation of row 8 (any double-touch on page #1 is
// a hard conflict). Rows 11 / 13 are deferred -- v1.0 does not expose
// parent re-link / master-key flips at the driver level, so they cannot
// occur on this code path.
package upload

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/eslizn/cbs/cloud/manifest"
)

// Rebase recomputes M1 against the cloud's M_cloud, returning M1' or an
// error.
//
// The three input manifests:
//   - M0: the snapshot we read at BeginTx (oldEtag).
//   - M1: the manifest we tried to PutIfMatch (containing our changes).
//   - MCloud: what the backend GET returned right after our 412.
//
// All three must share Version / BlockSize / NameBytes; differences are
// treated as ErrSnapshotConflict (a non-rebasable container migration).
//
// The returned manifest carries the new ETag candidate (MCloud.ETag) so
// the caller can re-issue PutIfMatch.
func Rebase(m0, m1, mCloud *manifest.Manifest) (*manifest.Manifest, error) {
	if m0 == nil || m1 == nil || mCloud == nil {
		return nil, errors.New("rebase: nil manifest")
	}
	if m0.Version != m1.Version || m1.Version != mCloud.Version {
		return nil, fmt.Errorf("%w: version drift (%d/%d/%d)",
			ErrSnapshotConflict, m0.Version, m1.Version, mCloud.Version)
	}
	if m0.BlockSize != mCloud.BlockSize || m0.NameBytes != mCloud.NameBytes {
		return nil, fmt.Errorf("%w: container geometry changed", ErrSnapshotConflict)
	}

	// Build cheap dbId -> *DB lookups.
	idxM0 := indexByID(m0)
	idxM1 := indexByID(m1)
	idxC := indexByID(mCloud)

	// Identify the dbs the local tx actually touched: their version
	// differs from m0 (or they are absent from m0 -- a freshly
	// allocated dbId).
	touchedLocal := make(map[uint32]bool)
	for id, l1 := range idxM1 {
		l0, ok := idxM0[id]
		if !ok {
			touchedLocal[id] = true
			continue
		}
		if l1.Version != l0.Version || l1.Deleted != l0.Deleted || !sameBlocks(l1.BlocksOrig, l0.BlocksOrig) {
			touchedLocal[id] = true
		}
	}

	// Detect dbname collision (decision row 5).
	if err := checkDBNameCollision(m1, mCloud); err != nil {
		return nil, err
	}

	// Row 6 (tombstone / delete-then-modify): detect when a db is deleted
	// (soft-delete / tombstoned) in the cloud but our local tx still tries
	// to modify it, or symmetrically when we deleted a db that the cloud
	// concurrently modified.
	for id := range touchedLocal {
		l1 := idxM1[id]
		l0 := idxM0[id]
		c, cloudHas := idxC[id]
		if cloudHas && c.Deleted && !l1.Deleted {
			return nil, fmt.Errorf("%w: db %d (%q) deleted remotely (row 6)",
				ErrSnapshotConflict, id, l1.Name)
		}
		if cloudHas && !c.Deleted && l1.Deleted && l0 != nil &&
			(c.Version != l0.Version || !sameBlocks(c.BlocksOrig, l0.BlocksOrig)) {
			return nil, fmt.Errorf("%w: db %d (%q) modified remotely while deleted locally (row 6)",
				ErrSnapshotConflict, id, l1.Name)
		}
	}

	// Per-db merge.
	out := cloneManifest(mCloud)
	var displaced []manifest.BlockID
	for id := range touchedLocal {
		l1 := idxM1[id]
		l0 := idxM0[id]
		c, cloudHas := idxC[id]
		if !cloudHas {
			// Cloud doesn't know about this db: it's a brand-new local
			// db. Allocate a fresh dbId atop MCloud's iMaxDbId
			// (decision row 4 / 10).
			newID, err := assignFreshDBID(out, l1, mCloud)
			if err != nil {
				return nil, err
			}
			cloned := cloneDB(*l1)
			cloned.DbID = newID
			cloned.Version = 1
			out.DBs = append(out.DBs, cloned)
			out.MaxDbID = max32(out.MaxDbID, newID)
			continue
		}

		// dbId clash: both sides created the same dbId post-m0 but the
		// cloud got there first. If our dbname differs from the cloud's,
		// reassign ours to a fresh dbId atop MCloud.MaxDbID. If the
		// dbnames also match, it's row 4 hard conflict.
		if l0 == nil {
			if c.Name == l1.Name {
				return nil, fmt.Errorf("%w: db %d (%q) created on both sides",
					ErrSnapshotConflict, id, l1.Name)
			}
			newID, err := assignFreshDBID(out, l1, mCloud)
			if err != nil {
				return nil, err
			}
			cloned := cloneDB(*l1)
			cloned.DbID = newID
			cloned.Version = 1
			out.DBs = append(out.DBs, cloned)
			out.MaxDbID = max32(out.MaxDbID, newID)
			continue
		}

		// Both sides know this db. If the cloud version equals m0's,
		// nobody else touched it -> trivial rebase, just keep ours.
		if c.Version == l0.Version && c.Deleted == l0.Deleted && sameBlocks(c.BlocksOrig, l0.BlocksOrig) {
			merged := cloneDB(*l1)
			// Preserve l1's BlocksOrig + bump version once over cloud.
			merged.Version = c.Version + 1
			replaceDBInPlace(out, merged)
			continue
		}

		// Both sides independently tombstoned the same db (row 12):
		// keep the committed cloud tombstone.
		if c.Deleted && l1.Deleted {
			displaced = append(displaced, l1.BlocksOrig...)
			displaced = append(displaced, c.BlocksOrig...)
			continue
		}

		// Cloud and local both touched this db. Merge per-block.
		merged, err := mergeDBBlocks(l0, l1, c)
		if err != nil {
			return nil, err
		}
		displaced = append(displaced, l1.BlocksOrig...)
		displaced = append(displaced, c.BlocksOrig...)
		replaceDBInPlace(out, merged)
	}

	// DelBlocks union (row 9): take cloud's ∪ locally-added entries (m1 \ m0),
	// keeping the smallest timestamp for any duplicate BlockID so entries
	// already cleaned up from mCloud are not resurrected. Then strip any IDs
	// still live in out.DBs and retire blocks displaced by 3-way DB merges.
	out.DelBlocks = filterLiveDelBlocks(out, unionDelBlocks(mCloud.DelBlocks, addedDelBlocks(m0.DelBlocks, m1.DelBlocks)))
	appendRetiredBlocks(out, displaced, time.Now())

	// iMaxDbId monotonic invariant R1.
	out.MaxDbID = max32(out.MaxDbID, max32(m1.MaxDbID, mCloud.MaxDbID))

	// Sanity check R3: no two dbs share the same BlockID outside of
	// MD5-based content dedup (NameBytes >= 24 lets two unrelated dbs
	// converge on the same id when their content matches; that's
	// upload.chooseOrGenerateID's intended behaviour and the cleanup
	// reference-count mechanism keeps it safe).
	if mCloud.NameBytes < manifest.MinMD5NameBytes {
		if err := checkDistinctBlocks(out); err != nil {
			return nil, err
		}
	}

	// ETag carried for the next PutIfMatch attempt.
	out.ETag = mCloud.ETag
	return out, nil
}

// indexByID returns a (DbID -> *DB) view over m. The map values point at
// the manifest's slice elements; do not mutate.
func indexByID(m *manifest.Manifest) map[uint32]*manifest.DB {
	idx := make(map[uint32]*manifest.DB, len(m.DBs))
	for i := range m.DBs {
		idx[m.DBs[i].DbID] = &m.DBs[i]
	}
	return idx
}

// sameBlocks reports whether two BlocksOrig arrays are byte-equivalent.
func sameBlocks(a, b []manifest.BlockID) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

// mergeDBBlocks builds the post-rebase BlocksOrig for a db that both
// sides touched. l0 may be nil if the db is brand-new on both sides
// (treated as all-local).
func mergeDBBlocks(l0, l1, cloud *manifest.DB) (manifest.DB, error) {
	// Decide which side changed which block compared to l0. If l0 is
	// nil we treat all blocks as "local-changed" (the cloud must've
	// won the dbId race; mergeDBBlocks shouldn't be called in that
	// path -- assignFreshDBID handles it).
	if l0 == nil {
		return manifest.DB{}, fmt.Errorf("%w: db %d both sides created without parent",
			ErrSnapshotConflict, l1.DbID)
	}

	maxLen := len(l0.BlocksOrig)
	if len(l1.BlocksOrig) > maxLen {
		maxLen = len(l1.BlocksOrig)
	}
	if len(cloud.BlocksOrig) > maxLen {
		maxLen = len(cloud.BlocksOrig)
	}

	merged := make([]manifest.BlockID, maxLen)
	for i := 0; i < maxLen; i++ {
		l0Blk := blockAt(l0.BlocksOrig, i)
		l1Blk := blockAt(l1.BlocksOrig, i)
		cBlk := blockAt(cloud.BlocksOrig, i)

		localChanged := !bytes.Equal(l0Blk, l1Blk)
		cloudChanged := !bytes.Equal(l0Blk, cBlk)

		// Conservative §4.2.1.A: page #1 (block 0) double-write is a
		// hard conflict regardless of byte-level details. SQLite's
		// schema cookie + sqlite_schema cells live there; merging is
		// unsafe.
		if i == 0 && localChanged && cloudChanged {
			return manifest.DB{}, fmt.Errorf(
				"%w: db %d page #1 (schema/header) modified by both sides",
				ErrSnapshotConflict, l1.DbID)
		}

		switch {
		case localChanged && cloudChanged:
			// row 2: same blockIdx changed both sides -> hard conflict.
			return manifest.DB{}, fmt.Errorf(
				"%w: db %d block %d modified concurrently",
				ErrSnapshotConflict, l1.DbID, i)
		case localChanged:
			merged[i] = cloneBlockID(l1Blk)
		case cloudChanged:
			merged[i] = cloneBlockID(cBlk)
		default:
			// Neither side changed it; pick whichever is non-nil.
			if l1Blk != nil {
				merged[i] = cloneBlockID(l1Blk)
			} else {
				merged[i] = cloneBlockID(cBlk)
			}
		}
	}

	// Trim trailing nil blocks created when one side truncated the DB;
	// any interior nil indicates concurrent shrink+extend across the same
	// boundary and must conflict rather than emit invalid nil BlockIDs.
	for len(merged) > 0 && merged[len(merged)-1] == nil {
		merged = merged[:len(merged)-1]
	}
	for i, blk := range merged {
		if blk == nil {
			return manifest.DB{}, fmt.Errorf(
				"%w: db %d block %d truncated concurrently with growth",
				ErrSnapshotConflict, l1.DbID, i)
		}
	}

	out := cloneDB(*cloud)
	out.BlocksOrig = merged
	out.Version = max32(cloud.Version, l1.Version) + 1
	return out, nil
}

func addedDelBlocks(m0Del, m1Del []manifest.GCEntry) []manifest.GCEntry {
	if len(m1Del) == 0 {
		return nil
	}
	base := make(map[string]uint64, len(m0Del))
	for _, e := range m0Del {
		base[e.BlockID.String()] = e.Time
	}
	var added []manifest.GCEntry
	for _, e := range m1Del {
		if oldT, ok := base[e.BlockID.String()]; !ok || e.Time < oldT {
			added = append(added, e)
		}
	}
	return added
}

func blockAt(s []manifest.BlockID, i int) manifest.BlockID {
	if i >= len(s) {
		return nil
	}
	return s[i]
}

func cloneBlockID(b manifest.BlockID) manifest.BlockID {
	if b == nil {
		return nil
	}
	return append(manifest.BlockID(nil), b...)
}

// checkDBNameCollision rejects any (active) db name that exists in both
// m1 and mCloud with different DbIDs.
func checkDBNameCollision(m1, mCloud *manifest.Manifest) error {
	cloudByName := make(map[string]uint32, len(mCloud.DBs))
	for _, d := range mCloud.DBs {
		if d.Deleted {
			continue
		}
		cloudByName[d.Name] = d.DbID
	}
	for _, d := range m1.DBs {
		if d.Deleted {
			continue
		}
		if otherID, ok := cloudByName[d.Name]; ok && otherID != d.DbID {
			return fmt.Errorf("%w: dbname %q already used by remote dbId %d",
				ErrSnapshotConflict, d.Name, otherID)
		}
	}
	return nil
}

// assignFreshDBID picks a brand-new DbID greater than the cloud's
// MaxDbID. Used when our local tx allocated a dbId that the cloud has
// since taken (decision row 4 / 10). If our chosen dbname collides with
// any cloud db we hard-conflict (row 5 already covered above; this is a
// defence in depth).
func assignFreshDBID(out *manifest.Manifest, local *manifest.DB, mCloud *manifest.Manifest) (uint32, error) {
	for _, d := range mCloud.DBs {
		if !d.Deleted && d.Name == local.Name {
			return 0, fmt.Errorf("%w: cloud already has db %q", ErrSnapshotConflict, local.Name)
		}
	}
	out.MaxDbID++
	return out.MaxDbID, nil
}

// replaceDBInPlace swaps the DB record with matching DbID in m. Adds it
// when absent.
func replaceDBInPlace(m *manifest.Manifest, db manifest.DB) {
	for i := range m.DBs {
		if m.DBs[i].DbID == db.DbID {
			m.DBs[i] = db
			return
		}
	}
	m.DBs = append(m.DBs, db)
}

// unionDelBlocks merges two GCEntry slices, deduping by BlockID and
// keeping the earliest timestamp for any duplicate (smaller ts wins so a
// stray-block-with-ts-0 is preserved over a graceful entry).
func unionDelBlocks(a, b []manifest.GCEntry) []manifest.GCEntry {
	byID := make(map[string]manifest.GCEntry)
	add := func(e manifest.GCEntry) {
		key := e.BlockID.String()
		if cur, ok := byID[key]; ok {
			if e.Time < cur.Time {
				cur.Time = e.Time
			}
			byID[key] = cur
			return
		}
		byID[key] = e
	}
	for _, e := range a {
		add(e)
	}
	for _, e := range b {
		add(e)
	}
	out := make([]manifest.GCEntry, 0, len(byID))
	for _, e := range byID {
		out = append(out, e)
	}
	// Stable order keyed by hex BlockID for deterministic encode.
	sort.Slice(out, func(i, j int) bool {
		return out[i].BlockID.String() < out[j].BlockID.String()
	})
	return out
}

func filterLiveDelBlocks(m *manifest.Manifest, entries []manifest.GCEntry) []manifest.GCEntry {
	if len(entries) == 0 {
		return entries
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
	out := entries[:0]
	for _, e := range entries {
		if _, ok := live[e.BlockID.String()]; !ok {
			out = append(out, e)
		}
	}
	return out
}

// checkDistinctBlocks panics if any two dbs in m share a BlockID. R3.
// Parent-linked DBs may legitimately share BlockIDs through
// the parent chain; this check only applies when NameBytes < 24.
func checkDistinctBlocks(m *manifest.Manifest) error {
	seen := make(map[string]uint32)
	for di := range m.DBs {
		if m.DBs[di].Deleted {
			continue
		}
		for _, id := range m.DBs[di].BlocksOrig {
			if id == nil {
				continue
			}
			key := id.String()
			if other, ok := seen[key]; ok && other != m.DBs[di].DbID {
				return fmt.Errorf("rebase: BlockID %s shared by dbs %d/%d (R3)",
					key, other, m.DBs[di].DbID)
			}
			seen[key] = m.DBs[di].DbID
		}
	}
	return nil
}

func cloneDB(d manifest.DB) manifest.DB {
	cloned := d
	cloned.BlocksOrig = make([]manifest.BlockID, len(d.BlocksOrig))
	for i, b := range d.BlocksOrig {
		cloned.BlocksOrig[i] = cloneBlockID(b)
	}
	return cloned
}

func cloneManifest(m *manifest.Manifest) *manifest.Manifest {
	out := &manifest.Manifest{
		Version:   m.Version,
		BlockSize: m.BlockSize,
		NameBytes: m.NameBytes,
		MaxDbID:   m.MaxDbID,
		ETag:      m.ETag,
	}
	out.DBs = make([]manifest.DB, len(m.DBs))
	for i := range m.DBs {
		out.DBs[i] = cloneDB(m.DBs[i])
	}
	out.DelBlocks = append([]manifest.GCEntry(nil), m.DelBlocks...)
	return out
}

func max32(a, b uint32) uint32 {
	if a > b {
		return a
	}
	return b
}
