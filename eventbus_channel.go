package eventbus

import (
	"context"
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// channel 优化后的通道实现
type channel struct {
	sync.RWMutex
	topic            string
	channel          chan any
	handlers         atomic.Pointer[[]*HandlerInfo] // COW 快照：读无锁，写时持锁复制后原子替换，支持优先级排序
	closed           atomic.Bool                    // 使用原子操作
	stopCh           chan struct{}
	eventBus         *EventBus
	handlerMap       map[uintptr]*HandlerInfo       // 快速查找/删除（写路径，锁保护）
	customIDMap      map[string]*HandlerInfo        // 调用方自定义处理器 ID 映射（写路径，锁保护）
	responseHandlers atomic.Pointer[[]*HandlerInfo] // COW 快照：响应处理器列表
	responseMap      map[uintptr]*HandlerInfo       // 响应处理器映射（写路径，锁保护）
	bufferSize       int
	ctx              context.Context
	cancel           context.CancelFunc
	loopWG           sync.WaitGroup
	pendingMessages  atomic.Int64 // 已成功进入异步投递路径、尚未完成处理的消息数
	activeDeliveries atomic.Int64 // 正在执行 transfer 的消息数，供 Shutdown 判断同步投递是否完成
	loopID           atomic.Uint64
	nested           []messageEnvelope // 同 loop 协程重入发布，锁保护
}

// newChannel 创建优化后的通道
func newChannel(topic string, bufferSize int, bus *EventBus) *channel {
	var ch chan any
	if bufferSize <= 0 {
		ch = make(chan any)
	} else {
		ch = make(chan any, bufferSize)
	}

	ctx, cancel := context.WithCancel(context.Background())

	c := &channel{
		topic:       topic,
		channel:     ch,
		handlerMap:  make(map[uintptr]*HandlerInfo),
		customIDMap: make(map[string]*HandlerInfo),
		responseMap: make(map[uintptr]*HandlerInfo),
		stopCh:      make(chan struct{}),
		eventBus:    bus,
		bufferSize:  bufferSize,
		ctx:         ctx,
		cancel:      cancel,
	}
	// handlers / responseHandlers 为 atomic.Pointer，零值即空快照，无需显式初始化。

	c.loopWG.Add(1)
	go c.loop()
	return c
}

// loadHandlers 无锁读取普通处理器切片的不可变快照（nil 视为空）。
func (c *channel) loadHandlers() []*HandlerInfo {
	if p := c.handlers.Load(); p != nil {
		return *p
	}
	return nil
}

// storeHandlers 原子替换普通处理器切片快照，调用方须持写锁以串行化写并保证 COW 语义。
func (c *channel) storeHandlers(h []*HandlerInfo) {
	c.handlers.Store(&h)
}

// loadResponseHandlers 无锁读取响应处理器切片的不可变快照（nil 视为空）。
func (c *channel) loadResponseHandlers() []*HandlerInfo {
	if p := c.responseHandlers.Load(); p != nil {
		return *p
	}
	return nil
}

// storeResponseHandlers 原子替换响应处理器切片快照，调用方须持写锁以串行化写并保证 COW 语义。
func (c *channel) storeResponseHandlers(h []*HandlerInfo) {
	c.responseHandlers.Store(&h)
}

// loop 优化的消息处理循环
func (c *channel) loop() {
	defer c.loopWG.Done()
	c.loopID.Store(goroutineID())

	for {
		select {
		case message, ok := <-c.channel:
			if !ok {
				return
			}
			c.handleQueued(message)
		case <-c.ctx.Done():
			return
		case <-c.stopCh:
			// 空通道回收：排空已入队消息，避免 pendingMessages 泄漏。
			// Close() 走 ctx.Done()，按文档立即丢弃剩余队列。
			c.drainQueuedMessages()
			c.drainNested()
			c.cancel()
			return
		}
	}
}

func (c *channel) handleQueued(message any) {
	defer c.pendingMessages.Add(-1)
	defer func() {
		if r := recover(); r != nil {
			c.eventBus.traceError(c.topic, fmt.Errorf("panic in handler: %v\nstack: %s", r, debug.Stack()))
		}
	}()
	if msg, ok := message.(messageEnvelope); ok {
		c.transfer(msg.ctx, msg.topic, msg.payload)
	} else {
		c.transfer(context.Background(), c.topic, message)
	}
	c.drainNested()
}

// transfer 优化的消息传递，支持优先级
func (c *channel) transfer(ctx context.Context, topic string, payload any) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.activeDeliveries.Add(1)
	defer c.activeDeliveries.Add(-1)

	handlers := c.loadHandlers() // 无锁读取不可变快照；遍历期间的订阅/退订会 COW 到新切片，不影响本快照

	startTime := time.Now()
	executed := 0
	success := true

	defer func() {
		latency := time.Since(startTime)
		if latency > slowConsumerThreshold {
			c.eventBus.traceSlowConsumer(topic, latency)
		}
		c.eventBus.traceComplete(topic, CompleteMetadata{
			StartTime:      startTime,
			EndTime:        startTime.Add(latency),
			ProcessingTime: latency,
			HandlerCount:   executed,
			Success:        success,
		})
	}()

	// 已入队消息必须投给当前快照中的处理器。调用方取消只通过 handler 收到的 ctx
	// 自行协作，避免 Publish/PublishWithContext 返回 nil 后整条消息被静默跳过。
	for _, handlerInfo := range handlers {
		func(info *HandlerInfo) {
			if !info.fn.IsValid() {
				return
			}
			executed++
			defer func() {
				if r := recover(); r != nil {
					success = false
					c.eventBus.traceError(topic, fmt.Errorf("handler panic: %v\nstack: %s", r, debug.Stack()))
				}
			}()
			var err error
			if info.reliableFn != nil {
				// 异步路径下用 channel 生命周期 ctx，避免发布者短生命周期 ctx 短路重试；
				// Close 时取消以终止重试，drain（Shutdown）时不取消以尽力完成已入队消息。
				err = callReliableWithRetry(info, c.ctx, topic, payload, c.eventBus.traceError)
			} else {
				_, err = callHandler(info, ctx, topic, payload)
			}
			if err != nil {
				success = false
				c.eventBus.traceError(topic, err)
			}
		}(handlerInfo)
	}
}

