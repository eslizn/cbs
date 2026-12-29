// Package benchshared provides shared benchmark helpers for cross-driver
// SQLite performance comparison. Each driver-specific test file imports
// this package and registers its own benchmark functions.
package benchshared

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// OpenFn is the driver-specific opener set by each build-tagged file.
type OpenFn func(dsn string) (*sql.DB, error)

const SeedRows = 5000

func PrepareBenchDB(b *testing.B, open OpenFn, dsn string, schema string) *sql.DB {
	b.Helper()
	db, err := open(dsn)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		b.Fatal(err)
	}
	return db
}

func TempFileDSN(b *testing.B) string {
	b.Helper()
	return filepath.Join(b.TempDir(), "bench.db")
}

func CBSFSDSN(b *testing.B) string {
	b.Helper()
	return "s3:///" + b.TempDir() + "?mode=rwc&db=app.db"
}

func BenchmarkInsertSingle(b *testing.B, open OpenFn, dsn string) {
	db := PrepareBenchDB(b, open, dsn,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c REAL)")
	defer db.Close()

	ctx := context.Background()
	stmt, err := db.PrepareContext(ctx,
		"INSERT INTO t(id, a, b, c) VALUES (?, ?, ?, ?)")
	if err != nil {
		b.Fatal(err)
	}
	defer stmt.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := int64(i + 1)
		if _, err := stmt.ExecContext(ctx, id, id%1000, fmt.Sprintf("row_%d", id), float64(id)*0.5); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInsertSingleFile(b *testing.B, open OpenFn) {
	BenchmarkInsertSingle(b, open, TempFileDSN(b))
}

func BenchmarkInsertBatch(b *testing.B, open OpenFn, dsn string) {
	db := PrepareBenchDB(b, open, dsn,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c REAL)")
	defer db.Close()

	ctx := context.Background()
	const batchSize = 100

	b.ResetTimer()
	base := 0
	for i := 0; i < b.N; i++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			b.Fatal(err)
		}
		stmt, err := tx.PrepareContext(ctx,
			"INSERT INTO t(id, a, b, c) VALUES (?, ?, ?, ?)")
		if err != nil {
			tx.Rollback()
			b.Fatal(err)
		}
		for j := 0; j < batchSize; j++ {
			base++
			if _, err := stmt.ExecContext(ctx, int64(base), base%1000, fmt.Sprintf("row_%d", base), float64(base)*0.5); err != nil {
				stmt.Close()
				tx.Rollback()
				b.Fatal(err)
			}
		}
		stmt.Close()
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInsertBatchFile(b *testing.B, open OpenFn) {
	BenchmarkInsertBatch(b, open, TempFileDSN(b))
}

func BenchmarkSelectFullScan(b *testing.B, open OpenFn, dsn string) {
	db := PrepareBenchDB(b, open, dsn,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c REAL)")
	defer db.Close()

	ctx := context.Background()
	SeedTable(b, db, SeedRows)

	var cnt int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&cnt); err != nil {
		b.Fatal(err)
	}
	if cnt != SeedRows {
		b.Fatalf("seed count = %d, want %d", cnt, SeedRows)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := db.QueryContext(ctx, "SELECT id, a, b, c FROM t")
		if err != nil {
			b.Fatal(err)
		}
		n := 0
		for rows.Next() {
			var id, a int64
			var bv string
			var c float64
			if err := rows.Scan(&id, &a, &bv, &c); err != nil {
				rows.Close()
				b.Fatal(err)
			}
			n++
		}
		rows.Close()
		if n != SeedRows {
			b.Fatalf("scan: got %d rows, want %d", n, SeedRows)
		}
	}
}

func BenchmarkSelectFullScanFile(b *testing.B, open OpenFn) {
	BenchmarkSelectFullScan(b, open, TempFileDSN(b))
}

func BenchmarkSelectIndexed(b *testing.B, open OpenFn, dsn string) {
	db := PrepareBenchDB(b, open, dsn,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c REAL)")
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "CREATE INDEX idx_a ON t(a)"); err != nil {
		b.Fatal(err)
	}
	SeedTable(b, db, SeedRows)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := i % 1000
		rows, err := db.QueryContext(ctx, "SELECT id, a, b, c FROM t WHERE a = ?", key)
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
			var id, a int64
			var bv string
			var c float64
			if err := rows.Scan(&id, &a, &bv, &c); err != nil {
				rows.Close()
				b.Fatal(err)
			}
		}
		rows.Close()
	}
}

func BenchmarkSelectIndexedFile(b *testing.B, open OpenFn) {
	BenchmarkSelectIndexed(b, open, TempFileDSN(b))
}

func BenchmarkSelectJoin(b *testing.B, open OpenFn, dsn string) {
	db := PrepareBenchDB(b, open, dsn,
		"CREATE TABLE t1(id INTEGER PRIMARY KEY, a INTEGER, b TEXT)")
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "CREATE TABLE t2(id INTEGER PRIMARY KEY, a INTEGER, b TEXT)"); err != nil {
		b.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "CREATE INDEX idx_t2a ON t2(a)"); err != nil {
		b.Fatal(err)
	}

	joinRows := SeedRows
	if joinRows > 1000 {
		joinRows = 1000
	}
	SeedJoinTables(b, db, joinRows)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var count int64
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM t1 JOIN t2 ON t1.a = t2.a WHERE t1.id < ?",
			joinRows/2).Scan(&count); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSelectJoinFile(b *testing.B, open OpenFn) {
	BenchmarkSelectJoin(b, open, TempFileDSN(b))
}

func SeedTable(b *testing.B, db *sql.DB, n int) {
	b.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx,
		"INSERT INTO t(id, a, b, c) VALUES (?, ?, ?, ?)")
	if err != nil {
		b.Fatal(err)
	}
	defer stmt.Close()
	for i := 0; i < n; i++ {
		id := int64(i + 1)
		if _, err := stmt.ExecContext(ctx, id, id%1000, fmt.Sprintf("row_%d", id), float64(id)*0.5); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
}

func SeedJoinTables(b *testing.B, db *sql.DB, n int) {
	b.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	s1, _ := tx.PrepareContext(ctx, "INSERT INTO t1(id, a, b) VALUES (?, ?, ?)")
	defer s1.Close()
	s2, _ := tx.PrepareContext(ctx, "INSERT INTO t2(id, a, b) VALUES (?, ?, ?)")
	defer s2.Close()
	for i := 0; i < n; i++ {
		id := int64(i + 1)
		s1.ExecContext(ctx, id, i, fmt.Sprintf("r%d", i))
		s2.ExecContext(ctx, id, i, fmt.Sprintf("r%d", i*10))
	}
	tx.Commit()
}

func init() {
	d, err := os.MkdirTemp("", "benchshared-test-*")
	if err == nil {
		os.RemoveAll(d)
	}
}
