package driver

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/pager"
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

func TestIsMainTableRef(t *testing.T) {
	require.True(t, isMainTableRef(&ast.TableRef{}))
	require.True(t, isMainTableRef(&ast.TableRef{Schema: "MAIN"}))
	require.False(t, isMainTableRef(&ast.TableRef{Schema: "aux"}))
}
