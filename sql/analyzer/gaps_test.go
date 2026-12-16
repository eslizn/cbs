package analyzer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/parser"
)

func gapsCatalog() *Catalog {
	cat := NewCatalog()
	cat.AddTable(&Table{
		Name: "t1",
		Columns: []Column{
			{Name: "a", Affinity: AffinityInteger},
			{Name: "b", Affinity: AffinityText},
			{Name: "q", Affinity: AffinityInteger},
		},
	})
	cat.AddTable(&Table{
		Name: "t2",
		Columns: []Column{
			{Name: "a", Affinity: AffinityInteger},
			{Name: "b", Affinity: AffinityText},
			{Name: "q", Affinity: AffinityInteger},
		},
	})
	cat.AddTable(&Table{
		Name: "t3",
		Columns: []Column{
			{Name: "z", Affinity: AffinityInteger},
		},
	})
	return cat
}

func analyzeSelect(t *testing.T, sql string) (*Analyzed, error) {
	t.Helper()
	stmts, err := parser.Parse(sql)
	require.NoError(t, err, "parse %q", sql)
	switch s := stmts[0].(type) {
	case *ast.SelectStmt:
		return Analyze(s, gapsCatalog())
	case *ast.UnionStmt:
		return AnalyzeQuery(s, gapsCatalog())
	}
	t.Fatalf("unexpected statement type %T", stmts[0])
	return nil, nil
}

// TestAnalyzeGaps_JoinScopeFuncCall covers checkJoinOnScope's FuncCall
// recursion: a function argument referencing a table outside the join pair.
func TestAnalyzeGaps_JoinScopeFuncCall(t *testing.T) {
	for _, sql := range []string{
		"SELECT * FROM t1 JOIN t2 ON length(t3.z) > 1, t3",
		"SELECT * FROM t1 JOIN t2 ON abs(t3.z) = 1, t3",
		"SELECT * FROM t1 JOIN t2 ON upper(t3.z) = 'X', t3",
	} {
		_, err := analyzeSelect(t, sql)
		require.ErrorIs(t, err, ErrColumnNotFound, "sql=%q", sql)
	}
}

// TestAnalyzeGaps_WalkNonAggDeep drives walkNonAgg's expression recursion
// for shapes whose whole subtree does not match a GROUP BY key.
func TestAnalyzeGaps_WalkNonAggDeep(t *testing.T) {
	for _, sql := range []string{
		"SELECT (a BETWEEN 1 AND 2) + 1, COUNT(*) FROM t1 GROUP BY a",
		"SELECT a LIKE 'x%' OR b LIKE 'y%', COUNT(*) FROM t1 GROUP BY a",
		"SELECT (a IS NULL), COUNT(*) FROM t1 GROUP BY a",
		"SELECT a IN (1,2) AND b = 1, COUNT(*) FROM t1 GROUP BY a",
		"SELECT NOT (a = 1), COUNT(*) FROM t1 GROUP BY a",
		"SELECT (a + 1) + 1, COUNT(*) FROM t1 GROUP BY a",
	} {
		_, err := analyzeSelect(t, sql)
		require.NoError(t, err, "sql=%q", sql)
	}
}

// TestAnalyzeGaps_OuterRowidAndAmbiguous covers resolveOuterColumn hidden
// rowid resolution and the ambiguous-outer error.
func TestAnalyzeGaps_OuterRowidAndAmbiguous(t *testing.T) {
	_, err := analyzeSelect(t, "SELECT (SELECT rowid FROM t2 WHERE rowid = t1.rowid) FROM t1")
	require.NoError(t, err)
	// (Subquery bodies are analyzed by the driver, so the ambiguous-outer
	// error is covered in driver battery tests instead.)
}

// TestAnalyzeGaps_WithCircularAndSelfRef covers processWithClause's
// self-referencing compound CTE detection and the circular-reference error.
func TestAnalyzeGaps_WithCircularAndSelfRef(t *testing.T) {
	_, err := analyzeSelect(t, "WITH c AS (SELECT 1 UNION ALL SELECT 2 FROM c) SELECT * FROM c")
	require.NoError(t, err, "self-referencing compound CTE is treated as recursive")

	_, err = analyzeSelect(t, "WITH RECURSIVE cnt(x) AS (SELECT x FROM cnt) SELECT x FROM cnt")
	require.Error(t, err)
}

// TestAnalyzeGaps_WindowBaseSpec covers resolveWindowSpec's base-window
// merge and the unknown-window error.
func TestAnalyzeGaps_WindowBaseSpec(t *testing.T) {
	_, err := analyzeSelect(t,
		"SELECT a, SUM(a) OVER (w1 ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM t1 WINDOW w1 AS (ORDER BY a)")
	require.NoError(t, err)
	_, err = analyzeSelect(t,
		"SELECT a, SUM(a) OVER (w1 PARTITION BY b) FROM t1 WINDOW w1 AS (ORDER BY a)")
	require.NoError(t, err)
	_, err = analyzeSelect(t, "SELECT a, SUM(a) OVER nosuch FROM t1")
	require.Error(t, err)
}

// TestAnalyzeGaps_CompoundArity covers the compound member arity check.
func TestAnalyzeGaps_CompoundArity(t *testing.T) {
	_, err := analyzeSelect(t, "SELECT 1 UNION SELECT 2, 3")
	require.Error(t, err)
}

// TestAnalyzeGaps_SchemaQualifiedTable covers catalog lookups through the
// main schema qualifier and the attached-db path.
func TestAnalyzeGaps_SchemaQualifiedTable(t *testing.T) {
	_, err := analyzeSelect(t, "SELECT a FROM main.t1")
	require.NoError(t, err)

	// Unknown schema qualifier must error with no such table (matching SQLite).
	_, err = analyzeSelect(t, "SELECT a FROM nosuch.t1")
	require.ErrorIs(t, err, ErrTableNotFound)
}
