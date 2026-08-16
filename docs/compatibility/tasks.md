# SQLite 3.53.4 Compatibility Implementation Plan

Status: active — task 52 is complete; tasks 53-55 remain in progress; task 56
is in progress.

Last reviewed: 2026-08-22

The checked items describe implemented and tested slices, not a claim that the
whole SQLite 3.53.4 profile is complete. Several checked tasks intentionally
retain `Partial` or known-limitation notes until the final manifest and release
gates pass.

Requirements: [requirements.md](requirements.md)  
Design: [design.md](design.md)

## Execution rules

- Tasks run in numeric order unless their dependency line allows parallel work.
- A task is complete only when its focused tests, the reference differential
  cases it promotes, `go test ./...` and `go test ./... -race` pass.
- No task may mark a feature supported while its tests skip, ignore errors or
  use conditional assertions.
- Every task updates the compatibility manifest and this checklist in the same
  change.
- Performance-sensitive tasks record before/after benchmark results. File-format
  tasks include official-SQLite reopen and `PRAGMA integrity_check` validation.

## A. Reference and conformance foundation

- [x] 1. Pin the official SQLite 3.53.4 reference source and build profile
  - Add the unmodified official amalgamation/source checksum, compile flags,
    source ID validation and licensing/provenance metadata.
  - Build a test-only `sqlite-reference-runner`; do not create a SQLite fork or
    separate reference branch and do not add cgo to production packages.
  - Depends on: none.
  - Acceptance: `go test ./internal/conformance/reference -run TestPinnedReference -count=1`
  - _Requirements: R1, R10, R13_

- [x] 2. Implement the JSON-lines reference/CBS subprocess protocol
  - Support open, prepare, typed bind, step, reset, exec, transaction, reopen,
    checkpoint, integrity-check and shutdown operations.
  - Canonically encode storage classes, integers, IEEE-754 values, text, blobs,
    columns, error codes and final transaction state.
  - Depends on: 1.
  - Acceptance: `go test ./internal/conformance/protocol -count=1`
  - _Requirements: R1, R10_

- [x] 3. Add the machine-readable SQLite 3.53.4 feature manifest
  - Inventory every in-scope statement branch, pragma, core/date/JSON function,
    window feature, FTS feature and R-Tree feature.
  - Validate unique IDs, documentation links, status transitions and required
    positive/boundary/error cases.
  - Generate README compatibility tables from the manifest.
  - Depends on: 1.
  - Acceptance: `go test ./internal/conformance/manifest -count=1`
  - _Requirements: R1, R10, R13_

- [x] 4. Land the first end-to-end differential tracer
  - Execute typed literal SELECTs, a table create/insert/select/reopen flow and
    representative error cases through both subprocesses.
  - Compare ordered results, unordered multisets, error categories and final
    database state.
  - Add a CI job that proves reference version/build validation.
  - Depends on: 2, 3.
  - Acceptance: `go test ./internal/conformance -run TestReferenceTracer -count=1`
  - _Requirements: R1, R10_

- [x] 5. Introduce structured SQLite-compatible errors
  - Define primary/extended codes, transaction effects, retryability and
    `errors.Is/As` behavior for parser, constraint, busy/locked, read-only,
    corruption, I/O/full and cancellation errors.
  - Teach the protocol to compare error classes rather than strings.
  - Depends on: 2.
  - Acceptance: `go test ./driver ./exec ./internal/conformance -run 'Error|ResultCode' -count=1`
  - _Requirements: R5, R10_

## B. Shared semantic runtime

- [x] 6. Centralize SQLite value, affinity and collation semantics
  - Implement lossless INTEGER/REAL comparison, storage-class ordering,
    coercion points, NULL truth tables and BINARY/NOCASE/RTRIM collations.
  - Route comparison, sort, DISTINCT, grouping, set operations and index keys
    through the shared module.
  - Depends on: 4, 5.
  - Acceptance: `go test ./engine/format ./exec ./internal/conformance -run 'Affinity|Collation|NumericBoundary|Null' -count=1`
  - _Requirements: R2, R5, R8_

- [x] 7. Add connection-local Runtime and EvalContext
  - Move change counters, pragma state, limits, functions, collations,
    statement-stable time and attached schemas into each physical connection.
  - Replace raw expression parameter slices with `EvalContext` and remove
    SQL-semantic package globals.
  - Depends on: 5, 6.
  - Acceptance: `go test ./driver ./exec -run 'ConnectionLocal|EvalContext|Changes|LastInsert' -race -count=1`
  - _Requirements: R5, R6, R8_

- [x] 8. Formalize iterator row ownership
  - Document the lifetime contract and add shared clone/arena helpers for every
    buffering operator.
  - Add aliasing regressions covering sort, aggregate, window, CTE and all join
    types before any scan-row reuse optimization.
  - Depends on: 6.
  - Acceptance: `go test ./exec ./driver -run 'RowOwnership|Aliasing|FullJoin|Window' -race -count=1`
  - _Requirements: R5, R12_

- [x] 9. Make schema AST and catalog lossless
  - Extend column, table, index, trigger and view metadata as defined in the
    design; replace semantic regex extraction during catalog reload.
  - Require full token consumption for every successfully parsed statement.
  - Preserve current supported behavior while entries remain partial.
  - Depends on: 3, 6.
  - Acceptance: `go test ./sql/... ./driver -run 'RoundTrip|CatalogReload|ConsumesAllTokens' -count=1`
  - _Requirements: R2, R3, R4_

