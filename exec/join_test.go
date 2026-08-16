package exec

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
)

// sliceIter is a test-only in-memory Iterator over pre-built rows.
type sliceIter struct {
	rows   []*Row
	names  []string
	i      int
	opened int // count Open calls to verify re-open behaviour
}

func (s *sliceIter) Schema() *Schema { return &Schema{Names: s.names} }
func (s *sliceIter) Open(_ context.Context) error {
	s.i = 0
	s.opened++
	return nil
}
func (s *sliceIter) Next(_ context.Context) (*Row, error) {
	if s.i >= len(s.rows) {
		return nil, nil
	}
	r := s.rows[s.i]
	s.i++
	return r, nil
}
func (s *sliceIter) Close(_ context.Context) error { return nil }

func vInt(n int64) format.Value  { return format.Value{Kind: format.ValueInt, Int: n} }
func vTxt(s string) format.Value { return format.Value{Kind: format.ValueText, Bytes: []byte(s)} }

func rowInts(vs ...int64) *Row {
	r := &Row{Values: make([]format.Value, len(vs))}
	for i, v := range vs {
		r.Values[i] = vInt(v)
	}
	return r
}

// eqSlots builds an Eval that returns TRUE iff row.Values[a] == row.Values[b]
// (INT equality only — enough for join tests).
func eqSlots(a, b int) Eval {
	return func(row *Row, _ *EvalContext) (format.Value, error) {
		if row == nil || a >= len(row.Values) || b >= len(row.Values) {
			return format.Value{Kind: format.ValueNull}, nil
		}
		l, r := row.Values[a], row.Values[b]
		if l.Kind == format.ValueNull || r.Kind == format.ValueNull {
			return format.Value{Kind: format.ValueNull}, nil
		}
		return boolValue(l.Int == r.Int), nil
	}
}

func TestNestedLoopJoin_Inner_MatchesAndSkips(t *testing.T) {
	left := &sliceIter{
		names: []string{"id"},
		rows:  []*Row{rowInts(1), rowInts(2), rowInts(3)},
	}
	right := &sliceIter{
		names: []string{"uid", "amount"},
		rows: []*Row{
			rowInts(1, 10),
			rowInts(1, 20),
			rowInts(2, 30),
			// no rows for id=3
		},
	}
	// ON: left.id == right.uid → slot 0 == slot 1
	j := NewNestedLoopJoin(left, right, eqSlots(0, 1), false, false, nil)
	ctx := context.Background()
	require.NoError(t, j.Open(ctx))
	defer j.Close(ctx)

	var got [][]int64
	for {
		r, err := j.Next(ctx)
		require.NoError(t, err)
		if r == nil {
			break
		}
		got = append(got, []int64{r.Values[0].Int, r.Values[1].Int, r.Values[2].Int})
	}
	require.Equal(t, [][]int64{
		{1, 1, 10},
		{1, 1, 20},
		{2, 2, 30},
	}, got)
}

func TestNestedLoopJoin_LeftOuter_NullPad(t *testing.T) {
	left := &sliceIter{
		names: []string{"id"},
		rows:  []*Row{rowInts(1), rowInts(2), rowInts(3)},
	}
	right := &sliceIter{
		names: []string{"uid", "amount"},
		rows: []*Row{
			rowInts(1, 10),
			// no row for id=2 or id=3
		},
	}
	j := NewNestedLoopJoin(left, right, eqSlots(0, 1), true, false, nil)
	ctx := context.Background()
	require.NoError(t, j.Open(ctx))
	defer j.Close(ctx)

	var got []struct {
		id  int64
		uid format.Value
		amt format.Value
	}
	for {
		r, err := j.Next(ctx)
		require.NoError(t, err)
		if r == nil {
			break
		}
		got = append(got, struct {
			id  int64
			uid format.Value
			amt format.Value
		}{r.Values[0].Int, r.Values[1], r.Values[2]})
	}
	require.Len(t, got, 3)
	require.Equal(t, int64(1), got[0].id)
	require.Equal(t, format.ValueInt, got[0].uid.Kind)
	require.Equal(t, int64(1), got[0].uid.Int)
	require.Equal(t, int64(2), got[1].id)
	require.Equal(t, format.ValueNull, got[1].uid.Kind)
	require.Equal(t, format.ValueNull, got[1].amt.Kind)
	require.Equal(t, int64(3), got[2].id)
	require.Equal(t, format.ValueNull, got[2].uid.Kind)
}

