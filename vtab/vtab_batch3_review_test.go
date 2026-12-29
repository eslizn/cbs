package vtab

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/kv"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

type extLayoutShadowStore struct {
	*memShadowStore
	layouts map[string]struct {
		root     int64
		colIdxs  []int
		rowidIdx int
	}
}

func (e *extLayoutShadowStore) ExternalContentLayout(tblName string, _ []string, _ string) (int64, []int, int, bool) {
	l, ok := e.layouts[tblName]
	if !ok {
		return 0, nil, 0, false
	}
	return l.root, l.colIdxs, l.rowidIdx, true
}

func openTestKVStore(t *testing.T) *kv.Store {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	b, err := fsbk.New(dir)
	if err != nil {
		t.Fatalf("fs.New: %v", err)
	}
	err = kv.InitEmpty(ctx, func(ctx context.Context, data []byte) error {
		_, err := b.Put(ctx, manifest.KVFile, bytes.NewReader(data), backend.PutOptions{ContentLength: int64(len(data))})
		return err
	})
	if err != nil {
		t.Fatalf("kv.InitEmpty: %v", err)
	}
	st, err := kv.Open(ctx, b)
	if err != nil {
		t.Fatalf("kv.Open: %v", err)
	}
	return st
}

func TestKVTable_NullEmptyAndSavepoints(t *testing.T) {
	ctx := context.Background()
	st := openTestKVStore(t)
	tbl := NewKVTable(st)
	sp := tbl.(Savepointer)
	txer := tbl.(Transactioner)

	// kvValues validation errors.
	if err := tbl.Insert(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("onlyone")}}); err == nil {
		t.Fatal("expected error for short row")
	}
	if err := tbl.Insert(ctx, []format.Value{
		{Kind: format.ValueText, Bytes: nil},
		{Kind: format.ValueText, Bytes: []byte("v")},
	}); err == nil {
		t.Fatal("expected error for empty key")
	}
	if err := tbl.Insert(ctx, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("k")},
		{Kind: format.ValueInt, Int: 1},
	}); err == nil {
		t.Fatal("expected error for integer value")
	}

	// Savepoint when dirty is empty -> RollbackTo restores empty map.
	if err := sp.Savepoint("savepoint", "sp_empty"); err != nil {
		t.Fatal(err)
	}
	if err := tbl.Insert(ctx, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("temp")},
		{Kind: format.ValueText, Bytes: []byte("val")},
	}); err != nil {
		t.Fatal(err)
	}
	// Populate rowid cache via Open, then rollback to sp_empty.
	cur, err := tbl.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = cur.Close(ctx)
	if err := sp.Savepoint("rollbackto", "SP_EMPTY"); err != nil {
		t.Fatal(err)
	}
	if st.HasPendingWrites() {
		t.Fatal("expected pending writes cleared after rollbackto sp_empty")
	}
	// Commit with empty dirty clears remaining savepoints cleanly.
	if err := txer.Commit(); err != nil {
		t.Fatal(err)
	}

	// Insert NULL, empty string "", and non-empty string, plus nested savepoints.
	if err := tbl.Insert(ctx, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("k_null")},
		{Kind: format.ValueNull},
	}); err != nil {
		t.Fatal(err)
	}
	if err := sp.Savepoint("savepoint", "sp1"); err != nil {
		t.Fatal(err)
	}
	if err := tbl.Insert(ctx, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("k_empty")},
		{Kind: format.ValueText, Bytes: []byte{}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := sp.Savepoint("savepoint", "sp2"); err != nil {
		t.Fatal(err)
	}
	if err := tbl.Insert(ctx, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("k_drop")},
		{Kind: format.ValueText, Bytes: []byte("dropped")},
	}); err != nil {
		t.Fatal(err)
	}
	// RollbackTo sp2 keeps k_null and k_empty, drops k_drop; Release sp1 commits stack.
	if err := sp.Savepoint("rollbackto", "sp2"); err != nil {
		t.Fatal(err)
	}
	if err := sp.Savepoint("release", "sp1"); err != nil {
		t.Fatal(err)
	}
	// Unknown savepoint names are no-ops.
	st.RollbackTo("missing")
	st.Release("missing")

	if err := txer.Commit(); err != nil {
		t.Fatal(err)
	}

	// Verify NULL vs "" round-tripped through Serialize -> Reload -> Open.
	cur, err = tbl.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]format.Value{}
	for {
		r, err := cur.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if r == nil {
			break
		}
		got[string(r.Values[0].Bytes)] = r.Values[1]
	}
	_ = cur.Close(ctx)
	if got["k_null"].Kind != format.ValueNull {
		t.Fatalf("k_null kind = %v, want ValueNull", got["k_null"].Kind)
	}
	if got["k_empty"].Kind != format.ValueText || len(got["k_empty"].Bytes) != 0 {
		t.Fatalf("k_empty = %+v, want empty ValueText", got["k_empty"])
	}

	// Dirty write followed by Rollback() clears dirty buffer and rowid map.
	if err := tbl.Insert(ctx, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("k_uncommitted")},
		{Kind: format.ValueText, Bytes: []byte("v")},
	}); err != nil {
		t.Fatal(err)
	}
	if err := txer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if st.HasPendingWrites() {
		t.Fatal("expected pending writes cleared on Rollback")
	}
}

