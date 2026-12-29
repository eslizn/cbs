package driver

import (
	"context"
	"database/sql/driver"
	"path/filepath"
	"testing"
)

func TestCatalogReloadRoundTripPreservesColumnMetadata(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	conn, err := OpenLocalFile(ctx, path, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	sql := "CREATE TABLE t(id INTEGER PRIMARY KEY, name TEXT COLLATE NOCASE NOT NULL DEFAULT 'x', score REAL CHECK(score > 0), gen INT GENERATED ALWAYS AS (score + 1) STORED)"
	if _, err := conn.ExecContext(ctx, sql, []driver.NamedValue{}); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	conn, err = OpenLocalFile(ctx, path, "rw")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	table := conn.catalog.Lookup("t")
	if table == nil || table.SQL != sql || len(table.Columns) != 4 {
		t.Fatalf("catalog table not lossless: %#v", table)
	}
	if !table.Columns[0].PrimaryKey || !table.Columns[1].NotNull || table.Columns[1].Collation != "NOCASE" || table.Columns[1].Default == nil {
		t.Fatalf("column metadata not restored: %#v", table.Columns)
	}
	if table.Columns[2].Check == nil || table.Columns[3].Generated == nil || !table.Columns[3].GeneratedStored {
		t.Fatalf("expression metadata not restored: %#v", table.Columns)
	}
}
