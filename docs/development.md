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
make bench-resource BENCHTIME=1s
make orm-integration
```

`make orm-integration` exercises the public `database/sql` DSN through GORM's
SQLite dialector and ent's `dialect/sql` adapter. It uses a one-connection
filesystem CBS container, matching the project's write-transaction constraint.

GitHub Actions 还会执行格式检查、静态检查、漏洞扫描和固定 SQLite 参考实现的 conformance 测试。

参考实现测试需要 C 编译器。Windows 上设置 `CC=gcc`；官方 CloudSQLite
daemon 还需要 MinGW 的 curl/OpenSSL 开发包，并设置 `C_INCLUDE_PATH`、
`LIBRARY_PATH` 和运行时 `PATH`（例如 MSYS2 的 `C:\msys64\mingw64`）；官方 CloudSQLite
daemon 测试还需要 OpenSSL、libcurl 和 pkg-config 的开发文件。CI 使用
Ubuntu 并安装 `libssl-dev libcurl4-openssl-dev pkg-config`。这些依赖只用于
conformance oracle，CBS 生产包保持纯 Go。

## Conformance

`conformance/` 保存机器可读的 SQLite 3.55.0 feature manifest；`internal/conformance/` 保存参考 runner、协议、差分 tracer 和固定 corpus。它们是测试输入和验证代码，不是可选的项目说明文档，因此应继续纳入版本库。

## 兼容性文档

兼容性需求、设计和任务计划位于 [`compatibility/`](compatibility/)。

CloudSQLite 标准对齐、daemon 分层和缺口补齐计划见
[`cloudsqlite-alignment.md`](cloudsqlite-alignment.md)。
