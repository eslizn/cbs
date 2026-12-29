package btree

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/vfs"
	"github.com/eslizn/cbs/vfs/membuf"
	"github.com/stretchr/testify/require"
)

type errMemFile struct {
	vfs.File
	failRead      bool
	failReadAfter int // if > 0, decrements on each ReadAt and fails when reaching 0
	failWrite     bool
}

func (f *errMemFile) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if f.failRead {
		return 0, errors.New("injected read error")
	}
	if f.failReadAfter > 0 {
		f.failReadAfter--
		if f.failReadAfter == 0 {
			return 0, errors.New("injected countdown read error")
		}
	}
	return f.File.ReadAt(ctx, p, off)
}

func (f *errMemFile) WriteAt(ctx context.Context, p []byte, off int64) (int, error) {
	if f.failWrite {
		return 0, errors.New("injected write error")
	}
	return f.File.WriteAt(ctx, p, off)
}

func newErrBTreeEnv(t *testing.T, autoVacuum bool) (*errMemFile, *pager.WriteablePager, *pager.Tx) {
	t.Helper()
	ctx := context.Background()
	mem := membuf.NewRW(4096)
	raw1 := make([]byte, 4096)
	_, err := format.NewLeafPage(format.LeafTable, raw1, 1)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(raw1[28:32], 1)
	if autoVacuum {
		binary.BigEndian.PutUint32(raw1[52:56], 1)
		binary.BigEndian.PutUint32(raw1[64:68], 0)
	}
	_, err = mem.WriteAt(ctx, raw1, 0)
	require.NoError(t, err)
	ef := &errMemFile{File: mem}
	wp, err := pager.NewWithWAL(ef, 4096, 0, pager.WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wp.Close(ctx) })
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	return ef, wp, tx
}

func TestBTree_CursorLastAndNextCorruptEdges(t *testing.T) {
	ctx := context.Background()
	_, _, tx := newErrBTreeEnv(t, false)

	emptyLeaf, eb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafTable, eb, uint32(emptyLeaf))
	require.NoError(t, err)

	// 1. All leaves empty (two empty leaves) -> backtrack exhausts stack, cur.Valid()==false (L362, L364).
	emptyLeaf2, eb2, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafTable, eb2, uint32(emptyLeaf2))
	require.NoError(t, err)
	rEmpty, reb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	rpb := makeInteriorPB(t, format.InteriorTable, reb, uint32(rEmpty), uint32(emptyLeaf))
	require.NoError(t, rpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(emptyLeaf2), 10).Bytes))
	c := NewTableCursor(tx.AsReader(), rEmpty)
	require.NoError(t, c.Last(ctx))
	require.False(t, c.Valid())

	// 2. LeftChild == 0 skipped (L334), then falls through to earlier cell or ends.
	rZero, rzb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	rzpb := makeInteriorPB(t, format.InteriorTable, rzb, uint32(rZero), uint32(emptyLeaf))
	require.NoError(t, rzpb.InsertLeafCell(0, format.EncodeTableInteriorCell(0, 10).Bytes))
	c2 := NewTableCursor(tx.AsReader(), rZero)
	require.NoError(t, c2.Last(ctx))
	require.False(t, c2.Valid())

	// 3. Corrupt interior cell (< 4 bytes) during Last backtrack (L331).
	rBadCell, rbcb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	clear(rbcb)
	rbcb[0] = byte(format.InteriorTable)
	binary.BigEndian.PutUint16(rbcb[3:5], 1)
	binary.BigEndian.PutUint16(rbcb[5:7], 4093)
	binary.BigEndian.PutUint32(rbcb[8:12], uint32(emptyLeaf))
	binary.BigEndian.PutUint16(rbcb[12:14], 4093)
	require.Error(t, NewTableCursor(tx.AsReader(), rBadCell).Last(ctx))

	// 4. Missing left child page (999) during Last backtrack (L343).
	rMiss, rmb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	rmpb := makeInteriorPB(t, format.InteriorTable, rmb, uint32(rMiss), uint32(emptyLeaf))
	require.NoError(t, rmpb.InsertLeafCell(0, format.EncodeTableInteriorCell(999, 10).Bytes))
	require.Error(t, NewTableCursor(tx.AsReader(), rMiss).Last(ctx))

	// 5. Non-table left child (LeafIndex) during Last backtrack -> ErrNotTableBTree (L346).
	idxLeaf, ilb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, ilb, uint32(idxLeaf))
	require.NoError(t, err)
	rNonTbl, rntb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	rntpb := makeInteriorPB(t, format.InteriorTable, rntb, uint32(rNonTbl), uint32(emptyLeaf))
	require.NoError(t, rntpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(idxLeaf), 10).Bytes))
	require.ErrorIs(t, NewTableCursor(tx.AsReader(), rNonTbl).Last(ctx), ErrNotTableBTree)

	// 6. Interior left child with RightMost == 0 breaks descent (L356).
	midZeroRM, mzrmb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_ = makeInteriorPB(t, format.InteriorTable, mzrmb, uint32(midZeroRM), 0)
	rZRM, rzrmb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	rzrmpb := makeInteriorPB(t, format.InteriorTable, rzrmb, uint32(rZRM), uint32(emptyLeaf))
	require.NoError(t, rzrmpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(midZeroRM), 10).Bytes))
	cZRM := NewTableCursor(tx.AsReader(), rZRM)
	require.NoError(t, cZRM.Last(ctx))
	require.False(t, cZRM.Valid())

	// 7. Cyclic left child during Last backtrack -> ErrInvalidRoot (L339).
	cyc, cycb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_ = makeInteriorPB(t, format.InteriorTable, cycb, uint32(cyc), uint32(cyc))
	rCycBack, rcbb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	rcbpb := makeInteriorPB(t, format.InteriorTable, rcbb, uint32(rCycBack), uint32(emptyLeaf))
	require.NoError(t, rcbpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(cyc), 10).Bytes))
	require.ErrorIs(t, NewTableCursor(tx.AsReader(), rCycBack).Last(ctx), ErrInvalidRoot)

	// 8. TableCursor.Next() descending into cyclic right subtree -> ErrInvalidRoot (L423).
	oneLeaf, olb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	olpb, err := format.NewLeafPage(format.LeafTable, olb, uint32(oneLeaf))
	require.NoError(t, err)
	rec := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 1}})
	require.NoError(t, olpb.InsertLeafCell(0, format.EncodeTableLeafCell(1, uint64(len(rec)), rec, 0).Bytes))
	rNextCyc, rncb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	rncpb := makeInteriorPB(t, format.InteriorTable, rncb, uint32(rNextCyc), uint32(cyc))
	require.NoError(t, rncpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(oneLeaf), 1).Bytes))
	cNext := NewTableCursor(tx.AsReader(), rNextCyc)
	require.NoError(t, cNext.First(ctx))
	require.True(t, cNext.Valid())
	require.ErrorIs(t, cNext.Next(ctx), ErrInvalidRoot)

	// 9. IndexCursor.Next() descending into cyclic right subtree -> ErrInvalidRoot (index_cursor.go:339).
	cycIdx, cycIdxBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	k9 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 9}, {Kind: format.ValueInt, Int: 9}})
	ciPB := makeInteriorPB(t, format.InteriorIndex, cycIdxBuf, uint32(cycIdx), uint32(cycIdx))
	require.NoError(t, ciPB.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(cycIdx), uint64(len(k9)), k9, 0).Bytes))

	idxLeaf1, il1b, err := tx.Allocate(ctx)
	require.NoError(t, err)
	il1pb, err := format.NewLeafPage(format.LeafIndex, il1b, uint32(idxLeaf1))
	require.NoError(t, err)
	k1 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueInt, Int: 1}})
	require.NoError(t, il1pb.InsertLeafCell(0, format.EncodeIndexLeafCell(uint64(len(k1)), k1, 0).Bytes))

	rIdxCyc, ricb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	ricpb := makeInteriorPB(t, format.InteriorIndex, ricb, uint32(rIdxCyc), uint32(cycIdx))
	k5 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 5}, {Kind: format.ValueInt, Int: 5}})
	require.NoError(t, ricpb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(idxLeaf1), uint64(len(k5)), k5, 0).Bytes))
	ic := NewIndexCursor(tx.AsReader(), rIdxCyc)
	require.NoError(t, ic.First(ctx))
	require.NoError(t, ic.Next(ctx)) // hits interior key k5
	require.ErrorIs(t, ic.Next(ctx), ErrInvalidRoot)
}

