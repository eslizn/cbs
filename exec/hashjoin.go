// Package exec — Hash Join operator.
//
// HashJoin implements an equi-join: it builds a hash table from the right
// child, then probes it with rows from the left child. Uses int64 hash
// keys for single-column integer equi-joins, falling back to string keys.
//
// Complexity: O(|left| + |right|) instead of nested loop's O(|left| × |right|).
package exec

import (
	"context"
	"math"
	"strings"
	"sync"

	"github.com/eslizn/cbs/engine/format"
	valuecmp "github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/sql/ast"
)

type HashJoin struct {
	Left, Right   Iterator
	LeftKeys      []int
	RightKeys     []int
	KeyAffinities []valuecmp.Affinity

	schema   *Schema
	hashInt  map[int64]hashBucket // fast path: int64 keys → row chain
	hashStr  map[string]hashBucket
	intKey   bool
	probeRow *Row // reusable single-match result

	// The build side is stored in chunked arenas.  The old
	// map[key][][]Value shape allocated one Value slice and one bucket slice
	// per input row (thousands of allocations for a modest join).  Entries
	// keep offsets into valueBlocks and are linked per hash bucket, preserving
	// right-input order without per-bucket slice allocations.
	valueBlocks   [][]format.Value
	valueBlockIdx int
	// byteBlocks owns TEXT/BLOB bytes retained from the build side.  Keeping
	// them in chunks avoids one heap allocation per variable-width value while
	// still detaching from the scan's reusable page/record buffers.
	byteBlocks   [][]byte
	byteBlockIdx int
	entries      []hashEntry
	// Lazy materialization state.
	curLeft    []format.Value // current left row values being probed
	matchEntry int            // 1-based index into entries; 0 means none

	// Reusable selected-value buffer for canonical composite keys.
	keyValues   []format.Value
	rightClosed bool
}

type hashJoinWorkspace struct {
	hashInt     map[int64]hashBucket
	hashStr     map[string]hashBucket
	valueBlocks [][]format.Value
	byteBlocks  [][]byte
	entries     []hashEntry
	keyValues   []format.Value
}

var hashJoinWorkspacePool sync.Pool

type hashBucket struct {
	head int // 1-based entry index
	tail int // 1-based entry index
}

type hashEntry struct {
	block int
	off   int
	len   int
	next  int // 1-based entry index
}

func NewHashJoin(left, right Iterator, lKeys, rKeys []int) *HashJoin {
	lNames := left.Schema().Names
	rNames := right.Schema().Names
	names := make([]string, 0, len(lNames)+len(rNames))
	names = append(names, lNames...)
	names = append(names, rNames...)
	return &HashJoin{
		Left: left, Right: right,
		LeftKeys: lKeys, RightKeys: rKeys,
		schema: &Schema{Names: names},
	}
}

func (h *HashJoin) SetKeyAffinities(affs []valuecmp.Affinity) {
	h.KeyAffinities = affs
}

func (h *HashJoin) Schema() *Schema { return h.schema }

func (h *HashJoin) Open(ctx context.Context) error {
	workspace, _ := hashJoinWorkspacePool.Get().(*hashJoinWorkspace)
	if workspace == nil {
		workspace = &hashJoinWorkspace{}
	}
	h.hashInt = workspace.hashInt
	h.hashStr = workspace.hashStr
	h.valueBlocks = workspace.valueBlocks
	h.byteBlocks = workspace.byteBlocks
	h.entries = workspace.entries
	h.keyValues = workspace.keyValues
	if h.hashInt != nil {
		clear(h.hashInt)
	}
	if h.hashStr != nil {
		clear(h.hashStr)
	}
	for i := range h.valueBlocks {
		h.valueBlocks[i] = h.valueBlocks[i][:0]
	}
	for i := range h.byteBlocks {
		h.byteBlocks[i] = h.byteBlocks[i][:0]
	}
	h.valueBlockIdx = 0
	h.byteBlockIdx = 0
	h.entries = h.entries[:0]
	h.keyValues = h.keyValues[:0]
	h.intKey = false
	h.probeRow = nil
	h.matchEntry = 0
	h.curLeft = nil
	h.rightClosed = false
	if err := h.Left.Open(ctx); err != nil {
		return err
	}
	if err := h.build(ctx); err != nil {
		_ = h.Left.Close(ctx)
		return err
	}
	return nil
}

