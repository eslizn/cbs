package driver_test

import (
	"context"
	"database/sql"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// seedDocs creates the shared FTS5 fixture used by the MATCH tests:
// three documents whose titles/bodies exercise terms, prefixes,
// phrases, NEAR windows and column scoping.
func seedDocs(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE docs USING fts5(title, body)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('hello world', 'foo hello')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('hello hello', 'bar')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO docs VALUES ('jumping jack', 'jumps over the lazy dog')"))
}

// TestDriver_FTS5_MatchQueries covers the MATCH query language: bare
// terms, prefixes, OR/AND/NOT, phrases, NEAR() windows, column filters,
// caret anchors, boosts, column-scoped MATCH, double-MATCH
// intersections and residual filters. Expected rowids are locked to the
// reference engine by the conformance tracer.
func TestDriver_FTS5_MatchQueries(t *testing.T) {
	db := openMemoryDB(t)
	seedDocs(t, db)

	cases := []struct {
		name string
		stmt string
		want []int64
	}{
		{"bare term", "SELECT rowid FROM docs WHERE docs MATCH 'hello' ORDER BY rowid", []int64{1, 2}},
		{"prefix", "SELECT rowid FROM docs WHERE docs MATCH 'he*' ORDER BY rowid", []int64{1, 2}},
		{"prefix jump", "SELECT rowid FROM docs WHERE docs MATCH 'jump*' ORDER BY rowid", []int64{3}},
		{"prefix hello", "SELECT rowid FROM docs WHERE docs MATCH 'hello*' ORDER BY rowid", []int64{1, 2}},
		{"OR", "SELECT rowid FROM docs WHERE docs MATCH 'hello OR bar' ORDER BY rowid", []int64{1, 2}},
		{"AND", "SELECT rowid FROM docs WHERE docs MATCH 'hello AND world' ORDER BY rowid", []int64{1}},
		{"phrase", "SELECT rowid FROM docs WHERE docs MATCH '\"hello world\"' ORDER BY rowid", []int64{1}},
		{"NOT", "SELECT rowid FROM docs WHERE docs MATCH 'hello NOT bar' ORDER BY rowid", []int64{1}},
		{"NEAR", "SELECT rowid FROM docs WHERE docs MATCH 'NEAR(hello world)' ORDER BY rowid", []int64{1}},
		{"NEAR with distance", "SELECT rowid FROM docs WHERE docs MATCH 'NEAR(hello world, 5)' ORDER BY rowid", []int64{1}},
		{"NEAR single phrase", "SELECT rowid FROM docs WHERE docs MATCH 'NEAR(hello)' ORDER BY rowid", []int64{1, 2}},
		{"column filter", "SELECT rowid FROM docs WHERE docs MATCH 'title : hello' ORDER BY rowid", []int64{1, 2}},
		{"caret anchor", "SELECT rowid FROM docs WHERE docs MATCH '^hello world' ORDER BY rowid", []int64{1}},
		{"implicit AND", "SELECT rowid FROM docs WHERE docs MATCH 'hello + world' ORDER BY rowid", []int64{1}},
		{"boost matches nothing here", "SELECT rowid FROM docs WHERE docs MATCH 'hello^2' ORDER BY rowid", nil},
		{"title MATCH", "SELECT rowid FROM docs WHERE title MATCH 'hello' ORDER BY rowid", []int64{1, 2}},
		{"body MATCH", "SELECT rowid FROM docs WHERE body MATCH 'hello' ORDER BY rowid", []int64{1}},
		{"double MATCH body", "SELECT count(*) FROM docs WHERE docs MATCH 'hello' AND body MATCH 'foo'", []int64{1}},
		{"double MATCH terms", "SELECT count(*) FROM docs WHERE docs MATCH 'hello' AND docs MATCH 'world'", []int64{1}},
		{"double MATCH columns", "SELECT count(*) FROM docs WHERE title MATCH 'hello' AND body MATCH 'hello'", []int64{1}},
		{"double MATCH stems", "SELECT count(*) FROM docs WHERE docs MATCH 'jumping' AND docs MATCH 'jumps'", []int64{1}},
		{"MATCH plus column equality", "SELECT rowid FROM docs WHERE docs MATCH 'hello' AND title = 'hello world' ORDER BY rowid", []int64{1}},
		{"MATCH plus rank filter", "SELECT count(*) FROM docs WHERE docs MATCH 'x' AND rank > 0", []int64{0}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, queryInts(t, db, c.stmt))
		})
	}
}

