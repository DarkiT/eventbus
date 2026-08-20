package eventbus

import (
	"context"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReentrantPublishFromHandlerDoesNotDeadlock(t *testing.T) {
	bus := New() // 默认无缓冲：旧实现会在 handler 内 Publish 同 topic 时死锁
	defer bus.Close()

	var count atomic.Int32
	require.NoError(t, bus.Subscribe("reentrant.topic", func(topic string, payload any) {
		n := count.Add(1)
		if n == 1 {
			require.NoError(t, bus.Publish(topic, "nested"))
		}
	}))

	done := make(chan struct{})
	go func() {
		defer close(done)
		require.NoError(t, bus.Publish("reentrant.topic", "first"))
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler 内同 topic Publish 死锁")
	}

	require.Eventually(t, func() bool {
		return count.Load() == 2
	}, time.Second, 5*time.Millisecond)
}

func TestPublishWithCancelledContextAfterEnqueueStillSucceeds(t *testing.T) {
	bus := New(8)
	defer bus.Close()

	started := make(chan struct{})
	release := make(chan struct{})
	var got atomic.Int32
	require.NoError(t, bus.Subscribe("ctx.false.fail", func(string, any) {
		close(started)
		<-release
		got.Add(1)
	}))

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, bus.PublishWithContext(ctx, "ctx.false.fail", "payload"))
	<-started
	cancel()
	close(release)

	require.Eventually(t, func() bool {
		return got.Load() == 1
	}, time.Second, 5*time.Millisecond)
}

func TestNilPayloadDoesNotPanicReflectHandler(t *testing.T) {
	bus := New()
	defer bus.Close()

	type handler func(string, any)
	var got atomic.Bool
	var h handler = func(topic string, payload any) {
		got.Store(true)
		assert.Nil(t, payload)
	}

	require.NoError(t, bus.Subscribe("nil.payload", h))
	require.NotPanics(t, func() {
		require.NoError(t, bus.PublishSync("nil.payload", nil))
	})
	assert.True(t, got.Load())
}

func TestChannelLoopSurvivesHandlerPanic(t *testing.T) {
	bus := New()
	defer bus.Close()

	var recovered atomic.Int32
	require.NoError(t, bus.Subscribe("panic.survive", func(string, any) {
		if recovered.Add(1) == 1 {
			panic("boom")
		}
	}))

	require.NoError(t, bus.PublishSync("panic.survive", 1))
	require.NoError(t, bus.PublishSync("panic.survive", 2))
	assert.Equal(t, int32(2), recovered.Load())
}

func TestSmartFilterStartCleanupIdempotent(t *testing.T) {
	before := runtime.NumGoroutine()
	filter := NewSmartFilter()
	filter.StartCleanup(time.Hour)
	filter.StartCleanup(time.Hour)
	filter.StartCleanup(time.Hour)
	time.Sleep(20 * time.Millisecond)
	after := runtime.NumGoroutine()
	filter.Stop()

	assert.Less(t, after-before, 3, "重复 StartCleanup 不应每个调用都泄漏协程")
}

func TestPipeReentrantPublishFromHandlerDoesNotDeadlock(t *testing.T) {
	pipe := NewPipe[int]()
	defer pipe.Close()

	var count atomic.Int32
	require.NoError(t, pipe.Subscribe(func(v int) {
		n := count.Add(1)
		if n == 1 {
			require.NoError(t, pipe.Publish(v+1))
		}
	}))

	done := make(chan struct{})
	go func() {
		defer close(done)
		require.NoError(t, pipe.Publish(1))
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Pipe handler 内 Publish 死锁")
	}

	require.Eventually(t, func() bool {
		return count.Load() == 2
	}, time.Second, 5*time.Millisecond)
}

func TestConcurrentPubSubUnsubShutdownStable(t *testing.T) {
	bus := New(64)
	var delivered atomic.Int64
	handler := func(string, any) {
		delivered.Add(1)
	}
	require.NoError(t, bus.Subscribe("mix.topic", handler))
	require.NoError(t, bus.Subscribe("mix.+", handler))

	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				_ = bus.Publish("mix.topic", 1)
			}
		})
	}
	wg.Go(func() {
		for i := range 50 {
			cancelFn, err := bus.SubscribeHandle("mix.item", func(string, any) {})
			if err != nil {
				return
			}
			_ = bus.Publish("mix.item", i)
			_ = cancelFn()
		}
	})

	time.Sleep(50 * time.Millisecond)
	cancel()
	wg.Wait()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	require.NoError(t, bus.Shutdown(shutCtx))
	assert.ErrorIs(t, bus.Publish("mix.topic", 1), ErrEventBusClosed)
	assert.Greater(t, delivered.Load(), int64(0))
}

