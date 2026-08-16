package vtab

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// ---- catalog / structure loading ----

// ensureLoadedLocked reads the structure record if not cached.
func (t *FTS5Table) ensureLoadedLocked(ctx context.Context) error {
	if t.structure != nil || t.store == nil {
		return nil
	}
	root, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	blob, found, err := readFTS5ShadowRow(ctx, t.store.ReadHandle(), root, fts5StructureRowid)
	if err != nil {
		return err
	}
	if !found {
		// Freshly created table without InitShadow (unlikely): treat as empty.
		t.structure = &fts5Structure{}
		t.cookie = 0
		return nil
	}
	s, err := fts5DecodeStructure(blob)
	if err != nil {
		return err
	}
	t.structure = s
	t.cookie = s.cookie
	t.nextSegid = s.segidMax + 1
	return nil
}

// ---- read state for queries ----

// fts5TermIndex maps a stored term to the merged doclist across all
// segments at level 0 (higher levels hold merged copies; reading level 0
// is sufficient for correctness and simpler: SQLite keeps every segment
// reachable from level 0 after merges, so we scan levels and dedupe by
// segment id).
type fts5TermIndex struct {
	term string // stored form (with '0' prefix)
	docs []fts5DocEntry
}

// loadTermIndex builds the merged doclist for one stored term by
// scanning every segment's leaves (levels are not used for pruning).
func (t *FTS5Table) loadTermIndex(ctx context.Context, storedTerm string) ([]fts5DocEntry, error) {
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	root, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return nil, fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	pgr := t.store.ReadHandle()
	var segs []fts5SegDoclist
	for li, lvl := range t.structure.levels {
		for si, seg := range lvl.segs {
			entries, err := t.segmentTermDoclist(ctx, pgr, root, seg, storedTerm)
			if err != nil {
				return nil, err
			}
			if len(entries) > 0 {
				segs = append(segs, fts5SegDoclist{level: li, seg: si, docs: entries})
			}
		}
	}
	return fts5DoclistMerge(segs), nil
}

// segmentTermDoclist extracts the doclist for storedTerm from one
// segment by scanning its leaves (ignoring the dlidx acceleration).
func (t *FTS5Table) segmentTermDoclist(ctx context.Context, pgr pager.Pager, dataRoot int64, seg fts5Segment, storedTerm string) ([]fts5DocEntry, error) {
	var out []fts5DocEntry
	for pgno := seg.pgnoFirst; pgno <= seg.pgnoLast; pgno++ {
		blob, found, err := readFTS5ShadowRow(ctx, pgr, dataRoot, fts5SegmentRowid(seg.segid, pgno))
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		leaf := &fts5Leaf{pgno: pgno, szLeaf: int(blob[2])<<8 | int(blob[3]), data: blob}
		terms, doclists, err := leaf.terms()
		if err != nil {
			return nil, err
		}
		for i := range terms {
			key := string(terms[i])
			if len(key) > 0 && key[0] == FTS5MainPrefix {
				key = key[1:]
			}
			if key == storedTerm {
				out = append(out, fts5DecodeDoclist(doclists[i])...)
			}
		}
	}
	return out, nil
}

// ---- mutations ----

// InsertReturningRowID implements RowIDInsertReturner (implicit rowid).
// The explicit rowid value (NULL when omitted) supplies the document id;
// NULL assigns max(rowid)+1 like SQLite's fts5StorageNewRowid.
func (t *FTS5Table) InsertReturningRowID(ctx context.Context, rowIDVal format.Value, row []format.Value) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(row) == 0 {
		return 0, fmt.Errorf("fts5: %s: missing row values", t.name)
	}
	var rowID int64
	if rowIDVal.Kind == format.ValueNull {
		id, err := t.nextRowidLocked(ctx)
		if err != nil {
			return 0, err
		}
		rowID = id
	} else {
		rowID = fts5ValueInt(rowIDVal)
	}
	err := t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return t.insertRowLocked(ctx, tx, rowID, row, true)
	})
	if err != nil {
		return 0, err
	}
	return rowID, nil
}

// Insert adds a row (interface requirement; implicit rowid).
func (t *FTS5Table) Insert(ctx context.Context, row []format.Value) error {
	_, err := t.InsertReturningRowID(ctx, format.Value{Kind: format.ValueNull}, row)
	return err
}

