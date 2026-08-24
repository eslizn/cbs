# 实施计划

## 当前进度

- Task 1：已完成，已加入 WAL Snapshot loop-only benchmark、`make bench-wal` 入口和 opt-in loop-only CPU/heap profile helper。
- Task 2：已完成 copy-on-write WAL page-map、Snapshot 生命周期释放和并发视图回归。
- Task 3：已完成第一版，采用仅针对常量小 LIMIT 的保守 IndexLookup 选择；无统计信息时不冒险改变普通 JOIN 计划。
- Task 4：已完成，build arena 已提升为跨查询 `sync.Pool` workspace；JOIN benchmark 已验证收益。
- Task 5：已完成审计，TableScan/IndexLookup 已使用 `DecodeRecordInto`；没有未经 profile 证明的解码改动。
- Task 6：已完成 WAL header/frame scratch buffer 和 opt-in append/commit/refresh/snapshot observer；默认 `SyncFull` 保持不变。
- Task 7：已完成五样本 benchmark、build、vet、全量 test、race、conformance 和 compatibility performance gate。

- [x] 1. 建立可归因的性能测量层
  - 为 snapshot、index lookup、hash join、table scan 建立预热后的 loop-only benchmark。
  - 添加从 `ResetTimer` 开始、循环结束停止的 profile harness，保留 CPU/alloc profile 路径与场景元数据。
  - 保留现有 cross-driver benchmark，不改变其场景或 baseline 格式。
  - _Requirement: 4, 6_

- [x] 2. 为 WAL 读视图建立不可变索引边界
  - 定义带 WAL file epoch 的不可变 `committedIndex`，并让 Snapshot 捕获该索引而不复制 page map。
  - 将 commit、refresh、reset/reopen 的索引替换集中在 WAL mutex 下；维护 Snapshot 的 statement 一致性。
  - 增加 checkpoint/reopen 与并发长期读视图测试，覆盖旧文件 epoch 不能泄漏进新 WAL 的情况。
  - 使用隔离与端到端 benchmark 验证 file indexed/full scan。
  - _Requirement: 1, 4, 7_

- [x] 3. 优先使用安全的索引 JOIN 路径
  - 在 planner 中先评估 INNER/LEFT equi-join 的参数化 IndexLookup，再评估 HashJoin。
  - 加入保守选择性启发式，并保留 HashJoin/MergeJoin/FULL/RIGHT/non-equi 现有分支。
  - 为 `EXPLAIN`、亲和性、COLLATE、NULL、LEFT JOIN 与 reference tracer 增加回归覆盖。
  - 用现有 `BenchmarkCBS_Select_Join_*` 和隔离 benchmark 验证计划和性能。
  - _Requirement: 2, 6, 7_

- [x] 4. 有界复用 HashJoin build 工作区
  - 将 value、byte、entry arenas 改为 reset-and-reuse，并实现内存上限与超限释放。
  - 保持 TEXT/BLOB 复制、输出顺序和重复 key bucket 语义；为 reopen/close 与大值场景添加测试。
  - 在 HashJoin benchmark 中记录 build rows、retained bytes、B/op 和 allocs/op。
  - _Requirement: 3, 6, 7_

- [x] 5. 根据隔离 profile 优化记录解码
  - 审计 `DecodeRecord` 热路径，优先迁移可安全复用的调用点至 `DecodeRecordInto`。
  - 若 benchmark 证明有收益，实现比较/索引 key 所需列的最小解码，并以差分 conformance 验证。
  - 不在缺少测量收益时引入通用投影下推或改变 Row/TEXT/BLOB 所有权。
  - _Requirement: 3, 6, 7_

- [x] 6. 拆分 file 写入的提交成本
  - 在 benchmark-only observer 中记录 refresh、scan、append、sync、reopen/stat 与 manifest/OCC 时间。
  - 消除同一 commit 内可证明冗余的 WAL refresh/reopen/stat，复用 WAL 临时缓冲。
  - 增加 fault/recovery 测试，证明默认 `SyncFull` 与崩溃恢复语义不变。
  - _Requirement: 4, 5, 6, 7_

- [x] 7. 验收并更新性能证据
  - 对每个阶段运行 focused tests、build、vet、全量 test、race 与 conformance。
  - 在固定环境运行 `make benchcmp BENCHTIME=2s BENCHCOUNT=5`，保留前后原始结果和中位数报告。
  - 仅在五样本报告和兼容性门禁均通过后，审查是否更新 baseline；不得用单次结果更新。
  - _Requirement: 1, 2, 3, 4, 5, 6, 7_
