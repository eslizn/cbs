package parser

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/sql/ast"
)

func TestParse_Insert_Simple(t *testing.T) {
	stmts, err := Parse("INSERT INTO t VALUES (1, 'a')")
	require.NoError(t, err)
	require.Len(t, stmts, 1)
	is, ok := stmts[0].(*ast.InsertStmt)
	require.True(t, ok)
	require.Equal(t, "t", is.Table.Name)
	require.Empty(t, is.Cols)
	require.Len(t, is.Rows, 1)
	require.Len(t, is.Rows[0], 2)
}

func TestParse_Insert_WithCols(t *testing.T) {
	stmts, err := Parse("INSERT INTO t (a, b) VALUES (1, 'x'), (2, 'y')")
	require.NoError(t, err)
	is := stmts[0].(*ast.InsertStmt)
	require.Equal(t, []string{"a", "b"}, is.Cols)
	require.Len(t, is.Rows, 2)
}

func TestParse_Update_Simple(t *testing.T) {
	stmts, err := Parse("UPDATE t SET a = 5 WHERE b = 'x'")
	require.NoError(t, err)
	us := stmts[0].(*ast.UpdateStmt)
	require.Equal(t, "t", us.Table.Name)
	require.Len(t, us.Sets, 1)
	require.Equal(t, "a", us.Sets[0].Column)
	require.NotNil(t, us.Where)
}

func TestParse_Update_MultipleAssignsNoWhere(t *testing.T) {
	stmts, err := Parse("UPDATE t SET a = 1, b = 2")
	require.NoError(t, err)
	us := stmts[0].(*ast.UpdateStmt)
	require.Len(t, us.Sets, 2)
	require.Nil(t, us.Where)
}

func TestParse_Delete_Simple(t *testing.T) {
	stmts, err := Parse("DELETE FROM t WHERE a > 10")
	require.NoError(t, err)
	ds := stmts[0].(*ast.DeleteStmt)
	require.Equal(t, "t", ds.Table.Name)
	require.NotNil(t, ds.Where)
}

func TestParse_Delete_NoWhere(t *testing.T) {
	stmts, err := Parse("DELETE FROM t")
	require.NoError(t, err)
	ds := stmts[0].(*ast.DeleteStmt)
	require.Nil(t, ds.Where)
}

func TestParse_CreateTable_Simple(t *testing.T) {
	stmts, err := Parse("CREATE TABLE t(a INTEGER, b TEXT)")
	require.NoError(t, err)
	cs := stmts[0].(*ast.CreateTableStmt)
	require.Equal(t, "t", cs.Name)
	require.False(t, cs.IfNotExists)
	require.Len(t, cs.Cols, 2)
	require.Equal(t, "a", cs.Cols[0].Name)
	require.Equal(t, "INTEGER", cs.Cols[0].Type)
	require.Equal(t, "b", cs.Cols[1].Name)
	require.Equal(t, "TEXT", cs.Cols[1].Type)
	require.Equal(t, "CREATE TABLE t(a INTEGER, b TEXT)", cs.SQL)
}

func TestParse_CreateTable_IfNotExists(t *testing.T) {
	stmts, err := Parse("CREATE TABLE IF NOT EXISTS t(a)")
	require.NoError(t, err)
	cs := stmts[0].(*ast.CreateTableStmt)
	require.True(t, cs.IfNotExists)
}

func TestParse_CreateTable_TypeWithLengthAndConstraints(t *testing.T) {
	stmts, err := Parse("CREATE TABLE t(a INTEGER PRIMARY KEY, b VARCHAR(255) NOT NULL DEFAULT 'x')")
	require.NoError(t, err)
	cs := stmts[0].(*ast.CreateTableStmt)
	require.Equal(t, "INTEGER", cs.Cols[0].Type)
	require.Equal(t, "VARCHAR", cs.Cols[1].Type)
}

func TestParse_DropTable_Simple(t *testing.T) {
	stmts, err := Parse("DROP TABLE t")
	require.NoError(t, err)
	ds := stmts[0].(*ast.DropTableStmt)
	require.Equal(t, "t", ds.Name)
	require.False(t, ds.IfExists)
}

func TestParse_DropTable_IfExists(t *testing.T) {
	stmts, err := Parse("DROP TABLE IF EXISTS missing")
	require.NoError(t, err)
	ds := stmts[0].(*ast.DropTableStmt)
	require.True(t, ds.IfExists)
}

