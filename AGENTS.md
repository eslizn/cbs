# AGENTS.md — CBS Developer Reference

## 构建与测试

```bash
go build ./...                  # ✅
go vet ./...                    # ✅
go test ./... -count=1          # ✅ 全部通过
go test ./... -count=1 -race    # ✅
```

## 架构

```
┌──────────────────────────────────────────────────────────┐
│  driver/            database/sql 驱动                     │  ← 用户入口
├──────────────────────────────────────────────────────────┤
│  sql/lexer → sql/parser → sql/analyzer   SQL 前端         │
├──────────────────────────────────────────────────────────┤
│  exec/              执行器（tree-walking interpreter）     │
├──────────────────────────────────────────────────────────┤
│  engine/            存储引擎（format / btree / pager / wal / sorter）│
├──────────────────────────────────────────────────────────┤
│  vfs/               VFS 抽象（os / cbs / membuf）         │
├──────────────────────────────────────────────────────────┤
│  cloud/             CBS 容器（manifest / upload / cleanup / backend）│
└──────────────────────────────────────────────────────────┘
```

自上而下单向依赖，跨层通过接口解耦。

## 模块速查

| 包 | 用途 | 关键类型 |
|---|---|---|
| `.`（根） | 驱动注册 `import _ "github.com/eslizn/cbs"` | `Cleanup`, `ErrCleanupRunning` |
| `engine/format` | SQLite 文件格式 | `Page`, `Cell`, `Record`, `Value`, `DBHeader`, `DecodeRecord`, `EncodeRecord` |
| `engine/btree` | B-Tree 读写 | `TableCursor`, `IndexCursor`, `SplittingInserter`, `Deleter` |
| `engine/pager` | 页缓存 + 事务 | `Pager`, `WriteablePager`, `Tx`, `TxRead`/`TxWrite`, `BTreePageCacher`, `DirectWriter`, `pageCache` (cache.go) |
| `engine/wal` | WAL v2 | `File`, `Open`, `Append`, `Checkpoint` |
| `engine/sorter` | 外部归并排序 | `Sorter`, `Entry`, `CompareKeys` |
| `errs` | SQLite-compatible result/extended errors | `Code`, `Error`, `Is`, `As` |
| `sql/lexer` | 词法分析 | `Lexer`, `Token`, `Kind` |
| `sql/parser` | Pratt 解析器 | `Parse`, `Error`, `Parser` |
| `sql/analyzer` | 语义分析 | `Catalog`, `Table`, `Column`, `Analyze`, `Affinity` |
| `sql/ast` | AST 定义 | `Stmt`, `SelectStmt`, `Expr`, `FuncCall`, `InsertStmt` |
| `exec` | 执行器 | `Iterator`, `Row`, `Sort`, `Filter`, `Project`, `HashAggregate`, `HashJoin`, `NestedLoopJoin`, `InsertExec`, `UpdateExec`, `DeleteExec` |
| `driver` | database/sql 驱动 | `Driver`, `Connector`, `Conn`, `Stmt`, `Rows`, `Tx`, `DSN` |
| `cloud/backend` | 后端接口 | `Backend`, `Object`, `PutIfMatch` |
| `cloud/upload` | 上传 + OCC | `Uploader`, `Rebase`, `Commit`, `Tracker` |
| `cloud/cleanup` | 块回收 | `Run`, `Options`, `Stats` |
| `vfs` | VFS 接口 | `File`, `VFS`, `LockLevel` |
| `vfs/os` | 本地文件 VFS | `Open`, `ReadAt`, `WriteAt` |
| `vfs/cbs` | CBS 容器 VFS | `File`, `Snapshot`, `SwapSnapshot` |
| `vtab` | 虚拟表框架（FTS + R-Tree） | `Module`, `Table`, `Cursor` |
| `sqlite` | 本地 SQLite 驱动注册 | `init()` |
| `vfs/membuf` | 内存 VFS | `New` (只读), `NewRW` (读写, auto-grow) |

## 执行器算子

