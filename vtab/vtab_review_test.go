package vtab

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/eslizn/cbs/cloud/kv"
	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/vfs/membuf"
	"github.com/stretchr/testify/require"
)

type stubShadowStore struct {
	roots map[string]int64
}

func (s *stubShadowStore) ShadowRoot(name string) (int64, bool) {
	r, ok := s.roots[name]
	return r, ok
}
func (s *stubShadowStore) ReadHandle() pager.Pager { return nil }
func (s *stubShadowStore) WithTx(context.Context, func(context.Context, *pager.Tx) error) error {
	return errors.New("tx failed")
}

type memShadowStore struct {
	wp       *pager.WriteablePager
	roots    map[string]int64
	failNext bool
}

func newMemShadowStore(t *testing.T, tables ...string) *memShadowStore {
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
	roots := make(map[string]int64, len(tables))
	tx, err := wp.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	for _, name := range tables {
		pg, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		pt := format.LeafTable
		if strings.HasSuffix(name, "_config") || strings.HasSuffix(name, "_idx") {
			pt = format.LeafIndex
		}
		_, err = format.NewLeafPage(pt, buf, uint32(pg))
		require.NoError(t, err)
		roots[name] = int64(pg)
	}
	require.NoError(t, tx.Commit(ctx))
	return &memShadowStore{wp: wp, roots: roots}
}

func (m *memShadowStore) ShadowRoot(name string) (int64, bool) {
	r, ok := m.roots[name]
	return r, ok
}

func (m *memShadowStore) ReadHandle() pager.Pager { return m.wp }

func (m *memShadowStore) WithTx(ctx context.Context, fn func(context.Context, *pager.Tx) error) error {
	tx, err := m.wp.Begin(ctx, pager.TxWrite)
	if err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if m.failNext {
		m.failNext = false
		_ = tx.Rollback()
		return errors.New("injected commit failure")
	}
	return tx.Commit(ctx)
}

func (m *memShadowStore) insertRow(t *testing.T, table string, rowid int64, vals []format.Value) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, m.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		in := &btree.SplittingInserter{Tx: tx, RootPage: pager.PageNo(m.roots[table]), PageSize: 4096}
		return in.Insert(ctx, rowid, format.EncodeRecord(vals))
	}))
}

