# `azure` backend

基于 Azure Blob Storage 原生 REST API 和 Shared Key HMAC-SHA256 认证，不依赖
Azure SDK。

```go
b, err := azure.New(azure.Config{
    AccountName: "storageaccount",
    AccountKey:  "your-azure-storage-account-key",
    Container:   "cbs",
    KeyPrefix:   "objects",
})
```

`database/sql` DSN：

```text
azure://<account-name>/<container>/<key-prefix>?db=app.db&mode=rwc&account_key=<key>
```

host 对应 `AccountName`，路径第一段对应 `Container`，后续路径对应 `KeyPrefix`。

使用 Blob Storage 的 `If-Match`/`If-None-Match` 实现条件上传和删除，
`Capabilities`：`ConditionalPut=true`、`ConditionalDelete=true`、
`BatchDelete=false`。删除不存在对象幂等。

与标准的差异：认证签名和请求地址固定为 Azure 公有云账户域名
`<account>.blob.core.windows.net`，当前没有自定义 endpoint 或 HTTP client 配置；
key 遵循项目统一的扁平 key 约束，不使用 Azure 原生路径层级；后端不实现 batch delete。
