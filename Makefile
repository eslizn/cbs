# CBS — Cloud Backed SQLite
# ==========================
.PHONY: all build install test test-race orm-integration vet fmt fmtcheck staticcheck govulncheck coverage-gate clean cgoimportcheck
.PHONY: bench bench-driver bench-vfs bench-format bench-wal bench-resource bench-mem
.PHONY: benchcmp compatibility-perf-gate
.PHONY: stress stress-batch-insert
.PHONY: fuzz fuzz-short fuzz-long
.PHONY: ci help changed-coverage-gate compatibility-release-gate

# ---- Default ----
.DEFAULT_GOAL := help

help:
	@echo "CBS — Cloud Backed SQLite"
	@echo ""
	@echo "  Development:"
	@echo "    make build               build the unified cbs binary"
	@echo "    make install             go install ./cmd/..."
	@echo "    make test                run unit tests"
	@echo "    make test-race           run tests with race detector"
	@echo "    make orm-integration     run GORM + ent database/sql integration tests"
	@echo "    make vet                 go vet"
	@echo "    make fmt                 gofmt -s -w"
	@echo "    make fmtcheck            check formatting (CI)"
	@echo "    make staticcheck         static analysis"
	@echo "    make clean               remove test/bench artifacts"
	@echo "    make ci                  full CI pipeline"
	@echo "    make coverage-gate       run the coverage gate"
	@echo ""
	@echo "  Benchmarks (Go native testing.B):"
	@echo "    make bench               all native benchmarks (driver+vfs+format)"
	@echo "    make bench-driver        e2e INSERT/SELECT benchmarks"
	@echo "    make bench-vfs           VFS ReadAt throughput"
	@echo "    make bench-format        varint decode microbenchmarks"
	@echo "    make bench-wal           WAL snapshot/index benchmarks"
	@echo "    make bench-resource      cache bounds + WAL write amplification"
	@echo "    make bench-mem           benchmarks with memory alloc stats"
	@echo ""
	@echo "  Cross-Driver Comparison:"
	@echo "    make benchcmp            CBS vs modernc vs ncruces (3 drivers + report)"
	@echo ""
	@echo "  Stress & Fuzz:"
	@echo "    make stress              batch insert stress tests"
	@echo "    make fuzz                30s per fuzz target (default)"
	@echo "    make fuzz-short          10s per target (CI PR)"
	@echo "    make fuzz-long           1h per target (nightly)"
	@echo ""
	@echo "  Options:"
	@echo "    BENCHTIME=2s             set benchmark duration"
	@echo "    BENCHCOUNT=5             collect five samples for benchcmp"
	@echo "    BENCHFLAGS=\"-bench Insert -benchtime=200x\"  custom bench flags"

all: build vet test

# ---- Build ----
ifeq ($(OS),Windows_NT)
OUT := cbs.exe
else
OUT := cbs
endif

build:
	go build -o $(OUT) ./cmd/cbs

install:
	go install ./cmd/...

clean:
	go clean -testcache
	go run ./internal/tools/makeclean

# ---- Test ----
test:
	go test -count=1 -timeout=2m ./...
	go -C integration/orm test -count=1 -timeout=5m ./...

test-race:
	go run ./internal/tools/runenv CGO_ENABLED=1 go test -race -count=1 -timeout=30m ./...
	go run ./internal/tools/runenv CGO_ENABLED=1 go -C integration/orm test -race -count=1 -timeout=10m ./...

orm-integration:
	go run ./internal/tools/runenv CGO_ENABLED=1 go -C integration/orm test -count=1 -timeout=5m ./...

# ---- Lint ----
fmt:
	gofmt -s -w .

fmtcheck:
	go run ./internal/tools/fmtcheck

vet:
	go vet ./...
	go -C integration/orm vet ./...
	go -C benchcmp vet ./...

staticcheck:
	staticcheck -checks=all,-U1000,-ST1000,-ST1003,-ST1020,-ST1022,-ST1023,-S1001,-S1002,-S1011,-S1016,-S1017,-S1021,-SA1012,-SA1019,-SA4004,-SA4006,-SA4010,-SA4026,-SA6005,-SA9003,-SA9004 ./...

govulncheck:
	go run ./internal/tools/runenv GOTOOLCHAIN=go1.26.12+auto govulncheck -scan symbol ./...

