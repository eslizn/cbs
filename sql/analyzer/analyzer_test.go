package analyzer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/parser"
)

func TestAffinityForDeclType(t *testing.T) {
	cases := []struct {
		decl string
		want Affinity
	}{
		{"INTEGER", AffinityInteger},
		{"INT", AffinityInteger},
		{"BIGINT", AffinityInteger},
		{"VARCHAR(255)", AffinityText},
		{"CHAR(10)", AffinityText},
		{"CLOB", AffinityText},
		{"TEXT", AffinityText},
		{"BLOB", AffinityBlob},
		{"", AffinityBlob},
		{"REAL", AffinityReal},
		{"FLOAT", AffinityReal},
		{"DOUBLE PRECISION", AffinityReal},
		{"NUMERIC", AffinityNumeric},
		{"DECIMAL(10,2)", AffinityNumeric},
		{"DATE", AffinityNumeric},
	}
	for _, c := range cases {
		// AffinityForDeclType strips parens / lengths upstream; we test the
		// raw decl-name path here, which only inspects the stem.
		stem := c.decl
		// keep input only up to '(' as analyzer would
		for i := 0; i < len(stem); i++ {
			if stem[i] == '(' {
				stem = stem[:i]
				break
			}
		}
		require.Equal(t, c.want, AffinityForDeclType(stem),
			"decl=%s", c.decl)
	}
}

func TestParseCreateTable_SimpleCols(t *testing.T) {
	name, cols, err := ParseCreateTable("CREATE TABLE t(a INTEGER, b TEXT, c)")
	require.NoError(t, err)
	require.Equal(t, "t", name)
	require.Len(t, cols, 3)
	require.Equal(t, "a", cols[0].Name)
	require.Equal(t, AffinityInteger, cols[0].Affinity)
	require.Equal(t, "b", cols[1].Name)
	require.Equal(t, AffinityText, cols[1].Affinity)
	require.Equal(t, "c", cols[2].Name)
	require.Equal(t, AffinityBlob, cols[2].Affinity, "no decl-type → BLOB")
}

func TestParseCreateTable_ConstraintsAndDefaults(t *testing.T) {
	_, cols, err := ParseCreateTable(
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT NOT NULL DEFAULT 'x', c REAL CHECK (c > 0))")
	require.NoError(t, err)
	require.Len(t, cols, 3)
	require.Equal(t, "a", cols[0].Name)
	require.Equal(t, AffinityInteger, cols[0].Affinity)
	require.Equal(t, "b", cols[1].Name)
	require.Equal(t, AffinityText, cols[1].Affinity)
	require.Equal(t, "c", cols[2].Name)
	require.Equal(t, AffinityReal, cols[2].Affinity)
}

func TestParseCreateTable_TableLevelConstraint(t *testing.T) {
	_, cols, err := ParseCreateTable(
		"CREATE TABLE t(a INTEGER, b INTEGER, PRIMARY KEY(a, b))")
	require.NoError(t, err)
	require.Len(t, cols, 2)
}

func TestParseCreateTable_TypeWithLength(t *testing.T) {
	_, cols, err := ParseCreateTable("CREATE TABLE t(a VARCHAR(255), b NUMERIC(10,2))")
	require.NoError(t, err)
	require.Equal(t, AffinityText, cols[0].Affinity)
	require.Equal(t, AffinityNumeric, cols[1].Affinity)
}

func TestAnalyze_SelectStar(t *testing.T) {
	cat := NewCatalog()
	cat.AddTable(&Table{
		Name: "t", RootPage: 2,
		Columns: []Column{
			{Name: "a", Affinity: AffinityInteger},
			{Name: "b", Affinity: AffinityText},
		},
	})

	stmts, err := parser.Parse("SELECT * FROM t")
	require.NoError(t, err)
	a, err := Analyze(stmts[0].(*ast.SelectStmt), cat)
	require.NoError(t, err)
	require.Equal(t, "t", a.Source.Name)
	require.Len(t, a.OutputCols, 2)
	require.Equal(t, []string{"a", "b"}, a.OutputNames)
	cr := a.OutputCols[0].Expr.(*ast.ColumnRef)
	require.NotNil(t, cr.Resolved)
	require.Equal(t, 0, cr.Resolved.ColIndex)
	require.Equal(t, uint8(AffinityInteger), cr.Resolved.Affinity)
}

