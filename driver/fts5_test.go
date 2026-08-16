package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDriver_FTS5_ShadowTablesReadable verifies that shadow tables are
// readable, and that direct writes and DROP stay permitted with
// defensive mode off — the library default, matching the reference
// build used by the conformance harness.
func TestDriver_FTS5_ShadowTablesReadable(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE docs USING fts5(title, body)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('hello world', 'x')"))

	// Reads work; the data table holds the structure block plus one
	// row per document.
	var n int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM docs_data").Scan(&n))
	require.Equal(t, 3, n)

	// Direct writes and DROP are permitted (defensive mode off).
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs_data VALUES (99, x'00')"))
	require.NoError(t, exec0(db, ctx, "UPDATE docs_data SET block = x'01'"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM docs_data"))
	require.NoError(t, exec0(db, ctx, "DROP TABLE docs_data"))
}

// TestDriver_FTS5_BasicDML covers create, insert (explicit/NULL rowids),
// last_insert_rowid and full-table scans.
func TestDriver_FTS5_BasicDML(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE docs USING fts5(title, body)"))

	require.NoError(t, exec0(db, ctx, "INSERT INTO docs(title, body) VALUES ('hello world', 'the quick brown fox')"))
	var last int64
	require.NoError(t, db.QueryRow("SELECT last_insert_rowid()").Scan(&last))
	require.Equal(t, int64(1), last)

	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('second doc', 'jumps over the lazy dog')"))
	require.NoError(t, db.QueryRow("SELECT last_insert_rowid()").Scan(&last))
	require.Equal(t, int64(2), last)

	require.Equal(t, int64(2), countRows(t, db, "SELECT * FROM docs"))
	rows := queryStrings(t, db, "SELECT title FROM docs ORDER BY rowid")
	require.Equal(t, []string{"hello world", "second doc"}, rows)

	// Explicit rowid.
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs(rowid, title, body) VALUES (10, 'ten', 'x')"))
	var v string
	require.NoError(t, db.QueryRow("SELECT title FROM docs WHERE rowid = 10").Scan(&v))
	require.Equal(t, "ten", v)
	require.Equal(t, int64(1), countRows(t, db, "SELECT * FROM docs WHERE rowid = 10"))

	// NULL rowid allocates max+1.
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs(rowid, title, body) VALUES (NULL, 'eleven', 'y')"))
	var rid int64
	require.NoError(t, db.QueryRow("SELECT rowid FROM docs WHERE title = 'eleven'").Scan(&rid))
	require.Equal(t, int64(11), rid)
}

// TestDriver_FTS5_ShadowSchema verifies the shadow-table DDL matches the
// reference layout.
func TestDriver_FTS5_ShadowSchema(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE docs USING fts5(title, body)"))

	got := queryStrings(t, db, "SELECT sql FROM sqlite_schema WHERE name LIKE 'docs_%' ORDER BY name")
	want := []string{
		"CREATE TABLE 'docs_config'(k PRIMARY KEY, v) WITHOUT ROWID",
		"CREATE TABLE 'docs_content'(id INTEGER PRIMARY KEY, c0, c1)",
		"CREATE TABLE 'docs_data'(id INTEGER PRIMARY KEY, block BLOB)",
		"CREATE TABLE 'docs_docsize'(id INTEGER PRIMARY KEY, sz BLOB)",
		"CREATE TABLE 'docs_idx'(segid, term, pgno, PRIMARY KEY(segid, term)) WITHOUT ROWID",
	}
	require.Equal(t, want, got)
}

// TestDriver_FTS5_UpdateDelete covers UPDATE/DELETE with re-indexing.
func TestDriver_FTS5_UpdateDelete(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE docs USING fts5(body)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('alpha beta'), ('gamma delta')"))
	require.Equal(t, int64(2), countRows(t, db, "SELECT * FROM docs"))

	// UPDATE rewrites content and index.
	require.NoError(t, exec0(db, ctx, "UPDATE docs SET body = 'epsilon' WHERE rowid = 1"))
	rows := queryStrings(t, db, "SELECT body FROM docs ORDER BY rowid")
	require.Equal(t, []string{"epsilon", "gamma delta"}, rows)

	// An UPDATE that keeps an overlapping term ('alpha') still indexes
	// it once: the delete marker retains the position list, so the
	// integrity-check sees the term in the index.
	require.NoError(t, exec0(db, ctx, "UPDATE docs SET body = 'epsilon alpha' WHERE rowid = 1"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs(docs) VALUES('integrity-check')"))

	// DELETE removes the row.
	require.NoError(t, exec0(db, ctx, "DELETE FROM docs WHERE rowid = 2"))
	require.Equal(t, int64(1), countRows(t, db, "SELECT * FROM docs"))
}

// TestDriver_FTS5_PersistReopen verifies shadow-table persistence across
// close/reopen.
func TestDriver_FTS5_PersistReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fts.db")

	db := openFileDB(t, path)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE docs USING fts5(title, body)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('hello world', 'the quick brown fox')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('second', 'jumps over the lazy dog')"))
	require.NoError(t, db.Close())

	db2 := openFileDB(t, path)
	require.Equal(t, int64(2), countRows(t, db2, "SELECT * FROM docs"))
	rows := queryStrings(t, db2, "SELECT body FROM docs ORDER BY rowid")
	require.Equal(t, []string{"the quick brown fox", "jumps over the lazy dog"}, rows)
	require.NoError(t, db2.Close())
}

// TestDriver_FTS5_Transactions covers rollback and savepoint recovery.
func TestDriver_FTS5_Transactions(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE docs USING fts5(body)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('one')"))

	require.NoError(t, exec0(db, ctx, "BEGIN"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('two')"))
	require.NoError(t, exec0(db, ctx, "SAVEPOINT sp1"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('three')"))
	require.NoError(t, exec0(db, ctx, "ROLLBACK TO sp1"))
	require.NoError(t, exec0(db, ctx, "ROLLBACK"))
	require.Equal(t, int64(1), countRows(t, db, "SELECT * FROM docs"))

	require.NoError(t, exec0(db, ctx, "BEGIN"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('four')"))
	require.NoError(t, exec0(db, ctx, "COMMIT"))
	require.Equal(t, int64(2), countRows(t, db, "SELECT * FROM docs"))
}

// TestDriver_FTS5_RebuildIntegrity covers the rebuild and integrity-check
// special commands.
func TestDriver_FTS5_RebuildIntegrity(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE docs USING fts5(body)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('alpha beta'), ('gamma delta')"))

	// integrity-check passes on a consistent index.
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs(docs) VALUES('integrity-check')"))

	// rebuild re-creates the index from content.
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs(docs) VALUES('rebuild')"))
	require.Equal(t, int64(2), countRows(t, db, "SELECT * FROM docs"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs(docs) VALUES('integrity-check')"))
}

// TestDriver_FTS5_ContentlessExternal covers contentless and external
// content modes.
func TestDriver_FTS5_ContentlessExternal(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE cl USING fts5(body, content='')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO cl(rowid, body) VALUES (1, 'indexed text')"))
	require.Equal(t, int64(1), countRows(t, db, "SELECT * FROM cl"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE ext(id INTEGER PRIMARY KEY, text TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE ec USING fts5(text, content='ext', content_rowid='id')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO ext VALUES (1, 'external row')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO ec(ec) VALUES('rebuild')"))
	require.Equal(t, int64(1), countRows(t, db, "SELECT * FROM ec"))
}

// TestDriver_FTS5_RenameDrop covers ALTER RENAME and DROP TABLE.
func TestDriver_FTS5_RenameDrop(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE docs USING fts5(body)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('hello')"))

	require.NoError(t, exec0(db, ctx, "ALTER TABLE docs RENAME TO docs2"))
	require.Equal(t, int64(1), countRows(t, db, "SELECT * FROM docs2"))
	shadows := queryStrings(t, db, "SELECT name FROM sqlite_schema WHERE name LIKE 'docs2_%' ORDER BY name")
	require.Equal(t, []string{"docs2_config", "docs2_content", "docs2_data", "docs2_docsize", "docs2_idx"}, shadows)

	require.NoError(t, exec0(db, ctx, "DROP TABLE docs2"))
	require.Empty(t, queryStrings(t, db, "SELECT name FROM sqlite_schema WHERE name LIKE 'docs2_%'"))
}

// queryStrings runs a single-column string query.
func queryStrings(t *testing.T, db *sql.DB, q string) []string {
	t.Helper()
	rows, err := db.Query(q)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		require.NoError(t, rows.Scan(&v))
		out = append(out, v)
	}
	require.NoError(t, rows.Err())
	return out
}