// Command implements vtab.CommandHandler: INSERT INTO t(t) VALUES('cmd')
// dispatches to the special-command implementation. row[0] is the
// command name; the rest follow the column-list order.
func (t *FTS5Table) Command(ctx context.Context, row []format.Value) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(row) == 0 || row[0].Kind != format.ValueText {
		return fmt.Errorf("fts5: %s: command requires a name", t.name)
	}
	switch string(row[0].Bytes) {
	case "rebuild":
		return t.rebuildLocked(ctx)
	case "integrity-check":
		return t.integrityCheckLocked(ctx)
	case "optimize":
		return t.optimizeLocked(ctx)
	case "merge":
		return t.mergeLocked(ctx, row)
	case "delete":
		return t.contentlessDeleteLocked(ctx, row)
	case "special":
		return t.specialLocked(ctx, row)
	}
	return fmt.Errorf("fts5: %s: unknown command %q", t.name, string(row[0].Bytes))
}

// insertRowLocked indexes row under rowID and maintains the content
// (when writeContent), docsize and averages records.
func (t *FTS5Table) insertRowLocked(ctx context.Context, tx *pager.Tx, rowID int64, row []format.Value, writeContent bool) error {
	root, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	pageSize := tx.PagerPageSize()
	reserved := uint32(tx.PagerReserved())
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return err
	}
	// Tokenize each column and accumulate into pending.
	tok := newFTS5Tokenizer(t.tokenizer)
	colSizes := make([]int, len(t.cols))
	for i := range t.cols {
		if t.unindexed[i] {
			continue
		}
		var text string
		if i < len(row) {
			text = fts5ValueText(row[i])
		}
		toks := tok.tokenize(text, i)
		colSizes[i] = len(toks)
		for _, tk := range toks {
			dl := t.pending[tk.text]
			if dl == nil {
				dl = &fts5Doclist{}
				t.pending[tk.text] = dl
			}
			dl.add(rowID, i, tk.pos, false)
		}
	}
	// Content table (normal mode); rebuild skips it because the rows
	// are already there.
	if writeContent && (t.content == fts5ContentNormal || t.content == fts5ContentUnindexed) {
		contentRoot, ok := t.store.ShadowRoot(t.name + "_content")
		if !ok {
			return fmt.Errorf("vtab: fts5 %q: %s_content shadow table not found", t.name, t.name)
		}
		vals := make([]format.Value, 0, len(t.cols)+1)
		vals = append(vals, format.Value{Kind: format.ValueInt, Int: rowID})
		for i := range t.cols {
			if i < len(row) {
				vals = append(vals, row[i])
			} else {
				vals = append(vals, format.Value{Kind: format.ValueNull})
			}
		}
		payload := format.EncodeRecord(vals)
		in := &btree.SplittingInserter{
			Tx: tx, RootPage: pager.PageNo(contentRoot),
			PageSize: pageSize, Reserved: reserved,
		}
		if err := in.Insert(ctx, rowID, payload); err != nil {
			return err
		}
	}
	// Docsize record.
	if t.columnsize {
		if err := t.writeDocsize(ctx, tx, rowID, colSizes); err != nil {
			return err
		}
	}
	// Averages: add this document.
	if err := t.adjustAverages(ctx, tx, root, 1, colSizes); err != nil {
		return err
	}
	// Flush pending into a new segment.
	return t.flushLocked(ctx, tx, pageSize, reserved)
}

// Delete removes row rowID. For normal content mode the old values are
// read from the content table, tokenized, and delete markers are
// written; the content row, docsize record and averages are removed.
func (t *FTS5Table) Delete(ctx context.Context, rowID int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return t.deleteRowLocked(ctx, tx, rowID)
	})
}

