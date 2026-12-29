package vtab

import (
	"context"
	"fmt"
	"sort"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// fts5SegmentWriter serializes terms into segment leaf pages using the
// SQLite FTS5 leaf layout: a 4-byte header ([0:2] first-rowid offset,
// [2:4] page size including header), prefix-compressed term records with
// their doclists, and a trailing pgidx of varint term offsets.
type fts5SegmentWriter struct {
	pgsz          int
	segid         int64
	pgno          int64
	buf           []byte // current leaf (starts with 4 zero header bytes)
	pgidx         []byte
	iPrevOff      int
	first         bool
	prevTerm      []byte
	leaves        [][]byte // flushed leaves (pgno 1..n)
	firstTerm     [][]byte // first stored term of each flushed leaf (pgno 1..n)
	firstTermCur  []byte   // first term written to the current page
	firstRowidOff int
	firstRowidSet bool
	rowidFirst    bool
}

func newFTS5SegmentWriter(segid int64, pgsz int) *fts5SegmentWriter {
	return &fts5SegmentWriter{
		pgsz:       pgsz,
		segid:      segid,
		pgno:       1,
		buf:        make([]byte, 4, pgsz+20),
		iPrevOff:   0,
		first:      true,
		rowidFirst: true,
	}
}

func (w *fts5SegmentWriter) maxLeafSize() int {
	if w.pgsz > 65535 {
		return 65535
	}
	return w.pgsz
}

// writeTerm appends one term and its encoded doclist, splitting oversized
// doclists across continuation leaf pages so the 16-bit szLeaf header never
// truncates.
func (w *fts5SegmentWriter) writeTerm(term string, doclist []byte) {
	maxLeaf := w.maxLeafSize()
	// Term bytes are prefixed with '0' (FTS5_MAIN_PREFIX) before the
	// dictionary ordering, matching the reference index.
	stored := append([]byte{FTS5MainPrefix}, term...)
	if len(w.buf) > 4 && len(w.buf)+len(w.pgidx)+len(stored)+len(doclist)+12 >= maxLeaf {
		w.flushLeaf()
	}
	if w.first && len(w.firstTermCur) == 0 {
		w.firstTermCur = append([]byte{}, stored...)
	}
	// pgidx entry: offset delta (header-inclusive), first entry is 4 (or contEnd).
	var tmp [10]byte
	n := fts5PutVarint(tmp[:], uint64(len(w.buf)-w.iPrevOff))
	w.pgidx = append(w.pgidx, tmp[:n]...)
	w.iPrevOff = len(w.buf)

	if w.first {
		w.first = false
		n := fts5PutVarint(tmp[:], uint64(len(stored)))
		w.buf = append(w.buf, tmp[:n]...)
		w.buf = append(w.buf, stored...)
	} else {
		prefix := 0
		max := len(w.prevTerm)
		if len(stored) < max {
			max = len(stored)
		}
		for prefix < max && w.prevTerm[prefix] == stored[prefix] {
			prefix++
		}
		n := fts5PutVarint(tmp[:], uint64(prefix))
		w.buf = append(w.buf, tmp[:n]...)
		n = fts5PutVarint(tmp[:], uint64(len(stored)-prefix))
		w.buf = append(w.buf, tmp[:n]...)
		w.buf = append(w.buf, stored[prefix:]...)
	}
	w.prevTerm = append(w.prevTerm[:0], stored...)
	if len(w.buf)+len(doclist)+len(w.pgidx) <= maxLeaf {
		w.buf = append(w.buf, doclist...)
		return
	}
	w.writeSplitDoclist(doclist, maxLeaf)
}

func (w *fts5SegmentWriter) writeSplitDoclist(doclist []byte, maxLeaf int) {
	var tmp [10]byte
	pos := 0
	absRowID := int64(0)
	needAbsRowID := false
	for pos < len(doclist) {
		delta, n1 := fts5GetVarint(doclist[pos:])
		absRowID += int64(delta)
		restStart := pos + n1
		nPos, n2 := fts5GetVarint(doclist[restStart:])
		entryEnd := restStart + n2 + int(nPos>>1)
		if entryEnd > len(doclist) {
			entryEnd = len(doclist)
		}
		posPrev := pos
		pos = entryEnd

		var entryBytes []byte
		if needAbsRowID {
			k := fts5PutVarint(tmp[:], uint64(absRowID))
			entryBytes = make([]byte, k+(entryEnd-restStart))
			copy(entryBytes, tmp[:k])
			copy(entryBytes[k:], doclist[restStart:entryEnd])
		} else {
			entryBytes = doclist[posPrev:entryEnd]
		}

		avail := maxLeaf - len(w.buf) - len(w.pgidx)
		if len(entryBytes) <= avail {
			if needAbsRowID {
				w.markFirstRowidHere()
				needAbsRowID = false
			}
			w.buf = append(w.buf, entryBytes...)
			continue
		}

		// Entry does not fit on the current page. Build its absolute-rowid
		// form in case it starts at the beginning of a fresh continuation leaf.
		k := fts5PutVarint(tmp[:], uint64(absRowID))
		absEntryLen := k + (entryEnd - restStart)
		if len(w.buf) > 4 && (4+absEntryLen <= maxLeaf || avail < 10) {
			w.flushLeaf()
			entryBytes = make([]byte, absEntryLen)
			copy(entryBytes, tmp[:k])
			copy(entryBytes[k:], doclist[restStart:entryEnd])
			w.markFirstRowidHere()
			needAbsRowID = false
		} else if needAbsRowID {
			w.markFirstRowidHere()
			needAbsRowID = false
		}

		for len(entryBytes) > maxLeaf-len(w.buf)-len(w.pgidx) {
			take := maxLeaf - len(w.buf) - len(w.pgidx)
			w.buf = append(w.buf, entryBytes[:take]...)
			entryBytes = entryBytes[take:]
			w.flushLeaf()
			needAbsRowID = true
		}
		w.buf = append(w.buf, entryBytes...)
	}
}

func (w *fts5SegmentWriter) markFirstRowidHere() {
	if !w.firstRowidSet {
		off := len(w.buf)
		w.buf[0] = byte(off >> 8)
		w.buf[1] = byte(off)
		w.firstRowidSet = true
	}
}

// writeRowid records the first rowid written to a page in the header
// (called by the caller before appending a doclist that begins a page).
func (w *fts5SegmentWriter) writeFirstRowid(rowid int64) {
	if !w.firstRowidSet {
		var tmp [10]byte
		n := fts5PutVarint(tmp[:], uint64(rowid))
		w.markFirstRowidHere()
		w.buf = append(w.buf, tmp[:n]...)
	}
}

// flushLeaf writes the current leaf to the leaves list and resets.
func (w *fts5SegmentWriter) flushLeaf() {
	// Header [2:4] = total page size including the 4-byte header.
	w.buf[2] = byte(len(w.buf) >> 8)
	w.buf[3] = byte(len(w.buf))
	w.buf = append(w.buf, w.pgidx...)
	leaf := make([]byte, len(w.buf))
	copy(leaf, w.buf)
	w.leaves = append(w.leaves, leaf)
	w.firstTerm = append(w.firstTerm, append([]byte{}, w.firstTermCur...))
	w.buf = make([]byte, 4, w.pgsz+20)
	w.pgidx = w.pgidx[:0]
	w.iPrevOff = 0
	w.first = true
	w.prevTerm = w.prevTerm[:0]
	w.firstTermCur = w.firstTermCur[:0]
	w.firstRowidSet = false
	w.rowidFirst = true
	w.pgno++
}

// finish flushes the final leaf and returns (leaves, pgnoLast).
func (w *fts5SegmentWriter) finish() ([][]byte, int64) {
	if len(w.buf) > 4 {
		w.flushLeaf()
	}
	return w.leaves, w.pgno - 1
}

// FTS5MainPrefix is the first byte of every stored term ('0').
const FTS5MainPrefix = '0'

func (t *FTS5Table) effectivePgsz() int {
	if t.pgsz > 0 {
		return t.pgsz
	}
	return 4096
}

// writeSegmentLocked serializes sorted (terms, doclists) into _data leaf
// pages and _idx separator rows under segid, returning the last page
// number written.
func (t *FTS5Table) writeSegmentLocked(
	ctx context.Context,
	tx *pager.Tx,
	dataRoot, idxRoot int64,
	segid int64,
	terms []string,
	doclists [][]byte,
	pageSize, reserved uint32,
) (int64, error) {
	w := newFTS5SegmentWriter(segid, t.effectivePgsz())
	for i, term := range terms {
		w.writeTerm(term, doclists[i])
	}
	leaves, pgnoLast := w.finish()

	for i, leaf := range leaves {
		pgno := int64(i + 1)
		if err := writeFTS5ShadowRow(ctx, tx, dataRoot, pageSize, reserved, fts5SegmentRowid(segid, pgno), leaf); err != nil {
			return 0, err
		}
	}
	// _idx rows: page 1 carries an empty term (the writer's initial btterm);
	// pages 2..n carry their first stored term (pure continuation pages with
	// no new terms do not emit an _idx row). pgno = page*2.
	in := &btree.IndexInserter{
		Tx: tx, RootPage: pager.PageNo(idxRoot),
		PageSize: pageSize, Reserved: reserved,
	}
	last := int64(len(leaves))
	if last == 0 {
		last = 1
	}
	for pg := int64(1); pg <= last; pg++ {
		var term []byte
		if pg > 1 {
			if int(pg)-1 < len(w.firstTerm) {
				term = w.firstTerm[pg-1]
			}
			if len(term) == 0 {
				continue
			}
		}
		payload := format.EncodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: segid},
			{Kind: format.ValueBlob, Bytes: term},
			{Kind: format.ValueInt, Int: pg * 2},
		})
		if err := in.Insert(ctx, payload); err != nil {
			return 0, err
		}
	}
	return pgnoLast, nil
}

