package exec

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	sqlparser "github.com/eslizn/cbs/sql/parser"
)

type errPager struct {
	pager.Pager
	failPage map[pager.PageNo]error
}

func (p *errPager) ReadPage(ctx context.Context, no pager.PageNo) ([]byte, error) {
	if err, ok := p.failPage[no]; ok {
		return nil, err
	}
	return p.Pager.ReadPage(ctx, no)
}

func constIntEval(v int64) Eval {
	return func(_ *Row, _ *EvalContext) (format.Value, error) {
		return format.Value{Kind: format.ValueInt, Int: v}, nil
	}
}

func TestSQLite355_DateTimePrintfJSONBEdges(t *testing.T) {
	// datetime.go: daysOfMonth 30-day month, end of invalid/unknown, year4 < -9999, strftime %g neg year.
	if d := daysOfMonth(2024, 4); d != 30 {
		t.Fatalf("daysOfMonth(2024, 4) = %d, want 30", d)
	}
	var emptyDT sqliteDateTime
	if emptyDT.parseModifier("end of month", 1) {
		t.Fatalf("expected false for end of month on uninitialized datetime")
	}
	validDT := sqliteDateTime{validYMD: true, Y: 2024, M: 4, D: 10}
	if validDT.parseModifier("end of week", 1) {
		t.Fatalf("expected false for unknown end of unit")
	}
	if got := year4(-12345); got != "-12345" {
		t.Fatalf("year4(-12345) = %q, want -12345", got)
	}
	v, err := sqliteStrftime([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("%g")},
		{Kind: format.ValueText, Bytes: []byte("-0001-06-15")},
	}, time.Unix(0, 0).UTC())
	if err != nil || string(v.Bytes) != "01" {
		t.Fatalf("strftime %%g neg year = %v, %v", v, err)
	}

	// printf.go: %J byte precision truncation and embedded NUL stop.
	s, _, err := sqlitePrintfErr("%.3J|%J", []format.Value{
		{Kind: format.ValueText, Bytes: []byte("abcdef")},
		{Kind: format.ValueText, Bytes: []byte("ab\x00cd")},
	})
	if err != nil || s != `"abc"|"ab"` {
		t.Fatalf("printf %%J precision/NUL = %q, %v", s, err)
	}

	// jsonb.go: jsonConvertInteger + prefix, malformed hex, and malformed jsonbInt5 in jsonbRenderText.
	if iv, _, st := jsonConvertInteger([]byte("+42")); st != 0 || iv != 42 {
		t.Fatalf("jsonConvertInteger(+42) = %d, %d", iv, st)
	}
	if _, _, st := jsonConvertInteger([]byte("0xZZ")); st != 2 {
		t.Fatalf("jsonConvertInteger(0xZZ) status = %d, want 2", st)
	}
	// Construct raw JSONB INT5 node with invalid payload "0xZZ".
	badInt5 := []byte{(4 << 4) | jsonbInt5, '0', 'x', 'Z', 'Z'}
	if _, err := jsonbRenderText(badInt5); err == nil {
		t.Fatalf("expected malformed JSON error for bad jsonbInt5 payload")
	}
}

func TestSQLite355_CheckRenameColumnInJoinBranches(t *testing.T) {
	cat := analyzer.NewCatalog()
	cat.AddTable(&analyzer.Table{
		Name: "t1",
		Columns: []analyzer.Column{
			{Name: "x"}, {Name: "a"},
		},
	})
	cat.AddTable(&analyzer.Table{
		Name: "t2",
		Columns: []analyzer.Column{
			{Name: "x"}, {Name: "b"},
		},
	})
	cat.AddTable(&analyzer.Table{
		Name: "t3",
		Columns: []analyzer.Column{
			{Name: "y"},
		},
	})
	wcat := WrapCatalog(cat)

	// Unparseable SQL and nil catalog / missing table / column-absent table.
	if err := checkRenameColumnInJoin("NOT VALID SQL (((", "view", "v", "t1", "x", wcat); err != nil {
		t.Fatalf("invalid sql should return nil, got: %v", err)
	}
	if err := checkRenameColumnInJoin("CREATE VIEW v AS SELECT * FROM t1 NATURAL JOIN t2", "view", "v", "t1", "x", nil); err != nil {
		t.Fatalf("nil catalog should return nil, got: %v", err)
	}
	if err := checkRenameColumnInJoin("CREATE VIEW v AS SELECT * FROM missing_tbl NATURAL JOIN t3", "view", "v", "t1", "x", wcat); err != nil {
		t.Fatalf("missing/unmatched tables should return nil, got: %v", err)
	}

	// Cover subquery / EXISTS / IN-subquery / SubqueryRef / ParenJoinRef / WITH RECURSIVE /
	// UnionStmt (OrderBy/Limit/Offset) / GroupBy / OrderBy / InsertStmt / UpdateStmt / DeleteStmt.
	cases := []struct {
		objType string
		sql     string
		wantErr bool
	}{
		{"view", `CREATE VIEW v AS WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n < 2)
			SELECT (SELECT 1 FROM t1 JOIN t2 USING(x)) FROM (SELECT 1) s GROUP BY 1 ORDER BY 1`, true},
		{"view", `CREATE VIEW v AS SELECT 1 WHERE EXISTS (SELECT 1 FROM (t1 NATURAL JOIN t2))`, true},
		{"view", `CREATE VIEW v AS SELECT 1 WHERE 1 IN (SELECT 1 FROM t1 JOIN t2 ON (SELECT 1 FROM t1 NATURAL JOIN t2))`, true},
		{"view", `CREATE VIEW v AS SELECT 1 UNION SELECT 2 FROM t1 JOIN t2 USING(x) ORDER BY 1 LIMIT 1 OFFSET 0`, true},
		{"view", `CREATE VIEW v AS SELECT 1 FROM (t1 JOIN t2 USING(x)) JOIN t3 ON t1.x = t3.y`, true},
		{"view", `CREATE VIEW v AS SELECT 1 FROM t3 JOIN (t1 JOIN t2 USING(x)) ON t3.y = t1.x`, true},
		{"view", `CREATE VIEW v AS SELECT 1 FROM t1 JOIN t2 ON (EXISTS (SELECT 1 FROM t1 JOIN t2 USING(x)) AND EXISTS (SELECT 1 FROM t3))`, true},
		{"trigger", `CREATE TRIGGER tr AFTER INSERT ON t1 BEGIN
			SELECT 1;
			INSERT INTO t3 SELECT 1 FROM t1 JOIN t2 USING(x);
		END`, true},
		{"trigger", `CREATE TRIGGER tr AFTER INSERT ON t1 BEGIN
			UPDATE t1 SET a = 1 FROM t2 NATURAL JOIN t1 WHERE t1.x = t2.x;
		END`, true},
		{"trigger", `CREATE TRIGGER tr AFTER INSERT ON t1 BEGIN
			DELETE FROM t1 WHERE EXISTS (SELECT 1 FROM t1 NATURAL JOIN t2);
		END`, true},
		{"trigger", `CREATE TRIGGER tr AFTER INSERT ON t1 BEGIN
			SELECT 1 FROM t1 JOIN t2 USING(x);
			SELECT 2 FROM t3;
		END`, true},
		{"trigger", `CREATE TRIGGER tr AFTER INSERT ON t1 BEGIN
			SELECT 1 UNION SELECT 2 FROM t1 NATURAL JOIN t2;
		END`, true},
	}
	for i, tc := range cases {
		err := checkRenameColumnInJoin(tc.sql, tc.objType, "obj", "t1", "x", wcat)
		if tc.wantErr && err == nil {
			t.Errorf("case %d (%s): expected error, got nil", i, tc.sql)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("case %d: unexpected error: %v", i, err)
		}
	}
}

