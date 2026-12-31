// Package state persists the in-progress commit intent to the local
// filesystem so that a crash mid-commit can be reconciled on the next
// open.
//
// The state file is JSON because the schema is small and human-readable
// during incident response; binary efficiency is irrelevant -- the file is
// rewritten at most O(blocksUploaded) times per commit.
//
// Atomicity is achieved by tmp + rename + parent-dir fsync. Each Append /
// Mark call rewrites the entire JSON document; with a typical commit
// touching <100 blocks, the cost dominates none of the actual block PUTs.
package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// State records the in-progress commit state. Field names use camelCase
// for JSON serialization.
type State struct {
	TxID               string        `json:"txId"`
	ContainerETag      string        `json:"containerETag"`
	TargetGen          TargetGen     `json:"targetGen"`
	WALFrameAtBegin    uint32        `json:"walFrameAtBegin"`
	WALFrameAtCommit   uint32        `json:"walFrameAtCommit"`
	BlocksUploaded     []BlockUpload `json:"blocksUploaded"`
	ManifestPutStarted bool          `json:"manifestPutStarted"`
	ManifestPutETag    string        `json:"manifestPutETag"`
	// TargetManifestHash is the SHA-256 of the encoded manifest the tx
	// is about to PutIfMatch. Lets the reconcile logic resolve the
	// "manifestPutStarted=true, etag matches container" race: if the
	// cloud's current manifest hashes to TargetManifestHash, the PUT
	// landed; if not, it didn't.
	TargetManifestHash string `json:"targetManifestHash"`
}

// TargetGen identifies the post-commit manifest by an iMaxDbId + per-db
// version tuple. Reconcile compares this against the cloud manifest to
// decide whether a PUT we lost contact with actually landed.
type TargetGen struct {
	IMaxDbID  uint32           `json:"iMaxDbId"`
	DBVersion []DBVersionEntry `json:"dbVersion"`
}

// DBVersionEntry is one (dbId, version) pair within a TargetGen.
type DBVersionEntry struct {
	DBID    uint32 `json:"dbId"`
	Version uint32 `json:"version"`
}

// BlockUpload records one successfully-PUT block.
type BlockUpload struct {
	ID       string `json:"id"` // hex BlockID (NOT including the .bcv suffix)
	BlockIdx uint32 `json:"blockIdx"`
	DBID     uint32 `json:"dbId"`
}

// Tracker writes a State atomically to dir/<dbName>-commit-state.json.
//
// Concurrency: a Tracker is owned by one Conn / one Tx at a time. The
// caller's tx-level lock serialises all method calls; this package is not
// internally synchronised.
type Tracker struct {
	dir     string
	path    string
	dirFile *os.File // kept around for parent-dir fsync after rename / unlink
	state   *State
}

// NewTracker creates the directory if needed and returns a Tracker bound
// to dir/<dbName>-commit-state.json.
func NewTracker(dir, dbName string) (*Tracker, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Tracker{
		dir:  dir,
		path: filepath.Join(dir, dbName+"-commit-state.json"),
	}, nil
}

// Path returns the full path to the state file.
func (t *Tracker) Path() string { return t.path }

// Begin writes a fresh state file with manifestPutStarted=false and an
// empty blocksUploaded list.
func (t *Tracker) Begin(_ context.Context, txID, containerETag string,
	target TargetGen, walFrameAtCommit uint32) error {
	st := &State{
		TxID:             txID,
		ContainerETag:    containerETag,
		TargetGen:        target,
		WALFrameAtCommit: walFrameAtCommit,
	}
	t.state = st
	return t.persist()
}

// Rebase updates the commit's manifest baseline while retaining the block
// upload ledger. Blocks uploaded before an OCC retry are still valid and
// must remain recoverable if the process crashes during the retry.
func (t *Tracker) Rebase(_ context.Context, txID, containerETag string,
	target TargetGen, walFrameAtCommit uint32) error {
	if t.state == nil {
		return errors.New("state: Rebase before Begin")
	}
	t.state.TxID = txID
	t.state.ContainerETag = containerETag
	t.state.TargetGen = target
	t.state.WALFrameAtCommit = walFrameAtCommit
	t.state.ManifestPutStarted = false
	t.state.ManifestPutETag = ""
	t.state.TargetManifestHash = ""
	return t.persist()
}

