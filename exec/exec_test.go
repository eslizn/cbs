package exec

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/parser"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

// openSqliteDB opens a golden sqlite3 file via os VFS, decodes header, and
// returns a Pager + analyzer Catalog (with affinities derived from CREATE
// TABLE).
func openSqliteDB(t *testing.T, name string) (pager.Pager, *analyzer.Catalog) {
	t.Helper()
	v := osvfs.New("")
	path, err := filepath.Abs(filepath.Join("..", "engine", "format", "testdata", name))
	require.NoError(t, err)
	f, err := v.Open(context.Background(), path, vfs.OpenReadOnly)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	first := make([]byte, format.HeaderSize)
	_, err = f.ReadAt(context.Background(), first, 0)
	require.NoError(t, err)
	hdr, err := format.DecodeDBHeader(first)
	require.NoError(t, err)

	p, err := pager.New(f, hdr)
	require.NoError(t, err)

	encoding := hdr.TextEncoding
	if encoding == 0 {
		encoding = format.UTF8
	}
	fetch := func(pgno uint32) ([]byte, error) {
		return p.ReadPage(context.Background(), pager.PageNo(pgno))
	}
	entries, err := format.LoadSchema(fetch, encoding, hdr.PageSize, uint32(hdr.ReservedPerPage))
	require.NoError(t, err)

	cat := analyzer.NewCatalog()
	for _, e := range entries {
		if e.Type != "table" {
			continue
		}
		_, cols, err := analyzer.ParseCreateTable(e.SQL)
		require.NoError(t, err, "schema entry %q SQL=%q", e.Name, e.SQL)
		cat.AddTable(&analyzer.Table{
			Name:     e.Name,
			Columns:  cols,
			RootPage: e.RootPage,
		})
	}
	return p, cat
}

func runQuery(t *testing.T, sqlSrc, dbName string) []*Row {
	t.Helper()
	pgr, cat := openSqliteDB(t, dbName)
	stmts, err := parser.Parse(sqlSrc)
	require.NoError(t, err)
	require.Len(t, stmts, 1)
	a, err := analyzer.Analyze(stmts[0].(*ast.SelectStmt), cat)
	require.NoError(t, err)

	tbl := a.Source
	require.NotNil(t, tbl)

	colNames := make([]string, len(tbl.Columns))
	for i, c := range tbl.Columns {
		colNames[i] = c.Name
	}
	scan := NewTableScan(pgr, pager.PageNo(tbl.RootPage), colNames)
	scan.Table = tbl

	var it Iterator = scan

	if a.Stmt.Where != nil {
		predEval, err := Compile(a.Stmt.Where)
		require.NoError(t, err)
		it = &Filter{Child: it, Pred: predEval}
	}

	if len(a.Stmt.OrderBy) > 0 {
		keys := make([]SortKey, len(a.Stmt.OrderBy))
		for i, ot := range a.Stmt.OrderBy {
			ev, err := Compile(ot.Expr)
			require.NoError(t, err)
			keys[i] = SortKey{Eval: ev, Desc: ot.Desc}
		}
		it = &Sort{Child: it, Keys: keys}
	}

	// Project.
	exprs := make([]Eval, len(a.OutputCols))
	for i, rc := range a.OutputCols {
		ev, err := Compile(rc.Expr)
		require.NoError(t, err)
		exprs[i] = ev
	}
	it = &Project{Child: it, Exprs: exprs, Outputs: &Schema{Names: a.OutputNames}}

	if a.Stmt.Limit != nil {
		// LIMIT and OFFSET must be constants in M1.
		limEval, err := Compile(a.Stmt.Limit)
		require.NoError(t, err)
		limV, _ := limEval(nil, nil)
		var off int64
		if a.Stmt.Offset != nil {
			offEval, err := Compile(a.Stmt.Offset)
			require.NoError(t, err)
			oV, _ := offEval(nil, nil)
			off, _ = toInt(oV)
		}
		n, _ := toInt(limV)
		it = &Limit{Child: it, N: n, Offset: off}
	}

	require.NoError(t, it.Open(context.Background()))
	defer it.Close(context.Background())

	var out []*Row
	for {
		r, err := it.Next(context.Background())
		require.NoError(t, err)
		if r == nil {
			break
		}
		out = append(out, CloneRow(r))
	}
	return out
}

func TestExec_FullScan_MultiRow(t *testing.T) {
	rows := runQuery(t, "SELECT * FROM t", "multi-row.db")
	require.Len(t, rows, 100)
	require.Equal(t, format.ValueInt, rows[0].Values[0].Kind)
	require.Equal(t, int64(1), rows[0].Values[0].Int)
}

