# 可观测（Tracer/Middleware/Filter）与外部桥接（adapter）

## Tracer

`EventTracer` 接口在发布/订阅/错误/慢消费等节点回调，用于埋点。内置 `MetricsTracer` 聚合计数与订阅数：

```go
mt := eventbus.NewMetricsTracer()
bus.SetTracer(mt)
// ... 运行后
stats := bus.GetStats()   // 含 tracer 汇总
```

> 契约：自定义 `EventTracer` 的回调**已被 recover 隔离**（panic 不会打穿发布路径），但仍应保持回调**快速、无副作用于 payload**，因为它在发布/投递路径上被调用。

## Middleware

`IMiddleware`（Before/After 成对）用于在处理链前后插入逻辑（计时、日志、鉴权）：

```go
mw := eventbus.NewMiddleware()
// 配置 mw ...
bus.Use(mw)
```

> 注意：`Before` 若在链中靠后的中间件 panic，靠前中间件的 `After` 可能不被调用（FIFO 配对被打断）。自定义中间件应保证 Before 不 panic，或 After 幂等。

## Filter

`EventFilter` 在处理器执行前决定是否放行：

```go
bus.AddFilter(myFilter)                              // 全局过滤器
bus.SubscribeWithFilter(topic, handler, myFilter)    // 订阅级过滤器
```

内置 `NewSmartFilter()` 提供常见过滤能力。

## 外部桥接 adapter.Bridge

子包 `github.com/darkit/eventbus/adapter` 把本地 EventBus 与外部 broker（NATS/Kafka/MQTT 等，经 Transport 抽象）双向桥接：

```go
import "github.com/darkit/eventbus/adapter"

bridge := adapter.NewBridge(bus, transport, opts...)
if err := bridge.Start(); err != nil { /* ... */ }
defer bridge.Close()
```

要点与已知边界：

- **防回环**：本地→远端转发会标记来源，远端→本地投递经 ctx value 识别远端消息，避免回环。
- **去重**：入站按 msg.ID 去重（有 TTL 窗口）；decode/本地投递暂时性失败会撤销去重标记以允许重投。
- **背压**：出站队列满在超时后丢弃并计 `outboundDropped`，有界可观测。
- **无自动重连**：远端订阅断线后是否自愈取决于 Transport 实现，Bridge 不感知。
- **单实例约束**：同一 EventBus + 相同 localPattern 建议只挂一个 Bridge（本地 handler 身份基于函数指针，多 Bridge 同 pattern 会互相干扰退订）。
- 远端消息投递已剥离 transport ctx 的取消信号（仅保留 value），避免 broker ack 后 cancel 导致本地 handler 被跳过丢消息。