func TestVTab_FTS5ArgsTokenizerIndexPorterQueryScan(t *testing.T) {
	ctx := context.Background()

	// 1. FTS5 args: prefix='', prefix='2 3', empty arg, empty quoted col, bracketed & quoted UNINDEXED columns.
	m := &FTS5Module{}
	_, err := m.Create([]string{"ft", "a", "prefix=''"})
	require.Error(t, err)
	tbl, err := m.Create([]string{"ft", "", `""`, "[col one] UNINDEXED", `"col two" UNINDEXED`, "prefix='2 3'"})
	require.NoError(t, err)
	ft := tbl.(*FTS5Table)
	require.Equal(t, []string{"col one", "col two"}, ft.cols)
	require.Equal(t, []bool{true, true}, ft.unindexed)

	name, unidx := parseFTS5ColumnArg("")
	require.Equal(t, "", name)
	require.False(t, unidx)

	// 2. Tokenizer error edges.
	require.Error(t, checkFTS5TokenizerSpec(""))
	require.Error(t, checkFTS5TokenizerSpec("porter bogus"))

	// 3. Varint 9-byte SQLite format / truncated stream + corrupt leaf decode + truncated doclist/poslist.
	var vbuf [9]byte
	n := fts5PutVarint(vbuf[:], math.MaxUint64)
	require.Equal(t, 9, n)
	require.Equal(t, 9, fts5VarintLen(math.MaxUint64))
	gotV, gotN := fts5GetVarint(vbuf[:n])
	require.Equal(t, uint64(math.MaxUint64), gotV)
	require.Equal(t, 9, gotN)
	// Verify SQLite big-endian multi-byte encoding (300 -> 0x82 0x2C).
	n = fts5PutVarint(vbuf[:], 300)
	require.Equal(t, []byte{0x82, 0x2c}, vbuf[:n])
	allCont := []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80}
	_, gotN = fts5GetVarint(allCont)
	require.Equal(t, 9, gotN)
	_, gotN = fts5GetVarint(nil)
	require.Equal(t, 0, gotN)
	_ = fts5DecodeDoclist([]byte{0x01, 0x05})
	_ = fts5DecodeDoclist([]byte{0x01, 0x00, 0x05})
	_ = fts5DecodePoslist([]byte{0x01}) // hits n == 0 after col tag 0x01
	_ = fts5DecodePoslist([]byte{0x01, 0x80})
	_ = fts5DecodePoslist([]byte{0x80})

	// writeFirstRowid direct check.
	sw := &fts5SegmentWriter{pgsz: 4096, buf: make([]byte, 4)}
	sw.writeFirstRowid(42)
	require.True(t, sw.firstRowidSet)

	// Corrupt leaf pages.
	_, _, err = (&fts5Leaf{data: []byte{1, 2}}).terms()
	require.Error(t, err) // header too short
	_, _, err = (&fts5Leaf{szLeaf: 5, data: []byte{0, 0, 0, 5, 'a', 0x50}}).terms()
	require.Error(t, err) // pgidx offset > len
	_, _, err = (&fts5Leaf{szLeaf: 5, data: []byte{0, 0, 0, 5, 'a', 0x02}}).terms()
	require.Error(t, err) // pgidx bounds (< 4)
	_, _, err = (&fts5Leaf{szLeaf: 7, data: []byte{0, 0, 0, 7, 1, 'a', 0, 4, 2}}).terms()
	require.Error(t, err)

	// 4. Porter stemmer short-buffer guards (n < 2).
	buf := []byte("a")
	pn := 1
	require.False(t, fts5PorterStep1B(buf, &pn))
	require.False(t, fts5PorterStep1B2(buf, &pn))
	fts5PorterStep2(buf, &pn)
	fts5PorterStep3(buf, &pn)
	fts5PorterStep4(buf, &pn)

	// 5. FTS5 query helper edges & snippet with bestStart > 0 and short doc.Phrases.
	require.Nil(t, filterPositionsByCols([]uint64{1}, []int{}))
	require.Equal(t, []int{1}, intersectCols([]int{1}, nil))
	require.Empty(t, intersectCols([]int{1}, []int{2}))
	require.Empty(t, invertColset([]int{0, 1}, 2))
	ph := &fts5QPhrase{cols: []int{}}
	res, err := ph.eval(ctx, &fts5QueryEval{t: ft, tok: newFTS5Tokenizer("unicode61")})
	require.NoError(t, err)
	require.Empty(t, res)

	tok := newFTS5Tokenizer("unicode61")
	_, err = parseFTS5Query("()", []string{"a"}, -1, tok, fts5DetailFull)
	require.Error(t, err)
	_, err = parseFTS5Query("(a", []string{"a"}, -1, tok, fts5DetailFull)
	require.Error(t, err)
	_, err = parseFTS5Query("(a AND)", []string{"a"}, -1, tok, fts5DetailFull)
	require.Error(t, err)

	// 6. FTS5 scan missing store / shadow tables.
	_, err = ft.Open(ctx)
	require.Error(t, err) // nil store
	msScan := newMemShadowStore(t, "ft_data", "ft_config")
	ft.SetStore(msScan)
	require.NoError(t, msScan.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft.InitShadow(ctx, tx, 4096, 0)
	}))
	_, err = ft.Open(ctx)
	require.Error(t, err) // missing _content
	ft.content = fts5ContentNone
	ft.columnsize = true
	_, err = ft.Open(ctx)
	require.Error(t, err) // missing _docsize

	// 7. FTS5 memShadowStore tests: corrupt leaf < 4 bytes, insert/delete/contentlessDelete errors,
	//    nextRowidLocked fallback to _content, rebuildInTx short rows (internal & external), snippet bestStart > 0.
	ms := newMemShadowStore(t, "f_data", "f_content", "f_docsize", "f_config", "f_idx", "ext_src")
	ft2Raw, err := m.Create([]string{"f", "c1", "c2"})
	require.NoError(t, err)
	ft2 := ft2Raw.(*FTS5Table)
	ft2.SetStore(ms)
	require.NoError(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft2.InitShadow(ctx, tx, 4096, 0)
	}))

	// Insert a long document whose match is far from the start so snippet() picks bestStart > 0.
	longText := "one two three four five six seven eight nine ten eleven twelve targetword thirteen fourteen"
	_, err = ft2.InsertReturningRowID(ctx, format.Value{Kind: format.ValueNull}, []format.Value{
		{Kind: format.ValueText, Bytes: []byte(longText)},
		{Kind: format.ValueText, Bytes: []byte("other")},
	})
	require.NoError(t, err)
	q, err := parseFTS5Query("targetword", ft2.cols, -1, newFTS5Tokenizer(ft2.tokenizer), ft2.detail)
	require.NoError(t, err)
	st, err := ft2.newFTSMatchState(ctx, q)
	require.NoError(t, err)
	st.Docs[1] = &FTSMatchDoc{RowID: 1, Phrases: [][]uint64{{fts5PackPos(0, 12)}}}
	// Add an extra phrase entry so pi >= len(doc.Phrases) is exercised safely.
	st.phrases = append(st.phrases, &fts5QPhrase{})
	snip, err := st.Snippet(ctx, 1, 0, "[", "]", "...", 5)
	require.NoError(t, err)
	require.Contains(t, snip, "[targetword]")

	// nextRowidLocked fallback to _content when _docsize is absent.
	docsizeRoot := ms.roots["f_docsize"]
	delete(ms.roots, "f_docsize")
	nextID, err := ft2.nextRowidLocked(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), nextID)
	ms.roots["f_docsize"] = docsizeRoot

	// rebuildInTx padding for short internal _content row (only 1 column instead of 2).
	ms.insertRow(t, "f_content", 99, []format.Value{{Kind: format.ValueInt, Int: 99}, {Kind: format.ValueText, Bytes: []byte("onlyone")}})
	require.NoError(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft2.rebuildInTx(ctx, tx)
	}))

	// rebuildInTx padding for short external content row.
	ftExtRaw, err := m.Create([]string{"f", "c1", "c2", "content='ext_src'"})
	require.NoError(t, err)
	ftExt := ftExtRaw.(*FTS5Table)
	ftExt.SetStore(ms)
	ms.insertRow(t, "ext_src", 1, []format.Value{{Kind: format.ValueText, Bytes: []byte("short")}})
	require.NoError(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ftExt.rebuildInTx(ctx, tx)
	}))

	// Corrupt leaf blob (< 4 bytes) in _data triggers corrupt leaf page error in both segmentTermDoclist and scanIndexTermsLocked.
	seg := fts5Segment{segid: 7, pgnoFirst: 1, pgnoLast: 1}
	ms.insertRow(t, "f_data", fts5SegmentRowid(7, 1), []format.Value{
		{Kind: format.ValueInt, Int: fts5SegmentRowid(7, 1)},
		{Kind: format.ValueBlob, Bytes: []byte{1, 2}},
	})
	_, err = ft2.segmentTermDoclist(ctx, ms.ReadHandle(), ms.roots["f_data"], seg, "\x30targetword")
	require.Error(t, err)
	ft2.structure = &fts5Structure{levels: []fts5Level{{segs: []fts5Segment{seg}}}}
	err = ft2.scanIndexTerms(ctx, func(string, []fts5DocEntry) error { return nil })
	require.Error(t, err)

	// Error rollback in insertRowLocked, deleteRowLocked, and contentlessDeleteLocked resets t.pending.
	delete(ms.roots, "f_data")
	require.Error(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft2.insertRowLocked(ctx, tx, 5, []format.Value{{Kind: format.ValueText, Bytes: []byte("x")}}, true)
	}))
	require.Error(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft2.deleteRowLocked(ctx, tx, 5)
	}))
	ftCLRaw, err := m.Create([]string{"f", "c1", "c2", "content=''"})
	require.NoError(t, err)
	ftCL := ftCLRaw.(*FTS5Table)
	ftCL.SetStore(ms)
	ftCL.structure = &fts5Structure{}
	require.Error(t, ftCL.contentlessDeleteLocked(ctx, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("delete")},
		{Kind: format.ValueInt, Int: 1},
		{Kind: format.ValueText, Bytes: []byte("a")},
		{Kind: format.ValueText, Bytes: []byte("b")},
	}))

	// 8. KV vtab edges (Update with nil maps, rename, Delete).
	store := &kv.Store{}
	kvt := &kvTable{store: store}
	require.NoError(t, kvt.Update(ctx, 1, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("k2")},
		{Kind: format.ValueText, Bytes: []byte("v2")},
	}))
	require.NoError(t, kvt.Update(ctx, 1, []format.Value{
		{Kind: format.ValueText, Bytes: []byte("k3")},
		{Kind: format.ValueText, Bytes: []byte("v3")},
	}))
	require.Equal(t, "k3", kvt.rows[1])
	require.NoError(t, kvt.Delete(ctx, 1))
	_, exists := kvt.rows[1]
	require.False(t, exists)
}

