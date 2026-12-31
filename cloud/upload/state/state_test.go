package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
)

// emptyManifest builds a minimal manifest with one db and uploads it to b.
func emptyManifest(t *testing.T, b backend.Backend) *manifest.Manifest {
	t.Helper()
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "test.db"}},
	}
	enc, err := m.Encode()
	require.NoError(t, err)
	etag, err := b.Put(context.Background(), manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{ContentLength: int64(len(enc))})
	require.NoError(t, err)
	m.ETag = string(etag)
	return m
}

func TestTracker_BeginAppendDone_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	tr, err := NewTracker(dir, "kv.db")
	require.NoError(t, err)
	defer tr.Close()
	defer tr.Close()

	gen := TargetGen{IMaxDbID: 1, DBVersion: []DBVersionEntry{{DBID: 1, Version: 2}}}
	require.NoError(t, tr.Begin(context.Background(), "tx-1", "E0", gen, 7))
	require.NoError(t, tr.AppendBlock(context.Background(),
		BlockUpload{ID: "AABB", BlockIdx: 0, DBID: 1}))
	require.NoError(t, tr.MarkManifestPutStarted(context.Background()))
	require.NoError(t, tr.MarkManifestPutDone(context.Background(), "E1"))

	// File still on disk just before Done.
	loaded, err := Load(dir, "kv.db")
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.Equal(t, "tx-1", loaded.TxID)
	require.Equal(t, "E0", loaded.ContainerETag)
	require.Equal(t, "E1", loaded.ManifestPutETag)
	require.Equal(t, uint32(7), loaded.WALFrameAtCommit)
	require.True(t, loaded.ManifestPutStarted)
	require.Equal(t, 1, len(loaded.BlocksUploaded))

	require.NoError(t, tr.Done(context.Background()))
	loaded, err = Load(dir, "kv.db")
	require.NoError(t, err)
	require.Nil(t, loaded)
}

func TestTracker_RebaseRetainsUploadedBlocks(t *testing.T) {
	dir := t.TempDir()
	tr, err := NewTracker(dir, "kv.db")
	require.NoError(t, err)
	defer tr.Close()
	ctx := context.Background()
	gen := TargetGen{IMaxDbID: 1, DBVersion: []DBVersionEntry{{DBID: 1, Version: 1}}}
	require.NoError(t, tr.Begin(ctx, "tx", "E0", gen, 1))
	require.NoError(t, tr.AppendBlock(ctx, BlockUpload{ID: "AA", BlockIdx: 2, DBID: 1}))
	gen.DBVersion[0].Version = 2
	require.NoError(t, tr.Rebase(ctx, "tx", "E1", gen, 2))
	got := tr.State()
	require.Equal(t, "E1", got.ContainerETag)
	require.Equal(t, uint32(2), got.WALFrameAtCommit)
	require.Equal(t, []BlockUpload{{ID: "AA", BlockIdx: 2, DBID: 1}}, got.BlocksUploaded)
	require.False(t, got.ManifestPutStarted)
}

func TestTracker_DoneIdempotent(t *testing.T) {
	dir := t.TempDir()
	tr, _ := NewTracker(dir, "kv.db")
	defer tr.Close()
	require.NoError(t, tr.Done(context.Background()))
	require.NoError(t, tr.Done(context.Background()))
}

func TestTracker_OperationsBeforeBeginRejected(t *testing.T) {
	dir := t.TempDir()
	tr, _ := NewTracker(dir, "kv.db")
	defer tr.Close()
	require.Error(t, tr.AppendBlock(context.Background(), BlockUpload{}))
	require.Error(t, tr.AppendBlocks(context.Background(), []BlockUpload{{ID: "AA"}}))
	require.Error(t, tr.MarkManifestPutStarted(context.Background()))
	require.Error(t, tr.MarkManifestPutDone(context.Background(), "x"))
	gen := TargetGen{IMaxDbID: 1, DBVersion: []DBVersionEntry{{DBID: 1, Version: 1}}}
	require.NoError(t, tr.Begin(context.Background(), "tx", "E0", gen, 0))
	require.NoError(t, tr.AppendBlocks(context.Background(), nil))
}

func TestTracker_PersistAtomicity(t *testing.T) {
	dir := t.TempDir()
	tr, _ := NewTracker(dir, "kv.db")
	defer tr.Close()
	gen := TargetGen{IMaxDbID: 1, DBVersion: []DBVersionEntry{{DBID: 1, Version: 1}}}
	require.NoError(t, tr.Begin(context.Background(), "tx", "E0", gen, 0))

	// Confirm no .tmp leak after Begin.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		require.False(t, filepath.Ext(e.Name()) == ".tmp",
			"tmp file leaked: %s", e.Name())
	}
}

// reconcile path tests --------------------------------------------------

