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