func TestVTab_RTreeReviewEdges(t *testing.T) {
	ctx := context.Background()

	// 1. compareInt64Float64 all branches.
	require.Equal(t, 1, compareInt64Float64(0, -1e30))
	require.Equal(t, -1, compareInt64Float64(0, 1e30))
	require.Equal(t, -1, compareInt64Float64(1, 5.0))
	require.Equal(t, 1, compareInt64Float64(5, 1.0))
	require.Equal(t, -1, compareInt64Float64(5, 5.5))
	require.Equal(t, 1, compareInt64Float64(-5, -5.5))
	require.Equal(t, 0, compareInt64Float64(5, 5.0))

	// 2. evalCmpOp all operators + default.
	require.True(t, evalCmpOp(-1, "<"))
	require.True(t, evalCmpOp(0, "<="))
	require.True(t, evalCmpOp(1, ">"))
	require.True(t, evalCmpOp(0, ">="))
	require.True(t, evalCmpOp(0, "unknown"))

	m := new(RTreeModule)
	tbl, err := m.Create([]string{"rt", "id", "x1", "x2"})
	require.NoError(t, err)
	rt := tbl.(*RTreeTable)

	// 3. rtRowMatches edges: NULL, TEXT skip, NaN float id, float id match/mismatch, NaN coord.
	box := []float32{0, 10}
	require.False(t, rtRowMatches(1, box, []Constraint{{Column: 0, Op: "=", Value: format.Value{Kind: format.ValueNull}}}, rt))
	require.True(t, rtRowMatches(1, box, []Constraint{{Column: 0, Op: "=", Value: format.Value{Kind: format.ValueText, Bytes: []byte("abc")}}}, rt))
	require.False(t, rtRowMatches(1, box, []Constraint{{Column: 0, Op: "=", Value: format.Value{Kind: format.ValueFloat, Float: math.NaN()}}}, rt))
	require.True(t, rtRowMatches(5, box, []Constraint{{Column: 0, Op: "=", Value: format.Value{Kind: format.ValueFloat, Float: 5.0}}}, rt))
	require.False(t, rtRowMatches(5, box, []Constraint{{Column: 0, Op: "=", Value: format.Value{Kind: format.ValueFloat, Float: 5.5}}}, rt))
	require.False(t, rtRowMatches(5, box, []Constraint{{Column: 1, Op: "=", Value: format.Value{Kind: format.ValueFloat, Float: math.NaN()}}}, rt))

	// 4. rtBoxMayMatch edges: NULL, TEXT skip, NaN, <, >.
	require.False(t, rtBoxMayMatch(box, []Constraint{{Column: 1, Op: "=", Value: format.Value{Kind: format.ValueNull}}}, rt))
	require.True(t, rtBoxMayMatch(box, []Constraint{{Column: 1, Op: "=", Value: format.Value{Kind: format.ValueText, Bytes: []byte("abc")}}}, rt))
	require.False(t, rtBoxMayMatch(box, []Constraint{{Column: 1, Op: "=", Value: format.Value{Kind: format.ValueFloat, Float: math.NaN()}}}, rt))
	require.False(t, rtBoxMayMatch(box, []Constraint{{Column: 1, Op: "<", Value: format.Value{Kind: format.ValueFloat, Float: 0}}}, rt))
	require.False(t, rtBoxMayMatch(box, []Constraint{{Column: 2, Op: ">", Value: format.Value{Kind: format.ValueFloat, Float: 10}}}, rt))

	// 5. RTreeTable NaN coordinate constraint + collapseRoot missing child + quadraticSplit / splitLeaf minCells clamping.
	_, _, _, err = rt.normalizeRow([]format.Value{
		{Kind: format.ValueInt, Int: 1},
		{Kind: format.ValueFloat, Float: math.NaN()},
		{Kind: format.ValueFloat, Float: 1},
	})
	require.Error(t, err)

	rt.nodes = map[int64]*rtNode{1: {nodeno: 1, height: 1, cells: []rtCell{{key: 99}}}}
	rt.collapseRoot(newRTDirty())

	entries := []rtCell{
		{key: 1, coord: []float32{0, 1}},
		{key: 2, coord: []float32{100, 101}},
		{key: 3, coord: []float32{99, 100}},
		{key: 4, coord: []float32{98, 99}},
	}
	l, r := quadraticSplit(entries, 1, 10) // minCells > n/2 clamped to n/2=2; hits len(left)+remaining <= minCells
	require.Len(t, l, 2)
	require.Len(t, r, 2)

	rt.maxCells = 3
	rt.minCells = 0
	rt.nextNode = 2
	rt.nodes = map[int64]*rtNode{1: {nodeno: 1, height: 0, cells: entries[:3]}}
	rt.parent = map[int64]int64{}
	rt.rowidLeaf = map[int64]int64{}
	require.NoError(t, rt.insertIntoNodeLocked(ctx, rt.nodes[1], entries[3], newRTDirty()))

	// 6. R-Tree shadow-backed tests: cyclic parent error on reload, and invalidateLocked on failed commit during Insert/Update/Delete.
	ms := newMemShadowStore(t, "rt_node", "rt_rowid", "rt_parent")
	rt2Raw, err := m.Create([]string{"rt", "id", "x1", "x2"})
	require.NoError(t, err)
	rt2 := rt2Raw.(*RTreeTable)
	rt2.SetStore(ms)
	require.NoError(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return rt2.InitShadow(ctx, tx, 4096, 0)
	}))
	row1 := []format.Value{
		{Kind: format.ValueInt, Int: 1},
		{Kind: format.ValueFloat, Float: 0},
		{Kind: format.ValueFloat, Float: 5},
	}
	_, err = rt2.InsertReturningRowID(ctx, row1)
	require.NoError(t, err)

	// Inject commit failures to hit defer invalidateLocked in InsertReturningRowID, Update, Delete.
	ms.failNext = true
	_, err = rt2.InsertReturningRowID(ctx, []format.Value{
		{Kind: format.ValueInt, Int: 2},
		{Kind: format.ValueFloat, Float: 1},
		{Kind: format.ValueFloat, Float: 6},
	})
	require.Error(t, err)
	require.False(t, rt2.loaded)

	ms.failNext = true
	require.Error(t, rt2.Update(ctx, 1, []format.Value{
		{Kind: format.ValueInt, Int: 1},
		{Kind: format.ValueFloat, Float: 2},
		{Kind: format.ValueFloat, Float: 7},
	}))
	require.False(t, rt2.loaded)

	ms.failNext = true
	require.Error(t, rt2.Delete(ctx, 1))
	require.False(t, rt2.loaded)

	// Cyclic parent relation (node 1 -> parent 2, node 2 -> parent 1) fails reloadFromShadowLocked.
	ms.insertRow(t, "rt_node", 2, []format.Value{
		{Kind: format.ValueInt, Int: 2},
		{Kind: format.ValueBlob, Bytes: make([]byte, rt2.nodeSize)},
	})
	ms.insertRow(t, "rt_parent", 1, []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueInt, Int: 2}})
	ms.insertRow(t, "rt_parent", 2, []format.Value{{Kind: format.ValueInt, Int: 2}, {Kind: format.ValueInt, Int: 1}})
	rt2.loaded = false
	_, err = rt2.Open(ctx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cyclic parent")
}

