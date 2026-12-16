package vtab

import (
	"context"
	"fmt"
	"sort"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// Shadow-table rowids (mirrors SQLite fts5int.h).
const (
	fts5AveragesRowid  = 1  // averages record
	fts5StructureRowid = 10 // structure record
	// Segment leaf rowid: (segid << 37) | pgno. 16-bit segids, 31-bit
	// page numbers, 1-bit dlidx flag and 5-bit dlidx height are reserved
	// by the reference layout; we only emit leaves (dlidx=0, height=0).
	fts5SegidShift = 37
)

// fts5SegmentRowid returns the _data rowid for leaf pgno of segid.
func fts5SegmentRowid(segid, pgno int64) int64 {
	return (segid << fts5SegidShift) | pgno
}

// ---- SQLite varint ----

func fts5PutVarint(buf []byte, v uint64) int {
	return format.EncodeVarint(int64(v), buf)
}

func fts5VarintLen(v uint64) int {
	return format.VarintSize(int64(v))
}

func fts5GetVarint(data []byte) (uint64, int) {
	if len(data) == 0 {
		return 0, 0
	}
	v, n, err := format.DecodeVarint(data)
	if err != nil {
		return 0, len(data)
	}
	return uint64(v), n
}

// ---- structure record ----

// fts5Segment describes one segment in the structure record.
type fts5Segment struct {
	segid     int64
	pgnoFirst int64
	pgnoLast  int64
}

// fts5Level is one level of the segment b-tree (level 0 = leaves).
type fts5Level struct {
	nMerge int
	segs   []fts5Segment
}

// fts5Structure is the parsed structure record.
type fts5Structure struct {
	cookie    int32
	nWriteCnt int64
	levels    []fts5Level
	segidMax  int64
}

// fts5EncodeStructure serializes a structure record (V1 layout, matching
// SQLite when no secure-delete is in use).
func fts5EncodeStructure(cookie int32, levels []fts5Level, nWriteCnt int64) []byte {
	var buf []byte
	var tmp [10]byte
	put32 := func(v int32) {
		buf = append(buf, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	}
	putVar := func(v uint64) {
		n := fts5PutVarint(tmp[:], v)
		buf = append(buf, tmp[:n]...)
	}
	nSeg := 0
	for i := range levels {
		nSeg += len(levels[i].segs)
	}
	put32(cookie)
	putVar(uint64(len(levels)))
	putVar(uint64(nSeg))
	putVar(uint64(nWriteCnt))
	for i := range levels {
		lvl := &levels[i]
		putVar(uint64(lvl.nMerge))
		putVar(uint64(len(lvl.segs)))
		for j := range lvl.segs {
			putVar(uint64(lvl.segs[j].segid))
			putVar(uint64(lvl.segs[j].pgnoFirst))
			putVar(uint64(lvl.segs[j].pgnoLast))
		}
	}
	return buf
}

// fts5DecodeStructure parses a structure record, including V2 records
// (secure-delete fields are skipped but must not corrupt the parse).
func fts5DecodeStructure(data []byte) (*fts5Structure, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("fts5: corrupt structure record")
	}
	s := &fts5Structure{}
	s.cookie = int32(uint32(data[0])<<24 | uint32(data[1])<<16 | uint32(data[2])<<8 | uint32(data[3]))
	i := 4
	isV2 := len(data)-i >= 4 && data[i] == 0xff && data[i+1] == 0x00 && data[i+2] == 0x00 && data[i+3] == 0x01
	if isV2 {
		i += 4 // FTS5_STRUCTURE_V2 marker
	}
	readVarint := func() (uint64, error) {
		if i >= len(data) {
			return 0, fmt.Errorf("fts5: truncated structure varint")
		}
		v, width, err := format.DecodeVarint(data[i:])
		if err != nil {
			return 0, fmt.Errorf("fts5: malformed structure varint")
		}
		i += width
		return uint64(v), nil
	}
	var err error
	var nLevel uint64
	nLevel, err = readVarint()
	if err != nil {
		return nil, err
	}
	nSeg, err := readVarint()
	if err != nil {
		return nil, err
	}
	var wc uint64
	wc, err = readVarint()
	if err != nil {
		return nil, err
	}
	s.nWriteCnt = int64(wc)
	if nLevel > 65535 {
		return nil, fmt.Errorf("fts5: corrupt structure (levels)")
	}
	seen := int64(0)
	for l := uint64(0); l < nLevel; l++ {
		nMerge, err := readVarint()
		if err != nil {
			return nil, err
		}
		nInLvl, err := readVarint()
		if err != nil {
			return nil, err
		}
		if nMerge > nInLvl {
			return nil, fmt.Errorf("fts5: corrupt structure (merge)")
		}
		lvl := fts5Level{nMerge: int(nMerge)}
		for k := uint64(0); k < nInLvl; k++ {
			var seg fts5Segment
			var v uint64
			v, err = readVarint()
			if err != nil {
				return nil, err
			}
			seg.segid = int64(v)
			v, err = readVarint()
			if err != nil {
				return nil, err
			}
			seg.pgnoFirst = int64(v)
			v, err = readVarint()
			if err != nil {
				return nil, err
			}
			seg.pgnoLast = int64(v)
			seen++
			if seg.segid > s.segidMax {
				s.segidMax = seg.segid
			}
			if isV2 && l > 0 && len(data)-i >= 5 {
				// Interior levels carry V2 fields after the page range
				// in secure-delete databases; skip them if present.
				for skip := 0; skip < 5; skip++ {
					if _, err := readVarint(); err != nil {
						return nil, err
					}
				}
			}
			if seg.pgnoLast < seg.pgnoFirst {
				return nil, fmt.Errorf("fts5: corrupt structure (pgno)")
			}
			lvl.segs = append(lvl.segs, seg)
		}
		s.levels = append(s.levels, lvl)
	}
	if seen != int64(nSeg) {
		return nil, fmt.Errorf("fts5: corrupt structure (segment count)")
	}
	return s, nil
}

// ---- doclist ----

// fts5Doclist is the in-memory posting list for one term: a list of
// (rowid, delete-flag, positions) entries in ascending rowid order.
type fts5Doclist struct {
	entries []fts5DocEntry
}

type fts5DocEntry struct {
	rowid   int64
	del     bool
	poslist []uint64 // decoded positions (column encoded as col<<32|pos)
}

// fts5DoclistAdd appends one position for (rowid, col, pos), merging
// with the current tail entry if the rowid matches. Mirroring SQLite's
// hash table, all writes for one rowid collapse into a single entry:
// the delete flag is OR-ed and live positions are appended (a delete
// marker keeps the retained position list).
func (d *fts5Doclist) add(rowid int64, col, pos int, del bool) {
	if n := len(d.entries); n > 0 {
		last := &d.entries[n-1]
		if last.rowid == rowid {
			if del {
				last.del = true
			} else {
				last.poslist = append(last.poslist, fts5PackPos(col, pos))
			}
			return
		}
	}
	if del {
		// Delete calls carry no position bytes (SQLite's hash appends
		// nothing for iCol<0); positions only come from live inserts.
		d.entries = append(d.entries, fts5DocEntry{rowid: rowid, del: true})
		return
	}
	d.entries = append(d.entries, fts5DocEntry{rowid: rowid, poslist: []uint64{fts5PackPos(col, pos)}})
}

// fts5PackPos packs (col, pos) into one uint64.
func fts5PackPos(col, pos int) uint64 {
	return uint64(col)<<32 | uint64(pos)
}

// fts5EncodeDoclist serializes a doclist in the FTS5 segment format:
// for each entry: varint(rowid delta), varint(nPos*2+bDel), poslist.
func fts5EncodeDoclist(entries []fts5DocEntry, detail string) []byte {
	var buf []byte
	var tmp [10]byte
	putVar := func(v uint64) {
		n := fts5PutVarint(tmp[:], v)
		buf = append(buf, tmp[:n]...)
	}
	prev := int64(0)
	for i := range entries {
		e := &entries[i]
		putVar(uint64(e.rowid - prev))
		prev = e.rowid
		var posBytes []byte
		var pv [10]byte
		// Delete markers keep any retained position bytes, exactly like
		// SQLite's hash flush (nPos = nSz*2 + bDel); a delete without
		// retained positions encodes as nPos = 1.
		if detail == fts5DetailFull {
			// Mirrors sqlite3Fts5PoslistSafeAppend: a column change emits
			// 0x01 + varint(col) (column 0 is implicit at the start), then
			// each position is varint((pos - iPrev) + 2) in (col<<32|pos)
			// packed space.
			const colMask = uint64(0x7fffffff) << 32
			lastPacked := uint64(0)
			for _, cp := range e.poslist {
				if cp < lastPacked {
					continue // positions must be ascending
				}
				if (cp & colMask) != (lastPacked & colMask) {
					posBytes = append(posBytes, 0x01)
					n := fts5PutVarint(pv[:], cp>>32)
					posBytes = append(posBytes, pv[:n]...)
					lastPacked = cp & colMask
				}
				n := fts5PutVarint(pv[:], (cp-lastPacked)+2)
				posBytes = append(posBytes, pv[:n]...)
				lastPacked = cp
			}
		}
		nPos := len(posBytes) * 2
		if e.del {
			nPos++
		}
		putVar(uint64(nPos))
		buf = append(buf, posBytes...)
	}
	return buf
}

// fts5DecodeDoclist parses a serialized doclist. Returns entries with
// absolute rowids.
func fts5DecodeDoclist(data []byte) []fts5DocEntry {
	var out []fts5DocEntry
	i := 0
	rowid := int64(0)
	for i < len(data) {
		delta, n := fts5GetVarint(data[i:])
		i += n
		rowid += int64(delta)
		if i >= len(data) {
			break
		}
		nPos, n := fts5GetVarint(data[i:])
		i += n
		nSz := int(nPos >> 1)
		del := nPos&1 == 1
		e := fts5DocEntry{rowid: rowid, del: del}
		if nSz > 0 && i+nSz <= len(data) {
			e.poslist = fts5DecodePoslist(data[i : i+nSz])
			i += nSz
		}
		out = append(out, e)
	}
	return out
}

// fts5DecodePoslist decodes position-list bytes (full detail).
func fts5DecodePoslist(data []byte) []uint64 {
	var out []uint64
	col := 0
	pos := 0
	i := 0
	for i < len(data) {
		if data[i] == 0x01 {
			i++
			v, n := fts5GetVarint(data[i:])
			if n == 0 {
				break
			}
			i += n
			col = int(v)
			pos = 0
			continue
		}
		v, n := fts5GetVarint(data[i:])
		i += n
		pos += int(v) - 2
		out = append(out, fts5PackPos(col, pos))
	}
	return out
}

// fts5SegDoclist is one segment's doclist for a term together with its
// position in the segment structure.
type fts5SegDoclist struct {
	level int // structure level (0 = leaves)
	seg   int // index within the level (structure order, oldest first)
	docs  []fts5DocEntry
}

// fts5DoclistMerge merges per-segment doclists for one term into the
// query-time doclist. SQLite's multi-segment query iterator gives the
// newest segment priority for a duplicate rowid: an entry from a newer
// segment suppresses the same rowid in older segments, with level 0
// before level 1 and segments newest-first within a level. A delete
// marker without retained positions (nPos=1) suppresses older entries;
// live entries (including detail=none/column entries with empty poslist)
// and entries with retained positions remain live.
func fts5DoclistMerge(segs []fts5SegDoclist) []fts5DocEntry {
	type acc struct {
		rowid int64
		pos   []uint64
	}
	byRow := make(map[int64]*acc)
	excluded := make(map[int64]bool)
	var order []int64
	// Visit (level, segment) pairs in priority order: level ascending,
	// segment index descending (newest first).
	sorted := make([]fts5SegDoclist, len(segs))
	copy(sorted, segs)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].level != sorted[j].level {
			return sorted[i].level < sorted[j].level
		}
		return sorted[i].seg > sorted[j].seg
	})
	for si := range sorted {
		list := sorted[si].docs
		for i := range list {
			e := &list[i]
			if excluded[e.rowid] || byRow[e.rowid] != nil {
				continue
			}
			if e.del && len(e.poslist) == 0 {
				// Delete marker without retained positions: exclude this
				// rowid and suppress older entries for it.
				excluded[e.rowid] = true
				order = append(order, e.rowid)
				continue
			}
			byRow[e.rowid] = &acc{rowid: e.rowid, pos: e.poslist}
			order = append(order, e.rowid)
		}
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	out := make([]fts5DocEntry, 0, len(order))
	for _, r := range order {
		if excluded[r] {
			continue
		}
		a := byRow[r]
		out = append(out, fts5DocEntry{rowid: a.rowid, poslist: a.pos})
	}
	return out
}