func (h *HashJoin) Close(ctx context.Context) error {
	var firstErr error
	if err := h.Left.Close(ctx); err != nil {
		firstErr = err
	}
	if h.Right != nil && !h.rightClosed {
		if err := h.Right.Close(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
		h.rightClosed = true
	}
	h.probeRow = nil
	workspace := &hashJoinWorkspace{
		hashInt: h.hashInt, hashStr: h.hashStr,
		valueBlocks: h.valueBlocks, byteBlocks: h.byteBlocks,
		entries: h.entries, keyValues: h.keyValues,
	}
	h.hashInt = nil
	h.hashStr = nil
	h.valueBlocks = nil
	h.byteBlocks = nil
	h.entries = nil
	h.keyValues = nil
	if workspaceRetainedBytes(workspace) <= hashJoinWorkspaceMaxBytes {
		hashJoinWorkspacePool.Put(workspace)
	}
	h.matchEntry = 0
	return firstErr
}

func (h *HashJoin) Next(ctx context.Context) (*Row, error) {
	for {
		// Drain the current bucket chain first (lazy materialization).
		if h.matchEntry != 0 {
			e := h.entries[h.matchEntry-1]
			h.matchEntry = e.next
			rVals := h.valueBlocks[e.block][e.off : e.off+e.len]
			h.probeRow = h.buildJoined(h.probeRow, h.curLeft, rVals)
			return h.probeRow, nil
		}

		lRow, err := h.Left.Next(ctx)
		if err != nil {
			return nil, err
		}
		if lRow == nil {
			return nil, nil
		}

		if h.intKey {
			key, ok := h.intKeyValue(lRow.Values, h.LeftKeys)
			if ok {
				h.matchEntry = h.hashInt[key].head
			}
		}
		if h.matchEntry == 0 && h.hashStr != nil {
			key, ok := h.encodeKey(lRow.Values, h.LeftKeys)
			if ok {
				h.matchEntry = h.hashStr[key].head
			}
		}
		if h.matchEntry == 0 {
			continue
		}
		h.curLeft = lRow.Values
	}
}

func (h *HashJoin) buildJoined(dst *Row, left, right []format.Value) *Row {
	need := len(left) + len(right)
	if dst == nil || cap(dst.Values) < need {
		v := make([]format.Value, 0, need)
		v = append(v, left...)
		v = append(v, right...)
		return &Row{Values: v}
	}
	dst.Values = dst.Values[:0]
	dst.Values = append(dst.Values, left...)
	dst.Values = append(dst.Values, right...)
	return dst
}

func (h *HashJoin) build(ctx context.Context) error {
	if err := h.Right.Open(ctx); err != nil {
		return err
	}
	// Ensure Right is closed on error.
	defer func() {
		if h.Right != nil && !h.rightClosed {
			h.Right.Close(ctx)
			h.rightClosed = true
		}
	}()
	first := true
	var useStr bool

	for {
		r, err := h.Right.Next(ctx)
		if err != nil {
			return err
		}
		if r == nil {
			break
		}
		entry := h.storeRightRow(r.Values)

		if first {
			if len(h.LeftKeys) == 1 {
				if _, ok := h.intKeyValue(r.Values, h.RightKeys); ok {
					h.intKey = true
					if h.hashInt == nil {
						h.hashInt = make(map[int64]hashBucket, 256)
					}
				} else {
					useStr = true
				}
			} else {
				useStr = true
			}
			if useStr {
				if h.hashStr == nil {
					h.hashStr = make(map[string]hashBucket, 256)
				}
			}
			first = false
		}

		if h.intKey {
			k, ok := h.intKeyValue(r.Values, h.RightKeys)
			if ok {
				h.appendInt(k, entry)
			} else {
				// Non-int value (e.g. NULL) in a column that previously
				// had int keys — lazy-init the string hash and store there.
				if h.hashStr == nil {
					h.hashStr = make(map[string]hashBucket, 256)
				}
				if key, ok := h.encodeKey(r.Values, h.RightKeys); ok {
					h.appendString(key, entry)
				}
			}
		} else {
			if k, ok := h.encodeKey(r.Values, h.RightKeys); ok {
				h.appendString(k, entry)
			}
		}
	}
	if !h.rightClosed {
		h.Right.Close(ctx)
		h.rightClosed = true
	}
	return nil
}

const hashJoinBlockRows = 128
const hashJoinByteBlockSize = 4 << 10
const hashJoinWorkspaceMaxBytes = 8 << 20

func workspaceRetainedBytes(w *hashJoinWorkspace) int {
	total := cap(w.entries) * 3
	for _, block := range w.valueBlocks {
		total += cap(block) * 3
	}
	for _, block := range w.byteBlocks {
		total += cap(block)
	}
	return total
}

func (h *HashJoin) storeRightRow(values []format.Value) hashEntry {
	for h.valueBlockIdx < len(h.valueBlocks) && cap(h.valueBlocks[h.valueBlockIdx])-len(h.valueBlocks[h.valueBlockIdx]) < len(values) {
		h.valueBlockIdx++
	}
	if h.valueBlockIdx >= len(h.valueBlocks) {
		h.valueBlocks = append(h.valueBlocks, make([]format.Value, 0, max(len(values)*hashJoinBlockRows, len(values))))
	}
	blockIdx := h.valueBlockIdx
	block := h.valueBlocks[blockIdx]
	off := len(block)
	for _, value := range values {
		if value.Kind == format.ValueText || value.Kind == format.ValueBlob {
			value.Bytes = h.storeBytes(value.Bytes)
		}
		block = append(block, value)
	}
	h.valueBlocks[blockIdx] = block
	return hashEntry{block: blockIdx, off: off, len: len(values)}
}

// storeBytes clones source into a chunked build-side arena.  Values emitted
// by scans expire on their next Next call, so HashJoin must retain the bytes;
// the arena makes that retention one allocation per chunk instead of one per
// TEXT/BLOB value.
func (h *HashJoin) storeBytes(source []byte) []byte {
	if len(source) == 0 {
		return nil
	}
	for h.byteBlockIdx < len(h.byteBlocks) && cap(h.byteBlocks[h.byteBlockIdx])-len(h.byteBlocks[h.byteBlockIdx]) < len(source) {
		h.byteBlockIdx++
	}
	if h.byteBlockIdx >= len(h.byteBlocks) {
		size := hashJoinByteBlockSize
		if len(source) > size {
			size = len(source)
		}
		h.byteBlocks = append(h.byteBlocks, make([]byte, 0, size))
	}
	idx := h.byteBlockIdx
	block := h.byteBlocks[idx]
	off := len(block)
	block = append(block, source...)
	h.byteBlocks[idx] = block
	return block[off:]
}

func (h *HashJoin) appendInt(key int64, entry hashEntry) {
	b := h.hashInt[key]
	h.appendEntry(&b, entry)
	h.hashInt[key] = b
}

func (h *HashJoin) appendString(key string, entry hashEntry) {
	b := h.hashStr[key]
	h.appendEntry(&b, entry)
	h.hashStr[key] = b
}

func (h *HashJoin) appendEntry(b *hashBucket, entry hashEntry) {
	h.entries = append(h.entries, entry)
	idx := len(h.entries) // 1-based
	if b.tail == 0 {
		b.head = idx
	} else {
		h.entries[b.tail-1].next = idx
	}
	b.tail = idx
}

func (h *HashJoin) coerceKeyVal(v format.Value, keyIdx int) format.Value {
	if keyIdx < len(h.KeyAffinities) {
		aff := h.KeyAffinities[keyIdx]
		if aff != valuecmp.AffinityNone && aff != valuecmp.AffinityBlob {
			v = valuecmp.ApplyAffinity(v, aff)
		}
	}
	return v
}

func (h *HashJoin) intKeyValue(values []format.Value, cols []int) (int64, bool) {
	ci := cols[0]
	if ci < 0 || ci >= len(values) {
		return 0, false
	}
	v := h.coerceKeyVal(values[ci], 0)
	if v.Kind == format.ValueInt {
		return v.Int, true
	}
	if v.Kind == format.ValueFloat && !math.IsNaN(v.Float) && v.Float >= -9223372036854775808.0 && v.Float < 9223372036854775808.0 {
		i := int64(v.Float)
		if float64(i) == v.Float {
			return i, true
		}
	}
	return 0, false
}

func (h *HashJoin) encodeKey(values []format.Value, cols []int) (string, bool) {
	h.keyValues = h.keyValues[:0]
	for i, ci := range cols {
		if ci < 0 || ci >= len(values) {
			return "", false
		}
		h.keyValues = append(h.keyValues, h.coerceKeyVal(values[ci], i))
	}
	return valuecmp.JoinKey(h.keyValues)
}

func isBinaryCollation(coll string) bool {
	return coll == "" || strings.EqualFold(coll, "BINARY")
}

// HashJoinKeyAffinities returns the SQLite comparison affinity for a single
// equi-join predicate accepted by CanHashJoin.
func HashJoinKeyAffinities(on ast.Expr) []valuecmp.Affinity {
	for {
		p, ok := on.(*ast.ParenExpr)
		if !ok {
			break
		}
		on = p.Expr
	}
	be, ok := on.(*ast.BinaryOp)
	if !ok {
		return nil
	}
	aff, _ := comparisonSemantics(be.Left, be.Right)
	return []valuecmp.Affinity{aff}
}

func CanHashJoin(on ast.Expr, leftBase, rightBase int) (lKeys, rKeys []int, ok bool) {
	for {
		p, ok := on.(*ast.ParenExpr)
		if !ok {
			break
		}
		on = p.Expr
	}
	be, ok := on.(*ast.BinaryOp)
	if !ok || be.Op != "=" {
		return nil, nil, false
	}
	lCol, ok := be.Left.(*ast.ColumnRef)
	if !ok || lCol.Resolved == nil || lCol.Resolved.Outer || len(lCol.Resolved.AltSlots) > 0 {
		return nil, nil, false
	}
	rCol, ok := be.Right.(*ast.ColumnRef)
	if !ok || rCol.Resolved == nil || rCol.Resolved.Outer || len(rCol.Resolved.AltSlots) > 0 {
		return nil, nil, false
	}
	if !isBinaryCollation(lCol.Resolved.Collation) || !isBinaryCollation(rCol.Resolved.Collation) {
		return nil, nil, false
	}
	// HashJoin keys are built from runtime values, while SQL equality first
	// applies the operands' column affinity.  When the affinities differ,
	// values such as INTEGER 1 and TEXT '1' can otherwise hash into different
	// keys even though SQLite considers them equal.  Let the predicate-based
	// nested-loop path evaluate the comparison in that case.
	if lCol.Resolved.Affinity != rCol.Resolved.Affinity {
		return nil, nil, false
	}
	li := lCol.Resolved.SlotIndex
	ri := rCol.Resolved.SlotIndex

	if (li < rightBase) == (ri < rightBase) {
		return nil, nil, false
	}
	if li < rightBase {
		return []int{li - leftBase}, []int{ri - rightBase}, true
	}
	return []int{ri - leftBase}, []int{li - rightBase}, true
}
