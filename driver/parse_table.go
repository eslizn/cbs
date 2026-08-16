package driver

import (
	"strings"

	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	sqlparser "github.com/eslizn/cbs/sql/parser"
)

type catalogAutoIndexSpec struct {
	columns    []int
	keys       []ast.IndexKey
	conflict   string
	primaryKey bool
	origin     string
}

// catalogAutoIndexSpecs must match the executor's allocation order. Implicit
// indexes intentionally have no SQL text in sqlite_schema, so reload derives
// them from the lossless CREATE TABLE AST held in the catalog.
func catalogAutoIndexSpecs(table *analyzer.Table) []catalogAutoIndexSpec {
	var specs []catalogAutoIndexSpec
	rowIDAlias := analyzer.RowIDAlias(table)
	for i, column := range table.Columns {
		if column.PrimaryKey && i != rowIDAlias && !table.WithoutRowID {
			specs = append(specs, catalogAutoIndexSpec{columns: []int{i}, conflict: column.PrimaryKeyConflict, primaryKey: true, origin: "pk"})
		}
		if column.Unique && !column.PrimaryKey {
			specs = append(specs, catalogAutoIndexSpec{columns: []int{i}, conflict: column.UniqueConflict, origin: "u"})
		}
	}
	for _, constraint := range table.Constraints {
		if constraint.Kind != analyzer.ConstraintPrimaryKey && constraint.Kind != analyzer.ConstraintUnique {
			continue
		}
		if constraint.Kind == analyzer.ConstraintPrimaryKey && table.WithoutRowID {
			continue
		}
		keys := constraint.Keys
		if len(keys) == 0 {
			for _, name := range constraint.Cols {
				keys = append(keys, ast.IndexKey{Column: name})
			}
		}
		columns := make([]int, 0, len(keys))
		for _, key := range keys {
			ordinal := -1
			for i, column := range table.Columns {
				if equalFold(column.Name, key.Column) {
					ordinal = i
					break
				}
			}
			if ordinal >= 0 {
				columns = append(columns, ordinal)
			}
		}
		if len(columns) == 0 || (constraint.Kind == analyzer.ConstraintPrimaryKey && len(columns) == 1 && columns[0] == rowIDAlias) {
			continue
		}
		primary := constraint.Kind == analyzer.ConstraintPrimaryKey
		origin := "u"
		if primary {
			origin = "pk"
		}
		specs = append(specs, catalogAutoIndexSpec{columns: columns, keys: keys, conflict: constraint.Conflict, primaryKey: primary, origin: origin})
	}
	return specs
}

// parseTableColumns uses the full parser to extract column definitions
// including DEFAULT expressions from a CREATE TABLE SQL string.
func parseTableColumns(sql string) []analyzer.Column {
	cols, _, _ := parseTableSchema(sql)
	return cols
}

// parseTableSchema uses the full parser to extract column definitions and
// table-level constraints from a CREATE TABLE SQL string.
func parseTableSchema(sql string) ([]analyzer.Column, []*analyzer.TableConstraint, *ast.CreateTableStmt) {
	if sql == "" {
		_, cols, _ := analyzer.ParseCreateTable(sql)
		return cols, nil, nil
	}
	stmts, err := sqlparser.Parse(sql)
	if err != nil || len(stmts) != 1 {
		_, cols, _ := analyzer.ParseCreateTable(sql)
		return cols, nil, nil
	}
	ct, ok := stmts[0].(*ast.CreateTableStmt)
	if !ok {
		_, cols, _ := analyzer.ParseCreateTable(sql)
		return cols, nil, nil
	}
	cols := make([]analyzer.Column, len(ct.Cols))
	for i, cd := range ct.Cols {
		affinity := analyzer.AffinityForDeclType(cd.Type)
		if ct.Strict && strings.EqualFold(strings.TrimSpace(cd.Type), "ANY") {
			affinity = analyzer.AffinityNone
		}
		cols[i] = analyzer.Column{
			Name: cd.Name, DeclType: cd.Type,
			Affinity: affinity, Collation: cd.Collation,
			Default: cd.Default, PrimaryKey: cd.PrimaryKey, PrimaryKeyDesc: cd.PrimaryKeyDesc,
			PrimaryKeyConflict: cd.PrimaryKeyConflict,
			NotNull:            cd.NotNull, NotNullConflict: cd.NotNullConflict,
			Unique: cd.Unique, UniqueConflict: cd.UniqueConflict, Check: cd.Check,
			CheckName:     cd.CheckName,
			AutoIncrement: cd.AutoIncrement,
			Generated:     cd.Generated, GeneratedStored: cd.GeneratedStored,
		}
	}
	// Convert every AST constraint without discarding semantic fields.
	var constraints []*analyzer.TableConstraint
	// Column-level FK references.
	for _, cd := range ct.Cols {
		if cd.RefTbl == "" {
			continue
		}
		constraints = append(constraints, &analyzer.TableConstraint{
			Kind:     analyzer.ConstraintForeignKey,
			Cols:     []string{cd.Name},
			FTable:   cd.RefTbl,
			FCols:    cd.RefCols,
			OnDelete: cd.OnDelete,
			OnUpdate: cd.OnUpdate,
			Match:    cd.Match, Deferrable: cd.Deferrable, InitiallyDeferred: cd.InitiallyDeferred,
		})
	}
	// Table-level constraints.
	for _, tc := range ct.Constraints {
		constraint := &analyzer.TableConstraint{
			Name: tc.Name, Keys: tc.Keys, Conflict: tc.Conflict, Expr: tc.Expr,
			Cols: tc.Cols, FTable: tc.RefTbl, FCols: tc.RefCols,
			OnDelete: tc.OnDelete, OnUpdate: tc.OnUpdate, Match: tc.Match,
			Deferrable: tc.Deferrable, InitiallyDeferred: tc.InitiallyDeferred,
		}
		switch tc.Type {
		case "FOREIGN KEY":
			constraint.Kind = analyzer.ConstraintForeignKey
		case "CHECK":
			constraint.Kind = analyzer.ConstraintCheck
		case "PRIMARY KEY":
			constraint.Kind = analyzer.ConstraintPrimaryKey
		case "UNIQUE":
			constraint.Kind = analyzer.ConstraintUnique
		default:
			continue
		}
		constraints = append(constraints, constraint)
	}
	return cols, constraints, ct
}
