package vtab

import (
	"context"
	"fmt"
	"sort"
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
// consulting _idx per segment when available.
func (t *FTS5Table) loadTermIndex(ctx context.Context, storedTerm string) ([]fts5DocEntry, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return nil, err
	}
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
// segment, using the _idx prefix index on multi-page segments and
// following cross-page doclist continuations when present.
func (t *FTS5Table) segmentTermDoclist(ctx context.Context, pgr pager.Pager, dataRoot int64, seg fts5Segment, storedTerm string) ([]fts5DocEntry, error) {
	startPg := seg.pgnoFirst
	endPg := seg.pgnoLast
	if seg.pgnoLast > seg.pgnoFirst && t.store != nil {
		if idxRoot, hasIdx := t.store.ShadowRoot(t.name + "_idx"); hasIdx {
			target := make([]byte, 1+len(storedTerm))
			target[0] = FTS5MainPrefix
			copy(target[1:], storedTerm)
			ic := btree.NewIndexCursor(pgr, pager.PageNo(idxRoot))
			rec, ok, err := ic.FindLE(ctx, []format.Value{
				{Kind: format.ValueInt, Int: seg.segid},
				{Kind: format.ValueBlob, Bytes: target},
			})
			ic.Close()
			if err != nil {
				return nil, err
			}
			if ok && len(rec.Values) >= 3 &&
				rec.Values[0].Kind == format.ValueInt && rec.Values[0].Int == seg.segid &&
				rec.Values[2].Kind == format.ValueInt {
				if pg := rec.Values[2].Int >> 1; pg >= seg.pgnoFirst && pg <= seg.pgnoLast {
					startPg = pg
					endPg = pg
				}
			}
		}
	}
	for pgno := startPg; pgno <= endPg; pgno++ {
		blob, found, err := readFTS5ShadowRow(ctx, pgr, dataRoot, fts5SegmentRowid(seg.segid, pgno))
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if len(blob) < 4 {
			return nil, fmt.Errorf("fts5: corrupt leaf page %d", pgno)
		}
		leaf := &fts5Leaf{pgno: pgno, szLeaf: int(blob[2])<<8 | int(blob[3]), data: blob}
		terms, doclists, _, err := leaf.parseTerms()
		if err != nil {
			return nil, err
		}
		for i := range terms {
			key := string(terms[i])
			if len(key) > 0 && key[0] == FTS5MainPrefix {
				key = key[1:]
			}
			if key != storedTerm {
				continue
			}
			chunks := [][]byte{append([]byte(nil), doclists[i]...)}
			if i == len(terms)-1 {
				chunks, err = t.readDoclistContinuations(ctx, pgr, dataRoot, seg, pgno+1, chunks)
				if err != nil {
					return nil, err
				}
			}
			return fts5DecodeDoclistChunks(chunks), nil
		}
	}
	return nil, nil
}

// readDoclistContinuations appends trailing doclist chunks from pages
// starting at nextPg until a page begins a new term or seg ends.
func (t *FTS5Table) readDoclistContinuations(ctx context.Context, pgr pager.Pager, dataRoot int64, seg fts5Segment, nextPg int64, chunks [][]byte) ([][]byte, error) {
	for pgno := nextPg; pgno <= seg.pgnoLast; pgno++ {
		blob, found, err := readFTS5ShadowRow(ctx, pgr, dataRoot, fts5SegmentRowid(seg.segid, pgno))
		if err != nil {
			return nil, err
		}
		if !found || len(blob) < 4 {
			break
		}
		leaf := &fts5Leaf{pgno: pgno, szLeaf: int(blob[2])<<8 | int(blob[3]), data: blob}
		terms, _, contEnd, err := leaf.parseTerms()
		if err != nil {
			return nil, err
		}
		if contEnd <= 4 {
			break
		}
		chunks = fts5AppendContinuation(chunks, blob, contEnd)
		if len(terms) > 0 {
			break
		}
	}
	return chunks, nil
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
	case "pgsz":
		return t.pgszLocked(row)
	case "delete":
		return t.contentlessDeleteLocked(ctx, row)
	case "secure-delete":
		return t.secureDeleteLocked(row)
	case "special":
		return t.specialLocked(ctx, row)
	}
	return fmt.Errorf("fts5: %s: unknown command %q", t.name, string(row[0].Bytes))
}

