//go:build ncruces

package driver_test

import (
	"database/sql"
	"testing"

	"github.com/eslizn/cbs/internal/benchshared"
	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/embed"
)

func openNcruces(dsn string) (*sql.DB, error) {
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func BenchmarkNcruces_Insert_Single_memory(b *testing.B) {
	benchshared.BenchmarkInsertSingle(b, openNcruces, ":memory:")
}
func BenchmarkNcruces_Insert_Single_file(b *testing.B) {
	benchshared.BenchmarkInsertSingleFile(b, openNcruces)
}
func BenchmarkNcruces_Insert_Batch_memory(b *testing.B) {
	benchshared.BenchmarkInsertBatch(b, openNcruces, ":memory:")
}
func BenchmarkNcruces_Insert_Batch_file(b *testing.B) {
	benchshared.BenchmarkInsertBatchFile(b, openNcruces)
}
func BenchmarkNcruces_Select_FullScan_memory(b *testing.B) {
	benchshared.BenchmarkSelectFullScan(b, openNcruces, ":memory:")
}
func BenchmarkNcruces_Select_FullScan_file(b *testing.B) {
	benchshared.BenchmarkSelectFullScanFile(b, openNcruces)
}
func BenchmarkNcruces_Select_Indexed_memory(b *testing.B) {
	benchshared.BenchmarkSelectIndexed(b, openNcruces, ":memory:")
}
func BenchmarkNcruces_Select_Indexed_file(b *testing.B) {
	benchshared.BenchmarkSelectIndexedFile(b, openNcruces)
}
func BenchmarkNcruces_Select_Join_memory(b *testing.B) {
	benchshared.BenchmarkSelectJoin(b, openNcruces, ":memory:")
}
func BenchmarkNcruces_Select_Join_file(b *testing.B) {
	benchshared.BenchmarkSelectJoinFile(b, openNcruces)
}
