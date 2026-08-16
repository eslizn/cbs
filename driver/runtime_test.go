package driver_test

import (
	"context"
	"database/sql"
	"testing"

	_ "github.com/eslizn/cbs"
)

func runtimeCounters(t *testing.T, db *sql.DB) (last, changes, total int64) {
	t.Helper()
	err := db.QueryRowContext(context.Background(),
		"SELECT last_insert_rowid(),changes(),total_changes()").Scan(&last, &changes, &total)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func TestConnectionLocalChangesAndLastInsertRowID(t *testing.T) {
	db1, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	db1.SetMaxOpenConns(1)
	db2, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	db2.SetMaxOpenConns(1)

	ctx := context.Background()
	for _, db := range []*sql.DB{db1, db2} {
		if _, err := db.ExecContext(ctx, "CREATE TABLE t(v INTEGER)"); err != nil {
			t.Fatal(err)
		}
	}
	result, err := db1.ExecContext(ctx, "INSERT INTO t VALUES(10),(11)")
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := result.LastInsertId(); id != 2 {
		t.Fatalf("LastInsertId=%d, want 2", id)
	}
	if last, changes, total := runtimeCounters(t, db1); last != 2 || changes != 2 || total != 2 {
		t.Fatalf("db1 counters=(%d,%d,%d), want (2,2,2)", last, changes, total)
	}
	if last, changes, total := runtimeCounters(t, db2); last != 0 || changes != 0 || total != 0 {
		t.Fatalf("db2 leaked counters=(%d,%d,%d)", last, changes, total)
	}

	// SELECT and DDL do not overwrite the most recent DML change count.
	if _, err := db1.ExecContext(ctx, "CREATE TABLE untouched(v)"); err != nil {
		t.Fatal(err)
	}
	if last, changes, total := runtimeCounters(t, db1); last != 2 || changes != 2 || total != 2 {
		t.Fatalf("DDL changed counters=(%d,%d,%d)", last, changes, total)
	}
	if _, err := db1.ExecContext(ctx, "UPDATE t SET v=12 WHERE v=10"); err != nil {
		t.Fatal(err)
	}
	if last, changes, total := runtimeCounters(t, db1); last != 2 || changes != 1 || total != 3 {
		t.Fatalf("update counters=(%d,%d,%d), want (2,1,3)", last, changes, total)
	}
}
