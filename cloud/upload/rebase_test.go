package upload

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/manifest"
)

// idHex makes a deterministic 24-byte BlockID from a label so test
// failures are easy to read.
func idHex(label byte) manifest.BlockID {
	out := make(manifest.BlockID, 24)
	for i := range out {
		out[i] = label
	}
	return out
}

func TestRebase_Row1_DisjointBlocksMerge(t *testing.T) {
	// Both sides touch db 1, but on different blockIdx -> rebase.
	m0 := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24,
		MaxDbID: 1,
		DBs: []manifest.DB{{
			DbID: 1, Version: 1, Name: "app",
			BlocksOrig: []manifest.BlockID{idHex(0), idHex(1), idHex(2)},
		}},
		ETag: "E0",
	}
	m1 := cloneManifest(m0) // local: change block #1 to 'A'
	m1.DBs[0].BlocksOrig[1] = idHex('A')
	m1.DBs[0].Version++

	mCloud := cloneManifest(m0) // cloud: change block #2 to 'B'
	mCloud.DBs[0].BlocksOrig[2] = idHex('B')
	mCloud.DBs[0].Version++
	mCloud.ETag = "E1"

	out, err := Rebase(m0, m1, mCloud)
	require.NoError(t, err)
	require.Equal(t, "E1", out.ETag, "rebased manifest must carry MCloud's ETag")
	require.Len(t, out.DBs, 1)
	merged := out.DBs[0].BlocksOrig
	require.Equal(t, idHex(0), merged[0])
	require.Equal(t, idHex('A'), merged[1], "kept our local change")
	require.Equal(t, idHex('B'), merged[2], "absorbed cloud change")
	require.Greater(t, out.DBs[0].Version, mCloud.DBs[0].Version,
		"rebased version must exceed cloud's")
}

func TestRebase_Row2_SameBlockHardConflict(t *testing.T) {
	m0 := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{
			DbID: 1, Version: 1, Name: "app",
			BlocksOrig: []manifest.BlockID{idHex(0), idHex(1)},
		}},
	}
	m1 := cloneManifest(m0)
	m1.DBs[0].BlocksOrig[1] = idHex('A')

	mCloud := cloneManifest(m0)
	mCloud.DBs[0].BlocksOrig[1] = idHex('B')
	mCloud.DBs[0].Version++

	_, err := Rebase(m0, m1, mCloud)
	require.True(t, errors.Is(err, ErrSnapshotConflict), "want ErrSnapshotConflict, got %v", err)
}

func TestRebase_Row8_SchemaPageDoubleWrite_HardConflict(t *testing.T) {
	m0 := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{
			DbID: 1, Version: 1, Name: "app",
			BlocksOrig: []manifest.BlockID{idHex(0), idHex(1)},
		}},
	}
	// Both sides change block #0 (page #1 -- schema/header).
	m1 := cloneManifest(m0)
	m1.DBs[0].BlocksOrig[0] = idHex('S')
	mCloud := cloneManifest(m0)
	mCloud.DBs[0].BlocksOrig[0] = idHex('T')
	mCloud.DBs[0].Version++

	_, err := Rebase(m0, m1, mCloud)
	require.ErrorIs(t, err, ErrSnapshotConflict)
}

func TestRebase_Row3_CloudAddedNewDB_KeepBoth(t *testing.T) {
	// Local touches db 1. Cloud added db 2 in the meantime.
	m0 := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{
			DbID: 1, Version: 1, Name: "app",
			BlocksOrig: []manifest.BlockID{idHex(0)},
		}},
	}
	m1 := cloneManifest(m0)
	m1.DBs[0].BlocksOrig[0] = idHex('A')
	m1.DBs[0].Version++

	mCloud := cloneManifest(m0)
	mCloud.MaxDbID = 2
	mCloud.DBs = append(mCloud.DBs, manifest.DB{
		DbID: 2, Version: 1, Name: "logs",
		BlocksOrig: []manifest.BlockID{idHex(9)},
	})
	mCloud.ETag = "E1"

	out, err := Rebase(m0, m1, mCloud)
	require.NoError(t, err)
	require.Len(t, out.DBs, 2)
	require.NotNil(t, out.FindDBByID(1))
	require.NotNil(t, out.FindDBByID(2))
	require.Equal(t, idHex('A'), out.FindDBByID(1).BlocksOrig[0])
}

