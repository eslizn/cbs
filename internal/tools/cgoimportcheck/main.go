// Command cgoimportcheck fails when any Go file under the current directory
// imports "C". The repository forbids cgo; this replaces the POSIX grep
// conditional previously inlined in the Makefile's ci target so it works on
// Windows, Linux and macOS.
package main

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var importCRe = regexp.MustCompile("import\\s+\"C\"")

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "cgoimportcheck:", err)
		os.Exit(1)
	}
}

// run scans all *.go files under "." for a cgo import and reports offenders.
func run() error {
	var offenders []string
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != "." && strings.HasPrefix(path, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			if importCRe.MatchString(scanner.Text()) {
				offenders = append(offenders, path)
				break
			}
		}
		closeErr := file.Close()
		if err := scanner.Err(); err != nil {
			return err
		}
		return closeErr
	})
	if err != nil {
		return err
	}
	if len(offenders) > 0 {
		return fmt.Errorf("cgo import found (forbidden):\n%s", strings.Join(offenders, "\n"))
	}
	return nil
}
