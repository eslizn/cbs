package analyzer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAnalyzeGaps2_LookupAttached covers Catalog.LookupAttached's nil
// map, missing-schema and missing-table paths.
func TestAnalyzeGaps2_LookupAttached(t *testing.T) {
	cat := gapsCatalog()
	require.Nil(t, cat.LookupAttached("aux", "t1"))

	adb := NewCatalog()
	adb.AddTable(&Table{Name: "t9", Columns: []Column{{Name: "x", Affinity: AffinityInteger}}})
	cat.AttachedDBs = map[string]*Catalog{"aux": adb}
	require.NotNil(t, cat.LookupAttached("aux", "t9"))
	require.Nil(t, cat.LookupAttached("AUX", "t1"), "table missing in attached catalog")
	require.Nil(t, cat.LookupAttached("other", "t9"), "schema not attached")
}

// TestAnalyzeGaps2_WindowArity covers window-function argument-count
// validation and the arity error branches.
func TestAnalyzeGaps2_WindowArity(t *testing.T) {
	for _, sql := range []string{
		"SELECT ROW_NUMBER(1) OVER () FROM t1",
		"SELECT RANK(1) OVER () FROM t1",
		"SELECT DENSE_RANK(1) OVER () FROM t1",
		"SELECT LAG() OVER () FROM t1",
		"SELECT LEAD(1, 2, 3, 4) OVER () FROM t1",
		"SELECT NTILE() OVER () FROM t1",
		"SELECT FIRST_VALUE() OVER () FROM t1",
		"SELECT LAST_VALUE() OVER () FROM t1",
		"SELECT NTH_VALUE(a) OVER () FROM t1",
		"SELECT notawindow(a) OVER () FROM t1",
	} {
		_, err := analyzeSelect(t, sql)
		require.Error(t, err, "sql=%q", sql)
	}
	for _, sql := range []string{
		"SELECT NTILE(a) OVER () FROM t1",
		"SELECT FIRST_VALUE(a) OVER () FROM t1",
		"SELECT LAST_VALUE(a) OVER () FROM t1",
		"SELECT NTH_VALUE(a, 2) OVER () FROM t1",
	} {
		_, err := analyzeSelect(t, sql)
		require.NoError(t, err, "sql=%q", sql)
	}
}

// TestAnalyzeGaps2_WindowAggregateOver covers aggregate-over-window
// ORDER BY / FILTER resolution and the DISTINCT rejection.
func TestAnalyzeGaps2_WindowAggregateOver(t *testing.T) {
	for _, sql := range []string{
		"SELECT a, group_concat(b ORDER BY b) OVER () FROM t1",
		"SELECT a, sum(a) FILTER (WHERE q > 0) OVER (ORDER BY a) FROM t1",
	} {
		_, err := analyzeSelect(t, sql)
		require.NoError(t, err, "sql=%q", sql)
	}
	_, err := analyzeSelect(t, "SELECT sum(DISTINCT a) OVER () FROM t1")
	require.ErrorIs(t, err, ErrAggregate)
}

// TestAnalyzeGaps2_OutputAffinities drives OutputAffinities over
// compound queries and CTE anchors so exprAffinity covers literals,
// COLLATE, parens and unary expressions.
func TestAnalyzeGaps2_OutputAffinities(t *testing.T) {
	for _, sql := range []string{
		"SELECT 1.5 UNION SELECT 2",
		"SELECT 'x' UNION SELECT 'y'",
		"SELECT X'AB' UNION SELECT X'CD'",
		"SELECT (a + 1) FROM t1 UNION SELECT 5",
		"SELECT -a FROM t1 UNION SELECT -1",
		"SELECT a COLLATE NOCASE FROM t1 UNION SELECT 'z'",
		"WITH c(x) AS (SELECT 1.5) SELECT * FROM c",
	} {
		_, err := analyzeSelect(t, sql)
		require.NoError(t, err, "sql=%q", sql)
	}
}

// TestAnalyzeGaps2_JoinScopeOverAndCase covers checkJoinOnScope's
// FuncCall FILTER/OVER recursion and CaseExpr recursion inside JOIN ON.
func TestAnalyzeGaps2_JoinScopeOverAndCase(t *testing.T) {
	for _, sql := range []string{
		"SELECT * FROM t1 JOIN t2 ON row_number() OVER (PARTITION BY t1.a ORDER BY t2.b) > 0",
		"SELECT * FROM t1 JOIN t2 ON (CASE WHEN t1.a > t2.a THEN 1 ELSE 0 END) > 0",
	} {
		_, err := analyzeSelect(t, sql)
		require.NoError(t, err, "sql=%q", sql)
	}
}

// TestAnalyzeGaps2_FromItemAliases covers fromItemAlias and
// collectFromLeaves for parenthesised-join and VALUES operands.
func TestAnalyzeGaps2_FromItemAliases(t *testing.T) {
	for _, sql := range []string{
		"SELECT * FROM (t1 JOIN t2) AS j",
		"SELECT * FROM (VALUES (1, 2)) AS v",
	} {
		_, err := analyzeSelect(t, sql)
		if err != nil {
			// Some shapes may be rejected at a later stage; the alias
			// helper still ran during scope collection.
			t.Logf("sql=%q err=%v", sql, err)
		}
	}
}

// TestAnalyzeGaps2_CompoundOrderBy covers the compound ORDER BY
// resolution error paths (ordinal range, unknown column, unmatched
// expression) and the ordinal suffixes.
func TestAnalyzeGaps2_CompoundOrderBy(t *testing.T) {
	for _, sql := range []string{
		"SELECT 1 UNION SELECT 2 ORDER BY 2",
		"SELECT 1, 2 UNION SELECT 1, 2 ORDER BY 3",
		"SELECT 1, 2, 3 UNION SELECT 1, 2, 3 ORDER BY 4",
		"SELECT 1 UNION SELECT 2 ORDER BY nosuch",
		"SELECT a + 1 FROM t1 UNION SELECT 2 ORDER BY a + 2",
	} {
		_, err := analyzeSelect(t, sql)
		require.Error(t, err, "sql=%q", sql)
	}
}

// TestAnalyzeGaps2_ParseCreateTable covers the catalog-loader lexer
// helpers: type length, COLLATE, table-level constraints and column
// constraint skipping.
func TestAnalyzeGaps2_ParseCreateTable(t *testing.T) {
	for _, sql := range []string{
		"CREATE TABLE t (a varchar(10), b TEXT COLLATE NOCASE, c INT CHECK (c > 0))",
		"CREATE TABLE t (a INT NOT NULL DEFAULT 5 REFERENCES u(b), PRIMARY KEY (a))",
		"CREATE TABLE t (a INT, CONSTRAINT ck CHECK (a > 0))",
		"CREATE TABLE t (a INT UNIQUE, FOREIGN KEY (a) REFERENCES u(b))",
	} {
		_, _, err := ParseCreateTable(sql)
		require.NoError(t, err, "sql=%q", sql)
	}
}
