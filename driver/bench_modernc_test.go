//go:build modernc

package driver_test

import (
	"database/sql"
	"testing"

	"github.com/eslizn/cbs/internal/benchshared"
	_ "modernc.org/sqlite"
)

func openModernc(dsn string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func BenchmarkModernc_Insert_Single_memory(b *testing.B) {
	benchshared.BenchmarkInsertSingle(b, openModernc, ":memory:")
}
func BenchmarkModernc_Insert_Single_file(b *testing.B) {
	benchshared.BenchmarkInsertSingleFile(b, openModernc)
}
func BenchmarkModernc_Insert_Batch_memory(b *testing.B) {
	benchshared.BenchmarkInsertBatch(b, openModernc, ":memory:")
}
func BenchmarkModernc_Insert_Batch_file(b *testing.B) {
	benchshared.BenchmarkInsertBatchFile(b, openModernc)
}
func BenchmarkModernc_Select_FullScan_memory(b *testing.B) {
	benchshared.BenchmarkSelectFullScan(b, openModernc, ":memory:")
}
func BenchmarkModernc_Select_FullScan_file(b *testing.B) {
	benchshared.BenchmarkSelectFullScanFile(b, openModernc)
}
func BenchmarkModernc_Select_Indexed_memory(b *testing.B) {
	benchshared.BenchmarkSelectIndexed(b, openModernc, ":memory:")
}
func BenchmarkModernc_Select_Indexed_file(b *testing.B) {
	benchshared.BenchmarkSelectIndexedFile(b, openModernc)
}
func BenchmarkModernc_Select_Join_memory(b *testing.B) {
	benchshared.BenchmarkSelectJoin(b, openModernc, ":memory:")
}
func BenchmarkModernc_Select_Join_file(b *testing.B) {
	benchshared.BenchmarkSelectJoinFile(b, openModernc)
}