func TestCloseDoesNotLeakTopicLoops(t *testing.T) {
	before := runtime.NumGoroutine()
	bus := New(8)
	for i := range 32 {
		topic := "leak." + strconv.Itoa(i)
		require.NoError(t, bus.Subscribe(topic, func(string, any) {}))
		require.NoError(t, bus.Publish(topic, i))
	}
	bus.Close()
	require.Eventually(t, func() bool {
		return runtime.NumGoroutine() <= before+5
	}, 2*time.Second, 20*time.Millisecond)
}

func TestCloseFromAsyncHandlerDoesNotDeadlock(t *testing.T) {
	bus := New(8)
	closed := make(chan struct{})
	require.NoError(t, bus.Subscribe("system.shutdown", func(string, any) {
		bus.Close()
		close(closed)
	}))
	require.NoError(t, bus.Publish("system.shutdown", 1))

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("handler 内 Close 自等待死锁")
	}
	assert.ErrorIs(t, bus.Publish("system.shutdown", 2), ErrEventBusClosed)
}

func TestShutdownFromAsyncHandlerDoesNotDeadlock(t *testing.T) {
	bus := New(8)
	done := make(chan error, 1)
	require.NoError(t, bus.Subscribe("system.shutdown", func(string, any) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		done <- bus.Shutdown(ctx)
	}))
	require.NoError(t, bus.Publish("system.shutdown", 1))

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("handler 内 Shutdown 死锁")
	}
	assert.ErrorIs(t, bus.HealthCheck(), ErrEventBusClosed)
}

func TestShutdownCancelledIdleBusReturnsNil(t *testing.T) {
	bus := New(8)
	require.NoError(t, bus.Subscribe("idle", func(string, any) {}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, bus.Shutdown(ctx))
	assert.ErrorIs(t, bus.HealthCheck(), ErrEventBusClosed)
}

func TestShutdownWaitsTimedOutResponseHandlers(t *testing.T) {
	bus := New()
	bus.SetTimeout(20 * time.Millisecond)
	finished := make(chan struct{})
	require.NoError(t, bus.SubscribeWithResponseContext("rpc", func(ctx context.Context, topic string, payload any) (any, error) {
		time.Sleep(80 * time.Millisecond)
		close(finished)
		return "ok", nil
	}))
	_, err := bus.PublishSyncAll("rpc", 1)
	require.Error(t, err)

	shutCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, bus.Shutdown(shutCtx))
	select {
	case <-finished:
	default:
		t.Fatal("Shutdown 在超时响应处理器仍运行时就返回了")
	}
}

func TestPublishSyncAnyValueSucceedsWhenHandlerCancelsContext(t *testing.T) {
	bus := New()
	defer bus.Close()

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, bus.SubscribeWithResponse("anyval.cancel", func(string, any) (any, error) {
		cancel()
		return "ok", nil
	}))
	v, err := bus.PublishSyncAnyValueWithContext(ctx, "anyval.cancel", "p")
	require.NoError(t, err)
	assert.Equal(t, "ok", v)
}

func TestPublishSyncAllSucceedsWhenHandlerCancelsContext(t *testing.T) {
	bus := New()
	defer bus.Close()

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, bus.SubscribeWithResponse("all.cancel.after", func(string, any) (any, error) {
		cancel()
		return "ok", nil
	}))
	result, err := bus.PublishSyncAllWithContext(ctx, "all.cancel.after", "p")
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Equal(t, 1, result.SuccessCount)
}

func TestShutdownUnblocksWhenCloseRunsConcurrently(t *testing.T) {
	bus := New(256)
	require.NoError(t, bus.Subscribe("slow", func(string, any) {
		time.Sleep(20 * time.Millisecond)
	}))
	for i := range 40 {
		require.NoError(t, bus.Publish("slow", i))
	}

	go func() {
		time.Sleep(10 * time.Millisecond)
		bus.Close()
	}()

	done := make(chan error, 1)
	go func() {
		done <- bus.Shutdown(context.Background())
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("并发 Close 后 Shutdown(Background) 因 pendingMessages 泄漏永久阻塞")
	}
}