func TestVTab_FTS5IdxLookupOptimizeMergeAndContinuations(t *testing.T) {
	ctx := context.Background()
	ms := newMemShadowStore(t, "ft_data", "ft_content", "ft_docsize", "ft_config", "ft_idx")
	m := &FTS5Module{}
	tbl, err := m.Create([]string{"ft", "title", "body"})
	require.NoError(t, err)
	ft := tbl.(*FTS5Table)
	ft.SetStore(ms)
	require.NoError(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft.InitShadow(ctx, tx, 4096, 0)
	}))

	// pgsz validation and configuration.
	require.Error(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("pgsz")}}))
	require.Error(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("pgsz")}, {Kind: format.ValueInt, Int: 8}}))
	require.NoError(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("pgsz")}, {Kind: format.ValueInt, Int: 64}}))

	// Empty table optimize/merge are safe no-ops.
	require.NoError(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("optimize")}}))
	require.NoError(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("merge")}, {Kind: format.ValueInt, Int: 0}}))

	// Insert multiple documents across separate segments (including rowid > 127 for multi-byte varints).
	docs := []struct {
		id    int64
		title string
		body  string
	}{
		{1, "alpha bravo charlie delta echo foxtrot", "golf hotel india juliet"},
		{2, "alpha kilo lima mike november oscar", "papa quebec romeo sierra"},
		{300, "alpha tango uniform victor whiskey xray", "yankee zulu specialterm"},
		{400, "alpha deleteddoc uniqueold", "transient content"},
	}
	for _, d := range docs {
		_, err := ft.InsertReturningRowID(ctx, format.Value{Kind: format.ValueInt, Int: d.id}, []format.Value{
			{Kind: format.ValueText, Bytes: []byte(d.title)},
			{Kind: format.ValueText, Bytes: []byte(d.body)},
		})
		require.NoError(t, err)
	}
	require.NoError(t, ft.Delete(ctx, 400))
	require.Greater(t, len(ft.structure.levels[0].segs), 3)

	// Verify multi-page segment lookup via _idx (missing and present terms).
	got, err := ft.loadTermIndex(ctx, "specialterm")
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, int64(300), got[0].rowid)
	missing, err := ft.loadTermIndex(ctx, "nonexistentterm")
	require.NoError(t, err)
	require.Empty(t, missing)

	// Partial merge with positive and negative budgets reduces segment count while keeping query accuracy.
	beforeSegs := len(ft.structure.levels[0].segs)
	require.NoError(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("merge")}, {Kind: format.ValueInt, Int: 2}}))
	require.Less(t, len(ft.structure.levels[0].segs), beforeSegs)
	require.NoError(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("merge")}, {Kind: format.ValueInt, Int: -2}}))

	// Full optimize compacts everything into 1 segment and purges tombstones.
	require.NoError(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("optimize")}}))
	require.Len(t, ft.structure.levels, 1)
	require.Len(t, ft.structure.levels[0].segs, 1)
	// Second optimize on already-optimal single segment is a no-op (cookie unchanged).
	cookieBefore := ft.cookie
	require.NoError(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("optimize")}}))
	require.Equal(t, cookieBefore, ft.cookie)
	// Merge with single segment is a no-op.
	require.NoError(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("merge")}, {Kind: format.ValueInt, Int: 4}}))
	require.Equal(t, cookieBefore, ft.cookie)

	// Verify merged multi-page segment lookup via _idx finds first, middle, last terms and omits deleted doc.
	require.Greater(t, ft.structure.levels[0].segs[0].pgnoLast, int64(1))
	alphaDocs, err := ft.loadTermIndex(ctx, "alpha")
	require.NoError(t, err)
	require.Len(t, alphaDocs, 3)
	delDocs, err := ft.loadTermIndex(ctx, "uniqueold")
	require.NoError(t, err)
	require.Empty(t, delDocs)
	require.NoError(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("integrity-check")}}))

	// Test SQLite-format multi-page doclist continuations (firstOff > 4 and firstOff == 0).
	// Page 1: term "0split" with rowid=1 pos=0, then partial rowid=2 delta+nPos (missing final pos byte 0x03).
	// Page 2: pure continuation with firstOff == 0 (adds the missing pos byte 0x03 for rowid=2).
	// Page 3: continuation with firstOff == 4 (starts absolute rowid=5 pos=0) followed by new term "0tail" at offset 7.
	segID := int64(99)
	p1 := []byte{
		0x00, 0x00, 0x00, 0x10, // firstOff=0, szLeaf=16
		0x06, '0', 's', 'p', 'l', 'i', 't', // term "0split" (bytes 4..11)
		0x01, 0x02, 0x02, // rowid=1, nPos=2, pos=0
		0x01, 0x02, // rowid delta=1 (rowid=2), nPos=2 (pos byte split onto next page)
		0x04, // pgidx: term 0 at offset 4
	}
	p2 := []byte{
		0x00, 0x00, 0x00, 0x05, // firstOff=0 (pure continuation), szLeaf=5
		0x03, // completes rowid=2 pos=1 (0x03 - 2 = 1)
	}
	p3 := []byte{
		0x00, 0x04, 0x00, 0x10, // firstOff=4, szLeaf=16
		0x05, 0x02, 0x02, // absolute rowid=5, nPos=2, pos=0 (bytes 4..7)
		0x05, '0', 't', 'a', 'i', 'l', // new term "0tail" at offset 7 (bytes 7..13)
		0x07, 0x02, 0x02, // rowid=7, nPos=2, pos=0 (bytes 13..16)
		0x07, // pgidx: first new term starts at offset 7
	}
	ms.insertRow(t, "ft_data", fts5SegmentRowid(segID, 1), []format.Value{{Kind: format.ValueInt, Int: fts5SegmentRowid(segID, 1)}, {Kind: format.ValueBlob, Bytes: p1}})
	ms.insertRow(t, "ft_data", fts5SegmentRowid(segID, 2), []format.Value{{Kind: format.ValueInt, Int: fts5SegmentRowid(segID, 2)}, {Kind: format.ValueBlob, Bytes: p2}})
	ms.insertRow(t, "ft_data", fts5SegmentRowid(segID, 3), []format.Value{{Kind: format.ValueInt, Int: fts5SegmentRowid(segID, 3)}, {Kind: format.ValueBlob, Bytes: p3}})
	contSeg := fts5Segment{segid: segID, pgnoFirst: 1, pgnoLast: 3}
	splitDocs, err := ft.segmentTermDoclist(ctx, ms.ReadHandle(), ms.roots["ft_data"], contSeg, "split")
	require.NoError(t, err)
	require.Len(t, splitDocs, 3)
	require.Equal(t, int64(1), splitDocs[0].rowid)
	require.Equal(t, int64(2), splitDocs[1].rowid)
	require.Equal(t, []uint64{fts5PackPos(0, 1)}, splitDocs[1].poslist)
	require.Equal(t, int64(5), splitDocs[2].rowid)

	// Verify readSegmentTerms also stitches continuations cleanly.
	seenTerms := map[string][]int64{}
	require.NoError(t, ft.readSegmentTerms(ctx, ms.ReadHandle(), ms.roots["ft_data"], contSeg, func(term string, docs []fts5DocEntry) error {
		for _, d := range docs {
			seenTerms[term] = append(seenTerms[term], d.rowid)
		}
		return nil
	}))
	require.Equal(t, []int64{1, 2, 5}, seenTerms["split"])
	require.Equal(t, []int64{7}, seenTerms["tail"])

	// Deleting all remaining docs and optimizing empties all segments cleanly.
	for _, id := range []int64{1, 2, 300} {
		require.NoError(t, ft.Delete(ctx, id))
	}
	require.NoError(t, ft.Command(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("optimize")}}))
	require.Empty(t, ft.structure.levels)
}

