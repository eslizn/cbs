package driver_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	_ "github.com/eslizn/cbs"
)

// TestBatchInsertStress verifies the cell-pointer fix in writeInteriorTablePage.
func TestBatchInsertStress(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test")
	}

	t.Run("wide_payload", func(t *testing.T) {
		t.Parallel()
		db, _ := sql.Open("sqlite", ":memory:")
		db.SetMaxOpenConns(1)
		defer db.Close()
		ctx := context.Background()
		db.ExecContext(ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c REAL)")

		tx, _ := db.BeginTx(ctx, nil)
		stmt, _ := tx.PrepareContext(ctx, "INSERT INTO t(id, a, b, c) VALUES (?, ?, ?, ?)")
		const N = 50000
		for i := 1; i <= N; i++ {
			if _, err := stmt.ExecContext(ctx, int64(i), i%1000, fmt.Sprintf("row_%d", i), float64(i)*0.5); err != nil {
				tx.Rollback()
				t.Fatalf("row %d: %v", i, err)
			}
		}
		stmt.Close()
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var count int64
		db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&count)
		if count != N {
			t.Errorf("count = %d, want %d", count, N)
		}
	})

	t.Run("multi_txn", func(t *testing.T) {
		t.Parallel()
		db, _ := sql.Open("sqlite", ":memory:")
		db.SetMaxOpenConns(1)
		defer db.Close()
		ctx := context.Background()
		db.ExecContext(ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c REAL)")

		const rowsPerBatch = 100
		const batches = 600
		for b := 0; b < batches; b++ {
			tx, _ := db.BeginTx(ctx, nil)
			stmt, _ := tx.PrepareContext(ctx, "INSERT INTO t(id, a, b, c) VALUES (?, ?, ?, ?)")
			base := b * rowsPerBatch
			for j := 0; j < rowsPerBatch; j++ {
				id := int64(base + j + 1)
				if _, err := stmt.ExecContext(ctx, id, id%1000, fmt.Sprintf("row_%d", id), float64(id)*0.5); err != nil {
					stmt.Close()
					tx.Rollback()
					t.Fatalf("batch %d, row %d: %v", b, j, err)
				}
			}
			stmt.Close()
			tx.Commit()
		}
		var count int64
		db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&count)
		if want := int64(batches * rowsPerBatch); count != want {
			t.Errorf("count = %d, want %d", count, want)
		}
	})
}
