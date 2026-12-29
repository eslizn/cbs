// HashAggregate / aggregate function support.
//
// The aggregate stage produces one Row per distinct GROUP BY key with
// columns laid out as `[groupKey0, groupKey1, ..., aggResult0, aggResult1, ...]`.
// The Project stage above translates SELECT-list expressions into reads
// over that fixed layout.
//
// This file lives in package exec to avoid importing exec from sql/analyzer.

package exec

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/value"
)

// AggKind is the recognised aggregate function tag.
type AggKind uint8

const (
	AggCount AggKind = iota
	AggCountStar
	AggSum
	AggAvg
	AggMin
	AggMax
	AggTotal           // SUM but returns 0.0 instead of NULL for empty sets
	AggGroupConcat     // string concatenation
	AggJsonGroupArray  // json_group_array / jsonb_group_array
	AggJsonGroupObject // json_group_object / jsonb_group_object
)

// String returns the SQL function name for diagnostics.
func (k AggKind) String() string {
	switch k {
	case AggCount:
		return "COUNT"
	case AggCountStar:
		return "COUNT(*)"
	case AggSum:
		return "SUM"
	case AggAvg:
		return "AVG"
	case AggMin:
		return "MIN"
	case AggMax:
		return "MAX"
	case AggTotal:
		return "TOTAL"
	case AggGroupConcat:
		return "GROUP_CONCAT"
	case AggJsonGroupArray:
		return "JSON_GROUP_ARRAY"
	case AggJsonGroupObject:
		return "JSON_GROUP_OBJECT"
	}
	return "?"
}

// AggSpec describes one aggregate to compute. ArgEval is nil for
// COUNT(*) (no argument expression). Distinct filters out
// duplicate argument values within each group before folding into
// the accumulator; MIN/MAX ignore Distinct (same result either way).
type AggSpec struct {
	Kind          AggKind
	ArgEval       Eval
	ArgEval2      Eval // second argument (json_group_object value)
	SeparatorEval Eval // optional second GROUP_CONCAT argument
	Distinct      bool
	FilterEval    Eval // FILTER (WHERE <expr>) evaluation; nil when absent
	// OrderBy holds the per-row ORDER BY key evals of an aggregate call
	// (e.g. group_concat(x ORDER BY y), json_group_array(x ORDER BY y)).
	OrderBy         []Eval
	OrderDesc       []bool
	OrderNullsFirst []bool
	OrderNullsSet   []bool
	OrderCollations []string
	// JsonBlob selects the jsonb_group_* variants (blob output).
	JsonBlob bool
}

// HashAggregate consumes Child rows, groups them by GroupKeys, and
// emits one row per group containing `[group keys..., aggregate results...]`.
//
// Use NoGroupBy=true to indicate "single implicit group" (e.g. SELECT
// COUNT(*) FROM t with no GROUP BY clause). In that mode the operator
// emits exactly one row, even for an empty input -- matching SQLite.
type HashAggregate struct {
	Child     Iterator
	GroupKeys []Eval // 0 entries when NoGroupBy is true
	// KeyCollations, when non-empty, is the collation used to compare
	// each GROUP BY key (SQLite groups values by their collation, so
	// NOCASE keys fold case).
	KeyCollations []value.Collation
	Aggs          []AggSpec
	Params        *EvalContext
	NoGroupBy     bool

	// Internal state populated in Open.
	rows []*Row
	idx  int
	open bool
	out  *Schema
}

func (h *HashAggregate) Schema() *Schema {
	if h.out != nil {
		return h.out
	}
	names := make([]string, 0, len(h.GroupKeys)+len(h.Aggs))
	for i := range h.GroupKeys {
		names = append(names, fmt.Sprintf("g%d", i))
	}
	for i := range h.Aggs {
		names = append(names, fmt.Sprintf("a%d", i))
	}
	h.out = &Schema{Names: names}
	return h.out
}

