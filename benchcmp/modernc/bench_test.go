package moderncbench

import (
	"database/sql"
	"testing"

	"github.com/eslizn/cbs/internal/benchshared"
	_ "modernc.org/sqlite"
)

func open(dsn string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func BenchmarkModernc_Insert_Single_memory(b *testing.B) {
	benchshared.BenchmarkInsertSingle(b, open, ":memory:")
}

func BenchmarkModernc_Insert_Single_file(b *testing.B) {
	benchshared.BenchmarkInsertSingleFile(b, open)
}

func BenchmarkModernc_Insert_Batch_memory(b *testing.B) {
	benchshared.BenchmarkInsertBatch(b, open, ":memory:")
}

func BenchmarkModernc_Insert_Batch_file(b *testing.B) {
	benchshared.BenchmarkInsertBatchFile(b, open)
}

func BenchmarkModernc_Select_FullScan_memory(b *testing.B) {
	benchshared.BenchmarkSelectFullScan(b, open, ":memory:")
}

func BenchmarkModernc_Select_FullScan_file(b *testing.B) {
	benchshared.BenchmarkSelectFullScanFile(b, open)
}

func BenchmarkModernc_Select_Indexed_memory(b *testing.B) {
	benchshared.BenchmarkSelectIndexed(b, open, ":memory:")
}

func BenchmarkModernc_Select_Indexed_file(b *testing.B) {
	benchshared.BenchmarkSelectIndexedFile(b, open)
}

func BenchmarkModernc_Select_Join_memory(b *testing.B) {
	benchshared.BenchmarkSelectJoin(b, open, ":memory:")
}

func BenchmarkModernc_Select_Join_file(b *testing.B) {
	benchshared.BenchmarkSelectJoinFile(b, open)
}