func TestAnalyze_ColumnRefBinding(t *testing.T) {
	cat := NewCatalog()
	cat.AddTable(&Table{
		Name: "t",
		Columns: []Column{
			{Name: "id", Affinity: AffinityInteger},
			{Name: "name", Affinity: AffinityText},
		},
	})

	stmts, _ := parser.Parse("SELECT name FROM t WHERE id > 10 ORDER BY id LIMIT 5")
	a, err := Analyze(stmts[0].(*ast.SelectStmt), cat)
	require.NoError(t, err)
	cr := a.OutputCols[0].Expr.(*ast.ColumnRef)
	require.Equal(t, 1, cr.Resolved.ColIndex)
	// WHERE id > 10
	bo := a.Stmt.Where.(*ast.BinaryOp)
	whereCol := bo.Left.(*ast.ColumnRef)
	require.Equal(t, 0, whereCol.Resolved.ColIndex)
	// ORDER BY id
	orderCol := a.Stmt.OrderBy[0].Expr.(*ast.ColumnRef)
	require.Equal(t, 0, orderCol.Resolved.ColIndex)
}

func TestAnalyze_TableNotFound(t *testing.T) {
	cat := NewCatalog()
	stmts, _ := parser.Parse("SELECT * FROM missing")
	_, err := Analyze(stmts[0].(*ast.SelectStmt), cat)
	require.ErrorIs(t, err, ErrTableNotFound)
}

func TestAnalyze_ColumnNotFound(t *testing.T) {
	cat := NewCatalog()
	cat.AddTable(&Table{
		Name: "t",
		Columns: []Column{
			{Name: "a", Affinity: AffinityInteger},
		},
	})
	stmts, _ := parser.Parse("SELECT b FROM t")
	_, err := Analyze(stmts[0].(*ast.SelectStmt), cat)
	require.ErrorIs(t, err, ErrColumnNotFound)
}

func TestAnalyze_StarWithoutFromRejected(t *testing.T) {
	cat := NewCatalog()
	stmts, _ := parser.Parse("SELECT *")
	_, err := Analyze(stmts[0].(*ast.SelectStmt), cat)
	require.ErrorIs(t, err, ErrUnsupported)
}

func TestAnalyze_AliasesPropagateAsOutputName(t *testing.T) {
	cat := NewCatalog()
	cat.AddTable(&Table{
		Name: "t",
		Columns: []Column{
			{Name: "x", Affinity: AffinityInteger},
		},
	})
	stmts, _ := parser.Parse("SELECT x AS xx FROM t")
	a, err := Analyze(stmts[0].(*ast.SelectStmt), cat)
	require.NoError(t, err)
	require.Equal(t, []string{"xx"}, a.OutputNames)
}

func TestAnalyze_LiteralProjection(t *testing.T) {
	cat := NewCatalog()
	stmts, _ := parser.Parse("SELECT 1, 'hi'")
	a, err := Analyze(stmts[0].(*ast.SelectStmt), cat)
	require.NoError(t, err)
	require.Len(t, a.OutputCols, 2)
	require.Nil(t, a.Source)
}

func TestAnalyze_CaseInsensitiveTableLookup(t *testing.T) {
	cat := NewCatalog()
	cat.AddTable(&Table{
		Name: "MyTable",
		Columns: []Column{
			{Name: "Col", Affinity: AffinityInteger},
		},
	})
	stmts, _ := parser.Parse("SELECT col FROM mytable")
	a, err := Analyze(stmts[0].(*ast.SelectStmt), cat)
	require.NoError(t, err)
	require.Equal(t, "MyTable", a.Source.Name)
}

