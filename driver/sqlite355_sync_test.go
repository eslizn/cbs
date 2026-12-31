package driver

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/errs"
)

func openTestCBSConn(t *testing.T, dsn string) *Conn {
	t.Helper()
	raw, err := (&Driver{}).Open(dsn)
	if err != nil {
		t.Fatalf("open %q: %v", dsn, err)
	}
	return raw.(*Conn)
}

func execAll(t *testing.T, conn *Conn, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	for _, q := range stmts {
		if _, err := conn.ExecContext(ctx, q, nil); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
}

func connQueryAll(t *testing.T, conn *Conn, q string) [][]driver.Value {
	t.Helper()
	ctx := context.Background()
	rows, err := conn.QueryContext(ctx, q, nil)
	if err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	defer rows.Close()
	ncols := len(rows.Columns())
	var out [][]driver.Value
	for {
		dest := make([]driver.Value, ncols)
		if err := rows.Next(dest); err != nil {
			break
		}
		out = append(out, dest)
	}
	return out
}

func TestSQLite355_AlterNotNullAndCheck(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "alter.db")

	conn, err := OpenLocalFile(ctx, dbPath, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, conn,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, name TEXT, score INT)",
		"INSERT INTO t VALUES(1, 'alice', 10)",
		"INSERT INTO t VALUES(2, NULL, 20)",
	)

	// SET NOT NULL must fail while NULL values exist.
	_, err = conn.ExecContext(ctx, "ALTER TABLE t ALTER COLUMN name SET NOT NULL", nil)
	if err == nil {
		t.Fatal("expected SET NOT NULL to fail when NULL row exists")
	}
	var ce *errs.Error
	if !errors.As(err, &ce) || (ce.Code != errs.Constraint && ce.Code&0xFF != errs.Constraint) {
		t.Fatalf("expected Constraint error, got %v", err)
	}

	execAll(t, conn, "UPDATE t SET name = 'bob' WHERE id = 2")
	execAll(t, conn, "ALTER TABLE t ALTER COLUMN name SET NOT NULL")

	if _, err := conn.ExecContext(ctx, "INSERT INTO t VALUES(3, NULL, 30)", nil); err == nil {
		t.Fatal("expected NULL insert to fail after SET NOT NULL")
	}

	// ON CONFLICT REPLACE variant on shorthand ALTER col SET NOT NULL.
	execAll(t, conn, "ALTER TABLE t ALTER name SET NOT NULL ON CONFLICT REPLACE")

	// DROP NOT NULL removes the constraint and is idempotent when already nullable.
	execAll(t, conn, "ALTER TABLE t ALTER COLUMN name DROP NOT NULL")
	execAll(t, conn, "ALTER TABLE t ALTER COLUMN name DROP NOT NULL")
	execAll(t, conn, "INSERT INTO t VALUES(3, NULL, 30)")

	// Re-apply NOT NULL, add anonymous CHECK, named CHECK ON CONFLICT IGNORE, and disambiguate ADD check INT.
	execAll(t, conn, "UPDATE t SET name = 'carol' WHERE id = 3")
	execAll(t, conn,
		"ALTER TABLE t ALTER COLUMN name SET NOT NULL",
		"ALTER TABLE t ADD CHECK (score > 0)",
		"ALTER TABLE t ADD CONSTRAINT chk_score CHECK (score < 1000) ON CONFLICT IGNORE",
		"ALTER TABLE t ADD check INT",
	)
	if _, err := conn.ExecContext(ctx, "INSERT INTO t(id, name, score) VALUES(4, 'neg', -5)", nil); err == nil {
		t.Fatal("expected anonymous CHECK to reject negative score")
	}
	// chk_score has ON CONFLICT IGNORE so out-of-range insert is silently skipped.
	execAll(t, conn, "INSERT INTO t(id, name, score) VALUES(4, 'big', 5000)")
	if got := connQueryAll(t, conn, "SELECT count(*) FROM t"); len(got) != 1 || got[0][0] != int64(3) {
		t.Fatalf("count(*) after ignored CHECK = %#v, want 3", got)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen and verify constraints persisted in sqlite_schema.
	reopened, err := OpenLocalFile(ctx, dbPath, "rw")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.ExecContext(ctx, "INSERT INTO t(id, name, score) VALUES(5, NULL, 10)", nil); err == nil {
		t.Fatal("NOT NULL did not persist across reopen")
	}
	if _, err := reopened.ExecContext(ctx, "INSERT INTO t(id, name, score) VALUES(5, 'neg', -1)", nil); err == nil {
		t.Fatal("anonymous CHECK did not persist across reopen")
	}
	schemaRows := connQueryAll(t, reopened, "SELECT sql FROM sqlite_schema WHERE type='table' AND name='t'")
	if len(schemaRows) != 1 || !strings.Contains(fmt.Sprint(schemaRows[0][0]), "check") {
		t.Fatalf("expected column named check in schema, got %#v", schemaRows)
	}
}