func TestParse_DropIndex(t *testing.T) {
	stmts, err := Parse("DROP INDEX IF EXISTS t_a")
	require.NoError(t, err)
	ds, ok := stmts[0].(*ast.DropIndexStmt)
	require.True(t, ok)
	require.Equal(t, "t_a", ds.Name)
	require.True(t, ds.IfExists)
}

func TestParse_DropViewAndTrigger(t *testing.T) {
	stmts, err := Parse("DROP VIEW IF EXISTS v; DROP TRIGGER tr")
	require.NoError(t, err)
	view, ok := stmts[0].(*ast.DropViewStmt)
	require.True(t, ok)
	require.Equal(t, "v", view.Name)
	require.True(t, view.IfExists)
	trigger, ok := stmts[1].(*ast.DropTriggerStmt)
	require.True(t, ok)
	require.Equal(t, "tr", trigger.Name)
}

func TestParse_CreateViewAndTriggerIfNotExists(t *testing.T) {
	stmts, err := Parse("CREATE VIEW IF NOT EXISTS v AS SELECT 1; CREATE TRIGGER IF NOT EXISTS tr AFTER INSERT ON t BEGIN INSERT INTO t VALUES (NEW.a) END")
	require.NoError(t, err)
	view, ok := stmts[0].(*ast.CreateViewStmt)
	require.True(t, ok)
	require.True(t, view.IfNotExists)
	trigger, ok := stmts[1].(*ast.CreateTriggerStmt)
	require.True(t, ok)
	require.True(t, trigger.IfNotExists)
}

func TestParse_DML_Errors(t *testing.T) {
	cases := []string{
		"INSERT t VALUES",
		"INSERT INTO t VALUES",
		"INSERT INTO t (a, b VALUES (1)",
		"UPDATE t",
		"UPDATE t SET",
		"UPDATE t SET a 5",
		"DELETE",
		"DELETE FROM",
		"CREATE",
		"CREATE TABLE",
		"CREATE TABLE t",
		"CREATE TABLE t(a, b",
		"DROP",
		"DROP TABLE",
	}
	for _, c := range cases {
		_, err := Parse(c)
		require.Error(t, err, "src=%q", c)
	}
}

func TestParse_CreateIndex_Basic(t *testing.T) {
	stmts, err := Parse("CREATE INDEX idx_a ON t(a)")
	require.NoError(t, err)
	require.Len(t, stmts, 1)
	is, ok := stmts[0].(*ast.CreateIndexStmt)
	require.True(t, ok)
	require.Equal(t, "idx_a", is.Name)
	require.Equal(t, "t", is.Table)
	require.Equal(t, []string{"a"}, is.Columns)
	require.False(t, is.Unique)
	require.False(t, is.IfNotExists)
	require.Contains(t, is.SQL, "CREATE INDEX")
}

func TestParse_CreateIndex_UniqueIfNotExists(t *testing.T) {
	stmts, err := Parse("CREATE UNIQUE INDEX IF NOT EXISTS idx_ab ON t(a, b)")
	require.NoError(t, err)
	is := stmts[0].(*ast.CreateIndexStmt)
	require.True(t, is.Unique)
	require.True(t, is.IfNotExists)
	require.Equal(t, "idx_ab", is.Name)
	require.Equal(t, []string{"a", "b"}, is.Columns)
}

func TestParse_CreateIndex_ThreeColumns_ASCDESC(t *testing.T) {
	stmts, err := Parse("CREATE INDEX idx_abc ON t(a ASC, b DESC, c)")
	require.NoError(t, err)
	is := stmts[0].(*ast.CreateIndexStmt)
	require.Equal(t, []string{"a", "b", "c"}, is.Columns)
}

func TestParse_CreateIndex_ExpressionAccepted(t *testing.T) {
	_, err := Parse("CREATE INDEX i ON t(a+1)")
	require.NoError(t, err)
}

func TestParse_CreateIndex_PartialPreserved(t *testing.T) {
	statements, err := Parse("CREATE INDEX i ON t(a) WHERE a > 0")
	require.NoError(t, err)
	require.NotNil(t, statements[0].(*ast.CreateIndexStmt).Where)
}

func TestParse_CreateIndex_Collate(t *testing.T) {
	_, err := Parse("CREATE INDEX i ON t(a COLLATE NOCASE)")
	require.NoError(t, err)
}

func TestParse_CreateIndex_SQLTextRoundTrip(t *testing.T) {
	src := "CREATE UNIQUE INDEX  IF NOT EXISTS  idx_x  ON  tt (col1, col2)"
	stmts, err := Parse(src)
	require.NoError(t, err)
	is := stmts[0].(*ast.CreateIndexStmt)
	// SQL text should be non-empty and contain the keywords intact.
	require.Contains(t, is.SQL, "UNIQUE")
	require.Contains(t, is.SQL, "IF NOT EXISTS")
	require.Contains(t, is.SQL, "idx_x")
	require.Contains(t, is.SQL, "col1")
	require.Contains(t, is.SQL, "col2")
}