// aggState holds the running accumulator for one (group, aggregate) cell.
type aggState struct {
	count           int64
	sumI            int64
	sumF            float64
	useF            bool // sum has been promoted to float
	hasNum          bool // any non-NULL numeric value seen
	minMax          format.Value
	hasItem         bool
	sb              strings.Builder // group_concat accumulator
	firstGC         bool            // true once at least one non-NULL value has been appended
	gcItems         []gcItem        // (label, value, order keys) collected when OrderBy is set
	gcSeparator     string          // separator seen so far (OrderBy path)
	gcHasSep        bool            // separator has been initialized (OrderBy path)
	gcOrderInit     bool
	gcOrderDesc     []bool
	gcOrderNullsF   []bool
	gcOrderNullsSet []bool
	gcOrderColls    []string

	// JSON group aggregates: json_group_array values and
	// json_group_object label/value pairs.
	jsonItems   []format.Value
	jsonLabels  []format.Value
	jsonVals    []format.Value
	jsonBlob    bool // jsonb_group_* variant (blob output)
	jsonStarted bool // at least one step ran (empty input yields NULL)
}

// gcItem is one ordered aggregate input together with its ORDER BY keys.
type gcItem struct {
	label format.Value
	val   format.Value
	keys  []format.Value
}

func (s *aggState) initOrderMeta(spec AggSpec) {
	if s.gcOrderInit {
		return
	}
	s.gcOrderInit = true
	s.gcOrderDesc = append(s.gcOrderDesc, spec.OrderDesc...)
	s.gcOrderNullsF = append(s.gcOrderNullsF, spec.OrderNullsFirst...)
	s.gcOrderNullsSet = append(s.gcOrderNullsSet, spec.OrderNullsSet...)
	s.gcOrderColls = append(s.gcOrderColls, spec.OrderCollations...)
}

func (s *aggState) sortOrderedItems() {
	sort.SliceStable(s.gcItems, func(i, j int) bool {
		a, b := s.gcItems[i].keys, s.gcItems[j].keys
		for c := 0; c < len(a) && c < len(b); c++ {
			var desc, nf, ns bool
			var coll string
			if c < len(s.gcOrderDesc) {
				desc = s.gcOrderDesc[c]
			}
			if c < len(s.gcOrderNullsF) {
				nf = s.gcOrderNullsF[c]
			}
			if c < len(s.gcOrderNullsSet) {
				ns = s.gcOrderNullsSet[c]
			}
			if c < len(s.gcOrderColls) {
				coll = s.gcOrderColls[c]
			}
			if cmp := compareOrderedKey(a[c], b[c], desc, nf, ns, coll); cmp != 0 {
				return cmp < 0
			}
		}
		return false
	})
}

func compareOrderedKey(lv, rv format.Value, desc, nullsFirst, nullsSet bool, collation string) int {
	lNull := lv.Kind == format.ValueNull
	rNull := rv.Kind == format.ValueNull
	if lNull && rNull {
		return 0
	}
	if lNull != rNull {
		nf := !desc
		if nullsSet {
			nf = nullsFirst
		}
		if lNull == nf {
			return -1
		}
		return 1
	}
	cmp := compareValuesWithCollation(lv, rv, collation)
	if desc {
		return -cmp
	}
	return cmp
}

// updateNumeric folds v into a SUM/AVG accumulator. NULL is ignored.
// An int64 overflow in the running integer sum raises "integer overflow"
// for SUM (SQLite 3.53+ errors instead of promoting to REAL); AVG
// promotes to REAL and divides, matching avgFinalize.
func (s *aggState) updateNumeric(v format.Value, kind AggKind) error {
	switch v.Kind {
	case format.ValueNull:
		return nil
	case format.ValueInt:
		s.count++
		if s.useF {
			s.sumF += float64(v.Int)
		} else if (v.Int > 0 && s.sumI > math.MaxInt64-v.Int) || (v.Int < 0 && s.sumI < math.MinInt64-v.Int) {
			if kind == AggSum {
				return errors.New("integer overflow")
			}
			s.sumF = float64(s.sumI)
			s.useF = true
			s.sumF += float64(v.Int)
		} else {
			s.sumI += v.Int
		}
		s.hasNum = true
	case format.ValueFloat:
		s.count++
		if !s.useF {
			s.sumF = float64(s.sumI)
			s.useF = true
		}
		s.sumF += v.Float
		s.hasNum = true
	default:
		// SQLite coerces TEXT/BLOB to numeric: an exact integer string folds as
		// INTEGER; floating-point or prefix-numeric text (including non-numeric
		// text -> 0.0) promotes the running sum to REAL.
		text := strings.TrimSpace(string(v.Bytes))
		if v.Kind == format.ValueText {
			if n, ok := parseInt(text); ok {
				return s.updateNumeric(format.Value{Kind: format.ValueInt, Int: n}, kind)
			}
		}
		f, _ := parseFloatPrefix(string(v.Bytes))
		s.count++
		if !s.useF {
			s.sumF = float64(s.sumI)
			s.useF = true
		}
		s.sumF += f
		s.hasNum = true
	}
	return nil
}

