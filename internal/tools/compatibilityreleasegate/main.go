// Command compatibility-release-gate validates the evidence and status
// prerequisites for making a complete SQLite compatibility claim.
package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/eslizn/cbs/internal/conformance/manifest"
)

func main() {
	profile, err := manifest.LoadDefault()
	if err != nil {
		fatal(err)
	}
	counts := map[string]int{}
	for _, entry := range profile.Entries {
		counts[entry.Status]++
	}
	if counts[manifest.StatusPartial] != 0 || counts[manifest.StatusUnsupported] != 0 {
		fatal(fmt.Errorf("profile is not promotable: %d partial, %d unsupported entries remain", counts[manifest.StatusPartial], counts[manifest.StatusUnsupported]))
	}
	generated := manifest.RenderSummary(profile)
	statusPath := filepath.Join("docs", "sqlite-compatibility-status.md")
	actual, err := os.ReadFile(statusPath)
	if err != nil {
		fatal(err)
	}
	if !bytes.Equal(actual, generated) {
		fatal(fmt.Errorf("%s is stale; run go run ./internal/tools/compatgen", statusPath))
	}
	for _, path := range []string{
		"README.md",
		"README_EN.md",
		"docs/sqlite-compatibility.md",
		"docs/compatibility/tasks.md",
	} {
		if _, err := os.Stat(path); err != nil {
			fatal(err)
		}
	}
	fmt.Printf("compatibility-release-gate: passed (%d manifest entries)\n", len(profile.Entries))
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "compatibility-release-gate:", err)
	os.Exit(1)
}