// TestDriver_FTS5_MatchErrors locks the reference prepare/step error
// texts for malformed MATCH patterns.
func TestDriver_FTS5_MatchErrors(t *testing.T) {
	db := openMemoryDB(t)
	seedDocs(t, db)

	cases := []struct {
		name string
		stmt string
		want string
	}{
		{"minus term", "SELECT rowid FROM docs WHERE docs MATCH '-bar'", "no such column: bar"},
		{"trailing minus", "SELECT rowid FROM docs WHERE docs MATCH 'bar-'", "fts5: syntax error near \"\""},
		{"hyphen phrase", "SELECT rowid FROM docs WHERE docs MATCH 'hello-bar'", "no such column: bar"},
		{"unknown column", "SELECT rowid FROM docs WHERE docs MATCH 'foo:hello'", "no such column: foo"},
		{"caret without boost", "SELECT rowid FROM docs WHERE docs MATCH 'hello^'", "fts5: syntax error near \"\""},
		{"trailing NOT", "SELECT rowid FROM docs WHERE docs MATCH 'hello NOT'", "fts5: syntax error near \"\""},
		{"leading NOT", "SELECT rowid FROM docs WHERE docs MATCH 'NOT hello'", "fts5: syntax error near \"NOT\""},
		{"double OR", "SELECT rowid FROM docs WHERE docs MATCH 'hello OR OR world'", "fts5: syntax error near \"OR\""},
		{"fractional boost", "SELECT rowid FROM docs WHERE docs MATCH 'hello^2.0'", "fts5: syntax error near \".\""},
		{"NEAR non-integer", "SELECT rowid FROM docs WHERE docs MATCH 'NEAR(a, b)'", "expected integer, got \"b\""},
		{"empty pattern", "SELECT count(*) FROM docs WHERE docs MATCH ''", "fts5: syntax error near \"\""},
		{"NULL pattern", "SELECT count(*) FROM docs WHERE docs MATCH NULL", "fts5: syntax error near \"\""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rows, err := db.Query(c.stmt)
			if err != nil {
				require.ErrorContains(t, err, c.want)
				return
			}
			defer rows.Close()
			var sink any
			for rows.Next() {
				require.NoError(t, rows.Scan(&sink))
			}
			require.ErrorContains(t, rows.Err(), c.want)
		})
	}
}