// handlerCount 返回普通处理器数量（无锁读取 COW 快照）。
func (c *channel) handlerCount() int {
	return len(c.loadHandlers())
}

// isIdle 返回通道是否既无待消费队列、也无正在执行的消息。
func (c *channel) isIdle() bool {
	if c == nil || c.closed.Load() {
		return true
	}
	return c.pendingMessages.Load() == 0 && c.activeDeliveries.Load() == 0
}

func (c *channel) abandonQueued() {
	for {
		select {
		case <-c.channel:
			c.pendingMessages.Add(-1)
		default:
			c.Lock()
			n := len(c.nested)
			c.nested = nil
			c.Unlock()
			if n > 0 {
				c.pendingMessages.Add(-int64(n))
			}
			c.pendingMessages.Store(0)
			return
		}
	}
}

// totalHandlerCount 返回普通处理器与响应处理器总数（无锁读取 COW 快照）。
func (c *channel) totalHandlerCount() int {
	return len(c.loadHandlers()) + len(c.loadResponseHandlers())
}

func (c *channel) subscribeHandlerInfo(handlerInfo *HandlerInfo, originalHandler any) error {
	if c.closed.Load() {
		return ErrChannelClosed
	}
	if handlerInfo == nil {
		return ErrHandlerIsNotFunc
	}

	c.Lock()
	defer c.Unlock()
	if c.closed.Load() {
		return ErrChannelClosed
	}
	if handlerInfo.CustomID != "" {
		if _, exists := c.customIDMap[handlerInfo.CustomID]; exists {
			return ErrDuplicateHandler
		}
	}

	if handlerInfo.IsResponse {
		handlerInfo.Sequence = c.eventBus.nextSequence()
		c.responseMap[handlerInfo.ID] = handlerInfo
		old := c.loadResponseHandlers()
		idx := sort.Search(len(old), func(i int) bool {
			return old[i].Priority < handlerInfo.Priority
		})
		// 在旧快照的副本上插入，避免修改仍被读者持有的切片（COW）
		c.storeResponseHandlers(slices.Insert(slices.Clone(old), idx, handlerInfo))
	} else {
		handlerInfo.Sequence = c.eventBus.nextSequence()
		c.handlerMap[handlerInfo.ID] = handlerInfo
		old := c.loadHandlers()
		idx := sort.Search(len(old), func(i int) bool {
			return old[i].Priority < handlerInfo.Priority
		})
		c.storeHandlers(slices.Insert(slices.Clone(old), idx, handlerInfo))
	}
	if handlerInfo.CustomID != "" {
		c.customIDMap[handlerInfo.CustomID] = handlerInfo
	}
	c.indexHandlerLookups(handlerInfo)

	c.eventBus.traceSubscribe(c.topic, originalHandler)
	return nil
}

