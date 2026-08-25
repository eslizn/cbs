package pager

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

// newWriteablePager creates a fresh WriteablePager backed by a tmp file
// (filled with zeros), plus its WAL. The main db file holds 4 pages of
// 4 KiB each so the tests have somewhere to read from.
func newWriteablePager(t *testing.T) (*WriteablePager, *wal.File, vfs.File, vfs.File) {
	t.Helper()
	dir := t.TempDir()
	v := osvfs.New(dir)
	ctx := context.Background()

	dbPath := filepath.Join(dir, "main.db")
	df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	page := make([]byte, 4096)
	for i := 0; i < 4; i++ {
		page[0] = byte('A' + i)
		_, err := df.WriteAt(ctx, page, int64(i)*4096)
		require.NoError(t, err)
	}
	require.NoError(t, df.Sync(ctx, vfs.SyncFull))

	walPath := filepath.Join(dir, "main.db-wal")
	wf, err := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	w, err := wal.Open(ctx, wf, 4096)
	require.NoError(t, err)

	p, err := NewWithWAL(df, 4096, 0, WriteOpts{WAL: w})
	require.NoError(t, err)
	return p, w, df, wf
}

func TestWriteablePager_ReadFallthroughToFile(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	got, err := p.ReadPage(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, byte('A'), got[0])
	got, err = p.ReadPage(context.Background(), 4)
	require.NoError(t, err)
	require.Equal(t, byte('D'), got[0])
}

func TestWriteablePager_BeginRead(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	tx, err := p.Begin(context.Background(), TxRead)
	require.NoError(t, err)
	got, err := tx.Page(context.Background(), 2)
	require.NoError(t, err)
	require.Equal(t, byte('B'), got[0])
	require.NoError(t, tx.Commit(context.Background()))
}

func TestWriteablePager_ReadTransactionKeepsWALSnapshot(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()
	write := func(value byte) {
		tx, err := p.Begin(ctx, TxWrite)
		require.NoError(t, err)
		page, err := tx.DirtyPage(ctx, 2)
		require.NoError(t, err)
		page[0] = value
		require.NoError(t, tx.Commit(ctx))
	}
	write(0xA1)

	readTx, err := p.Begin(ctx, TxRead)
	require.NoError(t, err)
	defer readTx.Rollback()
	before, err := readTx.AsReader().ReadPage(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, byte(0xA1), before[0])

	write(0xB2)
	stillBefore, err := readTx.AsReader().ReadPage(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, byte(0xA1), stillBefore[0])

	current, err := p.ReadPage(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, byte(0xB2), current[0])
}

func TestWriteablePager_WriteAndCommit(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()
	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	_, err = tx.AsReader().DataVersion(ctx)
	require.NoError(t, err)

	// Mutate page 2.
	dirty, err := tx.DirtyPage(ctx, 2)
	require.NoError(t, err)
	dirty[0] = 0xBB

	require.NoError(t, tx.Commit(ctx))

	// After commit ReadPage must return the new value (via WAL).
	got, err := p.ReadPage(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, byte(0xBB), got[0])

	// Other pages unaffected.
	got, err = p.ReadPage(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, byte('A'), got[0])

	require.Equal(t, uint32(1), w.MxFrame())
}

func TestWriteablePager_CommitDefragmentsDeletedBTreeCells(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()
	seed, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	raw, err := seed.DirtyPage(ctx, 2)
	require.NoError(t, err)
	clear(raw)
	pb, err := format.NewLeafPage(format.LeafTable, raw, 2)
	require.NoError(t, err)
	for _, rowID := range []int64{1, 2, 3} {
		cell := format.EncodeTableLeafCell(rowID, 32, make([]byte, 32), 0)
		require.NoError(t, pb.InsertLeafCell(int(pb.CellCount()), cell.Bytes))
	}
	require.NoError(t, seed.Commit(ctx))

	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	raw, err = tx.DirtyPage(ctx, 2)
	require.NoError(t, err)
	bt, err := format.DecodeBTreePage(raw, 2, 0)
	require.NoError(t, err)
	pb = format.LoadPageBuilder(bt, raw)
	require.NoError(t, pb.DeleteCell(1))
	marked, err := format.DecodeBTreePage(raw, 2, 0)
	require.NoError(t, err)
	require.NotZero(t, marked.FragmentedFree)
	require.NoError(t, tx.Commit(ctx))

	committed, err := p.ReadPage(ctx, 2)
	require.NoError(t, err)
	bt, err = format.DecodeBTreePage(committed, 2, 0)
	require.NoError(t, err)
	require.Zero(t, bt.FragmentedFree)
	require.Zero(t, bt.FirstFreeblock)
	require.Equal(t, uint16(2), bt.CellCount)
}