// ---- segment reading ----

// fts5Leaf is one parsed segment leaf page.
type fts5Leaf struct {
	pgno     int64
	szLeaf   int
	firstOff int
	data     []byte // term/doclist data (after the 4-byte header)
}

// fts5LeafTerms iterates the (term, doclist) pairs of a leaf page,
// decoding prefix compression and using the trailing pgidx to find the
// doclist boundaries.
func (l *fts5Leaf) terms() ([][]byte, [][]byte, error) {
	terms, doclists, _, err := l.parseTerms()
	return terms, doclists, err
}

// parseTerms decodes the terms and doclists starting on l and also
// returns contEnd, the byte offset (relative to l.data) where any
// leading continuation bytes from the previous page's last term end
// (4 when no continuation precedes the first term on this page).
func (l *fts5Leaf) parseTerms() ([][]byte, [][]byte, int, error) {
	if len(l.data) < 4 {
		return nil, nil, 0, fmt.Errorf("fts5: corrupt leaf (header)")
	}
	// [2:4] is the byte offset of the page footer start (including the
	// 4-byte header); the term/doclist data area ends there.
	end := l.szLeaf
	if end > len(l.data) {
		end = len(l.data)
	}
	if end < 4 {
		end = 4
	}
	data := l.data[4:end]
	pgidx := l.data[end:]
	// Term start offsets in data-area coordinates (after the 4-byte
	// header). The first pgidx entry is the header-inclusive byte offset
	// of the first term (4 when no continuation precedes it); the rest
	// are deltas from the previous term offset.
	var starts []int
	off := 0
	i := 0
	for i < len(pgidx) {
		v, n := fts5GetVarint(pgidx[i:])
		i += n
		if v > uint64(len(l.data)-off) {
			return nil, nil, 0, fmt.Errorf("fts5: corrupt leaf (pgidx offset)")
		}
		off += int(v)
		if off < 4 || off-4 >= len(data) {
			return nil, nil, 0, fmt.Errorf("fts5: corrupt leaf (pgidx bounds)")
		}
		starts = append(starts, off-4)
	}
	contEnd := end
	if len(starts) > 0 {
		contEnd = 4 + starts[0]
	}
	var terms [][]byte
	var doclists [][]byte
	first := true
	var prev []byte
	for k := 0; k < len(starts); k++ {
		i := starts[k]
		var prefix int
		if first {
			first = false
		} else {
			v, j := fts5GetVarint(data[i:])
			if j == 0 || v > uint64(len(prev)) {
				return nil, nil, 0, fmt.Errorf("fts5: corrupt leaf (prefix)")
			}
			i += j
			prefix = int(v)
		}
		if i >= len(data) {
			return nil, nil, 0, fmt.Errorf("fts5: corrupt leaf (term len)")
		}
		v, j := fts5GetVarint(data[i:])
		if j == 0 || v > uint64(len(data)-(i+j)) {
			return nil, nil, 0, fmt.Errorf("fts5: corrupt leaf (term)")
		}
		i += j
		n := int(v)
		term := make([]byte, 0, prefix+n)
		term = append(term, prev[:prefix]...)
		term = append(term, data[i:i+n]...)
		i += n
		prev = term
		docEnd := len(data)
		if k+1 < len(starts) {
			docEnd = starts[k+1]
		}
		if docEnd < i || docEnd > len(data) {
			return nil, nil, 0, fmt.Errorf("fts5: corrupt leaf (doclist)")
		}
		terms = append(terms, term)
		doclists = append(doclists, data[i:docEnd])
	}
	return terms, doclists, contEnd, nil
}

