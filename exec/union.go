// Package exec — UNION / UNION ALL operator.
//
// UnionAll concatenates two child iterators. UNION without ALL additionally
// deduplicates the final result set.
package exec

import (
	"context"
	"errors"
	"sort"

	"github.com/eslizn/cbs/engine/format"
	value "github.com/eslizn/cbs/engine/value"
)

// SetOp identifies the set operation kind.
type SetOp uint8

const (
	SetOpUnion     SetOp = iota // UNION (dedup)
	SetOpUnionAll               // UNION ALL (no dedup)
	SetOpIntersect              // INTERSECT
	SetOpExcept                 // EXCEPT
)

// UnionAll streams Left then Right (UNION/UNION ALL), or implements
// INTERSECT / EXCEPT by materializing the Right set and filtering Left.
type UnionAll struct {
	Left, Right Iterator

	schema       *Schema
	setOp        SetOp
	onRight      bool
	leftOpen     bool
	rightOpen    bool
	dedup        bool
	seen         map[string]struct{}
	emitted      map[string]struct{} // INTERSECT/EXCEPT output dedup (set semantics)
	materialized bool                // Right already loaded for INTERSECT/EXCEPT

	// affinities holds the per-column affinity of the FIRST select of the
	// compound; SQLite compares compound rows by applying that affinity to
	// every member's values before comparing.
	affinities []value.Affinity
	collations []value.Collation

	// Set operations (UNION distinct / INTERSECT / EXCEPT) buffer their
	// output and emit it in compound-key order, mirroring SQLite's
	// ephemeral b-tree scan of the deduplicated set.
	buffered []*Row
	keys     [][]format.Value // affinity-coerced values per buffered row
	bufPos   int
	sorted   bool
}

// SetAffinities configures the per-column affinities (from the first
// member of the compound) used for row comparison. Must be called before
// Open.
func (u *UnionAll) SetAffinities(affinities []value.Affinity) {
	u.affinities = affinities
}

// SetCollations configures the per-column collations (from the first
// member of the compound) used for row comparison and deduplication.
func (u *UnionAll) SetCollations(collations []string) {
	if len(collations) == 0 {
		u.collations = nil
		return
	}
	u.collations = make([]value.Collation, len(collations))
	for i, c := range collations {
		u.collations[i] = value.Collation(c)
	}
}

// encodeKeyCoerced serializes a row for dedup/set comparison, applying the
// compound's column affinities and collations first (SQLite semantics).
func (u *UnionAll) encodeKeyCoerced(vals []format.Value) string {
	if len(u.affinities) == 0 && len(u.collations) == 0 {
		return value.Key(vals)
	}
	coerced := make([]format.Value, len(vals))
	for i, v := range vals {
		if i < len(u.affinities) {
			v = value.ApplyAffinity(v, u.affinities[i])
		}
		if i < len(u.collations) {
			v = normalizeForCollation(v, u.collations[i])
		}
		coerced[i] = v
	}
	return value.Key(coerced)
}

// NewUnionAll creates a UNION [ALL] operator. dedup=true gives UNION
// (distinct) semantics; dedup=false gives UNION ALL.
func NewUnionAll(left, right Iterator, dedup bool) *UnionAll {
	op := SetOpUnion
	if !dedup {
		op = SetOpUnionAll
	}
	return &UnionAll{Left: left, Right: right, setOp: op, dedup: dedup, schema: left.Schema()}
}

// NewSetOp creates an INTERSECT or EXCEPT operator.
func NewSetOp(left, right Iterator, op SetOp) *UnionAll {
	return &UnionAll{Left: left, Right: right, setOp: op, schema: left.Schema()}
}

func (u *UnionAll) Schema() *Schema { return u.schema }

func (u *UnionAll) Open(ctx context.Context) error {
	u.onRight = false
	u.leftOpen = false
	u.rightOpen = false
	u.materialized = false
	u.buffered = nil
	u.keys = nil
	u.bufPos = 0
	u.sorted = false
	u.seen = make(map[string]struct{})
	if u.setOp == SetOpExcept || u.setOp == SetOpIntersect {
		// Materialize Right into seen set.
		if err := u.Right.Open(ctx); err != nil {
			return err
		}
		u.rightOpen = true
		for {
			r, err := u.Right.Next(ctx)
			if err != nil {
				_ = u.Right.Close(ctx)
				u.rightOpen = false
				return err
			}
			if r == nil {
				break
			}
			k := u.encodeKeyCoerced(r.Values)
			u.seen[k] = struct{}{}
		}
		if err := u.Right.Close(ctx); err != nil {
			u.rightOpen = false
			return err
		}
		u.rightOpen = false
		u.materialized = true
	}
	if u.materialized {
		u.emitted = make(map[string]struct{})
	}
	if err := u.Left.Open(ctx); err != nil {
		return err
	}
	u.leftOpen = true
	return nil
}

