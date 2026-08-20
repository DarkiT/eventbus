package eventbus

import (
	"context"
	"sort"
	"strings"
	"time"
)

// Unsubscribe 取消订阅
func (e *EventBus) Unsubscribe(topic string, handler any) error {
	if err := e.checkClosed(); err != nil {
		return err
	}

	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return err
	}

	ch, ok := e.channels.Load(normalizedTopic)
	if !ok {
		return ErrNoSubscriber
	}

	err = ch.unsubscribe(handler)
	if err != nil {
		if err == ErrChannelClosed {
			// 仅在成功摘除本 channel 时才移除 Trie 索引，与 tryRemoveEmptyChannel 对齐。
			// 否则并发下另一协程可能已用新 channel "复活"该 topic 并重新 Insert 索引，
			// 无条件 Remove 会删掉新 channel 的索引条目，导致通配符订阅静默漏投。
			if e.channels.CompareAndDelete(normalizedTopic, ch) {
				e.topicIndex.Remove(normalizedTopic)
			}
			return ErrNoSubscriber
		}
		return err
	}

	e.traceUnsubscribe(normalizedTopic, handler)
	e.tryRemoveEmptyChannel(normalizedTopic, ch)

	return nil
}

// UnsubscribeByID 通过 SubscribeWithOptions 配置的稳定处理器 ID 取消订阅。
func (e *EventBus) UnsubscribeByID(topic string, handlerID string) error {
	if err := e.checkClosed(); err != nil {
		return err
	}

	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return err
	}

	ch, ok := e.channels.Load(normalizedTopic)
	if !ok {
		return ErrNoSubscriber
	}

	err = ch.unsubscribeByID(handlerID)
	if err != nil {
		if err == ErrChannelClosed {
			// 与 Unsubscribe 一致：仅在成功摘除本 channel 时才移除 Trie 索引，
			// 避免并发下删掉已被新 channel 复活的索引条目导致通配符订阅漏投。
			if e.channels.CompareAndDelete(normalizedTopic, ch) {
				e.topicIndex.Remove(normalizedTopic)
			}
			return ErrNoSubscriber
		}
		return err
	}

	e.traceUnsubscribe(normalizedTopic, handlerID)
	e.tryRemoveEmptyChannel(normalizedTopic, ch)
	return nil
}

// UnsubscribeAll 取消主题的所有订阅
func (e *EventBus) UnsubscribeAll(topic string) error {
	if err := e.checkClosed(); err != nil {
		return err
	}

	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return err
	}

	ch, ok := e.channels.Load(normalizedTopic)
	if !ok {
		return ErrNoSubscriber
	}

	ch.Lock()
	ch.storeHandlers(nil)
	ch.handlerMap = make(map[uintptr]*HandlerInfo)
	ch.customIDMap = make(map[string]*HandlerInfo)
	ch.storeResponseHandlers(nil)
	ch.responseMap = make(map[uintptr]*HandlerInfo)
	ch.Unlock()
	e.tryRemoveEmptyChannel(normalizedTopic, ch)

	return nil
}

func (e *EventBus) tryRemoveEmptyChannel(normalizedTopic string, ch *channel) {
	if e == nil || ch == nil {
		return
	}

	e.registryMu.Lock()
	defer e.registryMu.Unlock()

	e.tryRemoveEmptyChannelLocked(normalizedTopic, ch)
}

// tryRemoveEmptyChannelLocked 回收没有任何处理器的 topic channel。
// 调用方必须持有 e.registryMu，确保并发 Subscribe 不会在取到 channel 后被误关。
func (e *EventBus) tryRemoveEmptyChannelLocked(normalizedTopic string, ch *channel) {
	if e == nil || ch == nil {
		return
	}
	if !ch.closeIfEmpty() {
		return
	}
	if e.channels.CompareAndDelete(normalizedTopic, ch) {
		e.topicIndex.Remove(normalizedTopic)
	}
}

