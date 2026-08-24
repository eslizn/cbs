package benchshared

import (
	"os"
	"runtime/pprof"
	"testing"
)

// ProfiledLoop runs a benchmark loop while optionally writing loop-only CPU
// and heap profiles. The environment variables are intentionally opt-in so
// normal benchmark runs retain the standard testing.B behavior:
// CBS_BENCH_CPU_PROFILE and CBS_BENCH_HEAP_PROFILE.
//
// The setup performed by the benchmark must happen before calling this
// helper. Consequently the generated profiles attribute samples to the
// measured operation rather than database seeding or schema creation.
func ProfiledLoop(b *testing.B, operation func()) {
	b.Helper()
	var cpuFile *os.File
	if path := os.Getenv("CBS_BENCH_CPU_PROFILE"); path != "" {
		var err error
		cpuFile, err = os.Create(path)
		if err != nil {
			b.Fatal(err)
		}
		if err := pprof.StartCPUProfile(cpuFile); err != nil {
			_ = cpuFile.Close()
			b.Fatal(err)
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		operation()
	}
	b.StopTimer()

	if cpuFile != nil {
		pprof.StopCPUProfile()
		if err := cpuFile.Close(); err != nil {
			b.Fatal(err)
		}
	}
	if path := os.Getenv("CBS_BENCH_HEAP_PROFILE"); path != "" {
		file, err := os.Create(path)
		if err != nil {
			b.Fatal(err)
		}
		if err := pprof.Lookup("heap").WriteTo(file, 0); err != nil {
			_ = file.Close()
			b.Fatal(err)
		}
		if err := file.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
