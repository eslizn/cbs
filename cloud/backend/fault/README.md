# `fault` backend

测试用 wrapper，不是独立存储层。`fault.New(inner)` 包装任意
`backend.Backend`，按方法名和调用序号注入指定错误，用于重试、冲突和故障恢复测试。

```go
fb := fault.New(inner)
fb.Inject(backend.ErrPreconditionFailed).
    On("PutIfMatch").AtCall(2).Add()
```

`Capabilities` 完全委托给 inner；普通方法委托给 inner，`List` 只记录调用次数，
不在迭代过程中注入错误。与标准的差异：注入规则是进程内测试状态，不提供持久化、
并发故障模拟或真实网络错误；规则使用累计的 1-based 方法调用次数，`Reset` 可清空
规则和计数器。