func TestWriteablePager_SnapshotUsesCapturedWALView(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()
	write := func(value byte) {
		tx, err := p.Begin(ctx, TxWrite)
		require.NoError(t, err)
		page, err := tx.DirtyPage(ctx, 2)
		require.NoError(t, err)
		page[0] = value
		require.NoError(t, tx.Commit(ctx))
	}
	write(0xA1)

	snapshot, err := p.Snapshot(ctx)
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	defer snapshot.Close(ctx)

	write(0xB2)

	got, err := snapshot.ReadPage(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, byte(0xA1), got[0])
	got, err = p.ReadPage(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, byte(0xB2), got[0])
}

func TestWriteablePager_DataVersionAndMaxPageCountDefaults(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()
	p.SetMaxPageCount(0)
	version, err := p.DataVersion(context.Background())
	require.NoError(t, err)
	require.GreaterOrEqual(t, version, int64(0))
}

func TestWriteablePager_DirectWriteDataVersion(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()
	hdr := &format.DBHeader{PageSize: 4096, WriteVersion: 1, ReadVersion: 1, SchemaFormat: 4, TextEncoding: format.UTF8}
	page := make([]byte, 4096)
	require.NoError(t, hdr.Encode(page[:format.HeaderSize]))
	_, err := df.WriteAt(context.Background(), page, 0)
	require.NoError(t, err)
	direct, err := NewWithWAL(df, 4096, 0, WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	version, err := direct.DataVersion(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(0), version)
	_, err = df.WriteAt(context.Background(), make([]byte, 4096), 0)
	require.NoError(t, err)
	direct.cache.del(1)
	_, err = direct.DataVersion(context.Background())
	require.Error(t, err)
}

func TestWriteablePager_DataVersionErrorPaths(t *testing.T) {
	p, _, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer df.Close()
	defer wf.Close()
	direct, err := NewWithWAL(df, 4096, 0, WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	require.NoError(t, direct.Close(context.Background()))
	_, err = direct.DataVersion(context.Background())
	require.Error(t, err)
	require.NoError(t, df.Close())
	_, err = direct.DataVersion(context.Background())
	require.Error(t, err)
}

func TestWriteablePager_Rollback(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()
	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	dirty, err := tx.DirtyPage(ctx, 2)
	require.NoError(t, err)
	dirty[0] = 0xBB
	require.NoError(t, tx.Rollback())

	// Original byte still visible.
	got, err := p.ReadPage(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, byte('B'), got[0])
	require.Equal(t, uint32(0), w.MxFrame())
}

func TestWriteablePager_Allocate(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()
	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)

	pgno, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(5), pgno)
	for i := range buf {
		buf[i] = 0xCC
	}
	require.NoError(t, tx.Commit(ctx))

	got, err := p.ReadPage(ctx, 5)
	require.NoError(t, err)
	require.Equal(t, byte(0xCC), got[0])
}

func TestWriteablePager_DirtyPageDeduplicated(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()
	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	a, _ := tx.DirtyPage(ctx, 1)
	b, _ := tx.DirtyPage(ctx, 1)
	require.Same(t, &a[0], &b[0], "DirtyPage of same pgno must alias the same buffer")

	a[0] = 0xEE
	require.NoError(t, tx.Commit(ctx))

	got, err := p.ReadPage(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, byte(0xEE), got[0])
}

func TestTxReaderReusesCleanAndDirtyPages(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()
	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	defer tx.Rollback()

	reader := tx.AsReader()
	first, err := reader.ReadPage(ctx, 2)
	require.NoError(t, err)
	second, err := reader.ReadPage(ctx, 2)
	require.NoError(t, err)
	require.Same(t, &first[0], &second[0], "write transaction should reuse clean reads")

	dirty, err := tx.DirtyPage(ctx, 2)
	require.NoError(t, err)
	fromReader, err := reader.ReadPage(ctx, 2)
	require.NoError(t, err)
	require.Same(t, &dirty[0], &fromReader[0], "internal reader should avoid copying dirty pages")

	fromPublic, err := tx.Page(ctx, 2)
	require.NoError(t, err)
	require.NotSame(t, &dirty[0], &fromPublic[0], "public Tx.Page must retain its defensive-copy contract")
}

func TestWriteablePager_WriterBusy(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()
	tx1, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	defer tx1.Rollback()

	_, err = p.Begin(ctx, TxWrite)
	require.ErrorIs(t, err, ErrWriterBusy)
}

