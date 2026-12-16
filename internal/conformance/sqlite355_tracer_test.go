package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_SQLite355 runs differential checks against the pinned
// SQLite 3.55.0 reference binary for behavioral changes introduced across
// SQLite 3.54.0, 3.54.1, and 3.55.0.
func TestReferenceTracer_SQLite355(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := reference.Build(ctx, referenceRunner); err != nil {
		t.Fatal(err)
	}
	cbsRunner := buildCBSRunner(t, ctx)

	referenceClient, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer referenceClient.Close()
	cbsClient, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbsClient.Close()
	dir := t.TempDir()
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: filepath.Join(dir, "reference.db"), Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: filepath.Join(dir, "cbs.db"), Mode: "rwc"})

	scalarCases := []struct {
		id  string
		sql string
	}{
		// Baseline version & compile options.
		{id: "version", sql: "SELECT sqlite_version(), sqlite_source_id(), sqlite_compileoption_used('MAX_SCHEMA')"},

		// printf / format (3.54.0 & 3.55.0).
		{id: "printf.hash_zero_width", sql: "SELECT printf('%#06x', 1), printf('%#06X', 1), printf('%#05o', 1), printf('%#06x', 0), printf('%#6x', 1)"},
		{id: "printf.inf_alt_zero", sql: "SELECT printf('%!0.17g', 1e999), printf('%!0.17g', -1e999)"},
		{id: "printf.json_J_null", sql: "SELECT printf('%J', NULL), typeof(printf('%j', NULL)), length(printf('%j', NULL))"},
		{id: "printf.json_J_escape", sql: "SELECT printf('%J', 'a\"b\\c' || char(8,9,10,12,13,1)), printf('%j', 'hi\"there')"},
		{id: "printf.json_J_width_prec", sql: "SELECT format('%!.3J', 'héllo'), printf('%8J', 'hi'), printf('%-8J', 'hi'), printf('%.2j', 'abc')"},
		{id: "printf.empty_text", sql: "SELECT typeof(printf('')), length(printf('')), typeof(printf('%F', 1.0)), typeof(printf(NULL))"},
		{id: "abs.neg_zero", sql: "SELECT abs(-0.0), abs('-0.0')"},

		// datetime modifiers & negative year strftime (3.55.0).
		{id: "dt.weekday_neg", sql: "SELECT date('2026-12-16', 'weekday -0'), date('2026-12-16', 'weekday -3'), date('2026-12-16', 'weekday -4'), date('2026-12-16', 'weekday -6')"},
		{id: "dt.weekday_invalid", sql: "SELECT date('2026-12-16', 'weekday -7'), date('2026-12-16', 'weekday 5.1'), date('2026-12-16', 'weekday -0.5')"},
		{id: "dt.end_of", sql: "SELECT datetime('2024-02-10 08:15:00', 'end of month', 'subsec'), datetime('2023-02-10', 'end of month'), datetime('9999-12-01', 'end of month'), datetime('2024-02-10', 'end of year'), datetime('2024-02-10 08:15:00', 'end of day', 'subsec'), datetime('2024-02-10', 'end  of day')"},
		{id: "dt.strftime_neg_year", sql: "SELECT strftime('%Y|%F|%G|%g', '-0001-06-15'), strftime('%Y|%F|%G|%g', '-0123-06-15')"},

		// JSON5 unquoted keyword labels, large hex/int literals, json_tree array root paths.
		{id: "json5.keyword_labels", sql: "SELECT json('{Infinity:1, NaN:2, true:3, false:4, null:5}'), json(jsonb('{Infinity:1, NaN:2, true:3, false:4, null:5}')), json_valid('{Infinity:1, NaN:2, true:3, false:4, null:5}', 2)"},
		{id: "json5.large_hex", sql: "SELECT json('0x10000000000000000'), json(jsonb('0x10000000000000000')), json_type('0x10000000000000000')"},
		{id: "json5.huge_int", sql: "SELECT json('10000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000')"},
		{id: "json_tree.array_root", sql: "SELECT key, typeof(key), value, type, fullkey, path FROM json_tree('{\"a\":[1,{\"b\":2}]}', '$.a[1]')"},
		{id: "json_tree.array_from_end", sql: "SELECT key, typeof(key), value, type, fullkey, path FROM json_tree('{\"a\":[1,{\"b\":2}]}', '$.a[#-1]')"},
		{id: "json_tree.top_array", sql: "SELECT key, typeof(key), value, type, fullkey, path FROM json_tree('[10,20]', '$[1]')"},

		// Planner optimizations (UNION LIMIT 1, WHERE OR TRUE/FALSE).
		{id: "planner.union_limit1", sql: "SELECT 2 UNION SELECT 1 LIMIT 1"},
		{id: "planner.union_order_limit1", sql: "SELECT 2 AS v UNION SELECT 1 AS v ORDER BY v LIMIT 1"},
	}

	for _, c := range scalarCases {
		compareSuccessOrError(t, ctx, "s355."+c.id, referenceClient, cbsClient,
			protocol.Request{Op: "query", SQL: c.sql})
	}

	// Schema / DDL / DML / PRAGMA / FTS5 parity sequence.
	steps := []struct {
		id  string
		op  string
		sql string
	}{
		// WITHOUT ROWID + partial index + integrity/quick check.
		{id: "wr.create", op: "exec", sql: "CREATE TABLE wr(k1 INT, k2 TEXT, v INT, PRIMARY KEY(k1, k2)) WITHOUT ROWID"},
		{id: "wr.idx", op: "exec", sql: "CREATE INDEX wr_v ON wr(v) WHERE v > 0"},
		{id: "wr.insert", op: "exec", sql: "INSERT INTO wr VALUES (1,'a',10),(2,'b',-5),(3,'c',20)"},
		{id: "wr.update_same_idx", op: "exec", sql: "UPDATE wr SET v = 10 WHERE k1 = 1 AND k2 = 'a'"},
		{id: "wr.update_diff_idx", op: "exec", sql: "UPDATE wr SET v = 30 WHERE k1 = 2 AND k2 = 'b'"},
		{id: "wr.quick_check", op: "query", sql: "PRAGMA quick_check"},
		{id: "wr.integrity_check", op: "query", sql: "PRAGMA integrity_check"},
		{id: "wr.select", op: "query", sql: "SELECT k1, k2, v FROM wr ORDER BY k1, k2"},

		// ALTER TABLE ROWID / _ROWID_ / OID rejection on rowid tables.
		{id: "alter.t1", op: "exec", sql: "CREATE TABLE t1(a INT, b INT)"},
		{id: "alter.add_rowid", op: "exec", sql: "ALTER TABLE t1 ADD COLUMN rowid INT"},
		{id: "alter.add_oid", op: "exec", sql: "ALTER TABLE t1 ADD COLUMN oid INT"},
		{id: "alter.add_u_rowid", op: "exec", sql: "ALTER TABLE t1 ADD COLUMN _rowid_ INT"},
		{id: "alter.rename_to_rowid", op: "exec", sql: "ALTER TABLE t1 RENAME COLUMN b TO rowid"},
		{id: "alter.rename_from_rowid", op: "exec", sql: "ALTER TABLE t1 RENAME COLUMN rowid TO r"},
		{id: "alter.drop_rowid", op: "exec", sql: "ALTER TABLE t1 DROP COLUMN rowid"},
		{id: "alter.drop_oid", op: "exec", sql: "ALTER TABLE t1 DROP COLUMN oid"},

		// ALTER TABLE RENAME COLUMN blocked by USING / NATURAL JOIN in views & triggers.
		{id: "alter.j1", op: "exec", sql: "CREATE TABLE j1(x INT, y INT)"},
		{id: "alter.j2", op: "exec", sql: "CREATE TABLE j2(x INT, z INT)"},
		{id: "alter.v_using", op: "exec", sql: "CREATE VIEW v_using AS SELECT * FROM j1 JOIN j2 USING(x)"},
		{id: "alter.rename_in_using", op: "exec", sql: "ALTER TABLE j1 RENAME COLUMN x TO x2"},
		{id: "alter.drop_v_using", op: "exec", sql: "DROP VIEW v_using"},
		{id: "alter.v_nat", op: "exec", sql: "CREATE VIEW v_nat AS SELECT * FROM j1 NATURAL JOIN j2"},
		{id: "alter.rename_in_nat", op: "exec", sql: "ALTER TABLE j1 RENAME COLUMN x TO x2"},
		{id: "alter.drop_v_nat", op: "exec", sql: "DROP VIEW v_nat"},
		{id: "alter.tr_using", op: "exec", sql: "CREATE TRIGGER tr_using AFTER INSERT ON j1 BEGIN SELECT * FROM j1 JOIN j2 USING(x); END"},
		{id: "alter.rename_in_tr_using", op: "exec", sql: "ALTER TABLE j1 RENAME COLUMN x TO x2"},
		{id: "alter.drop_tr_using", op: "exec", sql: "DROP TRIGGER tr_using"},
		{id: "alter.rename_ok", op: "exec", sql: "ALTER TABLE j1 RENAME COLUMN x TO x2"},

		// Planner WHERE OR TRUE/FALSE & IN (SELECT DISTINCT ...) & UPDATE unchanged expr index.
		{id: "plan.t", op: "exec", sql: "CREATE TABLE pt(a INT, b INT, c INT)"},
		{id: "plan.idx_expr", op: "exec", sql: "CREATE INDEX pt_expr ON pt(a + 1)"},
		{id: "plan.ins", op: "exec", sql: "INSERT INTO pt VALUES (1,10,100),(2,20,200),(3,30,300)"},
		{id: "plan.upd_other", op: "exec", sql: "UPDATE pt SET c = c + 1 WHERE a = 2"},
		{id: "plan.or_true", op: "query", sql: "SELECT a FROM pt WHERE a = 99 OR TRUE ORDER BY a"},
		{id: "plan.or_false", op: "query", sql: "SELECT a FROM pt WHERE a = 2 OR FALSE ORDER BY a"},
		{id: "plan.and_false", op: "query", sql: "SELECT a FROM pt WHERE FALSE AND a = 2 ORDER BY a"},
		{id: "plan.in_distinct", op: "query", sql: "SELECT a FROM pt WHERE a IN (SELECT DISTINCT a FROM pt WHERE b >= 20) ORDER BY a"},
		{id: "plan.integrity", op: "query", sql: "PRAGMA integrity_check"},

		// FTS5 contentless_delete=1 + secure-delete rejection + shadow table protection.
		{id: "fts5.cl_create", op: "exec", sql: "CREATE VIRTUAL TABLE f_cl USING fts5(x, content='', contentless_delete=1)"},
		{id: "fts5.cl_sec_del", op: "exec", sql: "INSERT INTO f_cl(f_cl, rank) VALUES('secure-delete', 1)"},
		{id: "fts5.norm_create", op: "exec", sql: "CREATE VIRTUAL TABLE f_norm USING fts5(x)"},
		{id: "fts5.norm_sec_del", op: "exec", sql: "INSERT INTO f_norm(f_norm, rank) VALUES('secure-delete', 1)"},
		{id: "fts5.shadow_idx", op: "exec", sql: "CREATE INDEX idx_s ON f_norm_data(block)"},
		{id: "fts5.shadow_alter", op: "exec", sql: "ALTER TABLE f_norm_data ADD COLUMN extra INT"},
	}

	for _, s := range steps {
		compareSuccessOrError(t, ctx, "s355."+s.id, referenceClient, cbsClient,
			protocol.Request{Op: s.op, SQL: s.sql})
	}
}
