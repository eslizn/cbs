// Command makeclean removes the test and benchmark artifacts produced by
// the Makefile (tmp/cbs-bench.out and tmp/benchcmp/results). It replaces
// the rm -rf recipe so that make clean works on Windows, Linux and macOS.
package main

import (
	"fmt"
	"os"
)

// targets are relative to the repository root.
var targets = []string{"tmp/cbs-bench.out", "tmp/benchcmp/results"}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "makeclean:", err)
		os.Exit(1)
	}
}

func run() error {
	for _, target := range targets {
		if err := os.RemoveAll(target); err != nil {
			return err
		}
	}
	return nil
}
