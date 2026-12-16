package btree

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/vfs/membuf"
	"github.com/stretchr/testify/require"
)

func newBTreeReviewPager(t *testing.T, autoVacuum bool) (*pager.WriteablePager, *pager.Tx) {
	t.Helper()
	ctx := context.Background()
	mem := membuf.NewRW(4096)
	raw1 := make([]byte, 4096)
	_, err := format.NewLeafPage(format.LeafTable, raw1, 1)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(raw1[28:32], 1)
	if autoVacuum {
		binary.BigEndian.PutUint32(raw1[52:56], 1) // largestRootPgno != 0 enables ptrmap
		binary.BigEndian.PutUint32(raw1[64:68], 0)
	}
	_, err = mem.WriteAt(ctx, raw1, 0)
	require.NoError(t, err)

	wp, err := pager.NewWithWAL(mem, 4096, 0, pager.WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wp.Close(ctx) })
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	return wp, tx
}

func makeInteriorPB(t *testing.T, pt format.PageType, raw []byte, pgno, rightMost uint32) *format.PageBuilder {
	t.Helper()
	clear(raw)
	raw[0] = byte(pt)
	binary.BigEndian.PutUint16(raw[5:7], uint16(len(raw)))
	binary.BigEndian.PutUint32(raw[8:12], rightMost)
	bt, err := format.DecodeBTreePage(raw, pgno, 0)
	require.NoError(t, err)
	return format.LoadPageBuilder(bt, raw)
}

func TestBTree_TableCursorLastEmptyRightLeafAndCycleDepth(t *testing.T) {
	ctx := context.Background()
	_, tx := newBTreeReviewPager(t, false)

	// Build a 3-level table B-Tree where rightmost leaf is empty so Last()
	// must backtrack into the left child and descend its right spine (cursor.go:322-364).
	leftLeaf, lb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	lpb, err := format.NewLeafPage(format.LeafTable, lb, uint32(leftLeaf))
	require.NoError(t, err)
	p := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 77}})
	require.NoError(t, lpb.InsertLeafCell(0, format.EncodeTableLeafCell(77, uint64(len(p)), p, 0).Bytes))

	emptyLeaf, eb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafTable, eb, uint32(emptyLeaf))
	require.NoError(t, err)

	midInt, mb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	mpb := makeInteriorPB(t, format.InteriorTable, mb, uint32(midInt), uint32(leftLeaf))
	require.NoError(t, mpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(leftLeaf), 50).Bytes))

	rootInt, rb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	rpb := makeInteriorPB(t, format.InteriorTable, rb, uint32(rootInt), uint32(emptyLeaf))
	require.NoError(t, rpb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(midInt), 80).Bytes))

	cur := NewTableCursor(tx.AsReader(), rootInt)
	require.NoError(t, cur.Last(ctx))
	require.True(t, cur.Valid())
	require.Equal(t, int64(77), cur.RowID())
	require.NoError(t, cur.Close())

	// Cyclic table B-Tree hits maxBTreeDepth (ErrInvalidRoot) on First, Last, SeekRowID.
	cycPg, cycBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	ipb := makeInteriorPB(t, format.InteriorTable, cycBuf, uint32(cycPg), uint32(cycPg))
	require.NoError(t, ipb.InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(cycPg), 10).Bytes))

	cCyc := NewTableCursor(tx.AsReader(), cycPg)
	require.ErrorIs(t, cCyc.First(ctx), ErrInvalidRoot)
	require.ErrorIs(t, cCyc.Last(ctx), ErrInvalidRoot)
	require.ErrorIs(t, cCyc.SeekRowID(ctx, 5), ErrInvalidRoot)

	// Cyclic index B-Tree hits maxBTreeDepth on First, SeekGE, Delete.
	cycIdx, cycIdxBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	iipb := makeInteriorPB(t, format.InteriorIndex, cycIdxBuf, uint32(cycIdx), uint32(cycIdx))
	keyRec := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 10}, {Kind: format.ValueInt, Int: 1}})
	require.NoError(t, iipb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(cycIdx), uint64(len(keyRec)), keyRec, 0).Bytes))

	ic := NewIndexCursor(tx.AsReader(), cycIdx)
	require.ErrorIs(t, ic.First(ctx), ErrInvalidRoot)
	require.ErrorIs(t, ic.SeekGE(ctx, []format.Value{{Kind: format.ValueInt, Int: 5}}), ErrInvalidRoot)
	delIdx := &IndexDeleter{Tx: tx, RootPage: cycIdx, PageSize: 4096}
	require.ErrorIs(t, delIdx.Delete(ctx, format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 5}, {Kind: format.ValueInt, Int: 1}})), ErrInvalidRoot)
}

