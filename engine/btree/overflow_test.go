package btree

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/pager"
)

func TestInserter_Overflow_8KiB(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &Inserter{Tx: tx, RootPage: 1, PageSize: insTestPageSize, Reserved: 0}

	bigPayload := make([]byte, 8*1024)
	for i := range bigPayload {
		bigPayload[i] = byte(i % 251)
	}
	require.NoError(t, in.Insert(ctx, 1, bigPayload))
	require.NoError(t, tx.Commit(ctx))

	cur := NewTableCursor(wp, 1)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	require.True(t, cur.Valid())
	require.Equal(t, int64(1), cur.RowID())
	require.True(t, bytes.Equal(bigPayload, cur.Payload()), "8 KiB blob round-trips through overflow chain")
}

func TestInserter_Overflow_64KiB(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &Inserter{Tx: tx, RootPage: 1, PageSize: insTestPageSize, Reserved: 0}

	bigPayload := make([]byte, 64*1024)
	for i := range bigPayload {
		bigPayload[i] = byte(i * 7)
	}
	require.NoError(t, in.Insert(ctx, 42, bigPayload))
	require.NoError(t, tx.Commit(ctx))

	cur := NewTableCursor(wp, 1)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	require.True(t, bytes.Equal(bigPayload, cur.Payload()))
}

func TestInserter_OverflowMixedWithSmallRows(t *testing.T) {
	wp, _, cleanup := newWriteTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	tx, _ := wp.Begin(ctx, pager.TxWrite)
	in := &Inserter{Tx: tx, RootPage: 1, PageSize: insTestPageSize, Reserved: 0}

	bigPayload := make([]byte, 16*1024)
	for i := range bigPayload {
		bigPayload[i] = 0xCC
	}
	require.NoError(t, in.Insert(ctx, 1, []byte("small1")))
	require.NoError(t, in.Insert(ctx, 2, bigPayload))
	require.NoError(t, in.Insert(ctx, 3, []byte("small3")))
	require.NoError(t, tx.Commit(ctx))

	cur := NewTableCursor(wp, 1)
	defer cur.Close()
	require.NoError(t, cur.First(ctx))
	got := []struct {
		id    int64
		bytes []byte
	}{}
	for cur.Valid() {
		got = append(got, struct {
			id    int64
			bytes []byte
		}{cur.RowID(), append([]byte(nil), cur.Payload()...)})
		require.NoError(t, cur.Next(ctx))
	}
	require.Len(t, got, 3)
	require.Equal(t, int64(1), got[0].id)
	require.Equal(t, []byte("small1"), got[0].bytes)
	require.Equal(t, int64(2), got[1].id)
	require.True(t, bytes.Equal(bigPayload, got[1].bytes))
	require.Equal(t, int64(3), got[2].id)
	require.Equal(t, []byte("small3"), got[2].bytes)
}