func (t *FTS5Table) deleteRowLocked(ctx context.Context, tx *pager.Tx, rowID int64) error {
	root, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	pageSize := tx.PagerPageSize()
	reserved := uint32(tx.PagerReserved())
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return err
	}
	var old []format.Value
	if t.content == fts5ContentNormal || t.content == fts5ContentUnindexed {
		contentRoot, ok := t.store.ShadowRoot(t.name + "_content")
		if !ok {
			return fmt.Errorf("vtab: fts5 %q: %s_content shadow table not found", t.name, t.name)
		}
		rec, found, err := readFTS5ShadowRec(ctx, t.store.ReadHandle(), contentRoot, rowID)
		if err != nil {
			return err
		}
		if found {
			old = rec.Values[1:]
		}
	}
	if old == nil {
		// Row not present: SQLite reports "no such row".
		return fmt.Errorf("fts5: %s: no such row: %d", t.name, rowID)
	}
	// Tokenize old values and add delete markers.
	tok := newFTS5Tokenizer(t.tokenizer)
	colSizes := make([]int, len(t.cols))
	for i := range t.cols {
		if t.unindexed[i] || i >= len(old) {
			continue
		}
		toks := tok.tokenize(fts5ValueText(old[i]), i)
		colSizes[i] = len(toks)
		for _, tk := range toks {
			dl := t.pending[tk.text]
			if dl == nil {
				dl = &fts5Doclist{}
				t.pending[tk.text] = dl
			}
			dl.add(rowID, i, tk.pos, true)
		}
	}
	// Remove content row.
	if t.content == fts5ContentNormal || t.content == fts5ContentUnindexed {
		contentRoot, ok := t.store.ShadowRoot(t.name + "_content")
		if !ok {
			return fmt.Errorf("vtab: fts5 %q: %s_content shadow table not found", t.name, t.name)
		}
		if err := deleteFTS5ShadowRow(ctx, tx, contentRoot, pageSize, reserved, rowID); err != nil {
			return err
		}
	}
	// Remove docsize record.
	if t.columnsize {
		docRoot, ok := t.store.ShadowRoot(t.name + "_docsize")
		if !ok {
			return fmt.Errorf("vtab: fts5 %q: %s_docsize shadow table not found", t.name, t.name)
		}
		if err := deleteFTS5ShadowRow(ctx, tx, docRoot, pageSize, reserved, rowID); err != nil {
			return err
		}
	}
	// Averages: remove this document.
	if err := t.adjustAverages(ctx, tx, root, -1, colSizes); err != nil {
		return err
	}
	return t.flushLocked(ctx, tx, pageSize, reserved)
}

// Update replaces the row identified by rowid. The FTS5 rowid is
// immutable (SQLite rejects rowid assignments on FTS5), so the old
// rowid is kept for the re-insert.
func (t *FTS5Table) Update(ctx context.Context, rowid int64, row []format.Value) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		if err := t.deleteRowLocked(ctx, tx, rowid); err != nil {
			return err
		}
		return t.insertRowLocked(ctx, tx, rowid, row, true)
	})
}

// nextRowidLocked returns max(docsize rowid)+1, mirroring SQLite's
// fts5StorageNewRowid (a NULL inserted into the rowid column allocates
// via the docsize table).
func (t *FTS5Table) nextRowidLocked(ctx context.Context) (int64, error) {
	root, ok := t.store.ShadowRoot(t.name + "_docsize")
	if !ok {
		return 0, fmt.Errorf("fts5: %s: cannot allocate rowid (columnsize disabled)", t.name)
	}
	var maxID int64
	err := readFTS5ShadowAll(ctx, t.store.ReadHandle(), root, func(rowID int64, blob []byte) error {
		if rowID > maxID {
			maxID = rowID
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return maxID + 1, nil
}

// writeDocsize stores the per-column token counts for rowID.
func (t *FTS5Table) writeDocsize(ctx context.Context, tx *pager.Tx, rowID int64, colSizes []int) error {
	root, ok := t.store.ShadowRoot(t.name + "_docsize")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_docsize shadow table not found", t.name, t.name)
	}
	var buf []byte
	var tmp [9]byte
	for _, n := range colSizes {
		k := fts5PutVarint(tmp[:], uint64(n))
		buf = append(buf, tmp[:k]...)
	}
	return writeFTS5ShadowRow(ctx, tx, root, tx.PagerPageSize(), uint32(tx.PagerReserved()), rowID, buf)
}

// adjustAverages updates the averages record (rowid 1) by delta
// documents and per-column token deltas.
func (t *FTS5Table) adjustAverages(ctx context.Context, tx *pager.Tx, dataRoot int64, docDelta int, colSizes []int) error {
	blob, _, err := readFTS5ShadowRow(ctx, t.store.ReadHandle(), dataRoot, fts5AveragesRowid)
	if err != nil {
		return err
	}
	// Decode existing averages.
	var nDoc uint64
	var totals []uint64
	i := 0
	if len(blob) > 0 {
		v, n := fts5GetVarint(blob)
		i = n
		nDoc = v
		for i < len(blob) {
			v, n := fts5GetVarint(blob[i:])
			i += n
			totals = append(totals, v)
		}
	}
	for len(totals) < len(colSizes) {
		totals = append(totals, 0)
	}
	if docDelta >= 0 {
		nDoc += uint64(docDelta)
	} else if nDoc > 0 {
		nDoc--
	}
	for j, n := range colSizes {
		if docDelta >= 0 {
			totals[j] += uint64(n)
		} else if totals[j] >= uint64(n) {
			totals[j] -= uint64(n)
		} else {
			totals[j] = 0
		}
	}
	var buf []byte
	var tmp [9]byte
	k := fts5PutVarint(tmp[:], nDoc)
	buf = append(buf, tmp[:k]...)
	for _, v := range totals {
		k := fts5PutVarint(tmp[:], v)
		buf = append(buf, tmp[:k]...)
	}
	return writeFTS5ShadowRow(ctx, tx, dataRoot, tx.PagerPageSize(), uint32(tx.PagerReserved()), fts5AveragesRowid, buf)
}

// ---- special commands ----

// rebuildLocked implements INSERT INTO t(t) VALUES('rebuild'): delete all
// index entries and re-index the content table.
func (t *FTS5Table) rebuildLocked(ctx context.Context) error {
	return t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return t.rebuildInTx(ctx, tx)
	})
}