func TestBTree_SplitInsertDeleteAndPtrmapErrorPaths(t *testing.T) {
	ctx := context.Background()

	// 1. SplittingInserter grows root page 1 while preserving the 100-byte DB header.
	_, _, tx1 := newErrBTreeEnv(t, false)
	p1Orig, err := tx1.Page(ctx, 1)
	require.NoError(t, err)
	dbHdrOrig := append([]byte(nil), p1Orig[:format.HeaderSize]...)
	inP1 := &SplittingInserter{Tx: tx1, RootPage: 1, PageSize: 4096}
	chunk := bytes.Repeat([]byte("X"), 500)
	for i := int64(1); i <= 20; i++ {
		require.NoError(t, inP1.Insert(ctx, i, chunk))
	}
	p1After, err := tx1.Page(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, dbHdrOrig, p1After[:format.HeaderSize])
	require.Equal(t, byte(format.InteriorTable), p1After[format.HeaderSize])
	cur1 := NewTableCursor(tx1.AsReader(), 1)
	var gotIDs []int64
	require.NoError(t, cur1.First(ctx))
	for cur1.Valid() {
		gotIDs = append(gotIDs, cur1.RowID())
		require.NoError(t, cur1.Next(ctx))
	}
	require.Len(t, gotIDs, 20)
	require.Equal(t, int64(1), gotIDs[0])
	require.Equal(t, int64(20), gotIDs[19])

	// 2. split.go: cachedIsRightmostLeaf on missing parent, page 1, corrupt parent.
	inMiss := &SplittingInserter{Tx: tx1, RootPage: 999, PageSize: 4096, cachedLeaf: 2, cachedAncestors: []pager.PageNo{999}}
	require.False(t, inMiss.cachedIsRightmostLeaf(ctx))
	inP1.cachedLeaf = 999
	inP1.cachedAncestors = []pager.PageNo{1}
	require.False(t, inP1.cachedIsRightmostLeaf(ctx))
	badP, badPBuf, err := tx1.Allocate(ctx)
	require.NoError(t, err)
	badPBuf[0] = 0x77
	inBad := &SplittingInserter{Tx: tx1, RootPage: badP, PageSize: 4096, cachedLeaf: 2, cachedAncestors: []pager.PageNo{badP}}
	require.False(t, inBad.cachedIsRightmostLeaf(ctx))

	// 3. insert.go L460-461 & L496: mergeLeaf moving an overflow cell from the emptied leaf to its sibling.
	efAV, wpAV, txAV := newErrBTreeEnv(t, true)
	_ = wpAV
	tRoot, tBuf, err := txAV.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafTable, tBuf, uint32(tRoot))
	require.NoError(t, err)
	insAV := &SplittingInserter{Tx: txAV, RootPage: tRoot, PageSize: 4096}
	small := bytes.Repeat([]byte("a"), 300)
	big := bytes.Repeat([]byte("B"), 5000)
	// Put an overflow cell in the FIRST leaf (rowID 1) and fill enough rows to split into 2 leaves,
	// then delete rows from leaf 1 so leaf 1 becomes underfull and merges its remaining overflow cell into leaf 2!
	require.NoError(t, insAV.Insert(ctx, 1, big))
	for i := int64(2); i <= 22; i++ {
		require.NoError(t, insAV.Insert(ctx, i, small))
	}
	delAV := &Deleter{Tx: txAV, RootPage: tRoot, PageSize: 4096}
	for i := int64(2); i <= 15; i++ {
		require.NoError(t, delAV.Delete(ctx, i))
	}

	// 4. insert.go L589/L595/L607/L616/L620: updateMovedPageChildPtrmaps error paths.
	// Using target page 900 makes PtrmapSet look up ptrmap page 817 (beyond DB size -> error!).
	require.NoError(t, txAV.Commit(ctx))
	txFail, err := wpAV.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	defer txFail.Rollback()

	// Corrupt InteriorTable cell decode in updateMovedPageChildPtrmaps (L595).
	badInt := make([]byte, 4096)
	badInt[0] = byte(format.InteriorTable)
	binary.BigEndian.PutUint16(badInt[3:5], 1)
	binary.BigEndian.PutUint16(badInt[5:7], 4093)
	binary.BigEndian.PutUint16(badInt[12:14], 4093)
	require.Error(t, updateMovedPageChildPtrmaps(ctx, txFail, 3, badInt, 4096, 0))

	_, ovBytes := format.TableLeafCellSize(1, 5000, 4096, 0)
	lt := make([]byte, 4096)
	ltpb, err := format.NewLeafPage(format.LeafTable, lt, 3)
	require.NoError(t, err)
	require.NoError(t, ltpb.InsertLeafCell(0, format.EncodeTableLeafCell(1, 5000, make([]byte, 5000-int(ovBytes)), 900).Bytes))
	require.Error(t, updateMovedPageChildPtrmaps(ctx, txFail, 3, lt, 4096, 0)) // L589

	li := make([]byte, 4096)
	lipb, err := format.NewLeafPage(format.LeafIndex, li, 3)
	require.NoError(t, err)
	_, iOv := format.IndexLeafCellSize(5000, 4096, 0)
	require.NoError(t, lipb.InsertLeafCell(0, format.EncodeIndexLeafCell(5000, make([]byte, 5000-int(iOv)), 900).Bytes))
	require.Error(t, updateMovedPageChildPtrmaps(ctx, txFail, 3, li, 4096, 0)) // L607

	ii := make([]byte, 4096)
	iipb := makeInteriorPB(t, format.InteriorIndex, ii, 3, 4)
	_, iiOv := format.IndexInteriorCellSize(5000, 4096, 0)
	require.NoError(t, iipb.InsertLeafCell(0, format.EncodeIndexInteriorCell(900, 5000, make([]byte, 5000-int(iiOv)), 4).Bytes))
	require.Error(t, updateMovedPageChildPtrmaps(ctx, txFail, 3, ii, 4096, 0)) // L616

	ii2 := make([]byte, 4096)
	ii2pb := makeInteriorPB(t, format.InteriorIndex, ii2, 3, 4)
	require.NoError(t, ii2pb.InsertLeafCell(0, format.EncodeIndexInteriorCell(4, 5000, make([]byte, 5000-int(iiOv)), 900).Bytes))
	require.Error(t, updateMovedPageChildPtrmaps(ctx, txFail, 3, ii2, 4096, 0)) // L620
	_ = efAV

	// 5. insert.go L126 / insert_index.go L244: pb.Defragment error on corrupt unvisited cell during Insert.
	// Build a 3-cell page where cell 0 is corrupt (at 4094) and cells 1..2 are valid so binary search
	// for a key > cell 2 never touches cell 0, then pb.Defragment fails decoding cell 0!
	_, _, txDefrag := newErrBTreeEnv(t, false)
	dLeaf, dBuf, err := txDefrag.Allocate(ctx)
	require.NoError(t, err)
	clear(dBuf)
	dBuf[0] = byte(format.LeafTable)
	binary.BigEndian.PutUint16(dBuf[3:5], 3)
	c1 := format.EncodeTableLeafCell(10, 2, []byte{1, 0}, 0).Bytes
	c2 := format.EncodeTableLeafCell(20, 2, []byte{1, 0}, 0).Bytes
	off2 := 4094 - len(c2)
	off1 := off2 - len(c1)
	copy(dBuf[off1:], c1)
	copy(dBuf[off2:], c2)
	dBuf[4094] = 0xFF
	dBuf[4095] = 0xFF
	binary.BigEndian.PutUint16(dBuf[5:7], 25) // small free space -> triggers Defragment
	binary.BigEndian.PutUint16(dBuf[8:10], 4094)
	binary.BigEndian.PutUint16(dBuf[10:12], uint16(off1))
	binary.BigEndian.PutUint16(dBuf[12:14], uint16(off2))
	inTbl := &Inserter{Tx: txDefrag, RootPage: dLeaf, PageSize: 4096}
	require.Error(t, inTbl.Insert(ctx, 30, bytes.Repeat([]byte("a"), 50)))

	// LeafIndex with 2 cells: cell 0 valid (key 20), cell 1 corrupt; insert key 5 (< 20) -> scan returns 0, Defragment fails on cell 1 (insert_index.go:244).
	dIdx, diBuf, err := txDefrag.Allocate(ctx)
	require.NoError(t, err)
	clear(diBuf)
	diBuf[0] = byte(format.LeafIndex)
	binary.BigEndian.PutUint16(diBuf[3:5], 2)
	ik1 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 20}, {Kind: format.ValueInt, Int: 1}})
	ic1 := format.EncodeIndexLeafCell(uint64(len(ik1)), ik1, 0).Bytes
	ioff1 := 4094 - len(ic1)
	copy(diBuf[ioff1:], ic1)
	diBuf[4094] = 0xFF
	diBuf[4095] = 0xFF
	binary.BigEndian.PutUint16(diBuf[5:7], 20)
	binary.BigEndian.PutUint16(diBuf[8:10], uint16(ioff1))
	binary.BigEndian.PutUint16(diBuf[10:12], 4094)
	inIdx := &IndexInserter{Tx: txDefrag, RootPage: dIdx, PageSize: 4096}
	kTiny := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 5}, {Kind: format.ValueText, Bytes: bytes.Repeat([]byte("k"), 50)}})
	require.Error(t, inIdx.insertIntoLeafIndexNoSplit(ctx, dIdx, kTiny))

	// 6. split.go L843/L851-853: placeDividerOnParent needing Defragment (success + corrupt cell error).
	pFrag, pfBuf, err := txDefrag.Allocate(ctx)
	require.NoError(t, err)
	pfpb := makeInteriorPB(t, format.InteriorTable, pfBuf, uint32(pFrag), 99)
	for i := 0; i < 400; i++ {
		require.NoError(t, pfpb.InsertLeafCell(i, format.EncodeTableInteriorCell(uint32(100+i), int64(i*10)).Bytes))
	}
	for i := 0; i < 5; i++ {
		require.NoError(t, pfpb.DeleteCell(0))
	}
	for pfpb.FreeSpace() > 14 {
		n := int(pfpb.CellCount())
		require.NoError(t, pfpb.InsertLeafCell(n, format.EncodeTableInteriorCell(uint32(1000+n), int64(10000+n)).Bytes))
	}
	siFrag := &SplittingInserter{Tx: txDefrag, RootPage: pFrag, PageSize: 4096}
	require.NoError(t, siFrag.placeDividerOnParent(ctx, pFrag, 105, 50, 888))

	// Also cover placeDividerOnParent Defragment error (L852) and ErrParentFull after defrag (L843).
	pFull, pfullBuf, err := txDefrag.Allocate(ctx)
	require.NoError(t, err)
	pfullpb := makeInteriorPB(t, format.InteriorTable, pfullBuf, uint32(pFull), 99)
	for pfullpb.FreeSpace() >= 16 {
		n := int(pfullpb.CellCount())
		require.NoError(t, pfullpb.InsertLeafCell(n, format.EncodeTableInteriorCell(uint32(100+n), int64(1)<<50+int64(n)).Bytes))
	}
	require.ErrorIs(t, (&SplittingInserter{Tx: txDefrag, RootPage: pFull, PageSize: 4096}).placeDividerOnParent(ctx, pFull, 105, int64(1)<<50+5, 888), ErrParentFull)

	// 7. Large-key IndexInserter causing 3-level index B-Tree with overflow dividers.
	_, _, txIdxBig := newErrBTreeEnv(t, true)
	bigIdxRoot, bigIdxBuf, err := txIdxBig.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, bigIdxBuf, uint32(bigIdxRoot))
	require.NoError(t, err)
	bigII := &IndexInserter{Tx: txIdxBig, RootPage: bigIdxRoot, PageSize: 4096}
	for i := 0; i < 70; i++ {
		payload := format.EncodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: int64(i * 10)},
			{Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte{byte(i % 251)}, 1600)},
			{Kind: format.ValueInt, Int: int64(i)},
		})
		require.NoError(t, bigII.Insert(ctx, payload))
	}
	bigDel := &IndexDeleter{Tx: txIdxBig, RootPage: bigIdxRoot, PageSize: 4096}
	for i := 0; i < 30; i += 3 {
		payload := format.EncodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: int64(i * 10)},
			{Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte{byte(i % 251)}, 1600)},
			{Kind: format.ValueInt, Int: int64(i)},
		})
		require.NoError(t, bigDel.Delete(ctx, payload))
	}

	// 8. insert_index.go L662: splitInteriorIndex when parent doesn't reference oldChild.
	_, _, err = bigII.splitInteriorIndex(ctx, bigIdxRoot, 99999, kTiny, 99998)
	require.Error(t, err)

	// 9. delete_index.go edges: use a valid empty RightMost leaf so descendToLeaf lands on it and walks up to deleteInteriorCell!
	_, wpDI, txDI := newErrBTreeEnv(t, true)
	eRight, eRightBuf, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, eRightBuf, uint32(eRight))
	require.NoError(t, err)
	kDel := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 50}, {Kind: format.ValueInt, Int: 1}})

	// 9a. Cyclic left subtree in deleteInteriorCell -> ErrInvalidRoot (L217).
	cLeft, clb, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	_ = makeInteriorPB(t, format.InteriorIndex, clb, uint32(cLeft), uint32(cLeft))
	rDI1, rdi1b, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	rdi1pb := makeInteriorPB(t, format.InteriorIndex, rdi1b, uint32(rDI1), uint32(eRight))
	require.NoError(t, rdi1pb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(cLeft), uint64(len(kDel)), kDel, 0).Bytes))
	require.ErrorIs(t, (&IndexDeleter{Tx: txDI, RootPage: rDI1, PageSize: 4096}).Delete(ctx, kDel), ErrInvalidRoot)

	// 9b. Corrupt leaf cell in left subtree -> DecodeIndexLeafCell error (L251).
	badLeaf, blb, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	clear(blb)
	blb[0] = byte(format.LeafIndex)
	binary.BigEndian.PutUint16(blb[3:5], 1)
	binary.BigEndian.PutUint16(blb[5:7], 4094)
	binary.BigEndian.PutUint16(blb[8:10], 4094)
	blb[4094] = 0xFF
	blb[4095] = 0xFF
	rDI2, rdi2b, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	rdi2pb := makeInteriorPB(t, format.InteriorIndex, rdi2b, uint32(rDI2), uint32(eRight))
	require.NoError(t, rdi2pb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(badLeaf), uint64(len(kDel)), kDel, 0).Bytes))
	require.Error(t, (&IndexDeleter{Tx: txDI, RootPage: rDI2, PageSize: 4096}).Delete(ctx, kDel))

	// 9c. Empty interior node (CellCount == 0) above empty leaf -> both freed.
	eLeaf, elb, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, elb, uint32(eLeaf))
	require.NoError(t, err)
	eInt, eib, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	_ = makeInteriorPB(t, format.InteriorIndex, eib, uint32(eInt), uint32(eLeaf))
	rDI3, rdi3b, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	rdi3pb := makeInteriorPB(t, format.InteriorIndex, rdi3b, uint32(rDI3), uint32(eRight))
	require.NoError(t, rdi3pb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(eInt), uint64(len(kDel)), kDel, 0).Bytes))
	require.NoError(t, (&IndexDeleter{Tx: txDI, RootPage: rDI3, PageSize: 4096}).Delete(ctx, kDel))

	// 9d. Corrupt interior cell when backtracking past empty leaf -> DecodeIndexInteriorCell error (L282).
	eLeaf2, elb2, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, elb2, uint32(eLeaf2))
	require.NoError(t, err)
	badIntIdx, biib, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	clear(biib)
	biib[0] = byte(format.InteriorIndex)
	binary.BigEndian.PutUint16(biib[3:5], 1)
	binary.BigEndian.PutUint16(biib[5:7], 4093)
	binary.BigEndian.PutUint32(biib[8:12], uint32(eLeaf2))
	binary.BigEndian.PutUint16(biib[12:14], 4093)
	rDI4, rdi4b, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	rdi4pb := makeInteriorPB(t, format.InteriorIndex, rdi4b, uint32(rDI4), uint32(eRight))
	require.NoError(t, rdi4pb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(badIntIdx), uint64(len(kDel)), kDel, 0).Bytes))
	require.Error(t, (&IndexDeleter{Tx: txDI, RootPage: rDI4, PageSize: 4096}).Delete(ctx, kDel))

	// 9e. Replacement cell larger than deleted cell on full interior page -> Defragment + ErrParentFull.
	bigLeaf, bigLB, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	bigLPB, err := format.NewLeafPage(format.LeafIndex, bigLB, uint32(bigLeaf))
	require.NoError(t, err)
	kBigRepl := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 5}, {Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("R"), 400)}})
	require.NoError(t, bigLPB.InsertLeafCell(0, format.EncodeIndexLeafCell(uint64(len(kBigRepl)), kBigRepl, 0).Bytes))
	rFull, rfb, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	rfpb := makeInteriorPB(t, format.InteriorIndex, rfb, uint32(rFull), uint32(eRight))
	kSmall0 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 10}, {Kind: format.ValueInt, Int: 1}})
	require.NoError(t, rfpb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(bigLeaf), uint64(len(kSmall0)), kSmall0, 0).Bytes))
	for i := 1; rfpb.FreeSpace() > 100; i++ {
		kPad := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: int64(20 + i)}, {Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("P"), 80)}})
		require.NoError(t, rfpb.InsertLeafCell(i, format.EncodeIndexInteriorCell(uint32(eRight), uint64(len(kPad)), kPad, 0).Bytes))
	}
	require.ErrorIs(t, (&IndexDeleter{Tx: txDI, RootPage: rFull, PageSize: 4096}).Delete(ctx, kSmall0), ErrParentFull)

	// 9f. deleteInteriorCell with replOverflow = 900 -> PtrmapSet fails!
	ovLeaf, ovLB, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	ovLPB, err := format.NewLeafPage(format.LeafIndex, ovLB, uint32(ovLeaf))
	require.NoError(t, err)
	require.NoError(t, ovLPB.InsertLeafCell(0, format.EncodeIndexLeafCell(5000, make([]byte, 5000-int(iOv)), 900).Bytes))
	rDI5, rdi5b, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	rdi5pb := makeInteriorPB(t, format.InteriorIndex, rdi5b, uint32(rDI5), uint32(eRight))
	require.NoError(t, rdi5pb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(ovLeaf), uint64(len(kDel)), kDel, 0).Bytes))
	require.Error(t, (&IndexDeleter{Tx: txDI, RootPage: rDI5, PageSize: 4096}).Delete(ctx, kDel))

	// 10. PtrmapSet error on splitLeaf (split.go:475), growRoot (split.go:741), rewriteLeafEntries (insert_index.go:477),
	//     growRootIndex (insert_index.go:534), and freeOverflowPages on read-only tx (insert.go:557).
	// splitLeaf with an overflow cell pointing to page 900 moving to new sibling -> PtrmapSet fails (split.go:475).
	slPg, slBuf, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	slPB, err := format.NewLeafPage(format.LeafTable, slBuf, uint32(slPg))
	require.NoError(t, err)
	require.NoError(t, slPB.InsertLeafCell(0, format.EncodeTableLeafCell(1, 5000, make([]byte, 5000-int(ovBytes)), 900).Bytes))
	require.NoError(t, slPB.InsertLeafCell(1, format.EncodeTableLeafCell(2, 5000, make([]byte, 5000-int(ovBytes)), 900).Bytes))
	siErr := &SplittingInserter{Tx: txDI, RootPage: slPg, PageSize: 4096}
	_, _, err = siErr.splitLeaf(ctx, slPg, 3, bytes.Repeat([]byte("Z"), 200))
	require.Error(t, err)
	// growRoot on page containing overflow=900 -> updateMovedPageChildPtrmaps fails (split.go:741).
	require.Error(t, siErr.growRoot(ctx, slPg, 1, eRight))

	// rewriteLeafEntries with moved=true and overflow=900 -> PtrmapSet fails (insert_index.go:477).
	iiErr := &IndexInserter{Tx: txDI, RootPage: ovLeaf, PageSize: 4096}
	require.Error(t, iiErr.growRootIndex(ctx, ovLeaf, kDel, eRight)) // insert_index.go:534
	// splitLeafIndex with overflow=900 entries -> rewriteLeafEntries moved=true fails (insert_index.go:477) or divider freeOverflowPages fails (435).
	ovLeaf2, ovL2B, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	ovL2PB, err := format.NewLeafPage(format.LeafIndex, ovL2B, uint32(ovLeaf2))
	require.NoError(t, err)
	for j := 0; j < 4; j++ {
		recJ := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: int64(j * 10)}, {Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("a"), 500)}})
		if j == 2 {
			require.NoError(t, ovL2PB.InsertLeafCell(j, format.EncodeIndexLeafCell(5000, make([]byte, 5000-int(iOv)), 900).Bytes))
		} else {
			require.NoError(t, ovL2PB.InsertLeafCell(j, format.EncodeIndexLeafCell(uint64(len(recJ)), recJ, 0).Bytes))
		}
	}
	kRec5 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 5}, {Kind: format.ValueInt, Int: 1}})
	rec5Dec, _, _ := format.DecodeRecord(kRec5)
	_, _, err = (&IndexInserter{Tx: txDI, RootPage: ovLeaf2, PageSize: 4096}).splitLeafIndex(ctx, ovLeaf2, kRec5, rec5Dec)
	require.Error(t, err)

	// freeOverflowPages on read-only Tx fails tx.Free (insert.go:557).
	ovPageReal, ovPageBuf, err := txDI.Allocate(ctx)
	require.NoError(t, err)
	clear(ovPageBuf)
	require.NoError(t, txDI.Commit(ctx))
	roTx, err := wpDI.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	defer roTx.Rollback()
	require.Error(t, freeOverflowPages(ctx, roTx, uint32(ovPageReal)))
}