func TestFTS5_UnindexedBoundsAndContentlessDelete(t *testing.T) {
	ctx := context.Background()
	mod := &FTS5Module{}

	// Huge unindexed index rejected without OOM; out-of-range rejected; columnsize=0 + contentless_delete=1 rejected.
	if _, err := mod.Create([]string{"ft", "a", "b", "unindexed=2147483647"}); err == nil {
		t.Fatal("expected error for huge unindexed index")
	}
	if _, err := mod.Create([]string{"ft", "a", "b", "unindexed=2"}); err == nil {
		t.Fatal("expected error for out-of-range unindexed=2")
	}
	if _, err := mod.Create([]string{"ft", "a", "content=''", "columnsize=0", "contentless_delete=1"}); err == nil {
		t.Fatal("expected error for contentless_delete=1 with columnsize=0")
	}
	// unindexed=1 before columns works and keeps len(unindexed)==len(cols).
	tblPre, err := mod.Create([]string{"ft", "unindexed=1", "a", "b"})
	if err != nil {
		t.Fatalf("unindexed before cols: %v", err)
	}
	ftPre := tblPre.(*FTS5Table)
	if len(ftPre.unindexed) != 2 || ftPre.unindexed[0] || !ftPre.unindexed[1] {
		t.Fatalf("unexpected unindexed flags: %v", ftPre.unindexed)
	}

	// contentless_delete=1 end-to-end Insert, Delete, Update, and error paths.
	ms := newMemShadowStore(t, "cl_data", "cl_docsize", "cl_config", "cl_idx")
	tblRaw, err := mod.Create([]string{"cl", "title", "body", "content=''", "contentless_delete=1"})
	if err != nil {
		t.Fatal(err)
	}
	ft := tblRaw.(*FTS5Table)
	ft.SetStore(ms)
	if err := ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft.InitShadow(ctx, tx, 4096, 0)
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := ft.InsertReturningRowID(ctx, format.Value{Kind: format.ValueInt, Int: 10}, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("alpha shared")},
		{Kind: format.ValueText, Bytes: []byte("first doc")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ft.InsertReturningRowID(ctx, format.Value{Kind: format.ValueInt, Int: 20}, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("beta shared")},
		{Kind: format.ValueText, Bytes: []byte("second doc")},
	}); err != nil {
		t.Fatal(err)
	}

	// Deleting missing row returns "no such row".
	if err := ft.Delete(ctx, 999); err == nil {
		t.Fatal("expected error deleting missing rowid")
	}

	// Delete row 10 and Update row 20.
	if err := ft.Delete(ctx, 10); err != nil {
		t.Fatalf("Delete(10): %v", err)
	}
	if docs, err := ft.loadTermIndex(ctx, "alpha"); err != nil || len(docs) != 0 {
		t.Fatalf("alpha after delete: docs=%v err=%v", docs, err)
	}
	if err := ft.Update(ctx, 20, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("gamma updated")},
		{Kind: format.ValueText, Bytes: []byte("replaced body")},
	}); err != nil {
		t.Fatalf("Update(20): %v", err)
	}
	if docs, err := ft.loadTermIndex(ctx, "beta"); err != nil || len(docs) != 0 {
		t.Fatalf("beta after update: docs=%v err=%v", docs, err)
	}
	if docs, err := ft.loadTermIndex(ctx, "gamma"); err != nil || len(docs) != 1 || docs[0].rowid != 20 {
		t.Fatalf("gamma after update: docs=%v err=%v", docs, err)
	}

	// Missing _docsize shadow root error in contentless_delete=1 Delete.
	savedDocRoot := ms.roots["cl_docsize"]
	delete(ms.roots, "cl_docsize")
	if err := ft.Delete(ctx, 20); err == nil {
		t.Fatal("expected error when _docsize root is missing")
	}
	ms.roots["cl_docsize"] = savedDocRoot
}

