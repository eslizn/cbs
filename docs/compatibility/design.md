# SQLite 3.53.4 Compatibility Design

Status: active — release-closure work remains in tasks 52-55.

Last reviewed: 2026-08-22

Requirements: [requirements.md](requirements.md)

## 1. Design goals

The implementation must converge on observable SQLite 3.53.4 behavior without
turning the existing layer boundaries into a second, disconnected engine. The
design therefore keeps the current lexer/parser/analyzer/executor/pager/VFS
shape, but adds the missing semantic data and centralizes behavior that is
currently scattered or silently discarded.

The primary design rules are:

1. Syntax is never counted as support unless its semantic data survives into
   execution and passes the reference implementation.
2. Database correctness, transaction isolation and file interoperability take
   priority over optimizer breadth.
3. The production driver remains pure Go and zero-cgo.
4. Reference SQLite runs out of process so driver registration, crashes and
   global state cannot contaminate CBS tests.
5. SQLite database files contain only structures understood by SQLite 3.53.4;
   CBS-specific cloud metadata remains outside the database image.

## 2. Target architecture

```mermaid
flowchart TD
    SQL[SQL + bound parameters] --> Lexer
    Lexer --> Parser
    Parser --> AST[Lossless semantic AST]
    AST --> Analyzer
    Catalog[Rich catalog + sqlite_schema] --> Analyzer
    Analyzer --> Plan[Typed logical/physical plan]
    Plan --> Runtime[Connection runtime + executor]
    Runtime --> Pager
    Runtime --> VTab[Virtual-table runtime]
    Pager --> BTree[B-tree / freelist / pointer map]
    Pager --> WAL
    WAL --> VFS[OS / CBS / memory VFS]

    Manifest[Compatibility manifest] --> Harness[Differential harness]
    Harness --> CBS[CBS subprocess]
    Harness --> Reference[SQLite 3.53.4 reference subprocess]
    CBS --> Compare[Canonical results/errors/files]
    Reference --> Compare
```

Dependencies remain top-down. `engine` and `vfs` never import SQL packages.
Cross-layer behavior is passed through explicit interfaces and immutable plan
metadata.

## 3. Conformance system

### 3.1 Pinned reference runner

The reference runner is an out-of-process helper built from the unmodified
official SQLite 3.53.4
amalgamation with the approved feature flags. Its source archive checksum,
compile flags and `sqlite3_sourceid()` are pinned in the repository. Cgo is
permitted only inside this test helper and is excluded from production builds.

At startup the harness shall reject a reference runner whose version, source ID or
compile options differ from the pinned profile. This avoids silently testing
against a host `sqlite3` of another version.

### 3.2 Machine-readable manifest

`conformance/sqlite-3.53.4.json` is the source of truth. Each entry contains:

- stable feature ID and documentation reference;
- category and required compile option;
- current status: `unsupported`, `partial`, or `supported`;
- positive, boundary and error case IDs;
- implementation owner packages;
- any platform restriction with an expiry condition.

The JSON format is deliberately dependency-free and is validated by a Go test.
README feature tables are generated from this manifest to prevent claim drift.

### 3.3 Canonical protocol

Both CBS and the reference runner use a small JSON-lines subprocess protocol:

- open/close database;
- prepare, bind, step and reset;
- exec scripts and explicit transaction operations;
- return column name, declared type where available, SQLite storage class and a
  lossless canonical value representation;
- return primary and extended error categories;
- checkpoint, reopen, integrity-check and file-hash operations.

TEXT is encoded as UTF-8 plus byte length, BLOB as hex, INTEGER as signed decimal
and REAL by IEEE-754 bits. Rows are compared in order only when SQL defines an
order. Otherwise the case definition supplies multiset comparison.

Error text is diagnostic only. The comparison uses an internal CBS error class
mapped to SQLite primary/extended result codes.

### 3.4 Test corpus

The differential suite combines:

- manifest-owned focused cases;
- applicable public SQLite TCL cases translated through the protocol;
- sqllogictest workloads;
- generated grammar/semantic cross-products;
- file interoperability and crash/fault schedules.

Supported entries cannot call `Skip`, ignore errors or use conditional
assertions. Unsupported cases remain executable and must fail with the declared
unsupported error rather than false success.

## 4. SQL front end

### 4.1 Lexer and parser

The existing hand-written lexer and Pratt expression parser remain. Replacing
them wholesale would combine compatibility work with an avoidable parser
migration. Statement parsers will be completed against the pinned grammar.

The AST becomes lossless for behaviorally relevant syntax:

- transaction modes and savepoint operations;
- schema qualifiers and TEMP placement;
- complete column/table constraints and conflict clauses;
- index expressions, collations, direction and partial predicates;
- structured trigger timing/event/WHEN/body;
- full ALTER, PRAGMA, VACUUM, ANALYZE, REINDEX and EXPLAIN forms;
- compound SELECT chains rather than a single binary compound;
- window frames, boundaries, exclusion and named-window inheritance;
- table-valued functions and subqueries in every FROM/JOIN position.

Parser recovery is not required, but every token must either contribute to the
AST or cause an error. A parser test checks that successful parsing consumes the
entire statement.

### 4.2 Catalog and analyzer

`sql/analyzer` gains immutable schema objects rich enough to reconstruct
behavior:

- `Column`: declared type, affinity, collation, PK ordinal, NOT NULL/conflict,
  default AST, generated AST/mode and hidden status;
- `Table`: schema, STRICT/WITHOUT ROWID flags, ordered constraints and primary
  storage descriptor;
- `Index`: ordered expression keys, collations, directions, uniqueness,
  partial predicate and origin;
- `Trigger`: timing, event, target columns, WHEN and ordered statements;
- `View`: declared/result columns and analyzed SELECT dependency metadata.

Catalog reload parses every `sqlite_schema.sql` definition through the same
front end. It never uses regex extraction for semantic fields. Schema objects
are versioned and plans retain the schema version they were analyzed against.

Name resolution is split into explicit scopes for result aliases, FROM sources,
correlated parents, trigger OLD/NEW, CTEs and attached schemas. Affinity and
collation are resolved into typed expression metadata before planning.

## 5. Runtime and expression model

### 5.1 Connection runtime

Package globals are removed from SQL semantics. Each physical `driver.Conn`
owns a `Runtime` containing:

- last insert rowid and change counters;
- pragma state and limits;
- collation/function registries;
- attached schemas;
- transaction/savepoint stack;
- cancellation and statement error state.

Compiled expressions receive an `EvalContext` rather than a raw parameter slice.
It contains bound parameters, connection runtime access and statement-stable
time/random state. This enables connection-local functions and correct
short-circuit behavior without importing `driver` from `exec`.

### 5.2 Values, affinity and collation

All comparison, sorting, grouping, index-key and constraint paths use one
SQLite-semantic value module. It defines:

- numeric conversion without lossy int-to-float comparison;
- storage-class ordering and equality;
- column/expression affinity application points;
- BINARY, NOCASE and RTRIM collations with a registry for application-defined
  collations;
- NULL and three-valued boolean operations;
- canonical record/index encoding.

HashJoin, indexes, DISTINCT, GROUP BY and set operations use keys produced by
this module. This removes independent, divergent equality implementations.

### 5.3 Row ownership

The iterator contract is extended with an explicit rule: a row returned by
`Next` is valid until the next call unless the consumer clones it. Buffering
operators use shared clone/arena helpers. A later batch iterator may optimize
scans, but compatibility work does not depend on that migration.

## 6. Schema and mutation engine

### 6.1 Unified mutation pipeline

INSERT, UPDATE, DELETE, REPLACE, UPSERT and trigger writes route through one
mutation service. It evaluates SQLite's ordered stages:

1. input expressions and affinity;
2. BEFORE triggers;
3. generated columns;
4. NOT NULL, CHECK, rowid/PK, UNIQUE and FK checks;
5. conflict algorithm action at statement/constraint scope;
6. table and index changes;
7. AFTER triggers;
8. RETURNING rows and connection counters.

The pipeline owns statement journals so ABORT, FAIL, IGNORE, REPLACE and
ROLLBACK can produce distinct SQLite-compatible effects.

### 6.2 Rowid, AUTOINCREMENT and WITHOUT ROWID

Rowid tables represent INTEGER PRIMARY KEY as an alias into the b-tree integer
key, storing NULL in its record slot where SQLite does. AUTOINCREMENT updates
`sqlite_sequence` transactionally and uses the required never-reuse algorithm.

WITHOUT ROWID tables use an index b-tree keyed by the declared primary key. The
primary-key record carries remaining columns in SQLite-compatible order.
Secondary indexes include the primary-key suffix rather than rowid. B-tree APIs
gain a key/payload abstraction so executor code does not special-case page
layout.

### 6.3 Index maintenance

An analyzed index-key program evaluates expressions, collations, sort order and
partial predicates. The same program is used for backfill and every mutation.
Unique checks use SQLite NULL-distinct semantics and conflict actions.

Planner index selection is correctness-first: unsupported estimates may choose a
slower plan but cannot change results. ANALYZE statistics are introduced only
after maintenance is correct.

### 6.4 ALTER TABLE

ALTER operations first build a complete dependency graph from analyzed schema
objects. Metadata-only operations update schema SQL and cookies atomically.
Operations requiring a rebuild create a shadow b-tree, transform every row,
rebuild dependent indexes, validate constraints, then atomically swap roots and
schema records inside the transaction.