func TestBTree_IndexDeleteEmptyLeafPromoteAndEmptyLeafNext(t *testing.T) {
	ctx := context.Background()
	_, tx := newBTreeReviewPager(t, false)

	// Hand-craft a 3-level index B-Tree:
	//   root (interior) -> cell(key=50, left=mid) , rightMost=rightLeaf(key=60)
	//   mid  (interior) -> cell(key=30, left=leftLeaf(key=20)), rightMost=emptyLeaf(0 cells!)
	leftLeaf, lb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	lpb, err := format.NewLeafPage(format.LeafIndex, lb, uint32(leftLeaf))
	require.NoError(t, err)
	k20 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 20}, {Kind: format.ValueInt, Int: 2}})
	require.NoError(t, lpb.InsertLeafCell(0, format.EncodeIndexLeafCell(uint64(len(k20)), k20, 0).Bytes))

	emptyLeaf, eb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, eb, uint32(emptyLeaf))
	require.NoError(t, err)

	rightLeaf, rb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	rpb, err := format.NewLeafPage(format.LeafIndex, rb, uint32(rightLeaf))
	require.NoError(t, err)
	k60 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 60}, {Kind: format.ValueInt, Int: 6}})
	require.NoError(t, rpb.InsertLeafCell(0, format.EncodeIndexLeafCell(uint64(len(k60)), k60, 0).Bytes))

	midPg, mb, err := tx.Allocate(ctx)
	require.NoError(t, err)
	mpb := makeInteriorPB(t, format.InteriorIndex, mb, uint32(midPg), uint32(emptyLeaf))
	k30 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 30}, {Kind: format.ValueInt, Int: 3}})
	require.NoError(t, mpb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(leftLeaf), uint64(len(k30)), k30, 0).Bytes))

	rootPg, rootBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	rootPB := makeInteriorPB(t, format.InteriorIndex, rootBuf, uint32(rootPg), uint32(rightLeaf))
	k50 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 50}, {Kind: format.ValueInt, Int: 5}})
	require.NoError(t, rootPB.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(midPg), uint64(len(k50)), k50, 0).Bytes))

	// First scan with IndexCursor through the empty leaf to hit advancePastLeaf (index_cursor.go:351).
	ic := NewIndexCursor(tx.AsReader(), rootPg)
	require.NoError(t, ic.First(ctx))
	var keys []int64
	for ic.Valid() {
		keys = append(keys, ic.Key().Values[0].Int)
		require.NoError(t, ic.Next(ctx))
	}
	require.Equal(t, []int64{20, 30, 50, 60}, keys)
	require.NoError(t, ic.Close())

	// Delete interior key=50 -> promotes key=30 from midPg and frees emptyLeaf!
	del := &IndexDeleter{Tx: tx, RootPage: rootPg, PageSize: 4096}
	require.NoError(t, del.Delete(ctx, k50))

	ic2 := NewIndexCursor(tx.AsReader(), rootPg)
	require.NoError(t, ic2.First(ctx))
	keys = nil
	for ic2.Valid() {
		keys = append(keys, ic2.Key().Values[0].Int)
		require.NoError(t, ic2.Next(ctx))
	}
	require.Equal(t, []int64{20, 30, 60}, keys)
}

