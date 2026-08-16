package ncrucesbench

import (
	"database/sql"
	"testing"

	"github.com/eslizn/cbs/internal/benchshared"
	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/embed"
)

func open(dsn string) (*sql.DB, error) {
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func BenchmarkNcruces_Insert_Single_memory(b *testing.B) {
	benchshared.BenchmarkInsertSingle(b, open, ":memory:")
}

func BenchmarkNcruces_Insert_Single_file(b *testing.B) {
	benchshared.BenchmarkInsertSingleFile(b, open)
}

func BenchmarkNcruces_Insert_Batch_memory(b *testing.B) {
	benchshared.BenchmarkInsertBatch(b, open, ":memory:")
}

func BenchmarkNcruces_Insert_Batch_file(b *testing.B) {
	benchshared.BenchmarkInsertBatchFile(b, open)
}

func BenchmarkNcruces_Select_FullScan_memory(b *testing.B) {
	benchshared.BenchmarkSelectFullScan(b, open, ":memory:")
}

func BenchmarkNcruces_Select_FullScan_file(b *testing.B) {
	benchshared.BenchmarkSelectFullScanFile(b, open)
}

func BenchmarkNcruces_Select_Indexed_memory(b *testing.B) {
	benchshared.BenchmarkSelectIndexed(b, open, ":memory:")
}

func BenchmarkNcruces_Select_Indexed_file(b *testing.B) {
	benchshared.BenchmarkSelectIndexedFile(b, open)
}

func BenchmarkNcruces_Select_Join_memory(b *testing.B) {
	benchshared.BenchmarkSelectJoin(b, open, ":memory:")
}

func BenchmarkNcruces_Select_Join_file(b *testing.B) {
	benchshared.BenchmarkSelectJoinFile(b, open)
}
