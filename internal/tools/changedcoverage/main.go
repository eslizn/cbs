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
	"sort"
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

	byFile := make(map[string][]block)
	for _, b := range blocks {
		key := normalizeFile(b.file)
		byFile[key] = append(byFile[key], b)
	}

	failed := 0
	for _, line := range changed {
		matched := false
		covered := false
		for _, b := range byFile[normalizeFile(line.file)] {
			if line.line >= b.start && line.line <= b.end {
				matched = true
				if b.count > 0 {
					covered = true
					break
				}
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
	out, err := exec.Command("git", "diff", "--unified=0", "--diff-algorithm=histogram", base, "--", "*.go").Output()
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	return parseChangedSourceLines(string(out))
}

const minMoveNonTrivial = 3

type lineRun struct {
	file      string
	startLine int
	lines     []string
	used      []bool
}

// parseChangedSourceLines parses `git diff --unified=0` output and returns
// added/modified Go source lines, excluding contiguous blocks of at least
// minMoveNonTrivial non-trivial lines that were moved verbatim (byte-for-byte
// identical) from another file in the same Go package directory within the
// same diff. Matching runs longest-first so genuine cross-file moves consume
// their original source lines rather than letting boilerplate lines in newly
// added functions steal move credits.
func parseChangedSourceLines(diffText string) ([]changedLine, error) {
	var addedRuns []*lineRun
	removedByPkg := make(map[string][]*lineRun)

	var oldFile, newFile string
	var curRemoved, curAdded *lineRun
	oldLine, newLine := 0, 0
	for _, raw := range strings.Split(diffText, "\n") {
		if strings.HasPrefix(raw, "--- ") {
			curRemoved = nil
			if strings.HasPrefix(raw, "--- a/") {
				oldFile = strings.TrimPrefix(raw, "--- a/")
				if isExcludedCoverageFile(oldFile) {
					oldFile = ""
				}
			} else {
				oldFile = ""
			}
			continue
		}
		if strings.HasPrefix(raw, "+++ ") {
			curAdded = nil
			if strings.HasPrefix(raw, "+++ b/") {
				newFile = strings.TrimPrefix(raw, "+++ b/")
				if isExcludedCoverageFile(newFile) {
					newFile = ""
				}
			} else {
				newFile = ""
			}
			continue
		}
		if strings.HasPrefix(raw, "@@ ") {
			curRemoved = nil
			curAdded = nil
			fields := strings.Fields(raw)
			if len(fields) < 3 {
				continue
			}
			oldRange := strings.TrimPrefix(fields[1], "-")
			oldParts := strings.SplitN(oldRange, ",", 2)
			var err error
			oldLine, err = strconv.Atoi(oldParts[0])
			if err != nil {
				return nil, fmt.Errorf("parse diff hunk %q: %w", raw, err)
			}
			newRange := strings.TrimPrefix(fields[2], "+")
			newParts := strings.SplitN(newRange, ",", 2)
			newLine, err = strconv.Atoi(newParts[0])
			if err != nil {
				return nil, fmt.Errorf("parse diff hunk %q: %w", raw, err)
			}
			continue
		}
		if strings.HasPrefix(raw, "-") && !strings.HasPrefix(raw, "---") {
			if oldFile != "" {
				text := raw[1:]
				if curRemoved == nil || curRemoved.file != oldFile || curRemoved.startLine+len(curRemoved.lines) != oldLine {
					curRemoved = &lineRun{file: oldFile, startLine: oldLine}
					pkgDir := filepath.Dir(oldFile)
					removedByPkg[pkgDir] = append(removedByPkg[pkgDir], curRemoved)
				}
				curRemoved.lines = append(curRemoved.lines, text)
				oldLine++
			}
			continue
		}
		if strings.HasPrefix(raw, "+") && !strings.HasPrefix(raw, "+++") {
			if newFile != "" {
				text := raw[1:]
				if curAdded == nil || curAdded.file != newFile || curAdded.startLine+len(curAdded.lines) != newLine {
					curAdded = &lineRun{file: newFile, startLine: newLine}
					addedRuns = append(addedRuns, curAdded)
				}
				curAdded.lines = append(curAdded.lines, text)
				newLine++
			}
			continue
		}
		if !strings.HasPrefix(raw, `\`) {
			curRemoved = nil
			curAdded = nil
			if oldFile != "" {
				oldLine++
			}
			if newFile != "" {
				newLine++
			}
		}
	}

	markSamePkgMovedBlocks(addedRuns, removedByPkg)

	var result []changedLine
	for _, run := range addedRuns {
		for i := range run.lines {
			if i < len(run.used) && run.used[i] {
				continue
			}
			result = append(result, changedLine{file: run.file, line: run.startLine + i})
		}
	}
	return result, nil
}

func isExcludedCoverageFile(file string) bool {
	return strings.HasSuffix(file, "_test.go") || strings.HasPrefix(file, "cmd/") || strings.HasPrefix(file, "internal/tools/")
}

func isNonTrivialLine(s string) bool {
	t := strings.TrimSpace(s)
	return t != "" && t != "{" && t != "}"
}

func markSamePkgMovedBlocks(addedRuns []*lineRun, removedByPkg map[string][]*lineRun) {
	addedByPkg := make(map[string][]*lineRun)
	for _, run := range addedRuns {
		run.used = make([]bool, len(run.lines))
		pkgDir := filepath.Dir(run.file)
		addedByPkg[pkgDir] = append(addedByPkg[pkgDir], run)
	}
	for pkgDir, dstRuns := range addedByPkg {
		srcRuns := removedByPkg[pkgDir]
		if len(srcRuns) == 0 {
			continue
		}
		type runPos struct {
			runIdx int
			pos    int
		}
		bigrams := make(map[[2]string][]runPos)
		for si, sr := range srcRuns {
			sr.used = make([]bool, len(sr.lines))
			for j := 0; j+1 < len(sr.lines); j++ {
				key := [2]string{sr.lines[j], sr.lines[j+1]}
				bigrams[key] = append(bigrams[key], runPos{runIdx: si, pos: j})
			}
		}
		type matchCandidate struct {
			dstIdx     int
			dstPos     int
			srcIdx     int
			srcPos     int
			length     int
			nonTrivial int
		}
		var candidates []matchCandidate
		for di, dr := range dstRuns {
			for i := 0; i+1 < len(dr.lines); i++ {
				key := [2]string{dr.lines[i], dr.lines[i+1]}
				for _, sp := range bigrams[key] {
					sr := srcRuns[sp.runIdx]
					if sr.file == dr.file {
						continue
					}
					if i > 0 && sp.pos > 0 && dr.lines[i-1] == sr.lines[sp.pos-1] {
						continue
					}
					k := 2
					for i+k < len(dr.lines) && sp.pos+k < len(sr.lines) && dr.lines[i+k] == sr.lines[sp.pos+k] {
						k++
					}
					nt := 0
					for p := 0; p < k; p++ {
						if isNonTrivialLine(dr.lines[i+p]) {
							nt++
						}
					}
					if nt >= minMoveNonTrivial {
						candidates = append(candidates, matchCandidate{
							dstIdx:     di,
							dstPos:     i,
							srcIdx:     sp.runIdx,
							srcPos:     sp.pos,
							length:     k,
							nonTrivial: nt,
						})
					}
				}
			}
		}
		sort.Slice(candidates, func(a, b int) bool {
			ca, cb := candidates[a], candidates[b]
			if ca.length != cb.length {
				return ca.length > cb.length
			}
			if ca.nonTrivial != cb.nonTrivial {
				return ca.nonTrivial > cb.nonTrivial
			}
			if ca.dstIdx != cb.dstIdx {
				return ca.dstIdx < cb.dstIdx
			}
			if ca.dstPos != cb.dstPos {
				return ca.dstPos < cb.dstPos
			}
			if ca.srcIdx != cb.srcIdx {
				return ca.srcIdx < cb.srcIdx
			}
			return ca.srcPos < cb.srcPos
		})
		for _, c := range candidates {
			dr := dstRuns[c.dstIdx]
			sr := srcRuns[c.srcIdx]
			for off := 0; off < c.length; {
				if dr.used[c.dstPos+off] || sr.used[c.srcPos+off] {
					off++
					continue
				}
				subStart := off
				nt := 0
				for off < c.length && !dr.used[c.dstPos+off] && !sr.used[c.srcPos+off] {
					if isNonTrivialLine(dr.lines[c.dstPos+off]) {
						nt++
					}
					off++
				}
				if nt >= minMoveNonTrivial {
					for p := subStart; p < off; p++ {
						dr.used[c.dstPos+p] = true
						sr.used[c.srcPos+p] = true
					}
				}
			}
		}
	}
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

func normalizeFile(p string) string {
	return strings.TrimPrefix(filepath.ToSlash(p), "github.com/eslizn/cbs/")
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "changed-coverage-gate:", err)
	os.Exit(1)
}
