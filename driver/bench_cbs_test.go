//go:build cbs

package driver_test

import (
	"database/sql"
	"testing"

	"github.com/eslizn/cbs/driver"
	"github.com/eslizn/cbs/internal/benchshared"
)

func init() {
	driver.Register("cbs-sqlite")
}

func openCBS(dsn string) (*sql.DB, error) {
	db, err := sql.Open("cbs-sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func BenchmarkCBS_Insert_Single_memory(b *testing.B) {
	benchshared.BenchmarkInsertSingle(b, openCBS, ":memory:")
}
func BenchmarkCBS_Insert_Single_file(b *testing.B) {
	benchshared.BenchmarkInsertSingleFile(b, openCBS)
}
func BenchmarkCBS_Insert_Batch_memory(b *testing.B) {
	benchshared.BenchmarkInsertBatch(b, openCBS, ":memory:")
}
func BenchmarkCBS_Insert_Batch_file(b *testing.B) {
	benchshared.BenchmarkInsertBatchFile(b, openCBS)
}
func BenchmarkCBS_Select_FullScan_memory(b *testing.B) {
	benchshared.BenchmarkSelectFullScan(b, openCBS, ":memory:")
}
func BenchmarkCBS_Select_FullScan_file(b *testing.B) {
	benchshared.BenchmarkSelectFullScanFile(b, openCBS)
}
func BenchmarkCBS_Select_Indexed_memory(b *testing.B) {
	benchshared.BenchmarkSelectIndexed(b, openCBS, ":memory:")
}
func BenchmarkCBS_Select_Indexed_file(b *testing.B) {
	benchshared.BenchmarkSelectIndexedFile(b, openCBS)
}
func BenchmarkCBS_Select_Join_memory(b *testing.B) {
	benchshared.BenchmarkSelectJoin(b, openCBS, ":memory:")
}
func BenchmarkCBS_Select_Join_file(b *testing.B) {
	benchshared.BenchmarkSelectJoinFile(b, openCBS)
}
