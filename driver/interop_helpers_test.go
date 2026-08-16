package driver_test

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
)

// recoverFsContainerDB walks the fs-backed CBS container at dir and
// returns the contiguous bytes of the (only) database recorded in the
// manifest. The slice is trimmed to DBSizePages * PageSize so the result
// is byte-equivalent to what sqlite3_serialize() would produce on the
// upstream side.
//
// Test-only helper shared by interop / kv-shape tests; lives outside the
// production driver package to keep the dependency direction clean.
func recoverFsContainerDB(t *testing.T, dir string) []byte {
	t.Helper()
	bk, err := fsbk.New(dir)
	require.NoError(t, err)

	ctx := context.Background()
	obj, err := bk.Get(ctx, manifest.ManifestFile)
	require.NoError(t, err)
	manBytes, err := io.ReadAll(obj.Body)
	require.NoError(t, err)
	require.NoError(t, obj.Body.Close())
	man, err := manifest.Decode(manBytes)
	require.NoError(t, err)
	require.Greater(t, len(man.DBs), 0, "container has no db")

	// Pick the first non-deleted, non-empty db. (Tests use one db per
	// container, so this is unambiguous.)
	var picked *manifest.DB
	for i := range man.DBs {
		if !man.DBs[i].Deleted && len(man.DBs[i].BlocksOrig) > 0 {
			picked = &man.DBs[i]
			break
		}
	}
	require.NotNil(t, picked, "no live db in manifest")

	var raw []byte
	for _, id := range picked.BlocksOrig {
		o, err := bk.Get(ctx, id.Filename())
		require.NoError(t, err)
		b, err := io.ReadAll(o.Body)
		require.NoError(t, err)
		require.NoError(t, o.Body.Close())
		raw = append(raw, b...)
	}

	// Trim to DBSizePages × PageSize from the page-1 header.
	if len(raw) >= 32 {
		pageSize := uint32(raw[16])<<8 | uint32(raw[17])
		if pageSize == 1 {
			pageSize = 65536
		}
		dbSizePages := uint32(raw[28])<<24 | uint32(raw[29])<<16 |
			uint32(raw[30])<<8 | uint32(raw[31])
		logical := int64(pageSize) * int64(dbSizePages)
		if logical > 0 && int64(len(raw)) > logical {
			raw = raw[:logical]
		}
	}
	return raw
}