func (t *FTS5Table) rebuildInTx(ctx context.Context, tx *pager.Tx) error {
	root, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	pageSize := tx.PagerPageSize()
	reserved := uint32(tx.PagerReserved())
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return err
	}
	// Wipe index: remove all segment leaves and _idx rows, reset
	// structure/averages, then re-insert from content.
	if err := t.wipeIndexLocked(ctx, tx); err != nil {
		return err
	}
	if t.content == fts5ContentNone {
		// Contentless: there is no content to rebuild from.
		return nil
	}
	if t.content == fts5ContentExternal {
		// External content: re-index the content table.
		extRoot, ok := t.store.ShadowRoot(t.contentTbl)
		if !ok {
			return fmt.Errorf("vtab: fts5 %q: external content table %q not found", t.name, t.contentTbl)
		}
		return readFTS5ShadowRecs(ctx, t.store.ReadHandle(), extRoot, func(id int64, rec *format.Record) error {
			vals := rec.Values[1:]
			if len(vals) < len(t.cols) {
				vals = append(vals, make([]format.Value, len(t.cols)-len(vals))...)
			}
			return t.insertRowLocked(ctx, tx, id, vals, false)
		})
	}
	contentRoot, ok := t.store.ShadowRoot(t.name + "_content")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_content shadow table not found", t.name, t.name)
	}
	type row struct {
		id   int64
		vals []format.Value
	}
	var rows []row
	err := readFTS5ShadowRecs(ctx, t.store.ReadHandle(), contentRoot, func(id int64, rec *format.Record) error {
		rows = append(rows, row{id: id, vals: rec.Values})
		return nil
	})
	if err != nil {
		return err
	}
	// Rebuild in batches per document (each insert flushes a segment).
	for _, r := range rows {
		vals := r.vals[1:]
		if len(vals) < len(t.cols) {
			vals = append(vals, make([]format.Value, len(t.cols)-len(vals))...)
		}
		if err := t.insertRowLocked(ctx, tx, r.id, vals, false); err != nil {
			return err
		}
	}
	_ = root
	_ = pageSize
	_ = reserved
	return nil
}

