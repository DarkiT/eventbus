//go:build ignore

// basic 演示最小 pub/sub：通配符订阅、同步/异步发布、精确退订。
// 运行： go run basic.go
package main

import (
	"fmt"
	"time"

	"github.com/darkit/eventbus"
)

func main() {
	bus := eventbus.New()
	defer bus.Close()

	// 用具名函数变量订阅——每个是独立函数值，可精确退订（见 SKILL 坑 #1）
	onOrder := func(topic string, payload any) {
		fmt.Printf("order handler: [%s] %v\n", topic, payload)
	}
	// 通配符 + 匹配一层：order.created / order.paid ...
	if err := bus.Subscribe("order.+", onOrder); err != nil {
		panic(err)
	}

	// # 匹配零或多层
	_ = bus.Subscribe("audit.#", func(topic string, payload any) {
		fmt.Printf("audit: [%s] %v\n", topic, payload)
	})

	// 同步发布：等本次投递完成
	_ = bus.PublishSync("order.created", map[string]any{"id": 1})
	_ = bus.PublishSync("audit.order.created", "created id=1")

	// 异步发布：入队即返回，handler 稍后执行
	_ = bus.Publish("order.paid", map[string]any{"id": 1})
	time.Sleep(50 * time.Millisecond) // 等异步投递

	// 精确退订（具名函数指针唯一）
	_ = bus.Unsubscribe("order.+", onOrder)

	fmt.Println("topics:", bus.GetTopics())
}