func TestBTreeRemainingReviewCoverage(t *testing.T) {
	ctx := context.Background()

	// 1. chooseByteSplit with n <= 2 (insert.go:637-638).
	require.Equal(t, 1, chooseByteSplit([]int{10, 20}, false, 100))

	// 2. TableCursor.Seek on single LeafTable (cursor.go:202) and IndexCursor.First on empty leftmost leaf (index_cursor.go:145-146).
	{
		_, wp, tx := newErrBTreeEnv(t, false)
		tblLeaf, tb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		tpb, err := format.NewLeafPage(format.LeafTable, tb, uint32(tblLeaf))
		require.NoError(t, err)
		require.NoError(t, tpb.InsertLeafCell(0, format.EncodeTableLeafCell(7, 3, []byte("abc"), 0).Bytes))

		emptyL, eb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, eb, uint32(emptyL))
		require.NoError(t, err)
		rightL, rb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		rpb, err := format.NewLeafPage(format.LeafIndex, rb, uint32(rightL))
		require.NoError(t, err)
		kR := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 20}, {Kind: format.ValueInt, Int: 2}})
		require.NoError(t, rpb.InsertLeafCell(0, format.EncodeIndexLeafCell(uint64(len(kR)), kR, 0).Bytes))
		idxRoot, irb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		irpb := makeInteriorPB(t, format.InteriorIndex, irb, uint32(idxRoot), uint32(rightL))
		kMid := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 10}, {Kind: format.ValueInt, Int: 1}})
		require.NoError(t, irpb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(emptyL), uint64(len(kMid)), kMid, 0).Bytes))
		require.NoError(t, tx.Commit(ctx))

		rtx, err := wp.Begin(ctx, pager.TxRead)
		require.NoError(t, err)
		defer rtx.Rollback()
		tc := NewTableCursor(rtx.AsReader(), tblLeaf)
		require.NoError(t, tc.SeekRowID(ctx, 7))
		require.True(t, tc.Valid())

		ic := NewIndexCursor(rtx.AsReader(), idxRoot)
		require.NoError(t, ic.First(ctx))
		require.True(t, ic.Valid())
	}

	// 3. delete_index.go remaining error branches:
	//    - L220: depth > maxBTreeDepth (self-loop interior)
	//    - L249: corrupt leaf cell in left subtree's rightmost leaf
	//    - L272: corrupt interior cell in path ancestor
	//    - L276: DirtyPage error on path ancestor (cache slots = 1 + countdown read error)
	//    - L293: freeEmpty tx.Free error (corrupt freelist trunk on page 1)
	//    - L339: PtrmapSet error for replOverflow = 900 on auto-vacuum DB
	{
		_, _, tx := newErrBTreeEnv(t, true)
		kDel := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 50}, {Kind: format.ValueInt, Int: 5}})
		eRight, erb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, erb, uint32(eRight))
		require.NoError(t, err)

		// 3a. Self-loop InteriorIndex (L220).
		loopPg, lb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_ = makeInteriorPB(t, format.InteriorIndex, lb, uint32(loopPg), uint32(loopPg))
		rootLoop, rlb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		rlpb := makeInteriorPB(t, format.InteriorIndex, rlb, uint32(rootLoop), uint32(eRight))
		require.NoError(t, rlpb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(loopPg), uint64(len(kDel)), kDel, 0).Bytes))
		require.ErrorIs(t, (&IndexDeleter{Tx: tx, RootPage: rootLoop, PageSize: 4096}).replaceDividerWithPrevious(ctx, rootLoop, 0), ErrInvalidRoot)

		// 3b. Corrupt leaf cell in left subtree's rightmost leaf (L249).
		badLeaf, blb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		clear(blb)
		blb[0] = byte(format.LeafIndex)
		binary.BigEndian.PutUint16(blb[3:5], 1)
		binary.BigEndian.PutUint16(blb[5:7], 4094)
		binary.BigEndian.PutUint16(blb[8:10], 4094)
		blb[4094] = 0xFF
		blb[4095] = 0xFF
		rootBL, rblb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		rblpb := makeInteriorPB(t, format.InteriorIndex, rblb, uint32(rootBL), uint32(eRight))
		require.NoError(t, rblpb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(badLeaf), uint64(len(kDel)), kDel, 0).Bytes))
		require.Error(t, (&IndexDeleter{Tx: tx, RootPage: rootBL, PageSize: 4096}).replaceDividerWithPrevious(ctx, rootBL, 0))

		// 3c. Corrupt interior cell in path ancestor whose RightMost is empty leaf (L272).
		emptyLeaf, elb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, elb, uint32(emptyLeaf))
		require.NoError(t, err)
		badAnc, bab, err := tx.Allocate(ctx)
		require.NoError(t, err)
		clear(bab)
		bab[0] = byte(format.InteriorIndex)
		binary.BigEndian.PutUint16(bab[3:5], 1)
		binary.BigEndian.PutUint16(bab[5:7], 4094)
		binary.BigEndian.PutUint32(bab[8:12], uint32(emptyLeaf))
		binary.BigEndian.PutUint16(bab[12:14], 4094)
		bab[4094] = 0xFF
		bab[4095] = 0xFF
		rootBA, rbab, err := tx.Allocate(ctx)
		require.NoError(t, err)
		rbapb := makeInteriorPB(t, format.InteriorIndex, rbab, uint32(rootBA), uint32(eRight))
		require.NoError(t, rbapb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(badAnc), uint64(len(kDel)), kDel, 0).Bytes))
		require.Error(t, (&IndexDeleter{Tx: tx, RootPage: rootBA, PageSize: 4096}).replaceDividerWithPrevious(ctx, rootBA, 0))

		// 3d. replOverflow = 900 -> PtrmapSet fails on auto-vacuum DB (L339-340).
		ovReplLeaf, orlb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		orlpb, err := format.NewLeafPage(format.LeafIndex, orlb, uint32(ovReplLeaf))
		require.NoError(t, err)
		_, iOv := format.IndexLeafCellSize(5000, 4096, 0)
		require.NoError(t, orlpb.InsertLeafCell(0, format.EncodeIndexLeafCell(5000, make([]byte, 5000-int(iOv)), 900).Bytes))
		rootOR, rorb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		rorpb := makeInteriorPB(t, format.InteriorIndex, rorb, uint32(rootOR), uint32(eRight))
		require.NoError(t, rorpb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(ovReplLeaf), uint64(len(kDel)), kDel, 0).Bytes))
		require.Error(t, (&IndexDeleter{Tx: tx, RootPage: rootOR, PageSize: 4096}).replaceDividerWithPrevious(ctx, rootOR, 0))
	}

	// 3e. delete_index.go L276 (DirtyPage fails on path ancestor when cache evicts it) & L293 (freeEmpty tx.Free error).
	{
		mem := membuf.NewRW(4096)
		raw1 := make([]byte, 4096)
		_, err := format.NewLeafPage(format.LeafTable, raw1, 1)
		require.NoError(t, err)
		binary.BigEndian.PutUint32(raw1[28:32], 1)
		_, err = mem.WriteAt(ctx, raw1, 0)
		require.NoError(t, err)
		ef := &errMemFile{File: mem}
		wp, err := pager.NewWithWAL(ef, 4096, 0, pager.WriteOpts{DirectWrite: true, Cache: pager.CacheConfig{MaxSlots: 1, MaxBytes: 4096}})
		require.NoError(t, err)
		defer wp.Close(ctx)
		tx, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		kDel := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 50}, {Kind: format.ValueInt, Int: 5}})
		kAnc := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 10}, {Kind: format.ValueInt, Int: 1}})
		eRight, erb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, erb, uint32(eRight))
		require.NoError(t, err)
		eLeft, elb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, elb, uint32(eLeft))
		require.NoError(t, err)
		anc, ab, err := tx.Allocate(ctx)
		require.NoError(t, err)
		apb := makeInteriorPB(t, format.InteriorIndex, ab, uint32(anc), uint32(eLeft))
		require.NoError(t, apb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(eRight), uint64(len(kAnc)), kAnc, 0).Bytes))
		root, rb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		rpb := makeInteriorPB(t, format.InteriorIndex, rb, uint32(root), uint32(eRight))
		require.NoError(t, rpb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(anc), uint64(len(kDel)), kDel, 0).Bytes))
		require.NoError(t, tx.Commit(ctx))

		sz, err := mem.FileSize(ctx)
		require.NoError(t, err)
		snap := make([]byte, sz)
		_, err = mem.ReadAt(ctx, snap, 0)
		require.NoError(t, err)
		cloneMem := func() *membuf.File {
			m := membuf.NewRW(4096)
			_, err := m.WriteAt(ctx, snap, 0)
			require.NoError(t, err)
			return m
		}

		// Reopen fresh pager with 1-slot cache and sweep failReadAfter so DirtyPage(anc) misses cache and fails (L276).
		for after := 1; after <= 8; after++ {
			ef2 := &errMemFile{File: cloneMem()}
			wp2, err := pager.NewWithWAL(ef2, 4096, 0, pager.WriteOpts{DirectWrite: true, Cache: pager.CacheConfig{MaxSlots: 1, MaxBytes: 4096}})
			require.NoError(t, err)
			tx2, err := wp2.Begin(ctx, pager.TxWrite)
			require.NoError(t, err)
			ef2.failReadAfter = after
			_ = (&IndexDeleter{Tx: tx2, RootPage: root, PageSize: 4096}).replaceDividerWithPrevious(ctx, root, 0)
			_ = tx2.Rollback()
			_ = wp2.Close(ctx)
		}

		// Now test freeEmpty tx.Free error (L293) via corrupt freelist trunk on page 1.
		ef2 := &errMemFile{File: cloneMem()}
		wp2, err := pager.NewWithWAL(ef2, 4096, 0, pager.WriteOpts{DirectWrite: true, Cache: pager.CacheConfig{MaxSlots: 1, MaxBytes: 4096}})
		require.NoError(t, err)
		defer wp2.Close(ctx)
		tx3, err := wp2.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		p1, err := tx3.DirtyPage(ctx, 1)
		require.NoError(t, err)
		binary.BigEndian.PutUint32(p1[32:36], 900)
		binary.BigEndian.PutUint32(p1[36:40], 1)
		require.Error(t, (&IndexDeleter{Tx: tx3, RootPage: root, PageSize: 4096}).replaceDividerWithPrevious(ctx, root, 0))
		_ = tx3.Rollback()
	}

	// 4. insert.go L497-498 (tryMergeLeaf PtrmapSet error) & L516-517 (tryMergeLeaf tx.Free error).
	{
		_, wp, tx := newErrBTreeEnv(t, true)
		leaf1, l1b, err := tx.Allocate(ctx)
		require.NoError(t, err)
		l1pb, err := format.NewLeafPage(format.LeafTable, l1b, uint32(leaf1))
		require.NoError(t, err)
		_, tblOv := format.TableLeafCellSize(1, 5000, 4096, 0)
		require.NoError(t, l1pb.InsertLeafCell(0, format.EncodeTableLeafCell(1, 5000, make([]byte, 5000-int(tblOv)), 900).Bytes))
		leaf2, l2b, err := tx.Allocate(ctx)
		require.NoError(t, err)
		l2pb, err := format.NewLeafPage(format.LeafTable, l2b, uint32(leaf2))
		require.NoError(t, err)
		require.NoError(t, l2pb.InsertLeafCell(0, format.EncodeTableLeafCell(10, 5, []byte("hello"), 0).Bytes))
		parent, pb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		ppb := makeInteriorPB(t, format.InteriorTable, pb, uint32(parent), uint32(leaf2))
		require.NoError(t, ppb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(leaf1), 5).Bytes))

		// L497-498: moving leaf1 cell with overflow=900 into leaf2 fails PtrmapSet.
		de := &Deleter{Tx: tx, RootPage: parent, PageSize: 4096}
		require.Error(t, de.tryMergeLeaf(ctx, leaf1, []pager.PageNo{parent}))

		// Now replace leaf1 with a normal inline cell, commit, corrupt freelist trunk -> tx.Free fails at L516-517.
		l1b, err = tx.DirtyPage(ctx, leaf1)
		require.NoError(t, err)
		l1pb, err = format.NewLeafPage(format.LeafTable, l1b, uint32(leaf1))
		require.NoError(t, err)
		require.NoError(t, l1pb.InsertLeafCell(0, format.EncodeTableLeafCell(1, 3, []byte("abc"), 0).Bytes))
		l2b, err = tx.DirtyPage(ctx, leaf2)
		require.NoError(t, err)
		l2pb, err = format.NewLeafPage(format.LeafTable, l2b, uint32(leaf2))
		require.NoError(t, err)
		require.NoError(t, l2pb.InsertLeafCell(0, format.EncodeTableLeafCell(10, 5, []byte("hello"), 0).Bytes))
		require.NoError(t, tx.Commit(ctx))

		tx2, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		defer tx2.Rollback()
		p1, err := tx2.DirtyPage(ctx, 1)
		require.NoError(t, err)
		binary.BigEndian.PutUint32(p1[32:36], 900)
		binary.BigEndian.PutUint32(p1[36:40], 1)
		de2 := &Deleter{Tx: tx2, RootPage: parent, PageSize: 4096}
		require.Error(t, de2.tryMergeLeaf(ctx, leaf1, []pager.PageNo{parent}))
	}

	// 5. insert_index.go: rewriteLeafEntries L477-478, splitLeafIndex L435-436 (divider freeOverflowPages error),
	//    placeDividerOnParentIndex L845/L865-866/L899-903, and splitInteriorIndex L627..737.
	{
		_, wp, tx := newErrBTreeEnv(t, true)
		// 5a. rewriteLeafEntries direct call with moved=true and overflowFirst=900 (L477-478).
		rwPg, rwb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		rwpb, err := format.NewLeafPage(format.LeafIndex, rwb, uint32(rwPg))
		require.NoError(t, err)
		ii := &IndexInserter{Tx: tx, RootPage: rwPg, PageSize: 4096}
		require.Error(t, ii.rewriteLeafEntries(ctx, rwpb, []entry{{payloadSize: 5000, inlineBytes: []byte{1, 2}, overflowFirst: 900}}, rwPg, true))

		// 5b. Prepare a committed LeafIndex with a real overflow cell in the middle + a 1-page freelist trunk whose nextTrunk=900.
		bigPay := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 20}, {Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("M"), 2200)}})
		k10 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 10}, {Kind: format.ValueInt, Int: 1}})
		k30 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 30}, {Kind: format.ValueInt, Int: 3}})
		k40 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 40}, {Kind: format.ValueInt, Int: 4}})
		k05 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 5}, {Kind: format.ValueInt, Int: 0}})
		k05Rec, _, err := format.DecodeRecord(k05)
		require.NoError(t, err)

		// Build a real leaf with 3 cells where middle cell (k20) has a real overflow chain.
		sLeaf, slb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, slb, uint32(sLeaf))
		require.NoError(t, err)
		iiSL := &IndexInserter{Tx: tx, RootPage: sLeaf, PageSize: 4096}
		require.NoError(t, iiSL.Insert(ctx, k10))
		require.NoError(t, iiSL.Insert(ctx, bigPay))
		require.NoError(t, iiSL.Insert(ctx, k30))

		// Allocate a trunk page with nextTrunk=900, leafCount=0 so 1st Allocate succeeds and 2nd Allocate/Free fails!
		trunkPg, trb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		clear(trb)
		binary.BigEndian.PutUint32(trb[0:4], 900)
		binary.BigEndian.PutUint32(trb[4:8], 0)

		// Also build an InteriorIndex page for splitInteriorIndex tests with 3 cells: [k10->c1, bigPay(real ovfl)->c2, k30->c3], RightMost=c4.
		c1, c1b, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, c1b, uint32(c1))
		require.NoError(t, err)
		c2, c2b, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, c2b, uint32(c2))
		require.NoError(t, err)
		c3, c3b, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, c3b, uint32(c3))
		require.NoError(t, err)
		c4, c4b, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, c4b, uint32(c4))
		require.NoError(t, err)
		// Allocate a valid overflow page for bigPay in interior index.
		inlineLen, _ := format.PayloadSplit(format.InteriorIndex, 4096, 0, uint32(len(bigPay)))
		intOvPg, err := writeOverflowChain(ctx, tx, bigPay[inlineLen:], 4096, 0, uint32(c1))
		require.NoError(t, err)
		intPg, ipbRaw, err := tx.Allocate(ctx)
		require.NoError(t, err)
		ipb := makeInteriorPB(t, format.InteriorIndex, ipbRaw, uint32(intPg), uint32(c4))
		require.NoError(t, ipb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(c1), uint64(len(k10)), k10, 0).Bytes))
		require.NoError(t, ipb.InsertLeafCell(1, format.EncodeIndexInteriorCell(uint32(c2), uint64(len(bigPay)), bigPay[:inlineLen], intOvPg).Bytes))
		require.NoError(t, ipb.InsertLeafCell(2, format.EncodeIndexInteriorCell(uint32(c3), uint64(len(k30)), k30, 0).Bytes))

		require.NoError(t, tx.Commit(ctx))

		// Helper to start a fresh Tx with 1-shot trunkPg (1st Allocate ok, 2nd Allocate/Free fails).
		beginOneShot := func() *pager.Tx {
			txN, err := wp.Begin(ctx, pager.TxWrite)
			require.NoError(t, err)
			p1, err := txN.DirtyPage(ctx, 1)
			require.NoError(t, err)
			binary.BigEndian.PutUint32(p1[32:36], uint32(trunkPg))
			binary.BigEndian.PutUint32(p1[36:40], 2)
			return txN
		}

		// 5c. splitLeafIndex divider freeOverflowPages error (L435-436).
		txSL := beginOneShot()
		_, _, err = (&IndexInserter{Tx: txSL, RootPage: sLeaf, PageSize: 4096}).splitLeafIndex(ctx, sLeaf, k05, k05Rec)
		require.Error(t, err)
		_ = txSL.Rollback()

		// 5d. splitInteriorIndex !wasRightMost SUCCESS (L627-632, L661-663, L690).
		txSI1, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		_, _, err = (&IndexInserter{Tx: txSI1, RootPage: intPg, PageSize: 4096}).splitInteriorIndex(ctx, intPg, c1, k05, c4)
		require.NoError(t, err)
		_ = txSI1.Rollback()

		// 5e. splitInteriorIndex materialize(left) writeOverflowChain error (L696-697, L709-710):
		//     insert bigPay as newEntry at position 0 (lands in left) with 1-shot freelist!
		txSI2 := beginOneShot()
		_, _, err = (&IndexInserter{Tx: txSI2, RootPage: intPg, PageSize: 4096}).splitInteriorIndex(ctx, intPg, c1, bigPay, c4)
		require.Error(t, err)
		_ = txSI2.Rollback()

		// 5f. splitInteriorIndex divider freeOverflowPages error (L716-717):
		//     divider is cell 1 (bigPay with real intOvPg); insert small k05 at pos 0 with 1-shot freelist!
		txSI3 := beginOneShot()
		_, _, err = (&IndexInserter{Tx: txSI3, RootPage: intPg, PageSize: 4096}).splitInteriorIndex(ctx, intPg, c1, k05, c4)
		require.Error(t, err)
		_ = txSI3.Rollback()

		// 5g. splitInteriorIndex error paths: lazy AssemblePayload error, materialize(right) PtrmapSet(900),
		//     PtrmapSet(newChild=900), PtrmapSet(right.leftChild=900), PtrmapSet(newRightMost=900).
		txSI4, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		defer txSI4.Rollback()
		// Helper to build a 3-cell interior index page with customizable cell overflows/leftChildren/rightMost.
		makeTestIntIdx := func(ov0, ov1, ov2, lc0, lc1, lc2, rm uint32) pager.PageNo {
			pg, buf, err := txSI4.Allocate(ctx)
			require.NoError(t, err)
			pb := makeInteriorPB(t, format.InteriorIndex, buf, uint32(pg), rm)
			for idx, spec := range []struct {
				lc uint32
				ov uint32
				k  []byte
			}{{lc0, ov0, k10}, {lc1, ov1, k30}, {lc2, ov2, k40}} {
				if spec.ov != 0 {
					require.NoError(t, pb.InsertLeafCell(idx, format.EncodeIndexInteriorCell(spec.lc, uint64(len(bigPay)), bigPay[:inlineLen], spec.ov).Bytes))
				} else {
					require.NoError(t, pb.InsertLeafCell(idx, format.EncodeIndexInteriorCell(spec.lc, uint64(len(spec.k)), spec.k, 0).Bytes))
				}
			}
			return pg
		}
		// Lazy AssemblePayload fails when divider (cell 1) has overflow=900.
		pgDivOv := makeTestIntIdx(0, 900, 0, uint32(c1), uint32(c2), uint32(c3), uint32(c4))
		_, _, err = (&IndexInserter{Tx: txSI4, RootPage: pgDivOv, PageSize: 4096}).splitInteriorIndex(ctx, pgDivOv, c1, k05, c4)
		require.Error(t, err)
		// materialize(right) PtrmapSet(900) fails when right cell (cell 2) has overflow=900 (L702-703, L712-713).
		pgRightOv := makeTestIntIdx(0, 0, 900, uint32(c1), uint32(c2), uint32(c3), uint32(c4))
		_, _, err = (&IndexInserter{Tx: txSI4, RootPage: pgRightOv, PageSize: 4096}).splitInteriorIndex(ctx, pgRightOv, c1, k05, c4)
		require.Error(t, err)
		// PtrmapSet(newChild=900) fails (L728-729).
		pgNC := makeTestIntIdx(0, 0, 0, uint32(c1), uint32(c2), uint32(c3), uint32(c4))
		_, _, err = (&IndexInserter{Tx: txSI4, RootPage: pgNC, PageSize: 4096}).splitInteriorIndex(ctx, pgNC, c1, k05, 900)
		require.Error(t, err)
		// PtrmapSet(right[0].leftChild=900) fails (L732-733).
		pgRLC := makeTestIntIdx(0, 0, 0, uint32(c1), uint32(c2), 900, uint32(c4))
		_, _, err = (&IndexInserter{Tx: txSI4, RootPage: pgRLC, PageSize: 4096}).splitInteriorIndex(ctx, pgRLC, c1, k05, c4)
		require.Error(t, err)
		// PtrmapSet(newRightMost=900) fails (L736-737).
		pgNRM := makeTestIntIdx(0, 0, 0, uint32(c1), uint32(c2), uint32(c3), 900)
		_, _, err = (&IndexInserter{Tx: txSI4, RootPage: pgNRM, PageSize: 4096}).splitInteriorIndex(ctx, pgNRM, c1, k05, c4)
		require.Error(t, err)

		// 5i. placeDividerOnParentIndex Case B ErrParentFull (L902-903) and Defragment error (L899-900).
		pFullIdx, pfBuf, err := txSI4.Allocate(ctx)
		require.NoError(t, err)
		pfPB := makeInteriorPB(t, format.InteriorIndex, pfBuf, uint32(pFullIdx), uint32(c4))
		kBig400 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("x"), 400)}})
		for pfPB.FreeSpace() > 50 {
			n := int(pfPB.CellCount())
			sz := len(kBig400)
			if pfPB.FreeSpace() < sz+10 {
				pad := pfPB.FreeSpace() - 12
				if pad < 10 {
					break
				}
				kPad := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: int64(n)}, {Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("y"), pad-8)}})
				require.NoError(t, pfPB.InsertLeafCell(n, format.EncodeIndexInteriorCell(uint32(100+n), uint64(len(kPad)), kPad, 0).Bytes))
			} else {
				require.NoError(t, pfPB.InsertLeafCell(n, format.EncodeIndexInteriorCell(uint32(100+n), uint64(len(kBig400)), kBig400, 0).Bytes))
			}
		}
		require.ErrorIs(t, (&IndexInserter{Tx: txSI4, RootPage: pFullIdx, PageSize: 4096}).placeDividerOnParentIndex(ctx, pFullIdx, 100, kBig400, c3), ErrParentFull)
		// Corrupt the last cell pointer on pFullIdx so Case B Defragment fails on cell > i (L899-900).
		lastIdx := int(pfPB.CellCount()) - 1
		binary.BigEndian.PutUint16(pfBuf[12+lastIdx*2:14+lastIdx*2], 4094)
		pfBuf[4094] = 0xFF
		pfBuf[4095] = 0xFF
		require.Error(t, (&IndexInserter{Tx: txSI4, RootPage: pFullIdx, PageSize: 4096}).placeDividerOnParentIndex(ctx, pFullIdx, 100, kBig400, c3))
		_ = txSI4.Rollback()

		// 5h. placeDividerOnParentIndex Case A encodeDivider error (L845, L865-866).
		txPD := beginOneShot()
		p1PD, err := txPD.DirtyPage(ctx, 1)
		require.NoError(t, err)
		binary.BigEndian.PutUint32(p1PD[32:36], 900)
		binary.BigEndian.PutUint32(p1PD[36:40], 1)
		require.Error(t, (&IndexInserter{Tx: txPD, RootPage: intPg, PageSize: 4096}).placeDividerOnParentIndex(ctx, intPg, c4, bigPay, c1))
		_ = txPD.Rollback()
	}

	// 6. split.go L852-853: placeDividerOnParent Case B where FreeSpace()+oldCellSize+2 >= needBoth
	//    (so pre-check skips Defragment), FreeSpace() < needBoth after DeleteCell, and cell i+1 is corrupt -> Defragment fails!
	{
		_, _, tx := newErrBTreeEnv(t, false)
		pg, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		pb := makeInteriorPB(t, format.InteriorTable, buf, uint32(pg), 99)
		bigRow := int64(1)<<50 + 1
		c0 := format.EncodeTableInteriorCell(100, bigRow).Bytes
		// Reserve the tail of the page first so buf[4094:4096] does not overlap c0!
		require.NoError(t, pb.InsertLeafCell(0, c0))
		require.NoError(t, pb.DeleteCell(0))
		require.NoError(t, pb.InsertLeafCell(0, c0))
		require.NoError(t, pb.InsertLeafCell(1, format.EncodeTableInteriorCell(101, bigRow+1).Bytes))
		// Set CellContentStart so FreeSpace() == 17:
		// needBoth for two 12-byte cells = 28. oldCellSize=12 -> FreeSpace(17) + 12 + 2 = 31 >= 28 (skips L840!),
		// after DeleteCell(0), FreeSpace() = 19 < 28 -> calls Defragment at L851 -> hits corrupt cell 1!
		binary.BigEndian.PutUint16(buf[5:7], 33)
		binary.BigEndian.PutUint16(buf[14:16], 4094) // cell 1 corrupt!
		buf[4094] = 0xFF
		buf[4095] = 0xFF
		require.Error(t, (&SplittingInserter{Tx: tx, RootPage: pg, PageSize: 4096}).placeDividerOnParent(ctx, pg, 100, bigRow, 200))
	}

	// 7. delete_index.go L296-297 & L309-310: replaceDividerWithPrevious empty-left freeOverflowChain error and Defragment error.
	{
		_, _, tx := newErrBTreeEnv(t, false)
		// a) Empty left leaf + divider cell pointing at missing overflow page 999 -> freeOverflowChainIndexInterior fails (L296-297).
		emptyLeaf, elBuf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, elBuf, uint32(emptyLeaf))
		require.NoError(t, err)
		intPg, intBuf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		ipb := makeInteriorPB(t, format.InteriorIndex, intBuf, uint32(intPg), uint32(emptyLeaf))
		inlineLen, _ := format.PayloadSplit(format.InteriorIndex, 4096, 0, 5000)
		require.NoError(t, ipb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(emptyLeaf), 5000, make([]byte, inlineLen), 999).Bytes))
		require.Error(t, (&IndexDeleter{Tx: tx, RootPage: intPg, PageSize: 4096}).replaceDividerWithPrevious(ctx, intPg, 0))

		// b) Non-empty left leaf with large replacement key forces Defragment on interior page with corrupt cell 1 (L309-310).
		replLeaf, rlBuf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		rlpb, err := format.NewLeafPage(format.LeafIndex, rlBuf, uint32(replLeaf))
		require.NoError(t, err)
		bigRepl := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("R"), 200)}})
		require.NoError(t, rlpb.InsertLeafCell(0, format.EncodeIndexLeafCell(uint64(len(bigRepl)), bigRepl, 0).Bytes))

		intPg2, intBuf2, err := tx.Allocate(ctx)
		require.NoError(t, err)
		ipb2 := makeInteriorPB(t, format.InteriorIndex, intBuf2, uint32(intPg2), uint32(emptyLeaf))
		smallKey := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 5}})
		smallCell := format.EncodeIndexInteriorCell(uint32(replLeaf), uint64(len(smallKey)), smallKey, 0).Bytes
		require.NoError(t, ipb2.InsertLeafCell(0, smallCell))
		require.NoError(t, ipb2.DeleteCell(0))
		require.NoError(t, ipb2.InsertLeafCell(0, smallCell))
		require.NoError(t, ipb2.InsertLeafCell(1, smallCell))
		// Shrink FreeSpace so FreeSpace() + oldCellSize + 2 < len(replCell)+2, and corrupt cell 1 so Defragment fails!
		binary.BigEndian.PutUint16(intBuf2[5:7], 20)
		binary.BigEndian.PutUint16(intBuf2[14:16], 4094)
		intBuf2[4094] = 0xFF
		intBuf2[4095] = 0xFF
		require.Error(t, (&IndexDeleter{Tx: tx, RootPage: intPg2, PageSize: 4096}).replaceDividerWithPrevious(ctx, intPg2, 0))
	}
}

