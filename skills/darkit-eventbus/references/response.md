# 请求-响应模式

普通 pub/sub 是单向的。请求-响应让发布方**同步等待**订阅方返回值。

## 注册响应处理器

```go
type ResponseHandler func(topic string, payload any) (any, error)
type ResponseHandlerWithContext func(ctx context.Context, topic string, payload any) (any, error)

bus.SubscribeWithResponse("calc.sum", func(topic string, payload any) (any, error) {
	nums := payload.([]int)
	s := 0
	for _, n := range nums { s += n }
	return s, nil
})
bus.SubscribeWithResponseContext("calc.sum", handlerWithCtx)  // 带 ctx 变体
bus.SubscribeWithResponseAndPriority(topic, handler, priority)
```

## ⚠️ 响应处理器只被 PublishSyncAll/Any 命中

`SubscribeWithResponse*` 注册的处理器**不会**被 `Publish`/`PublishSync` 调用——只做响应订阅却用 `Publish` 发，消息会被静默丢弃。必须用下面的同步聚合发布：

## 发起请求

**收集所有响应**（`All`）：

```go
result, err := bus.PublishSyncAll("calc.sum", []int{1, 2, 3})
// result *SyncResult: Success/HandlerCount/SuccessCount/FailureCount/Results/TotalTime
for _, r := range result.Results {
	// r.Value / r.Err（每个响应处理器一条）
}
bus.PublishSyncAllWithContext(ctx, topic, payload)
```

**任一成功即返回**（`Any`，竞速语义）：

```go
res, err := bus.PublishSyncAny("calc.sum", []int{1, 2, 3})       // *SyncResult
val, err := bus.PublishSyncAnyValue("calc.sum", []int{1, 2, 3})  // 直接拿首个成功值
bus.PublishSyncAnyWithContext(ctx, topic, payload)
bus.PublishSyncAnyValueWithContext(ctx, topic, payload)
```

## SyncResult

```go
type SyncResult struct {
	Success      bool            // 整体是否成功
	HandlerCount int             // 处理器总数
	SuccessCount int             // 成功数量
	FailureCount int             // 失败数量
	Results      []HandlerResult // 详细结果（含 Value / Err）
	TotalTime    time.Duration   // 总耗时
}
```

## 超时与取消

- 不带 ctx 的变体使用总线默认超时（`SetTimeout` 可改，默认 5s）。
- 带 `WithContext` 的变体受 ctx deadline/取消控制——**生产建议始终传带 deadline 的 ctx**，避免响应方不返回时请求方长期阻塞。
- 超时/取消后请求方返回，但已启动的响应 handler goroutine 会继续跑到自身返回（除非其自行监听 ctx）；不会 data race，但 handler 应尊重 ctx 以尽早中止。

## 响应 handler 契约

- 签名必须 `(any, error)`（或带 ctx 版）。返回 error 即该响应计为失败。
- handler panic 会被 recover 并转成该响应的 error，不崩进程。
- `Any` 语义拿到首个成功后应尽快结束其余（handler 尊重 ctx 有助于此）。
