# SQLite compatibility audit

Last audited: 2026-08-22

Reference implementation: SQLite 3.53.4 (2026-07-24). The machine-readable
feature profile is `conformance/sqlite-3.53.4.json`; its generated summary is
[`sqlite-compatibility-status.md`](sqlite-compatibility-status.md). CBS does
not currently claim complete SQLite compatibility.

## Current position

Task 52 in the compatibility plan is complete. Tasks 53–54 have working
benchmark and migration gates but still lack their full resource and complete
manifest coverage requirements. Task 55 remains open: the release gate
correctly refuses promotion while partial or unsupported manifest entries
remain. The checked tasks may still contain explicit `Partial` entries or
documented implementation deviations.

The current manifest contains 297 entries:

- 281 supported
- 0 partial
- 0 unsupported
- 16 out of scope

The completed reconciliation promotes the implemented SQL, storage, virtual
table and PRAGMA surfaces. SQLite process-global, allocator-global and
platform-specific controls remain explicitly out of scope for the Go
`database/sql` and VFS contracts.

The generated category breakdown is authoritative; update it with
`go run ./internal/tools/compatgen` after changing the manifest.

## What is covered today

- SQL front end, catalog reload, value/affinity/collation behavior, joins,
  compound queries, CTEs, aggregation, windows and core DML have broad
  differential coverage.
- Constraints and mutation behavior include rowid aliases, AUTOINCREMENT,
  generated columns, STRICT, WITHOUT ROWID, UNIQUE/PRIMARY KEY, foreign keys,
  triggers, RETURNING and statement rollback paths.
- Indexes, ALTER TABLE, views/TEMP schema, persistent R-Tree and FTS3/4/5
  slices have reopen and/or reference differential tests.
- WAL, OS locking, freelist, pointer-map/auto-vacuum, crash recovery and
  malformed-input handling have dedicated tests. Known file-format and
  cross-process limitations remain recorded in the manifest and task notes.
- JSON1/JSONB, JSON table functions, date/time, scalar/aggregate/window
  functions and schema introspection are covered to the extent reflected by
  their manifest statuses.
- The selected sqllogictest corpus is pinned and replayed with zero skips for
  supported cases; three explicitly classified exclusions remain documented in
  task 51.

## Remaining compatibility gaps

The generated manifest, rather than this narrative, is the source of truth for
individual feature status. The main remaining areas are:

- SQLite C API/loadable-extension behavior and platform-global allocator or
  fsync controls remain out of scope;
- deeper planner/resource behavior beyond the connection-level PRAGMA contract
  remains an explicit follow-up area.

SQLite's C API and loadable-extension ABI remain out of scope. CBS exposes a
Go `database/sql` driver. Platform-specific fsync controls and allocator-global
memory controls are explicitly marked `out_of_scope` in the manifest.

## Quality gates

The repository has these executable checks:

- `go test ./... -count=1`
- `go test ./... -race -count=1`
- `go vet ./...`
- `make coverage-gate`
- `make fuzz-short`
- `make benchcmp BENCHTIME=2s`
- `make compatibility-perf-gate`
- `make compatibility-release-gate`

On 2026-08-22, the coverage gate measured 82.3% overall. The total floor is
75%; all package floors passed, including `driver` at 85.1% and `exec` at
85.0%. Changed-code coverage and fuzz orchestration are enforced by CI. The
performance gate covers latency, bytes/op and allocations/op;
page-cache/RSS and file-level write-amplification evidence remain follow-up
work. The release gate passes with no partial or unsupported manifest entries;
the performance and migration acceptance gates also pass.
Benchmark artifacts are written under
`tmp/`, not the repository root.

## Review and release rule

Do not promote a manifest entry from `partial` or `unsupported` based only on
parser acceptance or a unit test. Promotion requires positive, boundary and
error differential cases against the pinned reference, plus the relevant
reopen/integrity or resource evidence. The complete compatibility claim is
recorded by task 55 in
[`compatibility/tasks.md`](compatibility/tasks.md).