// TestDriver_FTS5_RankingAux covers rank and the bm25/highlight/snippet
// auxiliary functions with and without a MATCH query. Float values are
// locked to the reference engine by the conformance tracer; negative
// zero is asserted by sign bit because the reference sums zero
// frequencies.
func TestDriver_FTS5_RankingAux(t *testing.T) {
	db := openMemoryDB(t)
	seedDocs(t, db)

	type pair struct {
		rowID int64
		score float64
	}
	queryPairs := func(q string) []pair {
		t.Helper()
		rows, err := db.Query(q)
		require.NoError(t, err)
		defer rows.Close()
		var out []pair
		for rows.Next() {
			var p pair
			require.NoError(t, rows.Scan(&p.rowID, &p.score))
			out = append(out, p)
		}
		require.NoError(t, rows.Err())
		return out
	}

	// rank and bm25 agree with the unweighted BM25 score.
	bm25 := []pair{
		{1, -1.4325581395348839e-06},
		{2, -1.5285359801488835e-06},
	}
	require.Equal(t, bm25, queryPairs("SELECT rowid, rank FROM docs WHERE docs MATCH 'hello' ORDER BY rowid"))
	require.Equal(t, bm25, queryPairs("SELECT rowid, bm25(docs) FROM docs WHERE docs MATCH 'hello' ORDER BY rowid"))

	// ORDER BY rank reorders by ascending score.
	require.Equal(t, []pair{{2, -1.5285359801488835e-06}, {1, -1.4325581395348839e-06}},
		queryPairs("SELECT rowid, bm25(docs) FROM docs WHERE docs MATCH 'hello' ORDER BY rank"))

	// Per-column weights: row 2 has no 'hello' instance in body, so its
	// weighted score is negative zero.
	weighted := queryPairs("SELECT rowid, bm25(docs, 0, 5) FROM docs WHERE docs MATCH 'hello' ORDER BY rowid")
	require.Len(t, weighted, 2)
	require.Equal(t, int64(1), weighted[0].rowID)
	require.Equal(t, -1.8117647058823529e-06, weighted[0].score)
	require.Equal(t, int64(2), weighted[1].rowID)
	require.True(t, math.Signbit(weighted[1].score))

	// highlight/snippet with MATCH.
	require.Equal(t, []string{"<b>hello</b> world", "<b>hello</b> <b>hello</b>"},
		queryStrings(t, db, "SELECT highlight(docs, 0, '<b>', '</b>') FROM docs WHERE docs MATCH 'hello' ORDER BY rowid"))
	require.Equal(t, []string{"", ""},
		queryStrings(t, db, "SELECT highlight(docs, -1, '<b>', '</b>') FROM docs WHERE docs MATCH 'hello' ORDER BY rowid"))
	require.Equal(t, []string{"[hello] world", "[hello] [hello]"},
		queryStrings(t, db, "SELECT snippet(docs, 0, '[', ']', '...', 12) FROM docs WHERE docs MATCH 'hello' ORDER BY rowid"))
	require.Equal(t, []string{"foo [hello]", "bar"},
		queryStrings(t, db, "SELECT snippet(docs, 1, '[', ']', '...', 12) FROM docs WHERE docs MATCH 'hello' ORDER BY rowid"))
	require.Equal(t, []string{"[hello] world", "[hello] [hello]"},
		queryStrings(t, db, "SELECT snippet(docs, -1, '[', ']', '...', 12) FROM docs WHERE docs MATCH 'hello' ORDER BY rowid"))

	// Without MATCH: rank is NULL, bm25 is negative zero, and the text
	// functions return the raw column text (snippet truncation is skipped
	// when there is no match).
	rows, err := db.Query("SELECT rank FROM docs ORDER BY rowid")
	require.NoError(t, err)
	var n int
	for rows.Next() {
		var r sql.NullFloat64
		require.NoError(t, rows.Scan(&r))
		require.False(t, r.Valid)
		n++
	}
	require.NoError(t, rows.Err())
	require.Equal(t, 3, n)
	rows.Close()

	empty := queryPairs("SELECT rowid, bm25(docs) FROM docs ORDER BY rowid")
	require.Len(t, empty, 3)
	for _, p := range empty {
		require.True(t, math.Signbit(p.score))
	}
	require.Equal(t, []string{"hello world", "hello hello", "jumping jack"},
		queryStrings(t, db, "SELECT highlight(docs, 0, '<b>', '</b>') FROM docs ORDER BY rowid"))
	require.Equal(t, []string{"", "", ""},
		queryStrings(t, db, "SELECT highlight(docs, -1, '<b>', '</b>') FROM docs ORDER BY rowid"))
	require.Equal(t, []string{"hello world", "hello hello", "jumping jack"},
		queryStrings(t, db, "SELECT snippet(docs, 0, '[', ']', '...', 12) FROM docs ORDER BY rowid"))
	require.Equal(t, []string{"foo hello", "bar", "jumps over the lazy dog"},
		queryStrings(t, db, "SELECT snippet(docs, 1, '[', ']', '...', 12) FROM docs ORDER BY rowid"))

	// The first argument must be the table-name hidden column.
	rows2, err := db.Query("SELECT bm25(title) FROM docs")
	if err != nil {
		require.ErrorContains(t, err, "no such cursor: 0")
	} else {
		defer rows2.Close()
		var sink any
		for rows2.Next() {
			require.NoError(t, rows2.Scan(&sink))
		}
		require.ErrorContains(t, rows2.Err(), "no such cursor: 0")
	}
}