func TestSQLite355_ReindexExpressionsAndCollation(t *testing.T) {
	ctx := context.Background()
	conn, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	execAll(t, conn,
		`CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT COLLATE NOCASE, val INT)`,
		`CREATE INDEX idx_lower ON items(lower(name))`,
		`CREATE INDEX idx_partial ON items(val) WHERE val > 10`,
		`CREATE INDEX idx_nocase ON items(name COLLATE NOCASE)`,
		`CREATE TABLE "expressions"(id INTEGER PRIMARY KEY, k TEXT)`,
		`CREATE INDEX idx_expr_tbl ON "expressions"(k)`,
		`INSERT INTO items VALUES(1, 'Alpha', 5), (2, 'Beta', 20)`,
		`INSERT INTO "expressions" VALUES(1, 'ok')`,
		`REINDEX EXPRESSIONS`,
		`REINDEX main.EXPRESSIONS`,
		`REINDEX "expressions"`,
		`REINDEX NOCASE`,
	)

	if got := connQueryAll(t, conn, "SELECT id FROM items WHERE lower(name) = 'beta'"); len(got) != 1 || got[0][0] != int64(2) {
		t.Fatalf("lower(name) lookup = %#v, want [2]", got)
	}
	if got := connQueryAll(t, conn, "SELECT id FROM items WHERE val > 10"); len(got) != 1 || got[0][0] != int64(2) {
		t.Fatalf("partial index lookup = %#v, want [2]", got)
	}
}

