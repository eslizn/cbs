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
	"container/heap"
	"context"
	"fmt"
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

// run represents one sorted batch — either in-memory or a temp B-Tree cursor.
type run struct {
	// Exactly one of these is non-nil:
	cursor *btree.TableCursor // temp B-Tree cursor (spilled run)

	// In-memory fallback:
	entries []Entry
	pos     int
}

// done reports whether the run has been fully consumed.
func (r *run) done() bool {
	if r.cursor != nil {
		return !r.cursor.Valid()
	}
	return r.pos >= len(r.entries)
}

// peek returns the current entry without advancing.
func (r *run) peek() Entry {
	if r.cursor != nil {
		return r.currentFromCursor()
	}
	return r.entries[r.pos]
}

// advance moves past the current entry.
func (r *run) advance(ctx context.Context) error {
	if r.cursor != nil {
		return r.cursor.Next(ctx)
	}
	r.pos++
	return nil
}

// currentFromCursor decodes the entry at the cursor position.
func (r *run) currentFromCursor() Entry {
	rec, _, err := format.DecodeRecord(r.cursor.Payload())
	if err != nil || len(rec.Values) < 2 {
		return Entry{}
	}
	keyCount := int(rec.Values[0].Int)
	key := rec.Values[1 : 1+keyCount]
	payload := rec.Values[1+keyCount]
	return Entry{Key: key, Payload: payload.Bytes}
}

// Sorter accumulates rows and yields them in sorted order.
type Sorter struct {
	tx       *pager.Tx
	pageSize uint32
	reserved uint32
	memLimit int
	orders   []KeyOrder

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
		heap.Push(&s.mh, heapItem{entry: r.peek(), runIdx: i})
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
		e := r.peek()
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
		heap.Push(&s.mh, heapItem{entry: r.peek(), runIdx: item.runIdx})
	}
	return &e, nil
}

// Close releases temp B-Tree pages and resets state.
func (s *Sorter) Close(ctx context.Context) error {
	for _, r := range s.runs {
		if r.cursor != nil {
			_ = r.cursor.Close()
		}
	}
	s.runs = nil
	s.entries = nil
	s.merging = false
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

// spill sorts the in-memory buffer, writes it to a temp B-Tree, and clears
// the buffer.
func (s *Sorter) spill(ctx context.Context) error {
	if len(s.entries) == 0 {
		return nil
	}
	s.sortEntries()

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
	s.runs = append(s.runs, &run{cursor: cur})

	s.entries = s.entries[:0]
	s.memUsed = 0
	return nil
}

// encodeEntry serialises an Entry as a Record for storage in a temp B-Tree.
// Layout: [keyCount:Int, key[0], key[1], ..., payload:Blob]
func encodeEntry(e Entry) []byte {
	vals := make([]format.Value, 2+len(e.Key))
	vals[0] = format.Value{Kind: format.ValueInt, Int: int64(len(e.Key))}
	for i, k := range e.Key {
		vals[1+i] = k
	}
	vals[1+len(e.Key)] = format.Value{Kind: format.ValueBlob, Bytes: e.Payload}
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
	return CompareKeysOrdered(h.items[i].entry.Key, h.items[j].entry.Key, h.orders) < 0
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
