# CloudSQLite 对齐与缺口补齐方案

本方案以 SQLite 官方 Cloud Backed SQLite 文档为参考，目标是明确 CBS
项目的兼容边界，而不是机械复制官方 C API。官方 CloudSQLite 同时包含
daemonless VFS、共享 block cache daemon、云存储 primitives、PRAGMA 和
诊断虚拟表；CBS 是 Go `database/sql` 引擎，因此 C ABI 和 CLI 命令名不属于
必须复制的接口。

## 目标分层

| 层次 | 目标 | 验收方式 |
| --- | --- | --- |
| 存储格式 | manifest、block、`bcv_kv.bcv` 可与官方实现互操作 | 固定 fixture、官方 SQLite reopen、manifest round-trip |
| daemonless 行为 | 云端读写、上传、轮询、OCC、cleanup 与官方语义一致 | reference differential + 多 writer 测试 |
| Go 管理 API | 提供 primitives 的 Go 等价 API | API contract tests |
| daemon | 在 VFS/block 层共享 cache，保持客户端本地执行 SQL | 多进程、cache、poll、crash 测试 |
| secure container | 凭证验证、cache 加密和 key 生命周期 | 权限、重启、泄露和失败注入测试 |
| C API/CLI | 不复制 C ABI；CLI 仅保留必要的开发工具 | 文档明确标注 Go-native 差异 |

## 关键语义

### DSN mode

SQLite 标准语义为：

| 模式 | 不存在时 | 权限 |
| --- | --- | --- |
| `ro` | 失败 | 只读 |
| `rw` | 失败 | 读写 |
| `rwc` | 创建后打开 | 读写 |

当前项目曾将 `rw` 和 `rwc` 归一为创建模式。补齐时必须保留三态，避免把
`rw` 的“必须已存在”语义丢失：

- 无显式 mode 的旧 DSN 暂保持当前默认创建行为，以减少兼容性破坏；
- 显式 `mode=rw` 严格要求文件/容器/数据库已存在；
- 显式 `mode=rwc` 才允许创建；
- `mode=ro` 永不创建，也不产生本地 WAL、manifest 或 cache 写入；
- local、filesystem CBS、S3 CBS 三种路径都必须有相同的 mode contract。

本方案选择兼容策略：显式 `mode=rw` 的标准语义优先；仓库内所有需要创建
数据库的调用方统一改用 `mode=rwc`。没有显式 mode 的旧调用继续映射到创建
模式，并在迁移说明中明确这一历史行为。

### Legacy manifest

官方 block ID 长度范围为 16–32 字节。当前实现允许 12 字节，属于历史兼容
扩展。迁移规则为：旧 12 字节 manifest 可以读取和上传原有 block，但新建
manifest 和新写入 manifest 拒绝小于 16 字节的 `NameBytes`。这避免破坏旧数据，
同时不再产生新的非标准格式。

### Daemon 边界

daemon 不是 SQL RPC server。正确分层为：

```text
database/sql + parser + executor + pager
                         |
                    vfs/cbs client
                         |
          block fetch / pin / prefetch protocol
                         |
                    cache daemon
                         |
                  Cloud Backed SQLite
```

daemon 第一版也必须对齐官方 IPv4 TCP address/port 模型，默认只监听
`127.0.0.1`，并提供共享 block cache 和只读数据库访问；
daemonless 模式继续提供读写。SQL、事务、prepared statement 和行迭代仍在
客户端进程内完成，避免逐行 RPC 和改变 SQLite 事务语义。

在 secure container、cache 加密和凭证生命周期完成前，daemon 不监听 TCP，
也不允许跨主机访问；鉴权依赖官方 PASS/auth callback 语义，不能用 Unix
socket 文件权限替代官方协议。

## 缺口补齐阶段

### Phase 0：兼容性矩阵和基线

- 记录官方行为、CBS 当前行为、差异、是否适用于 Go 实现和测试证据；
- 固定 manifest、block ID、block size、`bcv_kv.bcv` fixture；
- 明确所有 intentional deviation，禁止把 C API 缺失误报为 Go 功能缺失。