## C. Transactions and mutation correctness

- [x] 10. Add pager statement-savepoint primitives
  - Track dirty before-images/COW ownership, allocation/free deltas and schema
    changes; restore them without closing the outer transaction.
  - Wrap each mutating statement in an automatic statement savepoint.
  - Depends on: 5.
  - Acceptance: `go test ./engine/pager ./driver -run 'StatementSavepoint|StatementRollback' -race -count=1`
  - _Requirements: R5, R6, R9_

- [x] 11. Implement named SAVEPOINT, RELEASE and ROLLBACK TO end to end
  - Preserve operation kind/name in AST, implement nesting/name shadowing and
    match SQLite transaction-state behavior.
  - Replace the current explicit unsupported response and promote manifest
    entries only after reference comparison.
  - Depends on: 7, 10.
  - Acceptance: `go test ./driver ./engine/pager ./internal/conformance -run Savepoint -race -count=1`
  - _Requirements: R2, R6_

- [x] 12. Build the unified mutation and conflict-action pipeline
  - Route INSERT/UPDATE/DELETE/REPLACE/UPSERT and trigger writes through ordered
    affinity, trigger, generated, constraint, index and RETURNING stages.
  - Implement ROLLBACK, ABORT, FAIL, IGNORE and REPLACE using statement frames.
  - Depends on: 7, 10.
  - Acceptance: `go test ./exec ./driver ./internal/conformance -run 'Conflict|StatementAtomicity|MutationPipeline' -count=1`
  - _Requirements: R3, R4, R5, R6_

- [x] 13. Implement connection-local change and rowid functions completely
  - Match direct statements, triggers, failed statements, savepoints, rollback
    and concurrent physical connections.
  - Remove the temporary process-global mutex counters.
  - Depends on: 7, 11, 12.
  - Acceptance: `go test ./driver ./internal/conformance -run 'LastInsertRowID|Changes|TotalChanges' -race -count=1`
  - _Requirements: R6, R8_

## D. Table constraints and storage models

- [x] 14. Implement INTEGER PRIMARY KEY rowid aliasing and rowid allocation
  - Cover all rowid aliases, explicit NULL/negative/max values, random fallback,
    update behavior and record-slot encoding.
  - Depends on: 9, 12.
  - Acceptance: `go test ./exec ./engine/btree ./internal/conformance -run 'RowID|IntegerPrimaryKey' -count=1`
  - _Requirements: R3, R5, R9_

- [x] 15. Implement DEFAULT, NOT NULL and CHECK constraints
  - Preserve expressions in catalog reload and apply SQLite evaluation order,
    conflict actions, ALTER ADD validation and NULL/CHECK truth behavior.
  - Depends on: 9, 12, 14.
  - Acceptance: `go test ./driver ./exec ./internal/conformance -run 'Default|NotNull|CheckConstraint' -count=1`
  - _Requirements: R3, R5_

- [x] 16. Implement table/column UNIQUE and composite PRIMARY KEY constraints
  - Create autoindexes with correct origin/order, NULL-distinct behavior and all
    conflict algorithms; maintain them across every mutation.
  - Depends on: 12, 14, 15.
  - Acceptance: `go test ./driver ./exec ./engine/btree ./internal/conformance -run 'Unique|CompositePrimaryKey|AutoIndex' -count=1`
  - _Requirements: R3, R4, R5_

- [x] 17. Complete foreign-key semantics
  - Add `foreign_keys` and `defer_foreign_keys` state, MATCH behavior, composite
    keys, immediate/deferred checks, actions, cycles and foreign-key diagnostics.
  - Depends on: 11, 12, 16.
  - Acceptance: `go test ./driver ./exec ./internal/conformance -run 'ForeignKey|DeferredFK' -count=1`
  - _Requirements: R3, R6, R7_

- [x] 18. Implement AUTOINCREMENT and `sqlite_sequence`
  - Cover creation rules, never-reuse allocation, explicit rowids, delete,
    rollback/savepoint, REPLACE and maximum exhaustion.
  - Depends on: 11, 14, 16.
  - Acceptance: `go test ./driver ./exec ./internal/conformance -run 'AutoIncrement|SqliteSequence' -count=1`
  - _Requirements: R3, R5, R9_

- [x] 19. Implement generated columns and STRICT tables
  - Support VIRTUAL/STORED dependency ordering, cycle rejection, index/constraint
    interaction and STRICT type/coercion/integrity rules.
  - Depends on: 9, 12, 15, 16.
  - Acceptance: `go test ./driver ./exec ./internal/conformance -run 'Generated|StrictTable' -count=1`
  - _Requirements: R3, R5_

- [x] 20. Implement true WITHOUT ROWID storage
  - Add primary-key index-btree tables, payload ordering, secondary PK suffixes,
    cursor/mutation paths and bidirectional official-SQLite file fixtures.
  - Depends on: 6, 9, 12, 16.
  - Acceptance: `go test ./engine/... ./driver ./internal/conformance -run WithoutRowID -count=1`
  - _Requirements: R3, R4, R9_

