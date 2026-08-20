package eventbus

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSubscribeOnce_UnsubscribeOriginalHandler(t *testing.T) {
	bus := New()
	defer bus.Close()

	var count atomic.Int32
	handler := func(topic string, payload any) {
		count.Add(1)
	}

	require.NoError(t, bus.SubscribeOnce("once.unsub", handler))
	require.NoError(t, bus.Unsubscribe("once.unsub", handler))
	require.NoError(t, bus.PublishSync("once.unsub", "payload"))
	assert.Equal(t, int32(0), count.Load())
	assert.False(t, bus.HasSubscribers("once.unsub"))
}

func TestSubscribeOnce_ContextUnsubscribeOriginalHandler(t *testing.T) {
	bus := New()
	defer bus.Close()

	var count atomic.Int32
	handler := func(ctx context.Context, topic string, payload any) {
		count.Add(1)
	}

	require.NoError(t, bus.SubscribeOnce("once.ctx.unsub", handler))
	require.NoError(t, bus.Unsubscribe("once.ctx.unsub", handler))
	require.NoError(t, bus.PublishSync("once.ctx.unsub", "payload"))
	assert.Equal(t, int32(0), count.Load())
}

func TestSubscribeOnce_IndependentSameSiteClosures(t *testing.T) {
	bus := New()
	defer bus.Close()

	var count atomic.Int32
	for range 3 {
		require.NoError(t, bus.SubscribeOnce("once.multi", func(topic string, payload any) {
			count.Add(1)
		}))
	}

	require.NoError(t, bus.PublishSync("once.multi", "first"))
	assert.Equal(t, int32(3), count.Load())

	require.NoError(t, bus.PublishSync("once.multi", "second"))
	assert.Equal(t, int32(3), count.Load())
}

func TestHasHandlersIncludesWildcardMatches(t *testing.T) {
	bus := New()
	defer bus.Close()

	require.NoError(t, bus.Subscribe("order.+", func(string, any) {}))

	assert.True(t, bus.HasHandlers("order.created"), "Publish 会命中通配订阅，查询口径必须一致")
	assert.True(t, bus.HasSubscribers("order.created"))

	count, err := bus.GetSubscriberCount("order.created")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	assert.False(t, bus.HasHandlers("user.created"))
}

func TestGetSubscriberCountSumsExactAndWildcard(t *testing.T) {
	bus := New()
	defer bus.Close()

	require.NoError(t, bus.Subscribe("order.created", func(string, any) {}))
	require.NoError(t, bus.Subscribe("order.+", func(string, any) {}))
	require.NoError(t, bus.SubscribeWithResponse("order.#", func(string, any) (any, error) {
		return nil, nil
	}))

	count, err := bus.GetSubscriberCount("order.created")
	require.NoError(t, err)
	assert.Equal(t, 3, count)
	assert.True(t, bus.HasHandlers("order.created"))
	assert.True(t, bus.HasSubscribers("order.created"))
}

func TestCloseIfEmptyDoesNotLeakPendingMessages(t *testing.T) {
	bus := New(8)
	defer bus.Close()

	started := make(chan struct{})
	release := make(chan struct{})
	var first atomic.Bool
	handler := func(string, any) {
		if first.CompareAndSwap(false, true) {
			close(started)
			<-release
		}
	}

	ch := newChannel("pending.drain", 8, bus)
	require.NoError(t, ch.subscribe(handler))
	require.NoError(t, ch.publishAsync(context.Background(), "pending.drain", 1))
	<-started
	for i := 2; i <= 4; i++ {
		require.NoError(t, ch.publishAsync(context.Background(), "pending.drain", i))
	}

	require.NoError(t, ch.unsubscribe(handler))
	require.True(t, ch.closeIfEmpty())
	close(release)

	require.Eventually(t, func() bool {
		return ch.pendingMessages.Load() == 0
	}, time.Second, 5*time.Millisecond)
}

func TestSubscribeHandleUnsubscribesClosure(t *testing.T) {
	bus := New()
	defer bus.Close()

	var count atomic.Int32
	cancel, err := bus.SubscribeHandle("handle.topic", func(string, any) {
		count.Add(1)
	})
	require.NoError(t, err)
	require.NotNil(t, cancel)

	require.NoError(t, bus.PublishSync("handle.topic", "one"))
	assert.Equal(t, int32(1), count.Load())

	require.NoError(t, cancel())
	require.NoError(t, cancel())
	require.NoError(t, bus.PublishSync("handle.topic", "two"))
	assert.Equal(t, int32(1), count.Load())
	assert.False(t, bus.HasSubscribers("handle.topic"))
}

func TestSubscribeHandle_NilGroup(t *testing.T) {
	var group *TopicGroup
	cancel, err := group.SubscribeHandle("topic", func(string, any) {})
	require.ErrorIs(t, err, ErrNilGroup)
	assert.Nil(t, cancel)
}

func TestTopicGroupSubscribeHandle(t *testing.T) {
	bus := New()
	defer bus.Close()

	var count atomic.Int32
	group := bus.NewGroup("tenant")
	cancel, err := group.SubscribeHandle("orders", func(string, any) {
		count.Add(1)
	})
	require.NoError(t, err)

	require.NoError(t, group.PublishSync("orders", "payload"))
	assert.Equal(t, int32(1), count.Load())
	require.NoError(t, cancel())
	require.NoError(t, group.PublishSync("orders", "payload"))
	assert.Equal(t, int32(1), count.Load())
}

func TestPipeSubscribeOnce_UnsubscribeOriginalHandler(t *testing.T) {
	pipe := NewPipe[int]()
	defer pipe.Close()

	var count atomic.Int32
	handler := func(v int) {
		count.Add(1)
	}

	require.NoError(t, pipe.SubscribeOnce(handler))
	require.NoError(t, pipe.Unsubscribe(handler))
	require.NoError(t, pipe.PublishSync(7))
	assert.Equal(t, int32(0), count.Load())
}

func TestPipeSubscribeHandleUnsubscribesClosure(t *testing.T) {
	pipe := NewPipe[int]()
	defer pipe.Close()

	var count atomic.Int32
	cancel, err := pipe.SubscribeHandle(func(v int) {
		count.Add(1)
	})
	require.NoError(t, err)

	require.NoError(t, pipe.PublishSync(1))
	assert.Equal(t, int32(1), count.Load())
	require.NoError(t, cancel())
	require.NoError(t, pipe.PublishSync(2))
	assert.Equal(t, int32(1), count.Load())
}

func TestPipeUnsubscribeClearsCustomID(t *testing.T) {
	pipe := NewPipe[int]()
	defer pipe.Close()

	handler := func(int) {}
	require.NoError(t, pipe.SubscribeWithOptions(handler, WithHandlerID("pipe-id")))
	require.NoError(t, pipe.Unsubscribe(handler))
	require.NoError(t, pipe.SubscribeWithOptions(handler, WithHandlerID("pipe-id")))
}

func TestWildcardSubscribeThenPublishSyncIsVisible(t *testing.T) {
	const rounds = 64
	for range rounds {
		bus := New()
		var got atomic.Int32
		var wg sync.WaitGroup
		wg.Go(func() {
			_ = bus.Subscribe("race.+", func(string, any) {
				got.Add(1)
			})
		})
		wg.Wait()
		require.NoError(t, bus.PublishSync("race.item", "payload"))
		assert.Equal(t, int32(1), got.Load())
		bus.Close()
	}
}
