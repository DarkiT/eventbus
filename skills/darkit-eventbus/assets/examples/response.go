//go:build ignore

// response 演示请求-响应：SubscribeWithResponse + PublishSyncAll/Any。
// 运行： go run response.go
package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/darkit/eventbus"
)

func main() {
	bus := eventbus.New()
	defer bus.Close()

	// 注册两个响应处理器（注意：响应处理器只被 PublishSyncAll/Any* 命中，不被 Publish 命中）
	_ = bus.SubscribeWithResponse("calc.sum", func(topic string, payload any) (any, error) {
		nums := payload.([]int)
		s := 0
		for _, n := range nums {
			s += n
		}
		return s, nil
	})
	_ = bus.SubscribeWithResponse("calc.sum", func(topic string, payload any) (any, error) {
		nums := payload.([]int)
		if len(nums) == 0 {
			return nil, errors.New("empty input")
		}
		return len(nums), nil // 返回元素个数
	})

	// 收集所有响应
	result, err := bus.PublishSyncAll("calc.sum", []int{1, 2, 3})
	if err != nil {
		panic(err)
	}
	fmt.Printf("All: success=%v handlers=%d ok=%d fail=%d\n",
		result.Success, result.HandlerCount, result.SuccessCount, result.FailureCount)
	for i, r := range result.Results {
		fmt.Printf("  [%d] result=%v success=%v err=%v\n", i, r.Result, r.Success, r.Error)
	}

	// 任一成功即返回（带超时 ctx）
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	val, err := bus.PublishSyncAnyValueWithContext(ctx, "calc.sum", []int{4, 5})
	fmt.Printf("AnyValue: %v (err=%v)\n", val, err)
}
