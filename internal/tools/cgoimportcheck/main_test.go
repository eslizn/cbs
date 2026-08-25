package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func chdirTemp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
	return dir
}

func TestRunClean(t *testing.T) {
	dir := chdirTemp(t)
	if err := os.WriteFile(filepath.Join(dir, "ok.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatalf("run on clean tree: %v", err)
	}
}

func TestRunFindsCgoImport(t *testing.T) {
	dir := chdirTemp(t)
	name := filepath.Join("pkg", "bad.go")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("package pkg\n\nimport \"C\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := run()
	if err == nil {
		t.Fatal("run with cgo import: want error")
	}
	if !strings.Contains(err.Error(), "bad.go") {
		t.Fatalf("error %q does not mention bad.go", err)
	}
}

func TestRunSkipsHiddenDirs(t *testing.T) {
	dir := chdirTemp(t)
	name := filepath.Join(".hidden", "bad.go")
	if err := os.MkdirAll(filepath.Join(dir, ".hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("package pkg\n\nimport \"C\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatalf("run with cgo import under hidden dir: %v", err)
	}
}