func TestReconcile_NoState(t *testing.T) {
	dir := t.TempDir()
	bdir := t.TempDir()
	b, _ := fsbk.New(bdir)
	emptyManifest(t, b)

	res, err := Reconcile(context.Background(), b, dir, "kv.db")
	require.NoError(t, err)
	require.Equal(t, OutcomeNoState, res.Outcome)
}

func TestReconcile_CaseA_ManifestPutETag_Matches(t *testing.T) {
	bdir := t.TempDir()
	b, _ := fsbk.New(bdir)
	m := emptyManifest(t, b)

	dir := t.TempDir()
	tr, _ := NewTracker(dir, "kv.db")
	defer tr.Close()
	gen := TargetGen{IMaxDbID: 1, DBVersion: []DBVersionEntry{{DBID: 1, Version: 1}}}
	require.NoError(t, tr.Begin(context.Background(), "tx", m.ETag, gen, 0))
	require.NoError(t, tr.MarkManifestPutStarted(context.Background()))
	// Pretend we got the new etag back: use the live manifest etag.
	require.NoError(t, tr.MarkManifestPutDone(context.Background(), m.ETag))

	res, err := Reconcile(context.Background(), b, dir, "kv.db")
	require.NoError(t, err)
	require.Equal(t, OutcomeCommitLanded, res.Outcome, "case A: etag matches recorded manifestPutETag")
}

func TestReconcile_CaseB_TargetGen_Matches(t *testing.T) {
	bdir := t.TempDir()
	b, _ := fsbk.New(bdir)
	m := emptyManifest(t, b)
	beginETag := m.ETag

	// Simulate someone (us) actually committing on the cloud: bump
	// version + re-upload, so the live manifest's etag no longer matches
	// our beginETag, but its (iMaxDbId, [version]) tuple matches our
	// targetGen.
	m.DBs[0].Version++
	enc, _ := m.Encode()
	newE, err := b.PutIfMatch(context.Background(), manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{}, backend.ETag(beginETag))
	require.NoError(t, err)
	m.ETag = string(newE)

	dir := t.TempDir()
	tr, _ := NewTracker(dir, "kv.db")
	defer tr.Close()
	gen := TargetGen{IMaxDbID: 1, DBVersion: []DBVersionEntry{{DBID: 1, Version: 2}}}
	require.NoError(t, tr.Begin(context.Background(), "tx", beginETag, gen, 0))
	require.NoError(t, tr.MarkManifestPutStarted(context.Background()))
	// crash before MarkManifestPutDone

	res, err := Reconcile(context.Background(), b, dir, "kv.db")
	require.NoError(t, err)
	require.Equal(t, OutcomeCommitLanded, res.Outcome,
		"case B: cloud generation matches targetGen even though etag differs")
}

func TestReconcile_CaseC_CleanupBlocks(t *testing.T) {
	bdir := t.TempDir()
	b, _ := fsbk.New(bdir)
	m := emptyManifest(t, b)

	// Stage a stray block (manifest does not reference it).
	stray := bytes.Repeat([]byte("X"), 4096)
	const strayID = "DEADBEEF" + "0011223344556677" // 24 bytes hex
	_, err := b.Put(context.Background(), strayID+".bcv",
		bytes.NewReader(stray), backend.PutOptions{})
	require.NoError(t, err)

	dir := t.TempDir()
	tr, _ := NewTracker(dir, "kv.db")
	defer tr.Close()
	gen := TargetGen{IMaxDbID: 1, DBVersion: []DBVersionEntry{{DBID: 1, Version: 2}}}
	require.NoError(t, tr.Begin(context.Background(), "tx", m.ETag, gen, 0))
	require.NoError(t, tr.AppendBlock(context.Background(), BlockUpload{
		ID: strayID, BlockIdx: 0, DBID: 1,
	}))
	// crash before MarkManifestPutStarted

	res, err := Reconcile(context.Background(), b, dir, "kv.db")
	require.NoError(t, err)
	require.Equal(t, OutcomeCommitAborted, res.Outcome)

	// Apply cleanup.
	require.NoError(t, CleanupStrayBlocks(context.Background(), b, res.State, res.CloudManifest))

	// stray block should be gone.
	_, err = b.Get(context.Background(), strayID+".bcv")
	require.ErrorIs(t, err, backend.ErrNotFound)
}

func TestReconcile_CaseUnknown_ManifestPutStarted_NoETag(t *testing.T) {
	bdir := t.TempDir()
	b, _ := fsbk.New(bdir)
	m := emptyManifest(t, b)

	dir := t.TempDir()
	tr, _ := NewTracker(dir, "kv.db")
	defer tr.Close()
	gen := TargetGen{IMaxDbID: 1, DBVersion: []DBVersionEntry{{DBID: 1, Version: 2}}}
	require.NoError(t, tr.Begin(context.Background(), "tx", m.ETag, gen, 0))
	require.NoError(t, tr.MarkManifestPutStarted(context.Background()))
	// crash exactly at PUT-in-flight

	res, err := Reconcile(context.Background(), b, dir, "kv.db")
	require.NoError(t, err)
	require.Equal(t, OutcomeUnknown, res.Outcome)
}

