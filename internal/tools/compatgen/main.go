// Command compatgen renders human-readable compatibility status from the
// machine-readable manifest.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/eslizn/cbs/internal/conformance/manifest"
)

func main() {
	input := flag.String("input", "", "manifest JSON path (default: repository profile)")
	output := flag.String("output", "docs/sqlite-compatibility-status.md", "generated Markdown path")
	flag.Parse()
	var (
		profile manifest.Profile
		err     error
	)
	if *input == "" {
		profile, err = manifest.LoadDefault()
	} else {
		profile, err = manifest.Load(*input)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(*output, manifest.RenderSummary(profile), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