coverage-gate:
	go run ./internal/tools/coveragegate

changed-coverage-gate:
	go run ./internal/tools/changedcoverage -base $(CHANGED_COVERAGE_BASE)

# ---- CI pipeline (matches .github/workflows/ci.yml) ----
ci: fmtcheck vet build test-race coverage-gate fuzz-short changed-coverage-gate compatibility-release-gate compatibility-perf-gate staticcheck govulncheck cgoimportcheck
	@echo "=== CI: all checks passed ==="

cgoimportcheck:
	go run ./internal/tools/cgoimportcheck

# ============================================================================
# Benchmarks (Go native testing.B)
# ============================================================================
# Usage:
#   make bench                       # all native benchmarks
#   make bench BENCHTIME=2s          # longer benchtime
#   make bench-driver BENCHFLAGS="-bench Insert -benchtime=200x"  # pin iterations

BENCHTIME ?= 1s
BENCHCOUNT ?= 1
BENCHFLAGS ?= -run=NONE -bench=. -benchtime=$(BENCHTIME) -count=1
BENCHCMP_DIR ?= tmp/benchcmp/results
CHANGED_COVERAGE_BASE ?= HEAD~1

bench: bench-driver bench-vfs bench-format bench-wal

bench-driver:
	go test $(BENCHFLAGS) ./driver/

bench-vfs:
	go test $(BENCHFLAGS) ./vfs/cbs/

bench-format:
	go test $(BENCHFLAGS) ./engine/format/

bench-wal:
	go test $(BENCHFLAGS) ./engine/wal/

# Resource evidence: bounded resident page-cache tests plus portable WAL
# physical/logical byte accounting.
bench-resource:
	go test -run "TestPageCache.*Budget|TestPageCache.*Accounting" -count=1 ./engine/pager/
	go test -run=NONE -bench BenchmarkFile_AppendCommitWriteAmplification -benchmem -benchtime=$(BENCHTIME) -count=1 ./engine/wal/

# Benchmarks with memory allocation stats (-benchmem).
bench-mem:
	go test -run=NONE -bench=. -benchmem -benchtime=$(BENCHTIME) -count=1 ./driver/ ./vfs/cbs/ ./engine/format/ ./engine/wal/

# ============================================================================
# Cross-driver comparison (CBS vs modernc vs ncruces)
# ============================================================================
# Each comparison driver runs in its own test package/process to avoid
# database/sql registration conflicts. Runs all 3 drivers then prints a report.
#
# Usage:
#   make benchcmp                 # all 3 drivers + report
#   make benchcmp BENCHTIME=2s    # longer benchtime
#   make benchcmp BENCHCOUNT=5    # report the median of five samples

benchcmp:
	go run ./internal/tools/benchcmp -benchtime $(BENCHTIME) -count $(BENCHCOUNT) -output $(BENCHCMP_DIR)
	go run ./internal/tools/benchcmpreport -input $(BENCHCMP_DIR)

compatibility-perf-gate: benchcmp
	go run ./internal/tools/compatibilityperfgate -input $(BENCHCMP_DIR) -baseline benchcmp/baseline.json

compatibility-release-gate:
	go test ./internal/conformance/manifest -count=1
	go run ./internal/tools/compatibilityreleasegate

# ============================================================================
# Stress tests
# ============================================================================
# Batch insert stress (correctness / edge-case coverage).
# Requires -short=false because these are heavy tests skipped by default.
#
# Usage:
#   make stress                       # all stress tests
#   make stress-batch-insert          # only batch insert stress

stress: stress-batch-insert

stress-batch-insert:
	go test -run TestBatchInsertStress -short=false -count=1 -timeout=10m ./driver/

# ============================================================================
# Fuzz testing
# ============================================================================
# Usage:
#   make fuzz                         # 30s per target (default)
#   make fuzz-short                   # 10s per target (CI PR check)
#   make fuzz-long                    # 1h per target (nightly deep fuzz)

FUZZTIME ?= 30s

fuzz:
	go run ./internal/tools/fuzzgate -fuzztime $(FUZZTIME)

fuzz-short:
	go run ./internal/tools/fuzzgate -fuzztime 10s

fuzz-long:
	go run ./internal/tools/fuzzgate -fuzztime 1h