func TestNestedLoopJoin_LeftOuter_EmptyRight(t *testing.T) {
	left := &sliceIter{
		names: []string{"id"},
		rows:  []*Row{rowInts(1), rowInts(2)},
	}
	right := &sliceIter{names: []string{"x", "y"}, rows: nil}
	j := NewNestedLoopJoin(left, right, eqSlots(0, 1), true, false, nil)
	ctx := context.Background()
	require.NoError(t, j.Open(ctx))
	defer j.Close(ctx)

	rowCount := 0
	for {
		r, err := j.Next(ctx)
		require.NoError(t, err)
		if r == nil {
			break
		}
		require.Len(t, r.Values, 3)
		require.Equal(t, format.ValueNull, r.Values[1].Kind)
		require.Equal(t, format.ValueNull, r.Values[2].Kind)
		rowCount++
	}
	require.Equal(t, 2, rowCount)
}

func TestNestedLoopJoin_Inner_EmptyRight(t *testing.T) {
	left := &sliceIter{
		names: []string{"id"},
		rows:  []*Row{rowInts(1), rowInts(2)},
	}
	right := &sliceIter{names: []string{"x", "y"}, rows: nil}
	j := NewNestedLoopJoin(left, right, eqSlots(0, 1), false, false, nil)
	ctx := context.Background()
	require.NoError(t, j.Open(ctx))
	defer j.Close(ctx)
	r, err := j.Next(ctx)
	require.NoError(t, err)
	require.Nil(t, r)
}

func TestNestedLoopJoin_ReOpensRightPerLeftRow(t *testing.T) {
	left := &sliceIter{
		names: []string{"id"},
		rows:  []*Row{rowInts(1), rowInts(2), rowInts(3)},
	}
	right := &sliceIter{
		names: []string{"uid"},
		rows:  []*Row{rowInts(1), rowInts(2)},
	}
	j := NewNestedLoopJoin(left, right, eqSlots(0, 1), false, false, nil)
	ctx := context.Background()
	require.NoError(t, j.Open(ctx))
	defer j.Close(ctx)
	for {
		r, err := j.Next(ctx)
		require.NoError(t, err)
		if r == nil {
			break
		}
	}
	// Right must have been Open()ed once per left row.
	require.Equal(t, 3, right.opened)
}

func TestNestedLoopJoin_FreshRowsForSort(t *testing.T) {
	// Regression test: emitted rows must not share underlying slice bytes,
	// otherwise a later Sort holding references would see corrupted data.
	left := &sliceIter{names: []string{"a"}, rows: []*Row{rowInts(1), rowInts(2)}}
	right := &sliceIter{names: []string{"b"}, rows: []*Row{rowInts(10), rowInts(20)}}
	// Predicate always true.
	pred := func(row *Row, _ *EvalContext) (format.Value, error) {
		return boolValue(true), nil
	}
	j := NewNestedLoopJoin(left, right, pred, false, false, nil)
	ctx := context.Background()
	require.NoError(t, j.Open(ctx))
	defer j.Close(ctx)

	var rows []*Row
	for {
		r, err := j.Next(ctx)
		require.NoError(t, err)
		if r == nil {
			break
		}
		rows = append(rows, r)
	}
	require.Len(t, rows, 4) // 2 x 2 cartesian
	// All row Values slices must be independent — mutating one must not
	// leak into the others.
	rows[0].Values[0] = vInt(999)
	require.NotEqual(t, int64(999), rows[1].Values[0].Int)
}

func TestNestedLoopJoin_FullOuter_BothSides(t *testing.T) {
	left := &sliceIter{
		names: []string{"id"},
		rows:  []*Row{rowInts(1), rowInts(2)},
	}
	right := &sliceIter{
		names: []string{"uid"},
		rows:  []*Row{rowInts(1), rowInts(3)},
	}
	// FULL: (1,1) match; unmatched left (2,NULL); unmatched right (NULL,3).
	j := NewNestedLoopJoin(left, right, eqSlots(0, 1), true, true, nil)
	ctx := context.Background()
	require.NoError(t, j.Open(ctx))
	defer j.Close(ctx)

	var got [][]int64
	for {
		r, err := j.Next(ctx)
		require.NoError(t, err)
		if r == nil {
			break
		}
		lv := int64(-1)
		if r.Values[0].Kind != format.ValueNull {
			lv = r.Values[0].Int
		}
		rv := int64(-1)
		if r.Values[1].Kind != format.ValueNull {
			rv = r.Values[1].Int
		}
		got = append(got, []int64{lv, rv})
	}
	require.ElementsMatch(t, [][]int64{{1, 1}, {2, -1}, {-1, 3}}, got)
}
