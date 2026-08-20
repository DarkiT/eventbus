package eventbus

import (
	"context"
	"strings"
)

const (
	canonicalTopicSeparator = "."
	alternateTopicSeparator = "/"
	topicSeparatorByte      = '.'
)

// normalizeTopic 将主题中的所有分隔符统一为标准分隔符
// 处理边界情况：连续分隔符、前后分隔符、空白字符
func normalizeTopic(topic string) (string, error) {
	// 去除前后空白
	topic = strings.TrimSpace(topic)
	if topic == "" {
		return "", ErrInvalidTopic
	}

	// 统一 MQTT 风格 "/" 与内部 "." 分隔符。分隔符集合固定，避免公开可变全局配置
	// 在并发 publish/subscribe 热路径上引入 data race。
	result := strings.ReplaceAll(topic, alternateTopicSeparator, canonicalTopicSeparator)

	// 仅当存在首尾 "." 或连续 ".." 时才重排；规范主题走此快路径，保持零额外分配。
	// 需要重排时用单趟 byte 扫描合并连续 "." 并去首尾 "."，替代原多轮 ReplaceAll 的 O(n²)。
	// 按 byte 遍历对 UTF-8 安全：'.' 为 ASCII，多字节字符的后续 byte 均 >= 0x80，不会被误判。
	if len(result) > 0 && (result[0] == topicSeparatorByte || result[len(result)-1] == topicSeparatorByte || strings.Contains(result, "..")) {
		var b strings.Builder
		b.Grow(len(result))
		prevDot := true // 初值 true 以自然跳过前导分隔符
		for i := 0; i < len(result); i++ {
			if result[i] == topicSeparatorByte {
				if !prevDot {
					b.WriteByte(topicSeparatorByte)
					prevDot = true
				}
				continue
			}
			b.WriteByte(result[i])
			prevDot = false
		}
		result = b.String()
		if n := len(result); n > 0 && result[n-1] == topicSeparatorByte {
			result = result[:n-1]
		}
	}

	// 验证结果
	if result == "" {
		return "", ErrInvalidTopic
	}

	if err := validateTopicPattern(result); err != nil {
		return "", err
	}

	return result, nil
}

// validateTopicPattern 校验主题 / 模式中通配符的位置是否合法。
// 规则：
// - `+` / `*` 可作为任意单层级通配符，但必须独占一个层级。
// - `#` 只能独占最后一个层级。
func validateTopicPattern(topic string) error {
	parts := strings.Split(topic, ".")
	for idx, part := range parts {
		switch part {
		case "+", "*":
			continue
		case "#":
			if idx != len(parts)-1 {
				return ErrInvalidTopic
			}
		default:
			if strings.ContainsAny(part, "+#*") {
				return ErrInvalidTopic
			}
		}
	}
	return nil
}

// TopicGroup 表示一个主题组
type TopicGroup struct {
	prefix string
	bus    *EventBus
}

// buildTopic 构建带前缀的标准主题
func (g *TopicGroup) buildTopic(topic string) (string, error) {
	switch {
	case g == nil:
		// nil group 返回错误而非正常 topic：否则委托方法会继续访问 g.bus 触发
		// nil 解引用 panic。所有发布/订阅方法都先调 buildTopic，据此集中优雅失败。
		return "", ErrNilGroup
	case g.prefix == "":
		return normalizeTopic(topic)
	case topic == "":
		return normalizeTopic(g.prefix)
	default:
		return normalizeTopic(g.prefix + "." + topic)
	}
}

// NewGroup 创建一个新的主题组
func (e *EventBus) NewGroup(prefix string) *TopicGroup {
	return &TopicGroup{
		prefix: prefix,
		bus:    e,
	}
}

// Publish 在组内发布消息
func (g *TopicGroup) Publish(topic string, payload any) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.Publish(built, payload)
}

// Subscribe 订阅组内的主题
func (g *TopicGroup) Subscribe(topic string, handler any) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.Subscribe(built, handler)
}

// SubscribeWithOptions 使用订阅选项订阅组内主题。
//
// 可配合 WithHandlerID 与 UnsubscribeByID 实现闭包处理器的稳定退订。
func (g *TopicGroup) SubscribeWithOptions(topic string, handler any, opts ...SubscribeOption) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.SubscribeWithOptions(built, handler, opts...)
}

// SubscribeHandle 订阅组内主题并返回退订函数，适合闭包处理器精确退订。
func (g *TopicGroup) SubscribeHandle(topic string, handler any, opts ...SubscribeOption) (UnsubscribeFunc, error) {
	built, err := g.buildTopic(topic)
	if err != nil {
		return nil, err
	}
	return g.bus.SubscribeHandle(built, handler, opts...)
}

// Unsubscribe 取消订阅组内的主题
func (g *TopicGroup) Unsubscribe(topic string, handler any) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.Unsubscribe(built, handler)
}

// UnsubscribeByID 通过稳定处理器 ID 取消组内主题订阅。
func (g *TopicGroup) UnsubscribeByID(topic string, handlerID string) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.UnsubscribeByID(built, handlerID)
}

// UnsubscribeAll 取消组内主题的所有订阅
func (g *TopicGroup) UnsubscribeAll(topic string) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.UnsubscribeAll(built)
}

