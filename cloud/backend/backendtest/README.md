# `backendtest`

共享的 `backend.Backend` 契约测试套件。它验证缺失对象错误、ETag 条件写入、
幂等删除、列表前缀和 key 校验等跨后端行为。

它不是生产 backend，也不保存对象；具体后端的 `_test.go` 可调用
`backendtest.RunContract(t, backend)`。条件能力不支持的实现应在自己的测试中
明确跳过或覆盖并发条件测试，并在 README 中说明原因。