// --- M4.1: aggregate / GROUP BY -----------------------------------------

func aggCatalog(t *testing.T) *Catalog {
	t.Helper()
	cat := NewCatalog()
	cat.AddTable(&Table{
		Name: "t",
		Columns: []Column{
			{Name: "a", Affinity: AffinityInteger},
			{Name: "b", Affinity: AffinityInteger},
			{Name: "k", Affinity: AffinityText},
		},
	})
	return cat
}

func TestAnalyze_Aggregate_NoGroupBy(t *testing.T) {
	stmts, _ := parser.Parse("SELECT COUNT(*), SUM(a), AVG(b) FROM t")
	a, err := Analyze(stmts[0].(*ast.SelectStmt), aggCatalog(t))
	require.NoError(t, err)
	require.True(t, a.HasAggregate)
	require.Empty(t, a.GroupBy)
}

func TestAnalyze_GroupBy_OK(t *testing.T) {
	stmts, _ := parser.Parse("SELECT k, SUM(a) FROM t GROUP BY k")
	a, err := Analyze(stmts[0].(*ast.SelectStmt), aggCatalog(t))
	require.NoError(t, err)
	require.True(t, a.HasAggregate)
	require.Len(t, a.GroupBy, 1)
}

func TestAnalyze_GroupBy_BareColumn(t *testing.T) {
	// SQLite 3.47+ allows bare columns in GROUP BY / aggregate queries;
	// the value is taken from the first row of each group.
	stmts, _ := parser.Parse("SELECT k, b FROM t GROUP BY k")
	a, err := Analyze(stmts[0].(*ast.SelectStmt), aggCatalog(t))
	require.NoError(t, err)
	require.Len(t, a.OutputCols, 2)
}

func TestAnalyze_AggregateInWhereRejected(t *testing.T) {
	stmts, _ := parser.Parse("SELECT a FROM t WHERE COUNT(*) > 0")
	_, err := Analyze(stmts[0].(*ast.SelectStmt), aggCatalog(t))
	require.ErrorIs(t, err, ErrAggregate)
}

func TestAnalyze_HavingWithoutGroup_AggregateOK(t *testing.T) {
	stmts, _ := parser.Parse("SELECT COUNT(*) FROM t HAVING COUNT(*) > 0")
	a, err := Analyze(stmts[0].(*ast.SelectStmt), aggCatalog(t))
	require.NoError(t, err)
	require.True(t, a.HasAggregate)
}

func TestAnalyze_HavingWithoutGroup_BareRejected(t *testing.T) {
	stmts, _ := parser.Parse("SELECT a FROM t HAVING a > 0")
	_, err := Analyze(stmts[0].(*ast.SelectStmt), aggCatalog(t))
	require.ErrorIs(t, err, ErrAggregate)
}

func TestAnalyze_UnknownFunction(t *testing.T) {
	stmts, _ := parser.Parse("SELECT no_such_fn(a) FROM t")
	_, err := Analyze(stmts[0].(*ast.SelectStmt), aggCatalog(t))
	require.ErrorIs(t, err, ErrUnknownFunc)
}

func TestAnalyze_StarOnlyForCount(t *testing.T) {
	stmts, _ := parser.Parse("SELECT SUM(*) FROM t")
	_, err := Analyze(stmts[0].(*ast.SelectStmt), aggCatalog(t))
	require.ErrorIs(t, err, ErrAggregate)
}

// --- M4.7: JOIN / multi-source resolution -------------------------------

