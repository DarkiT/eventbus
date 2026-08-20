---
name: darkit-eventbus
description: "Use this skill whenever code integrates, configures, or debugs `github.com/darkit/eventbus` — a Go in-process event bus with pub/sub, MQTT-style wildcard topics (+/#), priority subscriptions, sync request-response, typed generic Pipe[T], topic groups, batch publish, reliable/retry delivery, tracers/middleware/filters, and a transport bridge adapter. Triggers on: building an event bus, `eventbus.New`/`Publish`/`Subscribe`/`PublishSyncAll`/`PublishSyncAny`, wildcard topics, `SubscribeWithResponse`/request-response, `Pipe[T]`/`NewPipe`, `TopicGroup`/`NewGroup`, `PublishBatch`, `SubscribeReliable`/retry, `EventTracer`/`Middleware`/`EventFilter`/`MetricsTracer`, the `adapter` Bridge to external brokers (NATS/Kafka/MQTT), or the package-level singleton API (`eventbus.Publish`/`DefaultBus`). Use it even when the user just says 'add a Go pub/sub', 'in-process event bus with wildcards', 'request-response over an event bus', or names the module without spelling out the API."
license: MIT
user-invocable: true
disable-model-invocation: false
---

# darkit-eventbus

本 Skill 是 `github.com/darkit/eventbus` 的 **接入入口法阵**，不是全文 API 手册：

- 先帮你判断任务落在哪条能力链
- 只加载当前任务最小必要的 `references/` 文档
- 直接给可复制的上手模板（`assets/examples/`）
- 提前挡掉几个真实存在、极易踩的坑（闭包退订不可靠、异步投递与 ctx、响应处理器可见性）

模块定位：**进程内**事件总线。COW 快照 + 原子指针 + 每 topic 单协程串行消费，支持通配符路由、优先级、同步请求-响应、泛型管道、分组、批量、可靠重试、可观测中间件，以及桥接外部 broker 的 adapter。

## 何时触发

任务涉及以下任一场景即使用：

- 基于 `github.com/darkit/eventbus` 新建或修改事件驱动逻辑
- `New` / `Publish` / `Subscribe` / `Unsubscribe` / 通配符 topic（`+` `#`）/ 优先级订阅
- 同步请求-响应：`SubscribeWithResponse` + `PublishSyncAll` / `PublishSyncAny*`
- 泛型管道 `Pipe[T]`（`NewPipe` / `NewBufferedPipe` / `...WithTimeout`）
- 主题分组 `TopicGroup` / `NewGroup` / `NewSubGroup`
- 批量发布 `PublishBatch` / `PublishBatchSync`
- 可靠投递与重试 `SubscribeReliable` + `RetryOption`（退避/死信）
- 可观测：`EventTracer` / `MetricsTracer` / `Middleware` / `EventFilter`
- 桥接外部 broker：`adapter` 包的 `Bridge`
- 包级单例 API（`eventbus.Publish`/`eventbus.Subscribe`/`DefaultBus`）
- 为该模块写示例、文档、测试，或排查丢消息/退订异常/goroutine 泄漏

## 默认工作方式

1. 先从**调用方视角**理解任务，而不是从内部实现展开
2. 优先读 `references/` 里最贴近任务的**一个**文件，别一次性全读
3. 优先复用 `assets/examples/` 的模板，而不是凭记忆临时写
4. 需要核对真实行为时，再到当前 workspace 搜 live code 与测试

## 最小心智模型

```
bus := eventbus.New(bufferSize...)   // *EventBus；不传用默认缓冲
   bus.Subscribe(topic, handler)     // handler: func(topic string, payload any) 或带 ctx 变体
   bus.Publish(topic, payload)       // 异步：入队即返回，handler 稍后在该 topic 的 loop 协程执行
   bus.PublishSync(topic, payload)   // 同步：等本次投递完成
   bus.Close() / bus.Shutdown(ctx)   // 关闭 / 优雅关闭（排空在途）
```