func TestSQLite355_DDLSchemaAndTriggerLimitsAndTempViewTriggerRename(t *testing.T) {
	ctx := context.Background()
	wp, _ := newExecTestDB(t, false)
	cat := analyzer.NewCatalog()
	wcat := WrapCatalog(cat)

	runTx := func(fn func(tx *pager.Tx) error) error {
		tx, err := wp.Begin(ctx, pager.TxWrite)
		if err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit(ctx)
	}

	// Create two base tables j1(x, y), j2(x, z).
	for _, ddl := range []string{
		`CREATE TABLE j1(x INT, y INT)`,
		`CREATE TABLE j2(x INT, z INT)`,
	} {
		stmts, err := sqlparser.Parse(ddl)
		if err != nil {
			t.Fatal(err)
		}
		if err := runTx(func(tx *pager.Tx) error {
			_, err := (&CreateTableExec{Tx: tx, Catalog: wcat, SchemaRoot: 1, PageSize: 4096, Stmt: stmts[0].(*ast.CreateTableStmt)}).Run(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Insert a dummy sqlite_schema trigger row with empty SQL so ddl_alter skips it.
	if err := runTx(func(tx *pager.Tx) error {
		payload := encodeRecord([]format.Value{
			{Kind: format.ValueText, Bytes: []byte("trigger")},
			{Kind: format.ValueText, Bytes: []byte("empty_tr")},
			{Kind: format.ValueText, Bytes: []byte("j1")},
			{Kind: format.ValueInt, Int: 0},
			{Kind: format.ValueText, Bytes: []byte("")},
		})
		return (&btree.SplittingInserter{Tx: tx, RootPage: 1, PageSize: 4096}).Insert(ctx, 99, payload)
	}); err != nil {
		t.Fatal(err)
	}

	// TEMP view USING check in alterRenameColumn.
	cat.AddTempView(&analyzer.View{Name: "tv", SQL: "CREATE VIEW tv AS SELECT * FROM j1 JOIN j2 USING(x)"})
	renameStmt, _ := sqlparser.Parse(`ALTER TABLE j1 RENAME COLUMN x TO x2`)
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&AlterTableExec{Tx: tx, Catalog: wcat, SchemaRoot: 1, PageSize: 4096, Stmt: renameStmt[0].(*ast.AlterTableStmt)}).Run(ctx)
		return err
	}); err == nil || !strings.Contains(err.Error(), "USING") {
		t.Fatalf("expected TEMP view USING error, got: %v", err)
	}
	cat.RemoveTempView("tv")

	// Catalog-registered trigger NATURAL JOIN check in alterRenameColumn.
	cat.AddTrigger(&analyzer.TriggerInfo{Name: "mem_tr", Table: "j1", SQL: "CREATE TRIGGER mem_tr AFTER INSERT ON j1 BEGIN SELECT * FROM j1 NATURAL JOIN j2; END"})
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&AlterTableExec{Tx: tx, Catalog: wcat, SchemaRoot: 1, PageSize: 4096, Stmt: renameStmt[0].(*ast.AlterTableStmt)}).Run(ctx)
		return err
	}); err == nil || !strings.Contains(err.Error(), "NATURAL JOIN") {
		t.Fatalf("expected catalog trigger NATURAL JOIN error, got: %v", err)
	}
	cat.RemoveTrigger("mem_tr")

	// MaxTriggerSteps in CreateTriggerExec.Run directly.
	prevTrig := sqlparser.MaxTriggerSteps
	sqlparser.MaxTriggerSteps = 1
	trStmt := &ast.CreateTriggerStmt{
		Name: "tr_over", Table: "j1", SQL: "CREATE TRIGGER tr_over AFTER INSERT ON j1 BEGIN SELECT 1; SELECT 2; END",
		Bodies: []ast.Stmt{&ast.SelectStmt{}, &ast.SelectStmt{}},
	}
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&CreateTriggerExec{Tx: tx, Catalog: wcat, SchemaRoot: 1, PageSize: 4096, Stmt: trStmt}).Run(ctx)
		return err
	}); err == nil || !strings.Contains(err.Error(), "too many statements in trigger") {
		t.Fatalf("expected trigger steps error, got: %v", err)
	}
	sqlparser.MaxTriggerSteps = prevTrig

	// MaxSchemaObjects in CreateIndexExec, CreateTriggerExec, CreateViewExec.
	prevMaxSchema := MaxSchemaObjects
	MaxSchemaObjects = 1
	t.Cleanup(func() { MaxSchemaObjects = prevMaxSchema })

	idxStmts, _ := sqlparser.Parse(`CREATE INDEX idx_j1 ON j1(x)`)
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&CreateIndexExec{Tx: tx, Catalog: wcat, Table: cat.Lookup("j1"), ColOrdinals: []int{0}, SchemaRoot: 1, PageSize: 4096, Stmt: idxStmts[0].(*ast.CreateIndexStmt)}).Run(ctx)
		return err
	}); err == nil || !strings.Contains(err.Error(), "too many schema objects") {
		t.Fatalf("CreateIndexExec MaxSchemaObjects: %v", err)
	}
	trStmts, _ := sqlparser.Parse(`CREATE TRIGGER tr_s AFTER INSERT ON j1 BEGIN SELECT 1; END`)
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&CreateTriggerExec{Tx: tx, Catalog: wcat, SchemaRoot: 1, PageSize: 4096, Stmt: trStmts[0].(*ast.CreateTriggerStmt)}).Run(ctx)
		return err
	}); err == nil || !strings.Contains(err.Error(), "too many schema objects") {
		t.Fatalf("CreateTriggerExec MaxSchemaObjects: %v", err)
	}
	vwStmts, _ := sqlparser.Parse(`CREATE VIEW vw_s AS SELECT 1`)
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&CreateViewExec{Tx: tx, Catalog: wcat, SchemaRoot: 1, PageSize: 4096, Stmt: vwStmts[0].(*ast.CreateViewStmt)}).Run(ctx)
		return err
	}); err == nil || !strings.Contains(err.Error(), "too many schema objects") {
		t.Fatalf("CreateViewExec MaxSchemaObjects: %v", err)
	}
}