func joinCatalog(t *testing.T) *Catalog {
	t.Helper()
	cat := NewCatalog()
	cat.AddTable(&Table{
		Name: "users",
		Columns: []Column{
			{Name: "id", Affinity: AffinityInteger},
			{Name: "name", Affinity: AffinityText},
		},
	})
	cat.AddTable(&Table{
		Name: "orders",
		Columns: []Column{
			{Name: "uid", Affinity: AffinityInteger},
			{Name: "amount", Affinity: AffinityInteger},
		},
	})
	return cat
}

func analyzeJoin(t *testing.T, src string) *Analyzed {
	t.Helper()
	stmts, err := parser.Parse(src)
	require.NoError(t, err)
	a, err := Analyze(stmts[0].(*ast.SelectStmt), joinCatalog(t))
	require.NoError(t, err)
	return a
}

func TestAnalyze_JoinTwoSources(t *testing.T) {
	a := analyzeJoin(t,
		"SELECT u.name, o.amount FROM users u JOIN orders o ON u.id = o.uid")
	require.Len(t, a.Sources, 2)
	require.Equal(t, []string{"u", "o"}, a.Aliases)
	// Offsets: users has 2 cols, orders starts at 2.
	require.Equal(t, []int{0, 2}, a.ColumnOffsets)
	// Two projected columns.
	require.Len(t, a.OutputCols, 2)
	// name resolved to slot 1 (users col 1).
	name := a.OutputCols[0].Expr.(*ast.ColumnRef)
	require.Equal(t, 0, name.Resolved.TableIndex)
	require.Equal(t, 1, name.Resolved.ColIndex)
	require.Equal(t, 1, name.Resolved.SlotIndex)
	// amount resolved to slot 3 (orders col 1 = 2+1).
	amt := a.OutputCols[1].Expr.(*ast.ColumnRef)
	require.Equal(t, 1, amt.Resolved.TableIndex)
	require.Equal(t, 1, amt.Resolved.ColIndex)
	require.Equal(t, 3, amt.Resolved.SlotIndex)
}

func TestAnalyze_JoinUnqualifiedUnique(t *testing.T) {
	a := analyzeJoin(t,
		"SELECT amount FROM users u JOIN orders o ON u.id = o.uid")
	// amount only in orders → resolves to slot 3.
	c := a.OutputCols[0].Expr.(*ast.ColumnRef)
	require.Equal(t, 3, c.Resolved.SlotIndex)
}

func TestAnalyze_JoinAmbiguousColumn(t *testing.T) {
	// Both users and orders have 'id' after we add it — construct.
	cat := NewCatalog()
	cat.AddTable(&Table{Name: "a", Columns: []Column{{Name: "id"}}})
	cat.AddTable(&Table{Name: "b", Columns: []Column{{Name: "id"}}})
	stmts, _ := parser.Parse("SELECT id FROM a JOIN b ON a.id = b.id")
	_, err := Analyze(stmts[0].(*ast.SelectStmt), cat)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrAmbiguous)
}

func TestAnalyze_JoinStarExpansion(t *testing.T) {
	a := analyzeJoin(t,
		"SELECT * FROM users u JOIN orders o ON u.id = o.uid")
	// 2 (users) + 2 (orders) = 4 output columns.
	require.Len(t, a.OutputCols, 4)
	require.Equal(t, []string{"id", "name", "uid", "amount"}, a.OutputNames)
}

func TestAnalyze_JoinTableStarExpansion(t *testing.T) {
	a := analyzeJoin(t,
		"SELECT o.* FROM users u JOIN orders o ON u.id = o.uid")
	require.Len(t, a.OutputCols, 2)
	require.Equal(t, []string{"uid", "amount"}, a.OutputNames)
}

func TestAnalyze_JoinDuplicateAlias(t *testing.T) {
	stmts, _ := parser.Parse("SELECT * FROM users u JOIN orders u ON u.id = u.uid")
	_, err := Analyze(stmts[0].(*ast.SelectStmt), joinCatalog(t))
	require.Error(t, err)
}

