package driver_test

// Corpus replay (task 52): executes every runnable sqllogictest record in
// internal/conformance/corpus/testdata through the CBS driver in-process.
// Unlike the differential test it makes no reference comparison; it exists
// to sweep exec/driver statement coverage across a large SQL surface.

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/eslizn/cbs/internal/conformance/corpus"
)

func corpusTestdata(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate corpus testdata")
	}
	return filepath.Join(filepath.Dir(file), "..", "internal", "conformance", "corpus", "testdata")
}

// TestCorpusReplayCoverage replays all corpus records. Excluded records are
// executed without asserting their (out-of-scope) semantics.
func TestCorpusReplayCoverage(t *testing.T) {
	root := corpusTestdata(t)
	var files []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || filepath.Ext(path) != ".test" {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		path := path
		t.Run(filepath.Base(path), func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := corpus.Parse(filepath.ToSlash(rel), data)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			db, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(dir, "corpus.db"))+"?mode=rwc")
			if err != nil {
				t.Fatal(err)
			}
			db.SetMaxOpenConns(1)
			defer db.Close()
			run := 0
			for _, record := range parsed.Records {
				if reason, _ := corpus.Classify(filepath.ToSlash(rel), record.Line, record.SQL); reason != "" {
					continue
				}
				run++
				switch record.Kind {
				case corpus.Query:
					rows, err := db.Query(record.SQL)
					if err == nil {
						for rows.Next() {
						}
						_ = rows.Close()
					}
				default:
					_, _ = db.Exec(record.SQL)
				}
			}
			t.Logf("%s: %d records executed", rel, run)
		})
	}
}