// fts5AppendContinuation folds a continuation prefix (blob[4:contEnd])
// from a subsequent leaf page into the active doclist byte chunks.
// SQLite stores header[0:2] as the byte offset of the first new rowid on
// the continuation page (encoded as an absolute rowid, starting a fresh
// chunk); bytes before that offset complete the previous page's split
// entry. header[0:2] == 0 means no new rowid begins on this page.
func fts5AppendContinuation(chunks [][]byte, blob []byte, contEnd int) [][]byte {
	if len(chunks) == 0 || contEnd <= 4 {
		return chunks
	}
	firstOff := int(blob[0])<<8 | int(blob[1])
	if firstOff == 0 || firstOff > contEnd {
		chunks[len(chunks)-1] = append(chunks[len(chunks)-1], blob[4:contEnd]...)
		return chunks
	}
	if firstOff > 4 {
		chunks[len(chunks)-1] = append(chunks[len(chunks)-1], blob[4:firstOff]...)
	}
	return append(chunks, append([]byte(nil), blob[firstOff:contEnd]...))
}

// fts5DecodeDoclistChunks decodes one or more doclist chunks (each chunk
// beginning with an absolute rowid) into a combined entry slice.
func fts5DecodeDoclistChunks(chunks [][]byte) []fts5DocEntry {
	var out []fts5DocEntry
	for _, c := range chunks {
		out = append(out, fts5DecodeDoclist(c)...)
	}
	return out
}

