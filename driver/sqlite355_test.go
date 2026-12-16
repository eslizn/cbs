package driver

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	sqlparser "github.com/eslizn/cbs/sql/parser"
)

func openMem355(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open :memory:: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mustExec355(t *testing.T, db *sql.DB, q string) {
	t.Helper()
	if _, err := db.Exec(q); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func mustQueryStr355(t *testing.T, db *sql.DB, q string) string {
	t.Helper()
	var s sql.NullString
	if err := db.QueryRow(q).Scan(&s); err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	if !s.Valid {
		return "<NULL>"
	}
	return s.String
}

func TestSQLite355_VersionAndMetadata(t *testing.T) {
	db := openMem355(t)
	if got := mustQueryStr355(t, db, "SELECT sqlite_version()"); got != "3.55.0" {
		t.Fatalf("sqlite_version() = %q, want 3.55.0", got)
	}
	if got := mustQueryStr355(t, db, "SELECT sqlite_source_id()"); !strings.HasPrefix(got, "2026-12-07 ") {
		t.Fatalf("sqlite_source_id() = %q, want 2026-12-07 ...", got)
	}
}

func TestSQLite355_IntegrityCheckWithoutRowIDAndPartialIndex(t *testing.T) {
	db := openMem355(t)
	mustExec355(t, db, `CREATE TABLE wr(k1 INT, k2 TEXT, v INT, PRIMARY KEY(k1, k2)) WITHOUT ROWID`)
	mustExec355(t, db, `CREATE INDEX wr_v ON wr(v) WHERE v > 0`)
	mustExec355(t, db, `INSERT INTO wr VALUES (1,'a',10),(2,'b',-5),(3,'c',20)`)

	if got := mustQueryStr355(t, db, `PRAGMA quick_check`); got != "ok" {
		t.Fatalf("PRAGMA quick_check on healthy WITHOUT ROWID = %q, want ok", got)
	}
	if got := mustQueryStr355(t, db, `PRAGMA integrity_check`); got != "ok" {
		t.Fatalf("PRAGMA integrity_check on healthy WITHOUT ROWID = %q, want ok", got)
	}

	// Inject a surplus entry into the partial index directly via pager/btree
	// and verify PRAGMA integrity_check detects it (SQLite 3.55.0).
	ctx := context.Background()
	rawConn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = rawConn.Raw(func(dc any) error {
		c := dc.(*Conn)
		tbl := c.catalog.Lookup("wr")
		if tbl == nil || len(tbl.Indexes) == 0 {
			return fmt.Errorf("missing wr table or partial index")
		}
		idx := tbl.Indexes[0]
		tx, err := c.wpager.Begin(ctx, pager.TxWrite)
		if err != nil {
			return err
		}
		ins := &btree.IndexInserter{
			Tx:       tx,
			RootPage: pager.PageNo(idx.RootPage),
			PageSize: c.hdr.PageSize,
			Reserved: uint32(c.hdr.ReservedPerPage),
		}
		// Surplus key for row (2,'b',-5) which does NOT match WHERE v > 0.
		surplus := format.EncodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: -5},
			{Kind: format.ValueInt, Int: 2},
			{Kind: format.ValueText, Bytes: []byte("b")},
		})
		if err := ins.Insert(ctx, surplus); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit(ctx)
	})
	_ = rawConn.Close()
	if err != nil {
		t.Fatalf("inject surplus partial index entry: %v", err)
	}

	if got := mustQueryStr355(t, db, `PRAGMA integrity_check`); got == "ok" || !strings.Contains(got, "surplus") {
		t.Fatalf("PRAGMA integrity_check failed to detect partial-index surplus entry: got %q", got)
	}
}