func TestBTree_Batch1Regressions(t *testing.T) {
	ctx := context.Background()
	_, _, tx := newErrBTreeEnv(t, false)

	// 1. SplittingInserter ascending fast-path must detect interleaved same-CellCount
	// page modifications via cachedPBVer so cell payloads are never overwritten.
	rootFast, rfBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafTable, rfBuf, uint32(rootFast))
	require.NoError(t, err)

	si := &SplittingInserter{Tx: tx, RootPage: rootFast, PageSize: 4096}
	del := &Deleter{Tx: tx, RootPage: rootFast, PageSize: 4096}
	ins := &Inserter{Tx: tx, RootPage: rootFast, PageSize: 4096}

	rec1 := format.EncodeRecord([]format.Value{{Kind: format.ValueText, Bytes: []byte("short")}})
	require.NoError(t, si.Insert(ctx, 1, rec1))
	require.NoError(t, si.Insert(ctx, 2, rec1))
	// Delete row 2 and reinsert row 2 with a MUCH larger payload (same CellCount == 2, smaller CellContentStart!).
	require.NoError(t, del.Delete(ctx, 2))
	bigRec2 := format.EncodeRecord([]format.Value{{Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("X"), 300)}})
	require.NoError(t, ins.Insert(ctx, 2, bigRec2))
	// Next ascending insert via si must refresh cachedPB and not clobber row 2's payload!
	rec3 := format.EncodeRecord([]format.Value{{Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte("Y"), 100)}})
	require.NoError(t, si.Insert(ctx, 3, rec3))

	cur := NewTableCursor(tx.AsReader(), rootFast)
	require.NoError(t, cur.SeekRowID(ctx, 2))
	require.True(t, cur.Valid())
	require.Equal(t, bigRec2, cur.Payload())

	// 2. Max depth / cyclic interior page guard across Inserter, SplittingInserter, Deleter, and IndexInserter.
	cycTbl, cycTblBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	makeInteriorPB(t, format.InteriorTable, cycTblBuf, uint32(cycTbl), uint32(cycTbl))
	require.ErrorIs(t, (&Inserter{Tx: tx, RootPage: cycTbl, PageSize: 4096}).Insert(ctx, 1, rec1), ErrInvalidRoot)
	require.ErrorIs(t, (&SplittingInserter{Tx: tx, RootPage: cycTbl, PageSize: 4096}).Insert(ctx, 1, rec1), ErrInvalidRoot)
	require.ErrorIs(t, (&Deleter{Tx: tx, RootPage: cycTbl, PageSize: 4096}).Delete(ctx, 1), ErrInvalidRoot)

	cycIdx, cycIdxBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	makeInteriorPB(t, format.InteriorIndex, cycIdxBuf, uint32(cycIdx), uint32(cycIdx))
	idxKey := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 1}})
	require.ErrorIs(t, (&IndexInserter{Tx: tx, RootPage: cycIdx, PageSize: 4096}).Insert(ctx, idxKey), ErrInvalidRoot)

	// 3. Cyclic overflow chain in freeOverflowPages returns format.ErrCellOverflow.
	cycOvfl, cycOvflBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(cycOvflBuf[0:4], uint32(cycOvfl))
	require.ErrorIs(t, freeOverflowPages(ctx, tx, uint32(cycOvfl)), format.ErrCellOverflow)

	// 4. splitInteriorTable rejects an unreferenced leftChild when !wasRightMost.
	intTbl, intTblBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	itpb := makeInteriorPB(t, format.InteriorTable, intTblBuf, uint32(intTbl), 50)
	require.NoError(t, itpb.InsertLeafCell(0, format.EncodeTableInteriorCell(40, 10).Bytes))
	_, _, err = (&SplittingInserter{Tx: tx, RootPage: intTbl, PageSize: 4096}).splitInteriorTable(ctx, intTbl, 999, 5, 60)
	require.Error(t, err)

	// 5. SplittingInserter and IndexInserter with Reserved=32 preserve trailer bytes across splits and growRoot.
	resRoot, resBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	for i := 4096 - 32; i < 4096; i++ {
		resBuf[i] = 0xBB
	}
	_, err = format.NewLeafPageWithReserved(format.LeafTable, resBuf, uint32(resRoot), 32)
	require.NoError(t, err)
	siRes := &SplittingInserter{Tx: tx, RootPage: resRoot, PageSize: 4096, Reserved: 32}
	for i := int64(1); i <= 20; i++ {
		payload := format.EncodeRecord([]format.Value{{Kind: format.ValueBlob, Bytes: bytes.Repeat([]byte{byte(i)}, 300)}})
		require.NoError(t, siRes.Insert(ctx, i, payload))
	}
	resAfter, err := tx.Page(ctx, resRoot)
	require.NoError(t, err)
	for i := 4096 - 32; i < 4096; i++ {
		require.Equal(t, byte(0xBB), resAfter[i])
	}
}

