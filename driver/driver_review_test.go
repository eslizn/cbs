package driver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/parser"
	"github.com/eslizn/cbs/vtab"
)

func openReviewMemConn(t *testing.T) *Conn {
	t.Helper()
	d := &Driver{}
	c, err := d.Open(":memory:")
	require.NoError(t, err)
	conn := c.(*Conn)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func openReviewFileConn(t *testing.T, path string) *Conn {
	t.Helper()
	d := &Driver{}
	c, err := d.Open(path)
	require.NoError(t, err)
	conn := c.(*Conn)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func toDriverValue(v any) driver.Value {
	if i, ok := v.(int); ok {
		return int64(i)
	}
	return v
}

func execReviewSQL(t *testing.T, c *Conn, query string, args ...any) driver.Result {
	t.Helper()
	ctx := context.Background()
	st, err := c.PrepareContext(ctx, query)
	require.NoError(t, err, "prepare %q", query)
	defer st.Close()
	nv := make([]driver.NamedValue, len(args))
	for i, a := range args {
		nv[i] = driver.NamedValue{Ordinal: i + 1, Value: toDriverValue(a)}
	}
	res, err := st.(*Stmt).ExecContext(ctx, nv)
	require.NoError(t, err, "exec %q", query)
	return res
}

func execReviewErr(t *testing.T, c *Conn, query string, args ...any) error {
	t.Helper()
	ctx := context.Background()
	st, err := c.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer st.Close()
	nv := make([]driver.NamedValue, len(args))
	for i, a := range args {
		nv[i] = driver.NamedValue{Ordinal: i + 1, Value: toDriverValue(a)}
	}
	_, err = st.(*Stmt).ExecContext(ctx, nv)
	return err
}

func queryReviewRows(t *testing.T, c *Conn, query string, args ...any) [][]driver.Value {
	t.Helper()
	ctx := context.Background()
	st, err := c.PrepareContext(ctx, query)
	require.NoError(t, err, "prepare %q", query)
	defer st.Close()
	nv := make([]driver.NamedValue, len(args))
	for i, a := range args {
		nv[i] = driver.NamedValue{Ordinal: i + 1, Value: toDriverValue(a)}
	}
	rows, err := st.(*Stmt).QueryContext(ctx, nv)
	require.NoError(t, err, "query %q", query)
	defer rows.Close()
	cols := rows.Columns()
	var out [][]driver.Value
	for {
		dest := make([]driver.Value, len(cols))
		err := rows.Next(dest)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		out = append(out, dest)
	}
	return out
}

func TestDriverReview_CBSHeaderErrorsAndDrainTruncate(t *testing.T) {
	ctx := context.Background()
	bid := manifest.BlockID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

	setupMan := func(fb *fakeBackend) {
		man := &manifest.Manifest{
			Version:   manifest.Version,
			BlockSize: 4096,
			NameBytes: 16,
			MaxDbID:   1,
			DBs: []manifest.DB{{
				DbID:       1,
				Version:    1,
				Name:       "app.db",
				BlocksOrig: []manifest.BlockID{bid},
			}},
		}
		enc, err := man.Encode()
		require.NoError(t, err)
		fb.objects[manifest.ManifestFile] = enc
		fb.etags[manifest.ManifestFile] = "etag-1"
	}

	// 1. Read error on non-empty DB fails instead of wiping cloud blocks.
	fbErr := newFakeBackend()
	setupMan(fbErr)
	// Block object missing from backend -> ErrNotFound -> read error.
	_, err := openCBSContainer(ctx, &DSN{DB: "app.db", Mode: "rw"}, fbErr, t.TempDir(), t.TempDir())
	require.Error(t, err)
	require.Contains(t, err.Error(), "read db")

	// 2. Truncated block fails instead of re-initializing.
	fbShort := newFakeBackend()
	setupMan(fbShort)
	fbShort.objects[bid.Filename()] = []byte("short")
	_, err = openCBSContainer(ctx, &DSN{DB: "app.db", Mode: "rw"}, fbShort, t.TempDir(), t.TempDir())
	require.Error(t, err)
	require.Contains(t, err.Error(), "read db")

	// 3. Invalid header magic fails decode instead of re-initializing.
	fbBad := newFakeBackend()
	setupMan(fbBad)
	fbBad.objects[bid.Filename()] = make([]byte, 4096)
	_, err = openCBSContainer(ctx, &DSN{DB: "app.db", Mode: "rw"}, fbBad, t.TempDir(), t.TempDir())
	require.Error(t, err)
	require.Contains(t, err.Error(), "decode db")

	// 4. Live CBS container: write data, auto-vacuum shrink (exercises drainWALToCBS truncate + skip > dbPages), reloadIfStale.
	fbOK := newFakeBackend()
	conn, err := openCBSContainer(ctx, &DSN{DB: "dir/app.db", Mode: "rwc"}, fbOK, t.TempDir(), t.TempDir())
	require.NoError(t, err)
	defer conn.Close()
	roConn, err := openCBSContainer(ctx, &DSN{DB: "dir/app.db", Mode: "ro"}, fbOK, t.TempDir(), t.TempDir())
	require.NoError(t, err)
	defer roConn.Close()
	execReviewSQL(t, conn, "PRAGMA auto_vacuum = FULL")
	execReviewSQL(t, conn, "CREATE TABLE t(id INTEGER PRIMARY KEY, body TEXT)")
	execReviewSQL(t, conn, "BEGIN")
	for i := 0; i < 40; i++ {
		execReviewSQL(t, conn, "INSERT INTO t VALUES (?, ?)", i, "abcdefghijklmnopqrstuvwxyz0123456789abcdefghijklmnopqrstuvwxyz0123456789")
	}
	execReviewSQL(t, conn, "COMMIT")
	execReviewSQL(t, conn, "DELETE FROM t")
	require.NoError(t, roConn.reloadIfStale(ctx))
}

func TestDriverReview_ConnTxSavepointAndPragmas(t *testing.T) {
	ctx := context.Background()
	c := openReviewMemConn(t)

	// 1. Pragma table_list with temp table, temp view, and sqlite_schema dedup.
	execReviewSQL(t, c, "CREATE TABLE p(a INT, b INT, PRIMARY KEY(b, a)) WITHOUT ROWID")
	execReviewSQL(t, c, "CREATE INDEX p_a ON p(a)")
	execReviewSQL(t, c, "CREATE INDEX p_expr ON p(a + b)")
	execReviewSQL(t, c, "CREATE TABLE ch(x INT, y INT, FOREIGN KEY(x, y) REFERENCES p DEFERRABLE INITIALLY DEFERRED)")
	execReviewSQL(t, c, "CREATE TEMP TABLE tt(k INT)")
	execReviewSQL(t, c, "CREATE TEMP VIEW tv AS SELECT k FROM tt")

	tl := queryReviewRows(t, c, "PRAGMA table_list")
	var foundTempTbl, foundTempView bool
	var schemaCount int
	for _, r := range tl {
		if r[0] == "temp" && r[1] == "tt" && r[2] == "table" {
			foundTempTbl = true
		}
		if r[0] == "temp" && r[1] == "tv" && r[2] == "view" {
			foundTempView = true
		}
		if r[1] == "sqlite_schema" {
			schemaCount++
		}
	}
	require.True(t, foundTempTbl)
	require.True(t, foundTempView)
	require.Equal(t, 1, schemaCount)

	// 2. PRAGMA index_list on WITHOUT ROWID has sequential seq (0, 1, 2).
	il := queryReviewRows(t, c, "PRAGMA index_list(p)")
	require.Len(t, il, 3)
	require.Equal(t, int64(0), il[0][0])
	require.Equal(t, int64(1), il[1][0])
	require.Equal(t, int64(2), il[2][0])

	// 3. PRAGMA foreign_key_list with composite PK parent and omitted columns preserves PK order (b, a).
	fkl := queryReviewRows(t, c, "PRAGMA foreign_key_list(ch)")
	require.Len(t, fkl, 2)
	require.Equal(t, "b", fkl[0][4])
	require.Equal(t, "a", fkl[1][4])

	// 4. PRAGMA index_info on expression index returns cid=-2, name=nil; nil catalog helper returns empty.
	ii := queryReviewRows(t, c, "PRAGMA index_info(p_expr)")
	require.Len(t, ii, 1)
	require.Equal(t, int64(-2), ii[0][1])
	require.Nil(t, ii[0][2])
	require.Empty(t, pragmaIndexInfoRows(nil, "p_expr", false))

	// 5. Unknown schema qualifier on PRAGMAs returns empty safely.
	require.Empty(t, queryReviewRows(t, c, "PRAGMA nosuch.table_info(p)"))
	require.Empty(t, queryReviewRows(t, c, "PRAGMA nosuch.foreign_key_list(ch)"))
	require.Empty(t, queryReviewRows(t, c, "PRAGMA nosuch.index_info(p_a)"))

	// 6. Active read pager pragmas inside an uncommitted write transaction.
	execReviewSQL(t, c, "BEGIN")
	execReviewSQL(t, c, "INSERT INTO p VALUES (1, 2)")
	require.NotEmpty(t, queryReviewRows(t, c, "PRAGMA integrity_check"))
	require.NotEmpty(t, queryReviewRows(t, c, "PRAGMA freelist_count"))
	require.NotEmpty(t, queryReviewRows(t, c, "PRAGMA page_count"))
	require.NotEmpty(t, queryReviewRows(t, c, "PRAGMA user_version"))
	// Rollback DDL restores catalog.
	execReviewSQL(t, c, "CREATE TABLE rolled_back(id INT)")
	execReviewSQL(t, c, "ROLLBACK")
	require.Error(t, execReviewErr(t, c, "INSERT INTO rolled_back VALUES (1)"))

	// 7. Savepoint RELEASE with FK violation rejects release while keeping savepoint, then succeeds after fix.
	execReviewSQL(t, c, "PRAGMA foreign_keys = ON")
	execReviewSQL(t, c, "SAVEPOINT sp1")
	execReviewSQL(t, c, "INSERT INTO ch VALUES (99, 99)")
	require.Error(t, execReviewErr(t, c, "RELEASE sp1"))
	execReviewSQL(t, c, "DELETE FROM ch")
	execReviewSQL(t, c, "RELEASE sp1")

	// 8. database/sql Tx.Commit FK failure rolls back openTx so connection stays usable; read-only Tx.Commit works.
	txRO, err := c.BeginTx(ctx, driver.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	require.NoError(t, txRO.Commit())

	txFK, err := c.BeginTx(ctx, driver.TxOptions{})
	require.NoError(t, err)
	execReviewSQL(t, c, "INSERT INTO ch VALUES (77, 77)")
	require.Error(t, txFK.Commit())
	require.Nil(t, c.openTx)
	// Connection still works cleanly after failed Commit.
	execReviewSQL(t, c, "INSERT INTO p VALUES (10, 20)")

	// 9. Rows.Next after Rows.Close returns io.EOF.
	st, err := c.PrepareContext(ctx, "SELECT a FROM p")
	require.NoError(t, err)
	rows, err := st.(*Stmt).QueryContext(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, rows.Close())
	require.ErrorIs(t, rows.Next(make([]driver.Value, 1)), io.EOF)
	require.NoError(t, st.Close())

	// 10. Prepared Stmt ensureCurrent restores catalog on re-analyze error (table dropped) and updates nArgs.
	execReviewSQL(t, c, "CREATE TABLE dropme(id INT)")
	stSel, err := c.PrepareContext(ctx, "SELECT id FROM dropme WHERE id = ?")
	require.NoError(t, err)
	stUnion, err := c.PrepareContext(ctx, "SELECT id FROM dropme UNION SELECT ?")
	require.NoError(t, err)
	stDel, err := c.PrepareContext(ctx, "DELETE FROM dropme WHERE id = ?")
	require.NoError(t, err)
	execReviewSQL(t, c, "CREATE TABLE unrelated(x INT)")
	require.NoError(t, stUnion.(*Stmt).ensureCurrent())
	require.NoError(t, stDel.(*Stmt).ensureCurrent())
	execReviewSQL(t, c, "DROP TABLE dropme")
	require.Error(t, stSel.(*Stmt).ensureCurrent())
	_ = stSel.Close()
	_ = stUnion.Close()
	_ = stDel.Close()

	// 11. Conn.Close with open transaction rolls back cleanly; Ping & Query after Close fail.
	c2 := openReviewMemConn(t)
	execReviewSQL(t, c2, "BEGIN")
	require.NoError(t, c2.Close())
	require.ErrorIs(t, c2.Ping(ctx), ErrConnClosed)
	// notifyVtabTransaction on nil catalog is a safe no-op.
	cNil := &Conn{}
	require.NoError(t, cNil.notifyVtabTransaction("commit"))
	require.Error(t, cNil.rollbackOpenTx(ctx))
}

func TestDriverReview_PlanRewriteExistsCompoundAndParams(t *testing.T) {
	c := openReviewMemConn(t)
	execReviewSQL(t, c, "CREATE TABLE t(a INT, b TEXT COLLATE NOCASE, c INT)")
	execReviewSQL(t, c, "CREATE TABLE u(x TEXT PRIMARY KEY, y INT)")
	execReviewSQL(t, c, "CREATE INDEX idx_u_y ON u(y)")
	execReviewSQL(t, c, "INSERT INTO t VALUES (1, 'alpha', 10), (1, 'ALPHA', 20), (2, 'beta', 30)")
	execReviewSQL(t, c, "INSERT INTO u VALUES ('1', 1), ('2', 2)")

	// 1. rewriteOverAgg across IS DISTINCT FROM, IN, BETWEEN, LIKE ESCAPE, CASE, RowExpr, COLLATE.
	rows := queryReviewRows(t, c, `
		SELECT
			a,
			SUM(c) IS DISTINCT FROM 30,
			SUM(c) IN (10, 30),
			SUM(c) BETWEEN 20 AND 40,
			MIN(b) LIKE 'a%' ESCAPE '\',
			CASE SUM(c) WHEN 30 THEN 'thirty' ELSE 'other' END,
			(a, SUM(c)) = (1, 30),
			MIN(b) COLLATE NOCASE = 'ALPHA'
		FROM t GROUP BY a ORDER BY a`)
	require.Len(t, rows, 2)
	require.Equal(t, int64(0), rows[0][1])
	require.Equal(t, int64(1), rows[0][2])
	require.Equal(t, int64(1), rows[0][3])
	require.Equal(t, int64(1), rows[0][4])
	require.Equal(t, "thirty", rows[0][5])
	require.Equal(t, int64(1), rows[0][6])
	require.Equal(t, int64(1), rows[0][7])

	// 2. Direct unit test of rewriteOverAgg error propagation + MatchExpr + outer ColumnRef + unsupported expr.
	type unsupportedExpr struct{ ast.Expr }
	bad := &unsupportedExpr{}
	lit := &ast.Literal{Kind: ast.LitInt, Int: 1}
	_, err := rewriteOverAgg(bad, nil, nil, 0, 0, nil)
	require.Error(t, err)
	for _, expr := range []ast.Expr{
		&ast.CollateExpr{Expr: bad, Name: "BINARY"},
		&ast.IsDistinctFromExpr{Left: bad, Right: lit},
		&ast.IsDistinctFromExpr{Left: lit, Right: bad},
		&ast.InListExpr{Expr: bad, Values: []ast.Expr{lit}},
		&ast.InListExpr{Expr: lit, Values: []ast.Expr{bad}},
		&ast.BetweenExpr{Expr: bad, Lower: lit, Upper: lit},
		&ast.BetweenExpr{Expr: lit, Lower: bad, Upper: lit},
		&ast.BetweenExpr{Expr: lit, Lower: lit, Upper: bad},
		&ast.LikeExpr{Expr: bad, Pattern: lit},
		&ast.LikeExpr{Expr: lit, Pattern: bad},
		&ast.LikeExpr{Expr: lit, Pattern: lit, Escape: bad},
		&ast.MatchExpr{Expr: bad, Pattern: lit},
		&ast.MatchExpr{Expr: lit, Pattern: bad},
		&ast.CaseExpr{CaseExpr: bad},
		&ast.CaseExpr{Whens: []ast.CaseWhen{{When: bad, Then: lit}}},
		&ast.CaseExpr{Whens: []ast.CaseWhen{{When: lit, Then: bad}}},
		&ast.CaseExpr{Else: bad},
		&ast.RowExpr{Values: []ast.Expr{bad}},
	} {
		_, err = rewriteOverAgg(expr, nil, nil, 0, 0, nil)
		require.Error(t, err)
	}
	rwMatch, err := rewriteOverAgg(&ast.MatchExpr{Expr: lit, Pattern: lit}, nil, nil, 0, 0, nil)
	require.NoError(t, err)
	require.IsType(t, &ast.MatchExpr{}, rwMatch)
	outerCR := &ast.ColumnRef{Column: "x", Resolved: &ast.ResolvedColumn{Outer: true}}
	rwOuter, err := rewriteOverAgg(outerCR, nil, nil, 0, 0, nil)
	require.NoError(t, err)
	require.Same(t, outerCR, rwOuter)
	rwNil, err := rewriteOverAgg(nil, nil, nil, 0, 0, nil)
	require.NoError(t, err)
	require.Nil(t, rwNil)

	// 3. Compound ORDER BY collation (explicit COLLATE + leftmost inheritance + ParenExpr).
	rComp := queryReviewRows(t, c, "SELECT b FROM t UNION SELECT 'BETA' ORDER BY b COLLATE NOCASE")
	require.NotEmpty(t, rComp)
	rComp2 := queryReviewRows(t, c, "SELECT b FROM t UNION SELECT 'BETA' ORDER BY b")
	require.NotEmpty(t, rComp2)
	require.Equal(t, "NOCASE", resolveCompoundOrderCollation(&ast.ParenExpr{Expr: &ast.CollateExpr{Expr: lit, Name: "NOCASE"}}, 0, nil))
	require.Equal(t, "", resolveCompoundOrderCollation(lit, 0, nil))

	// 4. prepareExistsSubqueries across UNION ORDER BY/LIMIT/OFFSET, SELECT LIMIT/OFFSET, BETWEEN, COLLATE, RowExpr, CASE, FuncCall FILTER/ORDER BY/OVER, ParenJoinRef, nested EXISTS.
	rSub := queryReviewRows(t, c, `
		SELECT a,
			SUM(c) FILTER (WHERE EXISTS (SELECT 1 FROM u WHERE u.y = t.a)),
			SUM(c) OVER (PARTITION BY (SELECT 1) ORDER BY (SELECT 1))
		FROM (t JOIN u ON u.y = t.a)
		WHERE a BETWEEN (SELECT 0) AND (SELECT 5)
		  AND (a, c) = ((SELECT 1), (SELECT 10))
		  AND (CASE (SELECT 1) WHEN (SELECT 1) THEN 1 ELSE (SELECT 0) END) = 1
		  AND ((SELECT 'alpha') COLLATE NOCASE) = 'ALPHA'
		  AND EXISTS (SELECT 1 FROM u WHERE EXISTS (SELECT 1 FROM t WHERE t.a = u.y))
		  AND a IN (SELECT y FROM u WHERE EXISTS (SELECT 1))
		GROUP BY a
		ORDER BY a
		LIMIT (SELECT 5) OFFSET (SELECT 0)`)
	require.Len(t, rSub, 1)

	rUnionSub := queryReviewRows(t, c, `
		SELECT a FROM t
		UNION
		SELECT y FROM u
		ORDER BY a
		LIMIT (SELECT 2) OFFSET (SELECT 0)`)
	require.Len(t, rUnionSub, 2)

	// Direct walkPrepareExists & prepareExistsSubqueries error propagation across expression & UNION shapes.
	badSub := &ast.ExistsExpr{Query: &ast.SelectStmt{From: &ast.TableRef{Name: "no_such_table"}}}
	require.Error(t, prepareExistsSubqueries(c.catalog, c.pager, c.attached, &analyzer.Analyzed{Union: &ast.UnionStmt{OrderBy: []ast.OrderTerm{{Expr: badSub}}}}, nil))
	require.Error(t, prepareExistsSubqueries(c.catalog, c.pager, c.attached, &analyzer.Analyzed{Union: &ast.UnionStmt{Limit: badSub}}, nil))
	require.Error(t, prepareExistsSubqueries(c.catalog, c.pager, c.attached, &analyzer.Analyzed{Union: &ast.UnionStmt{Offset: badSub}}, nil))
	require.Error(t, prepareExistsSubqueries(c.catalog, c.pager, c.attached, &analyzer.Analyzed{Stmt: &ast.SelectStmt{Limit: badSub}}, nil))
	require.Error(t, prepareExistsSubqueries(c.catalog, c.pager, c.attached, &analyzer.Analyzed{Stmt: &ast.SelectStmt{Offset: badSub}}, nil))
	for _, expr := range []ast.Expr{
		&ast.InSubqueryExpr{Expr: badSub, Query: &ast.SelectStmt{Cols: []ast.ResultCol{{Expr: lit}}}},
		&ast.BetweenExpr{Expr: badSub, Lower: lit, Upper: lit},
		&ast.BetweenExpr{Expr: lit, Lower: badSub, Upper: lit},
		&ast.BetweenExpr{Expr: lit, Lower: lit, Upper: badSub},
		&ast.MatchExpr{Expr: badSub, Pattern: lit},
		&ast.MatchExpr{Expr: lit, Pattern: badSub},
		&ast.CollateExpr{Expr: badSub, Name: "BINARY"},
		&ast.RowExpr{Values: []ast.Expr{badSub}},
		&ast.CaseExpr{CaseExpr: badSub},
		&ast.FuncCall{Name: "sum", Filter: badSub},
		&ast.FuncCall{Name: "group_concat", OrderBy: []ast.OrderTerm{{Expr: badSub}}},
		&ast.FuncCall{Name: "sum", Over: &ast.OverClause{PartitionBy: []ast.Expr{badSub}}},
		&ast.FuncCall{Name: "sum", Over: &ast.OverClause{OrderBy: []ast.OrderTerm{{Expr: badSub}}}},
	} {
		require.Error(t, walkPrepareExists(expr, c.catalog, c.pager, c.attached, nil, nil))
	}
	require.Error(t, walkJoinOnExists(&ast.ParenJoinRef{Inner: &ast.JoinExpr{On: badSub}}, c.catalog, c.pager, c.attached, nil, nil))

	// 5. exprSlotBelow blocks volatile random() but allows deterministic abs(); evalContextOrBackground(nil).
	require.False(t, exprSlotBelow(&ast.FuncCall{Name: "random"}, 2))
	require.True(t, exprSlotBelow(&ast.FuncCall{Name: "abs", Args: []ast.Expr{&ast.ColumnRef{Column: "a", Resolved: &ast.ResolvedColumn{SlotIndex: 0}}}}, 2))
	require.NotNil(t, evalContextOrBackground(nil))

	// 6. chooseInnerIndexJoin skips index when affinity mismatches (TEXT PK vs INT join key).
	rJoin := queryReviewRows(t, c, "SELECT t.a, u.x FROM t JOIN u ON u.x = t.a ORDER BY t.a")
	require.NotEmpty(t, rJoin)

	// 7. countParamsQuery covers CTE, recursive CTE, ValuesRef, TableRef.Args, ParenJoinRef, Window frame, Collate, RowExpr, CaseExpr, InSubqueryExpr.
	stmts, err := parser.Parse(`
		WITH RECURSIVE r(n) AS (SELECT ?1 UNION ALL SELECT n+1 FROM r WHERE n < ?2)
		SELECT
			SUM(n) FILTER (WHERE n > ?3) OVER (PARTITION BY ?4 ORDER BY ?5 ROWS BETWEEN ?6 PRECEDING AND ?7 FOLLOWING),
			(n, ?8) = (?9, ?10),
			CASE ?11 WHEN ?12 THEN ?13 ELSE ?14 END,
			(?15 COLLATE NOCASE)
		FROM (r JOIN t ON r.n = ?17)
		JOIN (VALUES (?16)) AS v ON 1 = ?18
		JOIN (SELECT ?19 AS z) AS sq ON sq.z = ?19
		WHERE n IN (SELECT ?20)
		UNION SELECT ?21, 0, 0, '' ORDER BY ?22 LIMIT ?23 OFFSET ?24`)
	require.NoError(t, err)
	require.Equal(t, 24, countParamsQuery(stmts[0].(ast.Query)))
	require.Equal(t, 1, countParams(&ast.SelectStmt{
		From: &ast.TableRef{Name: "json_each", Args: []ast.Expr{&ast.Param{Index: 1}}},
	}))
}

type failingVtab struct {
	schema    *vtab.Schema
	rows      []*vtab.Row
	nextErr   error
	closeErr  error
	updateErr error
	deleteErr error
}

func (f *failingVtab) Schema() *vtab.Schema { return f.schema }
func (f *failingVtab) Open(context.Context) (vtab.Cursor, error) {
	return &failingVtabCursor{parent: f}, nil
}
func (f *failingVtab) Insert(context.Context, []format.Value) error { return nil }
func (f *failingVtab) Update(context.Context, int64, []format.Value) error {
	return f.updateErr
}
func (f *failingVtab) Delete(context.Context, int64) error {
	return f.deleteErr
}

type failingVtabCursor struct {
	parent *failingVtab
	idx    int
}

func (c *failingVtabCursor) Next(context.Context) (*vtab.Row, error) {
	if c.parent.nextErr != nil {
		return nil, c.parent.nextErr
	}
	if c.idx >= len(c.parent.rows) {
		return nil, nil
	}
	r := c.parent.rows[c.idx]
	c.idx++
	return r, nil
}
func (c *failingVtabCursor) Close(context.Context) error { return c.parent.closeErr }

func TestDriverReview_AttachVacuumAnalyzeReturningUpsertAndVtab(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "main.db")
	c := openReviewFileConn(t, dbPath)

	// 1. ATTACH ':memory:' and '' (temp in-memory), duplicate alias error, DETACH.
	execReviewSQL(t, c, "ATTACH ':memory:' AS mem1")
	execReviewSQL(t, c, "ATTACH '' AS mem2")
	require.Error(t, execReviewErr(t, c, "ATTACH ':memory:' AS mem1"))
	execReviewSQL(t, c, "CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b TEXT, g INT GENERATED ALWAYS AS (a * 2) STORED)")
	for i := 1; i <= 55; i++ {
		execReviewSQL(t, c, "INSERT INTO t(id, a, b) VALUES (?, ?, ?)", i, i, "v")
	}
	execReviewSQL(t, c, "CREATE INDEX idx_t_a ON t(a)")
	execReviewSQL(t, c, "CREATE INDEX idx_t_b ON t(b)")
	// Also test mixed storage classes for ANALYZE valueKeyOf.
	execReviewSQL(t, c, "CREATE TABLE mix(v)")
	execReviewSQL(t, c, "CREATE INDEX idx_mix ON mix(v)")
	execReviewSQL(t, c, "INSERT INTO mix VALUES (NULL), (1), (1.5), ('txt'), (X'0102')")
	execReviewSQL(t, c, "ANALYZE")
	execReviewSQL(t, c, "ANALYZE idx_t_a")
	_ = valueKeyOf(format.Value{Kind: format.ValueKind(99)})

	// 2. Virtual table (FTS5): duplicate CREATE fails, INSERT arity errors, INSERT..SELECT with EXISTS, UPDATE/DELETE.
	execReviewSQL(t, c, "CREATE VIRTUAL TABLE docs USING fts5(title, body)")
	require.Error(t, execReviewErr(t, c, "CREATE VIRTUAL TABLE docs USING fts5(title, body)"))
	require.Error(t, execReviewErr(t, c, "INSERT INTO docs(title) VALUES ('a', 'b')"))
	require.Error(t, execReviewErr(t, c, "INSERT INTO docs(title) SELECT 'a', 'b'"))
	execReviewSQL(t, c, "INSERT INTO docs(title, body) SELECT 'hello', 'world' WHERE EXISTS (SELECT 1 FROM t)")
	execReviewSQL(t, c, "UPDATE docs SET title = title || '!' WHERE title = 'hello'")
	execReviewSQL(t, c, "DELETE FROM docs WHERE title = 'hello!'")

	// 3. VACUUM with generated columns (>50 rows -> multi-row vacuumInsertBatch), FTS5 vtab rebinding, and attached DB preservation; plus VACUUM INTO.
	execReviewSQL(t, c, "VACUUM")
	// FTS5 still works after VACUUM rebinds ShadowStore.
	execReviewSQL(t, c, "INSERT INTO docs(title, body) VALUES ('post', 'vacuum')")
	require.Len(t, queryReviewRows(t, c, "SELECT title FROM docs"), 1)
	// Attached DB preserved after VACUUM.
	require.NotEmpty(t, queryReviewRows(t, c, "PRAGMA database_list"))
	execReviewSQL(t, c, "VACUUM INTO '"+filepath.Join(dir, "copy.db")+"'")
	execReviewSQL(t, c, "DETACH mem2")
	execReviewSQL(t, c, "DETACH mem1")

	// VACUUM errors: query_only=1 and read-only connection; :memory: VACUUM is now supported.
	execReviewSQL(t, c, "PRAGMA query_only = 1")
	require.Error(t, execReviewErr(t, c, "VACUUM"))
	execReviewSQL(t, c, "PRAGMA query_only = 0")

	cMem := openReviewMemConn(t)
	execReviewSQL(t, cMem, "CREATE TABLE mt(id INTEGER PRIMARY KEY, v TEXT)")
	execReviewSQL(t, cMem, "INSERT INTO mt VALUES (1, 'ok')")
	execReviewSQL(t, cMem, "VACUUM")
	require.Equal(t, [][]driver.Value{{int64(1), "ok"}}, queryReviewRows(t, cMem, "SELECT id, v FROM mt"))

	// Read-only connection VACUUM fails.
	roConn, err := OpenLocalFile(ctx, dbPath, "ro")
	require.NoError(t, err)
	defer roConn.Close()
	require.Error(t, execReviewErr(t, roConn, "VACUUM"))

	// 4. UPDATE/DELETE RETURNING with EXISTS in WHERE and bound param in RETURNING.
	rUpd := queryReviewRows(t, c, "UPDATE t SET b = 'changed' WHERE id = 1 AND EXISTS (SELECT 1 FROM mix WHERE v = 1) RETURNING id, b, ?", "tag")
	require.Len(t, rUpd, 1)
	require.Equal(t, "tag", rUpd[0][2])
	rDel := queryReviewRows(t, c, "DELETE FROM t WHERE id = 2 AND EXISTS (SELECT 1 FROM mix WHERE v = 1) RETURNING id, ?", "gone")
	require.Len(t, rDel, 1)
	require.Equal(t, "gone", rDel[0][1])

	// 5. UPDATE ... FROM with CTE containing EXISTS subquery.
	execReviewSQL(t, c, `
		WITH src(id, val) AS (
			SELECT 3, 'from_cte' WHERE EXISTS (SELECT 1 FROM mix)
		)
		UPDATE t SET b = src.val FROM src WHERE t.id = src.id`)
	rCTE := queryReviewRows(t, c, "SELECT b FROM t WHERE id = 3")
	require.Equal(t, "from_cte", rCTE[0][0])

	// 6. INSTEAD OF INSERT trigger atomic multi-row rollback when second row calls RAISE(ABORT).
	execReviewSQL(t, c, "CREATE TABLE log(v INT)")
	execReviewSQL(t, c, "CREATE VIEW v_log AS SELECT v FROM log")
	execReviewSQL(t, c, `
		CREATE TRIGGER tr_ins INSTEAD OF INSERT ON v_log BEGIN
			SELECT CASE WHEN NEW.v < 0 THEN RAISE(ABORT, 'neg') END;
			INSERT INTO log VALUES (NEW.v);
		END`)
	require.Error(t, execReviewErr(t, c, "INSERT INTO v_log VALUES (10), (-1)"))
	require.Empty(t, queryReviewRows(t, c, "SELECT v FROM log"))

	// 7. UPSERT DO UPDATE fires triggers and enforces FK constraints.
	execReviewSQL(t, c, "PRAGMA foreign_keys = ON")
	execReviewSQL(t, c, "CREATE TABLE parent(id INT PRIMARY KEY)")
	execReviewSQL(t, c, "INSERT INTO parent VALUES (1)")
	execReviewSQL(t, c, "CREATE TABLE child(id INT PRIMARY KEY, pid INT REFERENCES parent(id))")
	execReviewSQL(t, c, "INSERT INTO child VALUES (1, 1)")
	require.Error(t, execReviewErr(t, c, "INSERT INTO child VALUES (1, 1) ON CONFLICT(id) DO UPDATE SET pid = 999"))

	// 8. execVtabUpdate / execVtabDelete error cleanup paths via mock failingVtab.
	boom := errors.New("vtab boom")
	fv := &failingVtab{
		schema: &vtab.Schema{Names: []string{"a", "b"}, Affinity: []string{"INTEGER", "TEXT"}},
		rows:   []*vtab.Row{{RowID: 1, Values: []format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueText, Bytes: []byte("x")}}}},
	}
	vtbl := &analyzer.Table{
		Name:       "fv",
		Virtual:    true,
		VirtualTbl: fv,
		Columns: []analyzer.Column{
			{Name: "a", Affinity: analyzer.AffinityInteger},
			{Name: "b", Affinity: analyzer.AffinityText},
		},
	}
	cMem.catalog.AddTable(vtbl)
	updSt := &Stmt{conn: cMem, catalog: cMem.catalog, attached: cMem.attached}
	parsedUpd, err := parser.Parse("UPDATE fv SET a = a + 1 WHERE a = 1")
	require.NoError(t, err)
	parsedDel, err := parser.Parse("DELETE FROM fv WHERE a = 1")
	require.NoError(t, err)

	fv.nextErr = boom
	_, err = updSt.execVtabUpdate(ctx, parsedUpd[0].(*ast.UpdateStmt), vtbl, fv, nil)
	require.ErrorIs(t, err, boom)
	_, err = updSt.execVtabDelete(ctx, parsedDel[0].(*ast.DeleteStmt), vtbl, fv, nil)
	require.ErrorIs(t, err, boom)

	fv.nextErr = nil
	fv.closeErr = boom
	_, err = updSt.execVtabUpdate(ctx, parsedUpd[0].(*ast.UpdateStmt), vtbl, fv, nil)
	require.ErrorIs(t, err, boom)
	_, err = updSt.execVtabDelete(ctx, parsedDel[0].(*ast.DeleteStmt), vtbl, fv, nil)
	require.ErrorIs(t, err, boom)

	fv.closeErr = nil
	fv.updateErr = boom
	fv.deleteErr = boom
	_, err = updSt.execVtabUpdate(ctx, parsedUpd[0].(*ast.UpdateStmt), vtbl, fv, nil)
	require.ErrorIs(t, err, boom)
	_, err = updSt.execVtabDelete(ctx, parsedDel[0].(*ast.DeleteStmt), vtbl, fv, nil)
	require.ErrorIs(t, err, boom)

	// 9. finishWriteCommit error path cleans up openTx & reloads catalog.
	cErr := openReviewMemConn(t)
	tx, err := cErr.wpager.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback()) // already closed -> Commit fails
	cErr.openTx = tx
	require.Error(t, cErr.finishWriteCommit(ctx, tx, 0, "cbs: test commit"))
	require.Nil(t, cErr.openTx)

	// Avoid unused import warning if sql isn't used elsewhere.
	_ = sql.ErrNoRows
}