func (c *channel) indexHandlerLookups(info *HandlerInfo) {
	if info == nil {
		return
	}
	for _, extraID := range info.extraIDs {
		if extraID == 0 || extraID == info.ID {
			continue
		}
		if info.IsResponse {
			c.responseMap[extraID] = info
			continue
		}
		c.handlerMap[extraID] = info
	}
}

func (c *channel) removeHandlerLocked(info *HandlerInfo) {
	if info == nil {
		return
	}
	if info.IsResponse {
		if c.responseMap[info.ID] == info {
			delete(c.responseMap, info.ID)
		}
		for _, extraID := range info.extraIDs {
			if c.responseMap[extraID] == info {
				delete(c.responseMap, extraID)
			}
		}
		c.storeResponseHandlers(slices.DeleteFunc(slices.Clone(c.loadResponseHandlers()), func(h *HandlerInfo) bool {
			return h == info
		}))
	} else {
		if c.handlerMap[info.ID] == info {
			delete(c.handlerMap, info.ID)
		}
		for _, extraID := range info.extraIDs {
			if c.handlerMap[extraID] == info {
				delete(c.handlerMap, extraID)
			}
		}
		c.storeHandlers(slices.DeleteFunc(slices.Clone(c.loadHandlers()), func(h *HandlerInfo) bool {
			return h == info
		}))
	}
	if info.CustomID != "" && c.customIDMap[info.CustomID] == info {
		delete(c.customIDMap, info.CustomID)
	}
}

func (c *channel) drainQueuedMessages() {
	for {
		select {
		case message, ok := <-c.channel:
			if !ok {
				return
			}
			func() {
				defer c.pendingMessages.Add(-1)
				if msg, ok := message.(messageEnvelope); ok {
					c.transfer(msg.ctx, msg.topic, msg.payload)
				} else {
					c.transfer(context.Background(), c.topic, message)
				}
			}()
		default:
			c.drainNested()
			return
		}
	}
}

func (c *channel) tryEnqueueNested(message messageEnvelope) bool {
	if id := c.loopID.Load(); id == 0 || id != goroutineID() {
		return false
	}
	c.Lock()
	defer c.Unlock()
	if c.closed.Load() {
		return false
	}
	c.nested = append(c.nested, message)
	return true
}

func (c *channel) drainNested() {
	for {
		c.Lock()
		if len(c.nested) == 0 {
			c.Unlock()
			return
		}
		msg := c.nested[0]
		c.nested = c.nested[1:]
		c.Unlock()
		func() {
			defer c.pendingMessages.Add(-1)
			defer func() {
				if r := recover(); r != nil {
					c.eventBus.traceError(c.topic, fmt.Errorf("panic in handler: %v\nstack: %s", r, debug.Stack()))
				}
			}()
			c.transfer(msg.ctx, msg.topic, msg.payload)
		}()
	}
}

// subscribe 添加处理器
func (c *channel) subscribe(handler any) error {
	return c.subscribeWithPriority(handler, 0)
}

// subscribeWithPriority 添加带优先级的处理器
func (c *channel) subscribeWithPriority(handler any, priority int) error {
	handlerInfo, err := newHandlerInfo(handler, priority, false)
	if err != nil {
		return err
	}
	return c.subscribeHandlerInfo(handlerInfo, handler)
}

// subscribeWithResponse 添加响应处理器
func (c *channel) subscribeWithResponse(handler any, priority int) error {
	handlerInfo, err := newHandlerInfo(handler, priority, true)
	if err != nil {
		return err
	}
	return c.subscribeHandlerInfo(handlerInfo, handler)
}

