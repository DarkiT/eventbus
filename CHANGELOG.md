# Changelog

All notable changes to this project will be documented in this file.

## 2026-08-17

### Fixed
- 通配订阅先写入 `topicIndex` 再暴露 channel，消除 Subscribe 与 Publish 并发时的漏投窗口。
- `SubscribeOnce` / `Pipe.SubscribeOnce` 可用原始 handler 退订；同位置多个闭包不再互相删除。
- 空 channel 回收时排空已入队消息，避免 `pendingMessages` 泄漏。
- `HasHandlers` / `HasSubscribers` / `GetSubscriberCount` 与 Publish 口径对齐，计入通配命中。
- `Pipe.Unsubscribe` 同步清理 CustomID，避免同 ID 无法再次订阅。
- handler 内对同一 topic 再 `Publish` 不再死锁（无缓冲/队列满时改走 nested 队列）。
- 异步 `PublishWithContext` 入队成功后不再用事后 `ctx.Err()` 冒充失败，避免上层重试重复投递。
- `nil` payload 走反射调用时不再 panic。
- topic loop 单次 panic 不再永久退出；`SmartFilter.StartCleanup` 可重复调用且不泄漏协程。
- 并发 `Close` 打断 `Shutdown` 时清零已丢弃队列的 `pendingMessages`，避免 `Shutdown(Background)` 永久阻塞。
- handler 内 `Close`/`Shutdown` 不再自等待死锁；`Shutdown` 排空成功返回 nil，仅提前关闭才返回 `ctx.Err()`。
- `Shutdown` 会等待已超时但仍在跑的 `PublishSyncAll`/`Any` 响应处理器。
- 已入队异步消息不再因调用方事后取消整条跳过；订阅过滤器按归一化 topic 判定。
- `PublishSyncAll` / `PublishSyncAnyValue` 在处理器已成功返回后，不再把调用方 ctx 取消误报为失败。
- 包级 `Close`/`Shutdown`/`ResetSingleton` 不再在排空期间持有全局锁，避免 handler 回调包级 API 自死锁。
- 响应处理器内 `Shutdown(Background)` 不再因 `inFlightResponses` 自等待死锁；topic handler 嵌套 `PublishSyncAll` 后再 Shutdown 时，`Close` 不再 Wait 被该 RPC 堵住的 topic loop。
- `PublishSyncAll` / `Pipe.PublishSyncAll*` 在处理器已成功返回后，不再把 deadline 竞态误报为超时。
- `Pipe` 并发 `Close`+`Subscribe` 不再对已清空的 map 赋值而 panic。
- `Pipe.PublishSyncAll*` 在处理器已成功返回后，不再把调用方 ctx 取消误报为失败。
- handler 内 `Pipe.PublishBatch` 走 nested 队列，无缓冲管道不再卡到超时。

### Added
- `SubscribeHandle`（EventBus / TopicGroup / Pipe / 包级单例）：返回可重复调用的退订函数，闭包无需自拟 ID。

### Verification
- `go test ./...`
- `go test -race ./...`

## 2026-07-05

### Added
- 新增 EventBus 稳定订阅 ID 能力：
  - `SubscribeWithOptions(topic, handler, WithHandlerID(...), WithPriority(...))`
  - `UnsubscribeByID(topic, handlerID)`
  - TopicGroup 与全局单例补齐对应便捷方法。
- 新增 `GetTopicsByPrefix(prefix)`，支持管理面按归一化前缀稳定查询主题列表。
- 新增 `DataKeyTracker` 可选中间件，用于按 topic 观测 map payload 的字符串 key。
- adapter 新增 `ConsumerGroupTransport` 可选扩展与 `WithConsumerGroup(group)`，为 Redis/NATS/Kafka 等 broker 原生消费组语义预留稳定接口。

### Documentation
- 同步更新 README、GoDoc、adapter 文档与 `docs/skills/eventbus` 技能文档。

### Verification
- `go test ./...`

## 2026-07-03

### Changed
- 重写内部主题表 `cowMap`：由「写时复制（每次写整表 `maps.Clone`）」改为 `sync.Map` 背板实现。
  - 消除写放大：注册 N 个主题的累计开销由 O(N^2) 降为 O(N)。实测 5000 主题从空注册，
    耗时约 144ms → 0.65ms（约 220×），内存约 570MB → 0.62MB（约 900×）。
  - 读热路径持平且略优：并发 `Load` 约 4.67ns → 3.75ns/op，零分配。
  - 退订 `CompareAndDelete` 由 O(N) 整表复制降为原生 O(1) CAS。
  - 公开方法集与调用点保持不变（`Store`/`Load`/`LoadOrStore`/`Delete`/`CompareAndDelete`/`Range`/`Len`/`Clear`）。
- 移除随之失效的 `valuesEqual` / `slicesEqual` 反射比较死代码（旧实现仅为兼容不可比较值，
  而生产路径值恒为 `*channel` 指针，从不触发）。

### Notes
- `Range` 语义由「单快照强一致」变为 `sync.Map` 的「弱一致」；本库中 `Range` 仅用于管理面
  （列举主题、统计、优雅关闭），不依赖强一致，行为不变。
- `CompareAndDelete` 要求值类型可比较（本库值恒为 `*channel`，天然满足），与 `sync.Map` 语义一致。

### Verification
- `go test ./...`
- `go test -race ./...`
- `go vet ./...`
- 新增 `cowmap_bench_test.go` 规模化基准（`SubscribeN_100/1000/5000`、`LoadHotParallel`、
  `CompareAndDelete_1000`、`MixedReadWriteParallel`）守护性能回归。

## 2026-04-21

### Fixed
- 修复同步发布路径错误去重，保证同步 / 异步在重复订阅与 wildcard 命中下的行为一致。
- 修复 `PublishSyncAll` / `PublishSyncAny` / `PublishSyncAnyValue` 的超时硬上限，避免非协作 handler 长时间拖住调用方。
- 修复 topic pattern 边界校验，拒绝非法 wildcard 组合与嵌入式通配符片段。
- 修复 `Unsubscribe` / `UnsubscribeAll` 后空 channel 残留问题，回收 `channels` 与 `topicIndex` 中的空节点。
- 修复并发回收与重订阅交错时的 stale channel 问题，补齐重试与 compare-and-delete 保护。
- 修复 Pipe 的默认 timeout 在 Context 响应式发布中的缺失，保证默认 timeout 也能生效。

### Added
- 新增 `Pipe` 推荐订阅 API：
  - `SubscribeWithResponseContextHandle`
  - `SubscribeWithResponseContextHandleAndPriority`
- 新增 `Pipe` 结果版 Context API：
  - `PublishSyncAllResultWithContext`
  - `PublishSyncAnyResultWithContext`
- 保留 Pipe 便捷版 Context API：
  - `PublishSyncAllWithContext` 返回 `map[string]any`
  - `PublishSyncAnyWithContext` 返回首个成功结果
- 补充回归测试，覆盖：
  - timeout 硬上限
  - duplicate subscription 一致性
  - empty channel prune
  - Pipe 结果版 / handle 版 API

### Documentation
- 更新 `README.md` 中 Pipe 推荐调用方式与 timeout 错误判断示例。
- 更新 `docs/API接口设计.md`，补充 Pipe 的结果版 / 便捷版双 API 说明。
- 更新 `docs/MQTT_COMPATIBILITY.md` 与 helper skill 中 `*` 通配符语义说明。
- 更新分析 / 优化类文档，使之与当前实现保持一致。

### Verification
- `go test ./...`
- `go test -race ./...`
- `go vet ./...`