func TestBTree_Page1GrowRootMultiLevelAndEdges(t *testing.T) {
	ctx := context.Background()

	// 1. Depth 1 -> 2 -> 3 on Page 1 with 512-byte pages (covers both LeafTable
	//    and InteriorTable branches of relocatePage1ToChild).
	{
		mem := membuf.NewRW(512)
		raw1 := make([]byte, 512)
		hdr := &format.DBHeader{
			PageSize: 512, WriteVersion: format.FileFormatWAL, ReadVersion: format.FileFormatWAL,
			SchemaFormat: 4, TextEncoding: format.UTF8, DBSizePages: 1,
		}
		require.NoError(t, hdr.Encode(raw1[:format.HeaderSize]))
		_, err := format.NewLeafPage(format.LeafTable, raw1, 1)
		require.NoError(t, err)
		_, err = mem.WriteAt(ctx, raw1, 0)
		require.NoError(t, err)
		wp, err := pager.NewWithWAL(mem, 512, 0, pager.WriteOpts{DirectWrite: true})
		require.NoError(t, err)
		defer wp.Close(ctx)
		tx, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		defer tx.Rollback()

		origHdr := append([]byte(nil), raw1[:format.HeaderSize]...)
		ins := &SplittingInserter{Tx: tx, RootPage: 1, PageSize: 512}
		payload := bytes.Repeat([]byte("m"), 180)
		const total = 220
		for i := int64(1); i <= total; i++ {
			require.NoError(t, ins.Insert(ctx, i, payload))
		}
		require.GreaterOrEqual(t, len(ins.cachedAncestors), 2)

		p1, err := tx.Page(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, origHdr, p1[:format.HeaderSize])
		require.Equal(t, byte(format.InteriorTable), p1[format.HeaderSize])

		cur := NewTableCursor(tx.AsReader(), 1)
		var count int64
		require.NoError(t, cur.First(ctx))
		for cur.Valid() {
			count++
			require.Equal(t, count, cur.RowID())
			require.Equal(t, payload, cur.Payload())
			require.NoError(t, cur.Next(ctx))
		}
		require.Equal(t, int64(total), count)

		// Delete a subset through multi-level Page 1 tree.
		de := &Deleter{Tx: tx, RootPage: 1, PageSize: 512}
		for i := int64(1); i <= 50; i++ {
			require.NoError(t, de.Delete(ctx, i))
		}
		cur2 := NewTableCursor(tx.AsReader(), 1)
		count = 0
		require.NoError(t, cur2.First(ctx))
		for cur2.Valid() {
			count++
			require.NoError(t, cur2.Next(ctx))
		}
		require.Equal(t, int64(total-50), count)
	}

	// 2. Page 1 growRoot with Reserved=32 and auto_vacuum ptrmaps + overflow cell.
	{
		mem := membuf.NewRW(4096)
		raw1 := make([]byte, 4096)
		hdr := &format.DBHeader{
			PageSize: 4096, WriteVersion: format.FileFormatWAL, ReadVersion: format.FileFormatWAL,
			ReservedPerPage: 32, SchemaFormat: 4, TextEncoding: format.UTF8,
			DBSizePages: 1, LargestRootBTree: 2, IncrementalVacuum: 0,
		}
		require.NoError(t, hdr.Encode(raw1[:format.HeaderSize]))
		for i := 4096 - 32; i < 4096; i++ {
			raw1[i] = 0xCC
		}
		_, err := format.NewLeafPageWithReserved(format.LeafTable, raw1, 1, 32)
		require.NoError(t, err)
		_, err = mem.WriteAt(ctx, raw1, 0)
		require.NoError(t, err)
		wp, err := pager.NewWithWAL(mem, 4096, 32, pager.WriteOpts{DirectWrite: true})
		require.NoError(t, err)
		defer wp.Close(ctx)
		tx, err := wp.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		defer tx.Rollback()

		origHdr := append([]byte(nil), raw1[:format.HeaderSize]...)
		ins := &SplittingInserter{Tx: tx, RootPage: 1, PageSize: 4096, Reserved: 32}
		// One large overflow cell plus enough 500-byte cells to split Page 1.
		require.NoError(t, ins.Insert(ctx, 1, bytes.Repeat([]byte("O"), 5000)))
		for i := int64(2); i <= 15; i++ {
			require.NoError(t, ins.Insert(ctx, i, bytes.Repeat([]byte{byte(i)}, 500)))
		}
		p1, err := tx.Page(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, origHdr, p1[:format.HeaderSize])
		require.Equal(t, byte(format.InteriorTable), p1[format.HeaderSize])
		for i := 4096 - 32; i < 4096; i++ {
			require.Equal(t, byte(0xCC), p1[i])
		}
		bt1, err := format.DecodeBTreePage(p1, 1, format.HeaderSize)
		require.NoError(t, err)
		cell0, _, err := format.DecodeTableInteriorCell(mustCellSlice(t, bt1, 0))
		require.NoError(t, err)
		kind, parent, err := tx.PtrmapGet(ctx, pager.PageNo(cell0.LeftChild))
		require.NoError(t, err)
		require.Equal(t, uint8(pager.PtrmapBTree), kind)
		require.Equal(t, uint32(1), parent)

		// Verify child's overflow cell ptrmap points to moved child page.
		leftRaw, err := tx.Page(ctx, pager.PageNo(cell0.LeftChild))
		require.NoError(t, err)
		btL, err := format.DecodeBTreePage(leftRaw, cell0.LeftChild, 0)
		require.NoError(t, err)
		tc, _, err := format.DecodeTableLeafCell(mustCellSlice(t, btL, 0), 4096, 32)
		require.NoError(t, err)
		require.NotZero(t, tc.OverflowFirstPage)
		ovKind, ovParent, err := tx.PtrmapGet(ctx, pager.PageNo(tc.OverflowFirstPage))
		require.NoError(t, err)
		require.Equal(t, uint8(pager.PtrmapOverflow1), ovKind)
		require.Equal(t, cell0.LeftChild, ovParent)
	}

	// 3. Corrupt Page 1 header triggers relocatePage1ToChild decode error.
	{
		_, _, txErr := newErrBTreeEnv(t, false)
		sib, _, err := txErr.Allocate(ctx)
		require.NoError(t, err)
		p1, err := txErr.DirtyPage(ctx, 1)
		require.NoError(t, err)
		p1[format.HeaderSize] = 0x77
		si := &SplittingInserter{Tx: txErr, RootPage: 1, PageSize: 4096}
		require.ErrorIs(t, si.growRoot(ctx, 1, 1, sib), format.ErrUnknownPageType)
	}
}

