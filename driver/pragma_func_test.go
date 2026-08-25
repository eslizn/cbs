package driver_test

// Table-valued PRAGMA functions (SELECT * FROM pragma_index_list('t'), ...):
// the form GORM's Migrator.GetIndexes relies on. Row shapes must match the
// statement-form PRAGMA output.

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPragmaTableFuncs_TableInfo(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE pt(a INTEGER PRIMARY KEY, b TEXT NOT NULL DEFAULT 'x', c REAL)",
		"CREATE TABLE ptgen(a INTEGER, b INTEGER GENERATED ALWAYS AS (a*2) STORED, c INTEGER GENERATED ALWAYS AS (a+1) VIRTUAL)",
		"CREATE TABLE wr(a INTEGER, b TEXT, PRIMARY KEY (a, b)) WITHOUT ROWID",
	)
	// table_info: column shape, PK ordinal, NOT NULL, default.
	rows, err := db.Query("SELECT cid, name, type, notnull, dflt_value, pk FROM pragma_table_info('pt')")
	require.NoError(t, err)
	var got [][]any
	for rows.Next() {
		var cid, notnull, pk int64
		var name, typ string
		var dflt any
		require.NoError(t, rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk))
		got = append(got, []any{cid, name, typ, notnull, dflt, pk})
	}
	require.NoError(t, rows.Close())
	require.Equal(t, [][]any{
		{int64(0), "a", "INTEGER", int64(0), nil, int64(1)},
		{int64(1), "b", "TEXT", int64(1), "'x'", int64(0)},
		{int64(2), "c", "REAL", int64(0), nil, int64(0)},
	}, got)

	// table_xinfo exposes generated-column hidden flags (2 virtual, 3 stored).
	rows, err = db.Query("SELECT cid, name, hidden FROM pragma_table_xinfo('ptgen')")
	require.NoError(t, err)
	xgot := map[string]int64{}
	for rows.Next() {
		var cid, hidden int64
		var name string
		require.NoError(t, rows.Scan(&cid, &name, &hidden))
		xgot[name] = hidden
	}
	require.NoError(t, rows.Close())
	require.Equal(t, int64(3), xgot["b"])
	require.Equal(t, int64(2), xgot["c"])

	// WITHOUT ROWID: primary-key columns are implicitly NOT NULL.
	var notnull int64
	require.NoError(t, db.QueryRow("SELECT notnull FROM pragma_table_info('wr') WHERE name = 'a'").Scan(&notnull))
	require.Equal(t, int64(1), notnull)

	// Missing table yields zero rows, matching the statement form.
	require.NoError(t, db.QueryRow("SELECT count(*) FROM pragma_table_info('no_such')").Scan(&notnull))
	require.Equal(t, int64(0), notnull)
	// NULL argument yields zero rows.
	require.NoError(t, db.QueryRow("SELECT count(*) FROM pragma_table_info(NULL)").Scan(&notnull))
	require.Equal(t, int64(0), notnull)
	// Names are case-insensitive like all SQLite functions.
	require.NoError(t, db.QueryRow("SELECT count(*) FROM PRAGMA_TABLE_INFO('pt')").Scan(&notnull))
	require.Equal(t, int64(3), notnull)
}

