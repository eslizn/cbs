package driver_test

// Gap-closing battery tests (task 52) part 12: JOIN shapes and scope
// checks, window functions with FILTER/OVER/WINDOW, compound ORDER BY,
// CTEs and correlated subqueries, views with expression columns, GROUP
// BY/HAVING expression forms and LIMIT variants.

import (
	"testing"
)

func TestBattery12_JoinForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t1(a INTEGER, b TEXT)",
		"CREATE TABLE t2(a INTEGER, b TEXT)",
		"CREATE TABLE t3(e INTEGER, f TEXT)",
		"INSERT INTO t1 VALUES (1, 'x'), (2, 'y'), (3, 'z')",
		"INSERT INTO t2 VALUES (2, 'p'), (3, 'q'), (4, 'r')",
		"INSERT INTO t3 VALUES (3, 'm'), (4, 'n'), (5, 'o')",
	)
	batteryDrain(t, db,
		"SELECT * FROM t1 JOIN t2 ON t1.a = t2.a",
		"SELECT * FROM t1 JOIN t2 USING (a)",
		"SELECT * FROM t1 NATURAL JOIN t2",
		"SELECT * FROM t1 LEFT JOIN t2 ON t1.a = t2.a",
		"SELECT * FROM t1 RIGHT JOIN t2 ON t1.a = t2.a",
		"SELECT * FROM t1 FULL JOIN t2 ON t1.a = t2.a",
		"SELECT * FROM t1 CROSS JOIN t2",
		"SELECT * FROM (t1 JOIN t2 ON t1.a = t2.a) JOIN t3 ON t2.a = t3.e",
		"SELECT x.a FROM t1 AS x JOIN t2 AS y ON x.a = y.a",
		"SELECT * FROM t1 JOIN t2 ON t1.b LIKE 'x%'",
		"SELECT * FROM t1 JOIN t2 ON t1.a = t2.a COLLATE BINARY",
		"SELECT * FROM t1 JOIN t2 ON CASE WHEN t1.a = 1 THEN t2.a ELSE 0 END = 0",
		"SELECT * FROM t1 JOIN t2 ON t1.a IS DISTINCT FROM t2.a",
		"SELECT * FROM t1 JOIN t2 ON NOT (t1.a = 1)",
	)
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON t1.a = t3.e", "unknown table qualifier t3")
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON e = 1", "column not found")
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON t3.e = 1, t3", "column not found")
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON t3.e BETWEEN 1 AND 2, t3", "column not found")
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON t3.e IN (1, 2), t3", "column not found")
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON t3.e LIKE 'x%', t3", "column not found")
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON t3.e IS NULL, t3", "column not found")
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON t3.e IS DISTINCT FROM 1, t3", "column not found")
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON CASE WHEN t3.e = 1 THEN 1 ELSE 0 END = 1, t3", "column not found")
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON (t3.e, 1) = (1, 1), t3", "column not found")
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON t3.e COLLATE BINARY = 1, t3", "column not found")
	batteryErr(t, db, "SELECT * FROM t1 JOIN t2 ON NOT (t3.e = 1), t3", "column not found")
}

func TestBattery12_WindowForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE logs(id INTEGER PRIMARY KEY, ts TEXT, val INTEGER)",
		"INSERT INTO logs VALUES (1, '2024-01-01', 10), (2, '2024-01-02', 20), (3, '2024-01-03', 30)",
	)
	batteryDrain(t, db,
		"SELECT COUNT(*) FILTER (WHERE id > 1) OVER () FROM logs",
		"SELECT SUM(val) FILTER (WHERE id = 1) OVER (ORDER BY id) FROM logs",
		"SELECT id, ROW_NUMBER() OVER (PARTITION BY val ORDER BY id) FROM logs",
		"SELECT id, SUM(val) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM logs",
		"SELECT id, SUM(val) OVER (ORDER BY id RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM logs",
		"SELECT id, SUM(val) OVER (ORDER BY id ROWS UNBOUNDED PRECEDING) FROM logs",
		"SELECT id, SUM(val) OVER (ORDER BY id ROWS CURRENT ROW) FROM logs",
		"SELECT id, SUM(val) OVER (ORDER BY id ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING) FROM logs",
		"SELECT id, SUM(val) OVER w FROM logs WINDOW w AS (ORDER BY id)",
		"SELECT id, val, LAG(val) OVER (ORDER BY id) FROM logs",
		"SELECT id, val, LEAD(val, 2, -1) OVER (ORDER BY id) FROM logs",
		"SELECT id, val, FIRST_VALUE(val) OVER (ORDER BY id) FROM logs",
		"SELECT id, val, LAST_VALUE(val) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM logs",
		"SELECT id, val, NTILE(3) OVER (ORDER BY id) FROM logs",
		"SELECT id, val, RANK() OVER (ORDER BY val DESC) FROM logs",
		"SELECT id, val, DENSE_RANK() OVER (ORDER BY val) FROM logs",
		"SELECT id, val, PERCENT_RANK() OVER (ORDER BY val) FROM logs",
		"SELECT id, val, CUME_DIST() OVER (ORDER BY val) FROM logs",
		"SELECT max(val) FILTER (WHERE id < 4) OVER (PARTITION BY id % 2 ORDER BY id) FROM logs",
	)
}

