package driver

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/stretchr/testify/require"
)

type coverageErrorPager struct{ pager.Pager }

func (coverageErrorPager) DataVersion(context.Context) (int64, error) {
	return 0, errors.New("coverage data version")
}

func TestCoverageGateReturningHelpers(t *testing.T) {
	tbl := &analyzer.Table{Columns: []analyzer.Column{{Name: "id"}, {Name: "name"}}}
	for _, value := range []format.Value{
		{Kind: format.ValueNull},
		{Kind: format.ValueInt, Int: 7},
		{Kind: format.ValueFloat, Float: 1.5},
		{Kind: format.ValueText, Bytes: []byte("text")},
		{Kind: format.ValueBlob, Bytes: []byte{1, 2}},
	} {
		require.NotNil(t, literalFromFormatValue(value))
	}

	cols, idxs := resolveReturningCols(tbl, []ast.ResultCol{
		{Star: true},
		{Expr: &ast.ColumnRef{Column: "name"}, Alias: "label"},
		{Expr: &ast.Literal{Kind: ast.LitInt, Int: 1}},
	})
	require.Equal(t, []string{"id", "name", "label", "c3"}, cols)
	require.Equal(t, []int{0, 1, -1, -1}, idxs)
	require.NoError(t, validateReturningCols(tbl, []ast.ResultCol{{Expr: &ast.ColumnRef{Column: "id"}}}))
	require.Error(t, validateReturningCols(tbl, []ast.ResultCol{{Expr: &ast.ColumnRef{Column: "missing"}}}))
	require.NoError(t, validateAndCompileReturning(tbl, []ast.ResultCol{{Expr: &ast.Literal{Kind: ast.LitInt, Int: 1}}}))

	row := []format.Value{{Kind: format.ValueText, Bytes: []byte("x")}}
	fillRowIDAlias(&analyzer.Table{RootPage: 1, Columns: []analyzer.Column{{Name: "id", DeclType: "INTEGER", PrimaryKey: true}}}, row, 42)
	require.Equal(t, int64(42), row[0].Int)
}

func TestCoverageGateQueryColumnNameFallbacks(t *testing.T) {
	runtime := exec.NewRuntime()
	runtime.SetPragma("full_column_names", format.Value{Kind: format.ValueInt, Int: 1})
	runtime.SetPragma("short_column_names", format.Value{Kind: format.ValueInt, Int: 0})
	analyzed := &analyzer.Analyzed{
		Sources:     []*analyzer.Table{{Name: "t"}},
		OutputNames: []string{"fallback", "plain", "alias", "outer"},
		OutputCols: []ast.ResultCol{
			{Expr: &ast.ColumnRef{Resolved: &ast.ResolvedColumn{TableIndex: 0}}},
			{Expr: &ast.ColumnRef{Resolved: &ast.ResolvedColumn{TableIndex: -1, Name: "plain"}}},
			{Alias: "kept", Expr: &ast.ColumnRef{Resolved: &ast.ResolvedColumn{TableIndex: 0, Name: "alias"}}},
			{Expr: &ast.ColumnRef{Resolved: &ast.ResolvedColumn{Outer: true, Name: "outer"}}},
		},
	}
	require.Equal(t, []string{"t.fallback", "plain", "alias", "outer"}, queryColumnNames(analyzed, runtime))
}

func TestCoverageGateCompatibilityValueRejectsInvalidAssignments(t *testing.T) {
	runtime := exec.NewRuntime()
	require.Nil(t, pragmaCompatibilityValue(runtime, "analysis_limit", "invalid"))
	require.Nil(t, pragmaCompatibilityValue(runtime, "analysis_limit", "-1"))
	require.Nil(t, pragmaCompatibilityValue(runtime, "not_a_pragma", "1"))
}

func TestCoverageGateExecPragmaRejectsInvalidValues(t *testing.T) {
	s := &Stmt{conn: &Conn{runtime: exec.NewRuntime()}}
	_, err := s.execPragma(context.Background(), &ast.PragmaStmt{Name: "analysis_limit", Value: "invalid"})
	require.Error(t, err)
	_, err = s.execPragma(context.Background(), &ast.PragmaStmt{Name: "read_uncommitted", Value: "invalid"})
	require.Error(t, err)
}

func TestCoverageGatePragmaErrorPaths(t *testing.T) {
	raw, err := (&Driver{}).Open(":memory:")
	require.NoError(t, err)
	c := raw.(*Conn)
	defer c.Close()
	s := &Stmt{conn: c}
	_, err = s.execPragma(context.Background(), &ast.PragmaStmt{Name: "analysis_limit", Value: "invalid"})
	require.Error(t, err)
	_, err = s.execPragma(context.Background(), &ast.PragmaStmt{Name: "read_uncommitted", Value: "invalid"})
	require.Error(t, err)
	query := &Stmt{conn: c, raw: &ast.PragmaStmt{Name: "data_version"}}
	original := c.pager
	c.pager = coverageErrorPager{Pager: original}
	_, err = query.QueryContext(context.Background(), nil)
	require.Error(t, err)
	c.pager = original
}

func TestCoverageGateDataVersionClampsAfterWALReset(t *testing.T) {
	raw, err := (&Driver{}).Open(":memory:")
	require.NoError(t, err)
	c := raw.(*Conn)
	defer c.Close()
	c.dataVersionOwnFrames = 1
	version, err := c.dataVersion(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(0), version)
}

func TestCoverageGateReturningDecodeAndRows(t *testing.T) {
	payload := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 9}})
	row, err := decodeRowForReturning(payload, 2)
	require.NoError(t, err)
	require.Len(t, row, 2)
	row, err = decodeRowForReturning(format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueInt, Int: 2}, {Kind: format.ValueInt, Int: 3}}), 2)
	require.NoError(t, err)
	require.Len(t, row, 2)
	_, err = decodeRowForReturning([]byte{0xff}, 1)
	require.Error(t, err)

	r := &multiRowRows{cols: []string{"x"}, rows: [][]driver.Value{{int64(1)}, {}}}
	dest := make([]driver.Value, 2)
	require.NoError(t, r.Next(dest))
	require.Equal(t, int64(1), dest[0])
	require.NoError(t, r.Next(dest))
	require.Equal(t, driver.Value(nil), dest[0])
	require.ErrorIs(t, r.Next(dest), io.EOF)
}