func TestFTS5_MultiPageSplitDoclistsAndMaxLeaf(t *testing.T) {
	ctx := context.Background()
	mod := &FTS5Module{}

	// maxLeafSize caps pgsz=65536 to 65535.
	sw64k := newFTS5SegmentWriter(1, 65536)
	if sw64k.maxLeafSize() != 65535 {
		t.Fatalf("maxLeafSize = %d, want 65535", sw64k.maxLeafSize())
	}
	// Truncated doclist entry guard in writeSplitDoclist + avail < 10 flush branch.
	swSmall := newFTS5SegmentWriter(1, 32)
	// First fill swSmall.buf close to 32 (avail < 10), then force a giant entry on continuation.
	swSmall.writeTerm("pad", []byte{0x01, 0x02, 0x02, 0x01, 0x02, 0x02, 0x01, 0x02, 0x02, 0x01, 0x02, 0x02, 0x01, 0x02, 0x02})
	// Truncated doclist (declares nPos=200 bytes, only 40 present) exercises entryEnd > len(doclist) clamp.
	truncDoc := make([]byte, 45)
	truncDoc[0] = 1   // delta=1
	truncDoc[1] = 200 // nPos=200 (nSz=100 > len)
	for i := 2; i < len(truncDoc); i++ {
		truncDoc[i] = 2
	}
	swSmall.writeTerm("tr", truncDoc)
	leaves, _ := swSmall.finish()
	if len(leaves) < 2 {
		t.Fatalf("expected multi-page leaves, got %d", len(leaves))
	}

	// Also exercise avail < 10 inside writeSplitDoclist on a continuation page before a giant entry:
	// entry 1 lands on continuation page leaving < 10 bytes, entry 2 is > maxLeaf-4.
	var entries []fts5DocEntry
	// Entry 1: ~20 bytes of positions so continuation page has ~24/32 bytes used (avail = 8 < 10).
	pos1 := make([]uint64, 18)
	for i := range pos1 {
		pos1[i] = fts5PackPos(0, i)
	}
	// Entry 2: ~60 bytes of positions (> 32-4), triggering avail < 10 flush before multi-page split,
	// followed by Entry 3 fitting on the tail page (covering needAbsRowID markFirstRowidHere).
	pos2 := make([]uint64, 55)
	for i := range pos2 {
		pos2[i] = fts5PackPos(0, i)
	}
	entries = append(entries,
		fts5DocEntry{rowid: 1, poslist: []uint64{fts5PackPos(0, 0)}},
		fts5DocEntry{rowid: 2, poslist: pos1},
		fts5DocEntry{rowid: 3, poslist: pos2},
		fts5DocEntry{rowid: 4, poslist: []uint64{fts5PackPos(0, 1)}},
	)
	enc := fts5EncodeDoclist(entries, fts5DetailFull)
	ms := newMemShadowStore(t, "mp_data", "mp_content", "mp_docsize", "mp_config", "mp_idx")
	tblRaw, err := mod.Create([]string{"mp", "body"})
	if err != nil {
		t.Fatal(err)
	}
	ft := tblRaw.(*FTS5Table)
	ft.SetStore(ms)
	ft.pgsz = 36
	if err := ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		if err := ft.InitShadow(ctx, tx, 4096, 0); err != nil {
			return err
		}
		pgLast, err := ft.writeSegmentLocked(
			ctx, tx, ms.roots["mp_data"], ms.roots["mp_idx"],
			1, []string{"giant", "omega"}, [][]byte{enc, fts5EncodeDoclist([]fts5DocEntry{{rowid: 9, poslist: []uint64{fts5PackPos(0, 0)}}}, fts5DetailFull)},
			4096, 0,
		)
		if err != nil {
			return err
		}
		ft.structure = &fts5Structure{levels: []fts5Level{{segs: []fts5Segment{{segid: 1, pgnoFirst: 1, pgnoLast: pgLast}}}}}
		return writeFTS5ShadowRow(ctx, tx, ms.roots["mp_data"], 4096, 0, fts5StructureRowid, fts5EncodeStructure(0, ft.structure.levels, pgLast))
	}); err != nil {
		t.Fatal(err)
	}

	gotGiant, err := ft.loadTermIndex(ctx, "giant")
	if err != nil || len(gotGiant) != 4 {
		t.Fatalf("giant docs = %d, err = %v", len(gotGiant), err)
	}
	if len(gotGiant[2].poslist) != 55 || gotGiant[3].rowid != 4 {
		t.Fatalf("giant entry[2]/[3] mismatch: %+v / %+v", gotGiant[2], gotGiant[3])
	}
	gotOmega, err := ft.loadTermIndex(ctx, "omega")
	if err != nil || len(gotOmega) != 1 || gotOmega[0].rowid != 9 {
		t.Fatalf("omega docs = %+v, err = %v", gotOmega, err)
	}

	// Full end-to-end insert of 35 docs with pgsz=40 + optimize + integrity-check.
	ms2 := newMemShadowStore(t, "e2e_data", "e2e_content", "e2e_docsize", "e2e_config", "e2e_idx")
	tbl2, err := mod.Create([]string{"e2e", "body"})
	if err != nil {
		t.Fatal(err)
	}
	ft2 := tbl2.(*FTS5Table)
	ft2.SetStore(ms2)
	ft2.pgsz = 40
	if err := ms2.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft2.InitShadow(ctx, tx, 4096, 0)
	}); err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 35; i++ {
		if _, err := ft2.InsertReturningRowID(ctx, format.Value{Kind: format.ValueInt, Int: i}, []format.Value{
			{Kind: format.ValueText, Bytes: []byte("sharedword tailword")},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := ft2.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("optimize")}}); err != nil {
		t.Fatalf("optimize: %v", err)
	}
	if err := ft2.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("integrity-check")}}); err != nil {
		t.Fatalf("integrity-check: %v", err)
	}
}