func TestBattery12_CompoundOrder(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t1(a INTEGER, b TEXT)",
		"CREATE TABLE t2(a INTEGER, b TEXT)",
		"INSERT INTO t1 VALUES (1, 'x'), (2, 'y'), (3, 'z')",
		"INSERT INTO t2 VALUES (2, 'p'), (3, 'q'), (4, 'r')",
	)
	batteryDrain(t, db,
		"SELECT 1 UNION SELECT 2 ORDER BY 1",
		"SELECT 1 AS x UNION SELECT 2 ORDER BY x",
		"SELECT a FROM t1 UNION SELECT a FROM t2 ORDER BY 1",
		"SELECT a AS aa FROM t1 UNION SELECT a AS bb FROM t2 ORDER BY aa",
		"SELECT a FROM t1 UNION SELECT a FROM t2 ORDER BY a DESC LIMIT 2",
		"SELECT a FROM t1 UNION ALL SELECT a FROM t2",
		"SELECT a FROM t1 INTERSECT SELECT a FROM t2",
		"SELECT a FROM t1 EXCEPT SELECT a FROM t2",
		"SELECT a FROM t1 UNION SELECT a FROM t2 UNION SELECT a FROM t1",
	)
	batteryQErr(t, db, "SELECT 1 UNION SELECT 2 ORDER BY 5", "ORDER BY term")
	batteryQErr(t, db, "SELECT 1 UNION SELECT 2 ORDER BY nope", "ORDER BY term")
	batteryQErr(t, db, "SELECT 1 UNION SELECT 2 ORDER BY 1+1", "ORDER BY term")
}

func TestBattery12_CteAndCorrelated(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t1(a INTEGER, b TEXT, q INTEGER)",
		"CREATE TABLE t2(a INTEGER, b TEXT, q INTEGER)",
		"CREATE TABLE t3(e INTEGER, f TEXT)",
		"INSERT INTO t1 VALUES (1, 'x', 10), (2, 'y', 20), (3, 'z', 30)",
		"INSERT INTO t2 VALUES (2, 'p', 100), (3, 'q', 200), (4, 'r', 300)",
		"INSERT INTO t3 VALUES (3, 'm'), (4, 'n'), (5, 'o')",
	)
	batteryDrain(t, db,
		"WITH c1 AS (SELECT 1 AS v) SELECT v FROM c1",
		"WITH c1(a, b) AS (SELECT 1, 2) SELECT a FROM c1",
		"WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM cnt WHERE x < 5) SELECT x FROM cnt",
		"WITH x1 AS (SELECT 1 AS n), x2 AS (SELECT n + 1 AS n FROM x1) SELECT n FROM x2",
		"SELECT a, (SELECT max(a) FROM t2 WHERE t2.a = t1.a) FROM t1",
		"SELECT a FROM t1 WHERE EXISTS (SELECT 1 FROM t2 WHERE t2.a = t1.a)",
		"SELECT a FROM t1 WHERE a IN (SELECT a FROM t2)",
		"SELECT a FROM t1 WHERE (SELECT count(*) FROM t2) > 0",
		"SELECT a FROM t1 t1o WHERE a IN (SELECT a FROM t2 WHERE t2.a = t1o.a)",
		"SELECT (SELECT t2.rowid FROM t2 WHERE t2.rowid = t1.a) FROM t1",
		"SELECT (SELECT rowid FROM t2 WHERE rowid = t1.a) FROM t1",
		"SELECT (SELECT a FROM t2 WHERE t2.a = t1.a) FROM t1, t2",
		"SELECT (SELECT t1.a FROM t2 WHERE t2.a = 1) FROM t1",
	)
	batteryErr(t, db, "WITH c1 AS (SELECT 1), c1 AS (SELECT 2) SELECT 1", "duplicate WITH table name")
	batteryErr(t, db, "WITH RECURSIVE cnt AS (SELECT 1 UNION ALL SELECT x FROM cnt) SELECT 1", "analyzing recursive CTE")
	batteryQErr(t, db, "SELECT (SELECT q FROM t3) FROM t1, t2", "ambiguous")
}