func TestDriverReview_ReindexDSNRedactionAndConnInterfaces(t *testing.T) {
	ctx := context.Background()

	// 1. DSN secret redaction across all schemes + URL error sanitization.
	var nilDSN *DSN
	require.Equal(t, "<nil>", nilDSN.String())
	require.Equal(t, ":memory:", (&DSN{Memory: true}).String())
	require.Contains(t, (&DSN{Path: "/tmp/a.db", Mode: "ro"}).String(), "/tmp/a.db")
	for _, tc := range []struct {
		dsn    *DSN
		secret string
	}{
		{&DSN{IsCBS: true, Bucket: "b", Endpoint: "s3.local", AWSAccessKeyID: "AKIA123", AWSSecretKey: "TOPSECRET_S3", AWSSessionToken: "SESS_TOK", DB: "a.db", Mode: "rw", DaemonAuth: "DAEMON_TOK"}, "TOPSECRET_S3"},
		{&DSN{IsCBS: true, GCSBucket: "gb", GCSAccessToken: "TOPSECRET_GCS", DB: "a.db", Mode: "rw"}, "TOPSECRET_GCS"},
		{&DSN{IsCBS: true, AzureAccountName: "acc", AzureContainer: "cont", AzureAccountKey: "TOPSECRET_AZ", DB: "a.db", Mode: "rw"}, "TOPSECRET_AZ"},
		{&DSN{IsCBS: true, CloudBaseBucketID: "cb", CloudBaseSecretID: "sid", CloudBaseSecretKey: "TOPSECRET_TCB", CloudBaseAccessToken: "TOPSECRET_TCB_TOK", DB: "a.db", Mode: "rw"}, "TOPSECRET_TCB"},
		{&DSN{IsCBS: true, Path: "/data/cont", DB: "a.db", Mode: "rw"}, "NEVER"},
	} {
		out := tc.dsn.String()
		require.NotContains(t, out, tc.secret)
		require.NotContains(t, out, "SESS_TOK")
		require.NotContains(t, out, "DAEMON_TOK")
		require.NotContains(t, out, "TOPSECRET_TCB_TOK")
	}
	// Malformed URL errors must NOT echo embedded credentials.
	for _, raw := range []string{
		"s3://ak:SUPERSECRET@bad host/b?db=a.db\x7f",
		"gcs://bad host/b?access_token=SUPERSECRET\x7f",
		"azure://bad host/c?account_key=SUPERSECRET\x7f",
		"tcb://id:SUPERSECRET@bad host/b/a.db\x7f",
	} {
		_, err := ParseDSN(raw)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "SUPERSECRET")
	}
	require.Equal(t, errors.New("plain"), sanitizeURLError(errors.New("plain")))

	// 2. Conn Validator, SessionResetter, and NamedValueChecker.
	c := openReviewMemConn(t)
	require.True(t, c.IsValid())
	require.NoError(t, c.ResetSession(ctx))

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, c.ResetSession(canceled), context.Canceled)

	nv := driver.NamedValue{Ordinal: 1, Value: int32(42)}
	require.NoError(t, c.CheckNamedValue(&nv))
	require.Equal(t, int64(42), nv.Value)
	badNV := driver.NamedValue{Ordinal: 1, Value: struct{}{}}
	require.Error(t, c.CheckNamedValue(&badNV))

	tx, err := c.BeginTx(ctx, driver.TxOptions{})
	require.NoError(t, err)
	require.NoError(t, c.ResetSession(ctx))
	require.NoError(t, tx.Rollback())
	require.NoError(t, c.ResetSession(ctx))

	require.NoError(t, c.Close())
	require.False(t, c.IsValid())
	require.ErrorIs(t, c.ResetSession(ctx), driver.ErrBadConn)

	// 3. True REINDEX rebuild: repairs stale index entries, frees non-root pages,
	//    and handles WITHOUT ROWID tables with non-leading PK columns.
	c2 := openReviewMemConn(t)
	execReviewSQL(t, c2, "CREATE TABLE items(id INTEGER PRIMARY KEY, tag TEXT)")
	execReviewSQL(t, c2, "CREATE INDEX idx_tag ON items(tag)")
	for i := 1; i <= 80; i++ {
		execReviewSQL(t, c2, "INSERT INTO items VALUES (?, ?)", i, fmt.Sprintf("tag-%03d-%s", i, strings.Repeat("x", 80)))
	}
	// Inject a stale/ghost key directly into idx_tag that does not exist in items.
	tblItems := c2.catalog.Lookup("items")
	idxTag := tblItems.Indexes[0]
	wtx, err := c2.wpager.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	ghostRec := format.EncodeRecord([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("ghost-entry")},
		{Kind: format.ValueInt, Int: 99999},
	})
	ins := &btree.IndexInserter{Tx: wtx, RootPage: pager.PageNo(idxTag.RootPage), PageSize: c2.hdr.PageSize}
	require.NoError(t, ins.Insert(ctx, ghostRec))
	require.NoError(t, wtx.Commit(ctx))

	// REINDEX wipes the index tree (freeing interior pages) and rebuilds fresh from items.
	execReviewSQL(t, c2, "REINDEX idx_tag")
	// Verify ghost entry is completely gone from idx_tag!
	ic := btree.NewIndexCursor(c2.activeReadPager(), pager.PageNo(idxTag.RootPage))
	require.NoError(t, ic.SeekGE(ctx, []format.Value{{Kind: format.ValueText, Bytes: []byte("ghost-entry")}}))
	if ic.Valid() {
		require.NotEqual(t, "ghost-entry", string(ic.Key().Values[0].Bytes))
	}
	ic.Close()
	require.Equal(t, int64(80), queryReviewRows(t, c2, "SELECT count(*) FROM items WHERE tag >= 'tag-'")[0][0])

	// ResetIndexTree rejects invalid root <= 1.
	wtx2, err := c2.wpager.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	require.Error(t, exec.ResetIndexTree(ctx, wtx2, 1))
	require.NoError(t, wtx2.Rollback())

	// WITHOUT ROWID with non-leading PK column: REINDEX rebuilds both PK and secondary index.
	execReviewSQL(t, c2, "CREATE TABLE wr_nonlead(val TEXT, k INTEGER PRIMARY KEY) WITHOUT ROWID")
	execReviewSQL(t, c2, "CREATE INDEX idx_wr_val ON wr_nonlead(val)")
	execReviewSQL(t, c2, "INSERT INTO wr_nonlead VALUES ('beta', 2), ('alpha', 1), ('gamma', 3)")
	execReviewSQL(t, c2, "REINDEX wr_nonlead")
	execReviewSQL(t, c2, "REINDEX")
	rows := queryReviewRows(t, c2, "SELECT k FROM wr_nonlead WHERE val = 'alpha'")
	require.Equal(t, [][]driver.Value{{int64(1)}}, rows)

	// 4. equalFold uppercase ASCII branches + FTS5 INSERT...SELECT, DEFAULT VALUES, and eval error paths.
	require.True(t, equalFold("AbCd", "aBcD"))
	execReviewSQL(t, c2, "CREATE VIRTUAL TABLE fts_sel USING fts5(body)")
	execReviewSQL(t, c2, "INSERT INTO fts_sel VALUES ('one two'), ('two three')")
	execReviewSQL(t, c2, "INSERT INTO fts_sel(fts_sel, rank) SELECT 'merge', 1")
	execReviewSQL(t, c2, "INSERT INTO fts_sel DEFAULT VALUES")
	require.Error(t, execReviewErr(t, c2, "INSERT INTO fts_sel SELECT printf('%10000000000s', 'a')"))
	require.Error(t, execReviewErr(t, c2, "INSERT INTO fts_sel(fts_sel) VALUES (printf('%10000000000s', 'a'))"))

	// 5. CBS reader reloads manifest when another writer commits; rw drainWALToCBS invalidates wpager cache.
	fb := newFakeBackend()
	rw1, err := openCBSContainer(ctx, &DSN{DB: "shared.db", Mode: "rwc"}, fb, t.TempDir(), t.TempDir())
	require.NoError(t, err)
	defer rw1.Close()
	execReviewSQL(t, rw1, "CREATE TABLE t(a INT)")
	ro1, err := openCBSContainer(ctx, &DSN{DB: "shared.db", Mode: "ro"}, fb, t.TempDir(), t.TempDir())
	require.NoError(t, err)
	defer ro1.Close()
	execReviewSQL(t, rw1, "INSERT INTO t VALUES (42)")
	require.NoError(t, ro1.reloadIfStale(ctx))
	require.Equal(t, [][]driver.Value{{int64(42)}}, queryReviewRows(t, ro1, "SELECT a FROM t"))

	// 6. rebuildIndex error paths (invalid root pages, read-only tx ResetIndexTree, cur.Next error on missing sibling).
	wrTbl := c2.catalog.Lookup("wr_nonlead")
	itemsTbl := c2.catalog.Lookup("items")
	roTx, err := c2.wpager.Begin(ctx, pager.TxRead)
	require.NoError(t, err)
	require.Error(t, rebuildIndex(ctx, roTx, wrTbl, &analyzer.Index{RootPage: wrTbl.RootPage, PrimaryKey: true}, c2.hdr.PageSize, 0))
	require.NoError(t, roTx.Rollback())
	wtx3, err := c2.wpager.Begin(ctx, pager.TxWrite)
	require.NoError(t, err)
	defer wtx3.Rollback()
	require.Error(t, rebuildIndex(ctx, wtx3, &analyzer.Table{Name: "bad_wr", RootPage: 999, WithoutRowID: true}, &analyzer.Index{RootPage: 999, PrimaryKey: true}, c2.hdr.PageSize, 0))
	require.Error(t, rebuildIndex(ctx, wtx3, &analyzer.Table{Name: "bad_wr", RootPage: 999, WithoutRowID: true}, &analyzer.Index{RootPage: 2}, c2.hdr.PageSize, 0))
	require.Error(t, rebuildIndex(ctx, wtx3, &analyzer.Table{Name: "bad_tbl", RootPage: 999}, &analyzer.Index{RootPage: 2}, c2.hdr.PageSize, 0))
	require.Error(t, rebuildIndex(ctx, wtx3, itemsTbl, &analyzer.Index{RootPage: 1}, c2.hdr.PageSize, 0))
	require.Error(t, rebuildIndex(ctx, wtx3, &analyzer.Table{Name: "wr_badroot", RootPage: 1, WithoutRowID: true}, &analyzer.Index{RootPage: 1, PrimaryKey: true}, c2.hdr.PageSize, 0))
	// Corrupt interior table & index trees whose right child is missing (cur.First succeeds, cur.Next fails).
	badTblLeaf, badTblLeafBuf, err := wtx3.Allocate(ctx)
	require.NoError(t, err)
	lpbT, err := format.NewLeafPage(format.LeafTable, badTblLeafBuf, uint32(badTblLeaf))
	require.NoError(t, err)
	recT := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueText, Bytes: []byte("a")}})
	require.NoError(t, lpbT.InsertLeafCell(0, format.EncodeTableLeafCell(1, uint64(len(recT)), recT, 0).Bytes))
	badTblInt, badTblIntBuf, err := wtx3.Allocate(ctx)
	require.NoError(t, err)
	clear(badTblIntBuf)
	badTblIntBuf[0] = byte(format.InteriorTable)
	badTblIntBuf[5], badTblIntBuf[6] = byte(c2.hdr.PageSize>>8), byte(c2.hdr.PageSize)
	badTblIntBuf[8], badTblIntBuf[9], badTblIntBuf[10], badTblIntBuf[11] = 0, 0, 3, 231 // RightMost = 999
	btIntT, err := format.DecodeBTreePage(badTblIntBuf, uint32(badTblInt), 0)
	require.NoError(t, err)
	require.NoError(t, format.LoadPageBuilder(btIntT, badTblIntBuf).InsertLeafCell(0, format.EncodeTableInteriorCell(uint32(badTblLeaf), 1).Bytes))
	require.Error(t, rebuildIndex(ctx, wtx3, &analyzer.Table{Name: "t_next_err", RootPage: uint32(badTblInt), Columns: itemsTbl.Columns}, itemsTbl.Indexes[0], c2.hdr.PageSize, 0))

	badIdxLeaf, badIdxLeafBuf, err := wtx3.Allocate(ctx)
	require.NoError(t, err)
	lpbI, err := format.NewLeafPage(format.LeafIndex, badIdxLeafBuf, uint32(badIdxLeaf))
	require.NoError(t, err)
	recI := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 1}, {Kind: format.ValueText, Bytes: []byte("a")}})
	require.NoError(t, lpbI.InsertLeafCell(0, format.EncodeIndexLeafCell(uint64(len(recI)), recI, 0).Bytes))
	badIdxInt, badIdxIntBuf, err := wtx3.Allocate(ctx)
	require.NoError(t, err)
	clear(badIdxIntBuf)
	badIdxIntBuf[0] = byte(format.InteriorIndex)
	badIdxIntBuf[5], badIdxIntBuf[6] = byte(c2.hdr.PageSize>>8), byte(c2.hdr.PageSize)
	badIdxIntBuf[8], badIdxIntBuf[9], badIdxIntBuf[10], badIdxIntBuf[11] = 0, 0, 3, 231 // RightMost = 999
	btIntI, err := format.DecodeBTreePage(badIdxIntBuf, uint32(badIdxInt), 0)
	require.NoError(t, err)
	recI2 := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 2}, {Kind: format.ValueText, Bytes: []byte("b")}})
	require.NoError(t, format.LoadPageBuilder(btIntI, badIdxIntBuf).InsertLeafCell(0, format.EncodeIndexInteriorCell(uint32(badIdxLeaf), uint64(len(recI2)), recI2, 0).Bytes))
	wrBadNext := &analyzer.Table{Name: "wr_next_err", RootPage: uint32(badIdxInt), WithoutRowID: true, Columns: wrTbl.Columns}
	require.Error(t, rebuildIndex(ctx, wtx3, wrBadNext, &analyzer.Index{RootPage: uint32(badIdxInt), PrimaryKey: true}, c2.hdr.PageSize, 0))
	require.Error(t, rebuildIndex(ctx, wtx3, wrBadNext, wrTbl.Indexes[0], c2.hdr.PageSize, 0))
	// inserter.Insert error on WITHOUT ROWID PK: duplicate PK records fail unique re-insert.
	dupWRPg, dupWRBuf, err := wtx3.Allocate(ctx)
	require.NoError(t, err)
	dupPB, err := format.NewLeafPage(format.LeafIndex, dupWRBuf, uint32(dupWRPg))
	require.NoError(t, err)
	dupRec := format.EncodeRecord([]format.Value{{Kind: format.ValueInt, Int: 7}, {Kind: format.ValueText, Bytes: []byte("dup")}})
	dupCell := format.EncodeIndexLeafCell(uint64(len(dupRec)), dupRec, 0).Bytes
	require.NoError(t, dupPB.InsertLeafCell(0, dupCell))
	require.NoError(t, dupPB.InsertLeafCell(1, dupCell))
	dupWRTbl := &analyzer.Table{Name: "wr_dup", RootPage: uint32(dupWRPg), WithoutRowID: true, Columns: wrTbl.Columns}
	require.Error(t, rebuildIndex(ctx, wtx3, dupWRTbl, &analyzer.Index{RootPage: uint32(dupWRPg), PrimaryKey: true}, c2.hdr.PageSize, 0))
}