## 7. Transactions, pager and VFS

### 7.1 Savepoints and statement rollback

`pager.Tx` gains nested savepoint frames containing:

- dirty-page before-images or copy-on-write ownership markers;
- allocated/freed page deltas;
- schema and sequence changes;
- deferred-FK state;
- connection counter snapshots where SQLite requires restoration.

`ROLLBACK TO` restores the named frame while keeping it active; `RELEASE`
merges it into its parent. Every mutating statement uses an internal statement
savepoint to implement conflict algorithms and trigger failures.

### 7.2 Locking

The OS VFS implements SQLite's byte-range lock protocol using platform-specific
files:

- Unix: `fcntl` advisory byte-range locks;
- Windows: `LockFileEx` ranges;
- a process-local registry only supplements OS behavior for same-process edge
  cases and never replaces it.

Lock transitions are integration-tested against an official SQLite process.
BEGIN modes request locks at SQLite-compatible times.

CBS object storage continues to use manifest OCC; it exposes equivalent busy
and snapshot-conflict errors without pretending POSIX locks exist remotely.

### 7.3 WAL and recovery

Local read-only and read/write connections open the main database and discover
the associated WAL coherently. The WAL index required for cross-process use is
implemented in a compatible shared-memory sidecar or through an equivalent
lock-protected reconstruction with identical visibility guarantees.

Checkpoint/reset uses generation identifiers so cached frame offsets cannot
survive a WAL replacement. Pager and page-cache entries carry database/WAL
generation numbers and are invalidated on change.

### 7.4 Page management and cache

The engine implements freelist trunks/leaves, secure-delete effects, pointer-map
pages and auto-vacuum relocation. `VACUUM` reuses these primitives.

The page cache becomes a sharded, bounded clock/LRU cache configured by slots
and byte budget. Dirty pages are owned by transactions and cannot be evicted as
clean data. Parsed pages share the raw entry's accounting. Metrics expose hit,
miss, eviction and pinned-byte counts for benchmarks and tests.

## 8. Utility statements

### 8.1 PRAGMA registry

Pragmas are implemented through a declarative registry with:

- name and aliases;
- read/write forms and result schema;
- connection, schema or persistent scope;
- transaction restrictions;
- getter/setter callbacks;
- feature/compile-option requirements.

Unknown pragma behavior matches SQLite. Pragmas that expose engine internals
produce CBS-equivalent values only where the requirements permit semantic rather
than implementation identity.

### 8.2 VACUUM, ANALYZE and REINDEX

VACUUM builds a new database image through the normal schema/mutation encoder,
validates it, syncs it and atomically replaces the destination. VACUUM INTO
never overwrites an existing non-empty destination.

ANALYZE writes compatible `sqlite_stat1` and supported extended statistics.
Planner estimates consume only validated statistics. REINDEX selects indexes by
schema/name/collation/expression rules and uses the shared index builder.

### 8.3 EXPLAIN

CBS does not emulate VDBE opcodes. Plain EXPLAIN returns a documented CBS
instruction table shaped like SQLite's eight-column result where fields have a
stable CBS mapping. EXPLAIN QUERY PLAN returns SQLite's four-column schema and
semantically equivalent scan/search/temp-btree relationships. Conformance tests
compare schema and plan meaning, not opcode identity.

## 9. Built-ins, JSON and virtual tables

### 9.1 Function registry

Function specifications include arity, determinism, innocuous/direct-only
flags, collation behavior and lazy-argument policy. Conditional functions and
CASE compile control flow rather than eagerly evaluating all arguments.

Core/date-time functions are implemented from SQLite's documented algorithms,
including Julian-day conversion and formatting substitutions. Tests compare
storage classes and floating-point bits where SQLite promises exactness.

### 9.2 JSON1 and JSONB

JSON uses a typed internal parse tree plus a SQLite-compatible JSONB binary
codec. Path parsing, JSON5 acceptance, subtype propagation and text-vs-JSON
argument rules are centralized. `json_each` and `json_tree` use the virtual-table
interface. Malformed JSONB is bounded and never panics.

### 9.3 Virtual-table interface

The current cursor-only `vtab` contract expands to cover create/connect,
best-index negotiation, transaction/savepoint callbacks, update/delete and
shadow-table ownership. Planner constraints and ordering are passed through a
SQLite-inspired but Go-native interface.

FTS and R-Tree persist through ordinary SQLite-compatible shadow tables and
b-trees. They participate in transaction rollback, WAL recovery, VACUUM,
integrity checks and schema reload. FTS tokenizer configuration is stored in
schema SQL and validated on reopen.