func TestAnalyze_JoinOnResolvesCrossSource(t *testing.T) {
	a := analyzeJoin(t,
		"SELECT u.name FROM users u JOIN orders o ON u.id = o.uid")
	// The ON expression's ColumnRefs must have Resolved set.
	je := a.JoinTree.(*ast.JoinExpr)
	on := je.On.(*ast.BinaryOp)
	l := on.Left.(*ast.ColumnRef)
	r := on.Right.(*ast.ColumnRef)
	require.NotNil(t, l.Resolved)
	require.NotNil(t, r.Resolved)
	require.Equal(t, 0, l.Resolved.SlotIndex) // u.id at slot 0
	require.Equal(t, 2, r.Resolved.SlotIndex) // o.uid at slot 2
}

func TestAnalyze_UnknownQualifier(t *testing.T) {
	stmts, _ := parser.Parse("SELECT nope.x FROM users u")
	_, err := Analyze(stmts[0].(*ast.SelectStmt), joinCatalog(t))
	require.Error(t, err)
}
func TestParseCreateTable_QualifiedAndTemp(t *testing.T) {
	cases := []struct {
		sql  string
		name string
	}{
		{"CREATE TABLE IF NOT EXISTS t(a INTEGER)", "t"},
		{"CREATE TEMP TABLE tmp_t(a INTEGER)", "tmp_t"},
		{"CREATE TEMPORARY TABLE tmp2(a INTEGER)", "tmp2"},
		{"CREATE TABLE main.t(a INTEGER)", "t"},
		{"CREATE TABLE IF NOT EXISTS main.t(a INTEGER)", "t"},
	}
	for _, c := range cases {
		name, _, err := ParseCreateTable(c.sql)
		require.NoError(t, err, c.sql)
		require.Equal(t, c.name, name, c.sql)
	}
	_, _, err := ParseCreateTable("UPDATE t SET a=1")
	require.Error(t, err)
	_, _, err = ParseCreateTable("CREATE TABLE")
	require.Error(t, err)
	_, _, err = ParseCreateTable("CREATE INDEX i ON t(a)")
	require.Error(t, err)
}

func TestParseCreateIndex_Variants(t *testing.T) {
	cases := []struct {
		sql     string
		name    string
		table   string
		cols    []string
		unique  bool
		wantErr bool
	}{
		{"CREATE INDEX i ON t(a)", "i", "t", []string{"a"}, false, false},
		{"CREATE UNIQUE INDEX ui ON t(a, b)", "ui", "t", []string{"a", "b"}, true, false},
		{"CREATE INDEX IF NOT EXISTS i2 ON t(c)", "i2", "t", []string{"c"}, false, false},
		{"CREATE INDEX main.i3 ON t(d)", "i3", "t", []string{"d"}, false, false},
		{"CREATE INDEX i4 ON main.t(e)", "", "", nil, false, true}, // schema-qualified table not supported
		{"CREATE INDEX i5 ON t(a DESC, b COLLATE NOCASE)", "i5", "t", []string{"a", "b"}, false, false},
		{"CREATE INDEX i6 ON t(a + b)", "i6", "t", nil, false, false}, // expression index bails out
		{"UPDATE t SET a = 1", "", "", nil, false, true},
		{"CREATE INDEX", "", "", nil, false, true},
		{"CREATE INDEX i ON", "", "", nil, false, true},
		{"CREATE UNIQUE INDEX i ON t(a)", "i", "t", []string{"a"}, true, false},
	}
	for _, c := range cases {
		name, table, cols, unique, err := ParseCreateIndex(c.sql)
		if c.wantErr {
			require.Error(t, err, c.sql)
			continue
		}
		require.NoError(t, err, c.sql)
		require.Equal(t, c.name, name, c.sql)
		require.Equal(t, c.table, table, c.sql)
		require.Equal(t, c.cols, cols, c.sql)
		require.Equal(t, c.unique, unique, c.sql)
	}
}