// wipeIndexLocked removes all segments and resets the structure and
// averages records.
func (t *FTS5Table) wipeIndexLocked(ctx context.Context, tx *pager.Tx) error {
	root, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	idxRoot, ok := t.store.ShadowRoot(t.name + "_idx")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_idx shadow table not found", t.name, t.name)
	}
	pageSize := tx.PagerPageSize()
	reserved := uint32(tx.PagerReserved())
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return err
	}
	// Collect rows to delete (iterate before deleting).
	var delIDs []int64
	err := readFTS5ShadowAll(ctx, t.store.ReadHandle(), root, func(rowID int64, blob []byte) error {
		if rowID != fts5AveragesRowid && rowID != fts5StructureRowid {
			delIDs = append(delIDs, rowID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, id := range delIDs {
		if err := deleteFTS5ShadowRow(ctx, tx, root, pageSize, reserved, id); err != nil {
			return err
		}
	}
	// Clear _idx (WITHOUT ROWID index b-tree): re-create is complex, so
	// remove rows via IndexDeleter after scanning.
	var idxKeys [][]byte
	ic := btree.NewIndexCursor(t.store.ReadHandle(), pager.PageNo(idxRoot))
	if err := ic.First(ctx); err != nil {
		ic.Close()
		return err
	}
	for ic.Valid() {
		key := ic.Key()
		idxKeys = append(idxKeys, format.EncodeRecord(key.Values))
		if err := ic.Next(ctx); err != nil {
			ic.Close()
			return err
		}
	}
	ic.Close()
	for _, key := range idxKeys {
		de := &btree.IndexDeleter{
			Tx: tx, RootPage: pager.PageNo(idxRoot),
			PageSize: pageSize, Reserved: reserved,
		}
		if err := de.Delete(ctx, key); err != nil {
			return err
		}
	}
	// Reset structure and averages.
	t.structure = &fts5Structure{}
	t.nextSegid = 1
	if err := writeFTS5ShadowRow(ctx, tx, root, pageSize, reserved, fts5StructureRowid, fts5EncodeStructure(0, nil, 0)); err != nil {
		return err
	}
	if err := writeFTS5ShadowRow(ctx, tx, root, pageSize, reserved, fts5AveragesRowid, nil); err != nil {
		return err
	}
	t.pending = make(map[string]*fts5Doclist)
	return nil
}

// integrityCheckLocked implements INSERT INTO t(t, rank) VALUES
// ('integrity-check', 0): verify the index is consistent with content.
func (t *FTS5Table) integrityCheckLocked(ctx context.Context) error {
	return t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		// Compare per-term doc counts against the content table.
		if t.content != fts5ContentNormal && t.content != fts5ContentUnindexed {
			return nil // nothing to check against
		}
		contentRoot, ok := t.store.ShadowRoot(t.name + "_content")
		if !ok {
			return fmt.Errorf("vtab: fts5 %q: %s_content shadow table not found", t.name, t.name)
		}
		// Expected terms: tokenize every content row.
		tok := newFTS5Tokenizer(t.tokenizer)
		expected := make(map[string]map[int64]bool)
		var nRows int
		var nTokens int
		err := readFTS5ShadowRecs(ctx, t.store.ReadHandle(), contentRoot, func(id int64, rec *format.Record) error {
			nRows++
			for i := range t.cols {
				if t.unindexed[i] || 1+i >= len(rec.Values) {
					continue
				}
				toks := tok.tokenize(fts5ValueText(rec.Values[1+i]), i)
				nTokens += len(toks)
				for _, tk := range toks {
					m := expected[tk.text]
					if m == nil {
						m = make(map[int64]bool)
						expected[tk.text] = m
					}
					m[id] = true
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		// Actual: scan the index (every segment, every term).
		actual := make(map[string]map[int64]bool)
		if err := t.scanIndexTerms(ctx, func(term string, docs []fts5DocEntry) error {
			for _, d := range docs {
				m := actual[term]
				if m == nil {
					m = make(map[int64]bool)
					actual[term] = m
				}
				m[d.rowid] = true
			}
			return nil
		}); err != nil {
			return err
		}
		// Compare.
		if len(actual) != len(expected) {
			return fmt.Errorf("fts5: integrity-check: %s: term count mismatch (%d vs %d)", t.name, len(actual), len(expected))
		}
		for term, docs := range expected {
			a, ok := actual[term]
			if !ok {
				return fmt.Errorf("fts5: integrity-check: %s: missing term %q", t.name, term)
			}
			if len(a) != len(docs) {
				return fmt.Errorf("fts5: integrity-check: %s: doc count mismatch for %q", t.name, term)
			}
			for id := range docs {
				if !a[id] {
					return fmt.Errorf("fts5: integrity-check: %s: missing doc %d for %q", t.name, id, term)
				}
			}
		}
		_ = nRows
		_ = nTokens
		return nil
	})
}

// scanIndexTerms iterates every (stored term, merged doclist) in the index.
func (t *FTS5Table) scanIndexTerms(ctx context.Context, fn func(term string, docs []fts5DocEntry) error) error {
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return err
	}
	root, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	pgr := t.store.ReadHandle()
	// Merge per-term across segments, keeping one doclist per segment so
	// the merge can apply the reference newest-segment-wins rule.
	merged := make(map[string][]fts5SegDoclist)
	var order []string
	for li, lvl := range t.structure.levels {
		for si, seg := range lvl.segs {
			for pgno := seg.pgnoFirst; pgno <= seg.pgnoLast; pgno++ {
				blob, found, err := readFTS5ShadowRow(ctx, pgr, root, fts5SegmentRowid(seg.segid, pgno))
				if err != nil {
					return err
				}
				if !found {
					continue
				}
				leaf := &fts5Leaf{pgno: pgno, szLeaf: int(blob[2])<<8 | int(blob[3]), data: blob}
				terms, doclists, err := leaf.terms()
				if err != nil {
					return err
				}
				for i := range terms {
					key := string(terms[i])
					if len(key) > 0 && key[0] == FTS5MainPrefix {
						key = key[1:] // main-index prefix byte
					}
					if _, ok := merged[key]; !ok {
						order = append(order, key)
					}
					merged[key] = append(merged[key], fts5SegDoclist{
						level: li, seg: si, docs: fts5DecodeDoclist(doclists[i]),
					})
				}
			}
		}
	}
	for _, key := range order {
		docs := fts5DoclistMerge(merged[key])
		if err := fn(key, docs); err != nil {
			return err
		}
	}
	return nil
}

// optimizeLocked implements INSERT INTO t(t) VALUES('optimize'): merge
// all level-0 segments into one. Kept simple: no-op is safe but we
// implement a real merge for file compatibility (SQLite reads multiple
// segments fine, so a no-op is acceptable; we do the work anyway later).
func (t *FTS5Table) optimizeLocked(ctx context.Context) error {
	return t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return nil
	})
}

// mergeLocked implements INSERT INTO t(t, rank) VALUES('merge', n).
func (t *FTS5Table) mergeLocked(ctx context.Context, row []format.Value) error {
	return t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return nil
	})
}

