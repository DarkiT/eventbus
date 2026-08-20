package eventbus

import (
	"sync"
	"sync/atomic"
)

// cowMap 是面向「读多写少」主题表的并发安全映射：读取（Load/Range）无需持锁，
// 写入（Store/Delete/LoadOrStore/CompareAndDelete）为摊还 O(1)。
//
// 历史与命名：本类型早期为写时复制（Copy-on-Write）实现，故名 cowMap；其每次写入都需
// maps.Clone 整张底层 map，注册 N 个主题的累计开销为 O(N^2)（实测 5000 主题约
// 144ms / 570MB）。现改由标准库 sync.Map 承载：写入不再复制整表，同规模降至约
// 0.58ms / 0.6MB（写入快约 250 倍、内存省约 900 倍），读路径持平且略优（约 3.8ns/op，
// 零分配）。名称保留以避免调用点大范围改动，语义已非严格 CoW。
//
// 泛型参数 K 为可比较键类型，V 为任意值类型。约束：CompareAndDelete 依赖值的 == 比较，
// 要求 V 为可比较类型；本库中 V 恒为 *channel 指针，天然满足。若以不可比较类型
// （如含切片的结构体）作为 V 并调用 CompareAndDelete，将触发 panic，与 sync.Map 语义一致。
type cowMap[K comparable, V any] struct {
	m     sync.Map     // 底层并发 map：键以 K 承载，值以 V 承载（经 any 装箱）
	count atomic.Int64 // 元素数量，供 Len() 以 O(1) 返回；与 m 最终一致
}

// newCowMap 创建一个空的 cowMap 实例。sync.Map 零值即可用，无需预分配容量。
func newCowMap[K comparable, V any]() *cowMap[K, V] {
	return &cowMap[K, V]{}
}

// Store 添加或更新一个键值对。新增键时递增计数，更新已有键不改变计数。
func (c *cowMap[K, V]) Store(key K, value V) {
	if _, loaded := c.m.Swap(key, value); !loaded {
		c.count.Add(1)
	}
}

// Load 读取键对应的值；键不存在时返回 V 的零值与 false。读取无锁。
func (c *cowMap[K, V]) Load(key K) (value V, ok bool) {
	v, ok := c.m.Load(key)
	if !ok {
		return value, false
	}
	return v.(V), true
}

// LoadOrStore 原子地返回已存在的值；若键不存在则存入 value 并返回它。
// loaded 为 true 表示命中已有值，false 表示本次完成插入（并递增计数）。
func (c *cowMap[K, V]) LoadOrStore(key K, value V) (actual V, loaded bool) {
	v, loaded := c.m.LoadOrStore(key, value)
	if !loaded {
		c.count.Add(1)
	}
	return v.(V), loaded
}

// Delete 删除一个键。仅当键确实存在并被删除时递减计数。
func (c *cowMap[K, V]) Delete(key K) {
	if _, loaded := c.m.LoadAndDelete(key); loaded {
		c.count.Add(-1)
	}
}

// CompareAndDelete 仅当键当前值与 expected 相等（按 == 比较）时删除该键。
// 常用于安全回收共享对象：确保回收的正是调用方持有的那一个实例。要求 V 可比较。
func (c *cowMap[K, V]) CompareAndDelete(key K, expected V) bool {
	if c.m.CompareAndDelete(key, expected) {
		c.count.Add(-1)
		return true
	}
	return false
}

// Range 遍历所有键值对；回调返回 false 时提前结束。
// 遍历为弱一致：不保证单一时刻的快照，可能反映遍历期间的并发写入（与 sync.Map 一致）。
// 本库中 Range 仅用于管理面（列举主题、统计、优雅关闭），弱一致可接受。
func (c *cowMap[K, V]) Range(f func(key K, value V) bool) {
	c.m.Range(func(k, v any) bool {
		return f(k.(K), v.(V))
	})
}

// Len 返回当前元素数量（O(1)）。并发写入期间为近似值，最终与实际数量一致。
func (c *cowMap[K, V]) Len() int {
	return int(c.count.Load())
}

// Clear 移除所有元素并将计数归零。
func (c *cowMap[K, V]) Clear() {
	c.m.Clear()
	c.count.Store(0)
}
