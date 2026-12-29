package upload

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"testing"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/backend/fault"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/stretchr/testify/require"
)

func TestRebase_DeleteConflictBothDeletedTruncateAndDelBlocks(t *testing.T) {
	base := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24,
		MaxDbID: 1,
		DBs: []manifest.DB{{
			DbID: 1, Version: 1, Name: "app",
			BlocksOrig: []manifest.BlockID{idHex(1), idHex(2)},
		}},
		DelBlocks: []manifest.GCEntry{{BlockID: idHex(9), Time: 100}},
		ETag:      "E0",
	}

	// Row 6: local deletes DB while cloud modifies it -> ErrSnapshotConflict.
	localDel := cloneManifest(base)
	localDel.DBs[0].Deleted = true
	localDel.DBs[0].Version++
	cloudMod := cloneManifest(base)
	cloudMod.DBs[0].BlocksOrig[1] = idHex('C')
	cloudMod.DBs[0].Version++
	_, err := Rebase(base, localDel, cloudMod)
	require.ErrorIs(t, err, ErrSnapshotConflict)

	// Row 12: both sides tombstone same DB -> keeps cloud tombstone.
	cloudDel := cloneManifest(base)
	cloudDel.DBs[0].Deleted = true
	cloudDel.DBs[0].Version++
	cloudDel.ETag = "E2"
	out, err := Rebase(base, localDel, cloudDel)
	require.NoError(t, err)
	require.True(t, out.DBs[0].Deleted)

	// Truncate trailing block on one side while other modifies earlier block.
	localTrunc := cloneManifest(base)
	localTrunc.DBs[0].BlocksOrig = []manifest.BlockID{idHex(1)}
	localTrunc.DBs[0].Version++
	localTrunc.DelBlocks = append(localTrunc.DelBlocks, manifest.GCEntry{BlockID: idHex(2), Time: 200})
	cloudEdit0 := cloneManifest(base)
	cloudEdit0.DBs[0].BlocksOrig[0] = idHex('X')
	cloudEdit0.DBs[0].Version++
	out, err = Rebase(base, localTrunc, cloudEdit0)
	require.NoError(t, err)
	require.Equal(t, []manifest.BlockID{idHex('X')}, out.DBs[0].BlocksOrig)

	// Concurrent truncate (remove block 1) + grow (add block 2) -> interior nil conflict.
	cloudGrow := cloneManifest(base)
	cloudGrow.DBs[0].BlocksOrig = []manifest.BlockID{idHex(1), idHex(2), idHex(3)}
	cloudGrow.DBs[0].Version++
	_, err = Rebase(base, localTrunc, cloudGrow)
	require.ErrorIs(t, err, ErrSnapshotConflict)
}

func TestUploader_SleepBackoffCapAndBuildContentIndex(t *testing.T) {
	u := &Uploader{
		Retry: RetryConfig{
			BackoffBase: time.Millisecond,
			BackoffMax:  3 * time.Millisecond,
			rng:         rand.New(rand.NewSource(1)),
		},
	}
	require.NoError(t, u.sleepBackoff(context.Background(), 4))

	liveID := idHex(0xAA)
	delPendingID := idHex(0xBB)
	deletedDBID := idHex(0xCC)
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 2,
		DBs: []manifest.DB{
			{DbID: 1, Name: "live", BlocksOrig: []manifest.BlockID{liveID, delPendingID}},
			{DbID: 2, Name: "dead", Deleted: true, BlocksOrig: []manifest.BlockID{deletedDBID}},
		},
		DelBlocks: []manifest.GCEntry{{BlockID: delPendingID, Time: 10}},
	}
	idx := buildContentIndex(m)
	require.Contains(t, idx.byKey, liveID.String())
	require.NotContains(t, idx.byKey, delPendingID.String())
	require.NotContains(t, idx.byKey, deletedDBID.String())
}