func TestSQLite355_WALCheckpointNoop(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "noop.db")

	conn, err := OpenLocalFile(ctx, dbPath, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	execAll(t, conn, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)", "INSERT INTO t VALUES(1, 'a')")
	before := conn.wal.MxFrame()
	if before == 0 {
		t.Fatal("expected local WAL frames before NOOP checkpoint")
	}
	rows := connQueryAll(t, conn, "PRAGMA wal_checkpoint(NOOP)")
	if len(rows) != 1 || rows[0][0] != int64(0) || rows[0][1] != int64(before) || rows[0][2] != int64(0) {
		t.Fatalf("wal_checkpoint(NOOP) = %#v, want (0, %d, 0)", rows, before)
	}
	execAll(t, conn, "PRAGMA wal_checkpoint(NOOP)")
	if conn.wal.MxFrame() != before {
		t.Fatalf("wal_checkpoint(NOOP) modified WAL frames: got %d, want %d", conn.wal.MxFrame(), before)
	}

	// CBS autoupload=0: NOOP must leave frames in local WAL and not upload a manifest version bump.
	cbsDir := filepath.Join(dir, "cbs-noop")
	if err := os.MkdirAll(cbsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cbsConn := openTestCBSConn(t, "s3://"+cbsDir+"?db=app.db&mode=rwc&autoupload=0")
	defer cbsConn.Close()
	execAll(t, cbsConn, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)", "INSERT INTO t VALUES(1, 'local')")
	if cbsConn.wal.MxFrame() == 0 {
		t.Fatal("expected local WAL frames with autoupload=0")
	}
	manPath := filepath.Join(cbsDir, manifest.ManifestFile)
	manBefore, err := os.ReadFile(manPath)
	if err != nil {
		t.Fatal(err)
	}
	cbsRows := connQueryAll(t, cbsConn, "PRAGMA wal_checkpoint(NOOP)")
	if len(cbsRows) != 1 || cbsRows[0][0] != int64(0) || cbsRows[0][2] != int64(0) {
		t.Fatalf("CBS wal_checkpoint(NOOP) = %#v", cbsRows)
	}
	manAfter, err := os.ReadFile(manPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(manBefore) != string(manAfter) {
		t.Fatal("CBS wal_checkpoint(NOOP) unexpectedly updated manifest.bcv")
	}
}

func TestSQLite355_VacuumReserveMemoryAndCBS(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// 1. VACUUM INTO 'file:...?reserve=32'
	srcPath := filepath.Join(dir, "src.db")
	dstPath := filepath.Join(dir, "dst.db")
	src, err := OpenLocalFile(ctx, srcPath, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	execAll(t, src,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, body TEXT)",
		"INSERT INTO t VALUES(1, 'hello'), (2, 'world')",
		fmt.Sprintf("VACUUM INTO 'file:%s?reserve=32'", dstPath),
	)
	raw, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	hdr, err := format.DecodeDBHeader(raw[:format.HeaderSize])
	if err != nil {
		t.Fatal(err)
	}
	if hdr.ReservedPerPage != 32 {
		t.Fatalf("dst ReservedPerPage = %d, want 32", hdr.ReservedPerPage)
	}
	dst, err := OpenLocalFile(ctx, dstPath, "ro")
	if err != nil {
		t.Fatal(err)
	}
	if got := connQueryAll(t, dst, "SELECT count(*) FROM t"); len(got) != 1 || got[0][0] != int64(2) {
		t.Fatalf("dst count(*) = %#v, want 2", got)
	}
	_ = dst.Close()

	// Invalid reserve value must error.
	if _, err := src.ExecContext(ctx, fmt.Sprintf("VACUUM INTO 'file:%s?reserve=999'", filepath.Join(dir, "bad.db")), nil); err == nil {
		t.Fatal("expected reserve=999 to fail")
	}

	// 2. :memory: in-place VACUUM preserves data and TEMP objects.
	mem, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	execAll(t, mem,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, payload TEXT)",
		"INSERT INTO t VALUES(1, 'keep'), (2, 'drop')",
		"DELETE FROM t WHERE id = 2",
		"CREATE TEMP TABLE tt(k INT, v TEXT)",
		"INSERT INTO tt VALUES(7, 'temp-ok')",
		"CREATE TEMP VIEW tv AS SELECT v FROM tt",
		"VACUUM",
	)
	if got := connQueryAll(t, mem, "SELECT payload FROM t"); len(got) != 1 || got[0][0] != "keep" {
		t.Fatalf(":memory: after VACUUM t = %#v", got)
	}
	if got := connQueryAll(t, mem, "SELECT v FROM tv"); len(got) != 1 || got[0][0] != "temp-ok" {
		t.Fatalf(":memory: after VACUUM tv = %#v", got)
	}

	// 3. CBS container in-place VACUUM (autoupload=1 and autoupload=0).
	for _, autoUp := range []string{"1", "0"} {
		cdir := filepath.Join(dir, "cbs-vac-"+autoUp)
		if err := os.MkdirAll(cdir, 0o755); err != nil {
			t.Fatal(err)
		}
		c := openTestCBSConn(t, "s3://"+cdir+"?db=app.db&mode=rwc&autoupload="+autoUp)
		execAll(t, c,
			"CREATE TABLE t(id INTEGER PRIMARY KEY, body TEXT)",
			"INSERT INTO t VALUES(1, 'persist'), (2, 'gone')",
			"DELETE FROM t WHERE id = 2",
			"VACUUM",
		)
		if autoUp == "0" {
			if c.cbs.cbsFile.DirtyCount() == 0 {
				t.Fatal("autoupload=0 VACUUM cleared dirty blocks without upload")
			}
			execAll(t, c, "PRAGMA bcv_upload")
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		re := openTestCBSConn(t, "s3://"+cdir+"?db=app.db&mode=ro")
		if got := connQueryAll(t, re, "SELECT body FROM t"); len(got) != 1 || got[0][0] != "persist" {
			t.Fatalf("CBS autoupload=%s after VACUUM reopen = %#v", autoUp, got)
		}
		_ = re.Close()
	}
}

func TestSQLite355_RTreeAuxColumnsEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "rtree_aux.db")

	conn, err := OpenLocalFile(ctx, dbPath, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, conn,
		"CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2, +label TEXT, +payload)",
		"INSERT INTO boxes VALUES(1, 0, 10, 0, 10, 'alpha', X'CAFE')",
		"INSERT INTO boxes VALUES(2, 20, 30, 20, 30, 'beta', 42)",
	)
	// Insert > 51 rows to trigger R-Tree splits and verify aux preservation across remapped leaf nodes.
	for i := 3; i <= 70; i++ {
		execAll(t, conn, fmt.Sprintf("INSERT INTO boxes VALUES(%d, %d, %d, %d, %d, 'item-%d', %d)", i, i*2, i*2+1, i*2, i*2+1, i, i*10))
	}

	shadowRows := connQueryAll(t, conn, "SELECT sql FROM sqlite_schema WHERE name='boxes_rowid'")
	if len(shadowRows) != 1 || !strings.Contains(fmt.Sprint(shadowRows[0][0]), "a0,a1") {
		t.Fatalf("boxes_rowid DDL = %#v, want a0,a1", shadowRows)
	}
	if got := connQueryAll(t, conn, "SELECT id, label, payload FROM boxes WHERE label = 'beta'"); len(got) != 1 || got[0][0] != int64(2) || got[0][2] != int64(42) {
		t.Fatalf("residual WHERE on aux col = %#v", got)
	}
	execAll(t, conn, "UPDATE boxes SET x1 = 1, label = 'alpha-v2' WHERE id = 1", "DELETE FROM boxes WHERE id = 2")
	if got := connQueryAll(t, conn, "SELECT label FROM boxes WHERE id = 1"); len(got) != 1 || got[0][0] != "alpha-v2" {
		t.Fatalf("updated aux label = %#v", got)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	re, err := OpenLocalFile(ctx, dbPath, "ro")
	if err != nil {
		t.Fatal(err)
	}
	defer re.Close()
	if got := connQueryAll(t, re, "SELECT label, payload FROM boxes WHERE id = 1"); len(got) != 1 || got[0][0] != "alpha-v2" {
		t.Fatalf("reopened aux row 1 = %#v", got)
	}
	if got := connQueryAll(t, re, "SELECT label, payload FROM boxes WHERE id = 65"); len(got) != 1 || got[0][0] != "item-65" || got[0][1] != int64(650) {
		t.Fatalf("reopened split aux row 65 = %#v", got)
	}
	if got := connQueryAll(t, re, "SELECT count(*) FROM boxes"); len(got) != 1 || got[0][0] != int64(69) {
		t.Fatalf("reopened count(*) = %#v, want 69", got)
	}
}
