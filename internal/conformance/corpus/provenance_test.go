package corpus_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCorpusProvenanceIntegrity verifies that every vendored corpus file
// still matches the SHA-256 inventory declared in PROVENANCE.md, and that
// the inventory covers the testdata tree exactly. Any drift breaks the
// pin: the differential results and exclusions only apply to these bytes.
func TestCorpusProvenanceIntegrity(t *testing.T) {
	t.Parallel()
	root := filepath.Join(repositoryRoot(t), "internal", "conformance", "corpus", "testdata")
	data, err := os.ReadFile(filepath.Join(root, "PROVENANCE.md"))
	if err != nil {
		t.Fatal(err)
	}
	inventory := map[string]string{}
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	inTable := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "| File | SHA-256 |") {
			inTable = true
			continue
		}
		if !inTable || !strings.HasPrefix(line, "| ") {
			if inTable && line == "" {
				inTable = false
			}
			continue
		}
		fields := strings.Split(strings.Trim(line, "| "), "|")
		if len(fields) != 2 {
			t.Fatalf("malformed inventory row %q", line)
		}
		inventory[strings.TrimSpace(fields[0])] = strings.TrimSpace(fields[1])
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if len(inventory) == 0 {
		t.Fatal("no inventory rows found")
	}

	var files []string
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".test") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(inventory) {
		t.Fatalf("inventory covers %d files but testdata has %d", len(inventory), len(files))
	}
	for _, file := range files {
		want, ok := inventory[file]
		if !ok {
			t.Fatalf("%s is not covered by the PROVENANCE.md inventory", file)
		}
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Fatalf("%s: SHA-256 drift: want %s got %s (re-run the differential suite and update PROVENANCE.md or the vendored file)", file, want, got)
		}
	}
}