func TestSQLite355_UpdatePartialIndexErrorsAndWithoutRowIDExclusion(t *testing.T) {
	ctx := context.Background()
	wp, _ := newExecTestDB(t, false)
	cat := analyzer.NewCatalog()
	wcat := WrapCatalog(cat)

	runTx := func(fn func(tx *pager.Tx) error) error {
		tx, err := wp.Begin(ctx, pager.TxWrite)
		if err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit(ctx)
	}

	// Create rowid table and WITHOUT ROWID table with partial indexes.
	for _, ddl := range []string{
		`CREATE TABLE rt(a INT, b INT)`,
		`CREATE TABLE wr(k INT PRIMARY KEY, v INT) WITHOUT ROWID`,
	} {
		st, _ := sqlparser.Parse(ddl)
		if err := runTx(func(tx *pager.Tx) error {
			_, err := (&CreateTableExec{Tx: tx, Catalog: wcat, SchemaRoot: 1, PageSize: 4096, Stmt: st[0].(*ast.CreateTableStmt)}).Run(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Attach partial index on wr(v) WHERE v > 0 and test UPDATE dropping a row out of the partial index (!p.insNew).
	idxSt, _ := sqlparser.Parse(`CREATE INDEX wr_pos ON wr(v) WHERE v > 0`)
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&CreateIndexExec{
			Tx: tx, Catalog: wcat, Table: cat.Lookup("wr"), ColOrdinals: []int{1},
			SchemaRoot: 1, PageSize: 4096, Stmt: idxSt[0].(*ast.CreateIndexStmt),
		}).Run(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&InsertExec{
			Tx: tx, Table: cat.Lookup("wr"), PageSize: 4096,
			Cols: []int{0, 1},
			Rows: [][]Eval{{constIntEval(1), constIntEval(10)}},
		}).Run(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Update v from 10 -> -5 so oldInc=true, newInc=false (hits !p.insNew continue in runWithoutRowID).
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&UpdateExec{
			Tx: tx, Table: cat.Lookup("wr"), PageSize: 4096,
			Sets: []UpdateSet{{ColIdx: 1, Eval: constIntEval(-5)}},
		}).Run(ctx)
		return err
	}); err != nil {
		t.Fatalf("WITHOUT ROWID partial-index drop update: %v", err)
	}

	// Trigger indexIncludesRow errors (abs(MinInt64) integer overflow) on BOTH oldVals and newVals
	// for both rowid UPDATE and WITHOUT ROWID UPDATE.
	absSt, _ := sqlparser.Parse(`SELECT 1 WHERE abs(a) > 0`)
	rtBadWhere := absSt[0].(*ast.SelectStmt).Where
	rtTbl := cat.Lookup("rt")
	rtIdxSt, _ := sqlparser.Parse(`CREATE INDEX rt_bad ON rt(a)`)
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&CreateIndexExec{
			Tx: tx, Catalog: wcat, Table: rtTbl, ColOrdinals: []int{0},
			SchemaRoot: 1, PageSize: 4096, Stmt: rtIdxSt[0].(*ast.CreateIndexStmt),
		}).Run(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rtTbl.Indexes[0].Where = rtBadWhere
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&InsertExec{
			Tx: tx, Table: rtTbl, PageSize: 4096,
			Cols: []int{0, 1},
			Rows: [][]Eval{{constIntEval(1), constIntEval(1)}},
		}).Run(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Update newVals to MinInt64 -> newInc errors.
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&UpdateExec{
			Tx: tx, Table: rtTbl, PageSize: 4096,
			Sets: []UpdateSet{{ColIdx: 0, Eval: constIntEval(math.MinInt64)}},
		}).Run(ctx)
		return err
	}); err == nil {
		t.Fatalf("expected newInc error on rowid UPDATE")
	}
	// Put MinInt64 directly into rt (without bad index) then reattach bad index -> oldInc errors.
	savedIdxs := rtTbl.Indexes
	rtTbl.Indexes = nil
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&UpdateExec{
			Tx: tx, Table: rtTbl, PageSize: 4096,
			Sets: []UpdateSet{{ColIdx: 0, Eval: constIntEval(math.MinInt64)}},
		}).Run(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rtTbl.Indexes = savedIdxs
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&UpdateExec{
			Tx: tx, Table: rtTbl, PageSize: 4096,
			Sets: []UpdateSet{{ColIdx: 0, Eval: constIntEval(5)}},
		}).Run(ctx)
		return err
	}); err == nil {
		t.Fatalf("expected oldInc error on rowid UPDATE")
	}

	// Same for WITHOUT ROWID table: oldInc error and newInc error.
	absWrSt, _ := sqlparser.Parse(`SELECT 1 WHERE abs(v) > 0`)
	wrTbl := cat.Lookup("wr")
	wrBadIdx := wrTbl.Indexes[0]
	wrBadIdx.Where = absWrSt[0].(*ast.SelectStmt).Where
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&UpdateExec{
			Tx: tx, Table: wrTbl, PageSize: 4096,
			Sets: []UpdateSet{{ColIdx: 1, Eval: constIntEval(math.MinInt64)}},
		}).Run(ctx)
		return err
	}); err == nil {
		t.Fatalf("expected newInc error on WITHOUT ROWID UPDATE")
	}
	wrTbl.Indexes = nil
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&UpdateExec{
			Tx: tx, Table: wrTbl, PageSize: 4096,
			Sets: []UpdateSet{{ColIdx: 1, Eval: constIntEval(math.MinInt64)}},
		}).Run(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	wrTbl.Indexes = []*analyzer.Index{wrBadIdx}
	if err := runTx(func(tx *pager.Tx) error {
		_, err := (&UpdateExec{
			Tx: tx, Table: wrTbl, PageSize: 4096,
			Sets: []UpdateSet{{ColIdx: 1, Eval: constIntEval(5)}},
		}).Run(ctx)
		return err
	}); err == nil {
		t.Fatalf("expected oldInc error on WITHOUT ROWID UPDATE")
	}
}

