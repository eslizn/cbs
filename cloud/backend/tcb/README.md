# `tcb` backend

直接调用 CloudBase PG 云存储 HTTP API，不使用 COS SDK。CloudBase 云存储虽然
底层使用 COS，但不是普通 COS bucket，不能用 COS SDK、CLI 或 COS API 访问。

```go
b, err := tcb.New(tcb.Config{
    EnvID:       "your-env-id",
    BucketID:    "cbs",
    SecretID:    "your-secret-id",
    SecretKey:   "your-secret-key",
    KeyPrefix:   "objects",
})
```

`SecretID`/`SecretKey` 会按 client-credentials 流程换取 Bearer token；已有 token
时可改为只填写 `AccessToken`。

通过 `database/sql` 使用时，DSN 使用标准 URI authority 指定 endpoint：

```text
tcb://<secret-id>:<secret-key>@<endpoint>/<bucket-id>/<db>[/<key-prefix>]?mode=rwc
```

例如：

```go
dsn := "tcb://" + url.PathEscape(secretID) + ":" + url.PathEscape(secretKey) + "@gateway.example.com/6172-arsenal-6ghsckkw675119b3-1251114936/app.db/objects"
db, err := sql.Open("sqlite", dsn)
```

使用现成 token 时不需要用户名，将 token 放在密码位置：

```text
tcb://:<access-token>@gateway.example.com/6172-arsenal-6ghsckkw675119b3-1251114936/app.db/objects
```

authority 映射 endpoint；用户名/密码默认映射 `SecretID`/`SecretKey`，只有密码时
映射为直接使用的 token；路径依次映射包含环境信息的 `BucketID`、逻辑数据库名
`DB`，第三段起映射 `KeyPrefix`。例如 `6172-arsenal-6ghsckkw675119b3-1251114936`
对应 `EnvID=arsenal-6ghsckkw675119b3`（去掉首尾数字段及分隔符）。也可使用
`tcb://:<token>@<bucket-id>/<db>` 简写，endpoint 将根据该 EnvID 推导。`mode` 和
`cache_dir` 仍可作为可选 query 参数；
旧的 `env_id`、`db` query 形式继续兼容。endpoint 必须通过 URI authority 指定，
避免依赖环境变量。
`cache_dir=<dir>` 可选，用于指定本地 WAL
和提交状态目录。不要把长期 token 硬编码到源码或日志中。

默认 endpoint 为 `https://<env-id>.api.tcloudbasegateway.com`，可用 `Endpoint`
覆盖。实现了对象读写、ETag 缓存读取、删除和分页列表；单对象上传上限为 100 MiB。

与标准的差异（重要）：CloudBase PG Storage API 没有原子 `If-Match` 上传/删除。
因此 `PutIfMatch` 和 `DeleteIfMatch` 只能 HEAD、比较 ETag、再写入/删除，存在竞态，
`Capabilities` 将 `ConditionalPut` 和 `ConditionalDelete` 标记为 `false`。
它只适合单写者或允许 last-write-wins 的场景；严格多写者 CBS OCC 必须使用串行化
代理或其他支持原子 CAS 的 backend。`BatchDelete=false`。