### Phase 1：daemonless storage primitives

- 校准 block ID 16–32 字节约束和 MD5 block sharing；
- 增加旧 12 字节 manifest 的只读/写回兼容测试，并禁止新建 12 字节 manifest；
- 增加 create、destroy、upload、download、copy、delete、list、cleanup 的
  Go API；
- 增加显式 `Poll`/`Upload` API；
- 补齐 manifest、KV、OCC、cleanup 的跨实现测试；
- 补齐 `ro/rw/rwc` 的 local/CBS 回归测试。

### Phase 2：Go-native 管理接口

提供 Go API，而不是复制 C 函数名：

```go
type Container interface {
	Poll(ctx context.Context, name string) error
	Upload(ctx context.Context, name string) error
	ListDatabases(ctx context.Context) ([]DatabaseInfo, error)
	Stats(ctx context.Context) (Stats, error)
}
```

若确实需要 SQL 诊断入口，再增加 `bcv_*` 等价 PRAGMA/virtual table，并为
每个接口建立行为测试。

### Phase 3：VFS/block-cache daemon

- 抽象 `vfs/cbs` 的 block cache provider；
- 实现 daemon client 和官方 IPv4 TCP transport；
- 支持 block fetch、prefetch、pin/unpin、cache stats；
- 支持多个客户端只读访问同一 cache；
- 支持 daemon 重启、客户端断连、读取快照和 poll；
- 保持 daemonless read/write 路径不变；
- 严禁把 SQL rows、事务和 prepared statement 设计成 daemon RPC。

### Phase 4：secure container

- daemon 端保存 Cloud Backed 存储能力；
- client 连接时使用 cloud credentials 完成权限证明；
- secure container 的 cache 使用 AES 加密；
- 定义 key 交付、daemon 重启、凭证过期、客户端断开和 crash 语义；
- 增加 cache 文件泄露和错误恢复测试。

### Phase 5：conformance、性能和发布门禁

- daemonless 和 daemon 分别建立 reference differential suites；
- 增加多进程读、poll、upload/OCC、cleanup、crash、secure cache 测试；
- block 级性能必须覆盖 cache hit、cache miss、prefetch 和并发读；
- release gate 只有在标准语义、Go-native 差异和已知限制均有记录后通过。

## 测试工具目录

用户 CLI 只保留：

```text
cmd/cbs/
```

测试、coverage、fuzz、benchmark、compatibility gate 和 conformance runner
统一迁移到 `internal/`：

```text
internal/conformance/runner/
internal/tools/compatgen/
internal/tools/coveragegate/
internal/tools/changedcoverage/
internal/tools/fuzzgate/
internal/tools/benchcmp/
internal/tools/benchcmpreport/
internal/tools/compatibilityperfgate/
internal/tools/compatibilityreleasegate/
```

`benchcmp/` 下的 benchmark fixture 可继续保留为测试包；它不是用户 CLI。

## 第二轮 review 结论与实施决策

以下内容已经明确，不再含糊：

1. daemon 是 VFS/block-cache daemon，不是 SQL RPC daemon；
2. daemon 第一版只做 `127.0.0.1` 官方 TCP address/port、共享 cache、只读访问；
3. daemonless 读写保持现有能力；
4. C ABI 和官方 CLI 名称不作为 Go 项目硬性兼容目标；
5. 测试工具移到 `internal/`，`cmd/cbs` 保留；
6. `conformance` 的机器输入和验证代码继续保留。

第二轮 review 已确定以下实施决策：

- 显式 `mode=rw` 采用 SQLite 标准的“必须已存在”，创建调用改用 `rwc`；
- 旧 12 字节 manifest 兼容读取，但新 manifest 只允许 16–32 字节；
- daemon 首版只绑定 `127.0.0.1` 的官方 TCP endpoint，secure container 是开放
  非本机访问前的强制门禁；
- 迁移测试工具前，必须先更新所有 `cmd/...` 的 CI、Makefile、文档和测试构建
  路径，避免目录迁移后出现隐藏引用。

## 可行性 review

### 结论

