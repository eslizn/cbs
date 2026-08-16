package driver_test

import (
	"context"
	"database/sql"
	"fmt"
	_ "github.com/eslizn/cbs"
	"testing"
)

func TestSplitExactCounts(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test")
	}
	t.Parallel()
	for _, n := range []int{1000, 5000, 10000, 20000, 31786} {
		t.Run(fmt.Sprintf("N=%d", n), func(t *testing.T) {
			t.Parallel()
			db, _ := sql.Open("sqlite", ":memory:")
			db.SetMaxOpenConns(1)
			defer db.Close()
			ctx := context.Background()
			db.ExecContext(ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c REAL)")
			tx, _ := db.BeginTx(ctx, nil)
			stmt, _ := tx.PrepareContext(ctx, "INSERT INTO t(id, a, b, c) VALUES (?, ?, ?, ?)")
			for i := 1; i <= n; i++ {
				if _, err := stmt.ExecContext(ctx, int64(i), i%1000, fmt.Sprintf("row_%d", i), float64(i)*0.5); err != nil {
					tx.Rollback()
					t.Fatalf("row %d: %v", i, err)
				}
			}
			stmt.Close()
			tx.Commit()
			var count int64
			db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&count)
			if count != int64(n) {
				t.Errorf("count = %d, want %d (missing %d)", count, n, int64(n)-count)
			}
		})
	}
}
