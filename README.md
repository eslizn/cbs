<div align="center">

# CBS — Cloud Backed SQLite

**纯 Go（零 CGO）实现的云端 SQLite 引擎与标准 `database/sql` 驱动**

兼容 SQLite 文件格式，支持内存数据库、本地文件，以及本地目录、S3、CloudBase、GCS、Azure 对象存储容器。

[![CI](https://github.com/eslizn/cbs/actions/workflows/ci.yml/badge.svg?branch=master)](https://github.com/eslizn/cbs/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/eslizn/cbs.svg)](https://pkg.go.dev/github.com/eslizn/cbs)
[![Go 1.24+](https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![Pure Go / Zero CGO](https://img.shields.io/badge/CGO-0%20(Pure%20Go)-2ea44f)](docs/development.md)
[![SQLite Baseline 3.55.0](https://img.shields.io/badge/SQLite%20Baseline-3.55.0-003B57?logo=sqlite&logoColor=white)](docs/sqlite-compatibility-status.md)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**中文** | [English](README_EN.md)

[核心特性](#核心特性) · [架构总览](#架构总览) · [快速开始](#快速开始) · [存储后端与 DSN](#存储后端与-dsn) · [CLI 与 Daemon](#命令行与共享缓存-daemon) · [兼容性](#sqlite-兼容性) · [文档](#文档导航)

</div>

---

## 核心特性

| 维度 | 说明 |
| --- | --- |
| **纯 Go · 零 CGO** | 完整实现 SQL 前端（`lexer` → `parser` → `analyzer`）、执行器、B-Tree / Pager / WAL v2 / 外部归并排序器及 VFS；支持 `CGO_ENABLED=0 go build ./...` 无依赖跨平台编译。 |
| **SQLite 3.55.0 差分基线** | 保持 SQLite 文件格式兼容，支持与官方 `sqlite3` CLI 双向互操作；`297` 项清单中 `281` 项通过差分验证、`16` 项显式超出范围（`PRAGMA`）。覆盖 JOIN、CTE / 递归 CTE、窗口函数、复合查询（含 `INSERT ... SELECT` 与 CTAS）、`RETURNING`、`UPSERT`、触发器、视图、外键、生成列、`STRICT`、`WITHOUT ROWID`、`FTS3/4/5`、`R-Tree`、`JSON1/JSONB` 及 GORM 集成。 |
| **多云对象存储与 OCC** | 内置本地目录、S3（及 S3 兼容存储）、腾讯云 CloudBase（TCB）、GCS、Azure Blob 后端；通过 Manifest 版本控制与乐观并发控制（OCC）支持多写者提交、自动 Rebase、本地块缓存及两阶段块回收（`Cleanup`）。 |
| **共享只读 Daemon 与交互 CLI** | 提供兼容 CloudSQLite 协议的只读块缓存守护进程（`cbs daemon`），默认 `4M` 块大小并按首个挂载容器自动适配，SQL 仍在客户端执行；内置交互式 REPL，支持实时读取 schema 的 `Tab` 补全（关键字、表/视图、列名与 dot 命令）。 |

---

## 架构总览

各层自上而下单向依赖，跨层通过接口解耦：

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

## 快速开始

### 安装

```bash
# 作为 Go 驱动引入
go get github.com/eslizn/cbs

# 安装命令行工具（可选）
go install github.com/eslizn/cbs/cmd/cbs@latest
```

### Go 示例

```go
package main

import (
	"database/sql"
	"fmt"
	"log"

	_ "github.com/eslizn/cbs"
)

func main() {
	// 只需替换 DSN 即可在内存、本地文件与多云容器间切换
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

> **提示**：CBS 对 `mode` 采用与 SQLite 一致的三态语义——默认 `mode=rwc`（不存在时创建；携带 `daemon` 参数时默认 `mode=ro`），`mode=rw` 要求数据库已存在，`mode=ro` 为只读。

---

## 存储后端与 DSN

| 后端 | DSN 格式 | 说明 |
| --- | --- | --- |
| **内存数据库** | `:memory:` | 仅驻留内存，直写模式绕过 WAL |
| **本地文件 / URI** | `/path/to/file.db`<br>`file:/path/to/file.db?mode=rwc` | 兼容标准 SQLite 文件格式；`mode=rw` 要求文件已存在 |
| **[本地目录容器](cloud/backend/fs/README.md)** | `s3:///path/to/container?db=app.db&mode=rwc` | 适合本地开发与测试；`mode=rw` 要求库已存在 |
| **[S3 / 兼容存储](cloud/backend/s3/README.md)** | `s3://key:secret@s3.region.amazonaws.com/bucket?db=app.db` | 支持 `region`、`path_style=1`、`cache_dir` |
| **[CloudBase (TCB)](cloud/backend/tcb/README.md)** | `tcb://secret-id:secret-key@endpoint/bucket/app.db` | 腾讯云对象存储容器后端，另见 [TCB 说明](docs/tcb-backend.md) |
| **[GCS](cloud/backend/gcs/README.md)** | `gcs://bucket?db=app.db&access_token=...` | Google Cloud Storage 容器后端 |
| **[Azure Blob](cloud/backend/azure/README.md)** | `azure://account/container?db=app.db&account_key=...` | Azure Blob Storage 容器后端 |
| **Daemon 只读** | `s3:///path/to/container?db=app.db&daemon=/path/to/cache` | 通过共享块缓存 daemon 读取（支持 FS / S3 / GCS / Azure，仅限 `mode=ro`） |

完整参数与错误处理见 [使用说明](docs/usage.md) 与 [存储后端总览](cloud/backend/README.md)。

---

## 命令行与共享缓存 Daemon

### 交互式 SQL 客户端

```bash
cbs                                                       # 默认打开 :memory:
cbs -s /path/to/file.db                                   # 打开本地 SQLite 文件
cbs --source "s3:///path/to/container?db=app.db&mode=rwc" # 打开 CBS 容器
```

在交互式终端中按 `Tab`，可基于当前数据库 schema 实时补全 SQL 关键字、表/视图名、列名以及 `.tables`、`.schema` 等 dot 命令；通过管道或重定向输入时自动切换为非交互模式。

### 共享只读块缓存 Daemon

```bash
# 默认缓存目录为系统临时目录下的 cbs-daemon，默认块大小 4M（自动适配首个挂载容器）
cbs daemon

# 自定义缓存目录、最大缓存容量、块大小与日志级别
cbs --log-level debug daemon \
  --cache-dir /path/to/cache \
  --cachesize 1G \
  --block-size 4M
```

客户端通过 `daemon=/path/to/cache` 连接同一目录，SQL 解析与执行仍在客户端完成，daemon 仅负责块读取与共享缓存。

---

## SQLite 兼容性

CBS 的 SQLite 兼容性是**逐项差分验证的实验性子集**，不宣称完整等价于官方 SQLite。基于 `sqlite-3.55.0` 参考基线，共跟踪 **297** 项能力（**281** 项 `Supported`、**0** 项 `Partial`、**0** 项 `Unsupported`、**16** 项显式 `Out of scope`）。

<details>
<summary>展开 12 大类目兼容性明细（来源：<code>docs/sqlite-compatibility-status.md</code>）</summary>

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

## 文档导航

| 文档 | 内容 |
| --- | --- |
| [使用说明](docs/usage.md) | 完整 DSN 参数、CLI、daemon 只读模式与日志格式 |
| [功能概览](docs/features.md) | SQL、DDL/DML、存储引擎、扩展与云端能力清单 |
| [SQLite 兼容性审计](docs/sqlite-compatibility.md) | 差分验证范围、已知限制与边界说明 |
| [兼容性状态表](docs/sqlite-compatibility-status.md) | 自动生成的 SQLite 3.55.0 兼容性矩阵 |
| [性能与基准](docs/performance.md) | Benchmark 运行方法、比较报告与资源测试 |
| [开发与发布](docs/development.md) | 构建流程、门禁与发布规范 |
| [CloudSQLite 对齐说明](docs/cloudsqlite-alignment.md) | 容器格式、OCC 与 daemon 协议对齐细节 |
| [TCB 后端说明](docs/tcb-backend.md) | 腾讯云 CloudBase 接入配置 |
| [存储后端总览](cloud/backend/README.md) | 各云后端实现说明与契约测试 |

---

## 构建、测试与许可证

```bash
CGO_ENABLED=0 go build ./...    # 纯 Go 构建（零 CGO）
go vet ./...                    # 静态检查
go test ./... -count=1          # 全量单元测试
go test -race -count=1 ./...    # 竞态检测测试
```

本项目基于 [MIT License](LICENSE) 开源。
