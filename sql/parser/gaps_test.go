package parser

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestParseGaps_OkMatrix drives a broad matrix of statement forms through
// Parse so the less-travelled parser branches are exercised.
func TestParseGaps_OkMatrix(t *testing.T) {
	for _, sql := range []string{
		// INSERT DEFAULT VALUES and upsert/returning tails.
		"INSERT INTO t DEFAULT VALUES",
		"INSERT INTO t DEFAULT VALUES ON CONFLICT DO NOTHING RETURNING *",
		"INSERT INTO t (a) VALUES (1) ON CONFLICT(a) DO UPDATE SET b = excluded.b",
		"INSERT INTO t VALUES (1) ON CONFLICT(a) DO UPDATE SET b = excluded.b WHERE t.a = excluded.a",
		"INSERT INTO t VALUES (1) ON CONFLICT DO NOTHING RETURNING a",

		// CREATE TABLE AS SELECT.
		"CREATE TABLE t AS SELECT 1 AS x",

		// Foreign keys: column-level actions, table-level constraints,
		// MATCH and deferrability tails.
		"CREATE TABLE t (a INT REFERENCES u(b) ON DELETE CASCADE ON UPDATE SET NULL)",
		"CREATE TABLE t (a INT, FOREIGN KEY (a) REFERENCES u(b) ON DELETE SET DEFAULT ON UPDATE CASCADE)",
		"CREATE TABLE t (a INT, FOREIGN KEY (a, b) REFERENCES u(x, y) MATCH FULL DEFERRABLE INITIALLY DEFERRED ON DELETE RESTRICT)",
		"CREATE TABLE t (a INT REFERENCES u(b) MATCH SIMPLE ON UPDATE NO ACTION DEFERRABLE)",

		// Column constraint forms.
		"CREATE TABLE t (a INT CHECK (a > 0), b INT DEFAULT 5, c INT GENERATED ALWAYS AS (a + 1) STORED, d TEXT COLLATE NOCASE, e INT PRIMARY KEY DESC AUTOINCREMENT, f INT NOT NULL ON CONFLICT IGNORE, g INT UNIQUE ON CONFLICT ROLLBACK)",
		"CREATE TABLE t (a INT PRIMARY KEY ON CONFLICT REPLACE, b INT NOT NULL, c INT DEFAULT (1 + 2), d INT AS (a + b) VIRTUAL)",

		// Table constraint forms with conflict clauses.
		"CREATE TABLE t (a INT, PRIMARY KEY (a DESC) ON CONFLICT REPLACE, UNIQUE (b, c) ON CONFLICT IGNORE, CHECK (a > 0), CONSTRAINT ck CHECK (b < 10))",

		// Index forms.
		"CREATE INDEX idx ON t (a COLLATE NOCASE DESC, lower(b), c ASC) WHERE a > 0",
		"CREATE INDEX IF NOT EXISTS main.idx ON t (a)",
		"CREATE UNIQUE INDEX idx ON t (a DESC) WHERE b IS NOT NULL",

		// Parenthesised joins and aliases.
		"SELECT * FROM t1, (t2 JOIN t3) AS j",
		"SELECT * FROM (t1 JOIN t2) AS j",
		"SELECT * FROM (t1 JOIN t2) j",
		"SELECT * FROM (t1 JOIN t2)",

		// PRAGMA with and without schema qualifier.
		"PRAGMA aux.table_info(t)",
		"PRAGMA table_info(t)",

		// CTEs: compounds and multiple definitions.
		"WITH c AS (SELECT 1 UNION SELECT 2) SELECT * FROM c",
		"WITH c AS (SELECT 1), d AS (SELECT 2) SELECT * FROM c, d",

		// Window functions: FILTER, OVER, named base, WINDOW clause, frames.
		"SELECT a, COUNT(*) FILTER (WHERE a > 0) OVER (PARTITION BY b) FROM t",
		"SELECT a, SUM(a) OVER (w1 ROWS BETWEEN 1 PRECEDING AND 2 FOLLOWING) FROM t WINDOW w1 AS (PARTITION BY b ORDER BY a)",
		"SELECT a, SUM(a) OVER (ORDER BY a ROWS 2 PRECEDING) FROM t",
		"SELECT a, SUM(a) OVER (w1) FROM t WINDOW w1 AS (RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)",
		"SELECT a, SUM(a) OVER (ORDER BY a RANGE UNBOUNDED PRECEDING) FROM t",
		"SELECT a, SUM(a) OVER (GROUPS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM t",
		"SELECT a, SUM(a) OVER (w1 ORDER BY a) FROM t WINDOW w1 AS (PARTITION BY b)",
		"SELECT a, SUM(a) OVER w1 FROM t WINDOW w1 AS (ORDER BY a)",
		"SELECT COUNT() FILTER (WHERE a > 0) FROM t",
		"SELECT COUNT() OVER () FROM t",
		"SELECT GROUP_CONCAT(b ORDER BY b) FROM t",
		"SELECT DISTINCT a FROM t",
		"SELECT ALL a FROM t",

		// NATURAL JOIN variants with explicit join types.
		"SELECT * FROM t1 NATURAL JOIN t2",
		"SELECT * FROM t1 NATURAL LEFT JOIN t2",
		"SELECT * FROM t1 NATURAL RIGHT JOIN t2",
		"SELECT * FROM t1 NATURAL FULL JOIN t2",
		"SELECT * FROM t1 NATURAL INNER JOIN t2",
		"SELECT * FROM t1 CROSS JOIN t2",
		"SELECT * FROM t1 RIGHT JOIN t2 ON t1.a = t2.a",
		"SELECT * FROM t1 FULL JOIN t2 ON t1.a = t2.a",
		"SELECT * FROM t1 LEFT JOIN t2 USING (a)",

		// NOT-prefixed operators and ESCAPE.
		"SELECT a FROM t WHERE a NOT LIKE 'x%' ESCAPE '!'",
		"SELECT a FROM t WHERE a NOT GLOB 'x*'",
		"SELECT a FROM t WHERE a NOT BETWEEN 1 AND 2",
		"SELECT a FROM t WHERE a NOT NULL",
		"SELECT a FROM t WHERE a NOT IN (1, 2)",
		"SELECT a FROM t WHERE a NOT IN t2",

		// Parameters, CASE, CAST, EXISTS, row values.
		"SELECT ?1, ?2, ?",
		"SELECT CASE WHEN a = 1 THEN 'x' ELSE 'y' END FROM t",
		"SELECT CASE a WHEN 1 THEN 'one' END FROM t",
		"SELECT CAST(a AS TEXT) FROM t",
		"SELECT EXISTS (SELECT 1 FROM t2) FROM t1",
		"SELECT (1, 2)",
		"SELECT a IS TRUE FROM t",
		"SELECT a IS NOT TRUE FROM t",
		"SELECT a IS FALSE FROM t",
		"SELECT a IS NOT FALSE FROM t",
		"SELECT a IS 1 FROM t",
		"SELECT a IS NOT 1 FROM t",
		"SELECT a IS NULL FROM t",
		"SELECT a IS NOT NULL FROM t",
		"SELECT a BETWEEN 1 AND 2 FROM t",
		"SELECT a GLOB 'x*' FROM t",
		"SELECT a MATCH 'x' FROM t",
		"SELECT a LIKE 'x%' ESCAPE '!' FROM t",
		"SELECT a || b FROM t",
		"SELECT a % b FROM t",
		"SELECT a << 2 FROM t",
		"SELECT a >> 2 FROM t",
		"SELECT a & b FROM t",
		"SELECT a | b FROM t",
		"SELECT a = b FROM t",
		"SELECT a <> b FROM t",
		"SELECT a != b FROM t",
		"SELECT a <= b FROM t",
		"SELECT a >= b FROM t",
		"SELECT a < b FROM t",
		"SELECT a > b FROM t",
		"SELECT NOT a FROM t",
		"SELECT +a FROM t",
		"SELECT -a FROM t",
		"SELECT ~a FROM t",
		"SELECT 1 IN (SELECT 1)",
		"SELECT 1 NOT IN (SELECT 1)",
		"SELECT (SELECT 1)",
		"SELECT * FROM (SELECT 1) AS x",

		// LIMIT / OFFSET variants.
		"SELECT 1 LIMIT 5 OFFSET 2",
		"SELECT 1 LIMIT -1",
		"SELECT 1 LIMIT ?1",

		// ATTACH / DETACH.
		"ATTACH DATABASE 'x.db' AS aux",
		"DETACH DATABASE aux",

		// Virtual tables.
		"CREATE VIRTUAL TABLE v USING fts5(content)",
		"CREATE VIRTUAL TABLE v USING rtree(id, minX, maxX)",

		// ALTER forms.
		"ALTER TABLE t RENAME COLUMN a TO b",
		"ALTER TABLE t RENAME TO t2",
		"ALTER TABLE t DROP COLUMN a",
		"ALTER TABLE t DROP CONSTRAINT ck",
		"ALTER TABLE t ADD CONSTRAINT ck CHECK (a > 0)",
		"ALTER TABLE t ADD COLUMN c INT DEFAULT 0",

		// Views and triggers.
		"CREATE VIEW v AS SELECT a FROM t",
		"CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO t2 VALUES (NEW.a); END",
		"CREATE TRIGGER tr BEFORE UPDATE OF a ON t BEGIN SELECT 1; END",

		// UPDATE/DELETE with FROM, RETURNING and compound ordering.
		"UPDATE t SET a = 1 FROM u WHERE t.b = u.b RETURNING a",
		"DELETE FROM t WHERE a = 1 RETURNING a",
		"SELECT a FROM t UNION SELECT a FROM t2 ORDER BY 1 DESC, a",
		"SELECT a FROM t ORDER BY a NULLS FIRST",
		"SELECT a FROM t ORDER BY a NULLS LAST",
		"SELECT a FROM t INTERSECT SELECT a FROM t2",
		"SELECT a FROM t EXCEPT SELECT a FROM t2",
		"SELECT a FROM t UNION ALL SELECT a FROM t2",
		"SELECT 1 UNION SELECT 2 UNION ALL SELECT 3",
		"SELECT a FROM t GROUP BY a HAVING COUNT(*) > 1",

		// Transactions, VACUUM, ANALYZE, REINDEX.
		"BEGIN",
		"BEGIN IMMEDIATE",
		"COMMIT",
		"ROLLBACK",
		"SAVEPOINT sp",
		"RELEASE sp",
		"RELEASE SAVEPOINT sp",
		"ROLLBACK TO sp",
		"ROLLBACK TO SAVEPOINT sp",
		"VACUUM",
		"VACUUM main",
		"ANALYZE",
		"ANALYZE t",
		"ANALYZE main.t",
		"REINDEX",
		"REINDEX idx",
	} {
		_, err := Parse(sql)
		require.NoError(t, err, "parse %q", sql)
	}
}

