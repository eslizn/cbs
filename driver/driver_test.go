package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func goldenDSN(t *testing.T, name string) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "engine", "format", "testdata", name))
	require.NoError(t, err)
	return abs
}

func TestDriver_OpenAndQuery(t *testing.T) {
	db, err := sql.Open("sqlite", goldenDSN(t, "multi-row.db"))
	require.NoError(t, err)
	defer db.Close()

	require.NoError(t, db.PingContext(context.Background()))

	rows, err := db.Query("SELECT a, b FROM t WHERE a > ? AND a <= ? ORDER BY a LIMIT 5", 50, 60)
	require.NoError(t, err)
	defer rows.Close()

	cols, err := rows.Columns()
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, cols)

	var as []int64
	var bs []string
	for rows.Next() {
		var a int64
		var b string
		require.NoError(t, rows.Scan(&a, &b))
		as = append(as, a)
		bs = append(bs, b)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []int64{51, 52, 53, 54, 55}, as)
	require.Equal(t, "val_51", bs[0])
}

func TestDriver_QueryRow_Star(t *testing.T) {
	db, _ := sql.Open("sqlite", goldenDSN(t, "single-int.db"))
	defer db.Close()

	row := db.QueryRow("SELECT * FROM t")
	var a int64
	require.NoError(t, row.Scan(&a))
	require.Equal(t, int64(1), a)
}

func TestDriver_LiteralOnly(t *testing.T) {
	db, _ := sql.Open("sqlite", goldenDSN(t, "single-int.db"))
	defer db.Close()

	rows, err := db.Query("SELECT 42, 'hi'")
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())
	var n int64
	var s string
	require.NoError(t, rows.Scan(&n, &s))
	require.Equal(t, int64(42), n)
	require.Equal(t, "hi", s)
	require.False(t, rows.Next())
}

func TestDriver_Multipage(t *testing.T) {
	db, _ := sql.Open("sqlite", goldenDSN(t, "multi-page.db"))
	defer db.Close()

	var n int64
	row := db.QueryRow("SELECT a FROM t ORDER BY a DESC LIMIT 1")
	require.NoError(t, row.Scan(&n))
	require.Equal(t, int64(1500), n)
}

func TestDriver_LikeBinding(t *testing.T) {
	db, _ := sql.Open("sqlite", goldenDSN(t, "multi-row.db"))
	defer db.Close()

	rows, err := db.Query("SELECT a FROM t WHERE b LIKE ? ORDER BY a", "val_5%")
	require.NoError(t, err)
	defer rows.Close()
	var got []int64
	for rows.Next() {
		var a int64
		require.NoError(t, rows.Scan(&a))
		got = append(got, a)
	}
	// rowIDs whose val_<id> starts with 'val_5': 5, 50..59 → 11 rows.
	require.Len(t, got, 11)
}

func TestDriver_CaseSensitiveLikePragmaIsConnectionLocal(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()

	first, err := db.Conn(ctx)
	require.NoError(t, err)
	defer first.Close()
	second, err := db.Conn(ctx)
	require.NoError(t, err)
	defer second.Close()

	var matched int64
	require.NoError(t, first.QueryRowContext(ctx, "SELECT 'Alpha' LIKE 'a%'").Scan(&matched))
	require.Equal(t, int64(1), matched)
	_, err = first.ExecContext(ctx, "PRAGMA case_sensitive_like = ON")
	require.NoError(t, err)
	// The pragma has no readable value (SQLite returns no rows); the
	// effect is observed through LIKE evaluation.
	require.NoError(t, first.QueryRowContext(ctx, "SELECT 'Alpha' LIKE 'a%'").Scan(&matched))
	require.Zero(t, matched)

	// The switch is owned by the physical connection, not the database.
	require.NoError(t, second.QueryRowContext(ctx, "SELECT 'Alpha' LIKE 'a%'").Scan(&matched))
	require.Equal(t, int64(1), matched)
	_, err = first.ExecContext(ctx, "PRAGMA case_sensitive_like = OFF")
	require.NoError(t, err)
	require.NoError(t, first.QueryRowContext(ctx, "SELECT 'Alpha' LIKE 'a%'").Scan(&matched))
	require.Equal(t, int64(1), matched)
}