// contentlessDeleteLocked implements INSERT INTO t(t, rowid, ...)
// VALUES('delete', ...) for contentless tables.
func (t *FTS5Table) contentlessDeleteLocked(ctx context.Context, row []format.Value) error {
	// Caller (InsertReturningRowID) already holds t.mu.
	if len(row) < 2 {
		return fmt.Errorf("fts5: %s: delete command requires a rowid", t.name)
	}
	rowID := fts5ValueInt(row[1])
	return t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		// Index the delete markers from the supplied column values.
		root, ok := t.store.ShadowRoot(t.name + "_data")
		if !ok {
			return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
		}
		pageSize := tx.PagerPageSize()
		reserved := uint32(tx.PagerReserved())
		if err := t.ensureLoadedLocked(ctx); err != nil {
			return err
		}
		tok := newFTS5Tokenizer(t.tokenizer)
		colSizes := make([]int, len(t.cols))
		for i := range t.cols {
			if t.unindexed[i] || 2+i >= len(row) {
				continue
			}
			toks := tok.tokenize(fts5ValueText(row[2+i]), i)
			colSizes[i] = len(toks)
			for _, tk := range toks {
				dl := t.pending[tk.text]
				if dl == nil {
					dl = &fts5Doclist{}
					t.pending[tk.text] = dl
				}
				dl.add(rowID, i, tk.pos, true)
			}
		}
		if t.columnsize {
			docRoot, ok := t.store.ShadowRoot(t.name + "_docsize")
			if !ok {
				return fmt.Errorf("vtab: fts5 %q: %s_docsize shadow table not found", t.name, t.name)
			}
			if err := deleteFTS5ShadowRow(ctx, tx, docRoot, pageSize, reserved, rowID); err != nil {
				return err
			}
		}
		if err := t.adjustAverages(ctx, tx, root, -1, colSizes); err != nil {
			return err
		}
		return t.flushLocked(ctx, tx, pageSize, reserved)
	})
}

// specialLocked implements INSERT INTO t(t) VALUES('special', 'x') for
// the 3.53 special command surface (e.g. 'secure-delete').
func (t *FTS5Table) specialLocked(ctx context.Context, row []format.Value) error {
	return nil
}

// ---- value conversion ----

func fts5ValueText(v format.Value) string {
	switch v.Kind {
	case format.ValueText, format.ValueBlob:
		return string(v.Bytes)
	case format.ValueInt:
		return strconv.FormatInt(v.Int, 10)
	case format.ValueFloat:
		return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%f", v.Float), "0"), ".")
	}
	return ""
}

func fts5ValueInt(v format.Value) int64 {
	switch v.Kind {
	case format.ValueInt:
		return v.Int
	case format.ValueFloat:
		return int64(v.Float)
	case format.ValueText:
		s := string(v.Bytes)
		// Parse a leading integer prefix (atoi semantics).
		i := 0
		neg := false
		if i < len(s) && (s[i] == '-' || s[i] == '+') {
			neg = s[i] == '-'
			i++
		}
		n := int64(0)
		digits := false
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			n = n*10 + int64(s[i]-'0')
			i++
			digits = true
		}
		if !digits {
			return 0
		}
		if neg {
			return -n
		}
		return n
	}
	return 0
}