func TestUploader_AppendRetiredBlocks(t *testing.T) {
	liveID := idHex(0x11)
	queuedID := idHex(0x22)
	retiredID := idHex(0x33)
	deadDBBlock := idHex(0x44)
	m := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 2,
		DBs: []manifest.DB{
			{DbID: 1, Name: "live", BlocksOrig: []manifest.BlockID{liveID}},
			{DbID: 2, Name: "dead", Deleted: true, BlocksOrig: []manifest.BlockID{deadDBBlock}},
		},
		DelBlocks: []manifest.GCEntry{{BlockID: queuedID, Time: 100}},
	}
	now := time.Unix(1_700_000_000, 0)
	appendRetiredBlocks(m, nil, now)
	require.Len(t, m.DelBlocks, 1)

	appendRetiredBlocks(m, []manifest.BlockID{nil, liveID, queuedID, retiredID, retiredID}, now)
	require.Len(t, m.DelBlocks, 2)
	require.Equal(t, retiredID, m.DelBlocks[1].BlockID)
	require.Equal(t, uint64(now.UnixMilli()), m.DelBlocks[1].Time)
}

func TestUploader_ZeroHolesTruncateZeroAndRebaseFilter(t *testing.T) {
	ctx := context.Background()
	b, err := fsbk.New(t.TempDir())
	require.NoError(t, err)

	m0 := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
	}
	raw0, err := m0.Encode()
	require.NoError(t, err)
	et0, err := b.Put(ctx, manifest.ManifestFile, bytes.NewReader(raw0), backend.PutOptions{})
	require.NoError(t, err)
	m0.ETag = string(et0)

	up := &Uploader{Backend: b}

	// 1. Negative block index rejected.
	_, err = up.Commit(ctx, &CommitInput{
		Manifest: m0, DBID: 1,
		Dirty: map[int64][]byte{-1: make([]byte, 4096)},
	})
	require.Error(t, err)

	// 2. Sparse write at block 2 (blocks 0 and 1 are nil holes -> zero block uploaded once and reused).
	b2 := bytes.Repeat([]byte{0x42}, 4096)
	out1, err := up.Commit(ctx, &CommitInput{
		Manifest: m0, DBID: 1,
		Dirty: map[int64][]byte{2: b2},
	})
	require.NoError(t, err)
	require.Len(t, out1.Manifest.DBs[0].BlocksOrig, 3)
	require.Equal(t, out1.Manifest.DBs[0].BlocksOrig[0], out1.Manifest.DBs[0].BlocksOrig[1])

	// 3. Zero-block upload error propagation when backend fails Put.
	failBk := fault.New(b)
	failBk.Inject(errors.New("put boom")).On("Put").AtCall(1).Add()
	_, err = (&Uploader{Backend: failBk}).Commit(ctx, &CommitInput{
		Manifest: m0, DBID: 1,
		LogicalBlockCount:    1,
		HasLogicalBlockCount: true,
	})
	require.Error(t, err)

	// 4. Dirty block upload error propagation.
	failBk2 := fault.New(b)
	failBk2.Inject(errors.New("dirty put boom")).On("Put").AtCall(1).Add()
	_, err = (&Uploader{Backend: failBk2}).Commit(ctx, &CommitInput{
		Manifest: m0, DBID: 1,
		Dirty: map[int64][]byte{0: bytes.Repeat([]byte{0x99}, 4096)},
	})
	require.Error(t, err)

	// 5. Explicit HasLogicalBlockCount=true, LogicalBlockCount=0 truncates to 0 blocks.
	outZero, err := up.Commit(ctx, &CommitInput{
		Manifest:             out1.Manifest,
		DBID:                 1,
		LogicalBlockCount:    0,
		HasLogicalBlockCount: true,
	})
	require.NoError(t, err)
	require.Empty(t, outZero.Manifest.DBs[0].BlocksOrig)

	// 6. Rebase strips DelBlocks entries that remain live on another DB.
	sharedID := idHex(0x77)
	baseM := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 2,
		DBs: []manifest.DB{
			{DbID: 1, Version: 1, Name: "d1", BlocksOrig: []manifest.BlockID{sharedID}},
			{DbID: 2, Version: 1, Name: "d2", BlocksOrig: []manifest.BlockID{idHex(0x88)}},
		},
	}
	localM := cloneManifest(baseM)
	localM.DBs[1].BlocksOrig[0] = sharedID
	localM.DBs[1].Version = 2
	cloudM := cloneManifest(baseM)
	cloudM.DBs[0].BlocksOrig = nil
	cloudM.DBs[0].Version = 2
	cloudM.DelBlocks = []manifest.GCEntry{{BlockID: sharedID, Time: 500}}
	reb, err := Rebase(baseM, localM, cloudM)
	require.NoError(t, err)
	require.Empty(t, reb.DelBlocks)
}