func TestDriver_PragmaFunctionList(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()

	rows, err := db.Query("PRAGMA function_list")
	require.NoError(t, err)
	defer rows.Close()
	var sawAbs, sawDate, sawRandom bool
	for rows.Next() {
		var name, kind, enc string
		var builtin, narg, flags int64
		require.NoError(t, rows.Scan(&name, &builtin, &kind, &enc, &narg, &flags))
		switch name {
		case "abs":
			sawAbs = true
			require.Equal(t, int64(1), builtin)
			require.Equal(t, "s", kind)
			require.Equal(t, "utf8", enc)
			require.Equal(t, int64(1), narg)
			// SQLITE_FUNC_SLOCHNG | SQLITE_DETERMINISTIC (reference build values)
			require.Equal(t, int64(0x200500), flags)
		case "date":
			sawDate = true
			require.Equal(t, int64(-1), narg)
			// SQLITE_FUNC_SLOCHNG for non-deterministic builtins
			require.Equal(t, int64(0x200000), flags)
		case "random":
			sawRandom = true
			require.Equal(t, int64(0), narg)
			require.Equal(t, int64(0x200000), flags)
		}
	}
	require.NoError(t, rows.Err())
	require.True(t, sawAbs)
	require.True(t, sawDate)
	require.True(t, sawRandom)
}

func TestDriver_PragmaHeaderVersionsPersistAndRespectRollback(t *testing.T) {
	dsn, path := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA user_version = 42"))
	require.NoError(t, exec0(db, ctx, "PRAGMA application_id = 0x43525342"))
	var userVersion, applicationID, schemaVersion int64
	require.NoError(t, exec0(db, ctx, "PRAGMA schema_version = 9"))
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&userVersion))
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&applicationID))
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&schemaVersion))
	require.Equal(t, int64(42), userVersion)
	require.Equal(t, int64(0x43525342), applicationID)
	require.Equal(t, int64(9), schemaVersion)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "PRAGMA user_version = 7")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&userVersion))
	require.Equal(t, int64(42), userVersion)
	require.NoError(t, db.Close())

	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&userVersion))
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&applicationID))
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&schemaVersion))
	require.Equal(t, int64(42), userVersion)
	require.Equal(t, int64(0x43525342), applicationID)
	require.Equal(t, int64(9), schemaVersion)
}

func TestDriver_PragmaPageCountReflectsCommittedAndTransactionPages(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	var before, during, after int64
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&before))
	require.GreaterOrEqual(t, before, int64(1))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "CREATE TABLE page_count_t(v TEXT)")
	require.NoError(t, err)
	require.NoError(t, tx.QueryRowContext(ctx, "PRAGMA page_count").Scan(&during))
	require.Greater(t, during, before)
	require.NoError(t, tx.Rollback())
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&after))
	require.Equal(t, before, after)
}

func TestDriver_PragmaPageSizeAndEncodingReflectHeader(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	var pageSize int64
	var encoding string
	require.NoError(t, db.QueryRow("PRAGMA page_size").Scan(&pageSize))
	require.NoError(t, db.QueryRow("PRAGMA encoding").Scan(&encoding))
	require.Equal(t, int64(4096), pageSize)
	require.Equal(t, "UTF-8", encoding)
}

func TestDriver_DSNErrors(t *testing.T) {
	cases := []string{
		"http://invalid",
		"s3://?mode=rw",         // no host, no path → error
		"s3://?mode=rw&db=x",    // no host, no path → fs backend error
		"s3://?backend=unknown", // legacy: unknown backend
	}
	for _, dsn := range cases {
		_, err := sql.Open("sqlite", dsn)
		// sql.Open is lazy; the error surfaces via Ping or Query.
		if err == nil {
			db, _ := sql.Open("sqlite", dsn)
			err = db.PingContext(context.Background())
			_ = db.Close()
		}
		require.Error(t, err, "dsn=%s", dsn)
	}
}

