# 使用说明

## DSN

CBS 通过 `database/sql` 注册名 `sqlite`，DSN 会自动识别本地文件、内存数据库和 CBS 容器：

直接执行 `cbs` 不指定数据源时，默认打开 `:memory:`；指定路径或 DSN 时使用 `-s/--source`。

```bash
cbs
cbs -s /path/to/file.db
cbs --source s3:///path/to/container?db=app.db&mode=rwc
```

```text
/path/to/file.db                                          本地 SQLite 文件
file:/path/to/file.db?mode=rwc                            本地 SQLite URI（不存在时创建；mode=rw 仅打开已有库）
:memory:                                                  内存数据库
s3:///path/to/container?db=name&mode=rwc                  本地目录容器（不存在时创建；mode=rw 仅打开已有库）
s3://key:secret@s3.region.amazonaws.com/bkt?db=name       S3 容器
tcb://secret-id:secret-key@endpoint/bucket/name           CloudBase 容器
gcs://bucket?db=name&access_token=...                     GCS 容器
azure://account/container?db=name&account_key=...         Azure 容器
s3:///path/to/container?db=name&daemon=/path/to/cache     daemon 只读容器
```

常用参数：

| 参数 | 说明 |
| --- | --- |
| `db` | CBS 容器内的数据库名，CBS 必填 |
| `mode` | `rwc`（默认，不存在时创建；带 `daemon` 时默认 `ro`）、`rw`（读写，要求库已存在）或 `ro`（只读） |
| `region` | S3 region |
| `path_style=1` | 使用 S3 path-style addressing |
| `cache_dir` | 本地块缓存目录 |
| `daemon` | 官方 CloudSQLite daemon 共享目录；启用后必须使用 `mode=ro`（支持 FS、S3、GCS、Azure） |
| `alias` | daemon 中的容器别名，默认按后端/账号/容器自动生成唯一 `cbs-<hash>` |
| `secure` | daemon secure attach，取值 `1` 或 `true` |
| `auth` | daemon backend/auth callback 使用的认证字符串 |

## 示例

```go
import (
	"database/sql"
	_ "github.com/eslizn/cbs"
)

db, err := sql.Open("sqlite", "/path/to/file.db")
if err != nil {
	panic(err)
}
defer db.Close()

_, err = db.Exec("CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT)")
_, err = db.Exec("INSERT INTO users(name) VALUES(?)", "alice")
```

## daemon 只读模式

先用同一个 `cbs` 二进制启动共享缓存 daemon：

```bash
go build -o cbs ./cmd/cbs
cbs daemon
cbs daemon --cache-dir /path/to/cache
```

不指定 `--cache-dir` 时，daemon 默认使用系统临时目录下的 `cbs-daemon` 子目录。不指定 `--block-size`/`-b` 时，默认块大小为 `4M`，并在首次挂载容器时自动适配并持久化该容器的 `BlockSize`。

全局日志级别默认是 `info`，可通过 `--log-level` 设置为 `debug`、`info`、`warn` 或 `error`：

```bash
cbs --log-level debug daemon
cbs --log-level warn daemon --cache-dir /tmp/cbs-daemon
```

daemon 和命令级 CLI 错误使用 Go 标准库 `log/slog` 的 text 格式输出到 stderr；进入 client 后的 SQL 执行错误继续遵循 SQLite 客户端风格输出 `Error: <message>`。

客户端使用 `daemon=<cache-directory>` 连接同一目录。daemon 只服务 VFS block
读取，SQL 仍在客户端执行；`mode=rw`/`rwc` 不允许与 daemon 参数同时使用。

进入交互式 SQL 模式后，在终端中按 `Tab` 可补全 SQL 关键字、表/视图名、列名和 `.tables`、`.schema` 等 dot 命令。补全候选会从当前数据库的 schema 实时读取；通过管道或重定向输入时继续使用非交互模式。

## 构建与测试

```bash
go build ./...
go test ./... -count=1
go vet ./...
```