// TestParseGaps_ErrMatrix drives error-recovery and rejection paths.
func TestParseGaps_ErrMatrix(t *testing.T) {
	for _, sql := range []string{
		// WITH-prefixed INSERT ... SELECT rejects ON CONFLICT.
		"WITH c AS (SELECT 1) INSERT INTO t SELECT 1 ON CONFLICT(a) DO NOTHING",
		// Hex literal beyond uint64.
		"SELECT 0xFFFFFFFFFFFFFFFFFFFF",
		// LIMIT expression parse failure recovers with a -1 sentinel.
		"SELECT 1 LIMIT )",
	} {
		_, err := Parse(sql)
		require.Error(t, err, "parse %q", sql)
	}
}

// TestParseGaps_InsertSelectAndValues covers INSERT forms that route
// through the SELECT-body and multi-row VALUES pipelines.
func TestParseGaps_InsertSelectAndValues(t *testing.T) {
	for _, sql := range []string{
		"INSERT INTO t SELECT a, b FROM u",
		"INSERT INTO t (a, b) VALUES (1, 2), (3, 4)",
		"INSERT OR REPLACE INTO t (a) VALUES (1)",
		"INSERT OR IGNORE INTO t DEFAULT VALUES",
	} {
		_, err := Parse(sql)
		require.NoError(t, err, "parse %q", sql)
	}
}