func TestDriver_QueryWithoutFromOnFile(t *testing.T) {
	// Driver allows a constant-row SELECT even when there are no tables.
	db, _ := sql.Open("sqlite", goldenDSN(t, "empty.db"))
	defer db.Close()
	row := db.QueryRow("SELECT 1 + 2")
	var n int64
	require.NoError(t, row.Scan(&n))
	require.Equal(t, int64(3), n)
}

func TestDriver_BeginCommit(t *testing.T) {
	db, _ := sql.Open("sqlite", goldenDSN(t, "single-int.db"))
	defer db.Close()
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)

	row := tx.QueryRow("SELECT a FROM t")
	var n int64
	require.NoError(t, row.Scan(&n))
	require.Equal(t, int64(1), n)

	require.NoError(t, tx.Commit())
}

func TestDriver_SQLBeginRollback(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()

	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "BEGIN IMMEDIATE TRANSACTION"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1)"))
	require.NoError(t, exec0(db, ctx, "ROLLBACK TRANSACTION"))

	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&count))
	require.Zero(t, count)
}

func TestDriver_ForeignKeyPragmas(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()

	ctx := context.Background()
	var enabled int
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&enabled))
	require.Zero(t, enabled)
	_, err = db.ExecContext(ctx, "PRAGMA foreign_keys = ON")
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&enabled))
	require.Equal(t, 1, enabled)
}

func TestDriver_QueryOnlyPragmaBlocksWritesAndCanBeDisabled(t *testing.T) {
	dsn, _ := rwDSN(t)
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "PRAGMA query_only=ON"))
	var enabled int64
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA query_only").Scan(&enabled))
	require.Equal(t, int64(1), enabled)
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
	_, err = db.BeginTx(ctx, nil)
	require.Error(t, err)
	require.Error(t, exec0(db, ctx, "BEGIN"))
	require.Error(t, exec0(db, ctx, "SAVEPOINT blocked"))
	require.Error(t, exec0(db, ctx, "CREATE VIRTUAL TABLE vt USING fts4(content TEXT)"))
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&count))
	require.Zero(t, count)
	require.NoError(t, exec0(db, ctx, "PRAGMA query_only=OFF"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1)"))
}

func TestDriver_PragmaDatabaseList(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	rows, err := db.Query("PRAGMA database_list")
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())
	var seq int64
	var name, file string
	require.NoError(t, rows.Scan(&seq, &name, &file))
	require.Equal(t, int64(0), seq)
	require.Equal(t, "main", name)
	require.Empty(t, file)
	require.False(t, rows.Next())
}

func TestDriver_PragmaDatabaseListLocalFilePath(t *testing.T) {
	dsn, path := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	var seq int64
	var name, file string
	require.NoError(t, db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &file))
	require.Equal(t, int64(0), seq)
	require.Equal(t, "main", name)
	require.Equal(t, path, file)
}

func TestDriver_PragmaTableInfo(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	require.NoError(t, exec0(db, context.Background(), "CREATE TABLE t(id INTEGER, name TEXT NOT NULL, PRIMARY KEY(name,id))"))
	rows, err := db.Query("PRAGMA table_info(t)")
	require.NoError(t, err)
	defer rows.Close()
	var got []struct {
		cid          int64
		name         string
		declType     string
		notNull      int64
		defaultValue any
		pk           int64
	}
	for rows.Next() {
		var row struct {
			cid          int64
			name         string
			declType     string
			notNull      int64
			defaultValue any
			pk           int64
		}
		require.NoError(t, rows.Scan(&row.cid, &row.name, &row.declType, &row.notNull, &row.defaultValue, &row.pk))
		got = append(got, row)
	}
	require.Len(t, got, 2)
	require.Equal(t, "id", got[0].name)
	require.Equal(t, int64(2), got[0].pk)
	require.Equal(t, "name", got[1].name)
	require.Equal(t, int64(1), got[1].notNull)
	require.Equal(t, int64(1), got[1].pk)
}