func TestSQLite355_QuickCheckWithoutRowIDOutOfOrderPK(t *testing.T) {
	db := openMem355(t)
	mustExec355(t, db, `CREATE TABLE wr(k INT PRIMARY KEY, v TEXT) WITHOUT ROWID`)
	mustExec355(t, db, `INSERT INTO wr VALUES (10, 'ten'), (20, 'twenty')`)

	// Corrupt the leaf index page by swapping the two cell pointers so the
	// keys appear as (20, 10) instead of (10, 20).
	ctx := context.Background()
	rawConn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = rawConn.Raw(func(dc any) error {
		c := dc.(*Conn)
		tbl := c.catalog.Lookup("wr")
		tx, err := c.wpager.Begin(ctx, pager.TxWrite)
		if err != nil {
			return err
		}
		pg, err := tx.DirtyPage(ctx, pager.PageNo(tbl.RootPage))
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		// LeafIndex header is 8 bytes; cell pointers start at offset 8 (2 bytes each).
		pg[8], pg[9], pg[10], pg[11] = pg[10], pg[11], pg[8], pg[9]
		return tx.Commit(ctx)
	})
	_ = rawConn.Close()
	if err != nil {
		t.Fatalf("corrupt WITHOUT ROWID order: %v", err)
	}

	if got := mustQueryStr355(t, db, `PRAGMA quick_check`); got == "ok" || !strings.Contains(got, "out of order") {
		t.Fatalf("PRAGMA quick_check failed to detect out-of-order WITHOUT ROWID PK: got %q", got)
	}
}

func TestSQLite355_PrintfHashWidthAndJSONConversions(t *testing.T) {
	db := openMem355(t)
	cases := []struct {
		sql  string
		want string
	}{
		// SQLite 3.55.0: #-flag prefix counts toward field width under zero-pad.
		{`SELECT printf('%#06x', 1)`, `0x0001`},
		{`SELECT printf('%#06X', 1)`, `0X0001`},
		{`SELECT printf('%#05o', 1)`, `00001`},
		{`SELECT printf('%#06x', 0)`, `000000`},
		{`SELECT printf('%#6x', 1)`, `   0x1`},
		// SQLite 3.54.0: %J and %j JSON string conversions.
		{`SELECT printf('%J', NULL)`, `null`},
		{`SELECT typeof(printf('%j', NULL)) || ':' || length(printf('%j', NULL))`, `text:0`},
		{`SELECT printf('%J', 'a"b\c' || char(8,9,10,12,13,1))`, `"a\"b\\c\b\t\n\f\r\u0001"`},
		{`SELECT printf('%j', 'hi"there')`, `hi\"there`},
		{`SELECT format('%!.3J', 'héllo')`, `"hél"`},
		{`SELECT printf('%8J', 'hi')`, `    "hi"`},
		{`SELECT printf('%-8J', 'hi')`, `"hi"    `},
	}
	for _, tc := range cases {
		if got := mustQueryStr355(t, db, tc.sql); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.sql, got, tc.want)
		}
	}
}

func TestSQLite355_DateTimeModifiers(t *testing.T) {
	db := openMem355(t)
	cases := []struct {
		sql  string
		want string
	}{
		{`SELECT date('2026-12-16', 'weekday -0')`, `2026-12-13`},
		{`SELECT date('2026-12-16', 'weekday -3')`, `2026-12-16`},
		{`SELECT date('2026-12-16', 'weekday -4')`, `2026-12-10`},
		{`SELECT date('2026-12-16', 'weekday -7')`, `<NULL>`},
		{`SELECT date('2026-12-16', 'weekday 5.1')`, `<NULL>`},
		{`SELECT datetime('2024-02-10 08:15:00', 'end of month', 'subsec')`, `2024-02-29 23:59:59.999`},
		{`SELECT datetime('2023-02-10 08:15:00', 'end of month')`, `2023-02-28 23:59:59`},
		{`SELECT datetime('9999-12-01', 'end of month')`, `9999-12-31 23:59:59`},
		{`SELECT datetime('2024-02-10', 'end of year')`, `2024-12-31 23:59:59`},
		{`SELECT datetime('2024-02-10 08:15:00', 'end of day', 'subsec')`, `2024-02-10 23:59:59.999`},
		{`SELECT datetime('2024-02-10', 'end  of day')`, `<NULL>`},
	}
	for _, tc := range cases {
		if got := mustQueryStr355(t, db, tc.sql); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.sql, got, tc.want)
		}
	}
}