func TestWildcardAndExactConcurrentDelivery(t *testing.T) {
	bus := New(32)
	defer bus.Close()

	var exact, wild atomic.Int32
	require.NoError(t, bus.Subscribe("order.created", func(string, any) { exact.Add(1) }))
	require.NoError(t, bus.Subscribe("order.+", func(string, any) { wild.Add(1) }))

	var wg sync.WaitGroup
	const n = 200
	wg.Add(n)
	for range n {
		go func() {
			defer wg.Done()
			require.NoError(t, bus.PublishSync("order.created", "x"))
		}()
	}
	wg.Wait()

	assert.Equal(t, int32(n), exact.Load())
	assert.Equal(t, int32(n), wild.Load())
}

func TestSingletonShutdownUnblocksWhenHandlerCallsClose(t *testing.T) {
	ResetSingleton()
	defer ResetSingleton()

	started := make(chan struct{})
	require.NoError(t, Subscribe("singleton.die", func(string, any) {
		close(started)
		Close()
	}))
	require.NoError(t, Publish("singleton.die", 1))
	<-started

	done := make(chan error, 1)
	go func() {
		done <- Shutdown(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("包级 Shutdown 与 handler 内 Close 因全局锁自死锁")
	}
}

func TestFinalAdversarialMixedAPI(t *testing.T) {
	bus := New(64)
	var delivered atomic.Int64
	require.NoError(t, bus.Subscribe("mix.exact", func(string, any) { delivered.Add(1) }))
	require.NoError(t, bus.Subscribe("mix.+", func(string, any) { delivered.Add(1) }))
	require.NoError(t, bus.SubscribeOnce("mix.once", func(string, any) { delivered.Add(1) }))
	cancel, err := bus.SubscribeHandle("mix.handle", func(string, any) { delivered.Add(1) })
	require.NoError(t, err)
	require.NoError(t, bus.SubscribeReliable("mix.rel", func(ctx context.Context, topic string, payload any) error {
		delivered.Add(1)
		return nil
	}, WithMaxAttempts(1)))
	group := bus.NewGroup("tenant")
	require.NoError(t, group.Subscribe("orders", func(string, any) { delivered.Add(1) }))

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 40 {
				_ = bus.Publish("mix.exact", i)
				_ = bus.Publish("mix.item", i)
				_ = bus.Publish("mix.handle", i)
				_ = bus.Publish("mix.rel", i)
				_ = group.Publish("orders", i)
			}
		})
	}
	wg.Wait()
	require.NoError(t, cancel())
	require.NoError(t, bus.PublishSync("mix.once", 1))

	ctx, cancelCtx := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelCtx()
	require.NoError(t, bus.Shutdown(ctx))
	assert.Greater(t, delivered.Load(), int64(0))
	assert.ErrorIs(t, bus.Publish("mix.exact", 1), ErrEventBusClosed)
}

func TestShutdownFromNestedTopicThenResponseDoesNotDeadlock(t *testing.T) {
	bus := New()
	done := make(chan error, 1)
	require.NoError(t, bus.SubscribeWithResponse("rpc.nested", func(string, any) (any, error) {
		done <- bus.Shutdown(context.Background())
		return "ok", nil
	}))
	require.NoError(t, bus.Subscribe("cmd.shutdown", func(string, any) {
		_, _ = bus.PublishSyncAll("rpc.nested", 1)
	}))
	require.NoError(t, bus.Publish("cmd.shutdown", 1))

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("topic handler → PublishSyncAll → 响应处理器 Shutdown 环等待死锁")
	}
	assert.ErrorIs(t, bus.HealthCheck(), ErrEventBusClosed)
}

func TestPublishSyncAllDoesNotTimeoutAfterHandlerSuccess(t *testing.T) {
	bus := New()
	defer bus.Close()
	bus.SetTimeout(50 * time.Millisecond)

	require.NoError(t, bus.SubscribeWithResponse("rpc.fast", func(string, any) (any, error) {
		return "ok", nil
	}))

	for range 80 {
		result, err := bus.PublishSyncAll("rpc.fast", 1)
		require.NoError(t, err, "即时成功的响应处理器不应被短 deadline 误报超时")
		require.NotNil(t, result)
		assert.True(t, result.Success)
		assert.Equal(t, 1, result.SuccessCount)
	}
}