// updateMinMax folds v into a MIN/MAX accumulator using SQLite's type
// ordering (NULL < INT/REAL < TEXT < BLOB).
func (s *aggState) updateMinMax(v format.Value, isMin bool) {
	if v.Kind == format.ValueNull {
		return
	}
	if !s.hasItem {
		s.minMax = CloneValue(v)
		s.hasItem = true
		return
	}
	cmp := compareValues(v, s.minMax)
	if (isMin && cmp < 0) || (!isMin && cmp > 0) {
		s.minMax = CloneValue(v)
	}
}

// finalize converts the accumulator into the SQL output value for kind.
func (s *aggState) finalize(kind AggKind) (format.Value, error) {
	switch kind {
	case AggCount, AggCountStar:
		return format.Value{Kind: format.ValueInt, Int: s.count}, nil
	case AggSum:
		if !s.hasNum {
			return format.Value{Kind: format.ValueNull}, nil
		}
		if s.useF {
			return format.Value{Kind: format.ValueFloat, Float: s.sumF}, nil
		}
		return format.Value{Kind: format.ValueInt, Int: s.sumI}, nil
	case AggTotal:
		// TOTAL always returns a REAL, even for integral sums.
		if !s.hasNum {
			return format.Value{Kind: format.ValueFloat, Float: 0.0}, nil
		}
		if s.useF {
			return format.Value{Kind: format.ValueFloat, Float: s.sumF}, nil
		}
		return format.Value{Kind: format.ValueFloat, Float: float64(s.sumI)}, nil
	case AggJsonGroupArray:
		if !s.jsonStarted {
			// Empty input (no-GROUP-BY mode): SQLite returns [].
			return jsonGroupResultErr("[]", s.jsonBlob)
		}
		items := s.jsonItems
		if s.gcItems != nil {
			s.sortOrderedItems()
			items = make([]format.Value, len(s.gcItems))
			for i := range s.gcItems {
				items[i] = s.gcItems[i].val
			}
		}
		var sb strings.Builder
		sb.WriteByte('[')
		for i, item := range items {
			if i > 0 {
				sb.WriteByte(',')
			}
			if err := jsonAppendSQLValue(&sb, item); err != nil {
				return format.Value{}, err
			}
		}
		sb.WriteByte(']')
		return jsonGroupResultErr(sb.String(), s.jsonBlob)
	case AggJsonGroupObject:
		if !s.jsonStarted {
			// Empty input (no-GROUP-BY mode): SQLite returns {}.
			return jsonGroupResultErr("{}", s.jsonBlob)
		}
		labels := s.jsonLabels
		vals := s.jsonVals
		if s.gcItems != nil {
			s.sortOrderedItems()
			labels = make([]format.Value, len(s.gcItems))
			vals = make([]format.Value, len(s.gcItems))
			for i := range s.gcItems {
				labels[i] = s.gcItems[i].label
				vals[i] = s.gcItems[i].val
			}
		}
		var sb strings.Builder
		sb.WriteByte('{')
		first := true
		for i, label := range labels {
			lt, _ := sqliteValueToText(label)
			if !first {
				sb.WriteByte(',')
			}
			first = false
			sb.WriteString(quoteJSONString([]byte(lt)))
			sb.WriteByte(':')
			if err := jsonAppendSQLValue(&sb, vals[i]); err != nil {
				return format.Value{}, err
			}
		}
		sb.WriteByte('}')
		return jsonGroupResultErr(sb.String(), s.jsonBlob)
	case AggGroupConcat:
		if !s.firstGC {
			return format.Value{Kind: format.ValueNull}, nil
		}
		if s.gcItems != nil {
			s.sortOrderedItems()
			var sb strings.Builder
			first := true
			for _, item := range s.gcItems {
				if !first {
					sb.WriteString(s.gcSeparator)
				}
				sb.WriteString(valueToText(item.val))
				first = false
			}
			return format.Value{Kind: format.ValueText, Bytes: []byte(sb.String())}, nil
		}
		return format.Value{Kind: format.ValueText, Bytes: []byte(s.sb.String())}, nil
	case AggAvg:
		if !s.hasNum || s.count == 0 {
			return format.Value{Kind: format.ValueNull}, nil
		}
		var f float64
		if s.useF {
			f = s.sumF
		} else {
			f = float64(s.sumI)
		}
		return format.Value{Kind: format.ValueFloat, Float: f / float64(s.count)}, nil
	case AggMin, AggMax:
		if !s.hasItem {
			return format.Value{Kind: format.ValueNull}, nil
		}
		return s.minMax, nil
	}
	return format.Value{Kind: format.ValueNull}, nil
}