// readFTS5ShadowRow reads one row (rowID, blob) from a shadow btree.
func readFTS5ShadowRow(ctx context.Context, pgr pager.Pager, root int64, rowID int64) ([]byte, bool, error) {
	cur := btree.NewTableCursor(pgr, pager.PageNo(root))
	defer cur.Close()
	if err := cur.SeekRowID(ctx, rowID); err != nil {
		return nil, false, err
	}
	if !cur.Valid() || cur.RowID() != rowID {
		return nil, false, nil
	}
	rec, _, err := format.DecodeRecord(cur.Payload())
	if err != nil {
		return nil, false, err
	}
	if len(rec.Values) < 2 {
		return nil, false, fmt.Errorf("fts5: corrupt shadow row")
	}
	v := rec.Values[1]
	if v.Kind == format.ValueNull {
		return nil, true, nil
	}
	if v.Kind != format.ValueBlob {
		return nil, false, fmt.Errorf("fts5: corrupt shadow blob")
	}
	return v.Bytes, true, nil
}

// readFTS5ContentRow seeks one row of a _content shadow table and
// returns its column values. The _content rows store (rowid, col0,
// col1, ...) directly (not a single serialized blob), so the payload
// record is decoded here.
func readFTS5ContentRow(ctx context.Context, pgr pager.Pager, root int64, rowID int64) ([]format.Value, bool, error) {
	cur := btree.NewTableCursor(pgr, pager.PageNo(root))
	defer cur.Close()
	if err := cur.SeekRowID(ctx, rowID); err != nil {
		return nil, false, err
	}
	if !cur.Valid() || cur.RowID() != rowID {
		return nil, false, nil
	}
	rec, _, err := format.DecodeRecord(cur.Payload())
	if err != nil {
		return nil, false, err
	}
	if len(rec.Values) < 1 {
		return nil, false, nil
	}
	return rec.Values, true, nil
}