// TestParseGaps_OkMatrix2 drives a second batch of valid statement forms
// that reach the less-travelled DDL / FROM / window / literal branches.
func TestParseGaps_OkMatrix2(t *testing.T) {
	for _, sql := range []string{
		// REPLACE shorthand and UPDATE conflict actions.
		"REPLACE INTO t (a) VALUES (1)",
		"UPDATE OR IGNORE t SET a = 1",
		"UPDATE OR REPLACE t SET a = 1",
		"UPDATE OR ROLLBACK t SET a = 1",

		// PRAGMA with signed value, VACUUM schema INTO, EXPLAIN.
		"PRAGMA cache_size = -2048",
		"PRAGMA aux.cache_size = 1024",
		"VACUUM main INTO 'x.db'",
		"EXPLAIN SELECT 1",
		"EXPLAIN QUERY PLAN SELECT a FROM t",

		// Parenthesised VALUES used as a FROM operand, all alias forms.
		"SELECT * FROM (VALUES (1, 2), (3, 4)) AS v",
		"SELECT * FROM (VALUES (1, 2), (3, 4)) v",
		"SELECT * FROM (VALUES (1, 2), (3, 4))",

		// WITH-prefixed UPDATE / DELETE and CTE column lists / recursion.
		"WITH c AS (SELECT 1) UPDATE t SET a = 1",
		"WITH c AS (SELECT 1) DELETE FROM t WHERE a = 1",
		"WITH c(x, y) AS (SELECT 1, 2) SELECT x FROM c",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 5) SELECT * FROM c",

		// Aggregate with arguments followed by FILTER then OVER.
		"SELECT SUM(a) FILTER (WHERE a > 0) OVER (PARTITION BY b) FROM t",
		"SELECT SUM(a) FILTER (WHERE a > 0) OVER w1 FROM t WINDOW w1 AS (PARTITION BY b)",

		// IS [NOT] DISTINCT FROM.
		"SELECT a FROM t WHERE a IS DISTINCT FROM b",
		"SELECT a FROM t WHERE a IS NOT DISTINCT FROM b",

		// Float, overflowing float, blob literals.
		"SELECT 1.5, 1.5e3, .5",
		"SELECT 1e999, 1e-999",
		"SELECT x'deadbeef'",

		// OFFSET without LIMIT.
		"SELECT 1 OFFSET 2",

		// Column refs with table / schema qualifiers.
		"SELECT t.* FROM t",
		"SELECT main.t.a FROM main.t",

		// Legacy IN table-name, table-valued functions, NOT INDEXED,
		// bare aliases.
		"SELECT a FROM t WHERE a IN t2",
		"SELECT * FROM f(1, 2)",
		"SELECT * FROM f()",
		"SELECT * FROM t NOT INDEXED",
		"SELECT a FROM t x",

		// OVER base-window-name with parenthesised modifications.
		"SELECT a, SUM(a) OVER w1 (ORDER BY a ROWS 1 PRECEDING) FROM t WINDOW w1 AS (PARTITION BY b)",

		// Table options WITHOUT ROWID / STRICT and typed lengths.
		"CREATE TABLE t (a INT, b INT, WITHOUT ROWID, STRICT)",
		"CREATE TABLE t (a INT(10), b VARCHAR(20))",

		// Column CONSTRAINT naming.
		"CREATE TABLE t (a INT CONSTRAINT c1 CHECK (a > 0))",

		// View column lists, INSTEAD OF triggers, WHEN clauses.
		"CREATE VIEW v (x, y) AS SELECT a, b FROM t",
		"CREATE TRIGGER tr INSTEAD OF INSERT ON v BEGIN SELECT 1; END",
		"CREATE TRIGGER tr AFTER INSERT ON t WHEN NEW.a > 0 BEGIN SELECT 1; END",
		"CREATE TRIGGER tr BEFORE UPDATE ON t FOR EACH ROW BEGIN SELECT 1; END",

		// DROP variants.
		"DROP TABLE t",
		"DROP TABLE IF EXISTS t",
		"DROP INDEX idx",
		"DROP INDEX IF EXISTS idx",
		"DROP VIEW v",
		"DROP TRIGGER tr",

		// Virtual table module options key=value.
		"CREATE VIRTUAL TABLE v USING fts5(content, tokenize='porter')",
		"CREATE VIRTUAL TABLE v USING rtree(id, minX, maxX)",

		// Huge decimal integers beyond uint64 clamp to float.
		"SELECT 18446744073709551616",
		"SELECT 99999999999999999999999999",

		// Parenthesised JOIN / subquery / VALUES as the right operand of
		// a JOIN (routing through parseFromItem).
		"SELECT * FROM t1 JOIN (t2 JOIN t3) AS j ON t1.a = j.a",
		"SELECT * FROM t1 JOIN (t2) ON t1.a = t2.a",
		"SELECT * FROM t1 JOIN (SELECT 1) AS s ON t1.a = s.a",
		"SELECT * FROM t1 JOIN (VALUES (1, 2)) AS v ON t1.a = v.a",

		// WINDOW frame EXCLUDE variants.
		"SELECT SUM(a) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND CURRENT ROW EXCLUDE CURRENT ROW) FROM t",
		"SELECT SUM(a) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND CURRENT ROW EXCLUDE GROUP) FROM t",
		"SELECT SUM(a) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND CURRENT ROW EXCLUDE TIES) FROM t",
		"SELECT SUM(a) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND CURRENT ROW EXCLUDE NO OTHERS) FROM t",

		// Simple CASE with ELSE, unary INT64_MIN fold, UNBOUNDED FOLLOWING,
		// typed length with comma.
		"SELECT CASE a WHEN 1 THEN 'one' ELSE 'other' END",
		"SELECT -9223372036854775808",
		"SELECT SUM(a) OVER (ORDER BY a ROWS UNBOUNDED FOLLOWING) FROM t",
		"CREATE TABLE t (a NUMERIC(10, 2))",
	} {
		_, err := Parse(sql)
		require.NoError(t, err, "parse %q", sql)
	}
}

