package main

import (
	"path/filepath"
	"testing"
)

func TestRunnerOpenModes(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.db")
	r := &runner{}

	if err := r.open(dbPath, "invalid"); err == nil {
		t.Fatal("expected error for invalid mode")
	}
	if err := r.open(dbPath, "rw"); err == nil {
		t.Fatal("expected error for mode=rw on missing file")
	}
	if err := r.open(dbPath, ""); err != nil {
		t.Fatalf("default mode (rwc) open failed: %v", err)
	}
	_ = r.db.Close()

	if err := r.open(dbPath, "rw"); err != nil {
		t.Fatalf("mode=rw on existing file failed: %v", err)
	}
	_ = r.db.Close()

	if err := r.open(dbPath, "ro"); err != nil {
		t.Fatalf("mode=ro on existing file failed: %v", err)
	}
	_ = r.db.Close()
}