func mustCellSlice(t *testing.T, bt *format.BTreePage, idx int) []byte {
	t.Helper()
	b, err := bt.CellSlice(idx)
	require.NoError(t, err)
	return b
}

func newSmallBTreeEnv(t *testing.T, pageSize, reserved uint32, autoVacuum bool) (*pager.WriteablePager, *pager.Tx) {
	t.Helper()
	ctx := context.Background()
	mem := membuf.NewRW(int64(pageSize))
	raw1 := make([]byte, pageSize)
	hdr := &format.DBHeader{
		PageSize: pageSize, WriteVersion: format.FileFormatWAL, ReadVersion: format.FileFormatWAL,
		ReservedPerPage: uint8(reserved), SchemaFormat: 4, TextEncoding: format.UTF8,
		DBSizePages: 1,
	}
	if autoVacuum {
		hdr.LargestRootBTree = 2
	}
	require.NoError(t, hdr.Encode(raw1[:format.HeaderSize]))
	for i := int(pageSize - reserved); i < int(pageSize); i++ {
		raw1[i] = 0xAA
	}
	_, err := format.NewLeafPageWithReserved(format.LeafTable, raw1, 1, reserved)
	require.NoError(t, err)
	_, err = mem.WriteAt(ctx, raw1, 0)
	require.NoError(t, err)
	wp, err := pager.NewWithWAL(mem, int(pageSize), int(reserved), pager.WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wp.Close(ctx) })
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	return wp, tx
}