// readFTS5ShadowAll iterates all rows of a shadow btree.
func readFTS5ShadowAll(ctx context.Context, pgr pager.Pager, root int64, fn func(rowID int64, blob []byte) error) error {
	cur := btree.NewTableCursor(pgr, pager.PageNo(root))
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return err
	}
	defer cur.Close()
	for cur.Valid() {
		rec, _, err := format.DecodeRecord(cur.Payload())
		if err != nil {
			return err
		}
		var blob []byte
		if len(rec.Values) >= 2 && rec.Values[1].Kind == format.ValueBlob {
			blob = rec.Values[1].Bytes
		}
		if err := fn(cur.RowID(), blob); err != nil {
			return err
		}
		if err := cur.Next(ctx); err != nil {
			return err
		}
	}
	return nil
}

// writeFTS5ShadowRow inserts or replaces (rowID, blob) in a shadow btree.
func writeFTS5ShadowRow(ctx context.Context, tx *pager.Tx, root int64, pageSize uint32, reserved uint32, rowID int64, blob []byte) error {
	in := &btree.SplittingInserter{
		Tx: tx, RootPage: pager.PageNo(root),
		PageSize: pageSize, Reserved: reserved,
	}
	payload := format.EncodeRecord([]format.Value{
		{Kind: format.ValueInt, Int: rowID},
		{Kind: format.ValueBlob, Bytes: blob},
	})
	return in.Upsert(ctx, rowID, payload)
}

// readFTS5ShadowRec reads the full record of one shadow-table row.
func readFTS5ShadowRec(ctx context.Context, pgr pager.Pager, root int64, rowID int64) (*format.Record, bool, error) {
	cur := btree.NewTableCursor(pgr, pager.PageNo(root))
	defer cur.Close()
	if err := cur.SeekRowID(ctx, rowID); err != nil {
		return nil, false, err
	}
	if !cur.Valid() || cur.RowID() != rowID {
		return nil, false, nil
	}
	rec, _, err := format.DecodeRecord(cur.Payload())
	if err != nil {
		return nil, false, err
	}
	return &rec, true, nil
}

// readFTS5ShadowRecs iterates all records of a shadow b-tree.
func readFTS5ShadowRecs(ctx context.Context, pgr pager.Pager, root int64, fn func(rowID int64, rec *format.Record) error) error {
	cur := btree.NewTableCursor(pgr, pager.PageNo(root))
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return err
	}
	defer cur.Close()
	for cur.Valid() {
		rec, _, err := format.DecodeRecord(cur.Payload())
		if err != nil {
			return err
		}
		if err := fn(cur.RowID(), &rec); err != nil {
			return err
		}
		if err := cur.Next(ctx); err != nil {
			return err
		}
	}
	return nil
}

// deleteFTS5ShadowRow removes one row from a shadow btree.
func deleteFTS5ShadowRow(ctx context.Context, tx *pager.Tx, root int64, pageSize uint32, reserved uint32, rowID int64) error {
	de := &btree.Deleter{
		Tx: tx, RootPage: pager.PageNo(root),
		PageSize: pageSize, Reserved: reserved,
	}
	return de.Delete(ctx, rowID)
}
