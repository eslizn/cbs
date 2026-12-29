<div align="center">

# CBS — Cloud Backed SQLite

**Pure-Go (zero CGO) Cloud Backed SQLite engine and standard `database/sql` driver**

Compatible with the SQLite file format and backed by in-memory databases, local files, or local FS, S3, CloudBase, GCS, and Azure object-storage containers.

[![CI](https://github.com/eslizn/cbs/actions/workflows/ci.yml/badge.svg?branch=master)](https://github.com/eslizn/cbs/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/eslizn/cbs.svg)](https://pkg.go.dev/github.com/eslizn/cbs)
[![Go 1.24+](https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![Pure Go / Zero CGO](https://img.shields.io/badge/CGO-0%20(Pure%20Go)-2ea44f)](docs/development.md)
[![SQLite Baseline 3.55.0](https://img.shields.io/badge/SQLite%20Baseline-3.55.0-003B57?logo=sqlite&logoColor=white)](docs/sqlite-compatibility-status.md)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

[中文](README.md) | **English**

[Key Features](#key-features) · [Architecture](#architecture) · [Quick Start](#quick-start) · [Storage Backends](#storage-backends) · [CLI & Daemon](#cli-and-daemon) · [Compatibility](#sqlite-compatibility) · [Docs](#documentation)

</div>

---

## Key Features

| Area | Highlights |
| --- | --- |
| **Pure Go · Zero CGO** | Complete SQL frontend (`lexer` → `parser` → `analyzer`), tree-walking executor, B-Tree / Pager / WAL v2 / external merge sorter, and VFS. Builds cleanly with `CGO_ENABLED=0 go build ./...`. |
| **SQLite 3.55.0 Baseline** | Preserves SQLite file-format compatibility with bidirectional `sqlite3` CLI interop; `281` supported and `16` explicitly out-of-scope entries across `297` manifest items (`PRAGMA`). Covers JOINs, CTEs / recursive CTEs, window functions, compound queries (including `INSERT ... SELECT` and CTAS), `RETURNING`, `UPSERT`, triggers, views, foreign keys, generated columns, `STRICT`, `WITHOUT ROWID`, `FTS3/4/5`, `R-Tree`, `JSON1/JSONB`, and GORM integration. |
| **Multi-Cloud Storage & OCC** | Built-in local FS, S3 (and S3-compatible), Tencent CloudBase (TCB), GCS, and Azure Blob containers. Uses manifest versioning and optimistic concurrency control (OCC) for multi-writer commits, automatic rebase, local block caching, and two-phase block garbage collection (`Cleanup`). |
| **Shared Daemon & Interactive CLI** | CloudSQLite-compatible read-only block-cache daemon (`cbs daemon`) defaulting to `4M` blocks with automatic adoption from the first mounted container while keeping SQL execution client-side; interactive REPL with live schema-aware `Tab` completion for SQL keywords, tables, views, columns, and dot commands. |

---

## Architecture

Unidirectional layer dependencies decoupled by interfaces:

```mermaid
flowchart TB
    App["Application (database/sql · GORM · cbs CLI)"]
    Driver["driver/ (DSN · Tx · Prepared Stmt Cache)"]
    Frontend["sql/ (lexer → parser → analyzer)"]
    Exec["exec/ & vtab/ (Volcano Iterators · FTS5 · R-Tree · JSONB)"]
    Engine["engine/ (B-Tree · Pager · WAL v2 · External Sorter)"]
    VFS["vfs/ (os · membuf · cbs · daemon clientvfs)"]
    Cloud["cloud/ (Manifest · OCC Upload/Rebase · Block Cache · Cleanup)"]
    Backends["Storage Backends (Local FS · S3 · CloudBase · GCS · Azure)"]

    App --> Driver
    Driver --> Frontend
    Driver --> Exec
    Frontend --> Exec
    Exec --> Engine
    Engine --> VFS
    VFS --> Cloud
    Cloud --> Backends
```

---

## Quick Start

### Install

```bash
# Add as a Go database/sql driver
go get github.com/eslizn/cbs

# Install the CLI tool (optional)
go install github.com/eslizn/cbs/cmd/cbs@latest
```

### Go Example

```go
package main

import (
	"database/sql"
	"fmt"
	"log"

	_ "github.com/eslizn/cbs"
)

func main() {
	// Swap the DSN string to target memory, local files, or cloud containers
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec(`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`); err != nil {
		log.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users (name) VALUES (?)`, "alice"); err != nil {
		log.Fatal(err)
	}

	rows, err := db.Query(`SELECT id, name FROM users ORDER BY id`)
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%d: %s\n", id, name)
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
```

> **Note**: CBS enforces strict SQLite 3-state `mode` semantics — `mode=rwc` is the default (creates if missing; defaults to `mode=ro` when `daemon` is set), `mode=rw` requires an existing database, and `mode=ro` opens read-only.

---

## Storage Backends

| Backend | DSN Format | Notes |
| --- | --- | --- |
| **In-Memory** | `:memory:` | Memory-only; direct-write mode bypasses WAL |
| **Local File / URI** | `/path/to/file.db`<br>`file:/path/to/file.db?mode=rwc` | Standard SQLite format; `mode=rw` requires existing file |
| **[Local FS Container](cloud/backend/fs/README.md)** | `s3:///path/to/container?db=app.db&mode=rwc` | Ideal for local dev & tests; `mode=rw` requires existing DB |
| **[S3 / S3-Compatible](cloud/backend/s3/README.md)** | `s3://key:secret@s3.region.amazonaws.com/bucket?db=app.db` | Supports `region`, `path_style=1`, and `cache_dir` |
| **[CloudBase (TCB)](cloud/backend/tcb/README.md)** | `tcb://secret-id:secret-key@endpoint/bucket/app.db` | Tencent CloudBase backend; see [TCB guide](docs/tcb-backend.md) |
| **[GCS](cloud/backend/gcs/README.md)** | `gcs://bucket?db=app.db&access_token=...` | Google Cloud Storage container backend |
| **[Azure Blob](cloud/backend/azure/README.md)** | `azure://account/container?db=app.db&account_key=...` | Azure Blob Storage container backend |
| **Daemon Read-Only** | `s3:///path/to/container?db=app.db&daemon=/path/to/cache` | Shared block-cache reads (FS / S3 / GCS / Azure; `mode=ro` only) |

See the [usage guide](docs/usage.md) and [backend overview](cloud/backend/README.md) for the complete DSN parameter reference and error handling.

---

## CLI and Daemon

### Interactive SQL Client

```bash
cbs                                                       # opens :memory: by default
cbs -s /path/to/file.db                                   # opens a local SQLite file
cbs --source "s3:///path/to/container?db=app.db&mode=rwc" # opens a CBS container
```

Press `Tab` in an interactive terminal for live schema-aware completion of SQL keywords, table/view names, column names, and dot commands such as `.tables` and `.schema`. Piped or redirected input stays in non-interactive mode.

### Shared Read-Only Block-Cache Daemon

```bash
# Defaults to <os.TempDir>/cbs-daemon and 4M blocks (auto-adopts from first container)
cbs daemon

# Customize cache directory, max cache size, block size, and log level
cbs --log-level debug daemon \
  --cache-dir /path/to/cache \
  --cachesize 1G \
  --block-size 4M
```

Clients connect to the same directory with `daemon=/path/to/cache`. SQL parsing and execution remain in client processes while the daemon serves shared block reads.

---

## SQLite Compatibility

SQLite compatibility is an **audited, differentially tested subset** rather than a claim of complete parity. Against the pinned `sqlite-3.55.0` reference baseline, CBS tracks **297** entries (**281** `Supported`, **0** `Partial`, **0** `Unsupported`, **16** explicitly `Out of scope`).

<details>
<summary>Expand 12-category matrix (source: <code>docs/sqlite-compatibility-status.md</code>)</summary>

| Category | Total | Supported | Partial | Unsupported | Out of scope |
| --- | ---: | ---: | ---: | ---: | ---: |
| `aggregate` | 8 | 8 | 0 | 0 | 0 |
| `date_time` | 7 | 7 | 0 | 0 | 0 |
| `json` | 37 | 37 | 0 | 0 | 0 |
| `pragma` | 67 | 51 | 0 | 0 | 16 |
| `query` | 31 | 31 | 0 | 0 | 0 |
| `scalar` | 45 | 45 | 0 | 0 | 0 |
| `schema` | 22 | 22 | 0 | 0 | 0 |
| `sql` | 7 | 7 | 0 | 0 | 0 |
| `statement` | 33 | 33 | 0 | 0 | 0 |
| `storage` | 17 | 17 | 0 | 0 | 0 |
| `virtual_table` | 12 | 12 | 0 | 0 | 0 |
| `window` | 11 | 11 | 0 | 0 | 0 |

</details>

---

## Documentation

| Document | Contents |
| --- | --- |
| [Usage Guide](docs/usage.md) | Full DSN reference, CLI flags, daemon read-only mode, and logging |
| [Features](docs/features.md) | SQL, DDL/DML, storage engine, extensions, and cloud capabilities |
| [SQLite Compatibility Audit](docs/sqlite-compatibility.md) | Differential test scope, known limits, and boundaries |
| [Compatibility Status Matrix](docs/sqlite-compatibility-status.md) | Generated SQLite 3.55.0 status table |
| [Performance & Benchmarks](docs/performance.md) | Benchmark commands, comparisons, and resource checks |
| [Development & Release](docs/development.md) | Build workflow, quality gates, and release process |
| [CloudSQLite Alignment](docs/cloudsqlite-alignment.md) | Container format, OCC, and daemon protocol alignment details |
| [TCB Backend Guide](docs/tcb-backend.md) | Tencent CloudBase configuration |
| [Storage Backends Overview](cloud/backend/README.md) | Backend implementations and contract tests |

---

## Build and License

```bash
CGO_ENABLED=0 go build ./...    # pure-Go build (zero CGO)
go vet ./...                    # static analysis
go test ./... -count=1          # unit tests
go test -race -count=1 ./...    # race detector suite
```

Released under the [MIT License](LICENSE).