// Close 关闭事件总线
func (e *EventBus) Close() {
	if !e.closed.CompareAndSwap(false, true) {
		return
	}

	e.registryMu.Lock()
	defer e.registryMu.Unlock()

	// 关闭所有通道
	e.channels.Range(func(key string, value *channel) bool {
		value.close()
		return true
	})
}

// Shutdown 优雅关闭：先标记排空（拒绝新发布），尽力等待已通过接收检查的发布调用
// 完成入队/分发，并等待所有通道队列中已入队的消息被消费完毕，或 ctx 超时后，
// 再执行与 Close 等价的关闭。
//
// 与 Close 的区别：Close 立即取消并丢弃队列内未消费消息；Shutdown 尽力排空，适用于
// 平滑发版/重启。排空成功返回 nil；仅当等待期间 ctx 取消/超时而提前 Close 时返回 ctx.Err()。
// 注意：无缓冲通道为同步交付语义、几乎无积压，drain 主要对有缓冲通道生效；超时或关闭后
// 仍在投递路径上的发送方会收到 ErrShuttingDown / ErrChannelClosed。
// 允许从异步 handler 内调用：不会等待当前 topic loop，也不会在 Close 时自等待死锁。
func (e *EventBus) Shutdown(ctx context.Context) error {
	if e == nil {
		return ErrEventBusClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if e.closed.Load() {
		return ErrEventBusClosed
	}
	// 标记排空，阻止新发布；channel.loop 仍在运行，持续消费既有队列。
	e.draining.Store(true)

	selfLoopID := e.currentTopicLoopID()
	ticker := time.NewTicker(shutdownPollInterval)
	defer ticker.Stop()
	for !e.channelsIdle(selfLoopID) {
		if e.closed.Load() {
			// 并发 Close 已丢弃剩余队列；再等 pending 会永久卡住。
			e.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			e.Close()
			return ctx.Err()
		case <-ticker.C:
		}
	}

	e.Close()
	return nil
}

func (e *EventBus) currentTopicLoopID() uint64 {
	id := goroutineID()
	if id == 0 || e == nil {
		return 0
	}
	var found uint64
	e.channels.Range(func(_ string, ch *channel) bool {
		if ch != nil && ch.loopID.Load() == id {
			found = id
			return false
		}
		return true
	})
	return found
}

// allChannelsIdle 检查所有通道的待消费队列与当前处理中的消息是否均已排空。
func (e *EventBus) allChannelsIdle() bool {
	return e.channelsIdle(0)
}

func (e *EventBus) isInFlightResponseWorker() bool {
	id := goroutineID()
	if id == 0 || e == nil {
		return false
	}
	_, ok := e.responseWorkers.Load(id)
	return ok
}

func (e *EventBus) trackResponseWorker() func() {
	id := goroutineID()
	if id == 0 || e == nil {
		return func() {}
	}
	e.responseWorkers.Store(id, struct{}{})
	return func() {
		e.responseWorkers.Delete(id)
	}
}

func (e *EventBus) trackBlockedPublishLoop() func() {
	id := e.currentTopicLoopID()
	if id == 0 || e == nil {
		return func() {}
	}
	e.blockedPublishLoops.Store(id, struct{}{})
	return func() {
		e.blockedPublishLoops.Delete(id)
	}
}

func (e *EventBus) channelsIdle(ignoreLoopID uint64) bool {
	// 从 topic loop 或响应处理器内部调用 Shutdown 时，不能等待自身所在的
	// activePublishes / inFlightResponses，否则会永久自死锁。
	fromResponse := e.isInFlightResponseWorker()
	if ignoreLoopID == 0 && !fromResponse {
		if e.activePublishes.Load() > 0 {
			return false
		}
		if e.inFlightResponses.Load() > 0 {
			return false
		}
	}
	empty := true
	e.channels.Range(func(_ string, value *channel) bool {
		loopID := value.loopID.Load()
		if ignoreLoopID != 0 && loopID == ignoreLoopID {
			return true
		}
		// topic handler 内调用 PublishSyncAll，响应处理器再 Shutdown：
		// 该 topic 的 activeDeliveries 仍为 1，必须跳过，否则形成环等待。
		if fromResponse {
			if _, blocked := e.blockedPublishLoops.Load(loopID); blocked {
				return true
			}
		}
		if !value.isIdle() {
			empty = false
			return false
		}
		return true
	})
	return empty
}

// HealthCheck 健康检查
func (e *EventBus) HealthCheck() error {
	return e.checkClosed()
}

// GetStats 获取统计信息
func (e *EventBus) GetStats() map[string]any {
	stats := make(map[string]any)

	channelCount := e.channels.Len()
	stats["channel_count"] = channelCount
	stats["buffer_size"] = e.bufferSize
	stats["timeout"] = e.getTimeout()
	stats["closed"] = e.closed.Load()

	return stats
}

// GetTopics 返回所有已注册的主题列表
func (e *EventBus) GetTopics() []string {
	if e == nil || e.closed.Load() {
		return nil
	}

	topics := make([]string, 0, e.channels.Len())
	e.channels.Range(func(topic string, ch *channel) bool {
		if ch.totalHandlerCount() == 0 {
			return true
		}
		topics = append(topics, topic)
		return true
	})
	return topics
}

// GetTopicsByPrefix 返回指定前缀下的已注册主题列表。
//
// prefix 会按主题规则归一化（例如 "/" 会转换为 "."）；空 prefix 返回全部主题。
// 返回结果按字典序排序，方便管理面、测试与诊断稳定展示。
func (e *EventBus) GetTopicsByPrefix(prefix string) []string {
	if e == nil || e.closed.Load() {
		return nil
	}

	normalizedPrefix := strings.TrimSpace(prefix)
	if normalizedPrefix != "" {
		var err error
		normalizedPrefix, err = normalizeTopic(normalizedPrefix)
		if err != nil {
			return nil
		}
	}

	topics := make([]string, 0, e.channels.Len())
	e.channels.Range(func(topic string, ch *channel) bool {
		if ch.totalHandlerCount() == 0 {
			return true
		}
		if normalizedPrefix == "" || strings.HasPrefix(topic, normalizedPrefix) {
			topics = append(topics, topic)
		}
		return true
	})
	sort.Strings(topics)
	return topics
}

// GetSubscriberCount 返回指定主题的订阅者数量（包括普通处理器和响应处理器）。
//
// 口径与实际投递一致：精确主题加上所有能匹配该主题的通配订阅都会计入。
// 例如 Subscribe("order.+") 之后 GetSubscriberCount("order.created") 为 1。
func (e *EventBus) GetSubscriberCount(topic string) (int, error) {
	if err := e.checkClosed(); err != nil {
		return 0, err
	}

	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return 0, err
	}

	return len(e.getHandlers(normalizedTopic)) + len(e.getResponseHandlers(normalizedTopic)), nil
}

// HasSubscribers 检查指定主题是否有订阅者
func (e *EventBus) HasSubscribers(topic string) bool {
	count, err := e.GetSubscriberCount(topic)
	return err == nil && count > 0
}

// HasHandlers 检查主题是否存在「普通处理器」订阅（不含响应式处理器）。
//
// 与 HasSubscribers（含响应式）区分：Publish / PublishBatch 等异步投递只投递普通处理器，
// 判断这类投递是否会命中订阅者时应使用本方法。匹配口径与 Publish 一致，包含通配订阅。
func (e *EventBus) HasHandlers(topic string) bool {
	if err := e.checkClosed(); err != nil {
		return false
	}
	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return false
	}
	return len(e.getHandlers(normalizedTopic)) > 0
}
