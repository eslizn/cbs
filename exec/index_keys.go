package exec

import (
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

// indexKeySpecs builds btree KeySpecs for a secondary index: DESC and
// COLLATE from the index key program, falling back to the column's declared
// collation. Trailing rowid / PK-suffix columns are not included; the btree
// comparator treats missing specs as BINARY ASC.
func indexKeySpecs(table *analyzer.Table, index *analyzer.Index) []btree.KeySpec {
	if index == nil {
		return nil
	}
	n := len(index.Columns)
	if len(index.Keys) > n {
		n = len(index.Keys)
	}
	if n == 0 {
		return nil
	}
	specs := make([]btree.KeySpec, n)
	for i := 0; i < n; i++ {
		var key ast.IndexKey
		if i < len(index.Keys) {
			key = index.Keys[i]
		}
		specs[i] = btree.KeySpec{Desc: key.Desc, Collation: key.Collate}
		if specs[i].Collation == "" && i < len(index.Columns) {
			ordinal := index.Columns[i]
			if table != nil && ordinal >= 0 && ordinal < len(table.Columns) {
				specs[i].Collation = table.Columns[ordinal].Collation
			}
		}
		if strings.EqualFold(specs[i].Collation, "BINARY") {
			specs[i].Collation = ""
		}
	}
	return specs
}

// withoutRowIDKeySpecs returns KeySpecs for the PRIMARY KEY prefix of a
// WITHOUT ROWID table's index-btree record.
func withoutRowIDKeySpecs(table *analyzer.Table) []btree.KeySpec {
	if table == nil || !table.WithoutRowID {
		return nil
	}
	for _, constraint := range table.Constraints {
		if constraint.Kind != analyzer.ConstraintPrimaryKey {
			continue
		}
		keys := constraint.Keys
		if len(keys) == 0 {
			for _, name := range constraint.Cols {
				keys = append(keys, ast.IndexKey{Column: name})
			}
		}
		specs := make([]btree.KeySpec, 0, len(keys))
		for _, key := range keys {
			spec := btree.KeySpec{Desc: key.Desc, Collation: key.Collate}
			if spec.Collation == "" {
				if ordinal := colIndex(table, key.Column); ordinal >= 0 {
					spec.Collation = table.Columns[ordinal].Collation
				}
			}
			if strings.EqualFold(spec.Collation, "BINARY") {
				spec.Collation = ""
			}
			specs = append(specs, spec)
		}
		return specs
	}
	// Column-level PRIMARY KEY declarations.
	var specs []btree.KeySpec
	for _, column := range table.Columns {
		if !column.PrimaryKey {
			continue
		}
		spec := btree.KeySpec{Desc: column.PrimaryKeyDesc, Collation: column.Collation}
		if strings.EqualFold(spec.Collation, "BINARY") {
			spec.Collation = ""
		}
		specs = append(specs, spec)
	}
	return specs
}

func indexKeySpecsFromColumns(table *analyzer.Table, columns []int, keys []ast.IndexKey) []btree.KeySpec {
	n := len(columns)
	if len(keys) > n {
		n = len(keys)
	}
	specs := make([]btree.KeySpec, n)
	for i := 0; i < n; i++ {
		var key ast.IndexKey
		if i < len(keys) {
			key = keys[i]
		}
		specs[i] = btree.KeySpec{Desc: key.Desc, Collation: key.Collate}
		if specs[i].Collation == "" && i < len(columns) {
			ordinal := columns[i]
			if table != nil && ordinal >= 0 && ordinal < len(table.Columns) {
				specs[i].Collation = table.Columns[ordinal].Collation
				if key.Column == "" && key.Desc == false {
					// Column-level PRIMARY KEY / UNIQUE may only set Desc on the column.
					if table.Columns[ordinal].PrimaryKey {
						specs[i].Desc = table.Columns[ordinal].PrimaryKeyDesc
					}
				}
			}
		}
		if strings.EqualFold(specs[i].Collation, "BINARY") {
			specs[i].Collation = ""
		}
	}
	return specs
}
