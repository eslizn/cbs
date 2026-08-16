// Command benchcmp runs the three comparison drivers in isolated test
// processes and stores their outputs for benchcmp-report.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

type benchmark struct {
	name string
	pkg  string
	args []string
}

func main() {
	benchtime := flag.String("benchtime", "1s", "benchmark duration")
	output := flag.String("output", "tmp/benchcmp/results", "output directory")
	flag.Parse()
	if err := os.MkdirAll(*output, 0o755); err != nil {
		fatal(err)
	}
	benchmarks := []benchmark{
		{name: "cbs", pkg: "./driver/", args: []string{"-tags", "cbs", "-bench", "BenchmarkCBS"}},
		{name: "modernc", pkg: "./benchcmp/modernc/", args: []string{"-bench", "BenchmarkModernc"}},
		{name: "ncruces", pkg: "./benchcmp/ncruces/", args: []string{"-bench", "BenchmarkNcruces"}},
	}
	for _, bench := range benchmarks {
		path := filepath.Join(*output, bench.name+".txt")
		file, err := os.Create(path)
		if err != nil {
			fatal(err)
		}
		args := []string{"test", "-run=^$", "-benchmem"}
		args = append(args, bench.args...)
		args = append(args, "-benchtime="+*benchtime, "-count=1", bench.pkg)
		cmd := exec.Command("go", args...)
		cmd.Stdout = io.MultiWriter(os.Stdout, file)
		cmd.Stderr = io.MultiWriter(os.Stderr, file)
		fmt.Printf("=== %s (%s) ===\n", bench.name, *benchtime)
		err = cmd.Run()
		closeErr := file.Close()
		if err != nil {
			fatal(fmt.Errorf("%s benchmark: %w", bench.name, err))
		}
		if closeErr != nil {
			fatal(closeErr)
		}
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "benchcmp:", err)
	os.Exit(1)
}
