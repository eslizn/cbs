package driver

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

type hashJoinTestPager struct {
	pager.Pager
	pageSize int
	pages    pager.PageNo
	err      error
}

func (p hashJoinTestPager) PageSize() int { return p.pageSize }
func (p hashJoinTestPager) PageCount(context.Context) (pager.PageNo, error) {
	return p.pages, p.err
}

type hashJoinDirectTestPager struct {
	hashJoinTestPager
	direct bool
}

func (p hashJoinDirectTestPager) IsDirectWrite() bool { return p.direct }

func TestHashJoinFitsMemory(t *testing.T) {
	require.True(t, hashJoinFitsMemory(hashJoinTestPager{pageSize: 4096, pages: 2048}))
	require.False(t, hashJoinFitsMemory(hashJoinTestPager{pageSize: 4096, pages: 2049}))
	require.False(t, hashJoinFitsMemory(hashJoinTestPager{pageSize: 4096, err: errors.New("read failed")}))
	require.True(t, hashJoinFitsMemory(hashJoinDirectTestPager{
		hashJoinTestPager: hashJoinTestPager{pageSize: 4096, pages: 1 << 20},
		direct:            true,
	}))
}

func TestIsRegularTable(t *testing.T) {
	require.False(t, isRegularTable(nil))
	require.True(t, isRegularTable(&analyzer.Table{RootPage: 2}))
	require.False(t, isRegularTable(&analyzer.Table{RootPage: 2, Virtual: true}))
	require.False(t, isRegularTable(&analyzer.Table{RootPage: 2, CTEQuery: &ast.SelectStmt{}}))
	require.False(t, isRegularTable(&analyzer.Table{RootPage: 2, Values: [][]ast.Expr{{}}}))
	require.False(t, isRegularTable(&analyzer.Table{RootPage: 0}))
}

func TestColumnValueEvalBounds(t *testing.T) {
	row := &exec.Row{Values: []format.Value{{Kind: format.ValueInt, Int: 42}}}
	eval := columnValueEval(0)
	value, err := eval(row, nil)
	require.NoError(t, err)
	require.Equal(t, int64(42), value.Int)

	value, err = columnValueEval(-1)(row, nil)
	require.NoError(t, err)
	require.Equal(t, format.ValueNull, value.Kind)
}

func TestExpressionComparisonHelpers(t *testing.T) {
	require.True(t, exprsEqual(nil, nil))
	require.False(t, exprsEqual(nil, &ast.Literal{}))
	require.True(t, exprsEqual(&ast.Literal{}, &ast.Literal{}))
	require.True(t, frameBoundsEqual(&ast.FrameBound{}, &ast.FrameBound{}))
	require.False(t, frameBoundsEqual(&ast.FrameBound{}, &ast.FrameBound{N: &ast.Literal{}}))
}

func TestInnerOuterJoinExpressionHelpers(t *testing.T) {
	inner := &ast.ColumnRef{Resolved: &ast.ResolvedColumn{ColIndex: 0, SlotIndex: 1}}
	outer := &ast.ColumnRef{Resolved: &ast.ResolvedColumn{ColIndex: 0, SlotIndex: 0}}
	match := &ast.BinaryOp{Op: "=", Left: inner, Right: outer}
	col, rhs, ok := matchInnerOuterEq(match, 1, 2)
	require.True(t, ok)
	require.Equal(t, 0, col)
	require.Same(t, outer, rhs)

	require.False(t, exprSlotBelow(inner, 1))
	require.True(t, exprSlotBelow(outer, 1))
	require.False(t, exprSlotBelow(&ast.ColumnRef{}, 1))
	_, _, ok = matchInnerOuterEq(&ast.BinaryOp{Op: "=", Left: inner, Right: outer}, 2, 3)
	require.False(t, ok)
}

func TestExprSlotBelowShapes(t *testing.T) {
	lit := &ast.Literal{}
	require.True(t, exprSlotBelow(nil, 1))
	require.True(t, exprSlotBelow(lit, 1))
	require.True(t, exprSlotBelow(&ast.BinaryOp{Left: lit, Right: lit}, 1))
	require.True(t, exprSlotBelow(&ast.UnaryOp{Expr: lit}, 1))
	require.True(t, exprSlotBelow(&ast.IsNullExpr{Expr: lit}, 1))
	require.True(t, exprSlotBelow(&ast.InListExpr{Expr: lit, Values: []ast.Expr{lit}}, 1))
	require.True(t, exprSlotBelow(&ast.LikeExpr{Expr: lit, Pattern: lit}, 1))
	require.True(t, exprSlotBelow(&ast.ParenExpr{Expr: lit}, 1))
	require.True(t, exprSlotBelow(&ast.FuncCall{Args: []ast.Expr{lit}}, 1))
}

func TestConnVtabStoreReadOnlyTransaction(t *testing.T) {
	store := connVtabStore{c: &Conn{}}
	err := store.WithTx(context.Background(), func(context.Context, *pager.Tx) error { return nil })
	require.Error(t, err)
}

func TestPragmaTableUnknownSchema(t *testing.T) {
	stmt := &Stmt{conn: &Conn{attached: map[string]*attachedDB{}}, catalog: &analyzer.Catalog{}}
	require.Nil(t, stmt.pragmaTable(&ast.PragmaStmt{Value: "missing"}))
	require.Nil(t, stmt.pragmaTable(&ast.PragmaStmt{Schema: "unknown", Value: "missing"}))
}
