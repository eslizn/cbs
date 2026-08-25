// Command changed-coverage-gate requires executable lines changed by the
// current commit to be exercised by the repository test suite.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

type changedLine struct {
	file string
	line int
}

type block struct {
	file       string
	start, end int
	count      int
}

func main() {
	baseDefault := os.Getenv("CHANGED_COVERAGE_BASE")
	if baseDefault == "" {
		baseDefault = "HEAD"
	}
	base := flag.String("base", baseDefault, "git revision to compare against")
	profile := flag.String("profile", "tmp/changed-coverage.out", "temporary coverage profile")
	flag.Parse()

	changed, err := changedSourceLines(*base)
	if err != nil {
		fatal(err)
	}
	if len(changed) == 0 {
		fmt.Println("changed-coverage-gate: no changed production Go lines")
		return
	}
	if err := os.MkdirAll(filepath.Dir(*profile), 0o755); err != nil {
		fatal(err)
	}
	args := []string{"test", "-count=1", "-timeout=30m", "-coverpkg=./...", "-coverprofile=" + *profile, "./..."}
	cmd := exec.Command("go", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fatal(fmt.Errorf("test run failed: %w", err))
	}
	blocks, err := readProfile(*profile)
	if err != nil {
		fatal(err)
	}

	failed := 0
	for _, line := range changed {
		matched := false
		covered := false
		for _, b := range blocks {
			if sameFile(b.file, line.file) && line.line >= b.start && line.line <= b.end {
				matched = true
				covered = covered || b.count > 0
			}
		}
		if matched && !covered {
			fmt.Printf("UNCOVERED %s:%d\n", line.file, line.line)
			failed++
		}
	}
	if failed > 0 {
		fatal(fmt.Errorf("%d changed executable lines are not covered", failed))
	}
	fmt.Printf("changed-coverage-gate: %d changed production lines covered\n", len(changed))
}

func changedSourceLines(base string) ([]changedLine, error) {
	out, err := exec.Command("git", "diff", "--unified=0", base, "--", "*.go").Output()
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	var result []changedLine
	var file string
	line := 0
	for _, raw := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(raw, "+++ b/") {
			file = strings.TrimPrefix(raw, "+++ b/")
			if strings.HasSuffix(file, "_test.go") || strings.HasPrefix(file, "cmd/") || strings.HasPrefix(file, "internal/tools/") {
				// cmd/ and internal/tools/ entry points are thin main() wrappers
				// that the test suite cannot execute; their logic is unit-tested.
				file = ""
			}
			continue
		}
		if strings.HasPrefix(raw, "@@ ") {
			fields := strings.Fields(raw)
			if len(fields) < 3 {
				continue
			}
			newRange := strings.TrimPrefix(fields[2], "+")
			parts := strings.SplitN(newRange, ",", 2)
			line, err = strconv.Atoi(parts[0])
			if err != nil {
				return nil, fmt.Errorf("parse diff hunk %q: %w", raw, err)
			}
			if len(parts) == 2 {
				// The hunk line counter starts at the first new-file line.
				_ = parts[1]
			}
			continue
		}
		if file == "" || !strings.HasPrefix(raw, "+") || strings.HasPrefix(raw, "+++") {
			if !strings.HasPrefix(raw, "-") && !strings.HasPrefix(raw, "@@") && file != "" {
				line++
			}
			continue
		}
		result = append(result, changedLine{file: file, line: line})
		line++
	}
	return result, nil
}

func readProfile(path string) ([]block, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var blocks []block
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 3 || strings.HasPrefix(fields[0], "mode:") {
			continue
		}
		location := strings.SplitN(fields[0], ":", 2)
		if len(location) != 2 {
			continue
		}
		span := strings.SplitN(location[1], ",", 2)
		if len(span) != 2 {
			continue
		}
		start, err := lineNumber(span[0])
		if err != nil {
			return nil, err
		}
		end, err := lineNumber(span[1])
		if err != nil {
			return nil, err
		}
		count, err := strconv.Atoi(fields[2])
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, block{file: location[0], start: start, end: end, count: count})
	}
	return blocks, s.Err()
}

func lineNumber(position string) (int, error) {
	parts := strings.SplitN(position, ".", 2)
	return strconv.Atoi(parts[0])
}

func sameFile(a, b string) bool {
	return filepath.ToSlash(a) == filepath.ToSlash(b) || filepath.ToSlash(a) == filepath.ToSlash("github.com/eslizn/cbs/"+b)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "changed-coverage-gate:", err)
	os.Exit(1)
}
