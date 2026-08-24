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
	Driver      string
	Name        string
	NsPerOp     float64
	BytesPerOp  float64
	AllocsPerOp float64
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
			// Parse: BenchmarkName-N    N    ns/op    B/op    allocs/op
			if !strings.HasPrefix(line, "Benchmark") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 7 {
				continue
			}
			// fields[0] = "BenchmarkName-N", fields[1] = N, fields[2] = ns/op,
			// fields[4] = B/op, fields[6] = allocs/op.
			name := strings.Split(fields[0], "-")[0] // strip -N suffix
			nsPerOp, err := strconv.ParseFloat(fields[2], 64)
			if err != nil {
				continue
			}
			bytesPerOp, err := strconv.ParseFloat(fields[4], 64)
			if err != nil {
				continue
			}
			allocsPerOp, err := strconv.ParseFloat(fields[6], 64)
			if err != nil {
				continue
			}
			allResults = append(allResults, benchResult{
				Driver:      driver,
				Name:        strings.TrimPrefix(name, "Benchmark"),
				NsPerOp:     nsPerOp,
				BytesPerOp:  bytesPerOp,
				AllocsPerOp: allocsPerOp,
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

	// Build map: scenario name → driver → all sampled results.
	// Strip driver prefix from benchmark names for cross-driver matching.
	byName := make(map[string]map[string][]benchResult)
	for _, r := range allResults {
		key := stripDriverPrefix(r.Name)
		if byName[key] == nil {
			byName[key] = make(map[string][]benchResult)
		}
		byName[key][r.Driver] = append(byName[key][r.Driver], r)
	}

	// Rows sorted by name.
	var names []string
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)

	printLatencyTable(driverList, names, byName)
	printAllocationTable(driverList, names, byName)
}

func printLatencyTable(drivers, names []string, byName map[string]map[string][]benchResult) {
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	headers := []string{"Scenario"}
	for _, driver := range drivers {
		headers = append(headers, short(driver)+" (median ns/op)")
	}
	fmt.Fprintln(tw, strings.Join(headers, "\t"))
	for _, name := range names {
		row := []string{formatBenchName(name)}
		for _, driver := range drivers {
			if samples := byName[name][short(driver)]; len(samples) > 0 {
				row = append(row, formatNs(medianNs(samples)))
			} else {
				row = append(row, "—")
			}
		}
		fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	tw.Flush()
}

func printAllocationTable(drivers, names []string, byName map[string]map[string][]benchResult) {
	fmt.Println()
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	headers := []string{"Scenario"}
	for _, driver := range drivers {
		headers = append(headers, short(driver)+" (median B/op; allocs/op)")
	}
	fmt.Fprintln(tw, strings.Join(headers, "\t"))
	for _, name := range names {
		row := []string{formatBenchName(name)}
		for _, driver := range drivers {
			if samples := byName[name][short(driver)]; len(samples) > 0 {
				row = append(row, fmt.Sprintf("%.0f; %.0f", medianBytes(samples), medianAllocs(samples)))
			} else {
				row = append(row, "—")
			}
		}
		fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	tw.Flush()
}

func medianNs(samples []benchResult) float64 {
	return median(samples, func(r benchResult) float64 { return r.NsPerOp })
}

func medianBytes(samples []benchResult) float64 {
	return median(samples, func(r benchResult) float64 { return r.BytesPerOp })
}

func medianAllocs(samples []benchResult) float64 {
	return median(samples, func(r benchResult) float64 { return r.AllocsPerOp })
}

func median(samples []benchResult, metric func(benchResult) float64) float64 {
	values := make([]float64, len(samples))
	for i, sample := range samples {
		values[i] = metric(sample)
	}
	sort.Float64s(values)
	middle := len(values) / 2
	if len(values)%2 == 1 {
		return values[middle]
	}
	return (values[middle-1] + values[middle]) / 2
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
