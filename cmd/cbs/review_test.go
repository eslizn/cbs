package main

import (
	"context"
	"database/sql"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCBSCLI_ReviewHelpers(t *testing.T) {
	// isQueryStmt: leading comments, VALUES, WITH SELECT, WITH DML, RETURNING, non-query.
	require.True(t, isQueryStmt("-- comment\nSELECT 1"))
	require.True(t, isQueryStmt("/* block */ VALUES (1)"))
	require.True(t, isQueryStmt("(SELECT 1)"))
	require.True(t, isQueryStmt("INSERT INTO t VALUES (1) RETURNING id"))
	require.False(t, isQueryStmt("INSERT INTO t VALUES (1)"))
	require.True(t, isQueryStmt("WITH c AS (SELECT 1) SELECT * FROM c"))
	require.False(t, isQueryStmt("WITH c AS (SELECT 1) INSERT INTO t SELECT * FROM c"))
	require.True(t, isQueryStmt("WITH c AS (SELECT 1) DELETE FROM t WHERE id IN (SELECT * FROM c) RETURNING id"))
	require.False(t, isQueryStmt(""))
	require.False(t, isQueryStmt("123"))

	// scanStmts / splitStmts / stmtComplete: quotes, comments, triggers with CASE..END.
	sqlBatch := `
		CREATE TEMP TRIGGER tr AFTER INSERT ON t BEGIN
			SELECT CASE WHEN NEW.a > 0 THEN 1 END;
			INSERT INTO log VALUES ('a;''b', "c;""d", [e;f]); -- ; in comment
		END;
		/* ; in block comment */
		SELECT 1;`
	stmts, complete := scanStmts(sqlBatch)
	require.True(t, complete)
	require.Len(t, stmts, 2)
	require.False(t, stmtComplete("CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT 1;"))
	require.False(t, stmtComplete("SELECT 'unterminated;"))
	require.False(t, stmtComplete("SELECT 1 /* unclosed ;"))
	require.Equal(t, 2, len(splitStmts("SELECT 1; SELECT 2;")))

	// .schema / .indexes object completion.
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(context.Background(), "CREATE TABLE items (id INT)")
	require.NoError(t, err)
	_, err = db.ExecContext(context.Background(), "CREATE INDEX idx_items ON items(id)")
	require.NoError(t, err)
	c := &sqlCompleter{db: db}
	comps, off := c.Do([]rune(".schema it"), len([]rune(".schema it")))
	require.Equal(t, 2, off)
	require.True(t, containsCompletion(comps, "ems"))
	comps, off = c.Do([]rune(".indexes idx_"), len([]rune(".indexes idx_")))
	require.Equal(t, 4, off)
	require.True(t, containsCompletion(comps, "items"))
	comps, _ = c.Do([]rune(".help x"), len([]rune(".help x")))
	require.Nil(t, comps)
	require.Nil(t, (&sqlCompleter{}).schemaObjectCandidates())
}

func TestCBSCLI_Batch4Review(t *testing.T) {
	// normalizeREPLDSN defaults to mode=rwc, preserves explicit mode=rw, and leaves daemon DSNs untouched.
	daemonDSN := "s3:///tmp/c?db=app.db&daemon=/tmp/cache"
	require.Equal(t, daemonDSN, normalizeREPLDSN(daemonDSN))
	require.Equal(t, "s3:///tmp/c?db=app.db&mode=rwc", normalizeREPLDSN("s3:///tmp/c?db=app.db"))
	require.Equal(t, "s3:///tmp/c?db=app.db&mode=rw", normalizeREPLDSN("s3:///tmp/c?db=app.db&mode=rw"))
	require.Equal(t, "/tmp/app.db?mode=rwc", normalizeREPLDSN("/tmp/app.db"))

	// runDaemonCommand rejects out-of-range ports.
	for _, badPort := range []string{"-1", "65536"} {
		cmd := newCommand()
		cmd.Writer = io.Discard
		cmd.ErrWriter = io.Discard
		err := cmd.Run(context.Background(), []string{"cbs", "daemon", "--port", badPort})
		require.ErrorContains(t, err, "invalid port")
	}

	// scanSQL ignores comment/whitespace-only trailing fragments and marks blank/comment-only non-pending.
	stmts, complete, pending := scanSQL("SELECT 1; -- trailing comment")
	require.Len(t, stmts, 1)
	require.True(t, complete)
	require.False(t, pending)

	stmts, complete, pending = scanSQL("-- only comment")
	require.Empty(t, stmts)
	require.False(t, complete)
	require.False(t, pending)

	stmts, complete, pending = scanSQL("SELECT 1;")
	require.Len(t, stmts, 1)
	require.True(t, complete)
	require.False(t, pending)

	// Parameterized .schema / .indexes and runScanner prompts.
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(context.Background(), `CREATE TABLE "my-tbl" (id INT)`)
	require.NoError(t, err)
	_, err = db.ExecContext(context.Background(), `CREATE INDEX "idx-my" ON "my-tbl"(id)`)
	require.NoError(t, err)

	origIn, origOut := os.Stdin, os.Stdout
	inR, inW, err := os.Pipe()
	require.NoError(t, err)
	outR, outW, err := os.Pipe()
	require.NoError(t, err)
	os.Stdin, os.Stdout = inR, outW
	defer func() {
		os.Stdin, os.Stdout = origIn, origOut
	}()

	_, err = inW.WriteString("\n-- comment\nSELECT\n1;\n.schema my-tbl\n.indexes my-tbl\n.quit\n")
	require.NoError(t, err)
	require.NoError(t, inW.Close())

	(&repl{db: db}).runScanner()
	require.NoError(t, outW.Close())
	outBytes, err := io.ReadAll(outR)
	require.NoError(t, err)
	out := string(outBytes)
	require.True(t, strings.Contains(out, "  ...> "), out)
	require.True(t, strings.Contains(out, "my-tbl"), out)
	require.True(t, strings.Contains(out, "idx-my"), out)
}