func TestRebase_Row5_DBNameCollision_HardConflict(t *testing.T) {
	m0 := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
	}
	// Local creates "logs" as dbId 2.
	m1 := cloneManifest(m0)
	m1.MaxDbID = 2
	m1.DBs = append(m1.DBs, manifest.DB{DbID: 2, Version: 1, Name: "logs"})
	// Cloud also created "logs" but as dbId 3.
	mCloud := cloneManifest(m0)
	mCloud.MaxDbID = 3
	mCloud.DBs = append(mCloud.DBs, manifest.DB{DbID: 3, Version: 1, Name: "logs"})

	_, err := Rebase(m0, m1, mCloud)
	require.ErrorIs(t, err, ErrSnapshotConflict)
}

func TestRebase_Row9_DelBlocks_Union(t *testing.T) {
	delEarly := manifest.GCEntry{BlockID: idHex('X'), Time: 1000}
	delLate := manifest.GCEntry{BlockID: idHex('X'), Time: 5000}
	delOther := manifest.GCEntry{BlockID: idHex('Y'), Time: 200}

	m0 := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{
			DbID: 1, Version: 1, Name: "app",
			BlocksOrig: []manifest.BlockID{idHex(0)},
		}},
	}
	m1 := cloneManifest(m0)
	m1.DBs[0].BlocksOrig[0] = idHex('A')
	m1.DBs[0].Version++
	m1.DelBlocks = []manifest.GCEntry{delLate}

	mCloud := cloneManifest(m0)
	mCloud.DelBlocks = []manifest.GCEntry{delEarly, delOther}

	out, err := Rebase(m0, m1, mCloud)
	require.NoError(t, err)
	require.Len(t, out.DelBlocks, 2, "deduped by BlockID")
	for _, e := range out.DelBlocks {
		if e.BlockID.String() == idHex('X').String() {
			require.Equal(t, uint64(1000), e.Time, "smallest timestamp wins")
		}
	}
}

func TestRebase_Row10_FreshDBIDReassigned(t *testing.T) {
	// Local picked dbId 2 atop m0 (MaxDbID 1). Cloud also bumped MaxDbID
	// to 5 and created db 2 itself. We must reassign our db to dbId 6
	// (cloud.MaxDbID + 1).
	m0 := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}},
	}
	m1 := cloneManifest(m0)
	m1.MaxDbID = 2
	m1.DBs = append(m1.DBs, manifest.DB{DbID: 2, Version: 1, Name: "ours"})

	mCloud := cloneManifest(m0)
	mCloud.MaxDbID = 5
	mCloud.DBs = append(mCloud.DBs,
		manifest.DB{DbID: 2, Version: 1, Name: "remote2"},
		manifest.DB{DbID: 5, Version: 1, Name: "remote5"},
	)

	out, err := Rebase(m0, m1, mCloud)
	require.NoError(t, err)
	// "ours" must be present at some new dbId > 5.
	target := out.FindDBByName("ours")
	require.NotNil(t, target)
	require.Greater(t, target.DbID, uint32(5))
	require.GreaterOrEqual(t, out.MaxDbID, target.DbID)
}

func TestRebase_VersionDriftRejected(t *testing.T) {
	m0 := &manifest.Manifest{Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app"}}}
	m1 := cloneManifest(m0)
	mCloud := cloneManifest(m0)
	mCloud.Version = manifest.Version + 1

	_, err := Rebase(m0, m1, mCloud)
	require.ErrorIs(t, err, ErrSnapshotConflict)
}

func TestRebase_NoLocalChanges_NoOp(t *testing.T) {
	// Pathological but harmless: m1 == m0; rebase should still succeed
	// and yield an essentially clone-of-cloud result.
	m0 := &manifest.Manifest{Version: manifest.Version, BlockSize: 4096, NameBytes: 24, MaxDbID: 1,
		DBs: []manifest.DB{{
			DbID: 1, Version: 1, Name: "app",
			BlocksOrig: []manifest.BlockID{idHex(0)},
		}}, ETag: "E0",
	}
	m1 := cloneManifest(m0)
	mCloud := cloneManifest(m0)
	mCloud.DBs[0].BlocksOrig[0] = idHex('B')
	mCloud.DBs[0].Version++
	mCloud.ETag = "E1"

	out, err := Rebase(m0, m1, mCloud)
	require.NoError(t, err)
	require.Equal(t, "E1", out.ETag)
	require.Equal(t, idHex('B'), out.DBs[0].BlocksOrig[0])
}