func TestDriver_PragmaTableInfoReturnsLiteralDefaults(t *testing.T) {
	dsn, path := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE defaults(a INTEGER DEFAULT -4, b TEXT DEFAULT 'it''s', c BLOB DEFAULT X'ABCD')"))
	require.NoError(t, db.Close())
	db, err = sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.QueryContext(ctx, "PRAGMA table_info(defaults)")
	require.NoError(t, err)
	defer rows.Close()
	var defaults []string
	for rows.Next() {
		var cid, notNull, pk int64
		var name, typ, value string
		require.NoError(t, rows.Scan(&cid, &name, &typ, &notNull, &value, &pk))
		defaults = append(defaults, value)
	}
	require.Equal(t, []string{"-4", "'it''s'", "X'ABCD'"}, defaults)
}

func TestDriver_PragmaIndexList(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT, UNIQUE(b))"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_a ON t(a)"))
	rows, err := db.Query("PRAGMA index_list(t)")
	require.NoError(t, err)
	defer rows.Close()
	var names []string
	for rows.Next() {
		var seq, unique, partial int64
		var name, origin string
		require.NoError(t, rows.Scan(&seq, &name, &unique, &origin, &partial))
		names = append(names, name)
	}
	require.Contains(t, names, "t_a")
	require.Contains(t, names, "sqlite_autoindex_t_1")
}

func TestDriver_PragmaIndexInfo(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT COLLATE NOCASE)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX t_b ON t(b DESC)"))
	var seq, cid, desc, key int64
	var name, coll string
	require.NoError(t, db.QueryRow("PRAGMA index_xinfo(t_b)").Scan(&seq, &cid, &name, &desc, &coll, &key))
	require.Equal(t, int64(0), seq)
	require.Equal(t, int64(1), cid)
	require.Equal(t, "b", name)
	require.Equal(t, int64(1), desc)
	require.Equal(t, "NOCASE", coll)
	require.Equal(t, int64(1), key)
	rows, err := db.Query("PRAGMA index_xinfo(t_b)")
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next()) // key column checked above
	require.True(t, rows.Next())
	var auxName any
	require.NoError(t, rows.Scan(&seq, &cid, &auxName, &desc, &coll, &key))
	require.Equal(t, int64(1), seq)
	require.Equal(t, int64(-1), cid)
	require.Nil(t, auxName)
	require.Equal(t, int64(0), key)
}

func TestDriver_PragmaCompileOptionsAndCollationList(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	var option string
	require.NoError(t, db.QueryRow("PRAGMA compile_options").Scan(&option))
	require.NotEmpty(t, option)
	rows, err := db.Query("PRAGMA collation_list")
	require.NoError(t, err)
	defer rows.Close()
	var names []string
	for rows.Next() {
		var seq int64
		var name string
		require.NoError(t, rows.Scan(&seq, &name))
		names = append(names, name)
	}
	require.Contains(t, names, "BINARY")
	require.Contains(t, names, "NOCASE")
}

func TestDriver_PragmaModuleList(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	rows, err := db.Query("PRAGMA module_list")
	require.NoError(t, err)
	defer rows.Close()
	var modules []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		modules = append(modules, name)
	}
	require.Equal(t, []string{"fts3", "fts4", "fts5", "rtree"}, modules)
}

