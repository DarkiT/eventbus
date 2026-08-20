package eventbus

import (
	"errors"
	"testing"
)

// TestNilTopicGroupReturnsError 回归：在 nil *TopicGroup 上调用发布/订阅应返回
// ErrNilGroup 而非 nil 解引用 panic（NewSubGroup 前缀非法时会返回 nil）。
func TestNilTopicGroupReturnsError(t *testing.T) {
	var g *TopicGroup // nil

	if err := g.Publish("a", 1); !errors.Is(err, ErrNilGroup) {
		t.Fatalf("nil group Publish 应返回 ErrNilGroup，got %v", err)
	}
	if err := g.Subscribe("a", func(topic string, payload any) {}); !errors.Is(err, ErrNilGroup) {
		t.Fatalf("nil group Subscribe 应返回 ErrNilGroup，got %v", err)
	}
	if _, err := g.GetSubscriberCount("a"); !errors.Is(err, ErrNilGroup) {
		t.Fatalf("nil group GetSubscriberCount 应返回 ErrNilGroup，got %v", err)
	}
	if g.HasSubscribers("a") {
		t.Fatal("nil group HasSubscribers 应为 false")
	}
	// NewSubGroup / Prefix 已有 nil 守卫
	if g.NewSubGroup("x") != nil {
		t.Fatal("nil group NewSubGroup 应返回 nil")
	}
	if g.Prefix() != "" {
		t.Fatal("nil group Prefix 应返回空串")
	}
}
