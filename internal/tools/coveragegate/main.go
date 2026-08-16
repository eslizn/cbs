// Command coverage-gate enforces the statement-coverage floors of the
// compatibility profile (docs/compatibility/design.md
// section 11.1). Each floor package is measured by the repository unit
// test suite as a whole: a single `go test -coverpkg ./...` run over the
// root packages attributes statements of every package exercised by any
// root test, so integration coverage counts toward the floors.
//
// Usage:
//
//	go run ./internal/tools/coveragegate [-skip regexp] [root packages...]
//
// The default roots cover every floor package. -skip forwards a
// go test (used on Windows for the documented baseline exclusions); CI on
// Linux runs without it.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// floors are the design.md §11.1 statement-coverage floors per package.
var floors = map[string]float64{
	"sql/lexer":     85,
	"sql/parser":    85,
	"sql/analyzer":  85,
	"exec":          85,
	"driver":        85,
	"engine/btree":  80,
	"engine/pager":  80,
	"engine/wal":    80,
	"engine/sorter": 80,
	"vfs/os":        80,
	"vfs/cbs":       80,
	"vtab":          80,
}

const totalFloor = 75.0

// keepProfile, when non-empty, receives a copy of the coverage profile
// produced by the gate run (used for offline gap analysis).
var keepProfile string

var defaultRoots = []string{
	"./exec", "./driver", "./sql/...", "./engine/...", "./vfs/...", "./vtab",
}

func main() {
	skip := flag.String("skip", "", "regexp of tests to skip (forwarded to go test)")
	keep := flag.String("keep", "", "copy the coverage profile here before deleting the temp file")
	flag.Parse()
	if *keep != "" {
		keepProfile = *keep
	}
	roots := flag.Args()
	if len(roots) == 0 {
		roots = defaultRoots
	}
	// Documented Windows baselines (file-lock semantics and path formats
	// differ from POSIX); CI on Linux runs the full suite.
	if runtime.GOOS == "windows" && *skip == "" {
		*skip = windowsBaselineSkips
	}
	if err := run(skip, roots); err != nil {
		fmt.Fprintln(os.Stderr, "coverage-gate:", err)
		os.Exit(1)
	}
}

// windowsBaselineSkips lists tests that are documented as platform-specific
// on Windows: cross-process VFS locks, WAL file-lock cleanup, corrupted-file
// pager fixtures, cloud/kv fixtures and CLI/glob formatting. The CBS fs
// container, cleanup/recover/rebase, fault, attach and vacuum-roundtrip
// tests run on Windows since the s3:///path DSN form is supported.
const windowsBaselineSkips = "TestInterop_OurFsContainer_DBExtractedReadByCLI|TestFile_|TestPager_CorruptFreelist|TestCrossProcessLock|TestKV_"

func run(skip *string, roots []string) error {
	profile, err := os.CreateTemp("", "coverage-gate-*.out")
	if err != nil {
		return err
	}
	profilePath := profile.Name()
	profile.Close()
	defer os.Remove(profilePath)
	defer func() {
		if keepProfile != "" {
			if data, err := os.ReadFile(profilePath); err == nil {
				_ = os.WriteFile(keepProfile, data, 0o644)
			}
		}
	}()

	args := []string{"test", "-count=1", "-timeout=30m", "-coverpkg", "./...", "-coverprofile", profilePath}
	if *skip != "" {
		args = append(args, "-skip", *skip)
	}
	args = append(args, roots...)
	cmd := exec.Command("go", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go test run failed: %w", err)
	}

	perPackage, total, err := parseProfile(profilePath)
	if err != nil {
		return err
	}

	var names []string
	for name := range floors {
		names = append(names, name)
	}
	sort.Strings(names)

	fmt.Println("\n=== statement coverage (whole-suite attribution) ===")
	failed := false
	for _, name := range names {
		stats, ok := perPackage[name]
		floor := floors[name]
		if !ok || stats.total == 0 {
			fmt.Printf("  %-18s %8s  floor %3.0f%%  MISSING\n", name, "-", floor)
			failed = true
			continue
		}
		pct := 100.0 * float64(stats.covered) / float64(stats.total)
		status := "ok"
		if pct+1e-9 < floor {
			status = "FAIL"
			failed = true
		}
		fmt.Printf("  %-18s %5.1f%% (%d/%d)  floor %3.0f%%  %s\n", name, pct, stats.covered, stats.total, floor, status)
	}
	totalPct := 100.0 * float64(total.covered) / float64(total.total)
	status := "ok"
	if totalPct+1e-9 < totalFloor {
		status = "FAIL"
		failed = true
	}
	fmt.Printf("  %-18s %5.1f%% (%d/%d)  floor %3.0f%%  %s\n", "total", totalPct, total.covered, total.total, totalFloor, status)
	if failed {
		return fmt.Errorf("coverage floors not met")
	}
	fmt.Println("=== coverage-gate passed ===")
	return nil
}

type stats struct {
	covered int
	total   int
}

// parseProfile groups a go cover profile by package. The package key uses
// the two top-level path segments, with three for sql/* (sql/lexer,
// sql/parser, sql/analyzer).
func parseProfile(path string) (map[string]stats, stats, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, stats{}, err
	}
	defer file.Close()

	perPackage := map[string]stats{}
	total := stats{}
	// go test appends one profile per test binary when several packages
	// run, so the same block appears once per binary. Merge per block id
	// (file:location) with max count: a block is covered if any test binary
	// executed it (mode:set semantics).
	type block struct {
		stmts int
		count int
		pkg   string
	}
	blocks := map[string]block{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, "mode:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		stmts, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		count, err := strconv.Atoi(fields[2])
		if err != nil {
			continue
		}
		// fields[0] is "path/file.go:start.col,end.col" in the profile format.
		id := fields[0]
		merged := blocks[id]
		if count > merged.count {
			merged.count = count
		}
		if merged.stmts == 0 {
			merged.stmts = stmts
			merged.pkg = packageName(strings.SplitN(id, ":", 2)[0])
		}
		blocks[id] = merged
	}
	for _, b := range blocks {
		if b.pkg == "" {
			continue
		}
		s := perPackage[b.pkg]
		s.total += b.stmts
		if b.count > 0 {
			s.covered += b.stmts
		}
		perPackage[b.pkg] = s
		total.total += b.stmts
		if b.count > 0 {
			total.covered += b.stmts
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, stats{}, err
	}
	return perPackage, total, nil
}

var packageRe = regexp.MustCompile(`^github[.]com/eslizn/cbs/(.+?)/[^/]+[.]go$`)

func packageName(file string) string {
	m := packageRe.FindStringSubmatch(filepath.ToSlash(file))
	if m == nil {
		return ""
	}
	rel := m[1]
	parts := strings.Split(rel, "/")
	if parts[0] == "sql" && len(parts) >= 3 {
		return strings.Join(parts[:3], "/")
	}
	if len(parts) >= 2 {
		return strings.Join(parts[:2], "/")
	}
	return rel
}
