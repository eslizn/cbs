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
	if err := os.WriteFile(filepath.Join(dir, "ok.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatalf("run on formatted file: %v", err)
	}
}

func TestRunFlagsUnformatted(t *testing.T) {
	dir := chdirTemp(t)
	name := "bad.go"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("package main\n\nfunc  main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := run()
	if err == nil {
		t.Fatal("run on unformatted file: want error")
	}
	if !strings.Contains(err.Error(), name) {
		t.Fatalf("error %q does not mention %s", err, name)
	}
}
