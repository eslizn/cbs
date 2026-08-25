# SQLite 3.53.4 Compatibility Requirements

Status: complete — the declared profile and release gates pass.

Last reviewed: 2026-08-25

## 1. Objective

CBS shall provide a Go `database/sql` database engine whose documented SQL,
database-file, transaction, WAL and VFS behavior is compatible with SQLite
3.53.4 for the feature profile defined below. Compatibility means matching
observable results, storage effects, transaction atomicity and error classes;
merely accepting syntax is not compatibility.

## 2. Compatibility profile

The reference implementation shall be the official SQLite 3.53.4 release with:

- SQLite core SQL language and core scalar, aggregate, window and date/time
  functions;
- built-in JSON1 and JSONB behavior;
- FTS3, FTS4, FTS5 and R-Tree enabled;
- URI filenames, WAL and the standard pragmas applicable to an embedded engine;
- SQLite 3.53 additions, including ALTER TABLE constraint changes and
  `REINDEX EXPRESSIONS`.

The following are outside this project:

- binary compatibility with SQLite's C API and loadable-extension ABI;
- SQLite CLI presentation commands such as `.mode` and `.dump`;
- optional extensions not named above, including ICU, Geopoly, Session,
  dbstat/dbpage, CSV and third-party extensions;
- byte-for-byte equality of error messages where `database/sql` cannot expose
  the equivalent SQLite extended result code. Error category, timing and
  transaction effect remain in scope.

## 3. User stories

1. As an application developer, I can replace an SQLite 3.53.4 database
   connection with CBS without changing supported SQL or observing different
   committed data.
2. As an operator, I can open a database alternately with CBS and official
   SQLite without corruption, lost commits or stale WAL reads.
3. As a maintainer, I can see the exact conformance status of every feature and
   reproduce every compatibility result in CI.
4. As a performance-sensitive user, I receive compatibility improvements
   without unbounded memory growth or unexplained material regressions.

## 4. Functional requirements

### R1. Feature manifest and reference implementation

- The repository shall contain a machine-readable manifest covering every
  statement family, grammar branch, pragma, built-in function and enabled
  virtual-table feature in the compatibility profile.
- Every manifest entry shall be one of `unsupported`, `partial` or `supported`.
- An entry shall become `supported` only after result-and-error differential
  tests pass against the pinned SQLite 3.53.4 reference runner without skips.
- The engine shall not report an SQLite library version it does not implement.

### R2. SQL grammar and semantic analysis

- When input is valid under the compatibility profile, the parser shall produce
  an AST that preserves all behaviorally relevant clauses instead of discarding
  them.
- When input is invalid, the parser or analyzer shall reject it without panic,
  infinite recursion or silent clause loss.
- The analyzer shall implement SQLite name resolution, alias visibility,
  affinity, collation and ambiguity rules for SELECT, DML, DDL, subqueries,
  compounds, CTEs, triggers and index expressions.
- JOIN operands shall support tables, views, virtual tables, table-valued
  functions and parenthesized/subquery sources in every SQLite-valid position.

### R3. Schema and constraint behavior

- When a table is created or altered, CBS shall preserve and enforce PRIMARY
  KEY, INTEGER PRIMARY KEY rowid aliasing, UNIQUE, NOT NULL, CHECK, DEFAULT,
  COLLATE, FOREIGN KEY and generated-column definitions with SQLite-compatible
  conflict handling.
- AUTOINCREMENT shall maintain SQLite-compatible `sqlite_sequence` behavior,
  including rollback, deletion and maximum-rowid cases.
- STRICT tables shall enforce the permitted type names and lossless coercion
  rules.
- WITHOUT ROWID tables shall use compatible key ordering, storage layout,
  uniqueness and query behavior rather than a rowid-table approximation.
- ALTER TABLE rename/add/drop/constraint operations shall update or reject all
  dependent schema objects under SQLite 3.53.4 rules and shall rebuild stored
  rows atomically when required.

### R4. Indexes, views and triggers

- CBS shall create, maintain and use simple, unique, partial, expression and
  collated indexes across INSERT, UPDATE, DELETE, REPLACE, UPSERT and ALTER.
- REINDEX and `REINDEX EXPRESSIONS` shall rebuild the correct index set and
  preserve transaction atomicity.
- Views shall implement SQLite column naming, dependency and TEMP-schema rules.
- Triggers shall support BEFORE, AFTER and INSTEAD OF; INSERT, UPDATE and DELETE;
  UPDATE OF, WHEN, OLD/NEW, multi-statement bodies, RAISE and recursive-trigger
  behavior defined by the relevant pragmas.

### R5. Query and DML execution

- SELECT shall match SQLite for joins, correlated and uncorrelated subqueries,
  compound chains, recursive/non-recursive CTEs, aggregation, DISTINCT,
  ordering, limits and complete window frame/exclusion behavior.
- Expressions shall match SQLite for NULL/three-valued logic, affinity and
  numeric coercion, integer overflow, collation, pattern matching, CASE,
  short-circuit evaluation, parameters and error propagation.
- INSERT, UPDATE and DELETE shall match SQLite for conflict algorithms, UPSERT,
  RETURNING, ORDER/LIMIT where enabled, triggers, generated columns and all
  constraint interactions.