func TestPragmaTableFuncs_Indexes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE pi(a INTEGER, b TEXT, c REAL)",
		"CREATE UNIQUE INDEX pi_ab ON pi(a, b DESC)",
		"CREATE INDEX pi_c ON pi(c) WHERE c > 0",
		"CREATE TABLE pi_wr(a INTEGER, b TEXT, c REAL, PRIMARY KEY (a, b)) WITHOUT ROWID",
		"CREATE INDEX pi_wr_c ON pi_wr(c)",
	)

	// index_list: most recent index first, partial flag for WHERE.
	rows, err := db.Query("SELECT seq, name, unique, origin, partial FROM pragma_index_list('pi')")
	require.NoError(t, err)
	type idxRow struct {
		seq, unique, partial int64
		name, origin         string
	}
	var got []idxRow
	for rows.Next() {
		var r idxRow
		require.NoError(t, rows.Scan(&r.seq, &r.name, &r.unique, &r.origin, &r.partial))
		got = append(got, r)
	}
	require.NoError(t, rows.Close())
	require.Equal(t, []idxRow{
		{seq: 0, name: "pi_c", unique: 0, origin: "c", partial: 1},
		{seq: 1, name: "pi_ab", unique: 1, origin: "c", partial: 0},
	}, got)

	// index_info resolves the index columns in key order.
	rows, err = db.Query("SELECT seqno, cid, name FROM pragma_index_info('pi_ab')")
	require.NoError(t, err)
	var cols []string
	for rows.Next() {
		var seqno, cid int64
		var name string
		require.NoError(t, rows.Scan(&seqno, &cid, &name))
		cols = append(cols, name)
	}
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"a", "b"}, cols)

	// index_xinfo reports DESC and the rowid auxiliary column (cid=-1).
	rows, err = db.Query("SELECT seqno, cid, name, desc, coll, key FROM pragma_index_xinfo('pi_ab')")
	require.NoError(t, err)
	var xrows [][]any
	for rows.Next() {
		var seqno, cid, desc, key int64
		var name any
		var coll string
		require.NoError(t, rows.Scan(&seqno, &cid, &name, &desc, &coll, &key))
		xrows = append(xrows, []any{seqno, cid, name, desc, coll, key})
	}
	require.NoError(t, rows.Close())
	require.Equal(t, [][]any{
		{int64(0), int64(0), "a", int64(0), "BINARY", int64(1)},
		{int64(1), int64(1), "b", int64(1), "BINARY", int64(1)},
		{int64(2), int64(-1), nil, int64(0), "BINARY", int64(0)},
	}, xrows)

	// WITHOUT ROWID primary-key autoindex is exposed like the statement form.
	var autoCount int64
	require.NoError(t, db.QueryRow("SELECT count(*) FROM pragma_index_list('pi_wr')").Scan(&autoCount))
	require.Equal(t, int64(2), autoCount)
	var pkName string
	require.NoError(t, db.QueryRow(
		"SELECT name FROM pragma_index_list('pi_wr') WHERE origin = 'pk'").Scan(&pkName))
	require.Equal(t, "sqlite_autoindex_pi_wr_1", pkName)

	// Unknown index yields zero rows.
	var n int64
	require.NoError(t, db.QueryRow("SELECT count(*) FROM pragma_index_info('no_such_idx')").Scan(&n))
	require.Equal(t, int64(0), n)
}

func TestPragmaTableFuncs_ForeignKeysAndComposition(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE parent(id INTEGER PRIMARY KEY, name TEXT)",
		"CREATE INDEX parent_name ON parent(name)",
		"CREATE TABLE child(cid INTEGER PRIMARY KEY, pid INTEGER REFERENCES parent(id) ON DELETE CASCADE)",
		"CREATE TABLE child2(x INTEGER REFERENCES parent)",
		"INSERT INTO parent VALUES (1, 'p')",
		"INSERT INTO child VALUES (1, 1)",
	)
	rows, err := db.Query("SELECT id, seq, table, from, to, on_update, on_delete, match FROM pragma_foreign_key_list('child')")
	require.NoError(t, err)
	var fk [][]any
	for rows.Next() {
		var id, seq int64
		var tbl, from, to, onUpdate, onDelete, match string
		require.NoError(t, rows.Scan(&id, &seq, &tbl, &from, &to, &onUpdate, &onDelete, &match))
		fk = append(fk, []any{id, seq, tbl, from, to, onUpdate, onDelete, match})
	}
	require.NoError(t, rows.Close())
	require.Equal(t, [][]any{
		{int64(0), int64(0), "parent", "pid", "id", "NO ACTION", "CASCADE", "NONE"},
	}, fk)

	// FK with omitted target columns resolves them to the parent PK.
	var to string
	require.NoError(t, db.QueryRow("SELECT to FROM pragma_foreign_key_list('child2')").Scan(&to))
	require.Equal(t, "id", to)

	// TVF rows compose: WHERE residual filter, cross join, aggregation.
	var count int64
	require.NoError(t, db.QueryRow(
		"SELECT count(*) FROM pragma_index_list('parent')").Scan(&count))
	require.Equal(t, int64(1), count)
	require.NoError(t, db.QueryRow(
		"SELECT count(*) FROM pragma_index_list('parent'), parent").Scan(&count))
	require.Equal(t, int64(1), count)
	require.NoError(t, db.QueryRow(
		"SELECT count(*) FROM pragma_index_list('parent') WHERE unique = 0 AND name = 'parent_name'").Scan(&count))
	require.Equal(t, int64(1), count)
}
