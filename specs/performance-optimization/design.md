# 性能优化设计

## 基线与目标

基线来自 2026-08-25 的 Apple M3 Pro / darwin-arm64 / Go 1.26.4、`BENCHTIME=2s`、三次样本中位数：

| 场景 | CBS | 主要证据 | 第一阶段目标 |
| --- | ---: | --- | --- |
| Insert Single file | 5.45 ms | `Tx.Commit -> WAL.Commit -> Sync`，并有 refresh/stat | 不削弱 `SyncFull`；拆分并减少可消除刷新/metadata 工作 |
| Select Indexed file | 53.0 us | statement snapshot、页读取/记录解码分配 | <= 35 us，<= 40 KiB/op |
| Select Join file | 691 us | 每次 HashJoin 复制右表、建桶 | <= 350 us，<= 300 KiB/op |
| Select FullScan file | 2.38 ms | 39k allocs/op，但 profile 含 seed | 先建立 loop-only attribution；不设实现前归因目标 |

这些是同一机器上的工程目标，不是跨环境承诺。每一阶段以五次样本中位数和 `benchstat` 式相对变化评审；任何结果必须同时通过 correctness 门禁。

## 总体策略

```text
测量归因
  -> 文件查询快照成本
  -> Join 计划选择
  -> HashJoin 内存复用
  -> 解码热路径（仅在隔离测量确认后）
  -> 写入可观测性与批量建议
```

默认持久化、SQL 可见语义、WAL 读视图和 CBS OCC 是所有阶段的硬约束。

## 1. 基准与归因基础设施

现有 cross-driver benchmark 将建库、seed 和计时循环置于同一个进程；`-memprofile` 是进程级采样，因此不能单独证明 loop 内的分配来源。

新增三个内部 benchmark/harness 层：

1. `driver` 端到端层，保留现有 `database/sql` 场景，用于与 modernc/ncruces 对比。
2. `exec`/`pager` 隔离层，预建数据库和查询计划后仅测 `Open/Next/Close`，分别覆盖 index lookup、hash join、table scan 和 snapshot。
3. profile 生命周期层，在开始计时后开启 CPU/alloc profile、循环结束立即停止，输出按场景命名的 profile。

该层只产生测试工具和可复现数据，不进入生产请求路径。它为后续优化提供可证伪指标，并防止把 seed/GC 噪声当成执行器回归。

## 2. File 查询快照

### 当前路径

autocommit file 查询调用 `Stmt.queryPager`，它创建 `WriteablePager.Snapshot`；WAL Snapshot 先执行 `refreshLocked`，随后复制整个 `pageMap`。`refreshLocked` 还会执行文件替换检测和 WAL header 读取。读视图在 Rows 关闭时释放。

### 设计

把 WAL 的可见索引表示为不可变的 `committedIndex`：`pageMap`、`mxFrame`、`committedSize`、`epoch`。提交、外部 refresh 或 reset 在 WAL mutex 内构造新索引并一次替换；新 Snapshot 仅捕获当前索引引用，而不是复制 map。Snapshot 仍持有其捕获的 epoch，保证 statement 期间所有页读取看见同一版本。

文件重建是关键边界：Snapshot 不能把旧 index 用到已 Reopen 的新 WAL fd。实现须让 Snapshot 同时持有对应的只读文件 epoch，或在 checkpoint/reopen 前等待该 epoch 的读视图归零。不能仅复用当前 `w.file` 指针。

`refreshLocked` 继续在每个新 statement 创建时执行一次，以维持跨进程 WAL 可见性；同一 Snapshot 的多页读取不得重复 refresh。无 WAL、显式读事务和已有 statement transaction 维持现有零额外快照路径。

### 取舍

copy-on-write 把复制成本从“每个 SELECT”移至“有可见 WAL 变化时”，读多写少工作负载获益最大。写放大随活跃页数增加，必须受 profile 与并发读视图测试约束；若写侧退化超阈值，采用引用计数的稀疏增量索引而不是全 map copy。

## 3. JOIN 计划选择与 HashJoin

### 计划顺序

当前 planner 在 INNER equi-join 时先选择内存允许的 HashJoin，再尝试参数化 IndexLookup。因此 `t1.a = t2.a` 即使 `t2(a)` 有索引，也会重建整个 `t2` HashJoin。

调整为：

1. 保留 FULL/RIGHT/非等值 JOIN 的既有语义分支。
2. 对 INNER/LEFT 等值 JOIN，先检测内表能否使用等值前缀 IndexLookup，且所有 lookup key 仅引用外侧 slot。
3. 无可用索引、内表过大或成本估计明确偏向全扫描时，选择 HashJoin；超过内存阈值仍走 MergeJoin。

第一版不引入持久统计信息。安全启发式仅依赖已知条件：内表 index、等值键、外表存在过滤/rowid 范围或显式小 LIMIT；其余情况保留当前 HashJoin。`EXPLAIN` 增加稳定的物理算子断言用于计划回归测试。

### HashJoin 内存

HashJoin 继续复制来自可复用 scan buffer 的 TEXT/BLOB，不能借用上游切片。优化是把 arena 变成有上限的可复用工作区：`Open` 重置长度，`Close` 在不超过预算时保留容量，超预算时释放。entries、value blocks、byte blocks 都遵守统一预算；同时记录 build row/byte 数用于 benchmark 指标。

第二阶段才评估投影裁剪或 rowid 延迟回表。这两种方案会改变计划接口和列可见性，必须在隔离 benchmark 证明 arena reuse 仍不足后再进入范围。

## 4. 记录解码

`TableScan` 与 `IndexLookup` 已使用 `DecodeRecordInto` 复用缓冲区。因此只在 loop-only profile 确认解码仍是查询时的主导分配后再修改。

候选方案按风险排序：

1. 审计所有查询热路径是否绕过 `DecodeRecordInto`，并修复可安全复用的调用点。
2. 对仅用于比较/索引 key 的记录解码最小列集，而不是解整条 record。
3. 仅在 Row 生命周期受控处引入列投影下推；`database/sql.Rows` 可见值和 TEXT/BLOB 所有权必须保持不变。

## 5. 写路径可观测性与策略

默认 `WAL.Commit` 的 `SyncFull` 不改变。先在 benchmark-only 计时器或可注入 observer 中记录：WAL refresh、header scan、frame write、sync、main-file replacement/stat、manifest/OCC commit。计时器在默认运行时零开销或关闭。

随后执行两个不改变 durability 的优化：

1. 避免同一 commit 内已知本地 WAL 状态的重复 refresh/reopen/stat。
2. 复用 WAL header/frame 临时缓冲，减少单条写的分配。

更弱同步、异步 checkpoint 或组提交属于显式后续功能，必须独立设计；只有 opt-in API、故障语义和恢复测试完整后才允许引入。

## 验证策略

- 语义：相关 exec/pager/WAL 单测、reference conformance、事务/并发读视图测试。
- 并发：`go test -race -count=1 -timeout=30m ./...`，增加 checkpoint/reopen 与长期 snapshot 并发测试。
- 性能：隔离 benchmark + `make benchcmp BENCHTIME=2s BENCHCOUNT=5`；记录每次原始样本、中位数、B/op、allocs/op。
- 发布门禁：build、vet、全量 test、race、compatibility performance gate。基线仅在有五样本证据和保留前后报告时更新。