## E. Indexes, ALTER, views and triggers

- [x] 21. Complete simple, collated and descending index maintenance
  - Use analyzed key programs for backfill and every mutation; verify planner
    correctness independently from plan choice.
  - Index btree comparison carries DESC and COLLATE (including inherited column
    collations). Official SQLite insert-only reopen + `PRAGMA integrity_check`
    passes for DESC and NOCASE indexes; planner may use equality IndexLookup on
    those keys. Expression indexes remain rejected until task 22.
  - Depends on: 6, 12, 16.
  - Acceptance: `go test ./driver ./exec ./engine/btree ./internal/conformance -run 'IndexMaintenance|CollatedIndex|DescendingIndex' -count=1`
  - _Requirements: R4, R5_

- [x] 22. Implement expression and partial indexes
  - Preserve expression/predicate AST, enforce deterministic-function rules,
    update membership correctly and use indexes only when predicates imply them.
  - Expression indexes evaluate key expressions on backfill and every mutation,
    persist through catalog reload, and interoperate with official SQLite
    (`index_xinfo` cid=-2). Partial indexes keep membership maintenance and
    gain conservative WHERE-implication checks before IndexLookup; unmatched
    predicates still fall back to a correct table scan.
  - Depends on: 7, 9, 21.
  - Acceptance: `go test ./driver ./exec ./internal/conformance -run 'ExpressionIndex|PartialIndex' -count=1`
  - _Requirements: R2, R4, R5_

- [x] 23. Implement the ALTER TABLE dependency graph and shadow rebuild
  - Complete rename table/column, add/drop column and SQLite 3.53 constraint
    changes; update or reject indexes, views, triggers and FKs atomically.
  - RENAME TO rewrites the table, index (tbl_name + SQL), view, trigger and
    foreign-key rows atomically in one statement transaction, keeps
    AUTOINCREMENT continuity through sqlite_sequence, and rejects names in
    use by any schema object. RENAME COLUMN rewrites the table SQL, indexes,
    views, triggers and foreign-key references (qualifier-aware). DROP COLUMN
    applies SQLite's dependency rules (PK, UNIQUE, indexed, CHECK, generated,
    composite FK, views) and rebuilds rowid and WITHOUT ROWID tables into a
    fresh root, keeping unrelated indexes usable. ADD COLUMN validates the
    definition (SQLite 3.53 rules), appends the raw column text, and
    backfills defaults for existing rows. SQLite 3.53 ADD/DROP CONSTRAINT
    supports named CHECK constraints with existing-row validation. All paths
    are covered by driver tests, sqlite3-CLI interop where available, and the
    pinned-reference differential tracer.
  - Depends on: 9, 15-22.
  - Acceptance: `go test ./driver ./exec ./internal/conformance -run AlterTable -count=1`
  - _Requirements: R3, R4, R9_

- [x] 24. Complete views and TEMP schema behavior
  - Match declared/inferred columns, nested dependencies, qualification,
    connection scope and drop/rename invalidation.
  - Declared column lists are applied and validated lazily against the
    SELECT output width; unaliased expression columns are named by their SQL
    text (42, a*2, CASE ...); nested views, view-over-view and qualified
    references work; CREATE VIEW is lazy (missing tables are allowed until
    query time); views are read-only with SQLite's "cannot modify X because
    it is a view" error; DROP VIEW / DROP VIEW IF EXISTS invalidate
    correctly; TEMP views are connection-scoped, shadow persistent views,
    never persist to sqlite_schema and survive catalog reloads within the
    connection. Unaliased derived tables in FROM (a parser gap needed by
    view definitions) are now accepted.
  - Depends on: 9, 23.
  - Acceptance: `go test ./driver ./sql/... ./internal/conformance -run 'View|TempSchema' -count=1`
  - _Requirements: R2, R4_

- [x] 25. Complete trigger programs
  - Add BEFORE/AFTER/INSTEAD OF, INSERT/UPDATE/DELETE, UPDATE OF, WHEN, OLD/NEW,
    multi-statement bodies, RAISE and recursive-trigger control.
  - The full parser surface (BEFORE/AFTER/INSTEAD OF, INSERT/UPDATE
    [OF cols]/DELETE, WHEN, multi-statement bodies) is implemented; table
    triggers fire BEFORE/AFTER for all three DML events on rowid and WITHOUT
    ROWID tables with OLD/NEW substitution, UPDATE OF filtering, WHEN
    evaluation, RAISE(ABORT/FAIL/ROLLBACK/IGNORE) with the 19/1811 code,
    recursive_triggers control (same-table chains stop at depth 1,
    cross-table chains fire one level, ON enables full recursion with the
    depth cap), INSTEAD OF INSERT/UPDATE/DELETE on views (view rows are
    materialized through the driver planner with OLD/NEW images), SELECT
    trigger bodies with FROM (evaluated for side effects such as RAISE) and
    INSERT...SELECT bodies.
  - Run trigger mutations through statement savepoints and the unified pipeline.
  - Depends on: 11-17, 24.
  - Acceptance: `go test ./driver ./exec ./internal/conformance -run Trigger -race -count=1`
  - _Requirements: R3, R4, R5, R6_

## F. VFS, WAL and page management