func TestDriver_ExplainOperatorTree(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_t_b ON t(b)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1,'x'),(2,'y')"))

	// EXPLAIN returns the documented opcode-form schema.
	rows, err := db.QueryContext(ctx, "EXPLAIN SELECT * FROM t WHERE b = 'x'")
	require.NoError(t, err)
	cols, err := rows.Columns()
	require.NoError(t, err)
	require.Equal(t, []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, cols)
	count := 0
	for rows.Next() {
		count++
		var addr, p1, p2, p3, p5 int64
		var opcode, p4, comment any
		require.NoError(t, rows.Scan(&addr, &opcode, &p1, &p2, &p3, &p4, &p5, &comment))
	}
	require.NoError(t, rows.Close())
	require.Greater(t, count, 0)

	// EXPLAIN QUERY PLAN returns the documented plan-tree schema with a
	// SCAN of the table.
	rows, err = db.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT * FROM t WHERE b = 'x'")
	require.NoError(t, err)
	cols, err = rows.Columns()
	require.NoError(t, err)
	require.Equal(t, []string{"id", "parent", "notused", "detail"}, cols)
	var details []string
	for rows.Next() {
		var id, parent, notused int64
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Close())
	require.Contains(t, details, "SEARCH t USING INDEX idx_t_b")

	// A full scan of the table emits SCAN t.
	rows, err = db.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT * FROM t")
	require.NoError(t, err)
	details = details[:0]
	for rows.Next() {
		var id, parent, notused int64
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Close())
	require.Contains(t, details, "SCAN t")

	// EXPLAIN of DDL yields a single documented EXEC row.
	rows, err = db.QueryContext(ctx, "EXPLAIN CREATE TABLE z(a INTEGER)")
	require.NoError(t, err)
	opcodeCount := 0
	for rows.Next() {
		opcodeCount++
		var addr int64
		var opcode string
		require.NoError(t, rows.Scan(&addr, &opcode, new(any), new(any), new(any), new(any), new(any), new(any)))
	}
	require.NoError(t, rows.Close())
	require.Equal(t, 1, opcodeCount)

	// EXPLAIN QUERY PLAN of DDL returns zero rows like the reference.
	rows, err = db.QueryContext(ctx, "EXPLAIN QUERY PLAN CREATE TABLE z(a INTEGER)")
	require.NoError(t, err)
	require.False(t, rows.Next())
	require.NoError(t, rows.Close())
}

func TestDriver_PragmaTableXInfo(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE generated_xinfo(a INTEGER, v INTEGER GENERATED ALWAYS AS (a + 1), s INTEGER GENERATED ALWAYS AS (a + 2) STORED)"))
	rows, err := db.QueryContext(ctx, "PRAGMA table_xinfo(generated_xinfo)")
	require.NoError(t, err)
	defer rows.Close()
	var hidden []int64
	for rows.Next() {
		var cid, notNull, pk, flag int64
		var name, typ string
		var def any
		require.NoError(t, rows.Scan(&cid, &name, &typ, &notNull, &def, &pk, &flag))
		hidden = append(hidden, flag)
	}
	require.Equal(t, []int64{0, 2, 3}, hidden)
}

func TestDriver_PragmaTableList(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE list_regular(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE list_strict(a INTEGER) STRICT"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW list_view AS SELECT a, a+1 AS next_value FROM list_regular"))
	rows, err := db.QueryContext(ctx, "PRAGMA table_list")
	require.NoError(t, err)
	defer rows.Close()
	strict := map[string]int64{}
	viewSeen := false
	for rows.Next() {
		var schema, name, typ string
		var ncol, withoutRowid, isStrict int64
		require.NoError(t, rows.Scan(&schema, &name, &typ, &ncol, &withoutRowid, &isStrict))
		if name == "list_regular" || name == "list_strict" {
			require.Equal(t, "main", schema)
			require.Equal(t, "table", typ)
			require.Equal(t, int64(1), ncol)
			strict[name] = isStrict
		}
		if name == "list_view" {
			viewSeen = true
			require.Equal(t, "main", schema)
			require.Equal(t, "view", typ)
			require.Equal(t, int64(2), ncol)
			require.Zero(t, withoutRowid)
			require.Zero(t, isStrict)
		}
	}
	require.Equal(t, int64(0), strict["list_regular"])
	require.Equal(t, int64(1), strict["list_strict"])
	require.True(t, viewSeen)
}

func TestDriver_NumInput(t *testing.T) {
	db, _ := sql.Open("sqlite", goldenDSN(t, "multi-row.db"))
	defer db.Close()

	stmt, err := db.Prepare("SELECT a FROM t WHERE a > ? AND b LIKE ?")
	require.NoError(t, err)
	defer stmt.Close()

	rows, err := stmt.Query(50, "val_5%")
	require.NoError(t, err)
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
	}
	require.Equal(t, 9, count) // a in 51..59 match 'val_5%' and a > 50
}