// publishAsync 真正的异步发布
func (c *channel) publishAsync(ctx context.Context, topic string, payload any) error {
	if c.closed.Load() {
		return ErrChannelClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 检查队列是否满
	if c.bufferSize > 0 && len(c.channel) >= c.bufferSize {
		c.eventBus.traceQueueFull(c.topic, len(c.channel))
	}

	// 包装消息以包含实际主题和上下文
	message := messageEnvelope{
		ctx:     ctx,
		topic:   topic,
		payload: payload,
	}
	sent := false
	c.pendingMessages.Add(1)
	defer func() {
		if !sent {
			c.pendingMessages.Add(-1)
		}
	}()

	// 对于无缓冲通道，使用阻塞等待并配合超时
	if c.bufferSize <= 0 {
		// 快速路径：接收方已就绪时立即发送，避免每次都分配 timer
		select {
		case c.channel <- message:
			sent = true
			return nil
		default:
		}
		if c.tryEnqueueNested(message) {
			sent = true
			return nil
		}

		timer := time.NewTimer(c.eventBus.getTimeout())
		defer timer.Stop()
		select {
		case c.channel <- message:
			sent = true
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-c.stopCh:
			return ErrChannelClosed
		case <-timer.C:
			return ErrPublishTimeout
		}
	}

	// 对于有缓冲通道，先尝试一次快速写入；若队列已满则阻塞等待直至释放或超时
	select {
	case c.channel <- message:
		sent = true
		return nil
	default:
	}
	if c.tryEnqueueNested(message) {
		sent = true
		return nil
	}

	timer := time.NewTimer(c.eventBus.getTimeout())
	defer timer.Stop()

	select {
	case c.channel <- message:
		sent = true
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stopCh:
		return ErrChannelClosed
	case <-timer.C:
		return ErrPublishTimeout
	}
}

// publishBatchAsync 批量异步发布，减少重复的通道检测与定时器创建
func (c *channel) publishBatchAsync(envelopes []messageEnvelope) error {
	if c.closed.Load() {
		return ErrChannelClosed
	}
	if len(envelopes) == 0 {
		return nil
	}

	timeout := c.eventBus.getTimeout()

	// 缓冲通道路径
	if c.bufferSize > 0 {
		// 若初始队列已满，先记录一次告警
		if len(c.channel) >= c.bufferSize {
			c.eventBus.traceQueueFull(c.topic, len(c.channel))
		}

		for _, env := range envelopes {
			sent := false
			c.pendingMessages.Add(1)
			// 快速路径，尽量无阻塞写入
			select {
			case c.channel <- env:
				sent = true
				continue
			default:
			}
			if c.tryEnqueueNested(env) {
				continue
			}

			// 阻塞等待或超时/取消
			timer := time.NewTimer(timeout)
			select {
			case c.channel <- env:
				sent = true
			case <-env.ctx.Done():
				timer.Stop()
				if !sent {
					c.pendingMessages.Add(-1)
				}
				return env.ctx.Err()
			case <-c.stopCh:
				timer.Stop()
				if !sent {
					c.pendingMessages.Add(-1)
				}
				return ErrChannelClosed
			case <-timer.C:
				if !sent {
					c.pendingMessages.Add(-1)
				}
				return ErrPublishTimeout
			}
			timer.Stop()
		}
		return nil
	}

	// 无缓冲通道路径
	for _, env := range envelopes {
		sent := false
		c.pendingMessages.Add(1)
		// 快速路径：接收方已就绪时立即发送，避免分配 timer
		select {
		case c.channel <- env:
			sent = true
			continue
		default:
		}
		if c.tryEnqueueNested(env) {
			continue
		}

		timer := time.NewTimer(timeout)
		select {
		case c.channel <- env:
			sent = true
		case <-env.ctx.Done():
			timer.Stop()
			if !sent {
				c.pendingMessages.Add(-1)
			}
			return env.ctx.Err()
		case <-c.stopCh:
			timer.Stop()
			if !sent {
				c.pendingMessages.Add(-1)
			}
			return ErrChannelClosed
		case <-timer.C:
			if !sent {
				c.pendingMessages.Add(-1)
			}
			return ErrPublishTimeout
		}
		timer.Stop()
	}
	return nil
}

// publishSync 同步发布
func (c *channel) publishSync(ctx context.Context, topic string, payload any) error {
	if c.closed.Load() {
		return ErrChannelClosed
	}

	c.transfer(ctx, topic, payload)
	return nil
}

// unsubscribe 移除处理器
func (c *channel) unsubscribe(handler any) error {
	if c.closed.Load() {
		return ErrChannelClosed
	}

	fn := reflect.ValueOf(handler)
	if !fn.IsValid() || fn.Kind() != reflect.Func {
		return ErrHandlerIsNotFunc
	}
	handlerID := fn.Pointer()

	c.Lock()
	defer c.Unlock()

	var toRemove []*HandlerInfo
	for _, info := range c.loadHandlers() {
		if handlerMatches(info, handlerID) {
			toRemove = append(toRemove, info)
		}
	}
	for _, info := range c.loadResponseHandlers() {
		if handlerMatches(info, handlerID) {
			toRemove = append(toRemove, info)
		}
	}
	if len(toRemove) == 0 {
		return ErrNoSubscriber
	}
	for _, info := range toRemove {
		c.removeHandlerLocked(info)
	}
	return nil
}

func handlerMatches(info *HandlerInfo, handlerID uintptr) bool {
	if info == nil {
		return false
	}
	if info.ID == handlerID {
		return true
	}
	return slices.Contains(info.extraIDs, handlerID)
}

// unsubscribeByID 通过调用方提供的稳定处理器 ID 移除处理器。
func (c *channel) unsubscribeByID(customID string) error {
	if c.closed.Load() {
		return ErrChannelClosed
	}
	if customID == "" {
		return ErrInvalidHandlerID
	}

	c.Lock()
	defer c.Unlock()

	info, exists := c.customIDMap[customID]
	if !exists {
		return ErrNoSubscriber
	}
	c.removeHandlerLocked(info)
	return nil
}

// close 关闭通道
func (c *channel) close() {
	if !c.closed.CompareAndSwap(false, true) {
		return
	}

	c.cancel()      // 取消context
	close(c.stopCh) // 关闭停止信号
	// handler 内调用 Close/Shutdown 时当前协程就是 loop，Wait 会自等待死锁。
	// 响应处理器内 Shutdown 时，调用 PublishSyncAll 的 topic loop 正阻塞在本次 RPC 上，
	// 同样不能 Wait，否则形成 loop → RPC → Close → Wait(loop) 环。
	loopID := c.loopID.Load()
	skipWait := loopID == goroutineID()
	if !skipWait && c.eventBus != nil && c.eventBus.isInFlightResponseWorker() {
		if _, blocked := c.eventBus.blockedPublishLoops.Load(loopID); blocked {
			skipWait = true
		}
	}
	if !skipWait {
		c.loopWG.Wait()
		c.abandonQueued()
	}

	// 保留底层通道，避免并发写协程发生 send on closed channel 的崩溃

	c.Lock()
	c.storeHandlers(nil)
	c.handlerMap = nil
	c.customIDMap = nil
	c.storeResponseHandlers(nil)
	c.responseMap = nil
	c.Unlock()
}

// closeIfEmpty 仅在通道仍为空时关闭，避免并发订阅被空通道回收误杀。
func (c *channel) closeIfEmpty() bool {
	if c == nil {
		return false
	}

	c.Lock()
	if len(c.loadHandlers())+len(c.loadResponseHandlers()) != 0 {
		c.Unlock()
		return false
	}
	if !c.closed.CompareAndSwap(false, true) {
		c.Unlock()
		return true
	}
	c.Unlock()

	// 只关闭 stopCh，不 cancel ctx。ctx.Done() 是 Close() 的「立即丢弃剩余队列」信号；
	// 回收路径必须让 loop 走 stopCh 并排空已入队消息，否则 pendingMessages 会泄漏。
	close(c.stopCh)
	// 不在空通道回收路径等待 loop 退出：SubscribeOnce 等处理器可能在 channel
	// loop goroutine 内触发退订，若此处等待会形成自等待死锁。底层消息 channel
	// 不会被关闭，loop 会在当前 transfer 返回后观察到 stopCh 并自行退出。

	c.Lock()
	c.storeHandlers(nil)
	c.handlerMap = nil
	c.customIDMap = nil
	c.storeResponseHandlers(nil)
	c.responseMap = nil
	c.Unlock()
	return true
}
