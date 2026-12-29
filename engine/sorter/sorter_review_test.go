package sorter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/vfs/membuf"
	"github.com/stretchr/testify/require"
)

func newReviewPagerTx(t *testing.T) (*pager.WriteablePager, *pager.Tx) {
	t.Helper()
	ctx := context.Background()
	mem := membuf.NewRW(4096)
	raw1 := make([]byte, 4096)
	_, err := format.NewLeafPage(format.LeafTable, raw1, 1)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(raw1[28:32], 1)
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

func makeInteriorPage(t *testing.T, pt format.PageType, raw []byte, pgno, rightMost uint32) *format.PageBuilder {
	t.Helper()
	clear(raw)
	raw[0] = byte(pt)
	binary.BigEndian.PutUint16(raw[5:7], uint16(len(raw)))
	binary.BigEndian.PutUint32(raw[8:12], rightMost)
	bt, err := format.DecodeBTreePage(raw, pgno, 0)
	require.NoError(t, err)
	return format.LoadPageBuilder(bt, raw)
}

func makeSpilledCursorRun(t *testing.T, tx *pager.Tx, payload []byte) *run {
	t.Helper()
	ctx := context.Background()
	rootPg, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	pb, err := format.NewLeafPage(format.LeafTable, buf, uint32(rootPg))
	require.NoError(t, err)
	cw := format.EncodeTableLeafCell(1, uint64(len(payload)), payload, 0)
	require.NoError(t, pb.InsertLeafCell(0, cw.Bytes))
	cur := btree.NewTableCursor(tx.AsReader(), rootPg)
	require.NoError(t, cur.First(ctx))
	return &run{cursor: cur, rootPgno: rootPg}
}

func TestSorter_CorruptSpillAndFreeTempTreeEdges(t *testing.T) {
	ctx := context.Background()
	_, tx := newReviewPagerTx(t)

	// 1. Corrupt spilled record decode / short record / OOB keyCount via Sort & Next.
	badRec := []byte{0xFF, 0xFF} // invalid record header
	rBad := makeSpilledCursorRun(t, tx, badRec)
	_, err := rBad.peek()
	require.Error(t, err)

	shortRec := format.EncodeRecord([]format.Value{{Kind: format.ValueText, Bytes: []byte("not-int")}})
	rShort := makeSpilledCursorRun(t, tx, shortRec)
	_, err = rShort.peek()
	require.Error(t, err)

	oobKeyRec := format.EncodeRecord([]format.Value{
		{Kind: format.ValueInt, Int: 99},
		{Kind: format.ValueBlob, Bytes: []byte("p")},
	})
	rOOB := makeSpilledCursorRun(t, tx, oobKeyRec)
	_, err = rOOB.peek()
	require.Error(t, err)

	// Sort error when multi-run heap init peek fails.
	sErrSort := New(tx, 4096, 0, 1024)
	sErrSort.runs = []*run{rBad, rShort}
	require.Error(t, sErrSort.Sort(ctx))

	// Next single-run error when peek fails.
	sErrNext1 := New(tx, 4096, 0, 1024)
	sErrNext1.runs = []*run{rShort}
	sErrNext1.merging = true
	_, err = sErrNext1.Next(ctx)
	require.Error(t, err)

	// Next multi-run error when advancing exposes corrupt second row.
	goodRec := format.EncodeRecord([]format.Value{
		{Kind: format.ValueInt, Int: 1},
		{Kind: format.ValueInt, Int: 10},
		{Kind: format.ValueBlob, Bytes: []byte("ok")},
	})
	rootPg, buf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	pb, err := format.NewLeafPage(format.LeafTable, buf, uint32(rootPg))
	require.NoError(t, err)
	cw1 := format.EncodeTableLeafCell(1, uint64(len(goodRec)), goodRec, 0)
	cw2 := format.EncodeTableLeafCell(2, uint64(len(badRec)), badRec, 0)
	require.NoError(t, pb.InsertLeafCell(0, cw1.Bytes))
	require.NoError(t, pb.InsertLeafCell(1, cw2.Bytes))
	cur2 := btree.NewTableCursor(tx.AsReader(), rootPg)
	require.NoError(t, cur2.First(ctx))
	sErrNext2 := New(tx, 4096, 0, 1024)
	sErrNext2.runs = []*run{{cursor: cur2, rootPgno: rootPg}, {entries: []Entry{{Key: []format.Value{{Kind: format.ValueInt, Int: 20}}}}}}
	require.NoError(t, sErrNext2.Sort(ctx))
	_, err = sErrNext2.Next(ctx) // pops row 1, advances to corrupt row 2 -> peek fails!
	require.Error(t, err)

	// 2. freeTempTree edges: pgno<=1 skip, duplicate/visited skip, cyclic overflow, corrupt pages, canceled ctx.
	s := New(tx, 4096, 0, 1024)
	require.NoError(t, s.freeTempTree(ctx, 1)) // pgno <= 1 skipped

	// Multi-page spilled tree with overflow + cycle check.
	ovPg, ovBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(ovBuf[0:4], uint32(ovPg)) // cyclic overflow self-loop -> hits visited break!
	leafPg, leafBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	lpb, err := format.NewLeafPage(format.LeafTable, leafBuf, uint32(leafPg))
	require.NoError(t, err)
	_, ovBytes := format.TableLeafCellSize(1, 5000, 4096, 0)
	bigInline := make([]byte, 5000-int(ovBytes))
	lcw := format.EncodeTableLeafCell(1, 5000, bigInline, uint32(ovPg))
	require.NoError(t, lpb.InsertLeafCell(0, lcw.Bytes))

	intPg, intBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	ipb := makeInteriorPage(t, format.InteriorTable, intBuf, uint32(intPg), uint32(leafPg))
	icw := format.EncodeTableInteriorCell(uint32(leafPg), 1) // same child twice -> hits visited skip!
	require.NoError(t, ipb.InsertLeafCell(0, icw.Bytes))
	require.NoError(t, s.freeTempTree(ctx, intPg))

	// Corrupt page decode error & Close propagating firstErr.
	badPg, badBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	badBuf[0] = 0x99 // invalid btree page type
	sClose := New(tx, 4096, 0, 1024)
	sClose.runs = []*run{{rootPgno: badPg}}
	require.Error(t, sClose.Close(ctx))

	// Corrupt DecodeTableInteriorCell / DecodeTableLeafCell (valid CellContentStart so DecodeBTreePage succeeds).
	cIntPg, cIntBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	clear(cIntBuf)
	cIntBuf[0] = byte(format.InteriorTable)
	binary.BigEndian.PutUint16(cIntBuf[3:5], 1)
	binary.BigEndian.PutUint16(cIntBuf[5:7], 4093)
	binary.BigEndian.PutUint16(cIntBuf[12:14], 4093) // 3 bytes -> DecodeTableInteriorCell error
	require.Error(t, s.freeTempTree(ctx, cIntPg))

	cLeafPg, cLeafBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	clear(cLeafBuf)
	cLeafBuf[0] = byte(format.LeafTable)
	binary.BigEndian.PutUint16(cLeafBuf[3:5], 1)
	binary.BigEndian.PutUint16(cLeafBuf[5:7], 4094)
	binary.BigEndian.PutUint16(cLeafBuf[8:10], 4094)
	cLeafBuf[4094] = 0xFF
	cLeafBuf[4095] = 0xFF // bad varint -> DecodeTableLeafCell error
	require.Error(t, s.freeTempTree(ctx, cLeafPg))

	// Missing root page (L334) and missing overflow page (L377).
	require.Error(t, s.freeTempTree(ctx, pager.PageNo(999)))
	ovMissLeaf, ovMissBuf, err := tx.Allocate(ctx)
	require.NoError(t, err)
	ompb, err := format.NewLeafPage(format.LeafTable, ovMissBuf, uint32(ovMissLeaf))
	require.NoError(t, err)
	require.NoError(t, ompb.InsertLeafCell(0, format.EncodeTableLeafCell(1, 5000, bigInline, 999).Bytes))
	require.Error(t, s.freeTempTree(ctx, ovMissLeaf))

	// spill temp insert error cleans up temp tree by setting tiny pageSize so insert fails.
	sBadSpill := New(tx, 50, 0, 1)
	sBadSpill.entries = []Entry{{Key: []format.Value{{Kind: format.ValueInt, Int: 1}}, Payload: make([]byte, 200)}}
	require.Error(t, sBadSpill.spill(ctx))

	// tx.Free error in freeTempTree via read-only tx on a valid leaf page.
	wp2, tx2 := newReviewPagerTx(t)
	okPg2, okBuf2, err := tx2.Allocate(ctx)
	require.NoError(t, err)
	_, err = format.NewLeafPage(format.LeafTable, okBuf2, uint32(okPg2))
	require.NoError(t, err)
	require.NoError(t, tx2.Commit(ctx))
	roTx, err := wp2.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	defer roTx.Rollback()
	require.Error(t, New(roTx, 4096, 0, 1024).freeTempTree(ctx, okPg2))
}

func TestSorter_DiskSpillAndErrors(t *testing.T) {
	ctx := context.Background()
	// Default memLimit when <= 0.
	sDef := NewDisk(0)
	require.Equal(t, DefaultMemLimit, sDef.memLimit)
	require.NoError(t, sDef.Close(ctx))

	// Tiny memLimit forces multiple sequential disk runs on real OS temp file.
	s := NewDisk(200)
	s.SetKeyOrders([]KeyOrder{{Desc: true}})
	for i := 0; i < 40; i++ {
		val := int64((i * 17) % 40)
		require.NoError(t, s.Insert(ctx, Entry{
			Key:     []format.Value{{Kind: format.ValueInt, Int: val}},
			Payload: []byte{byte(val)},
		}))
	}
	require.NotNil(t, s.tempFile, "must spill to real OS temp file")
	tempPath := s.tempFile.Name()
	st, err := os.Stat(tempPath)
	require.NoError(t, err)
	require.Greater(t, st.Size(), int64(0))
	require.Greater(t, len(s.runs), 2)

	require.NoError(t, s.Sort(ctx))
	var got []int64
	for {
		e, err := s.Next(ctx)
		require.NoError(t, err)
		if e == nil {
			break
		}
		got = append(got, e.Key[0].Int)
	}
	require.Len(t, got, 40)
	for i := 1; i < len(got); i++ {
		require.GreaterOrEqual(t, got[i-1], got[i])
	}
	require.NoError(t, s.Close(ctx))
	_, err = os.Stat(tempPath)
	require.True(t, os.IsNotExist(err), "Close must delete temp spill file")

	// Corrupt disk run streams: truncated header, truncated record, invalid record payload.
	rTruncHdr := &run{diskReader: bufio.NewReader(bytes.NewReader([]byte{0, 1}))}
	require.Error(t, rTruncHdr.advance(ctx))
	rTruncRec := &run{diskReader: bufio.NewReader(bytes.NewReader([]byte{0, 0, 0, 10, 1, 2}))}
	require.Error(t, rTruncRec.advance(ctx))
	rBadRec := &run{diskReader: bufio.NewReader(bytes.NewReader([]byte{0, 0, 0, 2, 0xFF, 0xFF}))}
	require.Error(t, rBadRec.advance(ctx))

	// spillDisk error paths: closed tempFile (seek error), read-only tempFile (flush error), bad TMPDIR (CreateTemp error).
	fClosed, err := os.CreateTemp(t.TempDir(), "closed-*.tmp")
	require.NoError(t, err)
	require.NoError(t, fClosed.Close())
	sSeekErr := NewDisk(1)
	sSeekErr.tempFile = fClosed
	sSeekErr.entries = []Entry{{Key: []format.Value{{Kind: format.ValueInt, Int: 1}}, Payload: []byte("a")}}
	require.Error(t, sSeekErr.spillDisk(ctx))

	roPath := filepath.Join(t.TempDir(), "ro.tmp")
	require.NoError(t, os.WriteFile(roPath, nil, 0o600))
	fRO, err := os.Open(roPath)
	require.NoError(t, err)
	defer fRO.Close()
	sFlushErr := NewDisk(1)
	sFlushErr.tempFile = fRO
	sFlushErr.entries = []Entry{{Key: []format.Value{{Kind: format.ValueInt, Int: 1}}, Payload: []byte("a")}}
	require.Error(t, sFlushErr.spillDisk(ctx))

	// Write-only tempFile succeeds on Write+Flush but fails r.advance ReadAt.
	woPath := filepath.Join(t.TempDir(), "wo.tmp")
	fWO, err := os.OpenFile(woPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	require.NoError(t, err)
	defer fWO.Close()
	sAdvErr := NewDisk(1)
	sAdvErr.tempFile = fWO
	sAdvErr.entries = []Entry{{Key: []format.Value{{Kind: format.ValueInt, Int: 1}}, Payload: []byte("a")}}
	require.Error(t, sAdvErr.spillDisk(ctx))

	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing-dir"))
	sTmpErr := NewDisk(1)
	sTmpErr.entries = []Entry{{Key: []format.Value{{Kind: format.ValueInt, Int: 1}}, Payload: []byte("a")}}
	require.Error(t, sTmpErr.spillDisk(ctx))
}

func TestSorter_SpilledEntriesSurviveCloseAndReuse(t *testing.T) {
	ctx := context.Background()
	wp, tx := newReviewPagerTx(t)
	wp.SetSecureDelete(true)

	s := New(tx, 4096, 0, 64)
	for i := 5; i >= 1; i-- {
		payload := bytes.Repeat([]byte{byte('A' + i)}, 40)
		require.NoError(t, s.Insert(ctx, Entry{
			Key:     []format.Value{{Kind: format.ValueInt, Int: int64(i)}},
			Payload: payload,
		}))
	}
	require.NoError(t, s.Sort(ctx))
	var out []Entry
	for {
		e, err := s.Next(ctx)
		require.NoError(t, err)
		if e == nil {
			break
		}
		out = append(out, *e)
	}
	require.NoError(t, s.Close(ctx))
	// Reallocate pages from freelist and overwrite them to confirm returned slices were cloned.
	for range 4 {
		_, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		for j := range buf {
			buf[j] = 0xFF
		}
	}
	require.Len(t, out, 5)
	for idx, e := range out {
		wantByte := byte('A' + idx + 1)
		require.Equal(t, bytes.Repeat([]byte{wantByte}, 40), e.Payload)
	}
}
