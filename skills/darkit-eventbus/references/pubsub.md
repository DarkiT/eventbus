# 订阅与发布

包 `github.com/darkit/eventbus`。构造 `bus := eventbus.New(bufferSize ...int)`（不传用默认缓冲）。

## Handler 签名

普通处理器两种签名（订阅时自动识别）：

```go
func(topic string, payload any)                       // 常用
func(ctx context.Context, topic string, payload any)  // 需要 ctx 时
```

## 订阅

```go
bus.Subscribe(topic, handler)                                  // 优先级 0
bus.SubscribeWithPriority(topic, handler, priority)            // 数值大先执行
cancel, err := bus.SubscribeHandle(topic, handler)             // 返回退订函数，适合闭包
bus.SubscribeOnce(topic, handler)                              // 执行一次后自动退订；也可用原 handler 提前退订
bus.SubscribeOnceWithPriority(topic, handler, priority)
bus.SubscribeWithFilter(topic, handler, filter)                // filter 返回 false 则跳过
bus.SubscribeWithFilterAndPriority(topic, handler, filter, priority)
```

## 发布

```go
bus.Publish(topic, payload)                       // 异步：入队即返回，handler 稍后执行
bus.PublishSync(topic, payload)                   // 同步：等本次投递完成
bus.PublishWithContext(ctx, topic, payload)       // 异步 + ctx
bus.PublishAsyncWithContext(ctx, topic, payload)  // 显式异步
bus.PublishSyncWithContext(ctx, topic, payload)   // 同步 + ctx
```

**异步语义**：`Publish` 把消息入队就返回，真正的 handler 在该 topic 的 loop 协程稍后执行；执行前会检查 ctx.Err()。传入会被上游取消的 ctx 可能导致 handler 被跳过、消息静默丢失。要保证投递用 `PublishSync`，或对异步用 `context.WithoutCancel(ctx)` 剥离取消。

## 通配符 topic（MQTT 语义）

- `+`：匹配**恰好一层**。`sensor.+.temp` 匹配 `sensor.a.temp`，不匹配 `sensor.a.b.temp`。
- `#`：匹配**零或多层**，只能放末尾。`sensor.#` 匹配 `sensor`、`sensor.a`、`sensor.a.b`。
- **发布用具体 topic，订阅可用通配**。层级分隔符默认 `.`。

## ⚠️ 退订的正确姿势（最容易踩的坑）

`Unsubscribe(topic, handler)` 仍按函数指针识别。Go 中**同一代码位置的不同闭包指针相同**：

```go
// ✗ 错误：循环闭包无法用 Unsubscribe(handler) 精确退订
for _, x := range items {
    bus.Subscribe("t", func(topic string, p any) { use(x) })
}
bus.Unsubscribe("t", someClosure) // 会连带删除全部同源闭包
```

正确做法：

```go
// ✓ 闭包：用 SubscribeHandle 拿到独立退订函数
cancel, err := bus.SubscribeHandle("t", func(topic string, p any) { use(x) })
defer cancel()

// ✓ 具名函数变量仍可用 Unsubscribe
handler := func(topic string, p any) { /* ... */ }
bus.Subscribe("t", handler)
bus.Unsubscribe("t", handler)

// ✓ SubscribeOnce 已隔离身份：同 topic 多个一次性订阅互不影响
bus.SubscribeOnce("t", h1)
bus.SubscribeOnce("t", h2)
bus.Unsubscribe("t", h1) // 只取消 h1
```

`HasHandlers` / `HasSubscribers` / `GetSubscriberCount` 与 Publish 口径一致，会计入通配订阅（`Subscribe("order.+")` 后 `HasHandlers("order.created")` 为 true）。

`UnsubscribeAll(topic)` 移除该 topic 的全部订阅（不依赖函数身份），可安全用于清场。

## 查询与生命周期

```go
bus.GetTopics() []string
bus.GetSubscriberCount(topic) (int, error)
bus.HasSubscribers(topic) bool
bus.GetStats() map[string]any
bus.HealthCheck() error
bus.Close()                    // 立即关闭
bus.Shutdown(ctx) error        // 优雅关闭：置 draining，排空在途消息后返回
```

## 包级单例 API

`eventbus.Publish/Subscribe/...` 等包级函数操作全局 `DefaultBus`（等价于 `DefaultBus.Publish(...)`）。适合简单进程内单总线场景。`ResetSingleton()` 仅供测试；生产多总线各自 `New()`。
