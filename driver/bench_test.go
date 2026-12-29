package driver_test

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"

	_ "github.com/eslizn/cbs"
)

// BenchmarkInsert_FsContainer_Single measures end-to-end INSERT throughput
// against an fs-backed CBS container with a single writer. Each iteration
// is one INSERT through database/sql, including manifest PutIfMatch +
// block PUT to the (local) backend.
//
// Tip: `go test -bench=BenchmarkInsert -benchtime=200x` to pin the
// iteration count for stable comparisons across runs.
func BenchmarkInsert_FsContainer_Single(b *testing.B) {
	dir := b.TempDir()
	dsn := cbsDSN(dir, "rwc", "app.db")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		b.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "CREATE TABLE t(a INTEGER, b TEXT)"); err != nil {
		b.Fatal(err)
	}
	stmt, err := db.PrepareContext(ctx, "INSERT INTO t VALUES (?, ?)")
	if err != nil {
		b.Fatal(err)
	}
	defer stmt.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := stmt.ExecContext(ctx, int64(i), "row"); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "inserts/sec")
}

// BenchmarkSelect_FsContainer_FullScan measures full-table scan latency
// with a warm cache: build N rows once, then loop SELECT.
func BenchmarkSelect_FsContainer_FullScan(b *testing.B) {
	dir := b.TempDir()
	dsn := cbsDSN(dir, "rwc", "app.db")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		b.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "CREATE TABLE t(a INTEGER, b TEXT)"); err != nil {
		b.Fatal(err)
	}
	stmt, _ := db.PrepareContext(ctx, "INSERT INTO t VALUES (?, ?)")
	const seed = 200
	for i := 0; i < seed; i++ {
		_, err := stmt.ExecContext(ctx, int64(i), fmt.Sprintf("row_%d", i))
		if err != nil {
			b.Fatal(err)
		}
	}
	stmt.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := db.QueryContext(ctx, "SELECT a, b FROM t")
		if err != nil {
			b.Fatal(err)
		}
		count := 0
		for rows.Next() {
			var a int64
			var s string
			_ = rows.Scan(&a, &s)
			count++
		}
		rows.Close()
		if count != seed {
			b.Fatalf("scan got %d rows, want %d", count, seed)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(b.N*seed)/b.Elapsed().Seconds(), "rows/sec")
}

// BenchmarkInsert_FsContainer_TwoWriters measures rebase convergence
// throughput: two sql.DBs writing into different dbs of the same
// container. Reports inserts/sec across both writers.
func BenchmarkInsert_FsContainer_TwoWriters(b *testing.B) {
	dir := b.TempDir()
	dbA, _ := sql.Open("sqlite", cbsDSN(dir, "rwc", "a.db"))
	dbA.SetMaxOpenConns(1)
	defer dbA.Close()
	dbB, _ := sql.Open("sqlite", cbsDSN(dir, "rwc", "b.db"))
	dbB.SetMaxOpenConns(1)
	defer dbB.Close()

	ctx := context.Background()
	if _, err := dbA.ExecContext(ctx, "CREATE TABLE t(a INTEGER)"); err != nil {
		b.Fatal(err)
	}
	if _, err := dbB.ExecContext(ctx, "CREATE TABLE t(a INTEGER)"); err != nil {
		b.Fatal(err)
	}
	stmtA, _ := dbA.PrepareContext(ctx, "INSERT INTO t VALUES (?)")
	defer stmtA.Close()
	stmtB, _ := dbB.PrepareContext(ctx, "INSERT INTO t VALUES (?)")
	defer stmtB.Close()

	b.ResetTimer()
	half := b.N / 2
	if half == 0 {
		half = 1
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < half; i++ {
			if _, err := stmtA.ExecContext(ctx, int64(i)); err != nil {
				b.Error(err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < half; i++ {
			if _, err := stmtB.ExecContext(ctx, int64(1000+i)); err != nil {
				b.Error(err)
				return
			}
		}
	}()
	wg.Wait()
	b.StopTimer()
	b.ReportMetric(float64(2*half)/b.Elapsed().Seconds(), "inserts/sec")
}
