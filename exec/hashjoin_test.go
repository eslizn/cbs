package exec

import (
	"context"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/stretchr/testify/require"
)

func TestHashJoin_Basic(t *testing.T) {
	left := &sliceIter{
		names: []string{"id", "a"},
		rows: []*Row{
			{Values: vInts(1, 10)},
			{Values: vInts(2, 20)},
		},
	}
	right := &sliceIter{
		names: []string{"uid", "x"},
		rows: []*Row{
			{Values: vInts(1, 10)},
			{Values: vInts(3, 10)},
			{Values: vInts(5, 20)},
		},
	}
	// Join ON left.a = right.x (key at position 1 in both sides)
	h := NewHashJoin(left, right, []int{1}, []int{1})
	ctx := context.Background()
	require.NoError(t, h.Open(ctx))
	defer h.Close(ctx)

	var rows [][]int64
	for {
		r, err := h.Next(ctx)
		require.NoError(t, err)
		if r == nil {
			break
		}
		rows = append(rows, []int64{r.Values[0].Int, r.Values[1].Int, r.Values[2].Int, r.Values[3].Int})
	}
	// Expect: (1,10) join (1,10) and (3,10) = 2 rows; (2,20) join (5,20) = 1 row
	require.Len(t, rows, 3)
	require.Equal(t, []int64{1, 10, 1, 10}, rows[0])
	require.Equal(t, []int64{1, 10, 3, 10}, rows[1])
	require.Equal(t, []int64{2, 20, 5, 20}, rows[2])
}

func TestHashJoin_CanReopenAfterClose(t *testing.T) {
	left := &sliceIter{names: []string{"id"}, rows: []*Row{{Values: vInts(1)}}}
	right := &sliceIter{names: []string{"id"}, rows: []*Row{{Values: vInts(1)}}}
	h := NewHashJoin(left, right, []int{0}, []int{0})
	ctx := context.Background()
	for range 2 {
		require.NoError(t, h.Open(ctx))
		row, err := h.Next(ctx)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.NoError(t, h.Close(ctx))
	}
}

func TestHashJoin_NoMatch(t *testing.T) {
	left := &sliceIter{
		names: []string{"a"},
		rows:  []*Row{{Values: vInts(99)}},
	}
	right := &sliceIter{
		names: []string{"b"},
		rows:  []*Row{{Values: vInts(1)}},
	}
	h := NewHashJoin(left, right, []int{0}, []int{0})
	ctx := context.Background()
	require.NoError(t, h.Open(ctx))
	r, err := h.Next(ctx)
	require.NoError(t, err)
	require.Nil(t, r)
}

func TestHashJoin_NullKeysDoNotMatch(t *testing.T) {
	null := format.Value{Kind: format.ValueNull}
	left := &sliceIter{
		names: []string{"a"},
		rows:  []*Row{{Values: []format.Value{null}}},
	}
	right := &sliceIter{
		names: []string{"b"},
		rows:  []*Row{{Values: []format.Value{null}}},
	}
	h := NewHashJoin(left, right, []int{0}, []int{0})
	ctx := context.Background()
	require.NoError(t, h.Open(ctx))
	defer h.Close(ctx)
	r, err := h.Next(ctx)
	require.NoError(t, err)
	require.Nil(t, r)
}

func TestHashJoin_RetainsBuildSideTextFromReusableRows(t *testing.T) {
	left := &sliceIter{
		names: []string{"id"},
		rows:  []*Row{{Values: vInts(1)}, {Values: vInts(2)}},
	}
	right := &reusedTextIter{names: []string{"id", "text"}, rows: []string{"one", "two"}}
	h := NewHashJoin(left, right, []int{0}, []int{0})
	ctx := context.Background()
	require.NoError(t, h.Open(ctx))
	defer h.Close(ctx)

	var got []string
	for {
		row, err := h.Next(ctx)
		require.NoError(t, err)
		if row == nil {
			break
		}
		got = append(got, string(row.Values[2].Bytes))
	}
	require.Equal(t, []string{"one", "two"}, got)
}

func TestMergeJoin_DuplicateKeysAndNulls(t *testing.T) {
	null := format.Value{Kind: format.ValueNull}
	left := &sliceIter{names: []string{"l"}, rows: []*Row{
		{Values: []format.Value{null}}, {Values: vInts(1)}, {Values: vInts(1)}, {Values: vInts(3)},
	}}
	right := &sliceIter{names: []string{"r"}, rows: []*Row{
		{Values: []format.Value{null}}, {Values: vInts(1)}, {Values: vInts(1)}, {Values: vInts(2)},
	}}
	m := NewMergeJoin(left, right, 0, 0)
	ctx := context.Background()
	require.NoError(t, m.Open(ctx))
	defer m.Close(ctx)
	count := 0
	for {
		row, err := m.Next(ctx)
		require.NoError(t, err)
		if row == nil {
			break
		}
		require.Equal(t, int64(1), row.Values[0].Int)
		require.Equal(t, int64(1), row.Values[1].Int)
		count++
	}
	require.Equal(t, 4, count)
}

type reusedTextIter struct {
	names []string
	rows  []string
	idx   int
	row   Row
	buf   []byte
}

func (s *reusedTextIter) Schema() *Schema { return &Schema{Names: s.names} }
func (s *reusedTextIter) Open(context.Context) error {
	s.idx = 0
	return nil
}
func (s *reusedTextIter) Close(context.Context) error { return nil }
func (s *reusedTextIter) Next(context.Context) (*Row, error) {
	if s.idx >= len(s.rows) {
		return nil, nil
	}
	s.buf = append(s.buf[:0], s.rows[s.idx]...)
	s.row.Values = []format.Value{
		{Kind: format.ValueInt, Int: int64(s.idx + 1)},
		{Kind: format.ValueText, Bytes: s.buf},
	}
	s.idx++
	return &s.row, nil
}

func vInts(vals ...int64) []format.Value {
	out := make([]format.Value, len(vals))
	for i, v := range vals {
		out[i] = format.Value{Kind: format.ValueInt, Int: v}
	}
	return out
}