- **每个 topic 一条 channel + 一个 loop 协程**串行消费，天然保证单 topic 内有序。
- **通配符**：`+` 匹配一层，`#` 匹配零或多层（MQTT 语义）。发布用具体 topic，订阅可用通配。
- **响应模式独立**：`SubscribeWithResponse` 注册的响应处理器**只被 `PublishSyncAll/Any*` 命中**，普通 `Publish`/`PublishSync` 不会调用它们。
- **包级函数走全局单例**（`eventbus.Publish(...)` == `DefaultBus.Publish(...)`）。

## 30 秒上手

```go
package main

import (
	"fmt"
	"github.com/darkit/eventbus"
)

func main() {
	bus := eventbus.New()
	defer bus.Close()

	// 用具名函数订阅（便于精确退订，见坑 #1）
	handler := func(topic string, payload any) {
		fmt.Printf("[%s] %v\n", topic, payload)
	}
	_ = bus.Subscribe("order.+", handler) // 通配：order.created / order.paid ...

	_ = bus.PublishSync("order.created", map[string]any{"id": 1})

	_ = bus.Unsubscribe("order.+", handler) // 具名函数可精确退订
}
```

完整可运行版本见 `assets/examples/basic.go`。

## 能力路由：先读哪个 reference

| 任务 | 读这个 |
|---|---|
| 订阅/发布/通配符/优先级/一次性/过滤器，以及**退订的正确姿势** | `references/pubsub.md` |
| 同步请求-响应：SubscribeWithResponse + PublishSyncAll/Any*、SyncResult | `references/response.md` |
| 泛型管道 Pipe[T]、缓冲、超时、响应式管道、**生命周期与泄漏** | `references/pipe.md` |
| 主题分组 TopicGroup、批量发布 PublishBatch、可靠重试 SubscribeReliable | `references/groups-batch-reliable.md` |
| 可观测：Tracer/MetricsTracer/Middleware/Filter/GetStats，桥接外部 broker 的 adapter | `references/observability-and-adapter.md` |

## 五个最容易踩的坑（务必先看）

1. **闭包退订用 SubscribeHandle（最重要）**：`Unsubscribe(topic, handler)` 仍按函数指针识别。同一代码位置的不同闭包指针相同，`Unsubscribe(任一)` 会连带删除全部同源闭包。**对策**：闭包请用 `cancel, err := bus.SubscribeHandle(topic, handler)`，用返回的退订函数精确取消。`SubscribeOnce` 已用独立内部 ID，同 topic 多个一次性订阅互不影响，也可用原始 handler 提前退订。

2. **`Publish` 是异步的**：`Publish`/`PublishWithContext` 入队即返回，handler 稍后在 topic 的 loop 协程执行。**已经取消**的 ctx 会拒绝入队；入队成功后调用方再 cancel 不会整条丢弃。要“发出去就等投递完成”用 `PublishSync`。

3. **响应处理器对普通 Publish 不可见**：只做了 `SubscribeWithResponse` 却用 `Publish` 发，消息会被消费但无处理器命中、静默丢弃。响应模式必须配 `PublishSyncAll`/`PublishSyncAny*`。

4. **`Pipe[T]` 用完要 `Close`**：`Close` 会停 loop。无缓冲时 handler 内再 `Publish`/`PublishBatch` 已走 nested 队列，不会卡死；`Close` 不等待正在执行的 transfer。别按请求无限 `NewPipe` 却不关。

5. **包级 API = 全局单例**：`eventbus.Publish/Subscribe/...` 操作 `DefaultBus`。`ResetSingleton` 仅供测试；生产多实例请各自 `New()`，不要混用单例与直连 `DefaultBus`。

## 核对真实行为

拿不准签名或语义时，别猜，直接搜当前 workspace：

```bash
grep -rn 'func New\|func (e \*EventBus)' eventbus*.go   # 构造与方法
grep -rn 'func .*Pipe\[T\]' pipe.go                      # 泛型管道
```

源码即真理源，示例/文档漂移时以 live code 为准。
