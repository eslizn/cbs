# 性能优化需求

## 问题与范围

2026-08-25 在 Apple M3 Pro / darwin-arm64 / Go 1.26.4 上的三轮基准显示，CBS 的主要差距集中在 file 写入、等值 JOIN 和 file 索引查询。profile 指向 WAL 快照/提交路径、HashJoin 建表以及记录解码分配。

本规格覆盖 `engine/wal`、`engine/pager`、`driver`、`exec`、`engine/format` 和性能测试工具。它不改变 SQL 结果、事务隔离、默认全同步持久化语义或 CBS 容器 OCC 语义。

## 用户故事

1. 作为使用 file-backed CBS 数据库的应用开发者，我希望重复的只读查询不因重复的 WAL 发现和快照复制产生不必要的延迟。
2. 作为执行等值 JOIN 的应用开发者，我希望有可用索引时查询不会无条件重建整张 HashJoin 右表。
3. 作为高频读写用户，我希望记录读取和执行器中间行不会产生与返回数据不成比例的临时分配。
4. 作为运维人员，我希望能够区分同步落盘、WAL 刷新、快照复制和执行器耗时，以安全评估写入优化取舍。

## 验收标准

1. 当 file-backed 连接在同一 autocommit 查询生命周期内读取多页时，系统应仅在创建读视图时发现一次 WAL 状态，并保持该视图一致。
2. 当等值 JOIN 的内表存在可用等值前缀索引且外表选择性受限时，优化器应选择参数化 IndexLookup，而非构建完整 HashJoin；结果、NULL 语义、亲和性和 COLLATE 语义必须与参考 SQLite 一致。
3. 当 HashJoin 是最优计划时，系统应在不改变输出顺序或可见值的前提下，使其每查询分配量明显低于当前基线，并禁止引用会被上游扫描复用的字节。
4. 当执行器读取表/索引记录时，系统应在热路径复用解码缓冲区；不能为每行分配完整 `[]Value`/`[]SerialType`，除非该行跨 `Next` 调用存活。
5. 当执行 file-backed 单条写入时，系统应保留默认 `SyncFull` durability；任何更弱的持久化模式必须显式 opt-in、可观测、文档化且不改变默认值。
6. 当运行 `make benchcmp BENCHTIME=2s BENCHCOUNT=5` 时，系统应对当前 CBS 中位数同时报告延迟、B/op 和 allocs/op，并保留原始样本；性能门禁继续防止回归。
7. 当优化提交时，系统应通过现有 conformance、全量单测、race 和 compatibility performance gate。

## 非目标

- 以关闭 fsync、降低默认同步等级或改变 OCC/事务语义换取默认性能。
- 把特定机器的绝对 benchmark 数字写成跨平台承诺。
- 在没有基数/选择性证据前引入复杂统计信息或全局查询结果缓存。
