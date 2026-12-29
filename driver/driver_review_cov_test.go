package driver

import (
	"context"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/parser"
	"github.com/eslizn/cbs/vtab"
)

func queryReviewErr(t *testing.T, c *Conn, query string) error {
	t.Helper()
	ctx := context.Background()
	st, err := c.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer st.Close()
	rows, err := st.(*Stmt).QueryContext(ctx, nil)
	if err != nil {
		return err
	}
	defer rows.Close()
	dest := make([]driver.Value, len(rows.Columns()))
	for {
		err = rows.Next(dest)
		if err != nil {
			if err.Error() == "EOF" {
				return nil
			}
			return err
		}
	}
}

type reviewVtabCursor struct {
	rows []vtab.Row
	pos  int
}

func (c *reviewVtabCursor) Next(context.Context) (*vtab.Row, error) {
	if c.pos >= len(c.rows) {
		return nil, nil
	}
	r := c.rows[c.pos]
	c.pos++
	return &r, nil
}
func (c *reviewVtabCursor) Close(context.Context) error { return nil }

type reviewVtabTable struct {
	rows       []vtab.Row
	failCommit bool
}

func (f *reviewVtabTable) Schema() *vtab.Schema {
	return &vtab.Schema{Names: []string{"k", "v"}, Affinity: []string{"TEXT", "TEXT"}}
}
func (f *reviewVtabTable) Open(context.Context) (vtab.Cursor, error) {
	cp := append([]vtab.Row(nil), f.rows...)
	return &reviewVtabCursor{rows: cp}, nil
}
func (f *reviewVtabTable) Insert(_ context.Context, row []format.Value) error {
	cp := append([]format.Value(nil), row...)
	f.rows = append(f.rows, vtab.Row{RowID: int64(len(f.rows) + 1), Values: cp})
	return nil
}
func (f *reviewVtabTable) Delete(_ context.Context, rowid int64) error {
	for i, r := range f.rows {
		if r.RowID == rowid {
			f.rows = append(f.rows[:i], f.rows[i+1:]...)
			return nil
		}
	}
	return nil
}
func (f *reviewVtabTable) Update(_ context.Context, rowid int64, row []format.Value) error {
	cp := append([]format.Value(nil), row...)
	for i, r := range f.rows {
		if r.RowID == rowid {
			f.rows[i].Values = cp
			return nil
		}
	}
	return nil
}
func (f *reviewVtabTable) Begin() error    { return nil }
func (f *reviewVtabTable) Rollback() error { return nil }
func (f *reviewVtabTable) Commit() error {
	if f.failCommit {
		return errors.New("injected vtab commit error")
	}
	return nil
}

type reviewVtabModule struct {
	tbl *reviewVtabTable
}

func (m *reviewVtabModule) Create(args []string) (vtab.Table, error) {
	return m.tbl, nil
}