没有发现会阻止 CBS 实现“内部 Go daemon”的架构性卡点。daemonless 读写路径、
backend 抽象、WAL、OCC 和进程级文件锁可以继续复用。主要工作量集中在把当前
`vfs/cbs.File` 使用的进程内 cache 提取为可替换的 block-cache provider。
当前 `vfs/cbs.Snapshot.Cache` 是具体的 `*cache.Cache`，`File` 还直接依赖
具体的 `*cache.PageRef`；因此仅增加一个 `backend.Backend` socket 代理不足以
接入 daemon，必须先抽象 block read result、Release/lease 和 pin 生命周期。

“与官方 `blockcachevfsd` 直接协议互操作”需要先固定和审阅官方 Fossil 源码。
官方源码树已提供 `src/blockcachevfs.c`、`src/blockcachevfsd.c`、
`src/blockcachevfs.h`、`src/bcvutil.h` 和 `src/bcvencrypt.c/h`；因此协议对齐
是可验证的，但必须先固定 Fossil check-in、源码 checksum、socket framing、
message types、cache file layout 和 secure key-exchange fixture，不能根据网页
行为自行臆造协议。

### 风险分级

| 风险 | 等级 | 处理方式 |
| --- | --- | --- |
| `vfs/cbs.File` 当前持有具体 snapshot/cache/PageRef | 高工作量 | 先抽象 block-cache provider、block ref 和 Release/lease，再接本地/daemon 两种实现 |
| 多客户端 pin/unpin 与 eviction | 高 | 以 block lease 和引用计数为协议核心，先做只读查询 |
| daemon 崩溃和客户端断开 | 中高 | 首版只允许只读事务，连接断开直接释放 lease |
| secure cache/key exchange | 中高 | 放到 daemon MVP 后；安全能力完成前禁止 TCP |
| backend credential provider | 中 | 保留 Azure/GCS/S3 现有 backend，daemon 只调用统一接口 |
| WAL/OCC 与 daemon 只读模式 | 低 | daemon 不承载写 WAL；写入继续走 daemonless/OCC 路径 |
| SQL RPC 性能和事务语义 | 高 | 明确不采用 SQL RPC，客户端本地执行 SQL |
| 官方 daemon wire compatibility | 前置依赖 | 固定官方源码/header/checksum，逐项实现并用 fixture 对比 |

### 建议的可行性闸门

在进入完整 daemon 实现前，先完成一个不改变对外 driver API 的内部 spike；
第一步本身需要一个小型内部抽象改造，但不改变 local/CBS 的默认行为：

1. 固定官方源码版本，并提取 daemon socket/framing/cache/key-exchange contract；
2. 将 `Snapshot.Cache` 改为最小 block-cache/provider 接口；
3. 将具体 `PageRef` 依赖收敛为 bytes + Release/lease 抽象；
4. 一个 daemon 进程打开现有 CBS container；
5. 两个客户端通过官方 TCP endpoint 读取同一数据库；
6. daemon 只传输 block，不传输 SQL rows；
7. 客户端完成本地 SQL 查询和事务快照；
8. 客户端断开后，daemon 能释放所有 block lease；
9. daemonless 读写和现有 OCC 测试保持不变；
10. 与官方 daemon 的 framing、cache layout 和 secure attach fixture 对比通过。

该 spike 通过后，daemon 方案可继续；失败时只需回退 daemon client/provider，
不会影响现有 engine、driver 或 daemonless backend。

协议消息和待验收 fixture 记录在
[`official-daemon-protocol.md`](official-daemon-protocol.md)，官方源快照位于
[`third_party/cloudsqlite/2026-07-14/`](../../third_party/cloudsqlite/2026-07-14/)。

## 全局可行性复核

本轮复核新增以下前置闸门：

1. **官方 reference 必须先固定**：public header 定义了 VFS/client API，但
   daemon IPC 的具体 framing/message 仍需要从官方 `blockcachevfsd.c`、
   `blockcachevfs.c` 和官方测试中提取。实现前必须固定 Fossil check-in、
   checksum，并能在 CI 构建或运行官方 reference daemon。