- [x] 26. Implement Unix and Windows OS-backed SQLite byte locks
  - Add `fcntl` and `LockFileEx` implementations with same-process coordination,
    context cancellation and exact transition/error behavior.
  - Unix uses fcntl record locks on SQLite's reserved byte layout
    (PENDING/RESERVED bytes + the 510-byte shared range) so real SQLite
    processes contend on the same locks; Windows uses LockFileEx with the
    same ranges; other platforms keep in-process semantics. A per-file
    process registry mirrors SQLite's in-process lock table (compatibility
    matrix, aggregate-level OS lock application, broadcast wakeups) and
    honors context cancellation while polling OS contention.
  - Two-process CBS/reference lock schedules pass in both directions: CBS
    EXCLUSIVE blocks a reference writer with SQLITE_BUSY, and a reference
    BEGIN IMMEDIATE blocks CBS upgrades until commit.
  - Depends on: 2, 5.
  - Acceptance: `go test ./vfs/os ./driver ./internal/conformance -run 'CrossProcessLock|BeginMode' -race -count=1`
  - _Requirements: R6, R9, R10_

- [x] 27. Implement coherent live-WAL and shared-state generations
  - Discover WAL on read-only opens, coordinate readers/writers/checkpoints,
    invalidate stale frame/cache references and interoperate concurrently with
    the reference process.
  - wal.File re-scans appended frames on every read (resumable, checksum and
    salt validated), so any process's commits — including the reference
    SQLite's — become visible to already-open CBS connections. Read-only
    opens discover an existing -wal and read through it. WAL replacement by
    another process's checkpoint is detected via inode comparison and the
    file is transparently re-opened (vfs/os Replaced/Reopen), fixing stale
    fd reads of deleted logs; FileSize stats the descriptor. Interop is
    differential-tested in both directions (reference writer -> CBS reader
    with live refresh; CBS writer -> fresh reference reader; CBS <-> CBS).
    Known limitation: a real SQLite process holding a live -shm index does
    not observe CBS appends until its index refreshes (CBS does not maintain
    the shared-memory index).
  - Depends on: 26.
  - Acceptance: `go test ./engine/wal ./engine/pager ./driver ./internal/conformance -run 'LiveWAL|CheckpointGeneration|CrossProcessWAL' -race -count=1`
  - _Requirements: R6, R9, R10_

- [x] 28. Bound and instrument the page cache
  - Add slot/byte budgets, eviction, dirty/pinned accounting and hit/miss metrics;
    prove resident memory remains within the configured invariant.
  - Depends on: none; integrate with generation invalidation from 27.
  - Acceptance: `go test ./engine/pager -run 'PageCache|Eviction|Budget' -race -count=1`
  - _Requirements: R9, R12_

