package adapter

import (
	"sync"
	"time"
)

type seenCache struct {
	mu    sync.Mutex
	ttl   time.Duration
	max   int
	items map[string]time.Time
}

func newSeenCache(ttl time.Duration, max int) *seenCache {
	if ttl <= 0 || max <= 0 {
		return nil
	}
	return &seenCache{ttl: ttl, max: max, items: make(map[string]time.Time)}
}

// seen 原子地判断 id 是否为重复消息并将其标记为已见：
// 首次见到返回 false 并记录 id；在 TTL 窗口内再次见到返回 true。
// 注意：seen 在判重的同时即写入记录，若随后本地投递失败，需调用 forget 撤销，
// 否则重投的同一消息会被误判为重复（见 Bridge.handleRemote）。
func (c *seenCache) seen(id string) bool {
	if c == nil || id == "" {
		return false
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if deadline, ok := c.items[id]; ok {
		if now.Before(deadline) {
			return true
		}
		delete(c.items, id)
	}
	c.items[id] = now.Add(c.ttl)
	if len(c.items) > c.max {
		c.purgeLocked(now)
	}
	return false
}

// purgeLocked 清理过期项；当条目数仍超过上限时，按 map 遍历顺序随机淘汰，
// 属于 best-effort 去重（与 adapter 包"无 exactly-once 保证"的语义一致）。
// 调用方应保证 dedupMaxEntries 足够覆盖一个去重窗口内的消息量，避免有效 ID 被误淘汰。
func (c *seenCache) purgeLocked(now time.Time) {
	for id, deadline := range c.items {
		if !now.Before(deadline) || len(c.items) > c.max {
			delete(c.items, id)
		}
		if len(c.items) <= c.max {
			return
		}
	}
}

// forget 删除指定 id 的去重记录。
//
// 用于本地投递失败后撤销 seen 的「已见」标记：seen 在判重时即原子记录 id，
// 若随后的本地投递失败，需调用 forget 回滚，使 transport 重投的同一消息不会被
// 误判为重复而丢弃（保障 at-least-once 的重投能力）。
func (c *seenCache) forget(id string) {
	if c == nil || id == "" {
		return
	}
	c.mu.Lock()
	delete(c.items, id)
	c.mu.Unlock()
}