func TestBTree_OverflowMergePtrmapsAndHelpers(t *testing.T) {
	ctx := context.Background()
	_, tx := newBTreeReviewPager(t, true)

	// 1. chooseByteSplit fallback when liftDivider=true exceeds maxHalf.
	sizes := []int{500, 500, 500, 500}
	mid := chooseByteSplit(sizes, true, 100)
	require.GreaterOrEqual(t, mid, 1)

	// 2. updateMovedPageChildPtrmaps on page 1 (hdrOff=100), LeafTable/InteriorTable/LeafIndex/InteriorIndex,
	//    plus corrupt pages and canceled ctx.
	p1 := make([]byte, 4096)
	_, err := format.NewLeafPage(format.LeafTable, p1, 1)
	require.NoError(t, err)
	require.NoError(t, updateMovedPageChildPtrmaps(ctx, tx, 1, p1, 4096, 0))

	bad := make([]byte, 4096)
	bad[0] = 0x77
	require.Error(t, updateMovedPageChildPtrmaps(ctx, tx, 2, bad, 4096, 0))

	badCell := make([]byte, 4096)
	badCell[0] = byte(format.LeafTable)
	binary.BigEndian.PutUint16(badCell[3:5], 1)
	binary.BigEndian.PutUint16(badCell[8:10], 4095)
	require.Error(t, updateMovedPageChildPtrmaps(ctx, tx, 2, badCell, 4096, 0))

	for _, pt := range []format.PageType{format.LeafTable, format.InteriorTable, format.LeafIndex, format.InteriorIndex} {
		p := make([]byte, 4096)
		p[0] = byte(pt)
		binary.BigEndian.PutUint16(p[3:5], 1)
		ptrOff := 8
		if pt.IsInterior() {
			ptrOff = 12
		}
		binary.BigEndian.PutUint16(p[ptrOff:ptrOff+2], 4094)
		p[4094] = 0xFF
		p[4095] = 0xFF
		require.Error(t, updateMovedPageChildPtrmaps(ctx, tx, 2, p, 4096, 0))
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()

	lt := make([]byte, 4096)
	ltpb, err := format.NewLeafPage(format.LeafTable, lt, 3)
	require.NoError(t, err)
	require.NoError(t, ltpb.InsertLeafCell(0, format.EncodeTableLeafCell(1, 5000, make([]byte, 50), 9).Bytes))
	require.Error(t, updateMovedPageChildPtrmaps(canceled, tx, 3, lt, 4096, 0))

	it := make([]byte, 4096)
	itpb := makeInteriorPB(t, format.InteriorTable, it, 3, 10)
	require.NoError(t, itpb.InsertLeafCell(0, format.EncodeTableInteriorCell(8, 1).Bytes))
	require.Error(t, updateMovedPageChildPtrmaps(canceled, tx, 3, it, 4096, 0))

	itRM := make([]byte, 4096)
	_ = makeInteriorPB(t, format.InteriorTable, itRM, 3, 10)
	require.Error(t, updateMovedPageChildPtrmaps(canceled, tx, 3, itRM, 4096, 0))

	li := make([]byte, 4096)
	lipb, err := format.NewLeafPage(format.LeafIndex, li, 3)
	require.NoError(t, err)
	require.NoError(t, lipb.InsertLeafCell(0, format.EncodeIndexLeafCell(5000, make([]byte, 50), 9).Bytes))
	require.Error(t, updateMovedPageChildPtrmaps(canceled, tx, 3, li, 4096, 0))

	ii := make([]byte, 4096)
	iipb := makeInteriorPB(t, format.InteriorIndex, ii, 3, 10)
	require.NoError(t, iipb.InsertLeafCell(0, format.EncodeIndexInteriorCell(8, 5000, make([]byte, 50), 9).Bytes))
	require.Error(t, updateMovedPageChildPtrmaps(canceled, tx, 3, ii, 4096, 0))

	require.Error(t, freeOverflowPages(canceled, tx, 3))

	// 3. Leaf merge moving an overflow cell into its sibling (updates ptrmap for overflow1).
	tblRoot, tblBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafTable, tblBuf, uint32(tblRoot))
	require.NoError(t, err)
	ins := &SplittingInserter{Tx: tx, RootPage: tblRoot, PageSize: 4096}
	small := bytes.Repeat([]byte("a"), 300)
	big := bytes.Repeat([]byte("B"), 5000)
	for i := int64(1); i <= 25; i++ {
		if i == 25 {
			require.NoError(t, ins.Insert(ctx, i, big))
		} else {
			require.NoError(t, ins.Insert(ctx, i, small))
		}
	}
	del := &Deleter{Tx: tx, RootPage: tblRoot, PageSize: 4096}
	for i := int64(1); i <= 23; i++ {
		require.NoError(t, del.Delete(ctx, i))
	}
}

