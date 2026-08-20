//go:build ignore

// pipe 演示泛型管道 Pipe[T]：类型安全的消息流。
// 运行： go run pipe.go
package main

import (
	"fmt"
	"time"

	"github.com/darkit/eventbus"
)

// OrderEvent 强类型消息
type OrderEvent struct {
	ID     int
	Amount float64
}

func main() {
	p := eventbus.NewBufferedPipe[OrderEvent](64)
	defer p.Close()

	// 类型安全订阅，无需 any 断言
	_ = p.Subscribe(func(o OrderEvent) {
		fmt.Printf("order #%d amount=%.2f\n", o.ID, o.Amount)
	})

	// 高优先级审计订阅
	_ = p.SubscribeWithPriority(func(o OrderEvent) {
		fmt.Printf("[audit] order #%d\n", o.ID)
	}, 10)

	// 响应式订阅：返回 cancel 句柄可精确取消
	cancel, _ := p.SubscribeWithResponse(func(o OrderEvent) (any, error) {
		return o.Amount * 1.1, nil // 含税
	})
	defer cancel()

	p.Publish(OrderEvent{ID: 1, Amount: 100})
	p.PublishSync(OrderEvent{ID: 2, Amount: 200})

	time.Sleep(50 * time.Millisecond)
}
