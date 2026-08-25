// Command fmtcheck fails when any Go file in the repository is not
// formatted according to gofmt -s. It replaces the POSIX shell conditional
// previously inlined in the Makefile so that make fmtcheck works on
// Windows, Linux and macOS.
package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fmtcheck:", err)
		os.Exit(1)
	}
}

// run lists unformatted files with gofmt -s -l and reports them.
func run() error {
	out, err := exec.Command("gofmt", "-s", "-l", ".").Output()
	if err != nil {
		return fmt.Errorf("gofmt: %w", err)
	}
	var files []string
	scanner := bufio.NewScanner(strings.NewReader(string(out)))
	for scanner.Scan() {
		if name := strings.TrimSpace(scanner.Text()); name != "" {
			files = append(files, name)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if len(files) > 0 {
		return fmt.Errorf("files not gofmt'd:\n%s", strings.Join(files, "\n"))
	}
	return nil
}
