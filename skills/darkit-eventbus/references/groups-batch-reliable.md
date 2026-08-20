# 主题分组、批量发布、可靠重试

## 主题分组 TopicGroup

给一组 topic 加统一前缀，简化命名空间管理：

```go
g := bus.NewGroup("tenant.acme")           // 或包级 eventbus.NewGroup(prefix)
g.Subscribe("order.created", handler)      // 实际 topic = tenant.acme.order.created
g.Publish("order.created", payload)
sub := g.NewSubGroup("billing")            // 前缀 tenant.acme.billing；非法前缀返回 nil
g.Prefix()                                 // 当前前缀
```

TopicGroup 提供与 EventBus 对齐的 Publish/Subscribe/PublishSync*/PublishSyncAll/Any* 等方法。

> 注意：`NewSubGroup` 前缀非法时返回 **nil**。在 nil group 上调用发布/订阅会返回 `ErrNilGroup`（不再 panic），但仍应判空后使用。

## 批量发布

```go
msgs := []eventbus.BatchMessage{
	{Topic: "a", Payload: 1},
	{Topic: "b", Payload: 2},
}
result, err := bus.PublishBatch(msgs)       // 异步批量，返回 *BatchResult
result, err := bus.PublishBatchSync(msgs)   // 同步批量
```

`BatchResult` 含每条的成功/失败索引。

> 语义提示：**异步批量**在中途遇到队列满超时/ctx 取消时会中断，且当前实现对该组内非 skip 索引统一标失败——at-least-once 下不丢消息，但已成功入队的条目可能被标为失败。若据 BatchResult 做补偿，注意可能重复处理；对精确计数敏感时优先用同步批量或收窄批大小。

## 可靠投递与重试

```go
type ReliableHandler func(ctx context.Context, topic string, payload any) error

bus.SubscribeReliable("job.run", func(ctx context.Context, topic string, payload any) error {
	return doWork(ctx, payload)   // 返回 error 触发重试
},
	eventbus.WithMaxAttempts(5),
	eventbus.WithBackoff(eventbus.ExponentialBackoff(...)),  // 退避函数
	eventbus.WithRetryIf(func(err error) bool { return isTransient(err) }),
	eventbus.WithDeadLetter(func(topic string, payload any, err error) {
		// 重试耗尽或 retryIf 判否后进入死信
	}),
)
```

要点：

- **ctx 取消/超时不落死信**，只有重试耗尽或 `WithRetryIf` 判否才落死信——语义自洽。
- 退避内置指数退避（含 int64 溢出保护）与可选 jitter。
- 死信回调与 reliable handler 均有 recover 保护，回调 panic 不崩进程。
- handler 必须尊重 `ctx`：退避等待与取消都通过 ctx 传播。
