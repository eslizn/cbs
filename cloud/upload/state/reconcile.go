package state

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/manifest"
)

// ReconcileOutcome enumerates the possible outcomes of commit-state
// reconciliation after a crash.
type ReconcileOutcome int

const (
	// OutcomeNoState: no state file, fresh open. Caller does standard
	// WAL recovery.
	OutcomeNoState ReconcileOutcome = iota

	// OutcomeCommitLanded: case A or B -- the manifest PUT was accepted
	// even though we lost track. Caller should:
	//   - update local snapshot to the cloud manifest;
	//   - delete state file (already done if you called Reconcile through
	//     the Tracker form);
	//   - drop WAL.
	OutcomeCommitLanded

	// OutcomeCommitAborted: case C/D -- the manifest PUT did not land
	// (or someone else won the race). Caller should:
	//   - keep local snapshot (or re-load from cloud);
	//   - best-effort delete the stray blocks listed in the state;
	//   - delete state file;
	//   - drop WAL.
	OutcomeCommitAborted

	// OutcomeUnknown: case C with manifestPutStarted=true and the
	// TargetManifestHash mechanism could not resolve the race (old state
	// file without a hash, or encode mismatch). Caller should escalate
	// per HEAD + content hash -- treat as Aborted and clean up, but log
	// loudly.
	OutcomeUnknown
)

func (o ReconcileOutcome) String() string {
	switch o {
	case OutcomeNoState:
		return "NoState"
	case OutcomeCommitLanded:
		return "CommitLanded"
	case OutcomeCommitAborted:
		return "CommitAborted"
	case OutcomeUnknown:
		return "Unknown"
	}
	return fmt.Sprintf("ReconcileOutcome(%d)", int(o))
}

// ReconcileResult bundles what the caller needs after Reconcile.
type ReconcileResult struct {
	Outcome ReconcileOutcome

	// CloudManifest is the manifest fetched from the backend during
	// reconcile (nil if OutcomeNoState).
	CloudManifest *manifest.Manifest
	// CloudETag is the live etag returned by the GET.
	CloudETag backend.ETag

	// State is the parsed commit-state.json (nil for OutcomeNoState).
	State *State
}

// Reconcile inspects the on-disk state at dir/<dbName>-commit-state.json
// and the cloud manifest to decide which §9.3 branch applies. It does NOT
// mutate state or remove files; callers Decide what to do with the
// outcome (see Apply for a default policy).
func Reconcile(ctx context.Context, b backend.Backend,
	dir, dbName string) (*ReconcileResult, error) {

	st, err := Load(dir, dbName)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return &ReconcileResult{Outcome: OutcomeNoState}, nil
	}

	mCloud, eCloud, err := fetchManifest(ctx, b)
	if err != nil {
		// Backend has no manifest? Then nothing landed; treat as Aborted.
		if errors.Is(err, backend.ErrNotFound) {
			return &ReconcileResult{
				Outcome: OutcomeCommitAborted,
				State:   st,
			}, nil
		}
		return nil, err
	}

	r := &ReconcileResult{
		CloudManifest: mCloud,
		CloudETag:     eCloud,
		State:         st,
	}

	// case A: state already records the new etag from a completed PutIfMatch,
	// so our commit landed even if another writer subsequently advanced the cloud etag.
	if st.ManifestPutETag != "" {
		r.Outcome = OutcomeCommitLanded
		return r, nil
	}

	// §9.4: if we recorded the target manifest hash before kicking off
	// PutIfMatch, check whether the cloud's current manifest hashes to that
	// value. A match proves our PUT landed even when targetGen didn't change
	// uniquely; a mismatch proves cloud currently holds a different manifest.
	targetHashChecked := false
	targetHashMatched := false
	if st.TargetManifestHash != "" {
		cloudBytes, err := encodeManifestForHash(mCloud)
		if err == nil {
			targetHashChecked = true
			h := sha256.Sum256(cloudBytes)
			if hex.EncodeToString(h[:]) == st.TargetManifestHash {
				targetHashMatched = true
				r.Outcome = OutcomeCommitLanded
				return r, nil
			}
		}
	}

	// case B: cloud generation matches our targetGen and etag moved past our
	// begin etag. Only treat as landed if we actually started the manifest PUT
	// and didn't disprove it via TargetManifestHash.
	if st.ManifestPutStarted && !targetHashChecked && !targetHashMatched &&
		matchesTargetGen(mCloud, st.TargetGen) && string(eCloud) != st.ContainerETag {
		r.Outcome = OutcomeCommitLanded
		return r, nil
	}

	// case C: cloud etag still equals what we started with -> nothing
	// landed. If we had already started the PUT (manifestPutStarted),
	// some races still leave us in §9.4 territory; we conservatively
	// flag Unknown so caller can escalate.
	if string(eCloud) == st.ContainerETag {
		if st.ManifestPutStarted {
			r.Outcome = OutcomeUnknown
		} else {
			r.Outcome = OutcomeCommitAborted
		}
		return r, nil
	}

	// case D: someone else committed; ours did not land.
	r.Outcome = OutcomeCommitAborted
	return r, nil
}

// encodeManifestForHash re-encodes a Manifest into its on-disk byte form
// for hash comparison with TargetManifestHash. The hash is taken over
// the bytes the writer would have stored, so encoder churn (e.g. a future
// optimisation that reorders DBs) would invalidate the comparison; that
// is fine -- old state files just fall through to OutcomeUnknown until
// the writer rewrites them on the next attempt.
func encodeManifestForHash(m *manifest.Manifest) ([]byte, error) {
	return m.Encode()
}

// matchesTargetGen returns true iff m's (iMaxDbId + per-db Version) tuple
// matches gen.
func matchesTargetGen(m *manifest.Manifest, gen TargetGen) bool {
	if m.MaxDbID != gen.IMaxDbID {
		return false
	}
	for _, want := range gen.DBVersion {
		got := m.FindDBByID(want.DBID)
		if got == nil || got.Version != want.Version {
			return false
		}
	}
	return true
}

// fetchManifest reads and decodes the manifest from b.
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

// CleanupStrayBlocks issues best-effort backend.Delete for blocks listed
// in BlocksUploaded that are not referenced by ref. Errors are returned
// as a multi-line aggregate; callers may log and continue (cleanup will
// pick up anything missed).
func CleanupStrayBlocks(ctx context.Context, b backend.Backend,
	state *State, ref *manifest.Manifest) error {
	if state == nil || len(state.BlocksUploaded) == 0 {
		return nil
	}
	live := make(map[string]struct{})
	if ref != nil {
		for di := range ref.DBs {
			for _, id := range ref.DBs[di].BlocksOrig {
				live[id.String()] = struct{}{}
			}
		}
		for _, gc := range ref.DelBlocks {
			live[gc.BlockID.String()] = struct{}{}
		}
	}
	var first error
	for _, b0 := range state.BlocksUploaded {
		if _, alive := live[b0.ID]; alive {
			continue
		}
		// Reconstruct the on-disk filename from the hex id.
		filename := b0.ID + ".bcv"
		if err := b.Delete(ctx, filename); err != nil {
			if first == nil {
				first = err
			}
		}
	}
	return first
}
