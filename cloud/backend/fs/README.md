# `fs` backend

本地目录后端，用于离线开发、单机部署和测试。`New(dir)` 要求目录已存在，
对象以普通文件保存，key 不允许 `/`、`\\`、空值或以 `.` 开头。

```go
b, err := fs.New("/var/lib/cbs/objects")
```

`database/sql` DSN：

```text
s3:///var/lib/cbs/objects?db=app.db&mode=rwc
```

这里的 `s3:///` 是历史兼容的 CBS FS scheme，不代表使用 S3。

ETag 为内容派生值；`PutIfMatch`/`DeleteIfMatch` 通过同进程、同 root/key 的
互斥锁和原子替换实现，`Capabilities` 的两个条件操作均为 `true`。

与标准的差异：锁只覆盖同一进程，跨进程共享目录时仍可能发生并发覆盖；后端
将对象完整读入内存，不适合超大对象。`BatchDelete` 不支持。删除不存在对象
按标准返回 nil。
