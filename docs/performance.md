# 性能与基准

性能数据会随硬件、操作系统、Go 版本和数据规模变化；基准结果不作为跨环境的绝对承诺。

运行 CBS 基准：

```bash
go test -bench 'BenchmarkCBS_.*_memory' -benchmem -tags cbs ./driver/
go test -bench 'BenchmarkCBS_.*_file' -benchmem -tags cbs ./driver/
go test -bench BenchmarkInsert_FsContainer -benchtime=5x ./driver/
go test -bench BenchmarkDecodeVarint ./engine/format/
go test -bench BenchmarkReadAt ./vfs/cbs/
make benchcmp BENCHTIME=2s
make benchcmp BENCHTIME=2s BENCHCOUNT=5
make compatibility-perf-gate
```

基准结果写入 `tmp/benchcmp/results`。`BENCHCOUNT` 默认为 1；大于 1 时，比较报告分别输出延迟、字节分配和分配次数的中位数，同时保留每个原始样本。性能门禁同时检查延迟、字节分配和分配次数；基线文件位于 `benchcmp/baseline.json`。