// TestDriver_FTS5_Tokenizers covers the built-in tokenizers: porter
// stemming, unicode61 diacritic removal (and its disablement), ascii
// case folding, and the separators/tokenchars exceptions. Expected
// rowids are locked to the reference engine by the conformance tracer.
func TestDriver_FTS5_Tokenizers(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE p USING fts5(x, tokenize = 'porter')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES ('running quickly')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES ('runner jumps')"))
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE ud USING fts5(x, tokenize = 'unicode61')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO ud VALUES ('Wörld')"))
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE u0 USING fts5(x, tokenize = 'unicode61 remove_diacritics 0')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO u0 VALUES ('Wörld')"))
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE ascii USING fts5(x, tokenize = 'ascii')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO ascii VALUES ('Wörld')"))
	require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE usep USING fts5(x, tokenize = 'unicode61 separators 0123456789 tokenchars abc')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO usep VALUES ('1a2b3c hello')"))

	// porter: running/run/runs stem to run (row 1); runner stays runner
	// (row 2); jumps/jumping stem to jump (row 2); quickly stems to
	// quickli, so 'quick' does not match.
	for _, c := range []struct {
		pattern string
		want    []int64
	}{
		{"run", []int64{1}},
		{"running", []int64{1}},
		{"runs", []int64{1}},
		{"runner", []int64{2}},
		{"jump", []int64{2}},
		{"jumping", []int64{2}},
		{"quickly", []int64{1}},
		{"quick", nil},
		{"running jumps", nil},
	} {
		require.Equal(t, c.want, queryInts(t, db, "SELECT rowid FROM p WHERE p MATCH '"+c.pattern+"' ORDER BY rowid"))
	}

	// unicode61 removes diacritics by default.
	require.Equal(t, []int64{1}, queryInts(t, db, "SELECT rowid FROM ud WHERE ud MATCH 'world' ORDER BY rowid"))
	require.Equal(t, []int64{1}, queryInts(t, db, "SELECT rowid FROM ud WHERE ud MATCH 'wörld' ORDER BY rowid"))
	// remove_diacritics 0 keeps the accent.
	require.Equal(t, []int64{1}, queryInts(t, db, "SELECT rowid FROM u0 WHERE u0 MATCH 'wörld' ORDER BY rowid"))
	require.Empty(t, queryInts(t, db, "SELECT rowid FROM u0 WHERE u0 MATCH 'world' ORDER BY rowid"))
	// ascii folds case but keeps the accent.
	require.Equal(t, []int64{1}, queryInts(t, db, "SELECT rowid FROM ascii WHERE ascii MATCH 'wörld' ORDER BY rowid"))
	require.Empty(t, queryInts(t, db, "SELECT rowid FROM ascii WHERE ascii MATCH 'world' ORDER BY rowid"))
	// separators/tokenchars add exceptions to the default classification.
	require.Equal(t, []int64{1}, queryInts(t, db, "SELECT rowid FROM usep WHERE usep MATCH '1a2b3c' ORDER BY rowid"))
	require.Equal(t, []int64{1}, queryInts(t, db, "SELECT rowid FROM usep WHERE usep MATCH 'a' ORDER BY rowid"))

	// Unknown tokenizer names use the reference error text.
	err := exec0(db, ctx, "CREATE VIRTUAL TABLE b USING fts5(x, tokenize = 'bogus')")
	require.ErrorContains(t, err, "no such tokenizer: bogus")
}