func TestFTS5_ExternalContentResolverAndCursors(t *testing.T) {
	ctx := context.Background()
	mod := &FTS5Module{}
	ms := newMemShadowStore(t, "ec_data", "ec_docsize", "ec_config", "ec_idx", "src")
	es := &extLayoutShadowStore{
		memShadowStore: ms,
		layouts: map[string]struct {
			root     int64
			colIdxs  []int
			rowidIdx int
		}{
			// External table 'src' record layout: [extra, body, title, custom_id]
			// FTS5 table 'ec' columns: (title, id_str, missing_pad) -> colIdxs [2, -1, 5], rowidIdx = -1 (B-Tree rowid).
			"src": {root: ms.roots["src"], colIdxs: []int{2, -1, 5}, rowidIdx: -1},
		},
	}

	tblRaw, err := mod.Create([]string{"ec", "title", "id_col", "pad_col", "content='src'"})
	if err != nil {
		t.Fatal(err)
	}
	ft := tblRaw.(*FTS5Table)
	ft.SetStore(es)
	if err := ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft.InitShadow(ctx, tx, 4096, 0)
	}); err != nil {
		t.Fatal(err)
	}

	ms.insertRow(t, "src", 7, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("ignored_extra")},
		{Kind: format.ValueText, Bytes: []byte("ignored_body")},
		{Kind: format.ValueText, Bytes: []byte("hello world")},
	})
	ms.insertRow(t, "src", 8, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("other")},
		{Kind: format.ValueText, Bytes: []byte("body2")},
		{Kind: format.ValueText, Bytes: []byte("goodbye mars")},
	})

	// Rebuild & integrity-check on external content table.
	if err := ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("rebuild")}}); err != nil {
		t.Fatalf("rebuild external: %v", err)
	}
	if err := ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("integrity-check")}}); err != nil {
		t.Fatalf("integrity-check external: %v", err)
	}

	// Full scan cursor returns actual external content columns and rowIDs.
	cur, err := ft.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := cur.Next(ctx)
	if err != nil || r1 == nil || r1.RowID != 7 || string(r1.Values[0].Bytes) != "hello world" || r1.Values[1].Int != 7 || r1.Values[2].Kind != format.ValueNull {
		t.Fatalf("scan r1 = %+v, err = %v", r1, err)
	}
	_ = cur.Close(ctx)

	// MATCH cursor & Highlight on external content table.
	info := &IndexInfo{
		Matches: []MatchConstraint{{Column: -1, Pattern: "hello"}},
		Used:    []bool{},
	}
	if err := ft.BestIndex(info); err != nil {
		t.Fatal(err)
	}
	mcur, err := ft.OpenWithConstraints(ctx, info)
	if err != nil {
		t.Fatal(err)
	}
	mr, err := mcur.Next(ctx)
	if err != nil || mr == nil || mr.RowID != 7 || string(mr.Values[0].Bytes) != "hello world" {
		t.Fatalf("match row = %+v, err = %v", mr, err)
	}
	st := mcur.(MatchStateProvider).MatchState()
	hl, err := st.Highlight(ctx, 7, 0, "<b>", "</b>")
	if err != nil || hl != "<b>hello</b> world" {
		t.Fatalf("Highlight = %q, err = %v", hl, err)
	}
	// NULL column (pad_col=2) in rowText returns "".
	hlNull, err := st.Highlight(ctx, 7, 2, "<b>", "</b>")
	if err != nil || hlNull != "" {
		t.Fatalf("Highlight NULL col = %q, err = %v", hlNull, err)
	}
	// Missing row in rowText returns "".
	hlMiss, err := st.Highlight(ctx, 999, 0, "<b>", "</b>")
	if err != nil || hlMiss != "" {
		t.Fatalf("Highlight missing row = %q, err = %v", hlMiss, err)
	}
	_ = mcur.Close(ctx)

	// Direct Delete on external content table removes row 8 from index.
	if err := ft.Delete(ctx, 8); err != nil {
		t.Fatalf("Delete external row 8: %v", err)
	}

	// Non-IPK rowidIdx >= 0 path (custom integer column at index 0).
	es.layouts["src"] = struct {
		root     int64
		colIdxs  []int
		rowidIdx int
	}{root: ms.roots["src"], colIdxs: []int{2}, rowidIdx: 0}
	ms.insertRow(t, "src", 100, []format.Value{
		{Kind: format.ValueInt, Int: 555},
		{Kind: format.ValueNull},
		{Kind: format.ValueText, Bytes: []byte("custom rowid doc")},
	})
	ms.insertRow(t, "src", 101, []format.Value{
		{Kind: format.ValueInt, Int: 777},
		{Kind: format.ValueNull},
		{Kind: format.ValueText, Bytes: []byte("second custom doc")},
	})
	vals555, found, err := ft.readExternalRow(ctx, ms.ReadHandle(), 555)
	if err != nil || !found || string(vals555[0].Bytes) != "custom rowid doc" {
		t.Fatalf("readExternalRow(555) = %+v, found=%v, err=%v", vals555, found, err)
	}
	if _, found, err := ft.readExternalRow(ctx, ms.ReadHandle(), 888); err != nil || found {
		t.Fatalf("expected 888 not found, got found=%v err=%v", found, err)
	}

	// Layout error paths: missing column (-2), missing rowidCol (-2), missing table.
	es.layouts["src"] = struct {
		root     int64
		colIdxs  []int
		rowidIdx int
	}{root: ms.roots["src"], colIdxs: []int{-2}, rowidIdx: -1}
	if _, err := ft.Open(ctx); err == nil {
		t.Fatal("expected error for missing external column")
	}
	if _, _, err := ft.readExternalRow(ctx, ms.ReadHandle(), 7); err == nil {
		t.Fatal("expected readExternalRow error for missing column")
	}
	if err := ft.scanExternalRows(ctx, ms.ReadHandle(), func(int64, []format.Value) error { return nil }); err == nil {
		t.Fatal("expected scanExternalRows error for missing column")
	}
	if err := ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("integrity-check")}}); err == nil {
		t.Fatal("expected integrity-check error for missing external column")
	}

	es.layouts["src"] = struct {
		root     int64
		colIdxs  []int
		rowidIdx int
	}{root: ms.roots["src"], colIdxs: []int{0}, rowidIdx: -2}
	if _, err := ft.Open(ctx); err == nil {
		t.Fatal("expected error for missing content_rowid column")
	}

	delete(es.layouts, "src")
	if _, err := ft.Open(ctx); err == nil {
		t.Fatal("expected error when external table is absent")
	}

	// rowText with nil store returns "", false, nil.
	ft.SetStore(nil)
	if txt, ok, err := st.rowText(ctx, 7, 0); err != nil || ok || txt != "" {
		t.Fatalf("nil store rowText = (%q, %v, %v)", txt, ok, err)
	}
}