func TestPipePublishSyncAllDoesNotTimeoutAfterHandlerSuccess(t *testing.T) {
	pipe := NewPipeWithTimeout[int](50 * time.Millisecond)
	defer pipe.Close()

	_, err := pipe.SubscribeWithResponse(func(int) (any, error) {
		return "ok", nil
	})
	require.NoError(t, err)

	for range 80 {
		result, err := pipe.PublishSyncAll(1)
		require.NoError(t, err, "即时成功的 Pipe 响应处理器不应被短 deadline 误报超时")
		require.NotNil(t, result)
		assert.True(t, result.Success)
		assert.Equal(t, 1, result.SuccessCount)
	}
}

func TestShutdownFromResponseHandlerDoesNotDeadlock(t *testing.T) {
	bus := New()
	done := make(chan error, 1)
	require.NoError(t, bus.SubscribeWithResponse("rpc.die", func(string, any) (any, error) {
		done <- bus.Shutdown(context.Background())
		return "ok", nil
	}))

	go func() {
		_, _ = bus.PublishSyncAll("rpc.die", 1)
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("响应处理器内 Shutdown(Background) 因 inFlightResponses 自等待死锁")
	}
	assert.ErrorIs(t, bus.HealthCheck(), ErrEventBusClosed)
}

func TestResetSingletonUnblocksWhenHandlerCallsClose(t *testing.T) {
	ResetSingleton()
	defer ResetSingleton()

	started := make(chan struct{})
	block := make(chan struct{})
	require.NoError(t, Subscribe("singleton.reset", func(string, any) {
		close(started)
		<-block
		Close()
	}))
	require.NoError(t, Publish("singleton.reset", 1))
	<-started

	done := make(chan struct{})
	go func() {
		ResetSingleton()
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	close(block)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ResetSingleton 持锁 Close 与 handler 内 Close 自死锁")
	}
}

func TestPipeSubscribeDuringCloseDoesNotPanic(t *testing.T) {
	pipe := NewBufferedPipe[int](8)
	var panicked atomic.Bool
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			defer func() {
				if recover() != nil {
					panicked.Store(true)
				}
			}()
			for range 200 {
				_ = pipe.Subscribe(func(int) {})
			}
		})
	}
	wg.Go(func() {
		time.Sleep(time.Millisecond)
		pipe.Close()
	})
	wg.Wait()
	assert.False(t, panicked.Load(), "并发 Close+Subscribe 不应写空 map panic")
}

func TestPipePublishSyncAllSucceedsWhenHandlerCancelsContext(t *testing.T) {
	pipe := NewPipe[int]()
	defer pipe.Close()

	ctx, cancel := context.WithCancel(context.Background())
	_, err := pipe.SubscribeWithResponse(func(int) (any, error) {
		cancel()
		return "ok", nil
	})
	require.NoError(t, err)

	result, err := pipe.PublishSyncAllResultWithContext(ctx, 1)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Equal(t, 1, result.SuccessCount)
}

func TestPipePublishBatchFromHandlerDoesNotHang(t *testing.T) {
	pipe := NewPipe[int]()
	defer pipe.Close()

	var count atomic.Int32
	require.NoError(t, pipe.Subscribe(func(v int) {
		n := count.Add(1)
		if n == 1 {
			_, err := pipe.PublishBatch([]int{v + 1})
			require.NoError(t, err)
		}
	}))

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := pipe.PublishBatch([]int{1})
		require.NoError(t, err)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Pipe handler 内 PublishBatch 在无缓冲管道上挂起至超时")
	}
	require.Eventually(t, func() bool {
		return count.Load() == 2
	}, time.Second, 5*time.Millisecond)
}

func TestPipeCloseFromHandlerDoesNotDeadlock(t *testing.T) {
	pipe := NewBufferedPipe[int](8)
	closed := make(chan struct{})
	require.NoError(t, pipe.Subscribe(func(v int) {
		if v == 1 {
			pipe.Close()
			close(closed)
		}
	}))
	require.NoError(t, pipe.Publish(1))
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Pipe handler 内 Close 死锁")
	}
}
