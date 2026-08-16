# 开发与发布

## 质量门禁

```bash
go test ./... -count=1
go test ./... -race -count=1
go vet ./...
make coverage-gate
make fuzz-short
make changed-coverage-gate
make compatibility-release-gate
make compatibility-perf-gate BENCHTIME=1s
make compatibility-release-gate
```

GitHub Actions 还会执行格式检查、静态检查、漏洞扫描和固定 SQLite 参考实现的 conformance 测试。

## Conformance

`conformance/` 保存机器可读的 SQLite 3.53.4 feature manifest；`internal/conformance/` 保存参考 runner、协议、差分 tracer 和固定 corpus。它们是测试输入和验证代码，不是可选的项目说明文档，因此应继续纳入版本库。

## 兼容性文档

兼容性需求、设计和任务计划位于 [`compatibility/`](compatibility/)。

CloudSQLite 标准对齐、daemon 分层和缺口补齐计划见
[`cloudsqlite-alignment.md`](cloudsqlite-alignment.md)。