func TestSQLite355_AlterTableRowIDAndJoins(t *testing.T) {
	db := openMem355(t)
	mustExec355(t, db, `CREATE TABLE t(a INT, b INT)`)
	for _, bad := range []string{
		`ALTER TABLE t ADD COLUMN rowid INT`,
		`ALTER TABLE t ADD COLUMN _ROWID_ INT`,
		`ALTER TABLE t ADD COLUMN oid INT`,
		`ALTER TABLE t RENAME COLUMN a TO rowid`,
		`ALTER TABLE t RENAME COLUMN a TO _rowid_`,
		`ALTER TABLE t RENAME COLUMN a TO oid`,
	} {
		if _, err := db.Exec(bad); err == nil {
			t.Errorf("%q unexpectedly succeeded", bad)
		}
	}
	// Existing table with explicit rowid column still blocks rename/drop per 3.54.0+.
	mustExec355(t, db, `CREATE TABLE tr(rowid INT, x INT)`)
	if _, err := db.Exec(`ALTER TABLE tr RENAME COLUMN rowid TO r2`); err == nil {
		t.Error("RENAME COLUMN rowid unexpectedly succeeded")
	}
	if _, err := db.Exec(`ALTER TABLE tr DROP COLUMN rowid`); err == nil {
		t.Error("DROP COLUMN rowid unexpectedly succeeded")
	}
	// WITHOUT ROWID tables have no rowid alias, so oid is allowed.
	mustExec355(t, db, `CREATE TABLE wr(k INT PRIMARY KEY, v INT) WITHOUT ROWID`)
	mustExec355(t, db, `ALTER TABLE wr ADD COLUMN oid INT`)

	// USING / NATURAL JOIN view checks (SQLite 3.55.0).
	mustExec355(t, db, `CREATE TABLE j1(a INT, b INT)`)
	mustExec355(t, db, `CREATE TABLE j2(a INT, c INT)`)
	mustExec355(t, db, `CREATE VIEW v_using AS SELECT * FROM j1 JOIN j2 USING(a)`)
	if _, err := db.Exec(`ALTER TABLE j1 RENAME COLUMN a TO a2`); err == nil || !strings.Contains(err.Error(), "USING") {
		t.Errorf("expected USING error, got: %v", err)
	}
	// Unrelated column rename still succeeds.
	mustExec355(t, db, `ALTER TABLE j1 RENAME COLUMN b TO b2`)

	mustExec355(t, db, `CREATE TABLE j3(a INT, b INT)`)
	mustExec355(t, db, `CREATE VIEW v_self AS SELECT * FROM j3 x JOIN j3 y USING(a)`)
	if _, err := db.Exec(`ALTER TABLE j3 RENAME COLUMN a TO a2`); err == nil || !strings.Contains(err.Error(), "USING") {
		t.Errorf("expected self-join USING error, got: %v", err)
	}

	mustExec355(t, db, `CREATE TABLE n1(a INT, b INT)`)
	mustExec355(t, db, `CREATE TABLE n2(a INT, c INT)`)
	mustExec355(t, db, `CREATE VIEW v_nat AS SELECT * FROM n1 NATURAL JOIN n2`)
	if _, err := db.Exec(`ALTER TABLE n1 RENAME COLUMN a TO a2`); err == nil || !strings.Contains(err.Error(), "NATURAL JOIN") {
		t.Errorf("expected NATURAL JOIN error, got: %v", err)
	}
}

func TestSQLite355_JSON5KeywordLabelsAndLargeInts(t *testing.T) {
	db := openMem355(t)
	if got := mustQueryStr355(t, db, `SELECT json('{Infinity:1, NaN:2, true:3, false:4, null:5}')`); got != `{"Infinity":1,"NaN":2,"true":3,"false":4,"null":5}` {
		t.Fatalf("json() keyword labels = %q", got)
	}
	if got := mustQueryStr355(t, db, `SELECT jsonb_extract(jsonb('{Infinity:1, true:2}'), '$.Infinity')`); got != "1" {
		t.Fatalf("jsonb_extract Infinity label = %q", got)
	}
	if got := mustQueryStr355(t, db, `SELECT json('0x10000000000000000')`); got != `1.8446744073709552e+19` {
		t.Fatalf("json(0x10000000000000000) = %q", got)
	}
	var f float64
	if err := db.QueryRow(`SELECT json_extract('0x8000000000000000', '$')`).Scan(&f); err != nil {
		t.Fatalf("json_extract hex > int64: %v", err)
	}
	if f != float64(uint64(1<<63)) {
		t.Fatalf("json_extract(0x8000000000000000) = %v, want %v", f, float64(uint64(1<<63)))
	}
	big400 := "1" + strings.Repeat("0", 400)
	if err := db.QueryRow(`SELECT json_extract('` + big400 + `', '$')`).Scan(&f); err != nil {
		t.Fatalf("json_extract 400-digit int: %v", err)
	}
	if !math.IsInf(f, 1) {
		t.Fatalf("json_extract 400-digit int = %v, want +Inf", f)
	}
}