func TestParseTransactionAndUtilityStatementsConsumeLeadingKeyword(t *testing.T) {
	cases := []struct {
		sql  string
		want any
	}{
		{"BEGIN IMMEDIATE TRANSACTION", &ast.BeginStmt{}},
		{"COMMIT TRANSACTION", &ast.CommitStmt{}},
		{"END TRANSACTION", &ast.CommitStmt{}},
		{"ROLLBACK TRANSACTION", &ast.RollbackStmt{}},
		{"SAVEPOINT s", &ast.SavepointStmt{}},
		{"RELEASE SAVEPOINT s", &ast.SavepointStmt{}},
		{"ROLLBACK TO SAVEPOINT s", &ast.SavepointStmt{}},
		{"PRAGMA foreign_keys = ON", &ast.PragmaStmt{}},
		{"VACUUM main INTO 'copy.db'", &ast.VacuumStmt{}},
	}
	for _, tc := range cases {
		t.Run(tc.sql, func(t *testing.T) {
			stmts, err := Parse(tc.sql)
			require.NoError(t, err)
			require.Len(t, stmts, 1)
			require.IsType(t, tc.want, stmts[0])
		})
	}
}

func TestParseExplainConsumesPrefix(t *testing.T) {
	for _, src := range []string{
		"EXPLAIN SELECT 1",
		"EXPLAIN QUERY PLAN SELECT 1",
	} {
		stmts, err := Parse(src)
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		explain, ok := stmts[0].(*ast.ExplainStmt)
		require.True(t, ok)
		require.IsType(t, &ast.SelectStmt{}, explain.Statement)
		require.Equal(t, strings.Contains(src, "QUERY PLAN"), explain.QueryPlan)
	}
}

func TestParseColumnCollation(t *testing.T) {
	stmts, err := Parse("CREATE TABLE t(v TEXT COLLATE NOCASE)")
	require.NoError(t, err)
	create := stmts[0].(*ast.CreateTableStmt)
	require.Equal(t, "NOCASE", create.Cols[0].Collation)
}

func TestSchemaASTRoundTripPreservesSemanticFields(t *testing.T) {
	source := "CREATE TABLE t(" +
		"id INTEGER PRIMARY KEY DESC ON CONFLICT REPLACE," +
		"name TEXT COLLATE NOCASE NOT NULL ON CONFLICT FAIL UNIQUE ON CONFLICT IGNORE DEFAULT 'x'," +
		"score REAL CHECK(score > 0)," +
		"gen INT GENERATED ALWAYS AS (score + 1) STORED," +
		"CONSTRAINT uq UNIQUE(name COLLATE RTRIM DESC) ON CONFLICT ABORT," +
		"CONSTRAINT fk FOREIGN KEY(name) REFERENCES parent(name) MATCH SIMPLE ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED" +
		") WITHOUT ROWID, STRICT"
	statements, err := Parse(source)
	require.NoError(t, err)
	create := statements[0].(*ast.CreateTableStmt)
	require.Equal(t, source, create.SQL)
	require.True(t, create.WithoutRowid)
	require.True(t, create.Strict)
	require.True(t, create.Cols[0].PrimaryKey)
	require.True(t, create.Cols[0].PrimaryKeyDesc)
	require.Equal(t, "REPLACE", create.Cols[0].PrimaryKeyConflict)
	require.Equal(t, "NOCASE", create.Cols[1].Collation)
	require.True(t, create.Cols[1].NotNull)
	require.Equal(t, "FAIL", create.Cols[1].NotNullConflict)
	require.True(t, create.Cols[1].Unique)
	require.Equal(t, "IGNORE", create.Cols[1].UniqueConflict)
	require.NotNil(t, create.Cols[1].Default)
	require.NotNil(t, create.Cols[2].Check)
	require.NotNil(t, create.Cols[3].Generated)
	require.True(t, create.Cols[3].GeneratedStored)
	require.Equal(t, "uq", create.Constraints[0].Name)
	require.Equal(t, "RTRIM", create.Constraints[0].Keys[0].Collate)
	require.True(t, create.Constraints[0].Keys[0].Desc)
	require.Equal(t, "ABORT", create.Constraints[0].Conflict)
	require.Equal(t, "SIMPLE", create.Constraints[1].Match)
	require.Equal(t, ast.FKCascade, create.Constraints[1].OnUpdate)
	require.True(t, create.Constraints[1].Deferrable)
	require.True(t, create.Constraints[1].InitiallyDeferred)
}

