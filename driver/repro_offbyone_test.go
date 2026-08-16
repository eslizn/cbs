package driver_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	_ "github.com/eslizn/cbs"
)

func TestWideLargeInsert(t *testing.T) {
	if testing.Short() {
		t.Skip("long-running")
	}
	ctx := context.Background()

	for _, N := range []int64{50000, 60000} {
		t.Run(fmt.Sprintf("N=%d", N), func(t *testing.T) {
			t.Parallel()
			db, _ := sql.Open("sqlite", ":memory:")
			db.SetMaxOpenConns(1)
			defer db.Close()
			db.ExecContext(ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c REAL)")

			tx, _ := db.BeginTx(ctx, nil)
			stmt, _ := tx.PrepareContext(ctx, "INSERT INTO t(id, a, b, c) VALUES (?, ?, ?, ?)")
			for i := int64(1); i <= N; i++ {
				if _, err := stmt.ExecContext(ctx, i, i%1000, fmt.Sprintf("row_%d", i), float64(i)*0.5); err != nil {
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
				t.Errorf("count=%d, want=%d (diff=%+d)", count, N, count-N)
			} else {
				t.Logf("OK: %d rows", count)
			}
		})
	}
}