2. **官方 cache 文件格式必须对齐**：官方 daemon 管理的是跨进程共享的持久化
   cache directory/file，包含 eviction、锁、dirty/pin 状态和 secure encryption
   语义；不能直接把当前进程内 `cloud/cache.Cache` 通过 socket 转发后宣称兼容。
3. **client/VFS 管理面需要补齐**：官方 client 支持 VFS create/destroy、
   attach/detach 多个 container、自动发现 daemon，以及不依赖具体数据库路径的
   `bcv_container`/`bcv_database`/`bcv_block`/`bcv_http_log` 诊断入口。当前
   `database/sql` DSN 主要是一容器/一数据库连接，需要定义 Go API 到这些能力的
   映射，或明确哪些 C client surface 不适用于本项目。
4. **daemon 模式写入必须早期拒绝**：官方 daemon VFS 是只读；当前 daemon client
   不得意外创建 WAL、dirty block 或调用 upload。读写只允许 daemonless 路径。
5. **secure auth 不能后补协议**：官方 auth callback、secure attach、key delivery、
   credential expiry 和 crash recovery 必须进入同一套 versioned contract 和
   black-box tests，不能先做一个不兼容的简化协议再迁移。

因此，当前没有“无法实现”的卡点，但有三个实现前硬门槛：官方 reference 固定与
构建、cache 文件/锁/加密格式提取、client attach/daemon lifecycle contract。三者
完成后，剩余工作是可控的 Go 层重构和协议实现。

## 当前落地状态（2026-08-25）

上述前置闸门已经落地为代码和测试：官方 CloudSQLite 源码固定在
`third_party/cloudsqlite/2026-07-14/`，Go 实现包含官方 TCP framing、attach/hello/read/end/
prefetch/vtab/pass、blocksdb/cachefile、LRU/MRU、secure AES cache、client provider 和
只读 daemon；CI conformance job 会编译官方 C daemon，并用 Go client 对真实进程做黑盒
帧互操作测试。全量 `go test`、race、vet、build、staticcheck 和修复版 Go 工具链下的
govulncheck 已通过。

发布审计中已通过以下硬门禁：固定官方源码构建、官方 C daemon fixture 的真实
HTTP-backed secure READ/PREFETCH/VTAB/MRU/END、daemon restart/lock、全量 race、
性能回归、release manifest、staticcheck 和 govulncheck。

边界增强也已闭环：backend 对象保留 HTTP `Date`/`Last-Modified` 原始值并由
`bcv_kv_meta` 按官方格式输出；filesystem 在没有 HTTP transport 时生成规范
RFC 1123 值。官方 secure fixture 已扩展为四个 block、两个 cache slot，覆盖
并发 pin、确定性 eviction、MRU、PREFETCH、END 和加密 cache slot 解密。
2026-08-25 的基线提交已在远程 GitHub Actions 完成 Linux test、reference
conformance、performance/release gate、staticcheck 和 govulncheck。当前未推送
改动中的四 block/两 slot 官方 daemon fixture 仍需由下一次 CI 完成远程确认。

## 2026-12-31 合规优化与上游对齐补齐状态

严格遵循 Cloud Backed SQLite 官方标准（单一 `manifest.bcv` v4、固定大小
`<UPPER_HEX>.bcv` 不可变块、`bcv_kv.bcv`、本地 WAL、官方 TCP `blockcachevfsd` 协议，
不拆分 manifest、不上传 WAL/patch），已一次性落地以下合规改进与上游缺口同步：

### S3 合规吞吐与扩展性优化
- **S3 零拷贝上传与批量 GC**：`cloud/backend/s3` 在 `Put`/`PutIfMatch` 中对
  `io.ReadSeeker` 走零拷贝快速路径；新增可选 `backend.BatchDeleter`（`DeleteObjects`
  单 RPC 最多 1000 key，`Quiet: true`，缺失 key 幂等成功）。
- **并发上传与条件轮询**：`cloud/upload` 支持 `DefaultConcurrency = 10` /
  `MaxConcurrency = 32` 并发块上传，配合 `Tracker.AppendBlocks` 单次原子写状态；
  新增 `FetchManifestIfChanged`（`If-None-Match` 304 快速路径）。
