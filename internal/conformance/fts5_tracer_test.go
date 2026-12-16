package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_FTS5_Persist runs the persistent FTS5 surface
// differentially against the official SQLite build: shadow-schema DDL,
// DML with explicit/NULL rowids, UPDATE/DELETE re-indexing, the
// rebuild and integrity-check commands, transaction recovery, external
// content mode, and reopen interoperability.
func TestReferenceTracer_FTS5_Persist(t *testing.T) {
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
	refPath := filepath.Join(dir, "reference.db")
	cbsPath := filepath.Join(dir, "cbs.db")
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: refPath, Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: cbsPath, Mode: "rwc"})

	// Shadow-table schema rows match the reference byte-for-byte.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE docs USING fts5(title, body)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE docs USING fts5(title, body)"})
	compareSuccessOrError(t, ctx, "fts5.shadow_schema", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT name, sql FROM sqlite_schema WHERE name LIKE 'docs\\_%' ESCAPE '\\' ORDER BY name"})

	// Inserts with implicit, explicit and NULL rowids.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(title, body) VALUES ('hello world', 'the quick brown fox')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(title, body) VALUES ('hello world', 'the quick brown fox')"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs VALUES ('second doc', 'jumps over the lazy dog')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs VALUES ('second doc', 'jumps over the lazy dog')"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(rowid, title, body) VALUES (10, 'ten', 'x')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(rowid, title, body) VALUES (10, 'ten', 'x')"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(rowid, title, body) VALUES (NULL, 'eleven', 'y')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(rowid, title, body) VALUES (NULL, 'eleven', 'y')"})
	compareSuccessOrError(t, ctx, "fts5.inserts", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT rowid, title, body FROM docs ORDER BY rowid"})

	// UPDATE re-indexes (delete + insert); DELETE removes the row.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "UPDATE docs SET body = 'updated body text' WHERE rowid = 1"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "UPDATE docs SET body = 'updated body text' WHERE rowid = 1"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DELETE FROM docs WHERE rowid = 10"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DELETE FROM docs WHERE rowid = 10"})
	compareSuccessOrError(t, ctx, "fts5.after_update_delete", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT rowid, title, body FROM docs ORDER BY rowid"})

	// The integrity-check and rebuild special commands succeed on both.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(docs) VALUES('integrity-check')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(docs) VALUES('integrity-check')"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(docs) VALUES('rebuild')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(docs) VALUES('rebuild')"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(docs) VALUES('integrity-check')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(docs) VALUES('integrity-check')"})
	compareSuccessOrError(t, ctx, "fts5.after_rebuild", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT rowid, title, body FROM docs ORDER BY rowid"})

	// Transaction recovery: rolled-back inserts and deletes leave the
	// table unchanged on both engines.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "BEGIN"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "BEGIN"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs VALUES ('rollback me', 'nope')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs VALUES ('rollback me', 'nope')"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "SAVEPOINT sp1"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "SAVEPOINT sp1"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DELETE FROM docs WHERE rowid = 2"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DELETE FROM docs WHERE rowid = 2"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ROLLBACK TO sp1"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ROLLBACK TO sp1"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ROLLBACK"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ROLLBACK"})
	compareSuccessOrError(t, ctx, "fts5.after_rollback", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT rowid, title, body FROM docs ORDER BY rowid"})

	// Reopen: both engines persist the index and content to their files.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: refPath, Mode: "rw"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: cbsPath, Mode: "rw"})
	compareSuccessOrError(t, ctx, "fts5.reopen_rows", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT rowid, title, body FROM docs ORDER BY rowid"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(docs) VALUES('integrity-check')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs(docs) VALUES('integrity-check')"})

	// Mutations after reopen persist on both engines.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs VALUES ('post reopen', 'still here')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO docs VALUES ('post reopen', 'still here')"})
	compareSuccessOrError(t, ctx, "fts5.reopen_mutate", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT rowid, title, body FROM docs ORDER BY rowid"})

	// External content mode: the index is rebuilt from the content table.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "CREATE TABLE ext(id INTEGER PRIMARY KEY, text TEXT)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "CREATE TABLE ext(id INTEGER PRIMARY KEY, text TEXT)"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE ec USING fts5(text, content='ext', content_rowid='id')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE ec USING fts5(text, content='ext', content_rowid='id')"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO ext VALUES (1, 'external row')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO ext VALUES (1, 'external row')"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO ec(ec) VALUES('rebuild')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO ec(ec) VALUES('rebuild')"})
	compareSuccessOrError(t, ctx, "fts5.external_mode", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT rowid FROM ec ORDER BY rowid"})

	// Contentless mode: inserts succeed and scans return the rowids.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE cl USING fts5(body, content='')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE cl USING fts5(body, content='')"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO cl(rowid, body) VALUES (1, 'indexed text')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO cl(rowid, body) VALUES (1, 'indexed text')"})
	compareSuccessOrError(t, ctx, "fts5.contentless_mode", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT rowid FROM cl ORDER BY rowid"})

	// Malformed option directives fail with the reference's exact text.
	compareSuccessOrError(t, ctx, "fts5.unrecognized_option", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE opt_bad USING fts5(x, y=z)"})
	compareSuccessOrError(t, ctx, "fts5.duplicate_content", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE dup USING fts5(x, content='', content='')"})

	// Shadow tables stay readable, and (defensive mode being off in the
	// library default and this harness) remain directly writable and
	// droppable, on both engines. The physical segment layout is
	// internal, so reads are only required to succeed, not to agree.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "SELECT count(*) FROM docs_data"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "SELECT count(*) FROM docs_data"})
	for _, q := range []string{
		"INSERT INTO docs_data VALUES (99, x'00')",
		"UPDATE docs_data SET block = x'01'",
		"DELETE FROM docs_data",
	} {
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: q})
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: q})
	}
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DROP TABLE docs_data"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DROP TABLE docs_data"})
}

// TestReferenceTracer_FTS5_Match runs the FTS5 MATCH surface
// differentially against the official SQLite build: query-language
// parsing (phrases, prefixes, OR/AND/NOT, NEAR(), colsets, anchors),
// column-scoped MATCH, double-MATCH intersections, rank/bm25/highlight/
// snippet values, hidden columns, and the prepare/step error texts.
func TestReferenceTracer_FTS5_Match(t *testing.T) {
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
	refPath := filepath.Join(dir, "reference.db")
	cbsPath := filepath.Join(dir, "cbs.db")
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: refPath, Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: cbsPath, Mode: "rwc"})

	// Seed identical FTS5, FTS3 and FTS4 tables.
	for _, q := range []string{
		"CREATE VIRTUAL TABLE docs USING fts5(title, body)",
		"INSERT INTO docs VALUES ('hello world', 'foo hello')",
		"INSERT INTO docs VALUES ('hello hello', 'bar')",
		"INSERT INTO docs VALUES ('jumping jack', 'jumps over the lazy dog')",
		"CREATE VIRTUAL TABLE f3 USING fts3(title, body)",
		"INSERT INTO f3 VALUES ('alpha beta', 'gamma delta')",
		"INSERT INTO f3 VALUES ('delta', 'alpha omega')",
		"CREATE VIRTUAL TABLE f4 USING fts4(title, body)",
		"INSERT INTO f4 VALUES ('alpha beta', 'gamma delta')",
		"INSERT INTO f4 VALUES ('delta', 'alpha omega')",
		"CREATE VIRTUAL TABLE p USING fts5(x, tokenize = 'porter')",
		"INSERT INTO p VALUES ('running quickly')",
		"INSERT INTO p VALUES ('runner jumps')",
		"CREATE VIRTUAL TABLE u0 USING fts5(x, tokenize = 'unicode61 remove_diacritics 0')",
		"INSERT INTO u0 VALUES ('Wörld')",
		"CREATE VIRTUAL TABLE asc USING fts5(x, tokenize = 'ascii')",
		"INSERT INTO asc VALUES ('Wörld')",
	} {
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: q})
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: q})
	}

	// The bogus tokenizer CREATE fails on both engines with the same
	// error code; the tokenchars exception table is created through the
	// exec path (the query op cannot execute DDL on the CBS runner).
	compareSuccessOrError(t, ctx, "fts5.match.bogus_tokenizer", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE b USING fts5(x, tokenize = 'bogus')"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE u1 USING fts5(x, tokenize = 'unicode61 tokenchars abc')"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE u1 USING fts5(x, tokenize = 'unicode61 tokenchars abc')"})

	// Query-language matrix.
	for _, q := range []string{
		"SELECT rowid FROM docs WHERE docs MATCH 'hello' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'he*' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello OR bar' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello AND world' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH '\"hello world\"' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello NOT bar' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'NEAR(hello world)' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'NEAR(hello world, 5)' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'title : hello' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH '^hello world' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'NEAR(hello)' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello + world' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'jump*' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello*' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello^2' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE title MATCH 'hello' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE body MATCH 'hello' ORDER BY rowid",
		"SELECT count(*) FROM docs WHERE docs MATCH 'hello' AND body MATCH 'foo'",
		"SELECT count(*) FROM docs WHERE docs MATCH 'hello' AND docs MATCH 'world'",
		"SELECT count(*) FROM docs WHERE title MATCH 'hello' AND body MATCH 'hello'",
		"SELECT count(*) FROM docs WHERE docs MATCH 'jumping' AND docs MATCH 'jumps'",
		"SELECT rowid, rank FROM docs WHERE docs MATCH 'hello' ORDER BY rowid",
		"SELECT rowid, bm25(docs) FROM docs WHERE docs MATCH 'hello' ORDER BY rowid",
		"SELECT rowid, bm25(docs, 0, 5) FROM docs WHERE docs MATCH 'hello' ORDER BY rowid",
		"SELECT rowid, bm25(docs) FROM docs WHERE docs MATCH 'hello' ORDER BY rank",
		"SELECT rowid, highlight(docs, 0, '<b>', '</b>') FROM docs WHERE docs MATCH 'hello' ORDER BY rowid",
		"SELECT rowid, highlight(docs, -1, '<b>', '</b>') FROM docs WHERE docs MATCH 'hello' ORDER BY rowid",
		"SELECT rowid, snippet(docs, 1, '[', ']', '...', 12) FROM docs WHERE docs MATCH 'hello' ORDER BY rowid",
		"SELECT rowid, snippet(docs, 0, '[', ']', '...', 12) FROM docs WHERE docs MATCH 'hello' ORDER BY rowid",
		"SELECT rowid, snippet(docs, -1, '[', ']', '...', 12) FROM docs WHERE docs MATCH 'hello' ORDER BY rowid",
		"SELECT rank FROM docs ORDER BY rowid",
		"SELECT bm25(docs) FROM docs",
		"SELECT rowid, bm25(docs) FROM docs ORDER BY rowid",
		"SELECT rowid, highlight(docs, 0, '<b>', '</b>') FROM docs ORDER BY rowid",
		"SELECT bm25(title) FROM docs",
		"SELECT rowid FROM f3 WHERE f3 MATCH 'alpha' ORDER BY rowid",
		"SELECT rowid FROM f3 WHERE f3 MATCH 'alpha*' ORDER BY rowid",
		"SELECT rowid FROM f4 WHERE f4 MATCH 'alpha' ORDER BY rowid",
		"SELECT rowid FROM f4 WHERE f4 MATCH 'alpha*' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'bar-' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello-bar' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH '-bar' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'foo:hello' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello^' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'NOT hello' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello NOT' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello OR OR world' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello^2.0' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'NEAR(a, b)' ORDER BY rowid",
		"SELECT count(*) FROM docs WHERE docs MATCH ''",
		"SELECT count(*) FROM docs WHERE docs MATCH NULL",
		"SELECT count(*) FROM docs WHERE docs MATCH 'x' AND rank > 0",
		"SELECT rowid FROM p WHERE p MATCH 'run' ORDER BY rowid",
		"SELECT rowid FROM p WHERE p MATCH 'running' ORDER BY rowid",
		"SELECT rowid FROM p WHERE p MATCH 'jump' ORDER BY rowid",
		"SELECT rowid FROM p WHERE p MATCH 'jumping' ORDER BY rowid",
		"SELECT rowid FROM p WHERE p MATCH 'quick' ORDER BY rowid",
		"SELECT rowid FROM p WHERE p MATCH 'quickly' ORDER BY rowid",
		"SELECT rowid FROM p WHERE p MATCH 'runner' ORDER BY rowid",
		"SELECT rowid FROM p WHERE p MATCH 'runs' ORDER BY rowid",
		"SELECT rowid FROM p WHERE p MATCH 'running jumps' ORDER BY rowid",
		"SELECT rowid FROM u0 WHERE u0 MATCH 'world' ORDER BY rowid",
		"SELECT rowid FROM u0 WHERE u0 MATCH 'wörld' ORDER BY rowid",
		"SELECT rowid FROM asc WHERE asc MATCH 'world' ORDER BY rowid",
		"SELECT rowid FROM asc WHERE asc MATCH 'wörld' ORDER BY rowid",
		"SELECT rowid FROM docs WHERE docs MATCH 'hello' AND title = 'hello world' ORDER BY rowid",
	} {
		compareSuccessOrError(t, ctx, "fts5.match."+q, referenceClient, cbsClient,
			protocol.Request{Op: "query", SQL: q})
	}

	// Upstream SQLite 3.55.0 regression in fts5SnippetFunction: when snippet()
	// is invoked without a MATCH clause, xPhraseCount() returns 0 and
	// sqlite3_malloc64(0) returns NULL, causing SQLite 3.55.0 to spuriously
	// report SQLITE_NOMEM ("out of memory"). Verify CBS returns valid snippet
	// rows instead of emulating the upstream OOM bug.
	for _, q := range []string{
		"SELECT rowid, snippet(docs, 0, '[', ']', '...', 12) FROM docs ORDER BY rowid",
		"SELECT rowid, snippet(docs, 1, '[', ']', '...', 12) FROM docs ORDER BY rowid",
	} {
		resp := mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: q})
		if len(resp.Rows) != 3 {
			t.Fatalf("%s: got %d rows, want 3", q, len(resp.Rows))
		}
	}

	// Reopen: MATCH queries keep working from the persisted index.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: refPath, Mode: "rw"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: cbsPath, Mode: "rw"})
	compareSuccessOrError(t, ctx, "fts5.match.reopen", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT rowid, title FROM docs WHERE docs MATCH 'hello' ORDER BY rowid"})
	compareSuccessOrError(t, ctx, "fts5.match.reopen_bm25", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT rowid, bm25(docs) FROM docs WHERE docs MATCH 'hello' ORDER BY rowid"})
}