func TestSQLite355_FTS5ContentlessDeleteAndShadowGuards(t *testing.T) {
	db := openMem355(t)
	mustExec355(t, db, `CREATE VIRTUAL TABLE f1 USING fts5(x, content='', contentless_delete=1)`)
	if _, err := db.Exec(`INSERT INTO f1(f1, rank) VALUES('secure-delete', 1)`); err == nil || !strings.Contains(err.Error(), "secure-delete") {
		t.Fatalf("expected secure-delete error on contentless_delete=1, got: %v", err)
	}
	if _, err := db.Exec(`CREATE VIRTUAL TABLE f_bad USING fts5(x, contentless_delete=1)`); err == nil {
		t.Error("contentless_delete=1 without content='' unexpectedly succeeded")
	}
	mustExec355(t, db, `CREATE VIRTUAL TABLE f2 USING fts5(x)`)
	mustExec355(t, db, `INSERT INTO f2(f2, rank) VALUES('secure-delete', 1)`)
	mustExec355(t, db, `INSERT INTO f2(f2, rank) VALUES('secure-delete', 0)`)

	// Shadow table protection under SQLITE_DBCONFIG_DEFENSIVE (SQLite 3.55.0).
	ctx := context.Background()
	rawConn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := rawConn.Raw(func(dc any) error {
		dc.(*Conn).SetDefensive(true)
		return nil
	}); err != nil {
		_ = rawConn.Close()
		t.Fatal(err)
	}
	_ = rawConn.Close()

	if _, err := db.Exec(`CREATE INDEX idx_shadow ON f2_data(block)`); err == nil || !strings.Contains(err.Error(), "may not be indexed") {
		t.Fatalf("expected shadow CREATE INDEX error in defensive mode, got: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE f2_data ADD COLUMN extra INT`); err == nil || !strings.Contains(err.Error(), "may not be altered") {
		t.Fatalf("expected shadow ALTER TABLE error in defensive mode, got: %v", err)
	}
	if _, err := db.Exec(`DROP TABLE f2_data`); err == nil || !strings.Contains(err.Error(), "may not be dropped") {
		t.Fatalf("expected shadow DROP TABLE error in defensive mode, got: %v", err)
	}
	if _, err := db.Exec(`CREATE TRIGGER tr_sh AFTER INSERT ON f2_data BEGIN SELECT 1; END`); err == nil || !strings.Contains(err.Error(), "cannot create triggers on shadow tables") {
		t.Fatalf("expected shadow CREATE TRIGGER error in defensive mode, got: %v", err)
	}
}

func TestSQLite355_DoSLimitsAndDDLGuards(t *testing.T) {
	db := openMem355(t)

	// 1. SQLITE_LIMIT_EXPR_DEPTH (nested subqueries).
	sub := "1"
	for i := 0; i < 1005; i++ {
		sub = "(SELECT " + sub + ")"
	}
	if _, err := db.Query("SELECT " + sub); err == nil || !strings.Contains(err.Error(), "Expression tree is too large") {
		t.Fatalf("expected expr depth error on deeply nested subqueries, got: %v", err)
	}

	// 2. SQLITE_LIMIT_EXPR_DEPTH (generated column chain).
	var cols []string
	cols = append(cols, "c0 INT")
	for i := 1; i <= 1005; i++ {
		cols = append(cols, fmt.Sprintf("c%d INT GENERATED ALWAYS AS (c%d + 1) VIRTUAL", i, i-1))
	}
	if _, err := db.Exec("CREATE TABLE gen_deep(" + strings.Join(cols, ",") + ")"); err == nil || !strings.Contains(err.Error(), "generated columns nested too deep") {
		t.Fatalf("expected generated column depth error on deep chain, got: %v", err)
	}

	// 3. SQLITE_LIMIT_CTES (exponential CTE join DoS bomb).
	var ctes []string
	ctes = append(ctes, "c0 AS (SELECT 1 AS x)")
	for i := 1; i <= 18; i++ {
		ctes = append(ctes, fmt.Sprintf("c%d AS (SELECT a.x FROM c%d a, c%d b)", i, i-1, i-1))
	}
	if _, err := db.Query("WITH " + strings.Join(ctes, ", ") + " SELECT * FROM c18"); err == nil || !strings.Contains(err.Error(), "too many CTEs") {
		t.Fatalf("expected too many CTEs error on exponential CTE bomb, got: %v", err)
	}

	// 4. SQLITE_LIMIT_TRIGGER_STEPS (tested via lowered threshold).
	prevTrig := sqlparser.MaxTriggerSteps
	sqlparser.MaxTriggerSteps = 3
	t.Cleanup(func() { sqlparser.MaxTriggerSteps = prevTrig })
	mustExec355(t, db, `CREATE TABLE tr_t(a INT)`)
	if _, err := db.Exec(`CREATE TRIGGER tr_many AFTER INSERT ON tr_t BEGIN SELECT 1; SELECT 2; SELECT 3; SELECT 4; END`); err == nil || !strings.Contains(err.Error(), "too many statements in trigger") {
		t.Fatalf("expected trigger steps error, got: %v", err)
	}

	// 5. SQLITE_LIMIT_SCHEMA (tested via lowered threshold).
	prevSchema := exec.MaxSchemaObjects
	exec.MaxSchemaObjects = 2
	t.Cleanup(func() { exec.MaxSchemaObjects = prevSchema })
	mustExec355(t, db, `CREATE TABLE s2(a INT)`)
	if _, err := db.Exec(`CREATE TABLE s3(a INT)`); err == nil || !strings.Contains(err.Error(), "too many schema objects") {
		t.Fatalf("expected too many schema objects error, got: %v", err)
	}

	// 6. Active-writer & reentrant-Prepare DDL lock guards + isShadowTable edges.
	ctx := context.Background()
	rawConn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := rawConn.Raw(func(dc any) error {
		c := dc.(*Conn)
		// Nested beginWriteTable covers activeWriters decrement path (n > 1).
		done1 := c.beginWriteTable("tr_t")
		done2 := c.beginWriteTable("tr_t")
		if err := c.guardDDL("tr_t"); err == nil {
			done2()
			done1()
			return fmt.Errorf("expected locked error during active write")
		}
		done2()
		done1()
		if err := c.guardDDL("tr_t"); err != nil {
			return fmt.Errorf("unexpected error after write ended: %v", err)
		}
		// isShadowTable false paths: empty name, nil catalog, non-shadow table.
		if c.isShadowTable("") || c.isShadowTable("tr_t") || (&Conn{}).isShadowTable("x") {
			return fmt.Errorf("isShadowTable returned unexpected true")
		}
		// Exercise every exec_* DDL guardDDL error branch while inPrepare > 0.
		c.inPrepare.Add(1)
		defer c.inPrepare.Add(-1)
		for _, ddl := range []string{
			`CREATE TABLE locked_t(a INT)`,
			`DROP TABLE tr_t`,
			`DROP INDEX IF EXISTS no_idx`,
			`DROP VIEW IF EXISTS no_v`,
			`CREATE TRIGGER locked_tr AFTER INSERT ON tr_t BEGIN SELECT 1; END`,
			`ALTER TABLE tr_t ADD COLUMN b INT`,
			`CREATE VIEW locked_v AS SELECT 1`,
			`CREATE INDEX locked_idx ON tr_t(a)`,
		} {
			stmts, perr := sqlparser.Parse(ddl)
			if perr != nil {
				return perr
			}
			st := &Stmt{conn: c, catalog: c.catalog, raw: stmts[0], schemaVersion: c.schemaVersion}
			if _, gerr := st.ExecContext(ctx, nil); gerr == nil || !strings.Contains(gerr.Error(), "locked") {
				return fmt.Errorf("DDL %q expected locked error, got %v", ddl, gerr)
			}
		}
		return nil
	}); err != nil {
		_ = rawConn.Close()
		t.Fatal(err)
	}
	_ = rawConn.Close()

	// PRAGMA integrity_check(N) maxErrors argument path.
	if got := mustQueryStr355(t, db, `PRAGMA integrity_check(1)`); got != "ok" {
		t.Fatalf("PRAGMA integrity_check(1) = %q, want ok", got)
	}
	_ = analyzer.MaxCTEs
}

func TestSQLite355_PlannerAndUpdateOptimizations(t *testing.T) {
	db := openMem355(t)
	// UNION ... LIMIT 1 returns first branch row (SQLite 3.54.0+), while INTERSECT LIMIT 1 does not shortcut.
	if got := mustQueryStr355(t, db, `SELECT 2 UNION SELECT 1 LIMIT 1`); got != "2" {
		t.Fatalf("SELECT 2 UNION SELECT 1 LIMIT 1 = %q, want 2", got)
	}
	if got := mustQueryStr355(t, db, `SELECT 1 INTERSECT SELECT 1 LIMIT 1`); got != "1" {
		t.Fatalf("SELECT 1 INTERSECT SELECT 1 LIMIT 1 = %q, want 1", got)
	}
	// expr OR TRUE / expr OR FALSE / AND TRUE/FALSE / IN (SELECT DISTINCT ...).
	mustExec355(t, db, `CREATE TABLE p(a INT, b INT, c TEXT)`)
	mustExec355(t, db, `CREATE INDEX idx_pa ON p(a)`)
	mustExec355(t, db, `CREATE INDEX idx_pexpr ON p(a + b)`)
	mustExec355(t, db, `INSERT INTO p VALUES (1, 10, 'x'), (2, 20, 'y'), (NULL, 30, 'z')`)

	for _, tc := range []struct {
		sql  string
		want string
	}{
		{`SELECT count(*) FROM p WHERE a = 1 OR 1`, "3"},
		{`SELECT count(*) FROM p WHERE 1 OR a = 1`, "3"},
		{`SELECT count(*) FROM p WHERE 0 OR a = 2`, "1"},
		{`SELECT count(*) FROM p WHERE a = 2 OR 0`, "1"},
		{`SELECT count(*) FROM p WHERE 1 AND a = 2`, "1"},
		{`SELECT count(*) FROM p WHERE a = 2 AND 1`, "1"},
		{`SELECT count(*) FROM p WHERE 0 AND a = 2`, "0"},
		{`SELECT count(*) FROM p WHERE a = 2 AND 0`, "0"},
		{`SELECT count(*) FROM p WHERE (a = 2 OR 0) AND (a = 2 OR 0)`, "1"},
		{`SELECT count(*) FROM p WHERE 1.5 OR a = 1`, "3"},
		{`SELECT count(*) FROM p WHERE 'x' OR a = 1`, "1"},
		{`SELECT count(*) FROM p WHERE 1 OR (( -a ) IS NULL AND a IS DISTINCT FROM 1 AND a BETWEEN 0 AND 5 AND c COLLATE NOCASE = 'x')`, "3"},
		{`SELECT count(*) FROM p WHERE 1 OR abs(a) > 0`, "3"},
		{`SELECT count(*) FROM p WHERE a IN (SELECT DISTINCT a FROM p WHERE b <= 20)`, "2"},
	} {
		if got := mustQueryStr355(t, db, tc.sql); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.sql, got, tc.want)
		}
	}
	if !exprIsPureForFold(nil) {
		t.Fatalf("exprIsPureForFold(nil) = false, want true")
	}
	if exprIsPureForFold(&ast.FuncCall{Name: "abs"}) {
		t.Fatalf("exprIsPureForFold(FuncCall) = true, want false")
	}

	// UPDATE leaving expression index value (a+b) unchanged must keep index intact.
	mustExec355(t, db, `UPDATE p SET c = 'x2', a = 2, b = 9 WHERE c = 'x'`)
	if got := mustQueryStr355(t, db, `PRAGMA integrity_check`); got != "ok" {
		t.Fatalf("integrity_check after expression-index unchanged UPDATE = %q", got)
	}
	if got := mustQueryStr355(t, db, `SELECT c FROM p WHERE a + b = 11`); got != "x2" {
		t.Fatalf("query via unchanged expression index = %q, want x2", got)
	}
}