func TestSchemaASTRoundTripIndexAndView(t *testing.T) {
	statements, err := Parse("CREATE INDEX i ON t(a COLLATE NOCASE DESC) WHERE a > 0")
	require.NoError(t, err)
	index := statements[0].(*ast.CreateIndexStmt)
	require.Equal(t, "NOCASE", index.Keys[0].Collate)
	require.True(t, index.Keys[0].Desc)
	require.NotNil(t, index.Where)

	statements, err = Parse("CREATE VIEW v(x,y) AS SELECT a,b FROM t")
	require.NoError(t, err)
	require.Equal(t, []string{"x", "y"}, statements[0].(*ast.CreateViewStmt).Columns)
}

func TestSuccessfulParseConsumesAllTokens(t *testing.T) {
	for _, source := range []string{
		"CREATE TABLE t(a) trailing",
		"CREATE INDEX i ON t(a) trailing",
		"ALTER TABLE t RENAME TO x trailing",
	} {
		_, err := Parse(source)
		require.Error(t, err, source)
	}
}

func TestParseCompoundInsertAndCTAS(t *testing.T) {
	stmts, err := Parse("INSERT INTO t SELECT 1 UNION SELECT 2 ORDER BY 1 LIMIT 2 ON CONFLICT(a) DO NOTHING RETURNING a")
	require.NoError(t, err)
	ins := stmts[0].(*ast.InsertStmt)
	_, isUnion := ins.Select.(*ast.UnionStmt)
	require.True(t, isUnion)
	require.NotNil(t, ins.Upsert)
	require.Len(t, ins.Returning, 1)

	stmts, err = Parse("INSERT INTO t WITH c AS (SELECT 1) SELECT * FROM c UNION SELECT 2")
	require.NoError(t, err)
	insWith := stmts[0].(*ast.InsertStmt)
	uWith, ok := insWith.Select.(*ast.UnionStmt)
	require.True(t, ok)
	require.NotNil(t, uWith.With)

	stmts, err = Parse("CREATE TABLE t AS SELECT 1 UNION ALL SELECT 2 ORDER BY 1")
	require.NoError(t, err)
	ctas := stmts[0].(*ast.CreateTableStmt)
	_, isUnion = ctas.AsSelect.(*ast.UnionStmt)
	require.True(t, isUnion)

	stmts, err = Parse("CREATE TABLE t AS WITH c(v) AS (SELECT 1) SELECT v FROM c UNION SELECT 2")
	require.NoError(t, err)
	ctasWith := stmts[0].(*ast.CreateTableStmt)
	uCTAS, ok := ctasWith.AsSelect.(*ast.UnionStmt)
	require.True(t, ok)
	require.NotNil(t, uCTAS.With)

	for _, bad := range []string{
		"CREATE TABLE t AS WITH c AS (SELECT 1) INSERT INTO x VALUES (1)",
		"CREATE TABLE t AS WITH",
		"CREATE TABLE t AS 123",
		"INSERT INTO t SELECT",
	} {
		_, err := Parse(bad)
		require.Error(t, err, bad)
	}
}

func TestParse_AlterTableSQLite355AndVTabEdges(t *testing.T) {
	stmts, err := Parse("CREATE VIRTUAL TABLE vt USING rtree(id, x1, x2, y1, y2, + 1)")
	require.NoError(t, err)
	vt := stmts[0].(*ast.CreateVirtualTableStmt)
	require.Contains(t, vt.Args, "+ 1")

	for _, bad := range []string{
		"ALTER TABLE t ADD CONSTRAINT c CHECK (a > 0) ON CONFLICT BOGUS",
		"ALTER TABLE t ADD CHECK (a >",
		"ALTER TABLE t ADD CHECK (a > 0",
		"ALTER TABLE t ADD CHECK (a > 0) ON CONFLICT BOGUS",
		"ALTER TABLE t ALTER 123 SET NOT NULL",
		"ALTER TABLE t ALTER a SET NULL",
		"ALTER TABLE t ALTER a SET NOT NULL ON CONFLICT BOGUS",
		"ALTER TABLE t ALTER a DROP NULL",
		"ALTER TABLE t ALTER a RENAME",
		"ALTER TABLE t VACUUM",
	} {
		_, err := Parse(bad)
		require.Error(t, err, bad)
	}
}
