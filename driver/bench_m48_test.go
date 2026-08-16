package driver_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestManual_M4_8_TimingSanity(t *testing.T) {
	if testing.Short() || os.Getenv("CBS_RUN_TIMING_TEST") == "" {
		t.Skip("manual wall-clock check; use BenchmarkCBS_Select_Join_memory for CI-stable measurements")
	}
	// 500 outer rows × 500 inner → 250k tuples for scan; 500 seek+match for index.
	setup := func(withIndex bool) *sql.DB {
		dsn, _ := rwDSN(t)
		db, _ := sql.Open("sqlite", dsn)
		ctx := context.Background()
		require.NoError(t, exec0(db, ctx, "CREATE TABLE u(id INTEGER, n TEXT)"))
		require.NoError(t, exec0(db, ctx, "CREATE TABLE o(uid INTEGER, amt INTEGER)"))
		stmt1, _ := db.PrepareContext(ctx, "INSERT INTO u VALUES (?, ?)")
		stmt2, _ := db.PrepareContext(ctx, "INSERT INTO o VALUES (?, ?)")
		defer stmt1.Close()
		defer stmt2.Close()
		for i := 0; i < 300; i++ {
			_, _ = stmt1.ExecContext(ctx, int64(i), fmt.Sprintf("u%d", i))
			_, _ = stmt2.ExecContext(ctx, int64(i), int64(i*10))
		}
		if withIndex {
			require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_uid ON o(uid)"))
		}
		return db
	}
	q := "SELECT COUNT(*) FROM u JOIN o ON u.id = o.uid"

	scanDB := setup(false)
	t0 := time.Now()
	var n int64
	require.NoError(t, scanDB.QueryRowContext(context.Background(), q).Scan(&n))
	scanDur := time.Since(t0)
	scanDB.Close()

	idxDB := setup(true)
	t0 = time.Now()
	require.NoError(t, idxDB.QueryRowContext(context.Background(), q).Scan(&n))
	idxDur := time.Since(t0)
	idxDB.Close()

	t.Logf("scan: %v, index: %v, speedup: %.1fx", scanDur, idxDur, float64(scanDur)/float64(idxDur))
	require.Less(t, idxDur*3, scanDur, "index should be at least 3x faster on 300x300 join")
}