// groupBuffer is the per-group accumulator.
type groupBuffer struct {
	keys   []format.Value
	states []aggState
	// DISTINCT filter — one seen-set per aggregate slot. nil for
	// non-distinct aggregates.
	seen []map[string]struct{}
	// first is the first input row's values: SQLite 3.47+ allows bare
	// columns in aggregate queries, taking the value from the first row
	// of each group. It rides along as hidden trailing output slots.
	first []format.Value
}

// Open drains Child once and builds the in-memory groups.
func (h *HashAggregate) Open(ctx context.Context) error {
	if h.open {
		return errors.New("exec: HashAggregate already open")
	}
	if err := h.Child.Open(ctx); err != nil {
		return err
	}
	h.open = true
	h.idx = 0
	h.rows = nil

	groups := make(map[string]*groupBuffer)
	keyOrder := []string{}

	for {
		row, err := h.Child.Next(ctx)
		if err != nil {
			return err
		}
		if row == nil {
			break
		}
		key, keyVals, err := h.computeKey(row)
		if err != nil {
			return err
		}
		buf, ok := groups[key]
		if !ok {
			buf = &groupBuffer{
				keys:   keyVals,
				states: make([]aggState, len(h.Aggs)),
				seen:   make([]map[string]struct{}, len(h.Aggs)),
				first:  CloneValues(row.Values),
			}
			for i, spec := range h.Aggs {
				if spec.Distinct {
					buf.seen[i] = map[string]struct{}{}
				}
				if spec.JsonBlob {
					buf.states[i].jsonBlob = true
				}
			}
			groups[key] = buf
			keyOrder = append(keyOrder, key)
		}
		for i, spec := range h.Aggs {
			// FILTER (WHERE ...): skip this row if the filter expression
			// evaluates to NULL or false.
			if spec.FilterEval != nil {
				fv, err := spec.FilterEval(row, h.Params)
				if err != nil {
					return err
				}
				if fv.Kind == format.ValueNull || !isTruthy(fv) {
					continue
				}
			}
			st := &buf.states[i]
			switch spec.Kind {
			case AggCountStar:
				st.count++
			case AggCount:
				v, err := spec.ArgEval(row, h.Params)
				if err != nil {
					return err
				}
				if v.Kind == format.ValueNull {
					continue
				}
				if spec.Distinct {
					k := encodeKey([]format.Value{v})
					if _, dup := buf.seen[i][k]; dup {
						continue
					}
					buf.seen[i][k] = struct{}{}
				}
				st.count++
			case AggSum, AggAvg, AggTotal:
				v, err := spec.ArgEval(row, h.Params)
				if err != nil {
					return err
				}
				if spec.Distinct {
					if v.Kind == format.ValueNull {
						continue
					}
					k := encodeKey([]format.Value{v})
					if _, dup := buf.seen[i][k]; dup {
						continue
					}
					buf.seen[i][k] = struct{}{}
				}
				if err := st.updateNumeric(v, spec.Kind); err != nil {
					return err
				}
			case AggMin, AggMax:
				v, err := spec.ArgEval(row, h.Params)
				if err != nil {
					return err
				}
				st.updateMinMax(v, spec.Kind == AggMin)
			case AggJsonGroupArray:
				v, err := spec.ArgEval(row, h.Params)
				if err != nil {
					return err
				}
				if spec.Distinct && v.Kind != format.ValueNull {
					k := encodeKey([]format.Value{v})
					if _, dup := buf.seen[i][k]; dup {
						continue
					}
					buf.seen[i][k] = struct{}{}
				}
				// NULL values are included as "null".
				st.jsonBlob = spec.JsonBlob
				st.jsonStarted = true
				if len(spec.OrderBy) > 0 {
					st.initOrderMeta(spec)
					item := gcItem{val: CloneValue(v)}
					for _, ke := range spec.OrderBy {
						kv, err := ke(row, h.Params)
						if err != nil {
							return err
						}
						item.keys = append(item.keys, CloneValue(kv))
					}
					st.gcItems = append(st.gcItems, item)
				} else {
					st.jsonItems = append(st.jsonItems, CloneValue(v))
				}
			case AggJsonGroupObject:
				label, err := spec.ArgEval(row, h.Params)
				if err != nil {
					return err
				}
				val, err := spec.ArgEval2(row, h.Params)
				if err != nil {
					return err
				}
				st.jsonBlob = spec.JsonBlob
				st.jsonStarted = true
				if label.Kind != format.ValueNull {
					if len(spec.OrderBy) > 0 {
						st.initOrderMeta(spec)
						item := gcItem{label: CloneValue(label), val: CloneValue(val)}
						for _, ke := range spec.OrderBy {
							kv, err := ke(row, h.Params)
							if err != nil {
								return err
							}
							item.keys = append(item.keys, CloneValue(kv))
						}
						st.gcItems = append(st.gcItems, item)
					} else {
						st.jsonLabels = append(st.jsonLabels, CloneValue(label))
						st.jsonVals = append(st.jsonVals, CloneValue(val))
					}
				}
			case AggGroupConcat:
				v, err := spec.ArgEval(row, h.Params)
				if err != nil {
					return err
				}
				if spec.Distinct && v.Kind != format.ValueNull {
					k := encodeKey([]format.Value{v})
					if _, dup := buf.seen[i][k]; dup {
						continue
					}
					buf.seen[i][k] = struct{}{}
				}
				if v.Kind != format.ValueNull {
					if len(spec.OrderBy) > 0 {
						// Defer concatenation to finalize: the input must
						// be ordered by the ORDER BY keys first.
						if !st.gcHasSep {
							st.gcHasSep = true
							st.gcSeparator = ","
							if spec.SeparatorEval != nil {
								sep, err := spec.SeparatorEval(row, h.Params)
								if err != nil {
									return err
								}
								if sep.Kind != format.ValueNull {
									st.gcSeparator = valueToText(sep)
								} else {
									st.gcSeparator = ""
								}
							}
						}
						st.initOrderMeta(spec)
						item := gcItem{val: CloneValue(v)}
						for _, ke := range spec.OrderBy {
							kv, err := ke(row, h.Params)
							if err != nil {
								return err
							}
							item.keys = append(item.keys, CloneValue(kv))
						}
						st.gcItems = append(st.gcItems, item)
						st.firstGC = true
						continue
					}
					separator := ","
					if spec.SeparatorEval != nil {
						sep, err := spec.SeparatorEval(row, h.Params)
						if err != nil {
							return err
						}
						if sep.Kind != format.ValueNull {
							separator = valueToText(sep)
						} else {
							separator = ""
						}
					}
					if st.firstGC {
						st.sb.WriteString(separator)
					} else {
						st.firstGC = true
					}
					st.sb.WriteString(valueToText(v))
				}
			}
		}
	}

	// Materialise ordered output. For deterministic tests we yield
	// groups in insertion order.
	for _, k := range keyOrder {
		buf := groups[k]
		out := &Row{Values: make([]format.Value, 0, len(buf.keys)+len(h.Aggs)+len(buf.first))}
		out.Values = append(out.Values, buf.keys...)
		for i, spec := range h.Aggs {
			v, err := buf.states[i].finalize(spec.Kind)
			if err != nil {
				return err
			}
			out.Values = append(out.Values, v)
		}
		// Hidden trailing slots: the first row of the group (bare-column
		// values for SQLite 3.47+ aggregate semantics).
		out.Values = append(out.Values, buf.first...)
		h.rows = append(h.rows, out)
	}

	// Implicit single-row output for "SELECT COUNT(*) FROM empty".
	if h.NoGroupBy && len(h.rows) == 0 {
		out := &Row{Values: make([]format.Value, len(h.Aggs))}
		var st aggState
		for i, spec := range h.Aggs {
			st.jsonBlob = spec.JsonBlob
			v, _ := st.finalize(spec.Kind)
			out.Values[i] = v
		}
		h.rows = append(h.rows, out)
	}
	return nil
}

