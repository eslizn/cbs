# `s3` backend

基于 AWS SDK v2，兼容 AWS S3、MinIO、Cloudflare R2、Wasabi 等 S3-compatible
服务。必须通过 `AWSAccessKeyID`、`AWSSecretKey`（可选 `AWSSessionToken`）显式
提供静态凭据；backend 不读取 AWS 环境变量、共享配置文件或 IMDS 实例元数据。

```go
b, err := s3.New(ctx, s3.Config{
    Region: "us-east-1", Bucket: "cbs", KeyPrefix: "objects",
    Endpoint: "http://127.0.0.1:9000", UsePathStyle: true,
    AWSAccessKeyID: "access-key", AWSSecretKey: "secret-key",
})
```

`database/sql` DSN：

```text
s3://<access-key>:<secret-key>@<endpoint>/<bucket>/<key-prefix>?db=app.db&region=us-east-1
```

DSN 必须显式填写 userinfo 中的 access key/secret；backend 不读取 AWS 环境变量或
默认凭据链。`path_style=1` 用于 MinIO 等
path-style 服务，`session_token` 和 `cache_dir` 也可作为查询参数传入。内部
daemon（internal/daemon）的 S3 账户配置同样必须显式提供 `access_key_id`/`secret_key`。

支持服务端条件写入/删除，`ETagAny` 映射为 `If-None-Match` 语义；删除缺失对象
幂等。`Capabilities`：`ConditionalPut=true`、`ConditionalDelete=true`、
`BatchDelete=false`。

与标准的差异：`DeleteIfMatch` 为兼容旧版 MinIO 等服务，先执行 HEAD 再删除，
不是所有服务上的单请求原子 CAS；`HTTPTimeout` 当前仅保留配置字段，SDK 重试和
超时主要由 context/AWS SDK 配置控制；不实现 multipart upload，但 CBS 块大小
限制在单请求范围内。