func TestRTree_InfiniteBoxesNaNGrowth(t *testing.T) {
	ctx := context.Background()

	// Infinite bounding box in chooseLeaf and quadraticSplit (NaN growth -> +Inf).
	inf32 := float32(math.Inf(1))
	nInf32 := float32(math.Inf(-1))
	splitCells := []rtCell{
		{key: 1, coord: []float32{0, inf32, 0, 10}},
		{key: 2, coord: []float32{nInf32, 0, 0, 10}},
		{key: 3, coord: []float32{1, 2, 1, 2}},
		{key: 4, coord: []float32{3, 4, 3, 4}},
		{key: 5, coord: []float32{5, 6, 5, 6}},
	}
	left, right := quadraticSplit(splitCells, 2, 1)
	if len(left) == 0 || len(right) == 0 {
		t.Fatalf("quadraticSplit with infinite boxes failed: left=%d right=%d", len(left), len(right))
	}

	// Also test finite leftBox vs infinite rightBox in quadraticSplit.
	splitCells2 := []rtCell{
		{key: 1, coord: []float32{0, 1, 0, 1}},
		{key: 2, coord: []float32{0, inf32, 0, 1}},
		{key: 3, coord: []float32{2, 3, 2, 3}},
		{key: 4, coord: []float32{4, 5, 4, 5}},
	}
	left2, right2 := quadraticSplit(splitCells2, 2, 1)
	if len(left2) == 0 || len(right2) == 0 {
		t.Fatalf("quadraticSplit2 failed: left=%d right=%d", len(left2), len(right2))
	}

	// End-to-end RTree subnormal containment + chooseLeaf with infinite child box.
	mod := &RTreeModule{}
	ms := newMemShadowStore(t, "rt_node", "rt_rowid", "rt_parent")
	tblRaw, err := mod.Create([]string{"rt", "id", "x1", "x2", "y1", "y2"})
	if err != nil {
		t.Fatal(err)
	}
	rt := tblRaw.(*RTreeTable)
	rt.SetStore(ms)
	if err := ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return rt.InitShadow(ctx, tx, 4096, 0)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Insert(ctx, []format.Value{
		{Kind: format.ValueInt, Int: 1},
		{Kind: format.ValueFloat, Float: 1e-50},
		{Kind: format.ValueFloat, Float: 1e-50},
		{Kind: format.ValueFloat, Float: -1e-50},
		{Kind: format.ValueFloat, Float: -1e-50},
	}); err != nil {
		t.Fatal(err)
	}
	// Exercise chooseLeaf directly with an infinite child cell on root.
	rt.nodes[2] = &rtNode{nodeno: 2, height: 0}
	rt.nodes[3] = &rtNode{nodeno: 3, height: 0}
	rt.nodes[1] = &rtNode{
		nodeno: 1,
		height: 1,
		cells: []rtCell{
			{key: 2, coord: []float32{0, inf32, 0, 10}},
			{key: 3, coord: []float32{1, 2, 1, 2}},
		},
	}
	chosen := rt.chooseLeaf(rtCell{key: 9, coord: []float32{1, 2, 1, 2}}, 0)
	if chosen == nil || chosen.nodeno != 3 {
		t.Fatalf("chooseLeaf picked %+v, want finite child node 3", chosen)
	}
}

