# `gcs` backend

基于 Google Cloud Storage JSON API，使用调用方提供的 `AuthMethod` 注入认证。
内置 `AccessTokenAuth` 可用于 Bearer token。

```go
b, err := gcs.New(gcs.Config{
    Bucket: "cbs", KeyPrefix: "objects",
    AuthMethod: gcs.AccessTokenAuth{Token: "your-google-oauth-token"},
})
```

`database/sql` DSN：

```text
gcs://<bucket>/<key-prefix>?db=app.db&mode=rwc&access_token=<oauth-token>
```

`access_token` 对应 `AccessTokenAuth.Token`，路径第一段之后为 `KeyPrefix`。

`ETagAny` 上传使用 GCS 的 `ifGenerationMatch=0`，普通条件上传和删除使用
`If-Match`；`Capabilities` 的两个条件操作
均为 `true`，`BatchDelete=false`。对象读取为流式 HTTP body，调用方必须关闭 body。

与标准的差异：GCS 的条件 token 实际是 API 返回的 ETag/generation 映射，调用方
必须把 ETag 当作 opaque token；key 遵循项目统一约束，不允许斜杠或前导点，尽管
GCS 原生对象名允许这些字符。后端不实现 batch delete。
