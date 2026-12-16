package parser

import (
	"math"
	"testing"

	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/lexer"
	"github.com/stretchr/testify/require"
)

func TestParser_ReviewEdgePaths(t *testing.T) {
	// Valid review paths.
	valid := []string{
		"ANALYZE main.t",
		"REINDEX main.idx",
		"CREATE TABLE t(a INT DEFAULT -9223372036854775808, b INT DEFAULT +5)",
		"CREATE TABLE t2(a INT CHECK (1);)",
		"CREATE VIRTUAL TABLE vt USING fts5(a, 'bare string', tokenize='porter''s', @)",
		"SELECT a NOT MATCH 'hello' FROM t",
		"SELECT CAST(1 AS VARCHAR(10))",
	}
	for _, sql := range valid {
		st, err := Parse(sql)
		if sql == "CREATE TABLE t2(a INT CHECK (1);)" {
			// Semicolon stops skipColumnConstraints at depth 0, leaving missing ')'.
			require.Error(t, err, sql)
			continue
		}
		require.NoError(t, err, sql)
		require.NotNil(t, st)
	}

	// Verify DEFAULT -9223372036854775808 parsed as MinInt64 literal.
	sts, err := Parse("CREATE TABLE t(a INT DEFAULT -9223372036854775808)")
	require.NoError(t, err)
	ct := sts[0].(*ast.CreateTableStmt)
	lit, ok := ct.Cols[0].Default.(*ast.Literal)
	require.True(t, ok)
	require.Equal(t, int64(math.MinInt64), lit.Int)

	// Semicolon inside nested parens in parseColumnConstraints (depth > 0) consumed safely.
	_, err = Parse("CREATE TABLE t3(a INT NOT NULL (1;))")
	require.NoError(t, err)

	// Error paths in parser.go and dml_ddl.go.
	invalid := []string{
		"REINDEX main.(1)",
		"ANALYZE main.(1)",
		"SELECT * FROM a, )",
		"SELECT * FROM a JOIN )",
		"SELECT a NOT AND b FROM t",
		"SELECT a NOT MATCH ) FROM t",
		"SELECT +)",
		"SELECT CAST(1 AS VARCHAR(10",
		"CREATE TABLE t(a INT DEFAULT ())",
		"CREATE TABLE t(a INT DEFAULT (1 x))",
		"CREATE TABLE t(a INT DEFAULT -)",
		"CREATE TABLE t(a INT DEFAULT -0x8000000000000000)",
		"CREATE TABLE t(a INT DEFAULT +)",
		"CREATE TABLE t(a INT REFERENCES p(id) NOT DEFERRABLE INITIALLY BOGUS)",
		"CREATE TABLE t(a INT REFERENCES p(id) DEFERRABLE INITIALLY BOGUS)",
		"ALTER TABLE t RENAME TO 123",
		"ALTER TABLE t RENAME COLUMN a b",
		"ALTER TABLE t RENAME COLUMN a TO 123",
		"CREATE VIRTUAL TABLE vt USING fts5(a, b",
	}
	for _, sql := range invalid {
		_, err := Parse(sql)
		require.Error(t, err, sql)
	}

	// Direct pushBack / consume round-trip.
	p := &Parser{l: lexer.New("1")}
	p.pushBack(lexer.Token{Kind: lexer.TokInteger, Value: "99"})
	require.Equal(t, "99", p.consume().Value)
	require.Equal(t, "1", p.consume().Value)
}
