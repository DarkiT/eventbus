package eventbus

import (
	"reflect"
	"sort"
	"sync"
)

const (
	defaultMaxDataKeyTopics = 4096
	defaultMaxDataKeys      = 128
)

// DataKeyTracker 记录各 topic 下 map payload 出现过的字符串 key。
//
// 它实现 IMiddleware，只有调用方显式 bus.Use(tracker) 时才工作，避免默认发布热路径
// 承担 schema 观测成本。该组件适合管理面、调试页、动态事件治理等需要了解 payload
// 形状的场景；高基数 topic 可通过 WithDataKeyTrackerLimits 设置上限。
type DataKeyTracker struct {
	mu              sync.RWMutex
	keys            map[string]map[string]struct{}
	maxTopics       int
	maxKeysPerTopic int
}

// DataKeyTrackerOption 配置 DataKeyTracker。
type DataKeyTrackerOption func(*DataKeyTracker)

// WithDataKeyTrackerLimits 设置 DataKeyTracker 的 topic 与 key 跟踪上限。
//
// maxTopics 或 maxKeysPerTopic 小于等于 0 时分别表示不限制；默认限制为
// 4096 个 topic、每个 topic 128 个 key，以防动态 topic 或脏数据导致内存无界增长。
func WithDataKeyTrackerLimits(maxTopics, maxKeysPerTopic int) DataKeyTrackerOption {
	return func(t *DataKeyTracker) {
		t.maxTopics = maxTopics
		t.maxKeysPerTopic = maxKeysPerTopic
	}
}

// NewDataKeyTracker 创建 payload key 观测中间件。
func NewDataKeyTracker(opts ...DataKeyTrackerOption) *DataKeyTracker {
	tracker := &DataKeyTracker{
		keys:            make(map[string]map[string]struct{}),
		maxTopics:       defaultMaxDataKeyTopics,
		maxKeysPerTopic: defaultMaxDataKeys,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(tracker)
		}
	}
	return tracker
}

// Before 实现 IMiddleware，记录 map payload 的字符串 key 并原样返回 payload。
func (t *DataKeyTracker) Before(topic string, payload any) any {
	if t == nil {
		return payload
	}
	keys := extractStringMapKeys(payload)
	if len(keys) == 0 {
		return payload
	}
	normalized, err := normalizeTopic(topic)
	if err != nil {
		return payload
	}
	t.record(normalized, keys)
	return payload
}

// After 实现 IMiddleware；DataKeyTracker 不需要完成后处理。
func (t *DataKeyTracker) After(string, any) {}

// ListDataKeys 返回指定 topic 已观测到的 payload 字符串 key，结果按字典序排序。
func (t *DataKeyTracker) ListDataKeys(topic string) []string {
	if t == nil {
		return nil
	}
	normalized, err := normalizeTopic(topic)
	if err != nil {
		return nil
	}
	t.mu.RLock()
	keySet := t.keys[normalized]
	if len(keySet) == 0 {
		t.mu.RUnlock()
		return nil
	}
	keys := make([]string, 0, len(keySet))
	for key := range keySet {
		keys = append(keys, key)
	}
	t.mu.RUnlock()
	sort.Strings(keys)
	return keys
}

// Snapshot 返回 topic -> keys 的稳定快照，便于调试页或指标导出。
func (t *DataKeyTracker) Snapshot() map[string][]string {
	result := make(map[string][]string)
	if t == nil {
		return result
	}
	t.mu.RLock()
	for topic, keySet := range t.keys {
		keys := make([]string, 0, len(keySet))
		for key := range keySet {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		result[topic] = keys
	}
	t.mu.RUnlock()
	return result
}

// Reset 清空已观测到的 payload key。
func (t *DataKeyTracker) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.keys = make(map[string]map[string]struct{})
	t.mu.Unlock()
}

func (t *DataKeyTracker) record(topic string, keys []string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	keySet := t.keys[topic]
	if keySet == nil {
		if t.maxTopics > 0 && len(t.keys) >= t.maxTopics {
			return
		}
		keySet = make(map[string]struct{}, min(len(keys), positiveLimitOrLen(t.maxKeysPerTopic, len(keys))))
		t.keys[topic] = keySet
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		if t.maxKeysPerTopic > 0 && len(keySet) >= t.maxKeysPerTopic {
			return
		}
		keySet[key] = struct{}{}
	}
}

func extractStringMapKeys(payload any) []string {
	if payload == nil {
		return nil
	}
	switch v := payload.(type) {
	case map[string]any:
		return keysOfStringAnyMap(v)
	case map[string]string:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		return keys
	}

	value := reflect.ValueOf(payload)
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Map || value.Type().Key().Kind() != reflect.String {
		return nil
	}
	keys := make([]string, 0, value.Len())
	iter := value.MapRange()
	for iter.Next() {
		keys = append(keys, iter.Key().String())
	}
	return keys
}

func keysOfStringAnyMap(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func positiveLimitOrLen(limit int, length int) int {
	if limit > 0 && limit < length {
		return limit
	}
	return length
}