// PublishSync 在组内同步发布消息
func (g *TopicGroup) PublishSync(topic string, payload any) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.PublishSync(built, payload)
}

// PublishWithContext 在组内带上下文异步发布
func (g *TopicGroup) PublishWithContext(ctx context.Context, topic string, payload any) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.PublishWithContext(ctx, built, payload)
}

// PublishSyncWithContext 在组内带上下文同步发布
func (g *TopicGroup) PublishSyncWithContext(ctx context.Context, topic string, payload any) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.PublishSyncWithContext(ctx, built, payload)
}

// PublishSyncAll 组内响应式同步发布（全部成功）
func (g *TopicGroup) PublishSyncAll(topic string, payload any) (*SyncResult, error) {
	built, err := g.buildTopic(topic)
	if err != nil {
		return nil, err
	}
	return g.bus.PublishSyncAll(built, payload)
}

// PublishSyncAllWithContext 组内响应式同步发布（全部成功，透传上下文）
func (g *TopicGroup) PublishSyncAllWithContext(ctx context.Context, topic string, payload any) (*SyncResult, error) {
	built, err := g.buildTopic(topic)
	if err != nil {
		return nil, err
	}
	return g.bus.PublishSyncAllWithContext(ctx, built, payload)
}

// PublishSyncAny 组内响应式同步发布（任一成功）
func (g *TopicGroup) PublishSyncAny(topic string, payload any) (*SyncResult, error) {
	built, err := g.buildTopic(topic)
	if err != nil {
		return nil, err
	}
	return g.bus.PublishSyncAny(built, payload)
}

// PublishSyncAnyWithContext 组内响应式同步发布（任一成功，透传上下文）
func (g *TopicGroup) PublishSyncAnyWithContext(ctx context.Context, topic string, payload any) (*SyncResult, error) {
	built, err := g.buildTopic(topic)
	if err != nil {
		return nil, err
	}
	return g.bus.PublishSyncAnyWithContext(ctx, built, payload)
}

// PublishSyncAnyValue 组内快速返回首个成功处理器的结果。
func (g *TopicGroup) PublishSyncAnyValue(topic string, payload any) (any, error) {
	built, err := g.buildTopic(topic)
	if err != nil {
		return nil, err
	}
	return g.bus.PublishSyncAnyValue(built, payload)
}

// PublishSyncAnyValueWithContext 组内快速返回首个成功处理器的结果，支持上下文。
func (g *TopicGroup) PublishSyncAnyValueWithContext(ctx context.Context, topic string, payload any) (any, error) {
	built, err := g.buildTopic(topic)
	if err != nil {
		return nil, err
	}
	return g.bus.PublishSyncAnyValueWithContext(ctx, built, payload)
}

// SubscribeWithPriority 组内带优先级订阅
func (g *TopicGroup) SubscribeWithPriority(topic string, handler any, priority int) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.SubscribeWithPriority(built, handler, priority)
}

// SubscribeWithResponse 组内响应式订阅
func (g *TopicGroup) SubscribeWithResponse(topic string, handler ResponseHandler) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.SubscribeWithResponse(built, handler)
}

// SubscribeWithResponseContext 组内带上下文的响应式订阅
func (g *TopicGroup) SubscribeWithResponseContext(topic string, handler ResponseHandlerWithContext) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.SubscribeWithResponseContext(built, handler)
}

// SubscribeWithFilter 组内带过滤器订阅
func (g *TopicGroup) SubscribeWithFilter(topic string, handler any, filter EventFilter) error {
	built, err := g.buildTopic(topic)
	if err != nil {
		return err
	}
	return g.bus.SubscribeWithFilter(built, handler, filter)
}

// NewSubGroup 创建嵌套子组，子组前缀为父组前缀 + 子前缀。
//
// 若子前缀非法（如 # 不在末尾等非法通配符组合），返回 nil，而非静默回退为父前缀——
// 后者会让子组前缀塌缩成父前缀、悄悄破坏命名空间隔离。调用方据 nil 即可感知前缀非法。
func (g *TopicGroup) NewSubGroup(prefix string) *TopicGroup {
	if g == nil {
		return nil
	}
	newPrefix, err := g.buildTopic(prefix)
	if err != nil {
		return nil
	}
	return &TopicGroup{
		prefix: newPrefix,
		bus:    g.bus,
	}
}

// Prefix 返回当前组的前缀
func (g *TopicGroup) Prefix() string {
	if g == nil {
		return ""
	}
	return g.prefix
}

// GetTopicsByPrefix 返回组内指定前缀下的已注册主题列表。
func (g *TopicGroup) GetTopicsByPrefix(prefix string) []string {
	built, err := g.buildTopic(prefix)
	if err != nil {
		return nil
	}
	return g.bus.GetTopicsByPrefix(built)
}

// GetSubscriberCount 返回组内指定主题的订阅者数量
func (g *TopicGroup) GetSubscriberCount(topic string) (int, error) {
	built, err := g.buildTopic(topic)
	if err != nil {
		return 0, err
	}
	return g.bus.GetSubscriberCount(built)
}

// HasSubscribers 检查组内指定主题是否有订阅者
func (g *TopicGroup) HasSubscribers(topic string) bool {
	built, err := g.buildTopic(topic)
	if err != nil {
		return false
	}
	return g.bus.HasSubscribers(built)
}