func TestVTab_FTS5ErrorAndEdgePaths(t *testing.T) {
	ctx := context.Background()

	// 1. fts5DecodeStructure: V2 interior level (l > 0) with 5 extra varints, plus truncated V2 interior level.
	v1 := fts5EncodeStructure(0, []fts5Level{
		{},
		{segs: []fts5Segment{{segid: 1, pgnoFirst: 1, pgnoLast: 1}}},
	}, 0)
	v2 := append(append(append([]byte(nil), v1[:4]...), 0xff, 0x00, 0x00, 0x01), v1[4:]...)
	v2Valid := append(append([]byte(nil), v2...), 0, 1, 2, 3, 4)
	stV2, err := fts5DecodeStructure(v2Valid)
	require.NoError(t, err)
	require.Len(t, stV2.levels, 2)
	require.Len(t, stV2.levels[1].segs, 1)
	// Truncated V2 interior fields (>= 5 bytes remaining with incomplete 9-byte varint):
	v2Trunc := append(append([]byte(nil), v2...), 0x80, 0x80, 0x80, 0x80, 0x80)
	_, err = fts5DecodeStructure(v2Trunc)
	require.Error(t, err)

	// 2. fts5Leaf.parseTerms corruption branches & fts5AppendContinuation early returns.
	// a) prefix > len(prev) on 2nd term.
	badPrefix := &fts5Leaf{
		szLeaf: 12,
		data: []byte{
			0, 0, 0, 12,
			0x02, '0', 'a', // term 0 at offset 4 (len 2, next offset 7)
			0x09, 0x01, 'b', // term 1 at offset 7: prefix=9 > len("0a")=2!
			0, 0,
			0x04, 0x03, // pgidx: start[0]=4, start[1]=4+3=7
		},
	}
	_, _, _, err = badPrefix.parseTerms()
	require.Error(t, err)

	// b) term length exceeds remaining leaf bytes.
	badTermLen := &fts5Leaf{
		szLeaf: 7,
		data: []byte{
			0, 0, 0, 7,
			0x20, '0', 'a', // term len=32 > remaining 2 bytes
			0x04, // pgidx: start[0]=4
		},
	}
	_, _, _, err = badTermLen.parseTerms()
	require.Error(t, err)

	// c) docEnd < i (next term's start offset overlaps preceding term bytes).
	badDocEnd := &fts5Leaf{
		szLeaf: 10,
		data: []byte{
			0, 0, 0, 10,
			0x04, '0', 'a', 'b', 'c', 0x01, // term 0 occupies [4..9]
			0x04, 0x01, // pgidx: start[0]=4, start[1]=5 (< i=9 -> docEnd=5 < 9!)
		},
	}
	_, _, _, err = badDocEnd.parseTerms()
	require.Error(t, err)

	// d) fts5AppendContinuation with nil chunks or contEnd <= 4.
	require.Nil(t, fts5AppendContinuation(nil, []byte{0, 0, 0, 4}, 4))
	ch := [][]byte{{1}}
	require.Equal(t, ch, fts5AppendContinuation(ch, []byte{0, 0, 0, 4}, 4))

	// 3. writeSegmentLocked empty terms + write errors (dataRoot / idxRoot) and flushLocked error propagation.
	ms := newMemShadowStore(t, "fe_data", "fe_content", "fe_docsize", "fe_config", "fe_idx")
	m := &FTS5Module{}
	tblRaw, err := m.Create([]string{"fe", "body"})
	require.NoError(t, err)
	ft := tblRaw.(*FTS5Table)
	ft.SetStore(ms)
	require.NoError(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft.InitShadow(ctx, tx, 4096, 0)
	}))
	// Empty terms exercises last == 0 -> last = 1 in writeSegmentLocked.
	require.NoError(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		pgLast, err := ft.writeSegmentLocked(ctx, tx, ms.roots["fe_data"], ms.roots["fe_idx"], 50, nil, nil, 4096, 0)
		require.NoError(t, err)
		require.Equal(t, int64(0), pgLast)
		return nil
	}))
	// Invalid dataRoot -> writeFTS5ShadowRow error (writeSegmentLocked + flushLocked).
	require.Error(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		_, err := ft.writeSegmentLocked(ctx, tx, 999, ms.roots["fe_idx"], 51, []string{"0a"}, [][]byte{{1, 2, 2}}, 4096, 0)
		return err
	}))
	// Invalid idxRoot -> IndexInserter.Insert error.
	require.Error(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		_, err := ft.writeSegmentLocked(ctx, tx, ms.roots["fe_data"], 999, 52, []string{"0a"}, [][]byte{{1, 2, 2}}, 4096, 0)
		return err
	}))
	// flushLocked error propagation when dataRoot is bad.
	savedDataRoot := ms.roots["fe_data"]
	ms.roots["fe_data"] = 999
	ft.pending = map[string]*fts5Doclist{"0x": {entries: []fts5DocEntry{{rowid: 1}}}}
	require.Error(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft.flushLocked(ctx, tx, 4096, 0)
	}))
	ft.pending = nil
	ms.roots["fe_data"] = savedDataRoot

	// 4. segmentTermDoclist, readDoclistContinuations, readSegmentTerms error paths.
	// a) segmentTermDoclist _idx FindLE error (idxRoot points to table page 1).
	savedIdxRoot := ms.roots["fe_idx"]
	ms.roots["fe_idx"] = 1
	_, err = ft.segmentTermDoclist(ctx, ms.ReadHandle(), ms.roots["fe_data"], fts5Segment{segid: 1, pgnoFirst: 1, pgnoLast: 2}, "a")
	require.Error(t, err)
	ms.roots["fe_idx"] = savedIdxRoot

	// b) readDoclistContinuations: bad dataRoot (readFTS5ShadowRow error), missing/short blob, corrupt parseTerms.
	_, err = ft.readDoclistContinuations(ctx, ms.ReadHandle(), 999, fts5Segment{segid: 1, pgnoFirst: 1, pgnoLast: 2}, 2, [][]byte{{1}})
	require.Error(t, err)
	// Missing page 2 breaks cleanly.
	gotCh, err := ft.readDoclistContinuations(ctx, ms.ReadHandle(), ms.roots["fe_data"], fts5Segment{segid: 77, pgnoFirst: 1, pgnoLast: 2}, 2, [][]byte{{1}})
	require.NoError(t, err)
	require.Len(t, gotCh, 1)
	// Corrupt continuation page 2 triggers parseTerms error in both readDoclistContinuations and segmentTermDoclist!
	p1Good := []byte{
		0x00, 0x00, 0x00, 0x0d,
		0x03, '0', 'h', 'i',
		0x01, 0x02, 0x02,
		0x00, 0x00,
		0x04,
	}
	p2Corrupt := []byte{0x00, 0x00, 0x00, 0x07, 0x20, '0', 'a', 0x04} // term len > remaining
	ms.insertRow(t, "fe_data", fts5SegmentRowid(78, 1), []format.Value{{Kind: format.ValueInt, Int: fts5SegmentRowid(78, 1)}, {Kind: format.ValueBlob, Bytes: p1Good}})
	ms.insertRow(t, "fe_data", fts5SegmentRowid(78, 2), []format.Value{{Kind: format.ValueInt, Int: fts5SegmentRowid(78, 2)}, {Kind: format.ValueBlob, Bytes: p2Corrupt}})
	seg78 := fts5Segment{segid: 78, pgnoFirst: 1, pgnoLast: 2}
	_, err = ft.segmentTermDoclist(ctx, ms.ReadHandle(), ms.roots["fe_data"], seg78, "hi")
	require.Error(t, err)

	// c) readSegmentTerms: bad dataRoot, missing page continue, corrupt parseTerms, callback error on mid-page & flushActive.
	require.Error(t, ft.readSegmentTerms(ctx, ms.ReadHandle(), 999, seg78, func(string, []fts5DocEntry) error { return nil }))
	require.NoError(t, ft.readSegmentTerms(ctx, ms.ReadHandle(), ms.roots["fe_data"], fts5Segment{segid: 88, pgnoFirst: 1, pgnoLast: 2}, func(string, []fts5DocEntry) error { return nil }))
	require.Error(t, ft.readSegmentTerms(ctx, ms.ReadHandle(), ms.roots["fe_data"], seg78, func(string, []fts5DocEntry) error { return nil }))

	// Two-term leaf page on page 1 + single-term leaf page on page 2 for callback error tests:
	twoTermLeaf := []byte{
		0x00, 0x00, 0x00, 0x16, // szLeaf=22
		0x03, '0', 'a', 'a', 0x01, 0x02, 0x02, // term 0 at 4..11
		0x00, 0x03, '0', 'b', 'b', 0x02, 0x02, 0x02, // term 1 at 11..19 (prefix=0)
		0x00, 0x00, 0x00, // padding to 22
		0x04, 0x07, // pgidx: 4, 4+7=11
	}
	ms.insertRow(t, "fe_data", fts5SegmentRowid(79, 1), []format.Value{{Kind: format.ValueInt, Int: fts5SegmentRowid(79, 1)}, {Kind: format.ValueBlob, Bytes: twoTermLeaf}})
	ms.insertRow(t, "fe_data", fts5SegmentRowid(79, 2), []format.Value{{Kind: format.ValueInt, Int: fts5SegmentRowid(79, 2)}, {Kind: format.ValueBlob, Bytes: p1Good}})
	seg79 := fts5Segment{segid: 79, pgnoFirst: 1, pgnoLast: 2}
	cbErr := errors.New("stop scan")
	// Fail on mid-page term 0 ("aa").
	require.ErrorIs(t, ft.readSegmentTerms(ctx, ms.ReadHandle(), ms.roots["fe_data"], seg79, func(term string, _ []fts5DocEntry) error {
		if term == "aa" {
			return cbErr
		}
		return nil
	}), cbErr)
	// Fail on flushActive between page 1 ("bb") and page 2 ("hi").
	require.ErrorIs(t, ft.readSegmentTerms(ctx, ms.ReadHandle(), ms.roots["fe_data"], seg79, func(term string, _ []fts5DocEntry) error {
		if term == "bb" {
			return cbErr
		}
		return nil
	}), cbErr)

	// 5. mergeSegmentsInTx & deleteSegmentIdxRows error paths.
	// a) ensureLoadedLocked error (structure nil + missing _data).
	ftUnloaded := &FTS5Table{name: "fe", store: ms}
	delete(ms.roots, "fe_data")
	require.Error(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ftUnloaded.mergeSegmentsInTx(ctx, tx, 0, true)
	}))
	// b) missing _data after loaded.
	ft.structure = &fts5Structure{levels: []fts5Level{{segs: []fts5Segment{seg78}}}}
	require.Error(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft.mergeSegmentsInTx(ctx, tx, 0, true)
	}))
	ms.roots["fe_data"] = savedDataRoot
	// c) missing _idx after loaded.
	delete(ms.roots, "fe_idx")
	require.Error(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft.mergeSegmentsInTx(ctx, tx, 0, true)
	}))
	ms.roots["fe_idx"] = savedIdxRoot
	// d) readSegmentTerms error inside mergeSegmentsInTx (seg78 has corrupt page 2).
	ft.structure = &fts5Structure{levels: []fts5Level{{segs: []fts5Segment{seg78}}}}
	require.Error(t, ms.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft.mergeSegmentsInTx(ctx, tx, 0, true)
	}))

	// e) Insert two real segments so mergeSegmentsInTx exercises deleteFTS5ShadowRow, deleteSegmentIdxRows, and writeSegmentLocked errors.
	ft2Raw, err := m.Create([]string{"fe", "body"})
	require.NoError(t, err)
	ft2 := ft2Raw.(*FTS5Table)
	ms2 := newMemShadowStore(t, "fe_data", "fe_content", "fe_docsize", "fe_config", "fe_idx")
	ft2.SetStore(ms2)
	require.NoError(t, ms2.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft2.InitShadow(ctx, tx, 4096, 0)
	}))
	_, err = ft2.InsertReturningRowID(ctx, format.Value{Kind: format.ValueInt, Int: 1}, []format.Value{{Kind: format.ValueText, Bytes: []byte("hello world")}})
	require.NoError(t, err)
	_, err = ft2.InsertReturningRowID(ctx, format.Value{Kind: format.ValueInt, Int: 2}, []format.Value{{Kind: format.ValueText, Bytes: []byte("hello again")}})
	require.NoError(t, err)

	// Read-only tx fails deleteFTS5ShadowRow inside mergeSegmentsInTx, and fails IndexDeleter.Delete inside deleteSegmentIdxRows.
	roTx, err := ms2.wp.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	require.Error(t, ft2.mergeSegmentsInTx(ctx, roTx, 0, true))
	require.Error(t, deleteSegmentIdxRows(ctx, roTx, ms2.ReadHandle(), ms2.roots["fe_idx"], 4096, 0, 1))
	require.NoError(t, roTx.Rollback())

	// Bad _idx root (table page 1) fails deleteSegmentIdxRows SeekGE inside mergeSegmentsInTx!
	savedIdx2 := ms2.roots["fe_idx"]
	ms2.roots["fe_idx"] = 1
	require.Error(t, ms2.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return ft2.mergeSegmentsInTx(ctx, tx, 0, true)
	}))
	ms2.roots["fe_idx"] = savedIdx2

	// deleteSegmentIdxRows ic.Next error: construct a 2-cell interior _idx page whose right child points to missing page 999.
	var badIdxRoot pager.PageNo
	require.NoError(t, ms2.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		leafPg, leafBuf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		lpb, err := format.NewLeafPage(format.LeafIndex, leafBuf, uint32(leafPg))
		require.NoError(t, err)
		rec1 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 5}, {Kind: format.ValueBlob, Bytes: nil}, {Kind: format.ValueInt, Int: 2}})
		require.NoError(t, lpb.InsertLeafCell(0, format.EncodeIndexLeafCell(uint64(len(rec1)), rec1, 0).Bytes))

		intPg, intBuf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		clear(intBuf)
		intBuf[0] = byte(format.InteriorIndex)
		binary.BigEndian.PutUint16(intBuf[5:7], 4096)
		binary.BigEndian.PutUint32(intBuf[8:12], 999) // missing right child!
		btInt, err := format.DecodeBTreePage(intBuf, uint32(intPg), 0)
		require.NoError(t, err)
		ipb := format.LoadPageBuilder(btInt, intBuf)
		rec2 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 5}, {Kind: format.ValueBlob, Bytes: []byte("0z")}, {Kind: format.ValueInt, Int: 4}})
		require.NoError(t, ipb.InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(leafPg), uint64(len(rec2)), rec2, 0).Bytes))
		badIdxRoot = intPg
		return nil
	}))
	require.Error(t, ms2.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return deleteSegmentIdxRows(ctx, tx, ms2.ReadHandle(), int64(badIdxRoot), 4096, 0, 5)
	}))

	// writeSegmentLocked error inside mergeSegmentsInTx: commit a valid empty LeafIndex (so deleteSegmentIdxRows
	// reads 0 keys cleanly via pgr), then corrupt its dirty buffer in tx so writeSegmentLocked fails on Insert!
	var emptyIdx pager.PageNo
	require.NoError(t, ms2.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		pg, buf, err := tx.Allocate(ctx)
		require.NoError(t, err)
		_, err = format.NewLeafPage(format.LeafIndex, buf, uint32(pg))
		require.NoError(t, err)
		emptyIdx = pg
		return nil
	}))
	ms2.roots["fe_idx"] = int64(emptyIdx)
	require.Error(t, ms2.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		dBuf, err := tx.DirtyPage(ctx, emptyIdx)
		require.NoError(t, err)
		dBuf[0] = 0xFF // corrupt dirty page type so writeSegmentLocked IndexInserter fails
		return ft2.mergeSegmentsInTx(ctx, tx, 0, true)
	}))
	ms2.roots["fe_idx"] = savedIdx2
}