- Statement failure shall leave the transaction and prior statement effects in
  the same state as the reference implementation.

### R6. Transactions and connection state

- BEGIN DEFERRED, IMMEDIATE and EXCLUSIVE shall have SQLite-compatible lock
  acquisition and failure timing.
- SAVEPOINT, RELEASE and ROLLBACK TO shall implement nesting, name resolution,
  rollback scope and interaction with outer transactions.
- `last_insert_rowid()`, `changes()` and `total_changes()` shall be isolated per
  physical `database/sql` connection and shall follow trigger and rollback
  rules.
- Cancellation, connection close and failed commit shall not leak locks or leave
  partially applied state.

### R7. Utility statements and pragmas

- PRAGMA query and assignment forms shall implement every pragma applicable to
  the compatibility profile, with correct connection/database scope,
  transaction restrictions and result schemas.
- VACUUM and VACUUM INTO shall rebuild databases atomically and implement
  page-size, auto-vacuum, reserve-byte and destination safety rules applicable
  to SQLite 3.53.4.
- ANALYZE shall populate and consume compatible planner statistics.
- EXPLAIN and EXPLAIN QUERY PLAN shall return stable SQLite-compatible result
  schemas and semantically equivalent plan information; exact VDBE opcode
  identity is not required because CBS is not a VDBE implementation.
- ATTACH and DETACH shall implement schema scoping, transaction and locking
  behavior across attached databases.

### R8. Built-in functions and extensions

- Core scalar, aggregate, window and date/time functions shall match result
  storage class, value, NULL behavior, short-circuit behavior and errors for the
  reference implementation's documented input domain.
- JSON1/JSONB functions, operators, aggregates and table-valued functions shall
  match SQLite 3.53.4, including malformed-input and JSON5 handling.
- FTS3/4/5 and R-Tree tables shall be persistent, transaction-aware,
  planner-integrated and file-interoperable for the enabled profile.
- Extension behavior shall survive close/reopen, WAL recovery, VACUUM and
  concurrent readers.

### R9. File format, pager, WAL and VFS

- CBS shall read and write every SQLite database-file structure required by the
  compatibility profile, including overflow, freelist, pointer-map and
  WITHOUT ROWID/index b-trees.
- The pager cache shall have a configurable bounded memory policy and shall not
  retain an unbounded number of visited pages.
- The local VFS shall use OS-backed locks compatible with SQLite's locking
  protocol across processes.
- Read-only and read/write connections shall discover and read live WAL state
  coherently and shall checkpoint/reset WAL without stale frame references.
- Crash-recovery tests shall demonstrate atomic commit and database integrity at
  every injected write, sync, rename and manifest-publication failure point.

## 5. Quality requirements

### R10. Conformance tests

- CI shall run the feature manifest against the pinned reference runner and fail on any
  result, storage class, row ordering where defined, error category or final
  database-state mismatch.
- Conformance tests shall not ignore errors, conditionally omit assertions or
  skip a claimed-supported feature.
- Public SQLite test cases and sqllogictest-style workloads applicable to the
  Go API shall be included with pinned provenance and licenses.
- Tests shall include multi-process locking/WAL, crash recovery, corruption,
  limits, cancellation, OOM/fault injection and reopen interoperability.
- `go test ./...`, `go test ./... -race`, `go vet ./...` and `go build ./...`
  shall pass.

### R11. Coverage gates

- Parser, analyzer, executor, sorter, pager, WAL, OS VFS and virtual-table
  packages shall each have an enforced statement-coverage floor agreed in the
  design, with no package at 0%.
- Every supported manifest entry shall have at least one positive differential
  case, one boundary case and one invalid/error case regardless of line
  coverage.
- Changed code shall not reduce repository or package coverage without an
  explicitly documented exception.

### R12. Performance and resource use

- The design shall define representative memory/file/CBS benchmarks and allowed
  regression thresholds before implementation begins.
- No compatibility change shall introduce unbounded cache or per-query memory
  growth.
- A change exceeding an agreed latency, allocation or database-size threshold
  shall include a profile and an accepted trade-off in the task record.
- Benchmark comparison shall run CBS, modernc and ncruces in isolated processes
  with the same schema, data and operation semantics.

### R13. Documentation and release claim

- README and package documentation shall only claim features marked supported
  by the manifest.
- Known incompatibilities and migration risks shall remain public until their
  differential gates pass.
- A release shall not claim complete SQLite 3.53.4 profile compatibility until
  every in-scope manifest entry is supported and all required gates pass.

## 6. Delivery constraints

- Work shall be delivered as reviewable vertical slices that keep the repository
  buildable and preserve on-disk compatibility after each slice.
- Data-format changes shall include forward/backward interoperability and
  rollback tests before being used by default.
- Existing user changes in the worktree shall be preserved.
- The implementation plan shall prioritize data corruption, false-success and
  transaction-isolation risks before syntax breadth or optimizer work.

## 7. Acceptance of the complete program

The program is complete only when all in-scope manifest entries are supported,
all reference-comparison and quality gates pass without skips, cross-process/crash tests show
no corruption, resource bounds are enforced, and the documentation accurately
describes the resulting compatibility profile.