// Next yields one materialised group row.
func (h *HashAggregate) Next(_ context.Context) (*Row, error) {
	if !h.open {
		return nil, errors.New("exec: HashAggregate not open")
	}
	if h.idx >= len(h.rows) {
		return nil, nil
	}
	r := h.rows[h.idx]
	h.idx++
	return r, nil
}

// Close releases child + buffered rows.
func (h *HashAggregate) Close(ctx context.Context) error {
	h.rows = nil
	if h.open {
		h.open = false
		return h.Child.Close(ctx)
	}
	return nil
}

// computeKey produces a stable (string, values) tuple for a row's
// GROUP BY values. The string key is sufficient for map indexing; the
// value slice preserves the original (unfolded) values for the output row.
func (h *HashAggregate) computeKey(row *Row) (string, []format.Value, error) {
	if len(h.GroupKeys) == 0 {
		return "", nil, nil
	}
	origVals := make([]format.Value, len(h.GroupKeys))
	keyVals := make([]format.Value, len(h.GroupKeys))
	for i, k := range h.GroupKeys {
		v, err := k(row, h.Params)
		if err != nil {
			return "", nil, err
		}
		origVals[i] = CloneValue(v)
		kv := v
		if i < len(h.KeyCollations) {
			kv = normalizeForCollation(v, h.KeyCollations[i])
		}
		keyVals[i] = kv
	}
	return encodeKey(keyVals), origVals, nil
}

