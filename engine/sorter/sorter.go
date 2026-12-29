// Package sorter implements an external merge sort over potentially large
// datasets. Rows are buffered in memory up to a configurable limit; when the
// limit is exceeded, the in-memory batch is sorted and flushed to a temporary
// B-Tree backed by the caller's transaction. The final output is an N-way
// merge over all runs (in-memory batch + temp B-Tree cursors).
//
// This mirrors SQLite's vdbeSorter (vdbeSorter.c): PMA (packed-memory-array)
// for in-memory rows, temp B-Trees for sorted runs, and a min-heap for
// final merge.
package sorter

import (
	"bufio"
	"container/heap"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sort"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	valuecmp "github.com/eslizn/cbs/engine/value"
)

// DefaultMemLimit is the default in-memory budget for buffered rows before
// spilling to temp storage. 2 MiB matches SQLite's default PMA size.
const DefaultMemLimit = 2 << 20

// Entry is one row to be sorted. Key is the pre-evaluated sort key; Payload
// is the caller's opaque row data (typically a serialized row).
type Entry struct {
	Key     []format.Value
	Payload []byte
}

// CompareKeys compares two key tuples element-wise using SQLite value
// ordering. Returns -1, 0, or +1.
func CompareKeys(a, b []format.Value) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if c := valuecmp.Compare(a[i], b[i]); c != 0 {
			return c
		}
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

// KeyOrder controls one tuple element's collation and ordering.
type KeyOrder struct {
	Desc       bool
	NullsFirst bool
	NullsSet   bool
	Collation  valuecmp.Collation
}

// CompareKeysOrdered compares tuples using SQLite ORDER BY semantics.
func CompareKeysOrdered(a, b []format.Value, orders []KeyOrder) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		var order KeyOrder
		if i < len(orders) {
			order = orders[i]
		}
		avNull, bvNull := a[i].Kind == format.ValueNull, b[i].Kind == format.ValueNull
		if avNull != bvNull && order.NullsSet {
			if avNull == order.NullsFirst {
				return -1
			}
			return 1
		}
		c := valuecmp.CompareCollated(a[i], b[i], order.Collation)
		if c == 0 {
			continue
		}
		if order.Desc {
			return -c
		}
		return c
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

// run represents one sorted batch — in-memory, temp B-Tree cursor, or sequential disk run.
type run struct {
	// Temp B-Tree spilled run (when Sorter was constructed with New(tx, ...)):
	cursor   *btree.TableCursor
	rootPgno pager.PageNo

	// Sequential disk-backed spilled run (when Sorter was constructed with NewDisk):
	diskReader *bufio.Reader
	diskCur    Entry
	diskValid  bool

	// In-memory run:
	entries []Entry
	pos     int
}

// done reports whether the run has been fully consumed.
func (r *run) done() bool {
	if r.diskReader != nil {
		return !r.diskValid
	}
	if r.cursor != nil {
		return !r.cursor.Valid()
	}
	return r.pos >= len(r.entries)
}

// peek returns the current entry without advancing.
func (r *run) peek() (Entry, error) {
	if r.diskReader != nil {
		return r.diskCur, nil
	}
	if r.cursor != nil {
		raw := append([]byte(nil), r.cursor.Payload()...)
		return decodeSpilledEntry(raw)
	}
	return r.entries[r.pos], nil
}

// advance moves past the current entry.
func (r *run) advance(ctx context.Context) error {
	if r.diskReader != nil {
		var lenBuf [4]byte
		_, err := io.ReadFull(r.diskReader, lenBuf[:])
		if err == io.EOF {
			r.diskValid = false
			r.diskCur = Entry{}
			return nil
		}
		if err != nil {
			return fmt.Errorf("sorter: read spilled run header: %w", err)
		}
		n := binary.BigEndian.Uint32(lenBuf[:])
		buf := make([]byte, n)
		if _, err := io.ReadFull(r.diskReader, buf); err != nil {
			return fmt.Errorf("sorter: read spilled run record: %w", err)
		}
		e, err := decodeSpilledEntry(buf)
		if err != nil {
			return err
		}
		r.diskCur = e
		r.diskValid = true
		return nil
	}
	if r.cursor != nil {
		return r.cursor.Next(ctx)
	}
	r.pos++
	return nil
}