```
TableScan ─→ Filter ─→ IndexLookup ─→ Sort ─→ WindowSort ─→ Project ─→ Distinct ─→ Limit
    │                  │                          │
    │            NestedLoopJoin / HashJoin   HashAggregate
    │                  │
    │            UnionAll / SetOp
    │                  │
    │            CteScan / RecursiveCteScan
```

| 算子 | 说明 |
|------|------|
| `TableScan` | 全表扫描（B-Tree cursor） |
| `IndexLookup` | 二级索引探测（等值前缀 + rowID 回表） |
| `Filter` | WHERE 求值 |
| `Sort` | 排序（< 2 MiB 内存，≥ 阈值外部归并） |
| `WindowSort` | 窗口函数（分区排序 + 多函数计算） |
| `HashAggregate` | 哈希聚合（GROUP BY） |
| `HashJoin` | 哈希 JOIN (单列 int64 快速路径 + 通用二进制 key) |
| `NestedLoopJoin` | 嵌套循环 JOIN (支持 INNER/LEFT/RIGHT/FULL) |
| `UnionAll` | UNION / UNION ALL / INTERSECT / EXCEPT |
| `Project` | 投影求值 |
| `Distinct` | 流式去重 |
| `Limit` | LIMIT/OFFSET |
| `CteScan` | CTE 物化扫描 |
| `RecursiveCteScan` | 递归 CTE（fixpoint） |

## 接口契约

### vfs.File
```go
type File interface {
    ReadAt(ctx context.Context, p []byte, off int64) (int, error)
    WriteAt(ctx context.Context, p []byte, off int64) (int, error)
    Truncate(ctx context.Context, size int64) error
    Sync(ctx context.Context, flags SyncFlags) error
    FileSize(ctx context.Context) (int64, error)
    Lock(ctx context.Context, level LockLevel) error / Unlock(...)
    SectorSize() int
    Close() error
}
```

### exec.Iterator
```go
type Iterator interface {
    Schema() *Schema
    Open(ctx context.Context) error
    Next(ctx context.Context) (*Row, error)
    Close(ctx context.Context) error
}
```

### cloud.Backend
```go
type Backend interface {
    List(ctx context.Context, prefix string) iter.Seq2[ObjectInfo, error]
    Get(ctx context.Context, key string) (Object, error)
    Put(ctx context.Context, key string, data io.Reader, opts PutOptions) (ETag, error)
    PutIfMatch(ctx context.Context, key string, data io.Reader, ifMatch ETag) (ETag, error)
    Delete(ctx context.Context, key string) error
}
```

## 并发约束

- 每连接最多一个写事务（pager 单写者）
- 多写者冲突通过 manifest OCC 串行化
- 读连接 prepare 时检测 manifest 过期并自动 reload
- `sql.DB.SetMaxOpenConns` ≤ cache_slots / 8

## 测试覆盖

| 维度 | 状态 |
|------|------|
| 语法测试 | 68 测试覆盖全部 SQLite 语法类目 |
| 单元测试 | 20 包通过 + HashJoin / membuf 专项测试 |
| Fuzz | 8 目标，8.4M+ execs 零 crash |
| 互操作 | sqlite3 CLI 双向通过 |
| 异常注入 | fault 框架 + 9 测试 |

## Go 版本

最低 Go 1.23。外部依赖：`aws-sdk-go-v2`（S3）、`go-cmp`（测试）。

## 性能特性

- **页面缓存** (`pageCache`): 缓存 raw + parsed BTreePage，惰性解析，DirectWrite 模式
- **Int64 快速路径**: HashJoin 单列整数等值 JOIN 使用 `map[int64][]*Row`，零分配 key
- **缓冲区复用**: TableScan/IndexLookup 复用 `[]Value`/`[]SerialType` 解码；NestedLoopJoin 复用合并缓冲区
- **Prepared stmt 缓存**: INSERT...VALUES 预编译列映射和表达式，跨 Exec 复用
- **DirectWrite 模式**: 内存数据库绕过 WAL，页面直接写入 membuf
- **零拷贝 dirty read**: `Tx.Page()` 返回 dirty buffer 直接引用（无需 copy）

## 提交规范

```
feat: 功能描述
fix: 修复描述
refactor: 重构描述
docs: 文档更新
```