func TestBattery12_ViewsExprText(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t1(a INTEGER, b TEXT)",
		"INSERT INTO t1 VALUES (1, 'x'), (2, 'y'), (3, 'z')",
		"CREATE VIEW v1 AS SELECT a, a + 1 AS b2, upper(b) AS u FROM t1",
		"CREATE VIEW v2 AS SELECT b || '!' AS s FROM t1",
		"CREATE VIEW v3 AS SELECT CASE WHEN a > 1 THEN 'big' ELSE 'small' END AS sz FROM t1",
		"CREATE VIEW v4 AS SELECT CAST(a AS TEXT) AS at FROM t1",
		"CREATE VIEW v5 AS SELECT a, b FROM t1 WHERE a BETWEEN 1 AND 3",
		"CREATE VIEW v6 AS SELECT a FROM t1 GROUP BY a HAVING count(*) > 0",
	)
	batteryDrain(t, db,
		"SELECT * FROM v1",
		"SELECT * FROM v2",
		"SELECT * FROM v3",
		"SELECT * FROM v4",
		"SELECT * FROM v5",
		"SELECT * FROM v6",
	)
	batteryOK(t, db,
		"DROP VIEW v1",
		"DROP VIEW IF EXISTS missing",
	)
}

func TestBattery12_GroupByHaving(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t1(a INTEGER, b TEXT)",
		"INSERT INTO t1 VALUES (1, 'x'), (2, 'y'), (3, 'z'), (4, 'x')",
	)
	batteryDrain(t, db,
		"SELECT a + 1, COUNT(*) FROM t1 GROUP BY a + 1",
		"SELECT a % 2, COUNT(*) FROM t1 GROUP BY a % 2",
		"SELECT a BETWEEN 1 AND 3, COUNT(*) FROM t1 GROUP BY a BETWEEN 1 AND 3",
		"SELECT a IN (1, 2), COUNT(*) FROM t1 GROUP BY a IN (1, 2)",
		"SELECT b LIKE 'x%', COUNT(*) FROM t1 GROUP BY b LIKE 'x%'",
		"SELECT a IS NULL, COUNT(*) FROM t1 GROUP BY a IS NULL",
		"SELECT a IS DISTINCT FROM 1, COUNT(*) FROM t1 GROUP BY a IS DISTINCT FROM 1",
		"SELECT CASE WHEN a > 1 THEN 1 ELSE 0 END, COUNT(*) FROM t1 GROUP BY CASE WHEN a > 1 THEN 1 ELSE 0 END",
		"SELECT a COLLATE BINARY, COUNT(*) FROM t1 GROUP BY a COLLATE BINARY",
		"SELECT upper(b), COUNT(*) FROM t1 GROUP BY upper(b)",
		"SELECT (a), COUNT(*) FROM t1 GROUP BY (a)",
		"SELECT -a, COUNT(*) FROM t1 GROUP BY -a",
		"SELECT a FROM t1 GROUP BY a ORDER BY a DESC",
		"SELECT count(*) FROM t1 GROUP BY b HAVING length(b) > 1",
		"SELECT b, COUNT(*) FROM t1 GROUP BY b HAVING count(*) > 1",
		"SELECT a, COUNT(*) FROM t1 GROUP BY a HAVING a > 1",
	)
}

func TestBattery12_LimitForms(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE t1(a INTEGER)",
		"INSERT INTO t1 VALUES (1), (2), (3), (4), (5)",
	)
	batteryDrain(t, db,
		"SELECT 1 LIMIT -1",
		"SELECT 1 LIMIT 5 OFFSET 2",
		"SELECT 1 LIMIT 1 + 1",
		"SELECT 1 LIMIT (SELECT 2)",
		"SELECT 1 LIMIT 0",
		"SELECT * FROM t1 LIMIT 2 OFFSET 2",
		"SELECT * FROM t1 LIMIT 3 OFFSET 1",
		"SELECT * FROM t1 ORDER BY a LIMIT 2",
		"SELECT * FROM t1 LIMIT 2",
	)
}
