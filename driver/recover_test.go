package driver_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
)

// TestRecover_StrayBlock_Cleaned: simulate a crashed commit that uploaded
// a block but did not write the manifest. Re-opening must clean the
// stray and remove the commit-state.json.
func TestRecover_StrayBlock_Cleaned(t *testing.T) {
	dir := t.TempDir()

	// Phase 1: build a healthy container with one INSERT, then close.
	dsn := cbsDSN(dir, "rwc", "app.db")
	db, _ := sql.Open("sqlite", dsn)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1)"))
	require.NoError(t, db.Close())

	// Phase 2: simulate a crash. Stage one stray block + a fake
	// commit-state.json that points at it. The state's targetGen
	// deliberately does NOT match the live manifest, so reconcile picks
	// case C/D and cleans the stray.
	bk, _ := fsbk.New(dir)
	stray := bytes.Repeat([]byte("S"), 4096)
	const strayID = "FACEFEED" + "1122334455667788" // 24 bytes hex
	_, err := bk.Put(ctx, strayID+".bcv", bytes.NewReader(stray), backend.PutOptions{})
	require.NoError(t, err)

	stateDir := filepath.Join(dir, ".cbs-state")
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	statePath := filepath.Join(stateDir, "app.db-commit-state.json")
	bogusState := map[string]any{
		"txId":          "tx-bogus",
		"containerETag": "etag-from-our-snapshot-that-no-longer-matches",
		"targetGen": map[string]any{
			"iMaxDbId": uint32(99),
			"dbVersion": []map[string]any{
				{"dbId": uint32(1), "version": uint32(99)},
			},
		},
		"walFrameAtBegin":    0,
		"walFrameAtCommit":   0,
		"blocksUploaded":     []map[string]any{{"id": strayID, "blockIdx": 0, "dbId": 1}},
		"manifestPutStarted": false,
		"manifestPutETag":    "",
	}
	stateBytes, _ := json.MarshalIndent(bogusState, "", "  ")
	require.NoError(t, os.WriteFile(statePath, stateBytes, 0o644))

	// Confirm both the stray and the state file exist before recovery.
	_, err = os.Stat(statePath)
	require.NoError(t, err)
	_, err = bk.Get(ctx, strayID+".bcv")
	require.NoError(t, err)

	// Phase 3: reopen. Recovery should run reconcile and:
	//  - clean the stray
	//  - delete the state file
	//  - leave the container otherwise intact (1 row of 't' still visible)
	db2, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.Equal(t, int64(1), countRows(t, db2, "SELECT a FROM t"))
	require.NoError(t, db2.Close())

	// State file is gone.
	_, err = os.Stat(statePath)
	require.True(t, os.IsNotExist(err), "commit-state.json should be removed; got err=%v", err)

	// Stray is gone.
	_, err = bk.Get(ctx, strayID+".bcv")
	require.Error(t, err, "stray block should have been cleaned up")
}

// TestRecover_CaseA_NoCleanup: state file points at the *live* manifest's
// etag (commit landed but tombstone not deleted). Recovery must keep the
// data and just delete the state file.
func TestRecover_CommitLanded_KeepsManifest(t *testing.T) {
	dir := t.TempDir()
	dsn := cbsDSN(dir, "rwc", "app.db")

	db, _ := sql.Open("sqlite", dsn)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1)"))
	require.NoError(t, db.Close())

	// Read the live manifest etag, then write a commit-state.json that
	// claims that exact etag was the post-commit one.
	bk, _ := fsbk.New(dir)
	obj, err := bk.Get(ctx, manifest.ManifestFile)
	require.NoError(t, err)
	manBytes, _ := io.ReadAll(obj.Body)
	obj.Body.Close()
	man, _ := manifest.Decode(manBytes)
	man.ETag = string(obj.ETag)

	stateDir := filepath.Join(dir, ".cbs-state")
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	statePath := filepath.Join(stateDir, "app.db-commit-state.json")

	caseA := map[string]any{
		"txId":               "tx-A",
		"containerETag":      "doesnt-matter",
		"targetGen":          map[string]any{"iMaxDbId": man.MaxDbID, "dbVersion": []any{}},
		"walFrameAtBegin":    0,
		"walFrameAtCommit":   0,
		"blocksUploaded":     []any{},
		"manifestPutStarted": true,
		"manifestPutETag":    string(obj.ETag), // case A: matches live etag
	}
	stateBytes, _ := json.MarshalIndent(caseA, "", "  ")
	require.NoError(t, os.WriteFile(statePath, stateBytes, 0o644))

	// Reopen + read.
	db2, _ := sql.Open("sqlite", dsn)
	require.Equal(t, int64(1), countRows(t, db2, "SELECT a FROM t"))
	require.NoError(t, db2.Close())

	// State file is gone.
	_, err = os.Stat(statePath)
	require.True(t, os.IsNotExist(err))
}