## 10. Error model

CBS defines structured errors containing:

- SQLite-compatible primary and extended code;
- stable CBS message/context;
- optional underlying I/O/cloud error;
- retryability and transaction-state effect.

`database/sql` callers can inspect errors with `errors.Is/As`. Parser/analyzer,
constraint, busy/locked, read-only, corruption, full/I/O and cancellation errors
are mapped consistently. Unsupported remains available only for manifest entries
not yet promoted and disappears from the completed profile.

## 11. Testing and quality gates

### 11.1 Coverage floors

At completion, statement coverage floors are:

| Package group | Floor |
|---|---:|
| `sql/lexer`, `sql/parser`, `sql/analyzer` | 85% each |
| `exec`, `driver` | 85% each |
| `engine/btree`, `engine/pager`, `engine/wal`, `engine/sorter` | 80% each |
| `vfs/os`, `vfs/cbs`, `vtab` | 80% each |
| repository total | 75% |

These floors supplement rather than replace manifest coverage. Each supported
entry still needs positive, boundary and error differential cases.

### 11.2 Required suites

- unit and property tests for each package;
- reference differential tests for SQL and final database state;
- bidirectional file tests with official SQLite;
- two-process locking and live-WAL schedules;
- deterministic crash/fault injection at every durability boundary;
- fuzzing of lexer/parser, record/page/WAL decoders, JSONB, FTS and R-Tree;
- race tests and repeated stress runs;
- integrity checks after every destructive or recovery scenario.

### 11.3 Performance gates

Benchmarks use fixed datasets and report median of at least five runs. Unless a
task records an accepted compatibility trade-off:

- relevant latency may not regress by more than 10%;
- allocs/op and allocated bytes/op may not regress by more than 10%;
- warm full-scan throughput may not regress by more than 5%;
- page-cache resident bytes may not exceed its configured budget by more than
  pinned dirty/in-flight pages;
- file size may differ from the reference only for valid page-layout choices and
  must remain within 15% on the representative corpus;
- CBS cloud commit amplification is measured separately and may not regress by
  more than 10% without an accepted durability trade-off.

CBS, modernc and ncruces benchmarks remain isolated in separate processes. A
compatibility benchmark first verifies identical result counts and committed
state before recording timing.

## 12. Migration and compatibility

No custom database-file version is introduced. Existing valid databases remain
readable. Any previously accepted schema that encoded an unsupported construct
incorrectly is detected during catalog load and handled by one of:

1. safe transactional repair with an explicit backup;
2. read-only open with a diagnostic;
3. rejection as malformed when correct interpretation is impossible.

Silent reinterpretation is forbidden. Migration fixtures cover databases
created by the current repository version and by SQLite 3.53.4.

## 13. Observability

Optional structured hooks expose statement planning/execution time, rows,
cache/WAL activity, spill bytes, lock waits, OCC retries and conformance case
IDs. Hooks carry no SQL values by default. They are disabled at zero or minimal
cost in normal operation.

## 14. Delivery strategy

Implementation proceeds as vertical, always-buildable slices. The dependency
order is:

1. conformance harness, manifest, structured errors and semantic value module;
2. pager savepoints, connection runtime, constraints and rowid correctness;
3. OS locking, WAL generations, bounded cache and file-format completion;
4. lossless grammar/catalog plus indexes, ALTER, triggers and query semantics;
5. pragmas, VACUUM, ANALYZE, REINDEX and EXPLAIN;
6. complete core/date-time functions and JSON1/JSONB;
7. persistent virtual-table framework, FTS and R-Tree;
8. corpus closure, performance remediation and compatibility release gate.

Each slice promotes only the manifest entries proven by its differential tests.
The repository must pass build, vet, full tests and race tests at every merge
boundary.

## 15. Key risks and mitigations

| Risk | Mitigation |
|---|---|
| Broad changes corrupt existing files | Start with bidirectional fixtures, transactional shadow rebuilds and crash injection. |
| Hand parser continues dropping clauses | Enforce full token consumption and lossless AST tests per grammar branch. |
| Equality/affinity diverges among operators | Route all comparison and key generation through one semantic value module. |
| Savepoints and triggers create rollback bugs | Use pager-level nested frames plus automatic statement savepoints. |
| Cross-process WAL work becomes platform-specific | Isolate lock/shm implementations behind VFS interfaces and run OS-specific integration suites. |
| FTS/R-Tree duplicate SQLite complexity | Build on the expanded persistent vtab contract and validate shadow tables against reference fixtures. |
| Coverage target encourages shallow tests | Require manifest differential cases independently of statement coverage. |
| Compatibility destroys performance | Enforce per-slice benchmarks and bounded cache/resource invariants. |
