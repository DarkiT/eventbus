package eventbus

import "runtime"

// goroutineID 解析当前协程 ID，仅用于同 topic 重入投递检测（非热路径）。
// 无缓冲或队列已满时，handler 内再 Publish 同一 topic 会堵在 loop 自己的 channel 上；
// 用 ID 识别「我就是这个 loop」，改为挂到 nested 队列，避免生产环境死锁。
func goroutineID() uint64 {
	var buf [32]byte
	n := runtime.Stack(buf[:], false)
	var id uint64
	for i := 10; i < n; i++ { // 跳过 "goroutine "
		c := buf[i]
		if c < '0' || c > '9' {
			break
		}
		id = id*10 + uint64(c-'0')
	}
	return id
}