// flushLocked writes the accumulated pending doclists as one new
// segment and updates the structure record, docsize/averages records
// and the _idx table inside tx.
func (t *FTS5Table) flushLocked(ctx context.Context, tx *pager.Tx, pageSize uint32, reserved uint32) error {
	if len(t.pending) == 0 {
		return nil
	}
	dataRoot, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	idxRoot, ok := t.store.ShadowRoot(t.name + "_idx")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_idx shadow table not found", t.name, t.name)
	}
	// Sort terms (stored form prefixes every term with '0', preserving order).
	terms := make([]string, 0, len(t.pending))
	for term := range t.pending {
		terms = append(terms, term)
	}
	sort.Strings(terms)
	doclists := make([][]byte, len(terms))
	for i, term := range terms {
		doclists[i] = fts5EncodeDoclist(t.pending[term].entries, t.detail)
	}
	segid := t.nextSegid
	pgnoLast, err := t.writeSegmentLocked(ctx, tx, dataRoot, idxRoot, segid, terms, doclists, pageSize, reserved)
	if err != nil {
		return err
	}

	// Update the structure record.
	if t.structure == nil {
		t.structure = &fts5Structure{}
	}
	seg := fts5Segment{segid: segid, pgnoFirst: 1, pgnoLast: pgnoLast}
	// New segments join level 0 (SQLite appends there; higher levels
	// only hold merged segments).
	if len(t.structure.levels) == 0 {
		t.structure.levels = append(t.structure.levels, fts5Level{})
	}
	lvl := &t.structure.levels[0]
	lvl.segs = append(lvl.segs, seg)
	t.structure.nWriteCnt += pgnoLast
	if err := writeFTS5ShadowRow(ctx, tx, dataRoot, pageSize, reserved, fts5StructureRowid, fts5EncodeStructure(t.cookie, t.structure.levels, t.structure.nWriteCnt)); err != nil {
		return err
	}
	t.nextSegid = segid + 1
	t.pending = make(map[string]*fts5Doclist)
	return nil
}