func TestBTree_EmptyLeafRecycleAndInteriorBalance(t *testing.T) {
	ctx := context.Background()

	// Case A: empty non-root leaf freed even when sibling is > 75% full (both siblingViaCell and siblingIsRightMost).
	for _, rm := range []bool{false, true} {
		_, tx := newSmallBTreeEnv(t, 512, 0, false)
		root, rb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		emptyPg, eb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		fullPg, fb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		midPg, mb, err := tx.Allocate(ctx)
		require.NoError(t, err)

		fpb, err := format.NewLeafPage(format.LeafTable, fb, uint32(fullPg))
		require.NoError(t, err)
		// Fill > 75% of 512 bytes (e.g. 420B payload -> overflows? Keep inline: 400B inline payload fits in 512B leaf!).
		require.NoError(t, fpb.InsertLeafCell(0, format.EncodeTableLeafCell(10, 400, bytes.Repeat([]byte("F"), 400), 0).Bytes))
		mpb, err := format.NewLeafPage(format.LeafTable, mb, uint32(midPg))
		require.NoError(t, err)
		require.NoError(t, mpb.InsertLeafCell(0, format.EncodeTableLeafCell(20, 5, []byte("hello"), 0).Bytes))
		epb, err := format.NewLeafPage(format.LeafTable, eb, uint32(emptyPg))
		require.NoError(t, err)
		delID := int64(5)
		if rm {
			delID = 30
		}
		require.NoError(t, epb.InsertLeafCell(0, format.EncodeTableLeafCell(delID, 1, []byte("x"), 0).Bytes))

		var rpb *format.PageBuilder
		if !rm {
			rpb = makeInteriorPB(t, format.InteriorTable, rb, uint32(root), uint32(midPg))
			require.NoError(t, rpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(emptyPg), 5).Bytes))
			require.NoError(t, rpb.InsertLeafCell(1, format.EncodeTableInteriorCell(uint32(fullPg), 10).Bytes))
		} else {
			rpb = makeInteriorPB(t, format.InteriorTable, rb, uint32(root), uint32(emptyPg))
			require.NoError(t, rpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(midPg), 20).Bytes))
			require.NoError(t, rpb.InsertLeafCell(1, format.EncodeTableInteriorCell(uint32(fullPg), 25).Bytes))
		}
		de := &Deleter{Tx: tx, RootPage: root, PageSize: 512}
		require.NoError(t, de.Delete(ctx, delID))
		p1, err := tx.Page(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, uint32(1), binary.BigEndian.Uint32(p1[36:40]), "empty leaf must be freed")
		cur := NewTableCursor(tx.AsReader(), root)
		require.NoError(t, cur.First(ctx))
		var ids []int64
		for cur.Valid() {
			ids = append(ids, cur.RowID())
			require.NoError(t, cur.Next(ctx))
		}
		if !rm {
			require.Equal(t, []int64{10, 20}, ids)
		} else {
			require.Equal(t, []int64{20, 10}, ids)
		}
	}

	// Case B: multi-level tree full deletion collapses depth >= 3 back to empty LeafTable
	// (non-Page-1 root and Page 1 root with Reserved=16 + auto_vacuum=FULL, ascending & descending).
	for _, tc := range []struct {
		name     string
		page1    bool
		reserved uint32
		autoVac  bool
		reverse  bool
	}{
		{"non_page1_asc", false, 0, false, false},
		{"non_page1_desc", false, 0, true, true},
		{"page1_asc", true, 16, true, false},
		{"page1_desc", true, 16, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, tx := newSmallBTreeEnv(t, 512, tc.reserved, tc.autoVac)
			var root pager.PageNo = 1
			if !tc.page1 {
				var rb []byte
				var err error
				root, rb, err = tx.Allocate(ctx)
				require.NoError(t, err)
				_, err = format.NewLeafPageWithReserved(format.LeafTable, rb, uint32(root), tc.reserved)
				require.NoError(t, err)
			}
			var origHdr []byte
			if tc.page1 {
				p1, err := tx.Page(ctx, 1)
				require.NoError(t, err)
				origHdr = append([]byte(nil), p1[:format.HeaderSize]...)
			}
			ins := &SplittingInserter{Tx: tx, RootPage: root, PageSize: 512, Reserved: tc.reserved}
			de := &Deleter{Tx: tx, RootPage: root, PageSize: 512, Reserved: tc.reserved}
			const total = 180
			payload := bytes.Repeat([]byte("D"), 110)
			for i := int64(1); i <= total; i++ {
				require.NoError(t, ins.Insert(ctx, i, payload))
			}
			if !tc.reverse {
				for i := int64(1); i <= total; i++ {
					require.NoError(t, de.Delete(ctx, i))
				}
			} else {
				for i := int64(total); i >= 1; i-- {
					require.NoError(t, de.Delete(ctx, i))
				}
			}
			rRaw, err := tx.Page(ctx, root)
			require.NoError(t, err)
			var hdrOff uint16
			if root == 1 {
				hdrOff = format.HeaderSize
				require.Equal(t, origHdr[:32], rRaw[:32])
				require.Equal(t, origHdr[40:], rRaw[40:format.HeaderSize])
				require.NotZero(t, binary.BigEndian.Uint32(rRaw[36:40]))
			}
			bt, err := format.DecodeBTreePage(rRaw, uint32(root), hdrOff)
			require.NoError(t, err)
			require.Equal(t, format.LeafTable, bt.Type)
			require.Equal(t, uint16(0), bt.CellCount)
			for i := int(512 - tc.reserved); i < 512; i++ {
				require.Equal(t, byte(0xAA), rRaw[i])
			}
			require.NoError(t, ins.Insert(ctx, 999, []byte("reborn")))
			cur := NewTableCursor(tx.AsReader(), root)
			require.NoError(t, cur.First(ctx))
			require.True(t, cur.Valid())
			require.Equal(t, int64(999), cur.RowID())
		})
	}

	// Case C: Page 1 collapse skipped when sole child > usable-100; fits after defragmenting fragmented child.
	{
		_, tx := newSmallBTreeEnv(t, 512, 0, false)
		emptyL, eb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafTable, eb, uint32(emptyL))
		require.NoError(t, err)
		bigL, bb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		bpb, err := format.NewLeafPage(format.LeafTable, bb, uint32(bigL))
		require.NoError(t, err)
		// 440B payload does not fit in 512-100=412B Page 1.
		require.NoError(t, bpb.InsertLeafCell(0, format.EncodeTableLeafCell(10, 440, bytes.Repeat([]byte("B"), 440), 0).Bytes))
		p1, err := tx.DirtyPage(ctx, 1)
		require.NoError(t, err)
		p1pb := makeInteriorPB(t, format.InteriorTable, p1[format.HeaderSize:], 2, uint32(bigL))
		// Set proper headerOff=100 for Page 1:
		clear(p1[format.HeaderSize:])
		p1[format.HeaderSize] = byte(format.InteriorTable)
		binary.BigEndian.PutUint16(p1[format.HeaderSize+5:format.HeaderSize+7], 512)
		binary.BigEndian.PutUint32(p1[format.HeaderSize+8:format.HeaderSize+12], uint32(bigL))
		p1BT, err := format.DecodeBTreePage(p1, 1, format.HeaderSize)
		require.NoError(t, err)
		p1pb = format.LoadPageBuilder(p1BT, p1)
		require.NoError(t, p1pb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(emptyL), 5).Bytes))
		de := &Deleter{Tx: tx, RootPage: 1, PageSize: 512}
		require.NoError(t, de.tryMergeLeaf(ctx, emptyL, []pager.PageNo{1}))
		// Page 1 remains interior because bigL does not fit after subtracting 100B header.
		require.Equal(t, byte(format.InteriorTable), p1[format.HeaderSize])
		// Direct fixEmptyInterior at level 0 with !fits returns nil without corrupting Page 1.
		require.NoError(t, de.fixEmptyInterior(ctx, []pager.PageNo{1}, bigL))
		require.Equal(t, byte(format.InteriorTable), p1[format.HeaderSize])

		// Fragmented child: insert a 120B row and a 200B row, delete the 200B row so CellContentStart is < 100+metaLen
		// yet defragmenting frees space so it fits on Page 1.
		fragL, fb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		fpb, err := format.NewLeafPage(format.LeafTable, fb, uint32(fragL))
		require.NoError(t, err)
		require.NoError(t, fpb.InsertLeafCell(0, format.EncodeTableLeafCell(1, 120, bytes.Repeat([]byte("a"), 120), 0).Bytes))
		require.NoError(t, fpb.InsertLeafCell(1, format.EncodeTableLeafCell(2, 300, bytes.Repeat([]byte("b"), 300), 0).Bytes))
		require.NoError(t, fpb.DeleteCell(1))
		require.NoError(t, fpb.InsertLeafCell(1, format.EncodeTableLeafCell(3, 1, []byte("z"), 0).Bytes))
		_, _, _, fits, err := prepareChildForPage1(fb, 512, 0)
		require.NoError(t, err)
		require.True(t, fits)
	}

	// Case D: full-uncle borrow in fixEmptyInterior (both siblingViaCell and siblingIsRightMost) + gp Defragment.
	for _, rightMost := range []bool{false, true} {
		_, tx := newSmallBTreeEnv(t, 512, 0, true)
		var leafs []pager.PageNo
		// Pack uncle with enough 1-cell leaves to fill 512B interior page (each cell ~6B + 2B ptr = 8B -> ~62 cells).
		for i := 0; i < 63; i++ {
			lp, lb, err := tx.Allocate(ctx)
			require.NoError(t, err)
			lpb, err := format.NewLeafPage(format.LeafTable, lb, uint32(lp))
			require.NoError(t, err)
			rid := int64(i*10 + 1)
			if rightMost {
				rid = int64(i*10 + 1)
			} else {
				rid = int64((i+100)*10 + 1)
			}
			require.NoError(t, lpb.InsertLeafCell(0, format.EncodeTableLeafCell(rid, 2, []byte("ok"), 0).Bytes))
			leafs = append(leafs, lp)
		}
		uncle, ub, err := tx.Allocate(ctx)
		require.NoError(t, err)
		upb := makeInteriorPB(t, format.InteriorTable, ub, uint32(uncle), uint32(leafs[len(leafs)-1]))
		for i := 0; i < len(leafs)-1; i++ {
			rid := int64((i+100)*10 + 1)
			if rightMost {
				rid = int64(i*10 + 1)
			}
			err := upb.InsertLeafCell(i, format.EncodeTableInteriorCell(uint32(leafs[i]), rid).Bytes)
			if errors.Is(err, format.ErrPageFull) {
				// Adjust RightMost to the last fitted leaf and stop.
				require.NoError(t, upb.SetRightMost(uint32(leafs[i])))
				leafs = leafs[:i+1]
				break
			}
			require.NoError(t, err)
		}
		// Keep adding one more large rowid cell if space remains so unclePB.FreeSpace() < len(absorbCell)+2.
		for int(upb.FreeSpace()) >= 12 {
			lp, lb, err := tx.Allocate(ctx)
			require.NoError(t, err)
			_, err = format.NewLeafPage(format.LeafTable, lb, uint32(lp))
			require.NoError(t, err)
			idx := int(upb.CellCount())
			rid := int64(1_000_000 + idx)
			if !rightMost {
				rid = int64(idx)
			}
			if err := upb.InsertLeafCell(idx, format.EncodeTableInteriorCell(uint32(lp), rid).Bytes); err != nil {
				break
			}
			leafs = append(leafs, lp)
		}
		// Fill remaining <12 bytes with a huge varint filler cell? If FreeSpace is still >= 8, shrink page via 1 cell with 9-byte rowid.
		if upb.FreeSpace() >= 7 {
			// Replace cell 0 with a 9-byte rowid? Better: manually force uncle cell count so FreeSpace is 0..7 bytes using CellContentStart.
			// Actually inserting interior cells until ErrPageFull guarantees FreeSpace < 7!
			for i := 0; i < 4; i++ {
				lp, _, err := tx.Allocate(ctx)
				require.NoError(t, err)
				err = upb.InsertLeafCell(int(upb.CellCount()), format.EncodeTableInteriorCell(uint32(lp), 1<<50).Bytes)
				if err != nil {
					break
				}
			}
		}

		onlyLeaf, ob, err := tx.Allocate(ctx)
		require.NoError(t, err)
		opb, err := format.NewLeafPage(format.LeafTable, ob, uint32(onlyLeaf))
		require.NoError(t, err)
		onlyRID := int64(50)
		if rightMost {
			onlyRID = int64(1 << 52)
		}
		require.NoError(t, opb.InsertLeafCell(0, format.EncodeTableLeafCell(onlyRID, 2, []byte("ok"), 0).Bytes))

		cur, cb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_ = makeInteriorPB(t, format.InteriorTable, cb, uint32(cur), uint32(onlyLeaf))

		gp, gpbRaw, err := tx.Allocate(ctx)
		require.NoError(t, err)
		var gpPB *format.PageBuilder
		if !rightMost {
			gpPB = makeInteriorPB(t, format.InteriorTable, gpbRaw, uint32(gp), uint32(uncle))
			// Insert dummy filler cell then delete it so gp has fragmentation for gpPB.Defragment when newGPCell grows.
			require.NoError(t, gpPB.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(cur), 60).Bytes))
		} else {
			gpPB = makeInteriorPB(t, format.InteriorTable, gpbRaw, uint32(gp), uint32(cur))
			require.NoError(t, gpPB.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(uncle), 1<<51).Bytes))
		}
		require.NoError(t, tx.PtrmapSet(ctx, onlyLeaf, pager.PtrmapBTree, uint32(cur)))
		require.NoError(t, tx.PtrmapSet(ctx, uncle, pager.PtrmapBTree, uint32(gp)))
		require.NoError(t, tx.PtrmapSet(ctx, cur, pager.PtrmapBTree, uint32(gp)))

		// Force uncle FreeSpace < minFree and verify borrow moves 1 child and updates ptrmap.
		if !rightMost {
			// Replace uncle cell 0 rowid with a 9-byte rowid so newGPCell (13B) is bigger than old cell (5B).
			_ = gpPB
			// Pack gp completely so gpPB.Defragment runs before InsertLeafCell.
			for gpPB.FreeSpace() >= 7 {
				dummy, _, _ := tx.Allocate(ctx)
				if err := gpPB.InsertLeafCell(int(gpPB.CellCount()), format.EncodeTableInteriorCell(uint32(dummy), 1<<55).Bytes); err != nil {
					break
				}
			}
			// Keep gpPB.RightMost pointing to uncle and cell 0 pointing to cur by placing filler before deleting:
			// Rebuild gp with cell 0 = cur, cell 1..k fillers, RightMost = uncle (so gpIdx=0, wait uncle must be next cell!).
			// Simpler: just ensure gp.FreeSpace() < 15 by writing a small PageBuilder free space check in Case E below.
		}
		// Reset uncle via fresh exact-fit check: put uncle as cell 0 / RightMost of gp.
		if !rightMost {
			gpPB = makeInteriorPB(t, format.InteriorTable, gpbRaw, uint32(gp), uint32(uncle))
			require.NoError(t, gpPB.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(cur), 60).Bytes))
		}
		// Shrink uncle's FreeSpace strictly below len(absorbCell)+2 by adding dummy 1-byte cells (already near full).
		uBT, err := format.DecodeBTreePage(ub, uint32(uncle), 0)
		require.NoError(t, err)
		uPB := format.LoadPageBuilder(uBT, ub)
		if uPB.FreeSpace() >= 7 {
			// Adjust uncle's last filler to fill remaining slack via Defragment-safe huge-rowid cell.
			for uPB.FreeSpace() >= 15 {
				dummy, _, _ := tx.Allocate(ctx)
				require.NoError(t, uPB.InsertLeafCell(int(uPB.CellCount()), format.EncodeTableInteriorCell(uint32(dummy), 1<<58).Bytes))
			}
		}
		// Directly ensure uncle stays full across Defragment only when < minFree: add exact 1-byte cell count isn't possible if slack is 12B,
		// so if slack >= 7 we set uncle cell 0..k using 15-byte-free? Each 9-byte rowid cell + ptr = 15 bytes. Use 512B page filled with 10-byte cells: 500 = 50*10 -> 0 slack!
		de := &Deleter{Tx: tx, RootPage: gp, PageSize: 512}
		// Make sure uncle has zero spare bytes (if any remain, add 1 interior cell with rowid=0 -> 7 bytes, leaving <= 6 bytes).
		if !rightMost {
			for uPB.FreeSpace() >= 7 {
				dummy, _, err := tx.Allocate(ctx)
				require.NoError(t, err)
				if err := uPB.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(dummy), 99).Bytes); err != nil {
					break
				}
			}
		} else {
			for uPB.FreeSpace() >= 7 {
				dummy, _, err := tx.Allocate(ctx)
				require.NoError(t, err)
				if err := uPB.InsertLeafCell(int(uPB.CellCount()), format.EncodeTableInteriorCell(uint32(dummy), 1<<50).Bytes); err != nil {
					break
				}
			}
		}
		require.NoError(t, de.fixEmptyInterior(ctx, []pager.PageNo{gp, cur}, onlyLeaf))
	}

	// Case E: pre-existing 0-cell root interior above empty leaf + all error branches in prepareChildForPage1/detachAndBalance/fixEmptyInterior.
	{
		_, tx := newSmallBTreeEnv(t, 512, 0, true)
		emptyL, eb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafTable, eb, uint32(emptyL))
		require.NoError(t, err)
		root0, r0b, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_ = makeInteriorPB(t, format.InteriorTable, r0b, uint32(root0), uint32(emptyL))
		de := &Deleter{Tx: tx, RootPage: root0, PageSize: 512}
		require.NoError(t, de.tryMergeLeaf(ctx, emptyL, []pager.PageNo{root0}))
		btR0, err := format.DecodeBTreePage(r0b, uint32(root0), 0)
		require.NoError(t, err)
		require.Equal(t, format.LeafTable, btR0.Type)

		// Non-root 0-cell parent with empty leaf returns nil (no sibling found, len(ancestors)==2).
		mid0, m0b, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_ = makeInteriorPB(t, format.InteriorTable, m0b, uint32(mid0), uint32(emptyL))
		require.NoError(t, de.tryMergeLeaf(ctx, emptyL, []pager.PageNo{root0, mid0}))

		// prepareChildForPage1: corrupt page type & corrupt cell during Defragment.
		badChild := make([]byte, 512)
		badChild[0] = 0x77
		_, _, _, _, err = prepareChildForPage1(badChild, 512, 0)
		require.Error(t, err)
		badDefrag := make([]byte, 512)
		badDefrag[0] = byte(format.LeafTable)
		binary.BigEndian.PutUint16(badDefrag[3:5], 1)
		binary.BigEndian.PutUint16(badDefrag[5:7], 50) // forces Defragment
		binary.BigEndian.PutUint16(badDefrag[8:10], 510)
		badDefrag[510], badDefrag[511] = 0xFF, 0xFF
		_, _, _, _, err = prepareChildForPage1(badDefrag, 512, 0)
		require.Error(t, err)

		// detachAndBalance on Page 1 with missing sibling (900) and corrupt sibling.
		p1, err := tx.DirtyPage(ctx, 1)
		require.NoError(t, err)
		clear(p1[format.HeaderSize:])
		p1[format.HeaderSize] = byte(format.InteriorTable)
		binary.BigEndian.PutUint16(p1[format.HeaderSize+5:format.HeaderSize+7], 512)
		binary.BigEndian.PutUint32(p1[format.HeaderSize+8:format.HeaderSize+12], 900)
		p1BT, err := format.DecodeBTreePage(p1, 1, format.HeaderSize)
		require.NoError(t, err)
		p1PB := format.LoadPageBuilder(p1BT, p1)
		require.NoError(t, p1PB.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(emptyL), 1).Bytes))
		p1BT, err = format.DecodeBTreePage(p1, 1, format.HeaderSize)
		require.NoError(t, err)
		require.Error(t, de.detachAndBalance(ctx, emptyL, 900, 0, siblingViaCell, p1, p1BT, []pager.PageNo{1}))
		badSib, bsb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		bsb[0] = 0x77
		require.Error(t, de.detachAndBalance(ctx, emptyL, badSib, 0, siblingViaCell, p1, p1BT, []pager.PageNo{1}))

		// fixEmptyInterior error branches: missing curPgno (900), missing onlyChild (900), corrupt Page 1 child,
		// missing gp (900), corrupt gp, unclePgno==0, missing uncle (900), corrupt uncle, uncle Defragment error,
		// Branch A PtrmapSet error (onlyChild=900), Branch B missing cur (900), corrupt cur, gp Defragment error,
		// gp InsertLeafCell full error, Branch B PtrmapSet error (movedChild=900), level 0 updateMovedPageChildPtrmaps error.
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{900}, emptyL))
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{root0}, 900))
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{1}, badSib))
		ovChild, ocb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		ocpb, err := format.NewLeafPage(format.LeafTable, ocb, uint32(ovChild))
		require.NoError(t, err)
		_, tblOv := format.TableLeafCellSize(1, 5000, 512, 0)
		require.NoError(t, ocpb.InsertLeafCell(0, format.EncodeTableLeafCell(1, 5000, make([]byte, 5000-int(tblOv)), 900).Bytes))
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{root0}, ovChild))

		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{900, root0}, emptyL))
		corruptGP, cgpb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		cgpb[0] = 0x77
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{corruptGP, root0}, emptyL))

		gpNoSib, gnsb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_ = makeInteriorPB(t, format.InteriorTable, gnsb, uint32(gpNoSib), uint32(root0))
		require.NoError(t, de.fixEmptyInterior(ctx, []pager.PageNo{gpNoSib, root0}, emptyL))

		gpMissU, gmub, err := tx.Allocate(ctx)
		require.NoError(t, err)
		gmupb := makeInteriorPB(t, format.InteriorTable, gmub, uint32(gpMissU), 900)
		require.NoError(t, gmupb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(root0), 10).Bytes))
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{gpMissU, root0}, emptyL))

		gpBadU, gbub, err := tx.Allocate(ctx)
		require.NoError(t, err)
		gbupb := makeInteriorPB(t, format.InteriorTable, gbub, uint32(gpBadU), uint32(corruptGP))
		require.NoError(t, gbupb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(root0), 10).Bytes))
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{gpBadU, root0}, emptyL))

		// Uncle Defragment error (CellContentStart small + corrupt cell).
		badDefU, bdub, err := tx.Allocate(ctx)
		require.NoError(t, err)
		clear(bdub)
		bdub[0] = byte(format.InteriorTable)
		binary.BigEndian.PutUint16(bdub[3:5], 1)
		binary.BigEndian.PutUint16(bdub[5:7], 15) // FreeSpace = 15 - 14 = 1 < minFree
		binary.BigEndian.PutUint32(bdub[8:12], uint32(emptyL))
		binary.BigEndian.PutUint16(bdub[12:14], 510) // out-of-bounds (< 4 bytes)
		gpBDU, gbdub, err := tx.Allocate(ctx)
		require.NoError(t, err)
		gbdupb := makeInteriorPB(t, format.InteriorTable, gbdub, uint32(gpBDU), uint32(badDefU))
		require.NoError(t, gbdupb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(root0), 10).Bytes))
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{gpBDU, root0}, emptyL))

		// Branch A PtrmapSet error (onlyChild=900 on auto_vacuum DB).
		okU, okub, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_ = makeInteriorPB(t, format.InteriorTable, okub, uint32(okU), uint32(emptyL))
		gpPtrErr, gpeb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		gpepb := makeInteriorPB(t, format.InteriorTable, gpeb, uint32(gpPtrErr), uint32(okU))
		require.NoError(t, gpepb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(root0), 10).Bytes))
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{gpPtrErr, root0}, 900))

		// Build a truly full uncle page (512B page, 62 cells * 8B + 12B hdr = 508B -> FreeSpace = 4B < minFree!).
		makeFullUncle := func(leftChild uint32) pager.PageNo {
			u, ub, err := tx.Allocate(ctx)
			require.NoError(t, err)
			upb := makeInteriorPB(t, format.InteriorTable, ub, uint32(u), uint32(emptyL))
			for i := 0; i < 62; i++ {
				require.NoError(t, upb.InsertLeafCell(i, format.EncodeTableInteriorCell(leftChild, int64(i)).Bytes))
			}
			// Fill until FreeSpace < 7 (1<<62 uses 9-byte varint -> 13B cell + 2B ptr = 15B -> 66 mod 15 = 6).
			for upb.FreeSpace() >= 7 {
				if err := upb.InsertLeafCell(int(upb.CellCount()), format.EncodeTableInteriorCell(leftChild, 1<<62).Bytes); err != nil {
					break
				}
			}
			return u
		}
		fullU := makeFullUncle(900)
		// Branch B: missing cur (900) and corrupt cur.
		gpBMiss, gbmb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		gbmpb := makeInteriorPB(t, format.InteriorTable, gbmb, uint32(gpBMiss), uint32(fullU))
		require.NoError(t, gbmpb.InsertLeafCell(0, format.EncodeTableInteriorCell(900, 1).Bytes))
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{gpBMiss, 900}, emptyL))

		gpBBadC, gbbcb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		gbbcpb := makeInteriorPB(t, format.InteriorTable, gbbcb, uint32(gpBBadC), uint32(fullU))
		require.NoError(t, gbbcpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(corruptGP), 1).Bytes))
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{gpBBadC, corruptGP}, emptyL))

		// Branch B: PtrmapSet(movedChild=900) error.
		curOK, cokb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_ = makeInteriorPB(t, format.InteriorTable, cokb, uint32(curOK), uint32(emptyL))
		gpBPtr, gbpb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		gbppb := makeInteriorPB(t, format.InteriorTable, gbpb, uint32(gpBPtr), uint32(fullU))
		require.NoError(t, gbppb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(curOK), 1).Bytes))
		require.Error(t, de.fixEmptyInterior(ctx, []pager.PageNo{gpBPtr, curOK}, emptyL))

		// Branch B: gpPB.Defragment error & gpPB.InsertLeafCell full error (when newDividerRowID varint > old divider varint).
		fullUWide := makeFullUncle(uint32(emptyL))
		// Put a 9-byte rowid in cell 0 of fullUWide? Easier: fill gpFull with 1-byte rowid cells until FreeSpace == 0..6.
		gpFull, gfb, err := tx.Allocate(ctx)
		require.NoError(t, err)
		gfpb := makeInteriorPB(t, format.InteriorTable, gfb, uint32(gpFull), uint32(fullUWide))
		// Use large rowid cell in fullUWide's cell 0 via a fresh fullUBig.
		fullUBig, fub, err := tx.Allocate(ctx)
		require.NoError(t, err)
		fubpb := makeInteriorPB(t, format.InteriorTable, fub, uint32(fullUBig), uint32(emptyL))
		require.NoError(t, fubpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(emptyL), 1<<62).Bytes))
		for fubpb.FreeSpace() >= 7 {
			if err := fubpb.InsertLeafCell(int(fubpb.CellCount()), format.EncodeTableInteriorCell(uint32(emptyL), 1<<62).Bytes); err != nil {
				break
			}
		}
		gfpb = makeInteriorPB(t, format.InteriorTable, gfb, uint32(gpFull), uint32(fullUBig))
		// Fill gpFull leaving 0..6 free bytes; cell 0 has small 1-byte rowid (1), replacing with 9-byte rowid (1<<62) overflows!
		for gfpb.FreeSpace() >= 14 {
			require.NoError(t, gfpb.InsertLeafCell(int(gfpb.CellCount()), format.EncodeTableInteriorCell(uint32(curOK), 1).Bytes))
		}
		// Ensure cell 0 points to curOK and cell 1 points to fullUBig.
		require.NoError(t, gfpb.DeleteCell(0))
		require.NoError(t, gfpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(curOK), 1).Bytes))
		// Replace cell 1's LeftChild with fullUBig by updating bytes at cell pointer 1.
		gfpb.CellBytes(1)[3] = byte(fullUBig)
		// Fill remaining gap so FreeSpace < 14 (newGPCell len 13 + 2 = 15).
		for gfpb.FreeSpace() >= 7 {
			if err := gfpb.InsertLeafCell(int(gfpb.CellCount()), format.EncodeTableInteriorCell(uint32(emptyL), 1).Bytes); err != nil {
				break
			}
		}
		// Corrupt gpFull's cell 2 after verifying InsertLeafCell ErrPageFull in separate tx.
		_, tx2 := newSmallBTreeEnv(t, 512, 0, false)
		e2, e2b, err := tx2.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafTable, e2b, uint32(e2))
		require.NoError(t, err)
		u2, u2b, err := tx2.Allocate(ctx)
		require.NoError(t, err)
		u2pb := makeInteriorPB(t, format.InteriorTable, u2b, uint32(u2), uint32(e2))
		require.NoError(t, u2pb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(e2), 1<<62).Bytes))
		for u2pb.FreeSpace() >= 7 {
			if err := u2pb.InsertLeafCell(int(u2pb.CellCount()), format.EncodeTableInteriorCell(uint32(e2), 1<<62).Bytes); err != nil {
				break
			}
		}
		c2, c2b, err := tx2.Allocate(ctx)
		require.NoError(t, err)
		_ = makeInteriorPB(t, format.InteriorTable, c2b, uint32(c2), uint32(e2))
		gp2, gp2b, err := tx2.Allocate(ctx)
		require.NoError(t, err)
		gp2pb := makeInteriorPB(t, format.InteriorTable, gp2b, uint32(gp2), uint32(u2))
		for gp2pb.FreeSpace() >= 7 {
			require.NoError(t, gp2pb.InsertLeafCell(int(gp2pb.CellCount()), format.EncodeTableInteriorCell(uint32(c2), 1).Bytes))
		}
		// Point cell 1 LeftChild to u2 (so cur=c2 at cell 0, uncle=u2 at cell 1).
		binary.BigEndian.PutUint32(gp2pb.CellBytes(1)[:4], uint32(u2))
		de2 := &Deleter{Tx: tx2, RootPage: gp2, PageSize: 512}
		// Deleting cell 0 (5B) + 2B ptr gives 7B free; inserting newGPCell (13B) + 2B ptr = 15B overflows!
		require.ErrorIs(t, de2.fixEmptyInterior(ctx, []pager.PageNo{gp2, c2}, e2), format.ErrPageFull)

		// Fresh full gp2d with corrupt cell 2 to cover gpPB.Defragment error (restore u2 full state first).
		u2BT, err := format.DecodeBTreePage(u2b, uint32(u2), 0)
		require.NoError(t, err)
		u2PB := format.LoadPageBuilder(u2BT, u2b)
		require.NoError(t, u2PB.Defragment(512, 0))
		require.NoError(t, u2PB.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(e2), 1<<62).Bytes))
		gp2d, gp2db, err := tx2.Allocate(ctx)
		require.NoError(t, err)
		gp2dpb := makeInteriorPB(t, format.InteriorTable, gp2db, uint32(gp2d), uint32(u2))
		for gp2dpb.FreeSpace() >= 7 {
			require.NoError(t, gp2dpb.InsertLeafCell(int(gp2dpb.CellCount()), format.EncodeTableInteriorCell(uint32(c2), 1).Bytes))
		}
		binary.BigEndian.PutUint32(gp2dpb.CellBytes(1)[:4], uint32(u2))
		binary.BigEndian.PutUint16(gp2db[12+2*2:12+2*2+2], 510)
		_ = makeInteriorPB(t, format.InteriorTable, c2b, uint32(c2), uint32(e2))
		require.Error(t, de2.fixEmptyInterior(ctx, []pager.PageNo{gp2d, c2}, e2))

		// Corrupt freelist trunk in a fresh tx (so ensureFreelist reads header bytes [32:40]) -> tx.Free errors.
		wp3, tx3 := newSmallBTreeEnv(t, 512, 0, false)
		e3, e3b, err := tx3.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafTable, e3b, uint32(e3))
		require.NoError(t, err)
		c3, c3b, err := tx3.Allocate(ctx)
		require.NoError(t, err)
		_ = makeInteriorPB(t, format.InteriorTable, c3b, uint32(c3), uint32(e3))
		rF, rFb, err := tx3.Allocate(ctx)
		require.NoError(t, err)
		rFpb := makeInteriorPB(t, format.InteriorTable, rFb, uint32(rF), uint32(e3))
		require.NoError(t, rFpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(c3), 1).Bytes))
		u3, u3b, err := tx3.Allocate(ctx)
		require.NoError(t, err)
		_ = makeInteriorPB(t, format.InteriorTable, u3b, uint32(u3), uint32(e3))
		gp3, gp3b, err := tx3.Allocate(ctx)
		require.NoError(t, err)
		gp3pb := makeInteriorPB(t, format.InteriorTable, gp3b, uint32(gp3), uint32(u3))
		require.NoError(t, gp3pb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(c3), 1).Bytes))
		require.NoError(t, tx3.Commit(ctx))

		tx4, err := wp3.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		defer tx4.Rollback()
		p1Corrupt, err := tx4.DirtyPage(ctx, 1)
		require.NoError(t, err)
		binary.BigEndian.PutUint32(p1Corrupt[32:36], 900)
		binary.BigEndian.PutUint32(p1Corrupt[36:40], 1)
		rF4, err := tx4.DirtyPage(ctx, rF)
		require.NoError(t, err)
		rFBT, err := format.DecodeBTreePage(rF4, uint32(rF), 0)
		require.NoError(t, err)
		de4 := &Deleter{Tx: tx4, RootPage: rF, PageSize: 512}
		require.Error(t, de4.detachAndBalance(ctx, c3, e3, 0, siblingViaCell, rF4, rFBT, []pager.PageNo{rF}))
		require.Error(t, de4.fixEmptyInterior(ctx, []pager.PageNo{gp3, c3}, e3))
	}
}
