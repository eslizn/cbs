package cachefile

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	_ "github.com/eslizn/cbs"
	"github.com/stretchr/testify/require"
)

func openReviewCacheDB(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?mode=rwc")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func TestCacheFile_ClosedGuardsAndRuntimeRollback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cf, err := Open(ctx, dir, 4096, openReviewCacheDB)
	require.NoError(t, err)

	mgr, err := NewManager(cf, 4096)
	require.NoError(t, err)

	// Populate slot 0 with block A, then release and overwrite slot 0 with block B
	// so old.meta.BlockID is evicted from m.byID.
	idA := []byte("0123456789abcdef")
	idB := []byte("fedcba9876543210")
	leaseA, err := mgr.Ensure(ctx, BlockMeta{Position: 0, BlockID: idA}, func(context.Context) ([]byte, error) {
		return []byte("aaa"), nil
	})
	require.NoError(t, err)
	leaseA.Release()

	leaseB, err := mgr.Ensure(ctx, BlockMeta{Position: 0, BlockID: idB}, func(context.Context) ([]byte, error) {
		return []byte("bbb"), nil
	})
	require.NoError(t, err)
	leaseB.Release()
	_, ok := mgr.Position(idA)
	require.False(t, ok)

	// Trigger rollbackReservation on PutBlockWithKey error (oversized payload > blockSize).
	_, err = mgr.Ensure(ctx, BlockMeta{Position: 0, BlockID: []byte("zzzzzzzzzzzzzzzz")}, func(context.Context) ([]byte, error) {
		return make([]byte, 5000), nil
	})
	require.Error(t, err)

	// Close underlying CacheFile -> trigger rollbackReservation on DeletePosition (secure)
	// and PutBlockWithKey (plaintext), plus all closed-file error guards.
	require.NoError(t, cf.Close())
	_, err = mgr.Ensure(ctx, BlockMeta{Position: 0, BlockID: []byte("plainblock123456")}, func(context.Context) ([]byte, error) {
		return []byte("plain"), nil
	})
	require.Error(t, err)
	_, err = mgr.EnsureSecure(ctx, BlockMeta{Position: 0, BlockID: []byte("secureblock12345")}, make([]byte, 16), func(context.Context) ([]byte, error) {
		return []byte("sec"), nil
	})
	require.Error(t, err)

	require.Error(t, cf.PutBlockWithKey(ctx, BlockMeta{Position: 0, BlockID: idA}, []byte("x"), nil, true))
	require.Error(t, cf.GetBlockWithKey(BlockMeta{Position: 0}, make([]byte, 4096), nil))
	require.Error(t, cf.DeletePosition(ctx, 0))
	require.Error(t, cf.PutContainer(ctx, ContainerMeta{Name: "c"}))
	_, err = cf.ListContainers(ctx)
	require.Error(t, err)
	require.Error(t, cf.DeleteContainer(ctx, "c"))
	_ = errors.New("")
}

func TestCacheFile_PruneDedupeAndContainerSecure(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cf, err := Open(ctx, dir, 4096, openReviewCacheDB)
	require.NoError(t, err)

	mgr, err := NewManager(cf, 3*4096)
	require.NoError(t, err)
	id1 := []byte("0000000000000001")
	id2 := []byte("0000000000000002")

	l1, err := mgr.Put(ctx, BlockMeta{Position: -1, BlockID: id1}, []byte("one"))
	require.NoError(t, err)
	// Duplicate Put with Position=-1 while resident deduplicates and returns existing slot.
	l1Dup, err := mgr.Put(ctx, BlockMeta{Position: -1, BlockID: id1}, []byte("one"))
	require.NoError(t, err)
	require.Equal(t, l1.Position(), l1Dup.Position())
	l1.Release()
	l1Dup.Release()

	l2, err := mgr.Put(ctx, BlockMeta{Position: -1, BlockID: id2}, []byte("two"))
	require.NoError(t, err)
	l2.Release()

	// Secure container metadata round-trip + DeleteContainer.
	require.NoError(t, cf.PutContainer(ctx, ContainerMeta{Name: "sec", Storage: "fs", Container: "c", Manifest: []byte("m"), Secure: true}))
	list, err := cf.ListContainers(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.True(t, list[0].Secure)
	require.NoError(t, cf.DeleteContainer(ctx, "sec"))

	// Reopen manager with shrunk maxSlots=1 -> prunes excess restored entries.
	mgrShrunk, err := NewManager(cf, 4096)
	require.NoError(t, err)
	slots, _, _ := mgrShrunk.Stats()
	require.Equal(t, 1, slots)

	// PutContainer error when container table is missing.
	_, err = cf.DB().ExecContext(ctx, "DROP TABLE container")
	require.NoError(t, err)
	require.Error(t, cf.PutContainer(ctx, ContainerMeta{Name: "fail"}))
	require.NoError(t, cf.Close())
}

func TestCacheFile_ConfigAndResizeBlockSize(t *testing.T) {
	ctx := context.Background()
	cf, err := Open(ctx, t.TempDir(), 4096, openTestDB)
	require.NoError(t, err)
	defer cf.Close()

	_, found, err := cf.ConfigInt(ctx, "blocksize")
	require.NoError(t, err)
	require.False(t, found)

	require.NoError(t, cf.SetConfigInt(ctx, "blocksize", 8192))
	got, found, err := cf.ConfigInt(ctx, "blocksize")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(8192), got)

	_, err = cf.DB().ExecContext(ctx, `INSERT INTO config(k,v) VALUES('bad','not-a-number')`)
	require.NoError(t, err)
	_, _, err = cf.ConfigInt(ctx, "bad")
	require.Error(t, err)

	mgr, err := NewManager(cf, 16384)
	require.NoError(t, err)
	require.True(t, mgr.Empty())
	mgr.ResizeBlockSize(8192)
	require.Equal(t, int64(2), mgr.maxSlots)
	mgr.ResizeBlockSize(32768)
	require.Equal(t, int64(1), mgr.maxSlots)

	_, err = cf.DB().ExecContext(ctx, `DROP TABLE config`)
	require.NoError(t, err)
	_, _, err = cf.ConfigInt(ctx, "blocksize")
	require.Error(t, err)

	require.NoError(t, cf.Close())
	_, _, err = cf.ConfigInt(ctx, "blocksize")
	require.Error(t, err)
}