func TestBTree_IndexCursorFindLE(t *testing.T) {
	ctx := context.Background()
	_, tx := newBTreeReviewPager(t, false)

	// Invalid root (0) and non-index page errors.
	_, _, err := NewIndexCursor(tx.AsReader(), 0).FindLE(ctx, []format.Value{{Kind: format.ValueInt, Int: 1}})
	require.ErrorIs(t, err, ErrInvalidRoot)
	_, _, err = NewIndexCursor(tx.AsReader(), 1).FindLE(ctx, []format.Value{{Kind: format.ValueInt, Int: 1}})
	require.ErrorIs(t, err, ErrNotIndexBTree)

	// Multi-level index tree (insert enough keys to force interior splits).
	rootPg, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, buf, uint32(rootPg))
	require.NoError(t, err)

	// Empty index returns ok=false.
	ic := NewIndexCursor(tx.AsReader(), rootPg)
	_, ok, err := ic.FindLE(ctx, []format.Value{{Kind: format.ValueInt, Int: 10}})
	require.NoError(t, err)
	require.False(t, ok)

	ins := &IndexInserter{Tx: tx, RootPage: rootPg, PageSize: 4096}
	pad := bytes.Repeat([]byte("p"), 120)
	for i := int64(2); i <= 200; i += 2 {
		payload := format.EncodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: i},
			{Kind: format.ValueBlob, Bytes: pad},
		})
		require.NoError(t, ins.Insert(ctx, payload))
	}

	// Below minimum -> not found.
	_, ok, err = ic.FindLE(ctx, []format.Value{{Kind: format.ValueInt, Int: 1}})
	require.NoError(t, err)
	require.False(t, ok)

	// Exact matches and in-between values across leaf & interior boundaries.
	for _, tc := range []struct {
		query int64
		want  int64
	}{
		{2, 2},
		{3, 2},
		{50, 50},
		{51, 50},
		{100, 100},
		{101, 100},
		{200, 200},
		{999, 200},
	} {
		rec, found, err := ic.FindLE(ctx, []format.Value{{Kind: format.ValueInt, Int: tc.query}})
		require.NoError(t, err)
		require.True(t, found, "query=%d", tc.query)
		require.Equal(t, tc.want, rec.Values[0].Int, "query=%d", tc.query)
	}

	// Overflow payload key in leaf index exercises decodeCellRecord AssemblePayload callback.
	ovRoot, ovBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafIndex, ovBuf, uint32(ovRoot))
	require.NoError(t, err)
	ovIns := &IndexInserter{Tx: tx, RootPage: ovRoot, PageSize: 4096}
	bigBlob := bytes.Repeat([]byte("Z"), 5000)
	require.NoError(t, ovIns.Insert(ctx, format.EncodeRecord([]format.Value{
		{Kind: format.ValueInt, Int: 42},
		{Kind: format.ValueBlob, Bytes: bigBlob},
	})))
	ovRec, found, err := NewIndexCursor(tx.AsReader(), ovRoot).FindLE(ctx, []format.Value{{Kind: format.ValueInt, Int: 42}})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(42), ovRec.Values[0].Int)
	require.Len(t, ovRec.Values[1].Bytes, 5000)

	// Synthetic pager error/corruption coverage for FindLE & decodeCellRecord.
	mp := &mapPager{pageSize: 4096, pages: map[pager.PageNo][]byte{}}
	// 1. readBTreePage error (missing root page).
	_, _, err = NewIndexCursor(mp, 2).FindLE(ctx, []format.Value{{Kind: format.ValueInt, Int: 1}})
	require.Error(t, err)

	// 2. Corrupt leaf cell triggers searchBound error (L476) and DecodeIndexLeafCell error (L532).
	corruptLeaf := make([]byte, 4096)
	corruptLeaf[0] = byte(format.LeafIndex)
	binary.BigEndian.PutUint16(corruptLeaf[3:5], 1)
	binary.BigEndian.PutUint16(corruptLeaf[5:7], 4095)
	binary.BigEndian.PutUint16(corruptLeaf[8:10], 4095)
	corruptLeaf[4095] = 0xFF
	mp.pages[2] = corruptLeaf
	_, _, err = NewIndexCursor(mp, 2).FindLE(ctx, []format.Value{{Kind: format.ValueInt, Int: 1}})
	require.Error(t, err)
	btCorruptLeaf, err := format.DecodeBTreePage(corruptLeaf, 2, 0)
	require.NoError(t, err)
	_, _, err = NewIndexCursor(mp, 2).decodeCellRecord(ctx, btCorruptLeaf, 99) // bad cellIdx -> CellSlice error
	require.Error(t, err)
	_, _, err = NewIndexCursor(mp, 2).decodeCellRecord(ctx, btCorruptLeaf, 0) // DecodeIndexLeafCell error
	require.Error(t, err)

	// 3. Leaf cell with missing overflow page -> AssemblePayload error.
	ovLeaf := make([]byte, 4096)
	ovLPB, err := format.NewLeafPage(format.LeafIndex, ovLeaf, 3)
	require.NoError(t, err)
	ovInlineLen, _ := format.PayloadSplit(format.LeafIndex, 4096, 0, 5000)
	require.NoError(t, ovLPB.InsertLeafCell(0, format.EncodeIndexLeafCell(5000, make([]byte, ovInlineLen), 999).Bytes))
	mp.pages[3] = ovLeaf
	btOvLeaf, err := format.DecodeBTreePage(ovLeaf, 3, 0)
	require.NoError(t, err)
	_, _, err = NewIndexCursor(mp, 3).decodeCellRecord(ctx, btOvLeaf, 0)
	require.Error(t, err)

	// Corrupt record bytes in leaf cell -> DecodeRecord error.
	badRecLeaf := make([]byte, 4096)
	brPB, err := format.NewLeafPage(format.LeafIndex, badRecLeaf, 4)
	require.NoError(t, err)
	require.NoError(t, brPB.InsertLeafCell(0, format.EncodeIndexLeafCell(2, []byte{0xFF, 0xFF}, 0).Bytes))
	mp.pages[4] = badRecLeaf
	btBadRec, err := format.DecodeBTreePage(badRecLeaf, 4, 0)
	require.NoError(t, err)
	_, _, err = NewIndexCursor(mp, 4).decodeCellRecord(ctx, btBadRec, 0)
	require.Error(t, err)

	// 4. Interior index page edge cases:
	//    a) Corrupt interior cell in decodeCellRecord.
	badInt := make([]byte, 4096)
	badInt[0] = byte(format.InteriorIndex)
	binary.BigEndian.PutUint16(badInt[3:5], 1)
	binary.BigEndian.PutUint16(badInt[5:7], 4094)
	binary.BigEndian.PutUint16(badInt[12:14], 4094)
	badInt[4094] = 0xFF
	badInt[4095] = 0xFF
	btBadInt, err := format.DecodeBTreePage(badInt, 7, 0)
	require.NoError(t, err)
	_, _, err = NewIndexCursor(mp, 7).decodeCellRecord(ctx, btBadInt, 0)
	require.Error(t, err)

	//    b) Interior page with pgno == 0 (RightMost == 0 and LeftChild == 0) returns best, hasBest, nil.
	intZero := make([]byte, 4096)
	intZeroPB := makeInteriorPB(t, format.InteriorIndex, intZero, 8, 0)
	k10 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 10}})
	require.NoError(t, intZeroPB.InsertLeafCell(0, format.EncodeIndexInteriorCell(0, uint64(len(k10)), k10, 0).Bytes))
	mp.pages[8] = intZero
	recZ, okZ, err := NewIndexCursor(mp, 8).FindLE(ctx, []format.Value{{Kind: format.ValueInt, Int: 20}})
	require.NoError(t, err)
	require.True(t, okZ)
	require.Equal(t, int64(10), recZ.Values[0].Int)
	_, okZ2, err := NewIndexCursor(mp, 8).FindLE(ctx, []format.Value{{Kind: format.ValueInt, Int: 5}})
	require.NoError(t, err)
	require.False(t, okZ2)

	//    c) Cyclic interior page (RightMost = 10 -> self) exceeds maxBTreeDepth -> ErrInvalidRoot.
	intCycle := make([]byte, 4096)
	_ = makeInteriorPB(t, format.InteriorIndex, intCycle, 10, 10)
	mp.pages[10] = intCycle
	_, _, err = NewIndexCursor(mp, 10).FindLE(ctx, []format.Value{{Kind: format.ValueInt, Int: 1}})
	require.ErrorIs(t, err, ErrInvalidRoot)
}