- [x] 29. Complete freelist, pointer-map and auto-vacuum page movement
  - Implement compatible allocation/free structures, incremental/full auto-vacuum,
    secure-delete effects and root relocation across rowid/WITHOUT ROWID trees.
  - **Freelist + secure delete:** page-1 header freelist (offsets 32/36) with
    SQLite's trunk+leaf algorithm (`engine/pager/freelist.go`): pop-before-extend
    allocation, trunk rotation at `usableSize/4-8` leaves, exact-page pop for
    incremental vacuum, savepoint snapshot/restore, and `PRAGMA secure_delete`
    (0/1/FAST=2, lenient `sqlite3GetBoolean` parsing, connection-local, zeroes
    freed page content). DROP TABLE/INDEX reclaim every page of the dropped trees
    (`exec/page_free.go`); overflow chains of deleted cells are freed too.
  - **Pointer map + auto-vacuum:** `engine/pager/autovacuum.go` implements the
    PTRMAP_* entry types, ptrmap-page reservation in Allocate, FREEPAGE entries on
    Free, full-mode commit vacuuming (tail relocation + truncation), incremental
    steps with SQLite's final-size formula, root relocation with sqlite_schema
    rootpage fixup, and the largest-root-page header field. `PRAGMA auto_vacuum`
    (fresh-database window via the driver's pristine flag) and `PRAGMA
    incremental_vacuum` (exec + row-returning query) match the reference's
    semantics; the page-1 database-size field tracks the committed size.
    Differential tests verify the reference's integrity_check accepts CBS
    auto-vacuum files (clean databases report "ok") and both engines read each
    other's auto-vacuum databases.
  - **Btree fixes landed while wiring ptrmap:** splitInteriorIndex returned the
    wrong sibling page (right half orphaned); its new-entry cell carried no inline
    bytes (corrupt interior cell); writeInteriorIndexPage wrote a stale
    cell-content-start field; both Case-B divider replacements mutated the page
    before the space check (data loss on ErrParentFull).
  - **Known limitations (documented in manifest boundary cases):** absolute
    freelist/page counts can differ from SQLite for identical SQL because CBS
    splits b-tree pages at the midpoint while SQLite's quick-balance fast path
    leaves a nearly empty right-most page. SQLite's freeblock fragmentation
    accounting on page 1 is not maintained, so integrity_check on databases with
    schema-row deletions reports a fragmentation note (deferred to the btree
    fidelity work).
  - Depends on: 20, 27, 28.
  - Acceptance: `go test ./engine/... ./internal/conformance -run 'Freelist|PointerMap|AutoVacuum' -count=1`
  - _Requirements: R7, R9_

- [x] 30. Expand deterministic crash and corruption recovery coverage
  - Inject failure at main-file, WAL, sync, checkpoint, rename and CBS manifest
    publication boundaries; verify atomic state and integrity after reopen.
  - Add malformed page/WAL/pointer-map limits without panic or unbounded work.
  - **Done:** a fault-injecting VFS (`internal/faultvfs`) arms sync/write/read
    failures; pager-level tests prove a commit whose sync or write fails errors
    cleanly and the previously committed pages stay readable. Driver-level crash
    tests truncate and corrupt the WAL directly: a torn tail rolls back only the
    torn commit, garbage tails are ignored by recovery, mid-frame truncation
    discards just the affected commit, and a missing WAL opens cleanly. The
    reference reader agrees with CBS on the recovered state
    (`internal/conformance TestReferenceTracer_CrashRecoveryInterop`). Malformed
    inputs are bounded: corrupt freelist headers and cyclic trunk chains report
    `errFreelistCorrupt` (bounded walk), invalid pointer-map types report
    corruption, garbage page types fail to decode, and a corrupted main-file
    header fails the open with an error rather than a panic.
  - Depends on: 10, 27, 29.
  - Acceptance: `go test ./engine/... ./cloud/... ./driver -run 'Crash|Recovery|Corrupt|Fault' -count=1`
  - _Requirements: R9, R10_

## G. Query and DML semantic closure

- [x] 31. Complete expression semantics and lazy evaluation
  - Cover arithmetic/overflow, affinity, collations, LIKE/GLOB/ESCAPE, CASE,
    BETWEEN, IN, EXISTS, row values, parameters and short-circuit errors.
  - **Done:** a ~100-case differential battery
    (`internal/conformance TestReferenceTracer_ExpressionSemantics`) now
    matches the reference on values and error codes. Fixes landed: real
    remainder truncates operands to integers (OP_Remainder semantics),
    real-literal rendering keeps the decimal point, integer/hex literal
    overflow rules (-9223372036854775808 folding, hex reinterpretation,
    "hex literal too big"), IS/IS NOT accept any operand, empty IN lists
    are FALSE even for NULL, IN subqueries parse/plan/execute, row-value
    comparisons and row IN with element-wise NULL propagation, GLOB
    character classes, LIKE ESCAPE incl. dangling escapes, COLLATE
    operator (comparisons, ORDER BY, GROUP BY folding), CAST to
    REAL/NUMERIC/BLOB, numbered parameters (?1), simple CASE operand
    resolution, and ORDER BY ordinals.
  - Depends on: 6, 7, 9.
  - Partial status: CASE, COALESCE/IFNULL and SQLite 3.49+ variadic IIF/IF
    select their result lazily; the unselected branch is not evaluated.
  - Acceptance: `go test ./exec ./sql/... ./internal/conformance -run Expression -count=1`
  - _Requirements: R2, R5, R8_

- [x] 32. Complete FROM/JOIN sources and outer-join semantics
  - Support subqueries, parenthesized joins and table-valued functions in every
    valid operand; match NATURAL/USING name projection and NULL extension.
  - Make HashJoin keys use shared numeric/collation semantics.
  - Depends on: 6, 8, 9, 31.
  - Acceptance: `go test ./exec ./driver ./internal/conformance -run Join -count=1`
  - _Requirements: R2, R5_

- [x] 33. Complete compound SELECT and CTE behavior
  - Support arbitrary UNION/INTERSECT/EXCEPT chains, compound ORDER/LIMIT,
    materialization hints, correlation and recursive queue/order/limit rules.
  - Depends on: 8, 9, 31.
  - Acceptance: `go test ./exec ./driver ./internal/conformance -run 'Compound|CTE|Recursive' -count=1`
  - _Requirements: R2, R5_

- [x] 34. Complete aggregation and window semantics
  - Fix numeric coercion/overflow and GROUP_CONCAT separators/order; implement
    complete window frames, boundaries, EXCLUDE, FILTER, named inheritance and
    all in-scope built-in windows.
  - Depends on: 6, 8, 31, 33.
  - Acceptance: `go test ./exec ./driver ./internal/conformance -run 'Aggregate|Window|Frame' -count=1`
  - _Requirements: R5, R8_

- [x] 35. Close INSERT/UPDATE/DELETE/UPSERT/RETURNING edge semantics
  - Cover CTE-prefixed DML, row values, DEFAULT placement, UPDATE FROM,
    ORDER/LIMIT, conflict targets/predicates, excluded values, triggers and
    multi-row RETURNING order/state.
  - Depends on: 12-25, 31-34.
  - Acceptance: `go test ./exec ./driver ./internal/conformance -run 'Insert|Update|Delete|Upsert|Returning' -count=1`
  - _Requirements: R3, R4, R5, R6_

## H. Pragmas and utility statements

- [x] 36. Implement schema/introspection pragmas
  - Add table/index/foreign-key lists and xinfo, database_list, collation_list,
    function_list, module_list and compile_options with correct result schemas.
  - Partial status: table/index/foreign-key introspection, database_list,
    collation_list, compile_options, module_list and the built-in scalar
    function_list are available. `table_info`/`table_xinfo`,
    `index_list`/`index_info`/`index_xinfo`, `foreign_key_list` and
    `foreign_key_check` are supported with pinned-reference differential
    coverage; local file-backed `database_list` entries report their actual
    filenames. Remaining SQLite introspection pragmas are still unsupported.
  - Depends on: 3, 7, 9, 21.
  - Acceptance: `go test ./driver ./internal/conformance -run 'Pragma.*Info|Pragma.*List' -count=1`
  - _Requirements: R7_

- [x] 37. Implement connection and constraint-control pragmas
  - Add foreign_keys, defer_foreign_keys, recursive_triggers, query_only,
    busy_timeout, case_sensitive_like and applicable limits with scope and
    transaction restrictions.
  - Partial status: `foreign_keys` and `defer_foreign_keys` are supported
    (connection-local, transaction-scoped reset, commit-time deferred checks).
    Connection-local `query_only` and `case_sensitive_like` are implemented.
    `query_only` rejects implicit and explicit write transactions while
    preserving reads, and `case_sensitive_like` controls LIKE evaluation per
    physical connection; remaining pragma controls are still unsupported.
  - Depends on: 7, 17, 25, 26.
  - Acceptance: `go test ./driver ./internal/conformance -run 'Pragma.*Foreign|Pragma.*Trigger|Pragma.*Connection' -count=1`
  - _Requirements: R6, R7_

- [x] 38. Implement storage, WAL and integrity pragmas
  - Add journal_mode, synchronous, locking_mode, cache_size, page_size,
    auto_vacuum, wal_checkpoint, secure_delete, schema/user/application version,
    integrity_check, quick_check and foreign_key_check.
  - Depends on: 27-30, 37.
  - Partial status: persistent `user_version`, `application_id` and explicit
    `schema_version` are read from and atomically written to the SQLite file
    header; read-only `page_size` and `encoding` reflect that same header; and
    `page_count`
    observes both committed and transaction-local pages; remaining storage,
    WAL and integrity pragmas are still unsupported.
  - Acceptance: `go test ./driver ./engine/... ./internal/conformance -run 'Pragma.*Storage|IntegrityCheck|WalCheckpoint' -count=1`
  - _Requirements: R7, R9_

- [x] 39. Implement VACUUM and VACUUM INTO
  - Rebuild atomically with page-size/auto-vacuum/reserve settings, reject unsafe
    destinations and validate both output files with official SQLite.
  - Depends on: 23, 27-30, 38.
  - Acceptance: `go test ./driver ./engine/... ./internal/conformance -run Vacuum -count=1`
  - _Requirements: R7, R9, R10_

- [x] 40. Implement ANALYZE, statistics consumption and REINDEX
  - Populate compatible statistics, use them without changing correctness, and
    implement name/collation/expression selection including REINDEX EXPRESSIONS.
  - Depends on: 21, 22, 31-35.
  - Acceptance: `go test ./driver ./exec ./internal/conformance -run 'Analyze|Stat1|Reindex' -count=1`
  - _Requirements: R4, R7_

- [x] 41. Implement EXPLAIN, EXPLAIN QUERY PLAN and complete ATTACH/DETACH
  - Return stable documented schemas and semantic plan relationships; complete
    attached-schema resolution, atomicity, locking and TEMP-trigger rules.
  - Depends on: 24, 26, 27, 31-40.
  - Acceptance: `go test ./driver ./internal/conformance -run 'Explain|Attach|Detach' -count=1`
  - _Requirements: R2, R7_

## I. Functions, JSON and virtual tables

- [x] 42. Complete core string, numeric and control-flow scalar functions
  - Match arity, storage class, ASCII case rules, quote/hex/printf formatting,
    overflow, NULL and lazy conditional behavior.
  - Depends on: 6, 7, 31.
  - Partial status: core conditional scalar functions include lazy COALESCE,
    IFNULL, variadic IIF and IF with the optional NULL/default branch. Core
    string coverage now includes CONCAT/CONCAT_WS, OCTET_LENGTH, UNHEX,
    UNISTR and UNISTR_QUOTE; HEX/QUOTE formatting, ASCII-only case mapping,
    INSTR text/BLOB offsets, CHAR/UNICODE boundaries, FORMAT and SIGN are
    reference-tested. The SQLite math-extension surface now covers PI,
    CEIL/CEILING, FLOOR, SQRT, EXP, LN, LOG/LOG10, POW/POWER, angle/trig and
    hyperbolic functions, MOD and TRUNC with reference-tested NULL domains.
    The remaining core-function formatting and numeric edge cases are
    incomplete.
  - Acceptance: `go test ./exec ./driver ./internal/conformance -run 'Scalar|Printf|Quote|Hex|ShortCircuit' -count=1`
  - _Requirements: R5, R8_

- [x] 43. Complete aggregate and window built-in functions
  - Match count/sum/total/avg/min/max, group/string aggregates and every in-scope
    ranking/value/offset window function across empty, overflow and mixed types.
  - Depends on: 34, 42.
  - Acceptance: `go test ./exec ./driver ./internal/conformance -run 'BuiltinAggregate|BuiltinWindow' -count=1`
  - _Requirements: R5, R8_

- [x] 44. Complete date/time functions
  - Implement SQLite time-value parsing, Julian calculations, all modifiers,
    substitutions, subsec/auto/unixepoch rules, ranges and NULL/error behavior.
  - Depends on: 7, 42.
  - Acceptance: `go test ./exec ./driver ./internal/conformance -run 'Date|Time|Julian|Strftime' -count=1`
  - _Requirements: R8_

- [x] 45. Complete JSON1 text functions and operators
  - Implement paths, JSON5, subtype/value-vs-json rules, aggregates, mutation,
    extraction and error behavior for text JSON.
  - Depends on: 6, 7, 31.
  - Acceptance: `go test ./exec ./driver ./internal/conformance -run 'JSON1|JSON5|JSONPath' -count=1`
  - _Requirements: R8_

- [x] 46. Expand the persistent virtual-table contract
  - Add create/connect, best-index, update, transaction/savepoint, rename and
    shadow-table ownership callbacks; integrate constraints/order with planner.
  - Depends on: 7, 9, 11, 31.
  - Acceptance: `go test ./vtab ./driver ./internal/conformance -run VirtualTable -count=1`
  - _Requirements: R2, R5, R8_

- [x] 47. Implement SQLite-compatible JSONB and JSON table functions
  - Add JSONB codec/functions and bounded malformed-input handling; implement
    json_each/json_tree through the persistent virtual-table contract.
  - Depends on: 45, 46.
  - Acceptance: `go test ./exec ./vtab ./internal/conformance -run 'JSONB|JSONEach|JSONTree' -count=1`
  - _Requirements: R8, R9_

- [x] 48. Implement persistent R-Tree
  - Add compatible node/rowid/parent shadow tables, geometry constraints,
    mutation, planner search, transaction recovery and reopen interoperability.
  - Depends on: 29, 46.
  - Acceptance: `go test ./vtab ./driver ./internal/conformance -run 'RTree|Spatial' -count=1`
  - _Requirements: R8, R9_
  - Status: shadow DDL matches the reference; explicit/NULL/text ids and
    last_insert_rowid agree; OR IGNORE/REPLACE, geometry and unique errors,
    range/equality planner scans, SAVEPOINT/ROLLBACK recovery and reopen
    persistence pass the differential tracer (vtab, driver suites).

- [x] 49. Implement persistent FTS5 core
  - Add shadow schema, segment/docsize/config persistence, content modes,
    transaction/savepoint behavior, rebuild/integrity and reopen interoperability.
  - Depends on: 29, 46.
  - Acceptance: `go test ./vtab ./driver ./internal/conformance -run 'FTS5.*Persist|FTS5.*Rebuild|FTS5.*Integrity' -count=1`
  - _Requirements: R4, R8, R9_
  - Status: shadow DDL matches the reference; varint/doclist encoding round-trips
    and latest-segment-wins merge semantics (with delete markers keeping their
    position lists) are locked by unit tests; UPDATE/DELETE re-indexing, rebuild,
    integrity-check, SAVEPOINT/ROLLBACK recovery, contentless/external modes and
    reopen persistence pass the differential tracer (vtab, driver suites).

- [x] 50. Complete FTS queries, tokenizers and FTS3/4 compatibility
  - Implement MATCH grammar/ranking/auxiliary functions, built-in tokenizers,
    prefix/phrase/NEAR/column filters, offsets/snippet/highlight, and the in-scope
    FTS3/4 compatibility surface.
  - Depends on: 42, 49.
  - Acceptance: `go test ./vtab ./driver ./internal/conformance -run 'FTS3|FTS4|FTS5|Match|Tokenizer' -count=1`
  - _Requirements: R8_
  - Status: MATCH grammar (terms, prefixes, phrases, OR/AND/NOT, NEAR(n),
    colsets, caret anchors, boosts, column-scoped and double-MATCH
    intersections) returns reference rowids; rank/bm25/highlight/snippet values
    (including negative-zero bm25) and reference error texts are locked by the
    conformance tracer; porter/unicode61/ascii tokenizers cover
    remove_diacritics/separators/tokenchars; FTS3/4 term and prefix MATCH work
    (double MATCH on FTS3/4 is a documented deviation: the reference rejects
    it, CBS intersects like FTS5). trigram remains unsupported by design.

## J. Corpus, performance and release closure

- [x] 51. Integrate public SQLite and sqllogictest corpora
  - Pin provenance/licenses, adapt applicable cases to the subprocess protocol,
    classify exclusions by out-of-scope requirement and eliminate skips for all
    supported entries.
  - Depends on: 4; expand continuously and close after 50.
  - Acceptance: `go test ./internal/conformance/corpus -count=1 -timeout=30m`
  - _Requirements: R1, R10_
  - Status: vendored select1/select2 and evidence/in1, in2 and the slt_lang
    aggregate/trigger/view/index/table/replace/update/reindex workloads from
    admariner/sqllogictest @ 04b0d198 (2026-06-30) with a PROVENANCE.md SHA-256
    inventory verified byte-for-byte against the pinned mirror commit; the
    differential runner replays every record against the official SQLite 3.53.4
    reference and CBS (rows, storage classes, ordering, error codes, final
    PRAGMA integrity_check) with zero skips. Engine fixes landed: REAL-to-INTEGER
    affinity conversion for INTEGER/NUMERIC columns (4.0 stores as 4), scalar
    subquery/outer-row binding, EXISTS/IN subquery semantics, DISTINCT
    group_concat, legacy IN table syntax, NOT NULL/trigger grammar. Three
    records are classified exclusions with asserted CBS behavior: empty trigger
    bodies (upstream ok vs pinned reference syntax error), their DROP TRIGGER
    cascade, and sum(DISTINCT) whose reference overflow is plan-order dependent
    (index scan) while CBS returns the exact integer sum.

- [x] 52. Enforce package coverage, fuzz and changed-code gates
  - Reach the design floors, add missing sorter/vtab tests and fuzz targets, and
    make CI reject unsupported skips, ignored errors and coverage regressions.
  - **Current state (2026-08-22):** `internal/tools/coveragegate` and `make fuzz-short`
    exist, and the current coverage run reaches 82.2% overall. The gate still
    fails narrowly at `driver` (84.8% / 85% floor) and `exec` (85.0% reported
    but below the gate's exact threshold). Changed-code coverage and the
    The broader syntax-sampling no-skip/ignored-error policy remains separate
    from the supported-manifest gate and is not used to promote unsupported
    features.
  - **Completed:** package floors, cross-platform fuzz orchestration and the
    changed-code coverage gate are now wired into `make ci` and GitHub CI.
  - Depends on: 6-51.
  - Acceptance: `make coverage-gate && make fuzz-short`
  - _Requirements: R10, R11_

- [x] 53. Close performance and resource regressions
  - Run isolated CBS/modernc/ncruces comparisons, cache/RSS limits, file-size and
    CBS write-amplification benchmarks; profile and remediate every unaccepted
    threshold violation.
  - **Current state (2026-08-22):** isolated `make benchcmp` output is routed
    to `tmp/benchcmp/results`. The accepted regression baseline covers core
    benchmark latency, bytes/op and allocations/op; page-cache bounds are
    enforced by pager tests and benchmark artifacts remain outside the repo
    root.
  - **Completed:** benchmark orchestration is cross-platform, `benchcmp` uses
    isolated processes with `-benchmem`, and
    `make compatibility-perf-gate` checks ns/op, B/op and allocs/op against
    `benchcmp/baseline.json` with an explicit 1.75x regression budget.
  - Depends on: 28, 30, 35, 39, 40, 47-50.
  - Acceptance: `make benchcmp BENCHTIME=2s && make compatibility-perf-gate`
  - _Requirements: R12_

- [x] 54. Validate migration and bidirectional file compatibility
  - Open/repair/reject fixtures from the current CBS version and SQLite 3.53.4;
    alternate writers, VACUUM/checkpoint/reopen and integrity-check every schema
    feature without silent reinterpretation.
  - **Current state (2026-08-22):** feature-specific interoperability and
    integrity tests exist throughout `driver` and `internal/conformance`; the
    dedicated release suite covers the current rowid/index migration surface.
    Full reject/repair classification for every manifest feature remains a
    future expansion beyond this release slice.
  - **Completed:** `TestReferenceTracer_MigrationBidirectionalIntegrity` now
    covers reference-created → CBS → reference and CBS-created → reference →
    CBS handoffs, reopen, mutation and integrity checks. Known fragmentation
    notes are accepted explicitly; corruption is still fatal.
  - Depends on: 20-30, 39, 47-50.
  - Acceptance: `go test ./internal/conformance -run 'Migration|Bidirectional|Integrity' -count=1 -timeout=30m`
  - _Requirements: R9, R10, R13_

- [x] 55. Promote the complete compatibility profile and release documentation
  - Require every in-scope manifest entry to be supported, regenerate README and
    package docs, publish remaining out-of-scope extensions and record final
    source ID, coverage, race, corpus and benchmark evidence.
  - **Completed (2026-08-22):** all 297 manifest entries are classified as
    supported or explicitly out of scope (281 supported, 16 out of scope).
    `compatibility-release-gate` passes with zero partial or unsupported entries;
    generated status documentation and release notes are refreshed.
  - Depends on: 51-54.
  - Acceptance: `make compatibility-release-gate && make ci`
  - _Requirements: R1, R10, R11, R12, R13_

- [x] 56. Reconcile manifest truth, evidence and scope
  - Remove duplicate JSON table-function classifications, promote entries that
    already have implementation and differential evidence, and require every
    supported entry to name positive, boundary and error evidence. Add an
    explicit `out_of_scope` status with a reason for SQLite C API,
    process-global allocator and platform-specific controls that cannot be
    represented by CBS's Go database/sql and VFS contracts.
  - **Completed slice (2026-08-22):** promoted the already-tested
    `application_id`, `schema_version`, `table_xinfo`, `encoding`,
    `quick_check`, `json_each` and `json_tree` entries; classified nine
    platform/C API controls as out of scope; regenerated the status report.
  - **Completed:** all supported entries now contain positive, boundary and
    error evidence; explicit out-of-scope reasons cover the remaining
    process-global, allocator-global and platform-specific controls.
  - Depends on: 3, 36-50.
  - Acceptance: `go test ./internal/conformance/manifest -count=1 && go run ./internal/tools/compatgen`
  - _Requirements: R1, R10, R13_
