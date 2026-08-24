// Command compatibility-perf-gate checks the CBS benchmark output against a
// checked-in regression baseline. The baseline is intentionally separate from
// modernc/ncruces comparisons: it protects CBS performance across commits
// without treating a different implementation as an absolute target.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type baseline struct {
	MaxRegression float64            `json:"max_regression"`
	Scenarios     map[string]metrics `json:"scenarios"`
}

type metrics struct {
	NsPerOp     float64 `json:"ns_per_op"`
	BytesPerOp  float64 `json:"bytes_per_op"`
	AllocsPerOp float64 `json:"allocs_per_op"`
}

func main() {
	input := flag.String("input", "tmp/benchcmp/results", "benchmark output directory")
	baselinePath := flag.String("baseline", "benchcmp/baseline.json", "baseline JSON")
	flag.Parse()
	var b baseline
	data, err := os.ReadFile(*baselinePath)
	if err != nil {
		fatal(err)
	}
	if err := json.Unmarshal(data, &b); err != nil {
		fatal(err)
	}
	if b.MaxRegression <= 1 {
		fatal(fmt.Errorf("max_regression must be greater than 1"))
	}
	actual, err := readCBS(filepath.Join(*input, "cbs.txt"))
	if err != nil {
		fatal(err)
	}
	failed := false
	for name, base := range b.Scenarios {
		value, ok := actual[name]
		if !ok {
			fmt.Printf("MISSING %s\n", name)
			failed = true
			continue
		}
		ratio := value.NsPerOp / base.NsPerOp
		bytesRatio := value.BytesPerOp / base.BytesPerOp
		allocsRatio := value.AllocsPerOp / base.AllocsPerOp
		status := "ok"
		if ratio > b.MaxRegression || bytesRatio > b.MaxRegression || allocsRatio > b.MaxRegression {
			status = "FAIL"
			failed = true
		}
		fmt.Printf("%-32s ns %.0f (%.2fx)  B %.0f (%.2fx)  allocs %.0f (%.2fx)  %s\n",
			name, value.NsPerOp, ratio, value.BytesPerOp, bytesRatio, value.AllocsPerOp, allocsRatio, status)
	}
	if failed {
		fatal(fmt.Errorf("performance regression gate failed"))
	}
	fmt.Println("compatibility-perf-gate: passed")
}

func readCBS(path string) (map[string]metrics, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	samples := make(map[string][]metrics)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 7 || !strings.HasPrefix(fields[0], "BenchmarkCBS_") {
			continue
		}
		name := strings.Split(fields[0], "-")[0]
		ns, err := strconv.ParseFloat(fields[2], 64)
		bytes, bytesErr := strconv.ParseFloat(fields[4], 64)
		allocs, allocsErr := strconv.ParseFloat(fields[6], 64)
		if err != nil || bytesErr != nil || allocsErr != nil {
			continue
		}
		key := strings.TrimPrefix(name, "BenchmarkCBS_")
		samples[key] = append(samples[key], metrics{NsPerOp: ns, BytesPerOp: bytes, AllocsPerOp: allocs})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	results := make(map[string]metrics, len(samples))
	for name, values := range samples {
		results[name] = medianMetrics(values)
	}
	return results, nil
}

func medianMetrics(samples []metrics) metrics {
	return metrics{
		NsPerOp:     median(samples, func(m metrics) float64 { return m.NsPerOp }),
		BytesPerOp:  median(samples, func(m metrics) float64 { return m.BytesPerOp }),
		AllocsPerOp: median(samples, func(m metrics) float64 { return m.AllocsPerOp }),
	}
}

func median(samples []metrics, metric func(metrics) float64) float64 {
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

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "compatibility-perf-gate:", err)
	os.Exit(1)
}