func TestSplittingInserter_ThreeLevelRightmostLeaf(t *testing.T) {
	ctx := context.Background()
	mem := membuf.NewRW(512)
	raw1 := make([]byte, 512)
	_, err := format.NewLeafPage(format.LeafTable, raw1, 1)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(raw1[28:32], 1)
	_, err = mem.WriteAt(ctx, raw1, 0)
	require.NoError(t, err)
	wp, err := pager.NewWithWAL(mem, 512, 0, pager.WriteOpts{DirectWrite: true})
	require.NoError(t, err)
	defer wp.Close(ctx)
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	defer tx.Rollback()

	rootPg, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafTable, buf, uint32(rootPg))
	require.NoError(t, err)
	ins := &SplittingInserter{Tx: tx, RootPage: rootPg, PageSize: 512}
	payload := bytes.Repeat([]byte("x"), 180)
	// Insert enough sequential rows to force root -> interior -> leaf (len(cachedAncestors) >= 2).
	for i := int64(1); i <= 400; i++ {
		require.NoError(t, ins.Insert(ctx, i, payload))
	}
	require.GreaterOrEqual(t, len(ins.cachedAncestors), 2)
}

func TestBTree_FindTableInteriorChildEdges(t *testing.T) {
	ctx := context.Background()
	_, tx := newBTreeReviewPager(t, false)

	// Empty interior page returns RightMost directly.
	empty := &format.BTreePage{Type: format.InteriorTable, CellCount: 0, RightMost: 9}
	child, err := findTableInteriorChild(empty, 1)
	require.NoError(t, err)
	require.Equal(t, uint32(9), child)

	// Out-of-range index returns error from CellSlice inside decodeInteriorCell.
	_, err = decodeInteriorCell(empty, -1)
	require.Error(t, err)

	// Truncated last cell returns error from DecodeTableInteriorCell.
	truncLast := &format.BTreePage{
		Type:         format.InteriorTable,
		CellCount:    1,
		CellPointers: []uint16{4094},
		Raw:          make([]byte, 4096),
		PageSize:     4096,
		RightMost:    9,
	}
	_, err = findTableInteriorChild(truncLast, 1)
	require.Error(t, err)

	// Valid last cell with corrupt mid cell exercises binary-search error return.
	raw := make([]byte, 4096)
	lastCell := format.EncodeTableInteriorCell(4, 100).Bytes
	copy(raw[4000:], lastCell)
	// Cell 0 points near end of page with <5 bytes so DecodeTableInteriorCell fails.
	btMidErr := &format.BTreePage{
		Type:         format.InteriorTable,
		CellCount:    2,
		CellPointers: []uint16{4094, 4000},
		Raw:          raw,
		PageSize:     4096,
		RightMost:    9,
	}
	_, err = findTableInteriorChild(btMidErr, 50)
	require.Error(t, err)

	// Corrupt interior root page causes SplittingInserter.Insert -> descend -> findTableInteriorChild error.
	badRoot, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	buf[0] = byte(format.InteriorTable)
	binary.BigEndian.PutUint16(buf[3:5], 1)    // 1 cell
	binary.BigEndian.PutUint16(buf[5:7], 4094) // cell content start
	binary.BigEndian.PutUint32(buf[8:12], 9)   // rightmost
	binary.BigEndian.PutUint16(buf[12:14], 4094)
	ins := &SplittingInserter{Tx: tx, RootPage: badRoot, PageSize: 4096}
	require.Error(t, ins.Insert(ctx, 1, []byte("x")))
}

type mapPager struct {
	pageSize int
	pages    map[pager.PageNo][]byte
}

func (m *mapPager) PageSize() int   { return m.pageSize }
func (m *mapPager) UsableSize() int { return m.pageSize }
func (m *mapPager) PageCount(context.Context) (pager.PageNo, error) {
	return pager.PageNo(len(m.pages)), nil
}
func (m *mapPager) DataVersion(context.Context) (int64, error) { return 1, nil }
func (m *mapPager) ReadPage(_ context.Context, pgno pager.PageNo) ([]byte, error) {
	p, ok := m.pages[pgno]
	if !ok {
		return nil, pager.ErrPageOutOfRange
	}
	return p, nil
}
func (m *mapPager) Close(context.Context) error { return nil }
