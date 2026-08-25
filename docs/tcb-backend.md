# CloudBase 云存储后端

`cloud/backend/tcb` 直接调用 CloudBase PG 云存储 HTTP API。它使用
CloudBase 的环境身份和存储桶标识，不使用 COS SDK，也不把 CloudBase 存储桶当作
普通 COS 桶访问。腾讯云文档明确说明，CloudBase 云存储与 COS 存储桶的 API 不
兼容，不能使用 COS SDK、COS CLI 或 COS API 操作 CloudBase 存储桶。

## 配置

```go
import (
    "github.com/eslizn/cbs/cloud/backend"
    "github.com/eslizn/cbs/cloud/backend/tcb"
)

store, err := tcb.New(tcb.Config{
    EnvID:       "your-env-id",
    BucketID:    "cbs",
    SecretID:    "<secret-id>",
    SecretKey:   "<secret-key>",
    KeyPrefix:   "objects",
})
if err != nil {
    panic(err)
}

var _ backend.Backend = store
```

默认请求地址为 `https://<env-id>.api.tcloudbasegateway.com`。测试或私有网关可
通过 `Endpoint` 覆盖。凭据不要写入源码或 DSN，生产环境应从密钥管理系统注入。
如果已有 AccessToken，也可以只设置 `AccessToken`；DSN 中对应
`tcb://:<access-token>@endpoint/<bucket-id>/<db>`，不需要用户名；bucket 标识本身
包含环境信息。例如 `6172-arsenal-6ghsckkw675119b3-1251114936` 对应 EnvID
`arsenal-6ghsckkw675119b3`。也可省略 endpoint，使用
`tcb://:<access-token>@<bucket-id>/<db>`，驱动会按该规则推导默认网关。
PG 云存储单个对象大小上限为 100 MiB；后端会在上传前拒绝更大的对象。

后端实现了 `Get`、`GetIfNoneMatch`、`Put`、`PutIfMatch`、`Delete`、
`DeleteIfMatch` 和前缀列表，路径和响应格式对应 CloudBase PG Storage API。

## 已知缺陷：条件写入不是原子的

CloudBase PG Storage API 没有提供带 `If-Match` 的原子上传或删除接口。因此
`PutIfMatch` 和 `DeleteIfMatch` 只能执行“先 HEAD 读取 ETag，再比较，最后写入/删
除”的尽力而为流程。在 HEAD 与写入之间，其他 writer 可能修改对象，导致丢失更新。

因此 `Capabilities()` 将 `ConditionalPut` 和 `ConditionalDelete` 标记为 `false`。
该后端适合单写者或可接受 last-write-wins 的场景，不适合直接承担 CBS 多写者
manifest 的严格 OCC。需要严格并发控制时，应在前面增加串行化代理（由代理持有
锁并执行 CAS），或改用提供原子条件写入的对象存储后端。

## token 缓存

使用 `SecretID`/`SecretKey` 时，后端在首次请求时按 client-credentials 流程
换取 Bearer token 并缓存（有效期封顶 1 小时）。token 缓存的读写由内部互斥锁
保护，同一 `tcb.Backend` 实例可安全地在多个 goroutine 间共享；静态
`AccessToken` 模式构造后不再变化，走无锁快速路径。