func TestFTS5_RemainingErrorBranches(t *testing.T) {
	ctx := context.Background()
	mod := &FTS5Module{}

	// 1. writeSplitDoclist: two consecutive giant entries where the first leaves avail >= 10 on
	// continuation page (needAbsRowID == true && 4+absEntryLen > maxLeaf && avail >= 10 -> else if needAbsRowID).
	posA := make([]uint64, 35)
	for i := range posA {
		posA[i] = fts5PackPos(0, i)
	}
	posB := make([]uint64, 40)
	for i := range posB {
		posB[i] = fts5PackPos(0, i)
	}
	sw := newFTS5SegmentWriter(1, 36)
	sw.writeTerm("ab", fts5EncodeDoclist([]fts5DocEntry{
		{rowid: 1, poslist: posA},
		{rowid: 2, poslist: posB},
	}, fts5DetailFull))
	if leaves, _ := sw.finish(); len(leaves) < 3 {
		t.Fatalf("expected >= 3 leaves, got %d", len(leaves))
	}

	// 2. Contentless scan (scanRoot = c.docsizeRoot in FTS5Cursor.Next).
	msCL := newMemShadowStore(t, "c_data", "c_docsize", "c_config", "c_idx")
	tblCL, err := mod.Create([]string{"c", "body", "content=''", "contentless_delete=1"})
	if err != nil {
		t.Fatal(err)
	}
	ftCL := tblCL.(*FTS5Table)
	ftCL.SetStore(msCL)
	if err := msCL.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ftCL.InitShadow(ctx, tx, 4096, 0)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ftCL.InsertReturningRowID(ctx, format.Value{Kind: format.ValueInt, Int: 1}, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("scanme")},
	}); err != nil {
		t.Fatal(err)
	}
	clCur, err := ftCL.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := clCur.Next(ctx); err != nil || r == nil || r.RowID != 1 {
		t.Fatalf("contentless scan = %+v, err = %v", r, err)
	}
	_ = clCur.Close(ctx)

	// 3. contentless_delete=1 Delete error branches:
	// a) corrupt averages row (ValueText instead of ValueBlob) -> adjustAverages error.
	if err := msCL.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		in := &btree.SplittingInserter{Tx: tx, RootPage: pager.PageNo(msCL.roots["c_data"]), PageSize: 4096}
		return in.Upsert(ctx, fts5AveragesRowid, format.EncodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: fts5AveragesRowid},
			{Kind: format.ValueText, Bytes: []byte("not_a_blob")},
		}))
	}); err != nil {
		t.Fatal(err)
	}
	if err := ftCL.Delete(ctx, 1); err == nil {
		t.Fatal("expected adjustAverages error on corrupt averages row")
	}
	// b) corrupt segment leaf (< 4 bytes) -> scanIndexTermsLocked error.
	msCL.insertRow(t, "c_data", fts5SegmentRowid(99, 1), []format.Value{
		{Kind: format.ValueInt, Int: fts5SegmentRowid(99, 1)},
		{Kind: format.ValueBlob, Bytes: []byte{1, 2}},
	})
	ftCL.structure = &fts5Structure{levels: []fts5Level{{segs: []fts5Segment{{segid: 99, pgnoFirst: 1, pgnoLast: 1}}}}}
	if err := ftCL.Delete(ctx, 1); err == nil {
		t.Fatal("expected scanIndexTermsLocked error on corrupt segment leaf")
	}
	ftCL.structure = &fts5Structure{}
	// c) deleteFTS5ShadowRow error in contentless_delete=1: build a 2-level _docsize root whose
	// right child holds rowID=1 and left child points to invalid page 999 so SeekRowID(1) succeeds
	// while Deleter's sibling merge fails reading page 999.
	if err := msCL.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		leafPg, leafBuf, err := tx.Allocate(ctx)
		if err != nil {
			return err
		}
		lpb, err := format.NewLeafPage(format.LeafTable, leafBuf, uint32(leafPg))
		if err != nil {
			return err
		}
		recBytes := format.EncodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: 1},
			{Kind: format.ValueBlob, Bytes: []byte{1}},
		})
		cell := format.EncodeTableLeafCell(1, uint64(len(recBytes)), recBytes, 0)
		if err := lpb.InsertLeafCell(0, cell.Bytes); err != nil {
			return err
		}
		cell2 := format.EncodeTableLeafCell(2, uint64(len(recBytes)), recBytes, 0)
		if err := lpb.InsertLeafCell(1, cell2.Bytes); err != nil {
			return err
		}
		rootPg := pager.PageNo(msCL.roots["c_docsize"])
		rootBuf, err := tx.DirtyPage(ctx, rootPg)
		if err != nil {
			return err
		}
		for i := range rootBuf {
			rootBuf[i] = 0
		}
		rootBuf[0] = byte(format.InteriorTable)
		binary.BigEndian.PutUint16(rootBuf[3:5], 1)    // 1 cell
		binary.BigEndian.PutUint16(rootBuf[5:7], 4080) // cell content start
		binary.BigEndian.PutUint32(rootBuf[8:12], uint32(leafPg))
		binary.BigEndian.PutUint16(rootBuf[12:14], 4080)
		ic := format.EncodeTableInteriorCell(999, 0) // left child 999 (invalid), key 0 < 1
		copy(rootBuf[4080:], ic.Bytes)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := ftCL.Delete(ctx, 1); err == nil {
		t.Fatal("expected deleteFTS5ShadowRow error on corrupt sibling page")
	}
	// d) corrupt _docsize row (ValueText instead of ValueBlob) -> readFTS5ShadowRow error.
	msCL2 := newMemShadowStore(t, "c_data", "c_docsize", "c_config", "c_idx")
	ftCL.SetStore(msCL2)
	if err := msCL2.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ftCL.InitShadow(ctx, tx, 4096, 0)
	}); err != nil {
		t.Fatal(err)
	}
	msCL2.insertRow(t, "c_docsize", 1, []format.Value{
		{Kind: format.ValueInt, Int: 1},
		{Kind: format.ValueText, Bytes: []byte("bad_sz")},
	})
	if err := ftCL.Delete(ctx, 1); err == nil {
		t.Fatal("expected readFTS5ShadowRow error on non-blob _docsize")
	}

	// 4. Fallback resolveExternalLayout without ExternalContentResolver: missing table & content_rowid != "".
	msPlain := newMemShadowStore(t, "p_data", "p_docsize", "p_config", "p_idx", "ext_ok")
	tblPlain, err := mod.Create([]string{"p", "col", "content='ext_ok'", "content_rowid='id'"})
	if err != nil {
		t.Fatal(err)
	}
	ftPlain := tblPlain.(*FTS5Table)
	ftPlain.SetStore(msPlain)
	if _, _, _, err := ftPlain.resolveExternalLayout(); err != nil {
		t.Fatalf("fallback resolveExternalLayout: %v", err)
	}
	delete(msPlain.roots, "ext_ok")
	if _, _, _, err := ftPlain.resolveExternalLayout(); err == nil {
		t.Fatal("expected fallback missing external table error")
	}

	// 5. External FTS5MatchCursor.Next readExternalRow error, FTS5Table.Delete readExternalRow error,
	// and FTS5Cursor.Next corrupt external record decode error.
	msExt := newMemShadowStore(t, "x_data", "x_docsize", "x_config", "x_idx", "x_src")
	esExt := &extLayoutShadowStore{
		memShadowStore: msExt,
		layouts: map[string]struct {
			root     int64
			colIdxs  []int
			rowidIdx int
		}{
			"x_src": {root: msExt.roots["x_src"], colIdxs: []int{0}, rowidIdx: -1},
		},
	}
	tblExt, err := mod.Create([]string{"x", "body", "content='x_src'"})
	if err != nil {
		t.Fatal(err)
	}
	ftExt := tblExt.(*FTS5Table)
	ftExt.SetStore(esExt)
	if err := msExt.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ftExt.InitShadow(ctx, tx, 4096, 0)
	}); err != nil {
		t.Fatal(err)
	}
	msExt.insertRow(t, "x_src", 1, []format.Value{{Kind: format.ValueText, Bytes: []byte("matchword")}})
	if err := ftExt.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("rebuild")}}); err != nil {
		t.Fatal(err)
	}
	info := &IndexInfo{Matches: []MatchConstraint{{Column: -1, Pattern: "matchword"}}}
	_ = ftExt.BestIndex(info)
	mcur, err := ftExt.OpenWithConstraints(ctx, info)
	if err != nil {
		t.Fatal(err)
	}
	delete(esExt.layouts, "x_src")
	if _, err := mcur.Next(ctx); err == nil {
		t.Fatal("expected FTS5MatchCursor.Next error when external table disappears")
	}
	_ = mcur.Close(ctx)
	if err := ftExt.Delete(ctx, 1); err == nil {
		t.Fatal("expected external Delete error when external table disappears")
	}
	// Restore layout and insert corrupt raw record payload into x_src for FTS5Cursor.Next error.
	esExt.layouts["x_src"] = struct {
		root     int64
		colIdxs  []int
		rowidIdx int
	}{root: msExt.roots["x_src"], colIdxs: []int{0}, rowidIdx: -1}
	if err := msExt.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		in := &btree.SplittingInserter{Tx: tx, RootPage: pager.PageNo(msExt.roots["x_src"]), PageSize: 4096}
		return in.Upsert(ctx, 1, []byte{0x05, 0x01}) // header claims 5 bytes, only 2 present
	}); err != nil {
		t.Fatal(err)
	}
	scur, err := ftExt.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scur.Next(ctx); err == nil {
		t.Fatal("expected corrupt external record error in FTS5Cursor.Next")
	}
	_ = scur.Close(ctx)

	// 6. integrityCheckLocked normal _content edge branches: 1-col record, missing _content, corrupt _content.
	msNorm := newMemShadowStore(t, "n_data", "n_content", "n_docsize", "n_config", "n_idx")
	tblNorm, err := mod.Create([]string{"n", "body"})
	if err != nil {
		t.Fatal(err)
	}
	ftNorm := tblNorm.(*FTS5Table)
	ftNorm.SetStore(msNorm)
	if err := msNorm.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ftNorm.InitShadow(ctx, tx, 4096, 0)
	}); err != nil {
		t.Fatal(err)
	}
	msNorm.insertRow(t, "n_content", 1, []format.Value{{Kind: format.ValueInt, Int: 1}})
	if err := ftNorm.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("integrity-check")}}); err != nil {
		t.Fatalf("1-col _content integrity-check: %v", err)
	}
	msNorm.roots["n_content"] = 9999
	if err := ftNorm.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("integrity-check")}}); err == nil {
		t.Fatal("expected error for invalid _content root")
	}
	delete(msNorm.roots, "n_content")
	if err := ftNorm.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("integrity-check")}}); err == nil {
		t.Fatal("expected error for missing _content root")
	}
}