// normalizeForCollation folds a text value the way the collation compares
// it, so GROUP BY keys that compare equal under the collation land in the
// same group.
func normalizeForCollation(v format.Value, coll value.Collation) format.Value {
	if v.Kind != format.ValueText || coll == value.Binary || coll == "" {
		return v
	}
	switch coll {
	case value.NoCase:
		return format.Value{Kind: format.ValueText, Bytes: []byte(asciiLower(string(v.Bytes)))}
	case value.RTrim:
		return format.Value{Kind: format.ValueText, Bytes: []byte(strings.TrimRight(string(v.Bytes), " "))}
	}
	return v
}

// encodeKey turns the GROUP BY value tuple into a deterministic string.
// Type tag prevents collision between, say, integer 0 and text "0".
func encodeKey(vals []format.Value) string {
	return value.Key(vals)
}

// compareValues / bytesCompare are defined in expr.go and reused here.

// jsonGroupResultErr converts a JSON text aggregate result into the output
// value: text with the JSON subtype for json_group_*, blob for
// jsonb_group_*.
func jsonGroupResultErr(text string, blob bool) (format.Value, error) {
	if blob {
		b, err := jsonbFromText(text)
		if err != nil {
			return format.Value{}, err
		}
		return format.Value{Kind: format.ValueBlob, Bytes: b}, nil
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(text), Subtype: format.JSONSubtype}, nil
}
