package driver_test

import (
	"context"
	"database/sql"
	"testing"

	_ "github.com/eslizn/cbs"
)

func TestStatementRollbackKeepsOuterTransactionUsable(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	for _, statement := range []string{
		"PRAGMA foreign_keys=ON",
		"CREATE TABLE parent(id INTEGER PRIMARY KEY)",
		"CREATE TABLE child(parent_id INTEGER REFERENCES parent(id))",
		"INSERT INTO parent VALUES(1)",
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO child VALUES(1),(999)"); err == nil {
		t.Fatal("expected the second row to fail its foreign-key check")
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO child VALUES(1)"); err != nil {
		t.Fatalf("outer transaction was not usable after statement rollback: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM child").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("partial effects survived failed statement: count=%d", count)
	}
}
