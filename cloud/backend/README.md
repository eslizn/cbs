# Storage backends

所有后端实现 `backend.Backend`，统一提供对象列表、读取、写入、条件写入和删除。
标准契约与 sentinel errors 定义在 [`backend.go`](./backend.go)。各实现的配置、
认证方式和与标准的差异见对应目录：

| 后端 | 用途 |
|---|---|
| [`fs`](./fs/README.md) | 本地目录、离线开发、测试 |
| [`s3`](./s3/README.md) | AWS S3 及 S3-compatible 服务 |
| [`gcs`](./gcs/README.md) | Google Cloud Storage |
| [`azure`](./azure/README.md) | Azure Blob Storage |
| [`tcb`](./tcb/README.md) | CloudBase PG 云存储 |
| [`fault`](./fault/README.md) | 故障注入测试 wrapper |

`backendtest` 是共享契约测试工具，不是存储后端。

## 配置原则

backend 的运行配置应由 `Config` 或 DSN 显式提供，不能把环境变量作为必要配置
来源。上面的 DSN 示例都携带 endpoint、bucket、凭据和数据库参数；应用可以自行
从密钥管理系统读取凭据后拼接 DSN，但 backend 本身不读取或要求特定环境变量。

## 接入自定义 backend

自定义存储只需要实现 `backend.Backend` 的七个方法，并保证 ETag 是 opaque
条件令牌。下面是接入位置示意（`manifest` 和 `input` 由应用自己的 CBS
初始化/事务流程提供）：

```go
type MyBackend struct { /* client, bucket, credentials ... */ }

var _ backend.Backend = (*MyBackend)(nil)

// 实现 List、Get、GetIfNoneMatch、Put、PutIfMatch、Delete、DeleteIfMatch
// 后即可传给 CBS 的上传、清理或 KV 层。
store := &MyBackend{}
uploader := &upload.Uploader{Backend: store}
_, err := uploader.Commit(ctx, input)
```

也可以直接传给 `cleanup.Run(ctx, store, opts)`、`kv.Open(ctx, store)`、
`cache.New(store, cfg)` 等使用 `backend.Backend` 的 API。建议先运行
`backendtest.RunContract`，并根据真实存储是否提供原子 CAS 设置
`Capabilities().ConditionalPut/ConditionalDelete`。

### 通过 `database/sql` 使用

内置后端可通过 DSN 路由：`s3://...` 创建 S3 backend，`s3:///...` 创建本地 FS
backend。自定义实现仍不能仅靠 DSN
选择，必须使用上面的底层 API，或后续增加公开的 backend 注册 API。

CloudBase 示例：

```text
tcb://:TOKEN@gateway.example.com/6172-arsenal-6ghsckkw675119b3-1251114936/app.db/objects?mode=rwc
```

其中 host 是 `EnvID`，路径第一段是 `BucketID`，后续路径是 `KeyPrefix`；
`access_token` 是 CloudBase API Key 或服务端 JWT。生产环境不建议把 token 写入
DSN 字符串（可能被日志记录），应由应用在连接信息生成前安全注入。