func TestSQLite355_CheckIntegrityAllErrorPaths(t *testing.T) {
	ctx := context.Background()
	wp, _ := newExecTestDB(t, false)
	cat := analyzer.NewCatalog()
	wcat := WrapCatalog(cat)

	runTx := func(fn func(tx *pager.Tx) error) error {
		tx, err := wp.Begin(ctx, pager.TxWrite)
		if err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit(ctx)
	}

	// Build a rowid table with secondary index + partial index, and a WITHOUT ROWID table with secondary index.
	for _, ddl := range []string{
		`CREATE TABLE rt(a INT, b INT)`,
		`CREATE TABLE wr(k INT PRIMARY KEY, v INT) WITHOUT ROWID`,
	} {
		st, _ := sqlparser.Parse(ddl)
		if err := runTx(func(tx *pager.Tx) error {
			_, err := (&CreateTableExec{Tx: tx, Catalog: wcat, SchemaRoot: 1, PageSize: 4096, Stmt: st[0].(*ast.CreateTableStmt)}).Run(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, spec := range []struct {
		tbl string
		sql string
		col int
	}{
		{"rt", `CREATE INDEX rt_b ON rt(b)`, 1},
		{"wr", `CREATE INDEX wr_v ON wr(v)`, 1},
	} {
		st, _ := sqlparser.Parse(spec.sql)
		if err := runTx(func(tx *pager.Tx) error {
			_, err := (&CreateIndexExec{
				Tx: tx, Catalog: wcat, Table: cat.Lookup(spec.tbl), ColOrdinals: []int{spec.col},
				SchemaRoot: 1, PageSize: 4096, Stmt: st[0].(*ast.CreateIndexStmt),
			}).Run(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tblName := range []string{"rt", "wr"} {
		if err := runTx(func(tx *pager.Tx) error {
			_, err := (&InsertExec{
				Tx: tx, Table: cat.Lookup(tblName), PageSize: 4096,
				Cols: []int{0, 1},
				Rows: [][]Eval{
					{constIntEval(1), constIntEval(10)},
					{constIntEval(2), constIntEval(20)},
				},
			}).Run(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	rtTbl := cat.Lookup("rt")
	wrTbl := cat.Lookup("wr")
	rtIdx := rtTbl.Indexes[0]
	wrIdx := wrTbl.Indexes[0]
	hdr := &format.DBHeader{PageSize: 4096}
	eval := NewEvalContext(ctx, nil, nil)

	// 1. Bad page size + maxErrors=1 early exit.
	badHdr := &format.DBHeader{PageSize: 300}
	if probs := CheckIntegrity(ctx, wp, badHdr, cat, eval, false, 1); len(probs) != 1 {
		t.Fatalf("bad page size probs = %v", probs)
	}
	// 2. sqlite_schema open failure + maxErrors=1 early exit.
	epSchema := &errPager{Pager: wp, failPage: map[pager.PageNo]error{1: errors.New("boom1")}}
	if probs := CheckIntegrity(ctx, epSchema, hdr, cat, eval, false, 1); len(probs) != 1 {
		t.Fatalf("schema open fail = %v", probs)
	}
	// 3. Unreadable freelist trunk page.
	flHdr := &format.DBHeader{PageSize: 4096, FreelistPages: 1, FreelistTrunk: 999}
	epFL := &errPager{Pager: wp, failPage: map[pager.PageNo]error{999: errors.New("bad trunk")}}
	if probs := CheckIntegrity(ctx, epFL, flHdr, cat, eval, true, 10); len(probs) == 0 || !strings.Contains(probs[0], "freelist") {
		t.Fatalf("freelist fail = %v", probs)
	}
	// 4. Table & index btree open errors + RootPage == 0 skip + maxErrors cap mid-loop.
	catWithZero := analyzer.NewCatalog()
	catWithZero.AddTable(&analyzer.Table{Name: "virt", RootPage: 0})
	catWithZero.AddTable(rtTbl)
	catWithZero.AddTable(wrTbl)
	rtTbl.Indexes = append(rtTbl.Indexes, &analyzer.Index{Name: "zero_idx", RootPage: 0})
	epRoots := &errPager{Pager: wp, failPage: map[pager.PageNo]error{
		pager.PageNo(rtTbl.RootPage): errors.New("rt fail"),
		pager.PageNo(wrTbl.RootPage): errors.New("wr fail"),
		pager.PageNo(rtIdx.RootPage): errors.New("rtIdx fail"),
		pager.PageNo(wrIdx.RootPage): errors.New("wrIdx fail"),
	}}
	if probs := CheckIntegrity(ctx, epRoots, hdr, catWithZero, eval, false, 10); len(probs) < 4 {
		t.Fatalf("expected >= 4 open errors, got %v", probs)
	}
	if probs := CheckIntegrity(ctx, epRoots, hdr, catWithZero, eval, false, 1); len(probs) != 1 {
		t.Fatalf("expected maxErrors=1 cap, got %v", probs)
	}
	if probs := CheckIntegrity(ctx, epRoots, hdr, catWithZero, eval, false, 2); len(probs) != 2 {
		t.Fatalf("expected maxErrors=2 cap, got %v", probs)
	}
	rtTbl.Indexes = []*analyzer.Index{rtIdx}

	// 5. Surplus non-partial index entry ("missing from table") + missing index entry ("row missing from index" & "wrong # of entries").
	if err := runTx(func(tx *pager.Tx) error {
		ins := &btree.IndexInserter{Tx: tx, RootPage: pager.PageNo(rtIdx.RootPage), PageSize: 4096}
		// Insert extra key (999, rowid=999) not in rt.
		return ins.Insert(ctx, format.EncodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: 999}, {Kind: format.ValueInt, Int: 999},
		}))
	}); err != nil {
		t.Fatal(err)
	}
	// Also delete legitimate key (10, rowid=1) from rt_b so there is both a missing and a surplus entry.
	if err := runTx(func(tx *pager.Tx) error {
		del := &btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(rtIdx.RootPage), PageSize: 4096}
		return del.Delete(ctx, format.EncodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: 10}, {Kind: format.ValueInt, Int: 1},
		}))
	}); err != nil {
		t.Fatal(err)
	}
	probs := CheckIntegrity(ctx, wp, hdr, cat, eval, false, 100)
	joined := strings.Join(probs, "\n")
	if !strings.Contains(joined, "missing from table") || !strings.Contains(joined, "row missing from index") {
		t.Fatalf("expected surplus + missing index errors, got:\n%s", joined)
	}
	// Cap at maxErrors=1 while detecting surplus / missing.
	if p1 := CheckIntegrity(ctx, wp, hdr, cat, eval, false, 1); len(p1) != 1 {
		t.Fatalf("maxErrors=1 surplus = %v", p1)
	}
	// Delete the surplus key too so actualCount != expectedCounts triggers "wrong # of entries".
	if err := runTx(func(tx *pager.Tx) error {
		del := &btree.IndexDeleter{Tx: tx, RootPage: pager.PageNo(rtIdx.RootPage), PageSize: 4096}
		return del.Delete(ctx, format.EncodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: 999}, {Kind: format.ValueInt, Int: 999},
		}))
	}); err != nil {
		t.Fatal(err)
	}
	probs = CheckIntegrity(ctx, wp, hdr, cat, eval, false, 100)
	if !strings.Contains(strings.Join(probs, "\n"), "wrong # of entries") {
		t.Fatalf("expected wrong # of entries, got %v", probs)
	}
	// Cap at maxErrors=1 while iterating missing expectedKeys.
	if p1 := CheckIntegrity(ctx, wp, hdr, cat, eval, false, 1); len(p1) != 1 {
		t.Fatalf("maxErrors=1 missing = %v", p1)
	}

	// 6. Out-of-order keys in rowid table, secondary index, WITHOUT ROWID table, and sqlite_schema (checkTableTree).
	swapTwoCells := func(pgno pager.PageNo, hdrOff int) {
		if err := runTx(func(tx *pager.Tx) error {
			pg, err := tx.DirtyPage(ctx, pgno)
			if err != nil {
				return err
			}
			pg[hdrOff], pg[hdrOff+1], pg[hdrOff+2], pg[hdrOff+3] = pg[hdrOff+2], pg[hdrOff+3], pg[hdrOff], pg[hdrOff+1]
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Swap cells in rt (LeafTable header=8), wr (LeafIndex header=8), wrIdx (LeafIndex header=8), sqlite_schema (page 1, header=108).
	swapTwoCells(pager.PageNo(rtTbl.RootPage), 8)
	swapTwoCells(pager.PageNo(wrTbl.RootPage), 8)
	swapTwoCells(pager.PageNo(wrIdx.RootPage), 8)
	swapTwoCells(1, 108)

	// Test both uncapped and maxErrors=1 for out-of-order breaks.
	probs = CheckIntegrity(ctx, wp, hdr, cat, eval, true, 100)
	joined = strings.Join(probs, "\n")
	for _, want := range []string{"sqlite_schema", "out of order in table rt", "out of order in WITHOUT ROWID table wr", "out of order in index wr_v"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in problems:\n%s", want, joined)
		}
	}
	if p1 := CheckIntegrity(ctx, wp, hdr, cat, eval, true, 1); len(p1) != 1 {
		t.Fatalf("maxErrors=1 checkTableTree = %v", p1)
	}
	// Restore sqlite_schema order so we can test maxErrors=1 inside rt/wr/wrIdx loops.
	swapTwoCells(1, 108)
	onlyRt := analyzer.NewCatalog()
	onlyRt.AddTable(rtTbl)
	if p1 := CheckIntegrity(ctx, wp, hdr, onlyRt, eval, true, 1); len(p1) != 1 {
		t.Fatalf("maxErrors=1 rt out-of-order = %v", p1)
	}
	onlyWr := analyzer.NewCatalog()
	onlyWr.AddTable(wrTbl)
	if p1 := CheckIntegrity(ctx, wp, hdr, onlyWr, eval, true, 1); len(p1) != 1 {
		t.Fatalf("maxErrors=1 wr out-of-order = %v", p1)
	}
	swapTwoCells(pager.PageNo(wrTbl.RootPage), 8) // fix wr order so wrIdx hits maxErrors=1
	if p1 := CheckIntegrity(ctx, wp, hdr, onlyWr, eval, true, 1); len(p1) != 1 {
		t.Fatalf("maxErrors=1 wrIdx out-of-order = %v", p1)
	}

	// 7. Trigger decode errors reliably in rowid table (bad record payload) and
	// WITHOUT ROWID table (too few columns in record), plus idx.RootPage == 0 in recordExpectedIndexKeys.
	swapTwoCells(pager.PageNo(rtTbl.RootPage), 8) // restore rt order
	if err := runTx(func(tx *pager.Tx) error {
		return (&btree.SplittingInserter{Tx: tx, RootPage: pager.PageNo(rtTbl.RootPage), PageSize: 4096}).Insert(ctx, 99, []byte{0x7f})
	}); err != nil {
		t.Fatal(err)
	}
	rtTbl.Indexes = append(rtTbl.Indexes, &analyzer.Index{Name: "zero_idx", RootPage: 0})
	if probs := CheckIntegrity(ctx, wp, hdr, onlyRt, eval, false, 1); len(probs) != 1 || !strings.Contains(probs[0], "decode rowid") {
		t.Fatalf("expected decode rowid error, got %v", probs)
	}
	badWr := *wrTbl
	badWr.Columns = nil
	badWr.Constraints = nil
	badWrCat := analyzer.NewCatalog()
	badWrCat.AddTable(&badWr)
	if probs := CheckIntegrity(ctx, wp, hdr, badWrCat, eval, false, 1); len(probs) != 1 || !strings.Contains(probs[0], "decode row") {
		t.Fatalf("expected decode row error in WITHOUT ROWID, got %v", probs)
	}
	rtTbl.Indexes = []*analyzer.Index{rtIdx}

	// 8. Trigger cur.Next(ctx) traversal errors on multi-page B-Trees for
	// rowid table, WITHOUT ROWID table, secondary index, and checkTableTree.
	wp2, _ := newExecTestDB(t, false)
	cat2 := analyzer.NewCatalog()
	wcat2 := WrapCatalog(cat2)
	runTx2 := func(fn func(tx *pager.Tx) error) error {
		tx, err := wp2.Begin(ctx, pager.TxWrite)
		if err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit(ctx)
	}
	for _, ddl := range []string{
		`CREATE TABLE big_rt(a INT, b TEXT)`,
		`CREATE TABLE big_wr(k TEXT PRIMARY KEY, v TEXT) WITHOUT ROWID`,
	} {
		st, _ := sqlparser.Parse(ddl)
		if err := runTx2(func(tx *pager.Tx) error {
			_, err := (&CreateTableExec{Tx: tx, Catalog: wcat2, SchemaRoot: 1, PageSize: 4096, Stmt: st[0].(*ast.CreateTableStmt)}).Run(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	idxSt2, _ := sqlparser.Parse(`CREATE INDEX big_idx ON big_rt(b)`)
	if err := runTx2(func(tx *pager.Tx) error {
		_, err := (&CreateIndexExec{
			Tx: tx, Catalog: wcat2, Table: cat2.Lookup("big_rt"), ColOrdinals: []int{1},
			SchemaRoot: 1, PageSize: 4096, Stmt: idxSt2[0].(*ast.CreateIndexStmt),
		}).Run(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pad := strings.Repeat("x", 220)
	constTextEval := func(s string) Eval {
		return func(_ *Row, _ *EvalContext) (format.Value, error) {
			return format.Value{Kind: format.ValueText, Bytes: []byte(s)}, nil
		}
	}
	var rtRows, wrRows [][]Eval
	for i := 0; i < 40; i++ {
		k := string(rune('A'+i/26)) + string(rune('a'+i%26)) + pad
		rtRows = append(rtRows, []Eval{constIntEval(int64(i)), constTextEval(k)})
		wrRows = append(wrRows, []Eval{constTextEval(k), constTextEval("v")})
	}
	if err := runTx2(func(tx *pager.Tx) error {
		if _, err := (&InsertExec{Tx: tx, Table: cat2.Lookup("big_rt"), PageSize: 4096, Cols: []int{0, 1}, Rows: rtRows}).Run(ctx); err != nil {
			return err
		}
		_, err := (&InsertExec{Tx: tx, Table: cat2.Lookup("big_wr"), PageSize: 4096, Cols: []int{0, 1}, Rows: wrRows}).Run(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rightChild := func(root pager.PageNo) pager.PageNo {
		pg, err := wp2.ReadPage(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		return pager.PageNo(binary.BigEndian.Uint32(pg[8:12]))
	}
	bigRt := cat2.Lookup("big_rt")
	bigWr := cat2.Lookup("big_wr")
	bigIdx := bigRt.Indexes[0]
	failMap := map[pager.PageNo]error{
		rightChild(pager.PageNo(bigRt.RootPage)):  errors.New("rt next fail"),
		rightChild(pager.PageNo(bigWr.RootPage)):  errors.New("wr next fail"),
		rightChild(pager.PageNo(bigIdx.RootPage)): errors.New("idx next fail"),
	}
	ep2 := &errPager{Pager: wp2, failPage: failMap}
	probs2 := CheckIntegrity(ctx, ep2, hdr, cat2, eval, true, 100)
	joined2 := strings.Join(probs2, "\n")
	if !strings.Contains(joined2, "btree traversal failed") || !strings.Contains(joined2, "index traversal failed") {
		t.Fatalf("expected traversal failures on split trees, got:\n%s", joined2)
	}
	// Also cover checkTableTree cur.Next() error directly on bigRt root.
	var treeProbs []string
	checkTableTree(ctx, ep2, pager.PageNo(bigRt.RootPage), "big_rt", func(msg string) bool {
		treeProbs = append(treeProbs, msg)
		return true
	})
	if len(treeProbs) == 0 || !strings.Contains(treeProbs[0], "btree traversal failed") {
		t.Fatalf("expected checkTableTree traversal failure, got %v", treeProbs)
	}
}

func TestSQLite355_RemainingExecCoverageBranches(t *testing.T) {
	ctx := context.Background()
	// 1. jsonb.go: unquoted label starting with \uXXXX escape.
	if _, err := jsonbFromText(`{\u0061:1}`); err != nil {
		t.Fatalf("jsonbFromText escaped unquoted label: %v", err)
	}

	// 2. alter_rewrite.go: UNION left erroring before Right + INSERT VALUES with subquery.
	cat := analyzer.NewCatalog()
	cat.AddTable(&analyzer.Table{Name: "t1", Columns: []analyzer.Column{{Name: "x"}}})
	cat.AddTable(&analyzer.Table{Name: "t2", Columns: []analyzer.Column{{Name: "x"}}})
	wcat := WrapCatalog(cat)
	if err := checkRenameColumnInJoin(`CREATE VIEW v AS SELECT 1 FROM t1 JOIN t2 USING(x) UNION SELECT 2`, "view", "v", "t1", "x", wcat); err == nil {
		t.Fatalf("expected UNION left USING error")
	}
	if err := checkRenameColumnInJoin(`CREATE TRIGGER tr AFTER INSERT ON t1 BEGIN INSERT INTO t1 VALUES ((SELECT 1 FROM t1 JOIN t2 USING(x))); END`, "trigger", "tr", "t1", "x", wcat); err == nil {
		t.Fatalf("expected INSERT VALUES subquery USING error")
	}

	// 3. dml_modify.go: rowid UPDATE (!oldInc && !newInc) and WITHOUT ROWID UPDATE OR IGNORE
	// rolling back partial index plan where !p.delOld (restoreDeletedSecondaryIndexes skip).
	wp, _ := newExecTestDB(t, false)
	cat3 := analyzer.NewCatalog()
	wcat3 := WrapCatalog(cat3)
	runTx3 := func(fn func(tx *pager.Tx) error) error {
		tx, err := wp.Begin(ctx, pager.TxWrite)
		if err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit(ctx)
	}
	for _, ddl := range []string{
		`CREATE TABLE rp(a INT, b INT)`,
		`CREATE TABLE wp(k INT PRIMARY KEY, v INT) WITHOUT ROWID`,
	} {
		st, _ := sqlparser.Parse(ddl)
		if err := runTx3(func(tx *pager.Tx) error {
			_, err := (&CreateTableExec{Tx: tx, Catalog: wcat3, SchemaRoot: 1, PageSize: 4096, Stmt: st[0].(*ast.CreateTableStmt)}).Run(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, spec := range []struct {
		tbl string
		sql string
	}{
		{"rp", `CREATE INDEX rp_pos ON rp(b) WHERE b > 0`},
		{"wp", `CREATE INDEX wp_pos ON wp(v) WHERE v > 0`},
	} {
		st, _ := sqlparser.Parse(spec.sql)
		if err := runTx3(func(tx *pager.Tx) error {
			_, err := (&CreateIndexExec{
				Tx: tx, Catalog: wcat3, Table: cat3.Lookup(spec.tbl), ColOrdinals: []int{1},
				SchemaRoot: 1, PageSize: 4096, Stmt: st[0].(*ast.CreateIndexStmt),
			}).Run(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Rowid table: row with b=-5 updated to b=-6 -> !oldInc && !newInc continue.
	if err := runTx3(func(tx *pager.Tx) error {
		if _, err := (&InsertExec{Tx: tx, Table: cat3.Lookup("rp"), PageSize: 4096, Cols: []int{0, 1}, Rows: [][]Eval{{constIntEval(1), constIntEval(-5)}}}).Run(ctx); err != nil {
			return err
		}
		_, err := (&UpdateExec{Tx: tx, Table: cat3.Lookup("rp"), PageSize: 4096, Sets: []UpdateSet{{ColIdx: 1, Eval: constIntEval(-6)}}}).Run(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// WITHOUT ROWID table: rows (1, 10) and (2, -5); UPDATE OR IGNORE row 2 to k=1, v=20 ->
	// delOld=false, insNew=true; primary PK insert collides with k=1 -> restoreDeletedSecondaryIndexes hits !p.delOld continue!
	if err := runTx3(func(tx *pager.Tx) error {
		if _, err := (&InsertExec{
			Tx: tx, Table: cat3.Lookup("wp"), PageSize: 4096, Cols: []int{0, 1},
			Rows: [][]Eval{{constIntEval(1), constIntEval(10)}, {constIntEval(2), constIntEval(-5)}},
		}).Run(ctx); err != nil {
			return err
		}
		whereK2 := func(r *Row, _ *EvalContext) (format.Value, error) {
			if r.Values[0].Int == 2 {
				return format.Value{Kind: format.ValueInt, Int: 1}, nil
			}
			return format.Value{Kind: format.ValueInt, Int: 0}, nil
		}
		_, err := (&UpdateExec{
			Tx: tx, Table: cat3.Lookup("wp"), PageSize: 4096,
			ConflictAction: "IGNORE",
			Where:          whereK2,
			Sets:           []UpdateSet{{ColIdx: 0, Eval: constIntEval(1)}, {ColIdx: 1, Eval: constIntEval(20)}},
		}).Run(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSQLite355_AlterNotNullEdges(t *testing.T) {
	ctx := context.Background()
	wp, _ := newExecTestDB(t, false)
	cat := analyzer.NewCatalog()
	wcat := WrapCatalog(cat)

	run := func(fn func(tx *pager.Tx) error) error {
		tx, err := wp.Begin(ctx, pager.TxWrite)
		if err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit(ctx)
	}

	// Create rowid table (with valid generated col and bad generated col) + WITHOUT ROWID table.
	for _, ddl := range []string{
		"CREATE TABLE wt(k INT PRIMARY KEY, v INT) WITHOUT ROWID",
		"CREATE TABLE gt(id INT PRIMARY KEY, a INT, g INT GENERATED ALWAYS AS (a + 1) VIRTUAL)",
	} {
		st, err := sqlparser.Parse(ddl)
		if err != nil {
			t.Fatal(err)
		}
		if err := run(func(tx *pager.Tx) error {
			_, err := (&CreateTableExec{Tx: tx, Catalog: wcat, SchemaRoot: 1, PageSize: 4096, Stmt: st[0].(*ast.CreateTableStmt)}).Run(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Seed rows.
	if err := run(func(tx *pager.Tx) error {
		if _, err := (&InsertExec{Tx: tx, Table: cat.Lookup("wt"), PageSize: 4096, Cols: []int{0, 1}, Rows: [][]Eval{{constIntEval(1), constIntEval(2)}}}).Run(ctx); err != nil {
			return err
		}
		_, err := (&InsertExec{Tx: tx, Table: cat.Lookup("gt"), PageSize: 4096, Cols: []int{0, 1}, Rows: [][]Eval{{constIntEval(1), constIntEval(10)}}}).Run(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	alter := func(sql string, schemaRoot pager.PageNo) error {
		st, err := sqlparser.Parse(sql)
		if err != nil {
			return err
		}
		return run(func(tx *pager.Tx) error {
			_, err := (&AlterTableExec{Tx: tx, Catalog: wcat, SchemaRoot: schemaRoot, PageSize: 4096, Stmt: st[0].(*ast.AlterTableStmt)}).Run(ctx)
			return err
		})
	}

	// Missing column errors.
	if err := alter("ALTER TABLE wt ALTER missing SET NOT NULL", 1); err == nil {
		t.Fatal("expected missing col error on SET NOT NULL")
	}
	if err := alter("ALTER TABLE wt ALTER missing DROP NOT NULL", 1); err == nil {
		t.Fatal("expected missing col error on DROP NOT NULL")
	}
	// WITHOUT ROWID SET NOT NULL success.
	if err := alter("ALTER TABLE wt ALTER v SET NOT NULL", 1); err != nil {
		t.Fatalf("WITHOUT ROWID SET NOT NULL: %v", err)
	}
	// Generated column valid eval and compile error and runtime eval error.
	if err := alter("ALTER TABLE gt ALTER g SET NOT NULL", 1); err != nil {
		t.Fatalf("generated col SET NOT NULL: %v", err)
	}
	gt := cat.Lookup("gt")
	origGen := gt.Columns[2].Generated
	gt.Columns[2].Generated = &ast.FuncCall{Name: "json", Args: []ast.Expr{&ast.Literal{Kind: ast.LitString, Str: "{"}}}
	if err := run(func(tx *pager.Tx) error {
		ae := &AlterTableExec{Tx: tx, Catalog: wcat, SchemaRoot: 1, PageSize: 4096, Stmt: &ast.AlterTableStmt{AlterCol: "g"}}
		_, err := ae.alterSetNotNull(ctx, gt, nil, 0, true)
		return err
	}); err == nil {
		t.Fatal("expected eval error for malformed json generated func")
	}
	gt.Columns[2].Generated = &ast.SubqueryExpr{}
	if err := alter("ALTER TABLE gt ALTER g SET NOT NULL", 1); err == nil {
		t.Fatal("expected compile error for unsupported generated expr")
	}
	gt.Columns[2].Generated = origGen

	// replaceSchemaRow failure via direct calls with invalid SchemaRoot=9999.
	wt := cat.Lookup("wt")
	oldRow := []format.Value{{}, {}, {}, {}, {Kind: format.ValueText, Bytes: []byte("CREATE TABLE wt(k INT PRIMARY KEY, v INT NOT NULL) WITHOUT ROWID")}}
	if err := run(func(tx *pager.Tx) error {
		ae := &AlterTableExec{Tx: tx, Catalog: wcat, SchemaRoot: 9999, PageSize: 4096, Stmt: &ast.AlterTableStmt{AlterCol: "v"}}
		_, err := ae.alterSetNotNull(ctx, wt, oldRow, 1, false)
		return err
	}); err == nil {
		t.Fatal("expected replaceSchemaRow error on SET NOT NULL")
	}
	if err := run(func(tx *pager.Tx) error {
		ae := &AlterTableExec{Tx: tx, Catalog: wcat, SchemaRoot: 9999, PageSize: 4096, Stmt: &ast.AlterTableStmt{AlterCol: "v"}}
		_, err := ae.alterDropNotNull(ctx, wt, oldRow, 1, false)
		return err
	}); err == nil {
		t.Fatal("expected replaceSchemaRow error on DROP NOT NULL")
	}
}