func TestReconcile_NoManifest_TreatsAsAborted(t *testing.T) {
	bdir := t.TempDir()
	b, _ := fsbk.New(bdir)

	dir := t.TempDir()
	tr, _ := NewTracker(dir, "kv.db")
	defer tr.Close()
	gen := TargetGen{IMaxDbID: 1, DBVersion: []DBVersionEntry{{DBID: 1, Version: 2}}}
	require.NoError(t, tr.Begin(context.Background(), "tx", "E0", gen, 0))

	res, err := Reconcile(context.Background(), b, dir, "kv.db")
	require.NoError(t, err)
	require.Equal(t, OutcomeCommitAborted, res.Outcome)
}

// §9.4 HEAD-based escalation: cloud now equals our target hash, even
// though etag and per-db version don't match (e.g. a no-op rebase or
// post-commit version skew that cases A/B miss). With
// TargetManifestHash recorded, Reconcile must classify as CommitLanded.
func TestReconcile_Section94_TargetHashMatches_CommitLanded(t *testing.T) {
	bdir := t.TempDir()
	b, _ := fsbk.New(bdir)
	m := emptyManifest(t, b)

	// Cloud commits exactly our target manifest, then our crash leaves
	// state with manifestPutStarted=true but no manifestPutETag.
	cloudM := *m
	cloudM.MaxDbID = 5 // arbitrary; the point is cloud != m.ContainerETag
	enc, _ := cloudM.Encode()
	_, err := b.PutIfMatch(context.Background(), manifest.ManifestFile,
		bytes.NewReader(enc), backend.PutOptions{}, backend.ETag(m.ETag))
	require.NoError(t, err)

	hash := sha256.Sum256(enc)
	dir := t.TempDir()
	tr, _ := NewTracker(dir, "kv.db")
	defer tr.Close()
	// targetGen deliberately mismatched so case B fails.
	gen := TargetGen{IMaxDbID: 99, DBVersion: nil}
	require.NoError(t, tr.Begin(context.Background(), "tx", m.ETag, gen, 0))
	require.NoError(t, tr.SetTargetManifestHash(context.Background(),
		hex.EncodeToString(hash[:])))
	require.NoError(t, tr.MarkManifestPutStarted(context.Background()))

	res, err := Reconcile(context.Background(), b, dir, "kv.db")
	require.NoError(t, err)
	require.Equal(t, OutcomeCommitLanded, res.Outcome,
		"§9.4: cloud bytes hash to recorded target → commit landed")
}

// §9.4 HEAD-based escalation: hash mismatch + manifestPutStarted=true
// stays Unknown so the caller knows escalation didn't resolve.
func TestReconcile_Section94_HashMismatch_StaysUnknown(t *testing.T) {
	bdir := t.TempDir()
	b, _ := fsbk.New(bdir)
	m := emptyManifest(t, b)

	dir := t.TempDir()
	tr, _ := NewTracker(dir, "kv.db")
	defer tr.Close()
	gen := TargetGen{IMaxDbID: 99, DBVersion: nil}
	require.NoError(t, tr.Begin(context.Background(), "tx", m.ETag, gen, 0))
	// Hash of something that doesn't match cloud.
	bogus := sha256.Sum256([]byte("not the manifest"))
	require.NoError(t, tr.SetTargetManifestHash(context.Background(),
		hex.EncodeToString(bogus[:])))
	require.NoError(t, tr.MarkManifestPutStarted(context.Background()))

	res, err := Reconcile(context.Background(), b, dir, "kv.db")
	require.NoError(t, err)
	require.Equal(t, OutcomeUnknown, res.Outcome)
}

// Sentinel for an unused package -- kept so future case-D explicit tests
// have a place to plug in.
var _ = errors.Is
var _ = io.EOF

func TestCleanupStrayBlocks_PreservesDelBlocks(t *testing.T) {
	ctx := context.Background()
	bdir := t.TempDir()
	b, err := fsbk.New(bdir)
	require.NoError(t, err)
	id := manifest.BlockID(bytes.Repeat([]byte{0xAB}, 24))
	_, err = b.Put(ctx, id.Filename(), bytes.NewReader([]byte("blk")), backend.PutOptions{})
	require.NoError(t, err)

	ref := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24,
		DelBlocks: []manifest.GCEntry{{BlockID: id, Time: 1000}},
	}
	st := &State{BlocksUploaded: []BlockUpload{{ID: id.String()}}}
	require.NoError(t, CleanupStrayBlocks(ctx, b, st, ref))
	obj, err := b.Get(ctx, id.Filename())
	require.NoError(t, err)
	require.NoError(t, obj.Body.Close())
}