// TestDriver_FTS5_FTS3FTS4Match covers the in-scope FTS3/FTS4 MATCH
// compatibility surface: term and prefix queries return reference
// rowids, and a second MATCH term on the same table fails like the
// reference.
func TestDriver_FTS5_FTS3FTS4Match(t *testing.T) {
	db := openMemoryDB(t)
	ctx := context.Background()
	for _, name := range []string{"f3", "f4"} {
		require.NoError(t, exec0(db, ctx, "CREATE VIRTUAL TABLE "+name+" USING fts3(title, body)"))
		require.NoError(t, exec0(db, ctx, "INSERT INTO "+name+" VALUES ('alpha beta', 'gamma delta')"))
		require.NoError(t, exec0(db, ctx, "INSERT INTO "+name+" VALUES ('delta', 'alpha omega')"))
	}
	for _, c := range []struct {
		name    string
		table   string
		pattern string
		want    []int64
	}{
		{"f3 term", "f3", "alpha", []int64{1, 2}},
		{"f3 prefix", "f3", "alpha*", []int64{1, 2}},
		{"f4 term", "f4", "alpha", []int64{1, 2}},
		{"f4 prefix", "f4", "alpha*", []int64{1, 2}},
	} {
		require.Equal(t, c.want, queryInts(t, db, "SELECT rowid FROM "+c.table+" WHERE "+c.table+" MATCH '"+c.pattern+"' ORDER BY rowid"))
	}
	for _, table := range []string{"f3", "f4"} {
		rows, err := db.Query("SELECT rowid FROM " + table + " WHERE " + table + " MATCH 'alpha' AND " + table + " MATCH 'delta'")
		require.NoError(t, err)
		for rows.Next() {
		}
		rowsErr := rows.Err()
		require.NoError(t, rows.Close())
		require.ErrorContains(t, rowsErr, "unable to use function MATCH")
	}
}

// TestDriver_FTS5_MatchParameterBinding verifies that MATCH patterns
// accept bound parameters with the same semantics as literals.
func TestDriver_FTS5_MatchParameterBinding(t *testing.T) {
	db := openMemoryDB(t)
	seedDocs(t, db)

	rows, err := db.Query("SELECT rowid FROM docs WHERE docs MATCH ? ORDER BY rowid", "hello")
	require.NoError(t, err)
	var got []int64
	for rows.Next() {
		var r int64
		require.NoError(t, rows.Scan(&r))
		got = append(got, r)
	}
	require.NoError(t, rows.Err())
	rows.Close()
	require.Equal(t, []int64{1, 2}, got)

	errRows, err := db.QueryContext(context.Background(), "SELECT count(*) FROM docs WHERE docs MATCH ?", "")
	if err != nil {
		require.ErrorContains(t, err, "fts5: syntax error near \"\"")
	} else {
		errRows.Close()
		t.Fatal("empty MATCH pattern should fail")
	}
}

// TestDriver_FTS5_CursorIDHiddenColumn verifies the hidden table-name
// column: it reports an integer cursor id that is stable across the rows
// of one query.
func TestDriver_FTS5_CursorIDHiddenColumn(t *testing.T) {
	db := openMemoryDB(t)
	seedDocs(t, db)

	for _, q := range []string{
		"SELECT docs FROM docs ORDER BY rowid",
		"SELECT docs FROM docs WHERE docs MATCH 'hello' ORDER BY rowid",
	} {
		rows, err := db.Query(q)
		require.NoError(t, err)
		var id int64
		first := true
		for rows.Next() {
			var v any
			require.NoError(t, rows.Scan(&v))
			n, ok := v.(int64)
			require.True(t, ok, "cursor id must be an integer, got %T", v)
			if first {
				id = n
				first = false
			}
			require.Equal(t, id, n, "cursor id must be stable within one query")
		}
		require.NoError(t, rows.Err())
		rows.Close()
		require.False(t, first, "expected at least one row")
	}
}
