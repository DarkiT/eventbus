package eventbus

import (
	"strconv"
	"testing"
)

// 本文件为 cowMap（sync.Map 背板的并发主题表）的基准套件，覆盖写放大规模化、
// 读热路径、退订与混合读写，用于守护性能回归。

// benchChannel 构造一个不启动 loop 的裸 channel 指针，仅作 map value 占位，
// 使基准聚焦于 map 本身的读写成本，而非 channel 创建（会起 goroutine）。
func benchChannel(topic string) *channel { return &channel{topic: topic} }

// benchKeys 预生成 n 个不同的 topic key，避免基准中混入字符串拼接开销。
func benchKeys(n int) []string {
	ks := make([]string, n)
	for i := range ks {
		ks[i] = "topic-" + strconv.Itoa(i)
	}
	return ks
}

// --- 写放大：从空注册 N 个 topic 的总成本（sync.Map 应为 O(N)，而非旧 CoW 的 O(N^2)）---

func benchSubscribeN(b *testing.B, n int) {
	b.ReportAllocs()
	keys := benchKeys(n)
	val := benchChannel("v")
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		m := newCowMap[string, *channel]()
		for i := range n {
			m.LoadOrStore(keys[i], val)
		}
	}
}

func BenchmarkCowMap_SubscribeN_100(b *testing.B)  { benchSubscribeN(b, 100) }
func BenchmarkCowMap_SubscribeN_1000(b *testing.B) { benchSubscribeN(b, 1000) }
func BenchmarkCowMap_SubscribeN_5000(b *testing.B) { benchSubscribeN(b, 5000) }

// --- 读热路径：并发 Load（发布侧每条消息都要定位 channel，最热路径）---

func BenchmarkCowMap_LoadHotParallel(b *testing.B) {
	m := newCowMap[string, *channel]()
	keys := benchKeys(1024)
	val := benchChannel("v")
	for _, k := range keys {
		m.Store(k, val)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		var last *channel // goroutine 本地累积，避免并发写全局变量造成伪共享
		for pb.Next() {
			if v, ok := m.Load(keys[i&1023]); ok {
				last = v
			}
			i++
		}
		_ = last // Load 为真实方法调用不会被消除，仅需持有结果
	})
}

// --- 退订：CompareAndDelete 单次成本（sync.Map 原生 CAS，O(1)、无整表复制）---
// 在稳定的 1000 元素 map 上循环「删除→复原」，避免每轮重建 map 导致 b.N 爆炸。
// 测得为 CompareAndDelete + Store 一对的成本，二者均为 O(1)，与 map 规模无关。

func BenchmarkCowMap_CompareAndDelete_1000(b *testing.B) {
	const n = 1000
	keys := benchKeys(n)
	val := benchChannel("v")
	m := newCowMap[string, *channel]()
	for i := range n {
		m.Store(keys[i], val)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		k := keys[i%n]
		m.CompareAndDelete(k, val)
		m.Store(k, val) // 复原，保持 map 规模稳定
	}
}

// --- 混合读写：绝大多数读、少量写，贴近真实 pub/sub 负载 ---

func BenchmarkCowMap_MixedReadWriteParallel(b *testing.B) {
	m := newCowMap[string, *channel]()
	keys := benchKeys(1024)
	val := benchChannel("v")
	for _, k := range keys {
		m.Store(k, val)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		var last *channel // goroutine 本地累积，避免伪共享
		for pb.Next() {
			k := keys[i&1023]
			// 约 1/16 为写（订阅/退订），其余为读（发布定位）
			if i&15 == 0 {
				m.LoadOrStore(k, val)
			} else if v, ok := m.Load(k); ok {
				last = v
			}
			i++
		}
		_ = last
	})
}