func TestDriverReviewCov_CBSAndTxAndDriver(t *testing.T) {
	ctx := context.Background()

	// 1. driver/cbs.go: cbsS3CacheDirs + openCBSS3 handoff (L181-182).
	sDir, wDir := cbsS3CacheDirs(&DSN{Bucket: "my/bucket", KeyPrefix: "sub/dir"})
	require.Contains(t, sDir, "my_bucket_sub_dir")
	require.Contains(t, wDir, "my_bucket_sub_dir")
	{
		ctxShort, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		_, err := openCBSS3(ctxShort, &DSN{
			Region:         "us-east-1",
			Bucket:         "mybucket",
			DB:             "test.db",
			Mode:           "ro",
			Endpoint:       "http://127.0.0.1:1",
			UsePathStyle:   true,
			AWSAccessKeyID: "k",
			AWSSecretKey:   "s",
			CacheDir:       t.TempDir(),
		})
		require.Error(t, err)
	}

	// 2. driver/cbs.go: drainWALToCBS page > dbPages skip (L575), Truncate shrink (L592), Truncate error (L593-594),
	//    and driver/tx.go finishWriteCommit drainWALToCBS error (L170-171).
	{
		bk, err := fsbk.New(t.TempDir())
		require.NoError(t, err)
		conn, err := openCBSContainer(ctx, &DSN{DB: "shrink.db", Mode: "rwc"}, bk, t.TempDir(), t.TempDir())
		require.NoError(t, err)
		defer conn.Close()

		execReviewSQL(t, conn, "BEGIN")
		execReviewSQL(t, conn, "CREATE TABLE big(id INTEGER PRIMARY KEY, pad TEXT)")
		bigText := strings.Repeat("X", 3000)
		for i := 1; i <= 10; i++ {
			execReviewSQL(t, conn, "INSERT INTO big VALUES (?, ?)", i, bigText)
		}
		execReviewSQL(t, conn, "COMMIT")
		// Write a WAL commit whose commitSize=2 while WAL also contains page 9 (> dbPages),
		// and cbsFile is currently > 2 pages -> drainWALToCBS skips page 9 (L575) and calls Truncate(2*4096) (L592)!
		p1 := make([]byte, 4096)
		_, err = conn.cbs.cbsFile.ReadAt(ctx, p1, 0)
		require.NoError(t, err)
		binary.BigEndian.PutUint32(p1[28:32], 2)
		p2 := make([]byte, 4096)
		p9 := make([]byte, 4096)
		_, err = conn.wal.AppendFrame(ctx, 1, p1, 0)
		require.NoError(t, err)
		_, err = conn.wal.AppendFrame(ctx, 9, p9, 0)
		require.NoError(t, err)
		_, err = conn.wal.AppendFrame(ctx, 2, p2, 2)
		require.NoError(t, err)
		_, err = conn.wal.Commit(ctx)
		require.NoError(t, err)
		require.NoError(t, conn.drainWALToCBS(ctx))

		// Now trigger cbsFile.Truncate error specifically (cbs.go:593-594):
		// append only page 5 (> dbPages=1) with commitSize=1 so WriteAt loop skips page 5,
		// swap in a read-only cbsFile (curSize = 2*4096 > wantSize = 1*4096) so FileSize succeeds and Truncate fails with ErrReadOnly!
		roConn, err := openCBSContainer(ctx, &DSN{DB: "shrink.db", Mode: "ro"}, bk, t.TempDir(), t.TempDir())
		require.NoError(t, err)
		defer roConn.Close()
		savedFile := conn.cbs.cbsFile
		conn.cbs.cbsFile = roConn.cbs.cbsFile
		_, err = conn.wal.AppendFrame(ctx, 5, p9, 1)
		require.NoError(t, err)
		_, err = conn.wal.Commit(ctx)
		require.NoError(t, err)
		require.Error(t, conn.drainWALToCBS(ctx))
		conn.cbs.cbsFile = savedFile

		// Re-open fresh CBS container, swap in read-only cbsFile right before committing a write tx:
		// tx.Commit writes to WAL and succeeds, then drainWALToCBS fails with ErrReadOnly (tx.go:170-171)!
		bk2, err := fsbk.New(t.TempDir())
		require.NoError(t, err)
		conn2, err := openCBSContainer(ctx, &DSN{DB: "faildrain.db", Mode: "rwc"}, bk2, t.TempDir(), t.TempDir())
		require.NoError(t, err)
		defer conn2.Close()
		roConn2, err := openCBSContainer(ctx, &DSN{DB: "faildrain.db", Mode: "ro"}, bk2, t.TempDir(), t.TempDir())
		require.NoError(t, err)
		defer roConn2.Close()
		execReviewSQL(t, conn2, "BEGIN IMMEDIATE")
		execReviewSQL(t, conn2, "CREATE TABLE t(a INT)")
		saved2 := conn2.cbs.cbsFile
		conn2.cbs.cbsFile = roConn2.cbs.cbsFile
		require.Error(t, execReviewErr(t, conn2, "COMMIT"))
		conn2.cbs.cbsFile = saved2
	}

	// 3. driver/driver.go: reloadCatalog error (L884-885), pragmaCatalog attached (L1517),
	//    PRAGMA table_list tie-breaker (L1856), QueryContext compound it.Open error (L2010),
	//    and driver/tx.go: read-only execCommit + commitReadOnlyTx error (L225-249),
	//    finishWriteCommit FixRootPageMoves error (L161-162) & notifyVtabTransaction error (L166-167).
	{
		c := openReviewMemConn(t)
		// PRAGMA aux.table_info(at) (driver.go:1517).
		auxPath := filepath.Join(t.TempDir(), "aux.db")
		cAux := openReviewFileConn(t, auxPath)
		execReviewSQL(t, cAux, "CREATE TABLE at(a INT)")
		require.NoError(t, cAux.Close())
		execReviewSQL(t, c, "ATTACH '"+auxPath+"' AS aux")
		require.NoError(t, queryReviewErr(t, c, "PRAGMA aux.table_info(at)"))

		// PRAGMA table_list tie-breaker: same name in main and temp (driver.go:1856).
		execReviewSQL(t, c, "CREATE TABLE dup(a INT)")
		execReviewSQL(t, c, "CREATE TEMP TABLE dup(a INT)")
		require.NoError(t, queryReviewErr(t, c, "PRAGMA table_list"))

		// QueryContext simple & compound (UNION) it.Open errors (driver.go:2010).
		require.Error(t, queryReviewErr(t, c, "WITH c AS (SELECT printf('%10000000000s', 'a')) SELECT * FROM c"))
		require.Error(t, queryReviewErr(t, c, "WITH c AS (SELECT printf('%10000000000s', 'a')) SELECT * FROM c UNION ALL SELECT 1"))

		// Read-only BeginTx + SQL COMMIT success (tx.go:246, 249) and error (tx.go:233-234).
		_, err := c.BeginTx(ctx, driver.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		execReviewSQL(t, c, "COMMIT")

		_, err = c.BeginTx(ctx, driver.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		require.NotNil(t, c.openTx)
		require.NoError(t, c.openTx.Rollback())
		require.Error(t, execReviewErr(t, c, "COMMIT"))

		// notifyVtabTransaction("commit") error in finishWriteCommit (tx.go:166-167, L249).
		vt := &reviewVtabTable{}
		vtab.Registry["failcommit"] = &reviewVtabModule{tbl: vt}
		defer delete(vtab.Registry, "failcommit")
		execReviewSQL(t, c, "CREATE VIRTUAL TABLE fcv USING failcommit")
		execReviewSQL(t, c, "BEGIN IMMEDIATE")
		execReviewSQL(t, c, "INSERT INTO dup VALUES (1)")
		vt.failCommit = true
		require.Error(t, execReviewErr(t, c, "COMMIT"))
		vt.failCommit = false

		// reloadCatalog error when page 1 has a corrupt cell (driver.go:884-885).
		txBad, err := c.wpager.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		p1, err := txBad.DirtyPage(ctx, 1)
		require.NoError(t, err)
		bt1, err := format.DecodeBTreePage(p1, 1, format.HeaderSize)
		require.NoError(t, err)
		pb1 := format.LoadPageBuilder(bt1, p1)
		require.NoError(t, pb1.InsertLeafCell(0, format.EncodeTableLeafCell(999, 1, []byte{0xFF}, 0).Bytes))
		require.NoError(t, txBad.Commit(ctx))
		require.Error(t, c.reloadCatalog(ctx, c.pager, false))
	}

	// 4. driver/tx.go L161-162: finishWriteCommit FixRootPageMoves error (auto-vacuum moves a root page whose schema row was removed).
	{
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "av_move.db")
		c := openReviewFileConn(t, dbPath)
		execReviewSQL(t, c, "PRAGMA auto_vacuum = FULL")
		execReviewSQL(t, c, "CREATE TABLE t_keep(a INT)")
		execReviewSQL(t, c, "CREATE TABLE t_big(a INT, b TEXT)")
		pad := strings.Repeat("Z", 3500)
		for i := 0; i < 6; i++ {
			execReviewSQL(t, c, "INSERT INTO t_big VALUES (?, ?)", i, pad)
		}
		execReviewSQL(t, c, "CREATE TABLE t_tail(a INT)")
		// Manually start a write tx, drop t_big's data pages to trigger auto-vacuum moving t_tail's root,
		// AND delete t_tail's schema row? Wait: if we delete t_tail's schema row from page 1 while keeping t_tail's root page alive as a PtrmapRootPage,
		// auto-vacuum moves t_tail's root page and FixRootPageMoves fails with "no schema row references it"!
		tx, err := c.wpager.Begin(ctx, pager.TxWrite)
		require.NoError(t, err)
		// Free all pages of t_big except nothing (free t_big's root and overflow pages), AND remove t_tail's row from page 1!
		p1, err := tx.DirtyPage(ctx, 1)
		require.NoError(t, err)
		bt1, err := format.DecodeBTreePage(p1, 1, format.HeaderSize)
		require.NoError(t, err)
		pb1 := format.LoadPageBuilder(bt1, p1)
		// Delete last cell on page 1 (t_tail's schema row!) while keeping t_tail's root page allocated at the tail of the file.
		require.NoError(t, pb1.DeleteCell(int(pb1.CellCount())-1))
		// Free t_keep's root page so auto-vacuum relocates the trailing t_tail root into the gap -> MovedRoots has t_tail -> FixRootPageMoves fails!
		tKeep := c.catalog.Lookup("t_keep")
		require.NotNil(t, tKeep)
		require.NoError(t, tx.Free(ctx, pager.PageNo(tKeep.RootPage)))
		before, _ := c.pager.DataVersion(ctx)
		require.Error(t, c.finishWriteCommit(ctx, tx, before, "test"))
	}
}

func TestDriverReviewCov_PlanAndExec(t *testing.T) {
	ctx := context.Background()

	// 1. driver/plan.go unit/SQL coverage:
	//    - Tableless aggregate with WHERE (L135-139) + compile error
	//    - Non-TableFunc vtab scan OpenCursor (L642)
	//    - indexKeyCollation fallback "BINARY" (L1061)
	//    - affinitiesCompatibleForIndex TEXT vs NONE (L1100-1101)
	//    - applyAffinityEval error (L1112-1113)
	//    - matchIndexedEq constant on left (L1495)
	//    - noColumnRefs non-deterministic func (L1541-1542)
	//    - collectAggs walkAll error propagation
	//    - compileOverAgg rewriteOverAgg error (L1870-1871)
	//    - prepareSubqueryPlan nested error
	{
		c := openReviewMemConn(t)
		execReviewSQL(t, c, "CREATE TABLE ti(id INTEGER PRIMARY KEY, a INT, b TEXT)")
		execReviewSQL(t, c, "CREATE INDEX idx_a ON ti(a)")
		execReviewSQL(t, c, "INSERT INTO ti VALUES (1, 5, 'hi'), (2, 10, 'yo')")

		// Tableless aggregate with WHERE (plan.go:135-139).
		require.NoError(t, queryReviewErr(t, c, "SELECT COUNT(*) WHERE 1 = 0"))
		require.Error(t, queryReviewErr(t, c, "SELECT COUNT(*) WHERE EXISTS (SELECT nosuch)"))

		// Non-TableFunc vtab scan OpenCursor (plan.go:642 in JOIN) & VACUUM non-ShadowDDLer vtab skip (exec.go:2668).
		kv := &reviewVtabTable{}
		vtab.Registry["kvtest"] = &reviewVtabModule{tbl: kv}
		defer delete(vtab.Registry, "kvtest")
		execReviewSQL(t, c, "CREATE VIRTUAL TABLE mykv USING kvtest")
		execReviewSQL(t, c, "INSERT INTO mykv VALUES ('k1', 'v1')")
		require.NoError(t, queryReviewErr(t, c, "SELECT * FROM mykv"))
		require.NoError(t, queryReviewErr(t, c, "SELECT * FROM mykv JOIN ti ON 1 = 1"))
		execReviewSQL(t, c, "VACUUM INTO '"+filepath.Join(t.TempDir(), "vtab_vac.db")+"'")

		// vtab hidden column INSERT error (exec.go:1520).
		execReviewSQL(t, c, "CREATE VIRTUAL TABLE fts1 USING fts5(title, body)")
		require.Error(t, execReviewErr(t, c, "INSERT INTO fts1(rank) VALUES (1)"))

		// vtab UPDATE/DELETE error paths (exec.go:4583, 4628, 4639, 4705).
		require.Error(t, execReviewErr(t, c, "UPDATE mykv SET v = nosuch"))
		require.Error(t, execReviewErr(t, c, "UPDATE mykv SET v = 'x' WHERE printf('%10000000000s', 'a')"))
		require.Error(t, execReviewErr(t, c, "UPDATE mykv SET v = printf('%10000000000s', 'a')"))
		require.Error(t, execReviewErr(t, c, "DELETE FROM mykv WHERE printf('%10000000000s', 'a')"))

		// matchIndexedEq constant on left (plan.go:1495) and non-deterministic func (plan.go:1541-1542).
		require.NoError(t, queryReviewErr(t, c, "SELECT * FROM ti WHERE 5 = a"))
		require.NoError(t, queryReviewErr(t, c, "SELECT * FROM ti WHERE a = random()"))

		// collectAggs walkAll (MatchExpr, CaseExpr Whens, Between) & prepareSubqueryPlan buildPlan/InSubquery errors.
		require.Error(t, queryReviewErr(t, c, "SELECT SUM(a) + (a BETWEEN 1 AND SUM(SUM(a))) FROM ti"))
		require.Error(t, queryReviewErr(t, c, "SELECT SUM(a) + CASE WHEN SUM(SUM(a)) > 0 THEN 1 END FROM ti"))
		require.NoError(t, queryReviewErr(t, c, "SELECT COUNT(*) + (title MATCH 'abc') FROM fts1"))
		require.Error(t, queryReviewErr(t, c, "SELECT 1 WHERE EXISTS (SELECT 1 WHERE EXISTS (SELECT nosuch))"))
		require.Error(t, queryReviewErr(t, c, "SELECT 1 WHERE EXISTS (SELECT SUM(SUM(a)) FROM ti)"))
		require.Error(t, queryReviewErr(t, c, "SELECT 1 WHERE 1 IN (SELECT nosuch)"))

		// Direct white-box checks for plan.go helpers.
		tblTI := c.catalog.Lookup("ti")
		require.Equal(t, "BINARY", indexKeyCollation(tblTI, &analyzer.Index{Columns: []int{99}}, 0))
		require.False(t, indexJoinAffinityCompatible(analyzer.AffinityNone, analyzer.AffinityText))
		badAffEval := applyColumnAffinityEval(func(*exec.Row, *exec.EvalContext) (format.Value, error) {
			return format.Value{}, errors.New("boom")
		}, analyzer.AffinityInteger)
		_, err := badAffEval(nil, nil)
		require.Error(t, err)
		// compileOverAgg error when rewriteOverAgg fails (missing window slot).
		_, err = compileOverAgg(&ast.FuncCall{Name: "COUNT", Over: &ast.OverClause{}}, nil, map[ast.Expr]int{}, 0, 0, nil)
		require.Error(t, err)
		// Tableless aggregate with uncompilable WHERE (plan.go:136-138).
		selBadWhere := &analyzer.Analyzed{
			Stmt: &ast.SelectStmt{
				Where: &ast.SubqueryExpr{}, // fails exec.Compile
			},
			HasAggregate: true,
		}
		_, err = buildPlan(c.pager, c.attached, selBadWhere, exec.NewEvalContext(ctx, nil, nil), nil)
		require.Error(t, err)
	}

	// 2. driver/exec.go: bumpSchemaCookieInTx & runWrite schema-cookie error, prepareDMLWhere, openPlan/collectSelectRows,
	//    INSERT default fallback, ANALYZE errors, VACUUM replay error, UPDATE...FROM errors, UPDATE WHERE errors, ATTACH errors.
	{
		c := openReviewMemConn(t)
		execReviewSQL(t, c, "CREATE TABLE t1(id INTEGER PRIMARY KEY, a INT, b TEXT)")
		execReviewSQL(t, c, "CREATE INDEX idx_t1_a ON t1(a)")
		execReviewSQL(t, c, "CREATE TABLE t2(x INT)")
		execReviewSQL(t, c, "INSERT INTO t1 VALUES (1, 10, 'one')")
		execReviewSQL(t, c, "INSERT INTO t2 VALUES (1)")
		execReviewSQL(t, c, "CREATE VIEW v1 AS SELECT id, a FROM t1")
		execReviewSQL(t, c, "CREATE TRIGGER tv_u INSTEAD OF UPDATE ON v1 BEGIN UPDATE t1 SET a = NEW.a WHERE id = OLD.id; END")
		execReviewSQL(t, c, "CREATE TRIGGER tv_d INSTEAD OF DELETE ON v1 BEGIN DELETE FROM t1 WHERE id = OLD.id; END")

		// Trigger body SELECT it.Open error (exec.go:541).
		execReviewSQL(t, c, "CREATE TABLE t_trig(x INT)")
		execReviewSQL(t, c, "CREATE TRIGGER tr_open_err AFTER INSERT ON t_trig BEGIN WITH c AS (SELECT printf('%10000000000s', 'a')) SELECT * FROM c; END")
		require.Error(t, execReviewErr(t, c, "INSERT INTO t_trig VALUES (1)"))

		// prepareDMLWhere errors on RETURNING UPDATE/DELETE and INSTEAD OF UPDATE/DELETE.
		require.Error(t, queryReviewErr(t, c, "WITH c AS (SELECT nosuch) UPDATE t1 SET a = 2 WHERE a = 10 RETURNING id"))
		require.Error(t, queryReviewErr(t, c, "UPDATE t1 SET a = 2 WHERE EXISTS (SELECT nosuch) RETURNING id"))
		require.Error(t, queryReviewErr(t, c, "UPDATE t1 SET a = 2 WHERE nosuch = 1 RETURNING id"))
		require.Error(t, queryReviewErr(t, c, "DELETE FROM t1 WHERE nosuch = 1 RETURNING id"))
		require.Error(t, execReviewErr(t, c, "UPDATE v1 SET a = 2 WHERE nosuch = 1"))
		require.Error(t, execReviewErr(t, c, "DELETE FROM v1 WHERE nosuch = 1"))

		// openPlan / collectSelectRows error paths: prepareExistsSubqueries error, buildPlan error (L1911), Open error, Next error.
		require.Error(t, execReviewErr(t, c, "INSERT INTO t2 SELECT 1 WHERE EXISTS (SELECT nosuch)"))
		require.Error(t, execReviewErr(t, c, "INSERT INTO t2 SELECT SUM(SUM(a)) FROM t1"))
		require.Error(t, execReviewErr(t, c, "INSERT INTO t2 SELECT * FROM (WITH c AS (SELECT printf('%10000000000s', 'a')) SELECT * FROM c)"))
		require.Error(t, execReviewErr(t, c, "INSERT INTO t2 SELECT printf('%10000000000s', 'a') FROM t1"))
		require.Error(t, execReviewErr(t, c, "CREATE TABLE ctas_err AS SELECT printf('%10000000000s', 'a') FROM t1"))
		// INSTEAD OF view openPlan error (view whose query fails Open).
		execReviewSQL(t, c, "CREATE VIEW v_bad AS WITH c AS (SELECT printf('%10000000000s', 'a')) SELECT * FROM c")
		execReviewSQL(t, c, "CREATE TRIGGER tv_bad_u INSTEAD OF UPDATE ON v_bad BEGIN SELECT 1; END")
		execReviewSQL(t, c, "CREATE TRIGGER tv_bad_d INSTEAD OF DELETE ON v_bad BEGIN SELECT 1; END")
		require.Error(t, execReviewErr(t, c, "UPDATE v_bad SET c = 1"))
		require.Error(t, execReviewErr(t, c, "DELETE FROM v_bad"))

		// Strict INSERT arity rejects fewer values than targeted columns, while DEFAULT VALUES populates defaults/NULL.
		require.Error(t, execReviewErr(t, c, "INSERT INTO t1(id, a, b) VALUES (2, 20)"))
		require.Error(t, execReviewErr(t, c, "INSERT INTO t1(id, a, b) SELECT 2, 20 WHERE 0"))
		tblT1 := c.catalog.Lookup("t1")
		tblT1.Columns[2].Default = &ast.SubqueryExpr{}
		execReviewSQL(t, c, "INSERT OR IGNORE INTO t1 DEFAULT VALUES")
		tblT1.Columns[2].Default = nil

		// UPDATE ... FROM error paths (exec.go:2838-2874, 2928, buildCteScans error L2841).
		require.Error(t, execReviewErr(t, c, "WITH c AS (SELECT nosuch) UPDATE t1 SET a = 1 FROM t2"))
		require.Error(t, execReviewErr(t, c, "WITH c AS (SELECT 1 AS k WHERE EXISTS (SELECT nosuch)) UPDATE t1 SET a = 1 FROM c"))
		require.Error(t, execReviewErr(t, c, "WITH c AS (SELECT SUM(SUM(a)) FROM t1) UPDATE t1 SET a = 1 FROM c"))
		require.Error(t, execReviewErr(t, c, "WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM r WHERE EXISTS (SELECT nosuch)) UPDATE t1 SET a = 1 FROM r"))
		require.Error(t, execReviewErr(t, c, "UPDATE t1 SET a = 1 FROM t2 JOIN t2 AS t3 ON EXISTS (SELECT nosuch)"))
		require.Error(t, execReviewErr(t, c, "UPDATE t1 SET a = (SELECT nosuch) FROM t2"))
		require.Error(t, execReviewErr(t, c, "UPDATE t1 SET a = 1 FROM t2 WHERE EXISTS (SELECT nosuch)"))
		require.Error(t, execReviewErr(t, c, "UPDATE t1 SET id = 'not-int' FROM t2"))

		// Non-FROM UPDATE WHERE bindExprColumns & Compile errors (exec.go:2963-2964).
		require.Error(t, execReviewErr(t, c, "UPDATE t1 SET a = 1 WHERE nosuch = 1"))
		{
			stmts, err := parser.Parse("UPDATE t1 SET a = 1 WHERE 1 = 1")
			require.NoError(t, err)
			ust := stmts[0].(*ast.UpdateStmt)
			ust.Where = &ast.BinaryOp{
				Op:    "BOGUS",
				Left:  &ast.Literal{Kind: ast.LitInt, Int: 1},
				Right: &ast.Literal{Kind: ast.LitInt, Int: 1},
			}
			st := &Stmt{conn: c, catalog: c.catalog, attached: c.attached, raw: ust}
			_, err = st.execUpdate(ctx, ust, exec.NewEvalContext(ctx, nil, nil))
			require.Error(t, err)
		}

		// ANALYZE errors: malformed sqlite_stat1 & PrepareContext error on closed conn (exec.go:2130-2131).
		execReviewSQL(t, c, "CREATE TABLE sqlite_stat1(x INT)")
		require.Error(t, execReviewErr(t, c, "ANALYZE t1"))
		require.Error(t, execReviewErr(t, c, "ANALYZE idx_t1_a"))
		{
			cClosed := openReviewMemConn(t)
			execReviewSQL(t, cClosed, "CREATE TABLE sqlite_stat1(tbl, idx, stat)")
			stA := &Stmt{conn: cClosed, catalog: cClosed.catalog, attached: cClosed.attached}
			require.NoError(t, cClosed.Close())
			_, err := stA.execAnalyze(ctx, &ast.AnalyzeStmt{})
			require.Error(t, err)
		}
		execReviewSQL(t, c, "DROP TABLE sqlite_stat1")

		// VACUUM DDL replay error when catalog table SQL is invalid (exec.go:2685-2686).
		tblT1 = c.catalog.Lookup("t1")
		require.NotNil(t, tblT1)
		savedSQL := tblT1.SQL
		tblT1.SQL = "CREATE TABLE ??? INVALID"
		require.Error(t, execReviewErr(t, c, "VACUUM INTO '"+filepath.Join(t.TempDir(), "bad_vac.db")+"'"))
		tblT1.SQL = savedSQL

		// ATTACH error paths: /dev/null fails initEmptyDB (exec.go:3867-3869), WAL page-size mismatch falls back to pager.New (exec_ddl.go:595-597).
		require.Error(t, execReviewErr(t, c, "ATTACH '/dev/null' AS baddev"))
		dir := t.TempDir()
		attPath := filepath.Join(dir, "att.db")
		cAtt := openReviewFileConn(t, attPath)
		execReviewSQL(t, cAtt, "CREATE TABLE x(a INT)")
		require.NoError(t, cAtt.Close())
		// Write a valid WAL header with mismatched PageSize=8192 so wal.Open returns ErrPageSizeMismatch and ATTACH closes wf + falls back!
		badWalHdr := make([]byte, wal.HeaderSize)
		require.NoError(t, (&wal.Header{Magic: wal.MagicBE, FormatVersion: wal.FormatVersion, PageSize: 8192}).Encode(badWalHdr))
		require.NoError(t, os.WriteFile(attPath+"-wal", badWalHdr, 0o600))
		execReviewSQL(t, c, "ATTACH '"+attPath+"' AS attdb")
		execReviewSQL(t, c, "DETACH attdb")

		// CASE operand aggregate error (plan.go:1633-1634), UPDATE SET subquery error (exec_dml.go:441-442),
		// UPDATE ... FROM AnalyzeUpdate error (exec_dml.go:459-460), and INSTEAD OF UPDATE/DELETE openPlan errors (exec_view.go:105-106).
		require.Error(t, queryReviewErr(t, c, "SELECT CASE SUM(SUM(a)) WHEN 1 THEN 1 END FROM t1"))
		require.Error(t, execReviewErr(t, c, "UPDATE t1 SET a = (SELECT nosuch)"))
		require.Error(t, execReviewErr(t, c, "UPDATE t1 SET a = 1 FROM nosuch_tbl"))
		execReviewSQL(t, c, "CREATE VIEW v_fail_open AS WITH c AS (SELECT printf('%10000000000s', 'a') AS x) SELECT x FROM c")
		execReviewSQL(t, c, "CREATE TRIGGER tr_v_fail_open_upd INSTEAD OF UPDATE ON v_fail_open BEGIN SELECT 1; END")
		execReviewSQL(t, c, "CREATE TRIGGER tr_v_fail_open_del INSTEAD OF DELETE ON v_fail_open BEGIN SELECT 1; END")
		require.Error(t, execReviewErr(t, c, "UPDATE v_fail_open SET x = 1"))
		require.Error(t, execReviewErr(t, c, "DELETE FROM v_fail_open"))

		// UPDATE/DELETE ... RETURNING queryPager error via mismatched WAL header on a file-backed connection (exec_returning.go:468-469, 510-511).
		retPath := filepath.Join(t.TempDir(), "ret_wal.db")
		cRet := openReviewFileConn(t, retPath)
		execReviewSQL(t, cRet, "CREATE TABLE rt(id INT, v INT)")
		execReviewSQL(t, cRet, "INSERT INTO rt VALUES (1, 10)")
		require.NoError(t, os.WriteFile(retPath+"-wal", badWalHdr, 0o600))
		require.Error(t, queryReviewErr(t, cRet, "UPDATE rt SET v = 20 RETURNING id"))
		require.Error(t, queryReviewErr(t, cRet, "DELETE FROM rt RETURNING id"))

		// bumpSchemaCookieInTx error paths: read-only tx (L509-510), corrupt header (L513-514), and runWrite schema cookie error (L612-615).
		roTx, err := c.wpager.Begin(ctx, pager.TxRead)
		require.NoError(t, err)
		require.Error(t, bumpSchemaCookieInTx(ctx, roTx))
		_ = roTx.Rollback()

		// Corrupt page 1 header magic inside an active write tx -> DDL triggers bumpSchemaCookieInTx error (L513-514, L612-615)!
		execReviewSQL(t, c, "BEGIN IMMEDIATE")
		p1, err := c.openTx.DirtyPage(ctx, 1)
		require.NoError(t, err)
		p1[0] = 'X' // corrupt SQLite magic so DecodeDBHeader fails!
		require.Error(t, execReviewErr(t, c, "CREATE TABLE fail_cookie(a INT)"))
		execReviewSQL(t, c, "ROLLBACK")
	}
}
