// Command benchcmp-report reads go-test -bench output files and prints a
// side-by-side comparison table.
//
// Usage: go run ./internal/tools/benchcmpreport -input <dir-with-bench-output-files>
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
)

type benchResult struct {
	Driver  string
	Name    string
	NsPerOp float64
}

func main() {
	inputDir := flag.String("input", "tmp/benchcmp/results", "directory containing benchmark output .txt files")
	flag.Parse()

	entries, err := os.ReadDir(*inputDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading %s: %v\n", *inputDir, err)
		os.Exit(1)
	}

	var allResults []benchResult
	drivers := make(map[string]bool)

	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		driver := strings.TrimSuffix(e.Name(), ".txt")
		drivers[driver] = true

		f, err := os.Open(*inputDir + "/" + e.Name())
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := scanner.Text()
			// Parse: BenchmarkName-N    N    ns/op
			if !strings.HasPrefix(line, "Benchmark") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 3 {
				continue
			}
			// fields[0] = "BenchmarkName-N", fields[1] = N, fields[2] = ns/op
			name := strings.Split(fields[0], "-")[0] // strip -N suffix
			nsPerOp, err := strconv.ParseFloat(fields[2], 64)
			if err != nil {
				continue
			}
			allResults = append(allResults, benchResult{
				Driver:  driver,
				Name:    strings.TrimPrefix(name, "Benchmark"),
				NsPerOp: nsPerOp,
			})
		}
		f.Close()
	}

	if len(allResults) == 0 {
		fmt.Println("No benchmark results found.")
		os.Exit(0)
	}

	driverList := sortedSetKeys(drivers)
	if len(driverList) < 2 {
		fmt.Println("Need at least 2 driver results for comparison.")
		os.Exit(0)
	}

	// Build map: scenario name → driver → ns/op.
	// Strip driver prefix from benchmark names for cross-driver matching.
	byName := make(map[string]map[string]float64)
	for _, r := range allResults {
		key := stripDriverPrefix(r.Name)
		if byName[key] == nil {
			byName[key] = make(map[string]float64)
		}
		byName[key][r.Driver] = r.NsPerOp
	}

	// Print human-friendly comparison.
	// Shorten driver names for table.
	shortNames := map[string]string{
		"BenchmarkCBS_":     "CBS",
		"BenchmarkModernc_": "modernc",
		"BenchmarkNcruces_": "ncruces",
	}
	_ = shortNames

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)

	// Header.
	headers := []string{"Scenario"}
	for _, d := range driverList {
		headers = append(headers, short(d)+" (ns/op)")
	}
	if len(driverList) == 2 {
		headers = append(headers, "delta")
	}
	fmt.Fprintln(tw, strings.Join(headers, "\t"))

	// Rows sorted by name.
	var names []string
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		m := byName[name]
		// Extract backend from name: "Insert_Single_memory" → "Insert/Single memory"
		shortName := formatBenchName(name)
		row := []string{shortName}
		var vals []float64
		for _, d := range driverList {
			if v, ok := m[short(d)]; ok {
				row = append(row, formatNs(v))
				vals = append(vals, v)
			} else {
				row = append(row, "—")
			}
		}
		if len(vals) == 2 && vals[0] > 0 && vals[1] > 0 {
			// vals[0] is first driver, vals[1] is second.
			// Delta: how much faster is vals[1] than vals[0]?
			ratio := vals[0] / vals[1]
			if ratio >= 1 {
				row = append(row, fmt.Sprintf("%.1fx slower", ratio))
			} else {
				row = append(row, fmt.Sprintf("%.1fx faster", 1.0/ratio))
			}
		}
		fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	tw.Flush()
}

// stripDriverPrefix removes the driver-specific prefix from a benchmark name.
// "CBS_Insert_Single_memory" → "Insert_Single_memory"
func stripDriverPrefix(name string) string {
	for _, prefix := range []string{"CBS_", "Modernc_", "Ncruces_"} {
		if strings.HasPrefix(name, prefix) {
			return strings.TrimPrefix(name, prefix)
		}
	}
	return name
}

func short(driver string) string {
	switch {
	case strings.Contains(driver, "cbs"):
		return "cbs"
	case strings.Contains(driver, "modernc"):
		return "modernc"
	case strings.Contains(driver, "ncruces"):
		return "ncruces"
	}
	return driver
}

func formatBenchName(name string) string {
	// "Insert_Single_memory" → "Insert/Single memory"
	s := name
	// Replace last _ with space for backend.
	if idx := strings.LastIndexByte(s, '_'); idx != -1 {
		s = s[:idx] + " " + s[idx+1:]
	}
	// Replace remaining _ with /.
	s = strings.ReplaceAll(s, "_", "/")
	return s
}

func formatNs(ns float64) string {
	switch {
	case ns >= 1e9:
		return fmt.Sprintf("%.2fs", ns/1e9)
	case ns >= 1e6:
		return fmt.Sprintf("%.2fms", ns/1e6)
	case ns >= 1e3:
		return fmt.Sprintf("%.1fµs", ns/1e3)
	}
	return fmt.Sprintf("%.0fns", ns)
}

func sortedSetKeys(m map[string]bool) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