func TestWriteablePager_NoWALRejectsWrite(t *testing.T) {
	dir := t.TempDir()
	v := osvfs.New(dir)
	ctx := context.Background()
	df, err := v.Open(ctx, filepath.Join(dir, "x.db"), vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	defer df.Close()

	p, err := NewWithWAL(df, 4096, 0, WriteOpts{}) // nil WAL
	require.NoError(t, err)
	_, err = p.Begin(ctx, TxWrite)
	require.ErrorIs(t, err, ErrNoWAL)
}

func TestWriteablePager_ReadAfterCommitFromOtherTx(t *testing.T) {
	// Reader sees committed bytes immediately after writer's Commit.
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()

	// Write tx commits.
	wtx, _ := p.Begin(ctx, TxWrite)
	d, _ := wtx.DirtyPage(ctx, 3)
	d[0] = 0xCC
	require.NoError(t, wtx.Commit(ctx))

	// Read tx sees the new bytes.
	rtx, _ := p.Begin(ctx, TxRead)
	defer rtx.Commit(ctx)
	got, err := rtx.Page(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, byte(0xCC), got[0])
}

func TestTxPageDoesNotExposeDirtyBuffer(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()
	ctx := context.Background()
	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	defer tx.Rollback()
	dirty, err := tx.DirtyPage(ctx, 2)
	require.NoError(t, err)
	dirty[0] = 0xA5
	view, err := tx.Page(ctx, 2)
	require.NoError(t, err)
	view[0] = 0x5A
	got, err := tx.Page(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, byte(0xA5), got[0])
}

func TestStatementSavepointRestoresDirtyPagesAndAllocations(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()
	ctx := context.Background()
	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)

	page, err := tx.DirtyPage(ctx, 1)
	require.NoError(t, err)
	page[0] = 'X' // outer-transaction change
	statement, err := tx.BeginStatement()
	require.NoError(t, err)
	page, err = tx.DirtyPage(ctx, 1)
	require.NoError(t, err)
	page[0] = 'Y'
	allocated, bytes, err := tx.Allocate(ctx)
	require.NoError(t, err)
	bytes[0] = 'Z'
	require.Equal(t, PageNo(5), allocated)

	require.NoError(t, tx.RollbackStatement(statement))
	page, err = tx.Page(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, byte('X'), page[0])
	_, err = tx.Page(ctx, 5)
	require.Error(t, err)
	require.NoError(t, tx.Commit(ctx))
	page, err = p.ReadPage(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, byte('X'), page[0])
	count, err := p.PageCount(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(4), count)
}

func TestStatementSavepointNestedNameShadowing(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()
	ctx := context.Background()
	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	defer tx.Rollback()

	require.NoError(t, tx.Savepoint("s"))
	page, _ := tx.DirtyPage(ctx, 2)
	page[0] = '1'
	require.NoError(t, tx.Savepoint("S"))
	// Savepoints snapshot lazily: re-fetch before mutating so the frame
	// captures the pre-write content (buffers must not be retained and
	// mutated across Savepoint calls).
	page, _ = tx.DirtyPage(ctx, 2)
	page[0] = '2'
	require.NoError(t, tx.RollbackTo("s"))
	page, _ = tx.Page(ctx, 2)
	require.Equal(t, byte('1'), page[0])
	require.NoError(t, tx.Release("s"))
	require.NoError(t, tx.RollbackTo("s"))
	page, _ = tx.Page(ctx, 2)
	require.Equal(t, byte('B'), page[0])
}

func TestWriteablePager_FreelistAllocateReuse(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()
	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)

	allocated := make([]PageNo, 3)
	for i := range allocated {
		pgno, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		allocated[i] = pgno
		buf[0] = byte(0xA0 + i)
	}
	require.Equal(t, []PageNo{5, 6, 7}, allocated)

	// Free the middle page: it becomes the first trunk of an empty
	// freelist and the header count rises to one.
	require.NoError(t, tx.Free(ctx, 6))
	require.Equal(t, uint32(6), tx.freelistTrunk)
	require.Equal(t, uint32(1), tx.freelistCount)

	// The next allocation pops the freed page instead of growing the file.
	pgno, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(6), pgno)
	buf[0] = 0xBF
	require.Equal(t, uint32(0), tx.freelistCount)

	// With the freelist empty again, allocation extends the file.
	pgno, _, err = tx.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(8), pgno)

	require.NoError(t, tx.Commit(ctx))

	// A fresh transaction observes the committed freelist state and pops
	// the same page after another Free in a later transaction.
	tx2, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	require.Equal(t, uint32(0), tx2.freelistCount)
	require.NoError(t, tx2.Free(ctx, 5))
	pgno, _, err = tx2.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(5), pgno)
	require.NoError(t, tx2.Commit(ctx))
}

