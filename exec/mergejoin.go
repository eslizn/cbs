package exec

import (
	"context"

	"github.com/eslizn/cbs/engine/format"
	valuecmp "github.com/eslizn/cbs/engine/value"
)

// MergeJoin is an inner equi-join over inputs already ordered by their join
// keys.  It buffers only one equal-key group from the right input, making it
// suitable as the large-input fallback for HashJoin.
type MergeJoin struct {
	Left, Right       Iterator
	LeftKey, RightKey int
	KeyAffinity       valuecmp.Affinity
	schema            *Schema

	left, right *Row
	group       []*Row
	groupKey    format.Value
	groupPos    int
	active      bool
	out         Row
}

func NewMergeJoin(left, right Iterator, leftKey, rightKey int) *MergeJoin {
	names := append([]string(nil), left.Schema().Names...)
	names = append(names, right.Schema().Names...)
	return &MergeJoin{Left: left, Right: right, LeftKey: leftKey, RightKey: rightKey, schema: &Schema{Names: names}}
}

func (m *MergeJoin) SetKeyAffinity(aff valuecmp.Affinity) {
	m.KeyAffinity = aff
}

func (m *MergeJoin) Schema() *Schema { return m.schema }

func (m *MergeJoin) Open(ctx context.Context) error {
	m.left = nil
	m.right = nil
	m.group = nil
	m.active = false
	m.groupPos = 0
	if err := m.Left.Open(ctx); err != nil {
		return err
	}
	if err := m.Right.Open(ctx); err != nil {
		_ = m.Left.Close(ctx)
		return err
	}
	var err error
	m.left, err = m.Left.Next(ctx)
	if err != nil {
		_ = m.Right.Close(ctx)
		_ = m.Left.Close(ctx)
		return err
	}
	m.right, err = m.Right.Next(ctx)
	if err != nil {
		_ = m.Right.Close(ctx)
		_ = m.Left.Close(ctx)
		return err
	}
	return nil
}

func (m *MergeJoin) Close(ctx context.Context) error {
	err := m.Left.Close(ctx)
	if rightErr := m.Right.Close(ctx); err == nil {
		err = rightErr
	}
	m.group = nil
	m.left, m.right = nil, nil
	return err
}

func (m *MergeJoin) Next(ctx context.Context) (*Row, error) {
	for {
		if m.active {
			if m.groupPos < len(m.group) {
				right := m.group[m.groupPos]
				m.groupPos++
				m.out.Values = append(m.out.Values[:0], m.left.Values...)
				m.out.Values = append(m.out.Values, right.Values...)
				m.out.RowID = 0
				return &m.out, nil
			}
			next, err := m.Left.Next(ctx)
			if err != nil {
				return nil, err
			}
			if next != nil && m.keyCompare(next.Values[m.LeftKey], m.groupKey) == 0 {
				m.left, m.groupPos = next, 0
				continue
			}
			m.left, m.active, m.group = next, false, nil
			continue
		}
		if m.left == nil || m.right == nil {
			return nil, nil
		}
		lv, rv := m.left.Values[m.LeftKey], m.right.Values[m.RightKey]
		if lv.Kind == format.ValueNull {
			var err error
			m.left, err = m.Left.Next(ctx)
			if err != nil {
				return nil, err
			}
			continue
		}
		if rv.Kind == format.ValueNull {
			var err error
			m.right, err = m.Right.Next(ctx)
			if err != nil {
				return nil, err
			}
			continue
		}
		switch cmp := m.keyCompare(lv, rv); {
		case cmp < 0:
			var err error
			m.left, err = m.Left.Next(ctx)
			if err != nil {
				return nil, err
			}
		case cmp > 0:
			var err error
			m.right, err = m.Right.Next(ctx)
			if err != nil {
				return nil, err
			}
		default:
			m.groupKey = CloneValue(lv)
			m.group = m.group[:0]
			for m.right != nil && m.keyCompare(m.right.Values[m.RightKey], m.groupKey) == 0 {
				m.group = append(m.group, CloneRow(m.right))
				var err error
				m.right, err = m.Right.Next(ctx)
				if err != nil {
					return nil, err
				}
			}
			m.groupPos, m.active = 0, true
		}
	}
}

func (m *MergeJoin) keyCompare(left, right format.Value) int {
	if m.KeyAffinity != valuecmp.AffinityNone && m.KeyAffinity != valuecmp.AffinityBlob {
		left = valuecmp.ApplyAffinity(left, m.KeyAffinity)
		right = valuecmp.ApplyAffinity(right, m.KeyAffinity)
	}
	return valuecmp.Compare(left, right)
}