func TestExec_FilterEqual(t *testing.T) {
	rows := runQuery(t, "SELECT * FROM t WHERE a = 42", "multi-row.db")
	require.Len(t, rows, 1)
	require.Equal(t, int64(42), rows[0].Values[0].Int)
}

func TestExec_FilterRange(t *testing.T) {
	rows := runQuery(t, "SELECT * FROM t WHERE a > 95", "multi-row.db")
	require.Len(t, rows, 5)
}

func TestExec_FilterAndOr(t *testing.T) {
	rows := runQuery(t, "SELECT * FROM t WHERE a = 1 OR a = 100", "multi-row.db")
	require.Len(t, rows, 2)
}

func TestExec_OrderByDesc(t *testing.T) {
	rows := runQuery(t, "SELECT a FROM t ORDER BY a DESC LIMIT 3", "multi-row.db")
	require.Len(t, rows, 3)
	require.Equal(t, int64(100), rows[0].Values[0].Int)
	require.Equal(t, int64(99), rows[1].Values[0].Int)
	require.Equal(t, int64(98), rows[2].Values[0].Int)
}

func TestExec_OrderByAscDefault(t *testing.T) {
	rows := runQuery(t, "SELECT a FROM t ORDER BY a LIMIT 3", "multi-row.db")
	require.Len(t, rows, 3)
	require.Equal(t, int64(1), rows[0].Values[0].Int)
	require.Equal(t, int64(2), rows[1].Values[0].Int)
}

func TestExec_LimitOffset(t *testing.T) {
	rows := runQuery(t, "SELECT a FROM t ORDER BY a LIMIT 5 OFFSET 10", "multi-row.db")
	require.Len(t, rows, 5)
	require.Equal(t, int64(11), rows[0].Values[0].Int)
	require.Equal(t, int64(15), rows[4].Values[0].Int)
}

func TestExec_FilterLike(t *testing.T) {
	rows := runQuery(t, "SELECT * FROM t WHERE b LIKE 'val_1%'", "multi-row.db")
	// rowIDs 1, 10..19, 100 → 12 rows
	require.Len(t, rows, 12)
}

func TestExec_FilterIN(t *testing.T) {
	rows := runQuery(t, "SELECT * FROM t WHERE a IN (1, 50, 100)", "multi-row.db")
	require.Len(t, rows, 3)
}

func TestExec_FilterNotIN(t *testing.T) {
	rows := runQuery(t, "SELECT * FROM t WHERE a NOT IN (1, 2, 3) AND a < 10", "multi-row.db")
	require.Len(t, rows, 6) // 4..9
}

func TestExec_ProjectExprs(t *testing.T) {
	rows := runQuery(t, "SELECT a + 1, a * 2 FROM t WHERE a < 4 ORDER BY a", "multi-row.db")
	require.Len(t, rows, 3)
	require.Equal(t, int64(2), rows[0].Values[0].Int) // 1+1
	require.Equal(t, int64(2), rows[0].Values[1].Int) // 1*2
	require.Equal(t, int64(3), rows[1].Values[0].Int) // 2+1
	require.Equal(t, int64(4), rows[1].Values[1].Int) // 2*2
	require.Equal(t, int64(4), rows[2].Values[0].Int) // 3+1
	require.Equal(t, int64(6), rows[2].Values[1].Int) // 3*2
}

func TestExec_ProjectStringConcat(t *testing.T) {
	rows := runQuery(t, "SELECT b || '_X' FROM t WHERE a = 5", "multi-row.db")
	require.Len(t, rows, 1)
	require.Equal(t, "val_5_X", string(rows[0].Values[0].Bytes))
}

func TestExec_FilterIsNull(t *testing.T) {
	// All rows have non-null a, b; this should yield 0.
	rows := runQuery(t, "SELECT * FROM t WHERE a IS NULL", "multi-row.db")
	require.Empty(t, rows)
	rows = runQuery(t, "SELECT * FROM t WHERE a IS NOT NULL AND a < 5", "multi-row.db")
	require.Len(t, rows, 4)
}

func TestExec_NoFilterReturnsAll(t *testing.T) {
	rows := runQuery(t, "SELECT a FROM t", "multi-row.db")
	require.Len(t, rows, 100)
}

func TestExec_MultiPage_FilterOrderLimit(t *testing.T) {
	rows := runQuery(t, "SELECT a FROM t WHERE a > 1000 ORDER BY a LIMIT 10", "multi-page.db")
	require.Len(t, rows, 10)
	require.Equal(t, int64(1001), rows[0].Values[0].Int)
}