// secureDeleteLocked handles INSERT INTO t(t, rank) VALUES('secure-delete', 0|1).
// SQLite 3.55.0 raises an error if secure-delete is set on a contentless_delete=1 table.
func (t *FTS5Table) secureDeleteLocked(row []format.Value) error {
	if t.contentlessDelete {
		return fmt.Errorf("'secure-delete' may not be used with a contentless_delete=1 table")
	}
	if len(row) < 2 {
		return fmt.Errorf("fts5: %s: secure-delete requires a 0 or 1 argument", t.name)
	}
	var val int64
	switch row[1].Kind {
	case format.ValueInt:
		val = row[1].Int
	case format.ValueText:
		n, err := strconv.ParseInt(strings.TrimSpace(string(row[1].Bytes)), 10, 64)
		if err != nil {
			return fmt.Errorf("fts5: %s: invalid secure-delete value", t.name)
		}
		val = n
	default:
		return fmt.Errorf("fts5: %s: invalid secure-delete value", t.name)
	}
	if val != 0 && val != 1 {
		return fmt.Errorf("fts5: %s: secure-delete argument must be 0 or 1", t.name)
	}
	t.secureDelete = (val == 1)
	return nil
}

// insertRowLocked indexes row under rowID and maintains the content
// (when writeContent), docsize and averages records.
func (t *FTS5Table) insertRowLocked(ctx context.Context, tx *pager.Tx, rowID int64, row []format.Value, writeContent bool) (retErr error) {
	defer func() {
		if retErr != nil {
			t.pending = make(map[string]*fts5Doclist)
		}
	}()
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

func (t *FTS5Table) deleteRowLocked(ctx context.Context, tx *pager.Tx, rowID int64) (retErr error) {
	defer func() {
		if retErr != nil {
			t.pending = make(map[string]*fts5Doclist)
		}
	}()
	root, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	pageSize := tx.PagerPageSize()
	reserved := uint32(tx.PagerReserved())
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return err
	}
	if t.content == fts5ContentNone && t.contentlessDelete {
		docRoot, ok := t.store.ShadowRoot(t.name + "_docsize")
		if !ok {
			return fmt.Errorf("vtab: fts5 %q: %s_docsize shadow table not found", t.name, t.name)
		}
		szBlob, found, err := readFTS5ShadowRow(ctx, t.store.ReadHandle(), docRoot, rowID)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("fts5: %s: no such row: %d", t.name, rowID)
		}
		colSizes := make([]int, len(t.cols))
		for pos, j := 0, 0; pos < len(szBlob) && j < len(colSizes); j++ {
			v, n := fts5GetVarint(szBlob[pos:])
			pos += n
			colSizes[j] = int(v)
		}
		if err := t.scanIndexTermsLocked(ctx, func(term string, docs []fts5DocEntry) error {
			for _, d := range docs {
				if d.rowid == rowID {
					dl := t.pending[term]
					if dl == nil {
						dl = &fts5Doclist{}
						t.pending[term] = dl
					}
					dl.add(rowID, 0, 0, true)
					break
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if err := deleteFTS5ShadowRow(ctx, tx, docRoot, pageSize, reserved, rowID); err != nil {
			return err
		}
		if err := t.adjustAverages(ctx, tx, root, -1, colSizes); err != nil {
			return err
		}
		return t.flushLocked(ctx, tx, pageSize, reserved)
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
		if found && len(rec.Values) > 0 {
			old = rec.Values[1:]
		}
	} else if t.content == fts5ContentExternal {
		extVals, found, err := t.readExternalRow(ctx, t.store.ReadHandle(), rowID)
		if err != nil {
			return err
		}
		if found {
			old = extVals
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

// nextRowidLocked returns max(rowid)+1 from _docsize (or _content when
// columnsize=0), mirroring SQLite's fts5StorageNewRowid.
func (t *FTS5Table) nextRowidLocked(ctx context.Context) (int64, error) {
	root, ok := t.store.ShadowRoot(t.name + "_docsize")
	if !ok && (t.content == fts5ContentNormal || t.content == fts5ContentUnindexed) {
		root, ok = t.store.ShadowRoot(t.name + "_content")
	}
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
	var tmp [10]byte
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
	var tmp [10]byte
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
		// External content: re-index the content table using resolved column mapping.
		return t.scanExternalRows(ctx, t.store.ReadHandle(), func(id int64, vals []format.Value) error {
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
		var vals []format.Value
		if len(r.vals) > 1 {
			vals = r.vals[1:]
		}
		if len(vals) < len(t.cols) {
			padded := make([]format.Value, len(t.cols))
			copy(padded, vals)
			vals = padded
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

func (t *FTS5Table) resolveExternalLayout() (root int64, colIdxs []int, rowidIdx int, err error) {
	if r, ok := t.store.(ExternalContentResolver); ok {
		root, colIdxs, rowidIdx, found := r.ExternalContentLayout(t.contentTbl, t.cols, t.contentRow)
		if !found {
			return 0, nil, 0, fmt.Errorf("vtab: fts5 %q: external content table %q not found", t.name, t.contentTbl)
		}
		if rowidIdx < -1 {
			return 0, nil, 0, fmt.Errorf("fts5: %s: no such column: %s", t.name, t.contentRow)
		}
		for i, idx := range colIdxs {
			if idx < -1 {
				return 0, nil, 0, fmt.Errorf("fts5: %s: no such column: %s", t.name, t.cols[i])
			}
		}
		return root, colIdxs, rowidIdx, nil
	}
	extRoot, ok := t.store.ShadowRoot(t.contentTbl)
	if !ok {
		return 0, nil, 0, fmt.Errorf("vtab: fts5 %q: external content table %q not found", t.name, t.contentTbl)
	}
	offset := 0
	if t.contentRow != "" {
		offset = 1
	}
	colIdxs = make([]int, len(t.cols))
	for i := range colIdxs {
		colIdxs[i] = offset + i
	}
	return extRoot, colIdxs, -1, nil
}

func extractExternalRow(btreeRowID int64, rec *format.Record, colIdxs []int, rowidIdx int) (int64, []format.Value) {
	docID := btreeRowID
	if rowidIdx >= 0 && rowidIdx < len(rec.Values) {
		docID = fts5ValueInt(rec.Values[rowidIdx])
	}
	vals := make([]format.Value, len(colIdxs))
	for i, idx := range colIdxs {
		if idx == -1 {
			vals[i] = format.Value{Kind: format.ValueInt, Int: btreeRowID}
		} else if idx >= 0 && idx < len(rec.Values) {
			vals[i] = rec.Values[idx]
		} else {
			vals[i] = format.Value{Kind: format.ValueNull}
		}
	}
	return docID, vals
}

func (t *FTS5Table) readExternalRow(ctx context.Context, pgr pager.Pager, targetDocID int64) ([]format.Value, bool, error) {
	root, colIdxs, rowidIdx, err := t.resolveExternalLayout()
	if err != nil {
		return nil, false, err
	}
	if rowidIdx == -1 {
		rec, found, err := readFTS5ShadowRec(ctx, pgr, root, targetDocID)
		if err != nil || !found {
			return nil, false, err
		}
		_, vals := extractExternalRow(targetDocID, rec, colIdxs, -1)
		return vals, true, nil
	}
	var matched []format.Value
	found := false
	err = readFTS5ShadowRecs(ctx, pgr, root, func(btreeRowID int64, rec *format.Record) error {
		if found {
			return nil
		}
		docID, vals := extractExternalRow(btreeRowID, rec, colIdxs, rowidIdx)
		if docID == targetDocID {
			matched = vals
			found = true
		}
		return nil
	})
	if err != nil || !found {
		return nil, false, err
	}
	return matched, true, nil
}

func (t *FTS5Table) scanExternalRows(ctx context.Context, pgr pager.Pager, fn func(docID int64, vals []format.Value) error) error {
	root, colIdxs, rowidIdx, err := t.resolveExternalLayout()
	if err != nil {
		return err
	}
	return readFTS5ShadowRecs(ctx, pgr, root, func(btreeRowID int64, rec *format.Record) error {
		docID, vals := extractExternalRow(btreeRowID, rec, colIdxs, rowidIdx)
		return fn(docID, vals)
	})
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
		if t.content == fts5ContentNone {
			return nil // nothing to check against
		}
		tok := newFTS5Tokenizer(t.tokenizer)
		expected := make(map[string]map[int64]bool)
		var nRows int
		var nTokens int
		addExpectedRow := func(id int64, vals []format.Value) {
			nRows++
			for i := range t.cols {
				if t.unindexed[i] || i >= len(vals) {
					continue
				}
				toks := tok.tokenize(fts5ValueText(vals[i]), i)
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
		}
		if t.content == fts5ContentExternal {
			if err := t.scanExternalRows(ctx, t.store.ReadHandle(), func(id int64, vals []format.Value) error {
				addExpectedRow(id, vals)
				return nil
			}); err != nil {
				return err
			}
		} else {
			contentRoot, ok := t.store.ShadowRoot(t.name + "_content")
			if !ok {
				return fmt.Errorf("vtab: fts5 %q: %s_content shadow table not found", t.name, t.name)
			}
			err := readFTS5ShadowRecs(ctx, t.store.ReadHandle(), contentRoot, func(id int64, rec *format.Record) error {
				if len(rec.Values) > 1 {
					addExpectedRow(id, rec.Values[1:])
				} else {
					addExpectedRow(id, nil)
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		// Actual: scan the index (every segment, every term).
		actual := make(map[string]map[int64]bool)
		if err := t.scanIndexTermsLocked(ctx, func(term string, docs []fts5DocEntry) error {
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

// scanIndexTerms iterates every (stored term, merged doclist) in the index,
// acquiring t.mu for callers outside a lock.
func (t *FTS5Table) scanIndexTerms(ctx context.Context, fn func(term string, docs []fts5DocEntry) error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.scanIndexTermsLocked(ctx, fn)
}

// readSegmentTerms walks every leaf page of seg (stitching cross-page
// doclist continuations) and invokes fn once per stored term (without
// the leading FTS5MainPrefix byte).
func (t *FTS5Table) readSegmentTerms(ctx context.Context, pgr pager.Pager, dataRoot int64, seg fts5Segment, fn func(term string, docs []fts5DocEntry) error) error {
	var activeTerm string
	var activeChunks [][]byte
	flushActive := func() error {
		if activeTerm == "" {
			return nil
		}
		err := fn(activeTerm, fts5DecodeDoclistChunks(activeChunks))
		activeTerm = ""
		activeChunks = nil
		return err
	}
	for pgno := seg.pgnoFirst; pgno <= seg.pgnoLast; pgno++ {
		blob, found, err := readFTS5ShadowRow(ctx, pgr, dataRoot, fts5SegmentRowid(seg.segid, pgno))
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		if len(blob) < 4 {
			return fmt.Errorf("fts5: corrupt leaf page %d", pgno)
		}
		leaf := &fts5Leaf{pgno: pgno, szLeaf: int(blob[2])<<8 | int(blob[3]), data: blob}
		terms, doclists, contEnd, err := leaf.parseTerms()
		if err != nil {
			return err
		}
		if activeTerm != "" && contEnd > 4 {
			activeChunks = fts5AppendContinuation(activeChunks, blob, contEnd)
		}
		if len(terms) == 0 {
			continue
		}
		if err := flushActive(); err != nil {
			return err
		}
		for i := range terms {
			key := string(terms[i])
			if len(key) > 0 && key[0] == FTS5MainPrefix {
				key = key[1:] // main-index prefix byte
			}
			if i == len(terms)-1 {
				activeTerm = key
				activeChunks = [][]byte{append([]byte(nil), doclists[i]...)}
			} else if err := fn(key, fts5DecodeDoclist(doclists[i])); err != nil {
				return err
			}
		}
	}
	return flushActive()
}

// scanIndexTermsLocked iterates every (stored term, merged doclist) in the
// index. Callers must hold t.mu.
func (t *FTS5Table) scanIndexTermsLocked(ctx context.Context, fn func(term string, docs []fts5DocEntry) error) error {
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
			err := t.readSegmentTerms(ctx, pgr, root, seg, func(key string, docs []fts5DocEntry) error {
				if _, ok := merged[key]; !ok {
					order = append(order, key)
				}
				merged[key] = append(merged[key], fts5SegDoclist{
					level: li, seg: si, docs: docs,
				})
				return nil
			})
			if err != nil {
				return err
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
// all segments across all levels into a single compacted segment,
// reclaiming deleted tombstones.
func (t *FTS5Table) optimizeLocked(ctx context.Context) error {
	return t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		return t.mergeSegmentsInTx(ctx, tx, 0, true)
	})
}

// mergeLocked implements INSERT INTO t(t, rank) VALUES('merge', n).
// When n == 0 it is a no-op; otherwise it merges oldest segments up to
// |n| pages (or all segments when n is omitted).
func (t *FTS5Table) mergeLocked(ctx context.Context, row []format.Value) error {
	return t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		if len(row) < 2 || row[1].Kind == format.ValueNull {
			return t.mergeSegmentsInTx(ctx, tx, 0, true)
		}
		n := fts5ValueInt(row[1])
		if n == 0 {
			return nil
		}
		if n < 0 {
			n = -n
		}
		return t.mergeSegmentsInTx(ctx, tx, int(n), false)
	})
}

// pgszLocked implements INSERT INTO t(t, rank) VALUES('pgsz', n).
func (t *FTS5Table) pgszLocked(row []format.Value) error {
	if len(row) < 2 {
		return fmt.Errorf("fts5: %s: pgsz requires a value", t.name)
	}
	n := int(fts5ValueInt(row[1]))
	if n < 32 || n > 65536 {
		return fmt.Errorf("fts5: %s: invalid pgsz: %d", t.name, n)
	}
	t.pgsz = n
	return nil
}

// mergeSegmentsInTx compacts oldest segments in t.structure. When
// mergeAll is true every segment is merged into at most one clean
// segment; otherwise oldest segments are merged until at least 2
// segments covering maxPages leaf pages are combined. Because selection
// always starts at the oldest segment, delete tombstones cannot hide any
// older live entries and are safely purged.
func (t *FTS5Table) mergeSegmentsInTx(ctx context.Context, tx *pager.Tx, maxPages int, mergeAll bool) error {
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return err
	}
	dataRoot, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	idxRoot, ok := t.store.ShadowRoot(t.name + "_idx")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_idx shadow table not found", t.name, t.name)
	}
	type segRef struct {
		level int
		idx   int
		seg   fts5Segment
	}
	// Collect segments in strictly oldest-to-newest order (higher levels
	// first; oldest segment index first within each level).
	var ordered []segRef
	for li := len(t.structure.levels) - 1; li >= 0; li-- {
		for si, seg := range t.structure.levels[li].segs {
			ordered = append(ordered, segRef{level: li, idx: si, seg: seg})
		}
	}
	if len(ordered) == 0 {
		return nil
	}
	var selected []segRef
	if mergeAll {
		selected = ordered
	} else {
		if len(ordered) < 2 {
			return nil
		}
		var pages int64
		for i, sr := range ordered {
			selected = append(selected, sr)
			pages += sr.seg.pgnoLast - sr.seg.pgnoFirst + 1
			if i >= 1 && pages >= int64(maxPages) {
				break
			}
		}
	}

	pgr := t.store.ReadHandle()
	merged := make(map[string][]fts5SegDoclist)
	hasTombstone := false
	for _, sr := range selected {
		err := t.readSegmentTerms(ctx, pgr, dataRoot, sr.seg, func(key string, docs []fts5DocEntry) error {
			for i := range docs {
				if docs[i].del {
					hasTombstone = true
				}
			}
			merged[key] = append(merged[key], fts5SegDoclist{
				level: sr.level, seg: sr.idx, docs: docs,
			})
			return nil
		})
		if err != nil {
			return err
		}
	}
	if len(selected) == 1 && len(t.structure.levels) == 1 && !hasTombstone {
		return nil
	}

	var liveTerms []string
	liveDocs := make(map[string][]fts5DocEntry, len(merged))
	for term, segDocs := range merged {
		docs := fts5DoclistMerge(segDocs)
		if len(docs) == 0 {
			continue
		}
		liveTerms = append(liveTerms, term)
		liveDocs[term] = docs
	}
	sort.Strings(liveTerms)

	pageSize := tx.PagerPageSize()
	reserved := uint32(tx.PagerReserved())
	for _, sr := range selected {
		for pgno := sr.seg.pgnoFirst; pgno <= sr.seg.pgnoLast; pgno++ {
			if err := deleteFTS5ShadowRow(ctx, tx, dataRoot, pageSize, reserved, fts5SegmentRowid(sr.seg.segid, pgno)); err != nil {
				return err
			}
		}
		if err := deleteSegmentIdxRows(ctx, tx, pgr, idxRoot, pageSize, reserved, sr.seg.segid); err != nil {
			return err
		}
	}

	remaining := ordered[len(selected):]
	newSegs := make([]fts5Segment, 0, len(remaining)+1)
	var writtenPages int64
	if len(liveTerms) > 0 {
		doclists := make([][]byte, len(liveTerms))
		for i, term := range liveTerms {
			doclists[i] = fts5EncodeDoclist(liveDocs[term], t.detail)
		}
		newSegid := t.nextSegid
		pgnoLast, err := t.writeSegmentLocked(ctx, tx, dataRoot, idxRoot, newSegid, liveTerms, doclists, pageSize, reserved)
		if err != nil {
			return err
		}
		t.nextSegid = newSegid + 1
		writtenPages = pgnoLast
		newSegs = append(newSegs, fts5Segment{segid: newSegid, pgnoFirst: 1, pgnoLast: pgnoLast})
	}
	for _, sr := range remaining {
		newSegs = append(newSegs, sr.seg)
	}
	var newLevels []fts5Level
	if len(newSegs) > 0 {
		newLevels = []fts5Level{{segs: newSegs}}
	}
	t.cookie++
	t.structure.cookie = t.cookie
	t.structure.levels = newLevels
	t.structure.nWriteCnt += writtenPages
	return writeFTS5ShadowRow(ctx, tx, dataRoot, pageSize, reserved, fts5StructureRowid, fts5EncodeStructure(t.cookie, t.structure.levels, t.structure.nWriteCnt))
}

// deleteSegmentIdxRows removes all _idx entries belonging to segid.
func deleteSegmentIdxRows(ctx context.Context, tx *pager.Tx, pgr pager.Pager, idxRoot int64, pageSize, reserved uint32, segid int64) error {
	var keys [][]byte
	ic := btree.NewIndexCursor(pgr, pager.PageNo(idxRoot))
	if err := ic.SeekGE(ctx, []format.Value{{Kind: format.ValueInt, Int: segid}}); err != nil {
		ic.Close()
		return err
	}
	for ic.Valid() {
		rec := ic.Key()
		if len(rec.Values) == 0 || rec.Values[0].Kind != format.ValueInt || rec.Values[0].Int != segid {
			break
		}
		keys = append(keys, format.EncodeRecord(rec.Values))
		if err := ic.Next(ctx); err != nil {
			ic.Close()
			return err
		}
	}
	ic.Close()
	for _, k := range keys {
		de := &btree.IndexDeleter{
			Tx: tx, RootPage: pager.PageNo(idxRoot),
			PageSize: pageSize, Reserved: reserved,
		}
		if err := de.Delete(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

// contentlessDeleteLocked implements INSERT INTO t(t, rowid, ...)
// VALUES('delete', ...) for contentless tables.
func (t *FTS5Table) contentlessDeleteLocked(ctx context.Context, row []format.Value) error {
	// Caller (Command) already holds t.mu.
	if len(row) < 2 {
		return fmt.Errorf("fts5: %s: delete command requires a rowid", t.name)
	}
	rowID := fts5ValueInt(row[1])
	return t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) (retErr error) {
		defer func() {
			if retErr != nil {
				t.pending = make(map[string]*fts5Doclist)
			}
		}()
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