// decodeSpilledEntry decodes a serialized spilled entry record.
func decodeSpilledEntry(raw []byte) (Entry, error) {
	rec, _, err := format.DecodeRecord(raw)
	if err != nil {
		return Entry{}, fmt.Errorf("sorter: decode spilled record: %w", err)
	}
	if len(rec.Values) < 2 || rec.Values[0].Kind != format.ValueInt {
		return Entry{}, fmt.Errorf("sorter: corrupt spilled record")
	}
	keyCount := int(rec.Values[0].Int)
	if keyCount < 0 || 1+keyCount >= len(rec.Values) {
		return Entry{}, fmt.Errorf("sorter: spilled key count %d out of range", keyCount)
	}
	key := rec.Values[1 : 1+keyCount]
	payload := rec.Values[1+keyCount]
	if len(rec.Values) > 2+keyCount && rec.Values[2+keyCount].Kind == format.ValueBlob {
		subtypes := rec.Values[2+keyCount].Bytes
		for i := 0; i < len(key) && i < len(subtypes); i++ {
			key[i].Subtype = subtypes[i]
		}
	}
	return Entry{Key: key, Payload: payload.Bytes}, nil
}

// Sorter accumulates rows and yields them in sorted order.
type Sorter struct {
	tx         *pager.Tx
	pageSize   uint32
	reserved   uint32
	memLimit   int
	orders     []KeyOrder
	tempFile   *os.File
	tempOffset int64

	entries []Entry
	memUsed int

	runs []*run

	// Merge phase.
	merging bool
	mh      mergeHeap
}

// SetKeyOrders configures tuple ordering before the first Insert.
func (s *Sorter) SetKeyOrders(orders []KeyOrder) {
	s.orders = append(s.orders[:0], orders...)
}

// New creates a Sorter that uses tx to allocate temp B-Tree pages when the
// in-memory buffer exceeds memLimit bytes (approximate).
func New(tx *pager.Tx, pageSize, reserved uint32, memLimit int) *Sorter {
	if memLimit <= 0 {
		memLimit = DefaultMemLimit
	}
	return &Sorter{
		tx:       tx,
		pageSize: pageSize,
		reserved: reserved,
		memLimit: memLimit,
	}
}

// NewDisk creates a Sorter that spills sorted runs directly to a temporary OS
// file on disk when the in-memory buffer exceeds memLimit bytes, bounding RAM
// usage during large ORDER BY operations.
func NewDisk(memLimit int) *Sorter {
	if memLimit <= 0 {
		memLimit = DefaultMemLimit
	}
	return &Sorter{memLimit: memLimit}
}

// Insert adds one entry. If the in-memory buffer exceeds the limit, it is
// sorted and flushed to a temp B-Tree.
func (s *Sorter) Insert(ctx context.Context, e Entry) error {
	if s.merging {
		return fmt.Errorf("sorter: Insert after Sort")
	}
	s.entries = append(s.entries, e)
	s.memUsed += keySize(e.Key) + len(e.Payload) + 64 // overhead estimate
	if s.memUsed >= s.memLimit && len(s.entries) >= 2 {
		return s.spill(ctx)
	}
	return nil
}

// Sort finalises insertion: sorts and spills the remaining in-memory
// buffer, then opens all runs for N-way merge. After Sort, only Next
// and Close are valid.
func (s *Sorter) Sort(ctx context.Context) error {
	if s.merging {
		return nil
	}
	if len(s.entries) > 0 {
		s.sortEntries()
		if len(s.runs) == 0 {
			// Single in-memory batch: no merge needed, serve from entries.
			s.runs = append(s.runs, &run{entries: s.entries})
			s.entries = nil
			s.merging = true
			return nil
		}
		// Final batch: also a run (in-memory).
		s.runs = append(s.runs, &run{entries: s.entries})
		s.entries = nil
	}
	// No entries at all (no Insert calls, or everything spilled).
	if len(s.runs) == 0 {
		s.merging = true
		return nil
	}
	// If only one run, no merge heap needed.
	if len(s.runs) == 1 {
		s.merging = true
		return nil
	}
	// Prime the merge heap.
	s.mh = mergeHeap{items: make([]heapItem, 0, len(s.runs)), orders: s.orders}
	for i, r := range s.runs {
		if r.done() {
			continue
		}
		e, err := r.peek()
		if err != nil {
			return err
		}
		heap.Push(&s.mh, heapItem{entry: e, runIdx: i})
	}
	heap.Init(&s.mh)
	s.merging = true
	return nil
}

// Next returns the next entry in sorted order. Returns nil when all entries
// have been consumed. Sort must be called first.
func (s *Sorter) Next(ctx context.Context) (*Entry, error) {
	if !s.merging {
		return nil, fmt.Errorf("sorter: Next before Sort")
	}
	if len(s.runs) == 0 {
		return nil, nil
	}
	if len(s.runs) == 1 {
		r := s.runs[0]
		if r.done() {
			return nil, nil
		}
		e, err := r.peek()
		if err != nil {
			return nil, err
		}
		if err := r.advance(ctx); err != nil {
			return nil, err
		}
		return &e, nil
	}
	// N-way merge via heap.
	if s.mh.Len() == 0 {
		return nil, nil
	}
	item := heap.Pop(&s.mh).(heapItem)
	e := item.entry

	// Advance the run that produced this entry and push its next entry.
	r := s.runs[item.runIdx]
	if err := r.advance(ctx); err != nil {
		return nil, err
	}
	if !r.done() {
		nextEntry, err := r.peek()
		if err != nil {
			return nil, err
		}
		heap.Push(&s.mh, heapItem{entry: nextEntry, runIdx: item.runIdx})
	}
	return &e, nil
}