func (u *UnionAll) Next(ctx context.Context) (*Row, error) {
	if u.setOp == SetOpUnionAll {
		return u.nextStream(ctx)
	}
	// Set operations: drain the input(s), dedup, sort by the compound
	// key, then stream the buffered result.
	if !u.sorted {
		for {
			r, err := u.nextStream(ctx)
			if err != nil {
				return nil, err
			}
			if r == nil {
				break
			}
			cloned := CloneRow(r)
			u.buffered = append(u.buffered, cloned)
			u.keys = append(u.keys, u.coercedValues(cloned.Values))
		}
		u.sorted = true
		u.buffered = sortBufferedRowsCollated(u.buffered, u.keys, u.collations)
		u.keys = nil
	}
	if u.bufPos >= len(u.buffered) {
		return nil, nil
	}
	r := u.buffered[u.bufPos]
	u.bufPos++
	return r, nil
}

// coercedValues returns a copy of vals with the compound's column
// affinities applied.
func (u *UnionAll) coercedValues(vals []format.Value) []format.Value {
	if len(u.affinities) == 0 {
		return vals
	}
	coerced := make([]format.Value, len(vals))
	for i, v := range vals {
		if i < len(u.affinities) {
			coerced[i] = value.ApplyAffinity(v, u.affinities[i])
		} else {
			coerced[i] = v
		}
	}
	return coerced
}

// sortBufferedRows orders rows by their coerced keys using SQLite's
// value ordering (NULLs first).
func sortBufferedRows(rows []*Row, keys [][]format.Value) []*Row {
	return sortBufferedRowsCollated(rows, keys, nil)
}

func sortBufferedRowsCollated(rows []*Row, keys [][]format.Value, collations []value.Collation) []*Row {
	// Sort an index permutation so the parallel keys stay aligned with
	// their rows.
	idx := make([]int, len(rows))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(i, j int) bool {
		a, b := keys[idx[i]], keys[idx[j]]
		n := len(a)
		if len(b) < n {
			n = len(b)
		}
		for c := 0; c < n; c++ {
			coll := value.Binary
			if c < len(collations) {
				coll = collations[c]
			}
			if cmp := value.CompareCollated(a[c], b[c], coll); cmp != 0 {
				return cmp < 0
			}
		}
		return len(a) < len(b)
	})
	out := make([]*Row, len(rows))
	for i, k := range idx {
		out[i] = rows[k]
	}
	return out
}

func (u *UnionAll) nextStream(ctx context.Context) (*Row, error) {
	for {
		var r *Row
		var err error
		if u.materialized {
			// INTERSECT/EXCEPT: only iterate Left.
			r, err = u.Left.Next(ctx)
		} else if !u.onRight {
			r, err = u.Left.Next(ctx)
		} else {
			r, err = u.Right.Next(ctx)
		}
		if err != nil {
			return nil, err
		}
		if r == nil && !u.onRight && !u.materialized {
			if err := u.Left.Close(ctx); err != nil {
				return nil, err
			}
			u.leftOpen = false
			if err := u.Right.Open(ctx); err != nil {
				return nil, err
			}
			u.rightOpen = true
			u.onRight = true
			continue
		}
		if r == nil {
			return nil, nil
		}
		if u.materialized {
			k := u.encodeKeyCoerced(r.Values)
			_, inRight := u.seen[k]
			if u.setOp == SetOpIntersect && !inRight {
				continue
			}
			if u.setOp == SetOpExcept && inRight {
				continue
			}
			// INTERSECT / EXCEPT are set operations: the result never
			// contains duplicates.
			if _, dup := u.emitted[k]; dup {
				continue
			}
			u.emitted[k] = struct{}{}
			return r, nil
		}
		if u.dedup {
			k := u.encodeKeyCoerced(r.Values)
			if _, dup := u.seen[k]; dup {
				continue
			}
			u.seen[k] = struct{}{}
		}
		return r, nil
	}
}

func (u *UnionAll) Close(ctx context.Context) error {
	var firstErr error
	if u.leftOpen {
		if err := u.Left.Close(ctx); err != nil {
			firstErr = err
		}
		u.leftOpen = false
	}
	if u.rightOpen {
		if err := u.Right.Close(ctx); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
		u.rightOpen = false
	}
	u.seen = nil
	return firstErr
}

// ValidateUnionCols checks column count match.
func ValidateUnionCols(left, right *Schema) error {
	if len(left.Names) != len(right.Names) {
		return errors.New("exec: UNION columns count mismatch")
	}
	return nil
}
