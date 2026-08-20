# 泛型管道 Pipe[T]

`Pipe[T]` 是类型安全的点对点/多播管道，避免 `any` 的类型断言。适合已知消息类型的强类型场景。

## 构造

```go
p := eventbus.NewPipe[OrderEvent]()                            // 无缓冲，默认超时
p := eventbus.NewBufferedPipe[OrderEvent](256)                 // 带缓冲
p := eventbus.NewPipeWithTimeout[OrderEvent](3 * time.Second)  // 自定超时
p := eventbus.NewBufferedPipeWithTimeout[OrderEvent](256, 3*time.Second)
```

## 订阅与发布

```go
type Handler[T any] func(payload T)

err := p.Subscribe(func(o OrderEvent) { handle(o) })
err := p.SubscribeWithPriority(handler, 10)
err := p.SubscribeOnce(handler)
err := p.SubscribeOnceWithPriority(handler, 10)

p.Publish(order)          // 类型安全，无需断言
p.PublishSync(order)
```

## 响应式管道

```go
type PipeResponseHandler[T any] func(payload T) (any, error)

cancel, err := p.SubscribeWithResponse(func(o OrderEvent) (any, error) {
	return process(o), nil
})
defer cancel()   // 返回 PipeResponseCancel 句柄，用于精确取消该响应订阅
```

响应式管道还有 `SubscribeWithResponseContext*` 系列（带 ctx）。

## 生命周期

- 用完调用 `p.Close()`，停止内部 loop。`Close` 不等待正在执行的 transfer。
- 无缓冲时，handler 内再 `Publish` / `PublishBatch` 走 nested 队列，不会卡在自己的 channel 上。
- 不要按请求无限 `NewPipe` 却不关，否则每个实例都会留下一个 loop 协程。

## 何时用 Pipe vs EventBus

- **Pipe[T]**：单一强类型消息流、点对点/多播、想要编译期类型安全。
- **EventBus**：多 topic、通配符路由、跨类型 payload、需要请求-响应聚合/分组/桥接。