// AppendBlock records that a block PUT succeeded (step 5).
func (t *Tracker) AppendBlock(_ context.Context, b BlockUpload) error {
	if t.state == nil {
		return errors.New("state: AppendBlock before Begin")
	}
	t.state.BlocksUploaded = append(t.state.BlocksUploaded, b)
	return t.persist()
}

// AppendBlocks records multiple block uploads in a single atomic rewrite of
// the state file.
func (t *Tracker) AppendBlocks(_ context.Context, blocks []BlockUpload) error {
	if t.state == nil {
		return errors.New("state: AppendBlocks before Begin")
	}
	if len(blocks) == 0 {
		return nil
	}
	t.state.BlocksUploaded = append(t.state.BlocksUploaded, blocks...)
	return t.persist()
}

// MarkManifestPutStarted flips the manifestPutStarted flag (step 6).
func (t *Tracker) MarkManifestPutStarted(_ context.Context) error {
	if t.state == nil {
		return errors.New("state: MarkManifestPutStarted before Begin")
	}
	t.state.ManifestPutStarted = true
	return t.persist()
}

// SetTargetManifestHash records the hex-encoded SHA-256 of the manifest
// bytes about to be PutIfMatch'd. Reconcile uses this for HEAD-based
// resolution; ok to call before MarkManifestPutStarted (it merges into
// the same persisted state file).
func (t *Tracker) SetTargetManifestHash(_ context.Context, hash string) error {
	if t.state == nil {
		return errors.New("state: SetTargetManifestHash before Begin")
	}
	t.state.TargetManifestHash = hash
	return t.persist()
}

// MarkManifestPutDone records the new manifest etag returned by
// PutIfMatch (step 7 success branch).
func (t *Tracker) MarkManifestPutDone(_ context.Context, newETag string) error {
	if t.state == nil {
		return errors.New("state: MarkManifestPutDone before Begin")
	}
	t.state.ManifestPutETag = newETag
	return t.persist()
}

// Done removes the state file + fsync the parent dir (step 8). Idempotent:
// missing file is not an error.
func (t *Tracker) Done(_ context.Context) error {
	if err := os.Remove(t.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	t.state = nil
	return t.fsyncDir()
}

// State returns a deep-copy of the current state (or nil if Begin has not
// been called or Done already removed it).
func (t *Tracker) State() *State {
	if t.state == nil {
		return nil
	}
	clone := *t.state
	clone.BlocksUploaded = append([]BlockUpload(nil), t.state.BlocksUploaded...)
	clone.TargetGen.DBVersion = append([]DBVersionEntry(nil), t.state.TargetGen.DBVersion...)
	return &clone
}

// Load reads and parses the state file at dir/<dbName>-commit-state.json.
// Returns (nil, nil) if the file does not exist (no commit was in flight).
func Load(dir, dbName string) (*State, error) {
	path := filepath.Join(dir, dbName+"-commit-state.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("state: parse %s: %w", path, err)
	}
	// Sort blocksUploaded for deterministic comparisons.
	sort.SliceStable(st.BlocksUploaded, func(i, j int) bool {
		if st.BlocksUploaded[i].DBID != st.BlocksUploaded[j].DBID {
			return st.BlocksUploaded[i].DBID < st.BlocksUploaded[j].DBID
		}
		return st.BlocksUploaded[i].BlockIdx < st.BlocksUploaded[j].BlockIdx
	})
	return &st, nil
}

// persist writes t.state to t.path atomically (tmp + rename + dir fsync).
func (t *Tracker) persist() error {
	data, err := json.MarshalIndent(t.state, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(t.dir, ".commit-state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	// Ensure the state file is only readable by the owner (defense-in-depth;
	// os.CreateTemp already creates with 0o600 on most platforms).
	if err := os.Chmod(tmpName, 0o600); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, t.path); err != nil {
		cleanup()
		return err
	}
	return t.fsyncDir()
}

// fsyncDir opens / fsyncs / closes the directory holding the state file.
// Failure is logged-but-tolerated: most filesystems honour a parent-dir
// fsync, but tmpfs / Windows do not implement it; we degrade gracefully.
func (t *Tracker) fsyncDir() error {
	if t.dirFile == nil {
		f, err := os.Open(t.dir)
		if err != nil {
			return err
		}
		t.dirFile = f
	}
	_ = t.dirFile.Sync()
	return nil
}

// Close releases the cached parent-dir handle.
func (t *Tracker) Close() error {
	if t.dirFile != nil {
		err := t.dirFile.Close()
		t.dirFile = nil
		return err
	}
	return nil
}
