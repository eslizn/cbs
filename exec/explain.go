package exec

// PlanNode is one operator of a compiled plan, rendered by EXPLAIN and
// EXPLAIN QUERY PLAN. The tree mirrors the operator nesting built by the
// driver: scans and index lookups are leaves, and composite operators
// (joins, compounds, CTE materialisation, windows) have children.
type PlanNode struct {
	Op       string // e.g. "SCAN", "SEARCH", "FILTER", "SORT"
	Detail   string // e.g. table name, "t USING INDEX idx_t_b"
	Children []*PlanNode
}

// PlanDescriber lets driver-local iterators (e.g. constant-row scans)
// contribute a documented plan node to EXPLAIN output.
type PlanDescriber interface {
	DescribePlan() *PlanNode
}

// DescribePlan converts a compiled iterator tree into a stable documented
// operator tree for EXPLAIN. Unknown iterator types fall back to a plain
// SCAN node so the output stays stable across builds.
func DescribePlan(it Iterator) *PlanNode {
	if it == nil {
		return nil
	}
	if d, ok := it.(PlanDescriber); ok {
		return d.DescribePlan()
	}
	switch t := it.(type) {
	case *TableScan:
		name := ""
		if t.Table != nil {
			name = t.Table.Name
		}
		return &PlanNode{Op: "SCAN", Detail: name}
	case *IndexLookup:
		table := ""
		if t.Table != nil {
			table = t.Table.Name
		}
		idx := ""
		if t.Index != nil {
			idx = t.Index.Name
		}
		return &PlanNode{Op: "SEARCH", Detail: table + " USING INDEX " + idx}
	case *Filter:
		return &PlanNode{Op: "FILTER", Children: []*PlanNode{DescribePlan(t.Child)}}
	case *Project:
		return &PlanNode{Op: "PROJECT", Children: []*PlanNode{DescribePlan(t.Child)}}
	case *Sort:
		return &PlanNode{Op: "SORT", Children: []*PlanNode{DescribePlan(t.Child)}}
	case *Limit:
		return &PlanNode{Op: "LIMIT", Children: []*PlanNode{DescribePlan(t.Child)}}
	case *Distinct:
		return &PlanNode{Op: "DISTINCT", Children: []*PlanNode{DescribePlan(t.Child)}}
	case *HashAggregate:
		return &PlanNode{Op: "AGGREGATE", Children: []*PlanNode{DescribePlan(t.Child)}}
	case *HashJoin:
		return &PlanNode{Op: "JOIN", Children: []*PlanNode{DescribePlan(t.Left), DescribePlan(t.Right)}}
	case *MergeJoin:
		return &PlanNode{Op: "JOIN", Children: []*PlanNode{DescribePlan(t.Left), DescribePlan(t.Right)}}
	case *NestedLoopJoin:
		return &PlanNode{Op: "JOIN", Children: []*PlanNode{DescribePlan(t.Left), DescribePlan(t.Right)}}
	case *UnionAll:
		op := "UNION"
		switch t.setOp {
		case SetOpUnionAll:
			op = "UNION ALL"
		case SetOpIntersect:
			op = "INTERSECT"
		case SetOpExcept:
			op = "EXCEPT"
		}
		return &PlanNode{Op: op, Children: []*PlanNode{DescribePlan(t.Left), DescribePlan(t.Right)}}
	case *CteScan:
		return &PlanNode{Op: "CTE", Children: []*PlanNode{DescribePlan(t.Plan)}}
	case *RecursiveCteScan:
		return &PlanNode{Op: "RECURSIVE CTE", Children: []*PlanNode{DescribePlan(t.Anchor), DescribePlan(t.Recursive)}}
	case *WindowSort:
		return &PlanNode{Op: "WINDOW", Children: []*PlanNode{DescribePlan(t.Child)}}
	case *EmptyIterator:
		return &PlanNode{Op: "EMPTY"}
	default:
		return &PlanNode{Op: "SCAN"}
	}
}