// Close releases temp B-Tree pages and resets state.
func (s *Sorter) Close(ctx context.Context) error {
	var firstErr error
	for _, r := range s.runs {
		if r.cursor != nil {
			_ = r.cursor.Close()
		}
		if r.rootPgno != 0 && s.tx != nil {
			if err := s.freeTempTree(ctx, r.rootPgno); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if s.tempFile != nil {
		name := s.tempFile.Name()
		_ = s.tempFile.Close()
		_ = os.Remove(name)
		s.tempFile = nil
		s.tempOffset = 0
	}
	s.runs = nil
	s.entries = nil
	s.merging = false
	return firstErr
}

// freeTempTree returns all B-Tree and overflow pages of a spilled table B-Tree
// back to the transaction's freelist.
func (s *Sorter) freeTempTree(ctx context.Context, root pager.PageNo) error {
	var pages []pager.PageNo
	visited := make(map[pager.PageNo]struct{})
	stack := []pager.PageNo{root}
	for len(stack) > 0 {
		pgno := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if pgno <= 1 {
			continue
		}
		if _, seen := visited[pgno]; seen {
			continue
		}
		visited[pgno] = struct{}{}
		raw, err := s.tx.Page(ctx, pgno)
		if err != nil {
			return err
		}
		bt, err := format.DecodeBTreePage(raw, uint32(pgno), 0)
		if err != nil {
			return err
		}
		pages = append(pages, pgno)
		if bt.Type == format.InteriorTable {
			if bt.RightMost != 0 {
				stack = append(stack, pager.PageNo(bt.RightMost))
			}
			for i := 0; i < int(bt.CellCount); i++ {
				cb, _ := bt.CellSlice(i)
				c, _, err := format.DecodeTableInteriorCell(cb)
				if err != nil {
					return err
				}
				if c.LeftChild != 0 {
					stack = append(stack, pager.PageNo(c.LeftChild))
				}
			}
		} else if bt.Type == format.LeafTable {
			for i := 0; i < int(bt.CellCount); i++ {
				cb, _ := bt.CellSlice(i)
				c, _, err := format.DecodeTableLeafCell(cb, s.pageSize, s.reserved)
				if err != nil {
					return err
				}
				ov := c.OverflowFirstPage
				for ov != 0 {
					ovPg := pager.PageNo(ov)
					if _, seen := visited[ovPg]; seen {
						break
					}
					visited[ovPg] = struct{}{}
					ovRaw, err := s.tx.Page(ctx, ovPg)
					if err != nil {
						return err
					}
					pages = append(pages, ovPg)
					ov = uint32(ovRaw[0])<<24 | uint32(ovRaw[1])<<16 | uint32(ovRaw[2])<<8 | uint32(ovRaw[3])
				}
			}
		}
	}
	for _, pgno := range pages {
		if err := s.tx.Free(ctx, pgno); err != nil {
			return err
		}
	}
	return nil
}

// ---- internal helpers ----

func keySize(key []format.Value) int {
	n := 0
	for _, v := range key {
		n += 16
		if v.Kind == format.ValueText || v.Kind == format.ValueBlob {
			n += len(v.Bytes)
		}
	}
	return n
}

func (s *Sorter) sortEntries() {
	sort.SliceStable(s.entries, func(i, j int) bool {
		return CompareKeysOrdered(s.entries[i].Key, s.entries[j].Key, s.orders) < 0
	})
}

// sortEntries sorts in memory by Key using a stable sort.
func sortEntries(entries []Entry) {
	sort.SliceStable(entries, func(i, j int) bool {
		return CompareKeys(entries[i].Key, entries[j].Key) < 0
	})
}

// spill sorts the in-memory buffer, writes it to a temp B-Tree (when backed by
// a transaction) or directly to a sequential OS temp file on disk, and clears
// the in-memory buffer.
func (s *Sorter) spill(ctx context.Context) error {
	if len(s.entries) == 0 {
		return nil
	}
	s.sortEntries()
	if s.tx == nil {
		return s.spillDisk(ctx)
	}

	// Create a temp B-Tree: allocate a root page.
	rootPgno, raw, err := s.tx.Allocate(ctx)
	if err != nil {
		return fmt.Errorf("sorter: allocate temp root: %w", err)
	}
	// Initialise the fresh page as an empty LeafTable root so the temp
	// B-Tree write path can descend into it (matches btree test envs).
	if _, err := format.NewLeafPage(format.LeafTable, raw, uint32(rootPgno)); err != nil {
		return fmt.Errorf("sorter: init temp root: %w", err)
	}
	if err := s.tx.PtrmapSet(ctx, rootPgno, pager.PtrmapRootPage, 0); err != nil {
		return fmt.Errorf("sorter: ptrmap temp root: %w", err)
	}
	spillOK := false
	defer func() {
		if !spillOK {
			_ = s.freeTempTree(ctx, rootPgno)
		}
	}()
	in := &btree.SplittingInserter{
		Tx:       s.tx,
		RootPage: rootPgno,
		PageSize: s.pageSize,
		Reserved: s.reserved,
	}
	for i, e := range s.entries {
		payload := encodeEntry(e)
		if err := in.Insert(ctx, int64(i), payload); err != nil {
			return fmt.Errorf("sorter: temp insert: %w", err)
		}
	}
	cur := btree.NewTableCursor(s.tx.AsReader(), rootPgno)
	if err := cur.First(ctx); err != nil {
		return fmt.Errorf("sorter: temp cursor: %w", err)
	}
	spillOK = true
	s.runs = append(s.runs, &run{cursor: cur, rootPgno: rootPgno})

	clear(s.entries)
	s.entries = s.entries[:0]
	s.memUsed = 0
	return nil
}

func (s *Sorter) spillDisk(ctx context.Context) error {
	if s.tempFile == nil {
		f, err := os.CreateTemp("", "cbs-sort-*.tmp")
		if err != nil {
			return fmt.Errorf("sorter: create temp spill file: %w", err)
		}
		s.tempFile = f
	}
	start := s.tempOffset
	if _, err := s.tempFile.Seek(start, io.SeekStart); err != nil {
		return fmt.Errorf("sorter: seek temp spill file: %w", err)
	}
	bw := bufio.NewWriterSize(s.tempFile, 32*1024)
	var lenBuf [4]byte
	var written int64
	for _, e := range s.entries {
		payload := encodeEntry(e)
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
		_, _ = bw.Write(lenBuf[:])
		_, _ = bw.Write(payload)
		written += 4 + int64(len(payload))
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("sorter: flush spill file: %w", err)
	}
	s.tempOffset = start + written
	sr := io.NewSectionReader(s.tempFile, start, written)
	r := &run{diskReader: bufio.NewReaderSize(sr, 16*1024)}
	if err := r.advance(ctx); err != nil {
		return err
	}
	s.runs = append(s.runs, r)
	clear(s.entries)
	s.entries = s.entries[:0]
	s.memUsed = 0
	return nil
}

// encodeEntry serialises an Entry as a Record for storage in a temp B-Tree.
// Layout: [keyCount:Int, key[0], key[1], ..., payload:Blob]
func encodeEntry(e Entry) []byte {
	hasSubtype := false
	for _, k := range e.Key {
		if k.Subtype != 0 {
			hasSubtype = true
			break
		}
	}
	extra := 2
	if hasSubtype {
		extra = 3
	}
	vals := make([]format.Value, extra+len(e.Key))
	vals[0] = format.Value{Kind: format.ValueInt, Int: int64(len(e.Key))}
	for i, k := range e.Key {
		vals[1+i] = k
	}
	vals[1+len(e.Key)] = format.Value{Kind: format.ValueBlob, Bytes: e.Payload}
	if hasSubtype {
		subtypes := make([]byte, len(e.Key))
		for i, k := range e.Key {
			subtypes[i] = k.Subtype
		}
		vals[2+len(e.Key)] = format.Value{Kind: format.ValueBlob, Bytes: subtypes}
	}
	return format.EncodeRecord(vals)
}

// ---- min-heap for N-way merge ----

type heapItem struct {
	entry  Entry
	runIdx int
}

type mergeHeap struct {
	items  []heapItem
	orders []KeyOrder
}

func (h mergeHeap) Len() int { return len(h.items) }
func (h mergeHeap) Less(i, j int) bool {
	if c := CompareKeysOrdered(h.items[i].entry.Key, h.items[j].entry.Key, h.orders); c != 0 {
		return c < 0
	}
	return h.items[i].runIdx < h.items[j].runIdx
}
func (h mergeHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *mergeHeap) Push(x any)   { h.items = append(h.items, x.(heapItem)) }
func (h *mergeHeap) Pop() any {
	old := h.items
	n := len(old)
	x := old[n-1]
	h.items = old[:n-1]
	return x
}