// TestParseGaps_ErrMatrix2 drives error-recovery and rejection paths for
// branches that only fire on malformed input.
func TestParseGaps_ErrMatrix2(t *testing.T) {
	for _, sql := range []string{
		// CAST / EXISTS without parentheses.
		"SELECT CAST 'x'",
		"SELECT EXISTS SELECT 1",
		"SELECT EXISTS (SELECT 1",

		// IS DISTINCT requires the FROM keyword.
		"SELECT a FROM t WHERE a IS DISTINCT b",

		// FILTER clause shape errors in all three arglist forms.
		"SELECT COUNT() FILTER",
		"SELECT COUNT() FILTER (a > 0)",
		"SELECT COUNT() FILTER (WHERE )",
		"SELECT COUNT() FILTER (WHERE a > 0",
		"SELECT COUNT(*) FILTER (WHERE a > 0) OVER (",
		"SELECT SUM(a) FILTER (WHERE a > 0",
		"SELECT SUM(a) FILTER (WHERE a > 0) OVER (",
		"SELECT SUM(a) OVER 1",
		"SELECT SUM(a) OVER w1 (ORDER BY a",

		// CTE shape errors.
		"WITH c AS SELECT 1 SELECT * FROM c",
		"WITH c(1) AS (SELECT 1) SELECT * FROM c",
		"WITH c AS (SELECT 1",

		// VALUES-as-FROM shape errors.
		"SELECT * FROM (VALUES 1)",
		"SELECT * FROM (VALUES (1, 2)",

		// PRAGMA value / argument errors.
		"PRAGMA cache_size =",
		"PRAGMA table_info(t",
		"PRAGMA table_info()",

		// VACUUM INTO and EXPLAIN errors.
		"VACUUM INTO 5",
		"EXPLAIN QUERY SELECT 1",

		// REPLACE / UPDATE conflict action errors.
		"REPLACE t (a) VALUES (1)",
		"UPDATE OR X t SET a = 1",

		// Parameter and blob literal errors.
		"SELECT ?0",
		"SELECT x'zz'",
		"SELECT x'abc'",

		// IN legacy table errors and OVER clause errors.
		"SELECT a FROM t IN )",

		// CREATE TABLE constraint shape errors.
		"CREATE TABLE t (a COLLATE 5)",
		"CREATE TABLE t (a, FOREIGN KEY (a) REFERENCES)",
		"CREATE TABLE t (a, PRIMARY KEY (a)",
		"CREATE TABLE t (a, UNIQUE (a)",
		"CREATE TABLE t (a, CHECK (a > 0)",
		"CREATE TABLE t (a, CHECK a > 0)",
		"CREATE TABLE t (a, CONSTRAINT 5 CHECK (a > 0))",

		// DROP / VIEW / TRIGGER / VIRTUAL TABLE shape errors.
		"DROP TABLE",
		"CREATE VIEW v (x) AS",
		"CREATE TRIGGER tr INSTEAD INSERT ON v BEGIN SELECT 1; END",
		"CREATE VIRTUAL TABLE v USING",

		// Table-function argument errors.
		"SELECT * FROM f(1",

		// Index COLLATE error.
		"CREATE INDEX idx ON t (a COLLATE 5)",

		// WINDOW clause shape errors.
		"SELECT a FROM t WINDOW 1 AS (ORDER BY a)",
		"SELECT a FROM t WINDOW w1 ORDER BY a",
		"SELECT a FROM t WINDOW w1 AS ORDER BY a",
		"SELECT a FROM t WINDOW w1 AS (ORDER BY a",

		// CAST clause shape errors.
		"SELECT CAST(a AS)",
		"SELECT CAST(a 5)",
		"SELECT CAST(a AS TEXT",

		// CASE missing ELSE expression / END.
		"SELECT CASE WHEN a = 1 THEN 'x' ELSE END",
		"SELECT CASE WHEN a = 1 THEN 'x' ELSE 'y'",

		// Generated-column AS shorthand and RETURNING shape errors.
		"CREATE TABLE t (a AS 1)",
		"CREATE TABLE t (a AS (1)",
		"INSERT INTO t VALUES (1) RETURNING",

		// USING-list shape errors.
		"SELECT * FROM t1 JOIN t2 USING",
		"SELECT * FROM t1 JOIN t2 USING (1)",

		// FK tail and table-constraint shape errors.
		"CREATE TABLE t (a, FOREIGN KEY (a) REFERENCES u(b) NOT)",
		"CREATE TABLE t (a, PRIMARY a)",
		"CREATE TABLE t (a, UNIQUE a)",
		"CREATE TABLE t (a, FOREIGN (a) REFERENCES u(b))",
		"CREATE TABLE t (a, FOREIGN KEY a REFERENCES u(b))",

		// Star-arglist FILTER shape errors.
		"SELECT COUNT(*) FILTER",
		"SELECT COUNT(*) FILTER (a > 0)",
		"SELECT COUNT(*) FILTER (WHERE a > 0",

		// Simple CASE shape errors.
		"SELECT CASE a WHEN 1 THEN 'one'",
		"SELECT CASE a WHEN 1 END",
		"SELECT CASE a WHEN",
		"SELECT CASE a WHEN 1 THEN",

		// BETWEEN / NOT BETWEEN shape errors.
		"SELECT a BETWEEN 1 FROM t",
		"SELECT a BETWEEN 1 AND ) FROM t",
		"SELECT a NOT BETWEEN 1 FROM t",
		"SELECT a NOT BETWEEN 1 AND ) FROM t",

		// Unary minus hex-too-big error.
		"SELECT -0x8000000000000000",

		// Window frame shape errors.
		"SELECT SUM(a) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING) FROM t",
		"SELECT SUM(a) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND) FROM t",
		"SELECT SUM(a) OVER (ORDER BY a ROWS UNBOUNDED) FROM t",

		// Table-constraint parse errors.
		"CREATE TABLE t (a, PRIMARY KEY a)",
		"CREATE TABLE t (a, UNIQUE (a) ON CONFLICT X)",
		"CREATE TABLE t (a, FOREIGN KEY (a REFERENCES u(b))",
		"CREATE TABLE t (a, CHECK (a > 0) ON CONFLICT X)",
		"CREATE TABLE t (a, CHECK (a > 0)",

		// Column-constraint parse errors.
		"CREATE TABLE t (a CHECK 5)",
		"CREATE TABLE t (a GENERATED 5)",
		"CREATE TABLE t (a GENERATED ALWAYS AS (a + 1)",
		"CREATE TABLE t (a REFERENCES u(1))",

		// CREATE TABLE AS and ALTER TABLE shape errors.
		"CREATE TABLE t AS",
		"ALTER TABLE t RENAME COLUMN 5 TO b",
		"ALTER TABLE t RENAME 5",
		"ALTER TABLE t DROP CONSTRAINT 5",
		"ALTER TABLE t DROP 5",
		"ALTER TABLE t ADD CONSTRAINT 5 CHECK (a > 0)",
		"ALTER TABLE t ADD CONSTRAINT ck UNIQUE (a)",
		"ALTER TABLE t ADD CONSTRAINT ck CHECK",
	} {
		_, err := Parse(sql)
		require.Error(t, err, "parse %q", sql)
	}
}