- **GC 与锁续期**：`cloud/cleanup` 对齐官方 `cleanup.lock` 命名，支持 `Options.FindOrphans`
  开关、单遍 `b.List` 孤儿扫描、`backend.BatchDeleter` 批量删除及后台心跳续期释放最新 ETag。
- **缓存与连接池**：`cloud/cache` 与 `internal/daemon/cachefile` 支持 `SoftLimit` 溢出槽位
  及释放后收缩；`driver.Connector` 共享单个 `SoftLimit: true` 块缓存；只读 `filePager`
  配备有界 `pageCache` 并在快照切换时失效；支持 `cache_slots`、`cache_size`、`nrequest`、
  `poll_interval`、`autoupload`、`http_timeout` DSN 参数。
- **Daemon 单飞与日志限流**：`cachefile.Manager` 按 blockID 对并发 `Ensure`/`EnsureSecure`
  做 singleflight 去重；`service.NewWithOptions` 与 CLI 新增 `--httptimeout`、
  `--httplogtimeout`、`--httplognentry`。

### Go-native 容器管理 API 与 `bcv_*` 诊断表
- **容器与连接管理接口**（`driver/container.go` 并在根包 `cbs` 重新导出）：
  - `CreateContainer`（强制新建容器 `NameBytes` 在 `16..32` 范围，拒绝旧 12 字节；
    `BlockSize` 为 `4 KiB..64 MiB` 的 2 的幂）、`DestroyContainer`、`ListDatabases`；
  - `UploadDatabase`（叠加未 checkpoint 的本地 WAL、MD5 前缀去重、并发 PUT、OCC 提交）、
    `DownloadDatabase`（并发 GET、页头字节 18/19 归一化为 `1, 1` 回滚模式并按 `DBSizePages` 截断）；
  - `CopyDatabase`（manifest 级零块复制克隆）、`DeleteDatabase`（全活跃库引用计数保护，
    仅将无引用块加入 `DelBlocks` 并解除子库 `ParentID`）；
  - `*driver.Conn` 方法与 `*sql.Conn` 包装：`Poll`、`Upload`、`Prefetch`、`Revert`。
- **daemonless `bcv_*` 精度对齐**：`bcv_container.ncleanup` 返回真实 `len(DelBlocks)`；
  `bcv_database`/`bcv_block` 遍历所有 manifest 库并输出真实 `ncache`/`ndirty`/`walfile`/
  `nclient`/`nprefetch`/`ntrans` 与追加脏块的 `NULL blockid`；`bcv_stat` 返回真实
  `nlock`/`ncache`/`cachesize`/`memory_used`/`memory_highwater`/`memory_manifest`；
  通过 `observingBackend` 补齐 daemonless `bcv_http_log` 并透传 `PRAGMA bcv_client`（及
  `'prefetch'`），同时仅在底层后端实现 `BatchDeleter` 时暴露批删接口。

### SQLite 3.55.0 同步项
- `json_array_insert()` / `jsonb_array_insert()`（含 `[#]` / `[#-1]` / 自动创建数组与错误语义）。
- `ALTER TABLE ... ALTER [COLUMN] col SET/DROP NOT NULL [ON CONFLICT ...]`、匿名
  `ADD CHECK (...) [ON CONFLICT ...]` 及 `ADD` 保留关键字列名引用保护。
- `REINDEX [schema.] [EXPRESSIONS | name]` 与内建 collation（`BINARY`/`NOCASE`/`RTRIM`）。
- `PRAGMA wal_checkpoint(NOOP)`（本地及 CBS `autoupload=0` 均不触发 checkpoint/上传）。
- `VACUUM INTO 'file:...?reserve=N'`、`:memory:` 原地 `VACUUM`、CBS 容器原地 `VACUUM`。
- R-Tree 尾部 `+aux` 辅助列（上限 100、`_rowid` shadow DDL `,a0,a1,...`、无亲和性、
  节点分裂与重开持久化）。

