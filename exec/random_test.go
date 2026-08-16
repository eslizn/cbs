package exec

import (
	"math"
	"testing"
)

func TestSQLiteRandomInt64ExcludesMinInt64(t *testing.T) {
	if got := sqliteRandomInt64(func() int64 { return math.MinInt64 }); got != math.MinInt64+1 {
		t.Fatalf("sqliteRandomInt64(MinInt64) = %d, want %d", got, math.MinInt64+1)
	}
	if got := sqliteRandomInt64(func() int64 { return 42 }); got != 42 {
		t.Fatalf("sqliteRandomInt64(42) = %d, want 42", got)
	}
}