func TestWriteablePager_FreelistTrunkOverflow(t *testing.T) {
	// A 512-byte page holds at most 120 leaf pointers per trunk
	// (usableSize/4 - 8), so 130 freed pages force a trunk rotation in
	// both the free and the pop direction.
	dir := t.TempDir()
	v := osvfs.New(dir)
	ctx := context.Background()

	dbPath := filepath.Join(dir, "small.db")
	df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	defer df.Close()
	page := make([]byte, 512)
	for i := 0; i < 4; i++ {
		_, err = df.WriteAt(ctx, page, int64(i)*512)
		require.NoError(t, err)
	}
	require.NoError(t, df.Sync(ctx, vfs.SyncFull))

	walPath := filepath.Join(dir, "small.db-wal")
	wf, err := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	defer wf.Close()
	w, err := wal.Open(ctx, wf, 512)
	require.NoError(t, err)
	defer w.Close()

	p, err := NewWithWAL(df, 512, 0, WriteOpts{WAL: w})
	require.NoError(t, err)
	defer p.Close(ctx)

	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	require.Equal(t, uint32(120), tx.maxFreelistTrunkLeaves())

	allocated := make([]PageNo, 0, 130)
	for i := 0; i < 130; i++ {
		pgno, _, err := tx.Allocate(ctx)
		require.NoError(t, err)
		allocated = append(allocated, pgno)
	}
	require.Equal(t, PageNo(134), allocated[len(allocated)-1])

	for _, pgno := range allocated {
		require.NoError(t, tx.Free(ctx, pgno))
	}
	require.Equal(t, uint32(130), tx.freelistCount)
	// Page 5 becomes the first trunk; page 126 fills beyond the leaf cap
	// and rotates in as the new first trunk.
	require.Equal(t, uint32(126), tx.freelistTrunk)

	// Popping returns every freed page exactly once and ends with an
	// empty freelist, including popping the trunk pages themselves.
	popped := make(map[PageNo]bool, 130)
	for i := 0; i < 130; i++ {
		pgno, ok, err := tx.popFreePage(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		require.False(t, popped[pgno], "page %d popped twice", pgno)
		popped[pgno] = true
	}
	require.Equal(t, 130, len(popped))
	for _, pgno := range allocated {
		require.True(t, popped[pgno], "page %d never popped", pgno)
	}
	require.Equal(t, uint32(0), tx.freelistCount)
	require.Equal(t, uint32(0), tx.freelistTrunk)
	require.NoError(t, tx.Commit(ctx))
}

func TestWriteablePager_SecureDeleteZeroesFreedPage(t *testing.T) {
	p, w, df, wf := newWriteablePager(t)
	defer p.Close(context.Background())
	defer w.Close()
	defer df.Close()
	defer wf.Close()

	ctx := context.Background()

	// Secure delete OFF: freed content stays readable on the freelist.
	tx, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	pgno, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(5), pgno)
	for i := range buf {
		buf[i] = 0xCD
	}
	require.NoError(t, tx.Free(ctx, pgno))
	require.Equal(t, byte(0xCD), buf[100], "without secure_delete the freed page keeps its content")
	require.NoError(t, tx.Commit(ctx))

	// Secure delete ON: freeing zeroes the page content immediately and
	// the zeroed page is what lands on disk after commit.
	p.SetSecureDelete(true)
	tx2, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	pgno, buf, err = tx2.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(5), pgno)
	for i := range buf {
		buf[i] = 0xCD
	}
	require.NoError(t, tx2.Free(ctx, pgno))
	require.Equal(t, byte(0x00), buf[100], "with secure_delete the freed page is zeroed")
	require.NoError(t, tx2.Commit(ctx))

	got, err := p.ReadPage(ctx, 5)
	require.NoError(t, err)
	require.Equal(t, byte(0x00), got[100], "zeroed page survives commit")

	// Turning it back off stops the zeroing.
	p.SetSecureDelete(false)
	tx3, err := p.Begin(ctx, TxWrite)
	require.NoError(t, err)
	pgno, buf, err = tx3.Allocate(ctx)
	require.NoError(t, err)
	require.Equal(t, PageNo(5), pgno)
	for i := range buf {
		buf[i] = 0xCD
	}
	require.NoError(t, tx3.Free(ctx, pgno))
	require.Equal(t, byte(0xCD), buf[100])
	require.NoError(t, tx3.Commit(ctx))
}
