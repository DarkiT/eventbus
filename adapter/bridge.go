package adapter

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/darkit/eventbus"
)

// BridgeStats 是 Bridge 运行指标快照。
type BridgeStats struct {
	OutboundQueued     uint64
	OutboundPublished  uint64
	OutboundDropped    uint64
	InboundPublished   uint64
	InboundDropped     uint64
	DuplicateDropped   uint64
	EncodeErrors       uint64
	DecodeErrors       uint64
	TransportErrors    uint64
	LocalPublishErrors uint64
	QueueLength        int
}

type bridgeCounters struct {
	outboundQueued     atomic.Uint64
	outboundPublished  atomic.Uint64
	outboundDropped    atomic.Uint64
	inboundPublished   atomic.Uint64
	inboundDropped     atomic.Uint64
	duplicateDropped   atomic.Uint64
	encodeErrors       atomic.Uint64
	decodeErrors       atomic.Uint64
	transportErrors    atomic.Uint64
	localPublishErrors atomic.Uint64
}

// Bridge 将本地 EventBus 与远端 Transport 连接成跨节点事件转发器。
// Bridge 自身不提供 broker 实现，只负责编码、去重、防回环、生命周期和错误上报。
type Bridge struct {
	bus       *eventbus.EventBus
	transport Transport
	options   options

	mu            sync.Mutex
	started       bool
	closed        bool
	closedFlag    atomic.Bool
	outbound      chan Message
	stopCh        chan struct{}
	workerWG      sync.WaitGroup
	subscriptions []Subscription
	localHandler  func(context.Context, string, any)
	seen          *seenCache
	counters      bridgeCounters
}

// NewBridge 创建 Bridge；调用 Start 后才会真正订阅本地与远端事件。
func NewBridge(bus *eventbus.EventBus, transport Transport, opts ...Option) (*Bridge, error) {
	if bus == nil {
		return nil, ErrNilEventBus
	}
	if transport == nil {
		return nil, ErrNilTransport
	}
	options := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	if options.codec == nil {
		return nil, ErrNilCodec
	}
	if options.localPattern == "" {
		options.localPattern = defaultLocalPattern
	}
	if len(options.remotePatterns) == 0 {
		options.remotePatterns = []string{options.localPattern}
	}

	return &Bridge{
		bus:       bus,
		transport: transport,
		options:   options,
		outbound:  make(chan Message, options.outboundBuffer),
		stopCh:    make(chan struct{}),
		seen:      newSeenCache(options.dedupTTL, options.dedupMaxEntries),
	}, nil
}

// Start 启动 Bridge 的 transport 订阅、本地订阅和出站 worker。
func (b *Bridge) Start(ctx context.Context) error {
	if b == nil {
		return ErrBridgeClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrBridgeClosed
	}
	if b.started {
		return ErrBridgeStarted
	}
	if err := b.validatePatterns(); err != nil {
		return err
	}

	for i := 0; i < b.options.outboundWorkers; i++ {
		b.workerWG.Add(1)
		go b.publishWorker()
	}

	for _, pattern := range b.options.remotePatterns {
		sub, err := b.subscribeRemote(ctx, pattern)
		if err != nil {
			b.closeLocked()
			return err
		}
		b.subscriptions = append(b.subscriptions, sub)
	}

	b.localHandler = b.handleLocal
	if err := b.bus.SubscribeWithPriority(b.options.localPattern, b.localHandler, b.options.localPriority); err != nil {
		b.closeLocked()
		return err
	}

	b.started = true
	return nil
}

func (b *Bridge) subscribeRemote(ctx context.Context, pattern string) (Subscription, error) {
	if b.options.consumerGroup == "" {
		return b.transport.Subscribe(ctx, pattern, b.handleRemote)
	}
	if !b.transport.Capabilities().ConsumerGroup {
		return nil, ErrConsumerGroupUnsupported
	}
	grouped, ok := b.transport.(ConsumerGroupTransport)
	if !ok {
		return nil, ErrConsumerGroupUnsupported
	}
	return grouped.SubscribeGroup(ctx, pattern, b.options.consumerGroup, b.handleRemote)
}

// Close 停止 Bridge 并释放远端订阅；只有 WithOwnTransport(true) 时才关闭 Transport。
func (b *Bridge) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	err := b.closeLocked()
	b.mu.Unlock()
	// 在锁外等待出站 worker 退出：worker 可能正卡在慢 transport.Publish，
	// 若持锁等待会长时间阻塞其他拿锁者（Start / Close / Stats 等）。
	b.workerWG.Wait()
	return err
}

func (b *Bridge) closeLocked() error {
	if b.closed {
		return nil
	}
	b.closed = true
	b.closedFlag.Store(true)
	close(b.stopCh)

	var closeErr error
	if b.localHandler != nil {
		err := b.bus.Unsubscribe(b.options.localPattern, b.localHandler)
		if err != nil &&
			!errors.Is(err, eventbus.ErrNoSubscriber) &&
			!errors.Is(err, eventbus.ErrEventBusClosed) {
			closeErr = errors.Join(closeErr, err)
		}
	}
	for _, sub := range b.subscriptions {
		if sub == nil {
			continue
		}
		if err := sub.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	if b.options.ownTransport {
		if err := b.transport.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	// 不在此（持锁）等待 worker 退出，由调用方在释放 b.mu 后 workerWG.Wait()，
	// 避免持锁等待卡在慢 transport.Publish 的 worker、长时间阻塞其他拿锁者。
	return closeErr
}

// NodeID 返回 Bridge 当前节点标识。
func (b *Bridge) NodeID() string {
	if b == nil {
		return ""
	}
	return b.options.nodeID
}

// Stats 返回 Bridge 指标快照。
func (b *Bridge) Stats() BridgeStats {
	if b == nil {
		return BridgeStats{}
	}
	return BridgeStats{
		OutboundQueued:     b.counters.outboundQueued.Load(),
		OutboundPublished:  b.counters.outboundPublished.Load(),
		OutboundDropped:    b.counters.outboundDropped.Load(),
		InboundPublished:   b.counters.inboundPublished.Load(),
		InboundDropped:     b.counters.inboundDropped.Load(),
		DuplicateDropped:   b.counters.duplicateDropped.Load(),
		EncodeErrors:       b.counters.encodeErrors.Load(),
		DecodeErrors:       b.counters.decodeErrors.Load(),
		TransportErrors:    b.counters.transportErrors.Load(),
		LocalPublishErrors: b.counters.localPublishErrors.Load(),
		QueueLength:        len(b.outbound),
	}
}

func (b *Bridge) handleLocal(ctx context.Context, topic string, payload any) {
	if _, ok := MessageFromContext(ctx); ok {
		return
	}
	if b.isClosed() {
		return
	}
	data, headers, err := b.options.codec.Encode(ctx, topic, payload)
	if err != nil {
		b.counters.encodeErrors.Add(1)
		b.report(StageEncode, topic, "", err)
		return
	}
	msg := Message{
		ID:        NewMessageID(),
		Topic:     topic,
		Payload:   data,
		Headers:   mergeHeaders(b.options.headers, headers),
		Origin:    b.options.nodeID,
		Timestamp: time.Now().UTC(),
	}
	if b.options.keyFunc != nil {
		msg.Key = b.options.keyFunc(topic, payload)
	}
	b.enqueue(ctx, msg)
}

func (b *Bridge) enqueue(ctx context.Context, msg Message) {
	if ctx == nil {
		ctx = context.Background()
	}
	// 快路径：队列有空位时立即入队，避免高吞吐下每条消息都分配 timer。
	select {
	case b.outbound <- msg:
		b.counters.outboundQueued.Add(1)
		return
	default:
	}

	timer := time.NewTimer(b.options.enqueueTimeout)
	defer timer.Stop()
	select {
	case b.outbound <- msg:
		b.counters.outboundQueued.Add(1)
	case <-ctx.Done():
		b.counters.outboundDropped.Add(1)
		b.report(StageEnqueue, msg.Topic, msg.ID, ctx.Err())
	case <-b.stopCh:
		b.counters.outboundDropped.Add(1)
		b.report(StageEnqueue, msg.Topic, msg.ID, ErrBridgeClosed)
	case <-timer.C:
		b.counters.outboundDropped.Add(1)
		b.report(StageEnqueue, msg.Topic, msg.ID, ErrOutboundQueueFull)
	}
}

func (b *Bridge) publishWorker() {
	defer b.workerWG.Done()
	for {
		select {
		case msg := <-b.outbound:
			b.publishOutbound(msg)
		case <-b.stopCh:
			return
		}
	}
}

func (b *Bridge) publishOutbound(msg Message) {
	ctx, cancel := context.WithTimeout(context.Background(), b.options.publishTimeout)
	defer cancel()
	// 出站消息由 Bridge 自产、独占 Payload/Headers，就地补默认值即可，无需 EnsureDefaults 的深拷贝。
	msg.ensureDefaultsInPlace(b.options.nodeID)
	if err := b.transport.Publish(ctx, msg); err != nil {
		b.counters.transportErrors.Add(1)
		b.report(StageTransportPublish, msg.Topic, msg.ID, err)
		return
	}
	b.counters.outboundPublished.Add(1)
}

func (b *Bridge) handleRemote(ctx context.Context, msg Message) error {
	if b.isClosed() {
		b.counters.inboundDropped.Add(1)
		return nil
	}
	if msg.Origin == b.options.nodeID {
		b.counters.inboundDropped.Add(1)
		return nil
	}
	if b.seen != nil && b.seen.seen(msg.ID) {
		b.counters.duplicateDropped.Add(1)
		return nil
	}
	payload, err := b.options.codec.Decode(ctx, msg)
	if err != nil {
		// 撤销去重标记：decode 可能是暂时性失败（如依赖外部 schema registry），
		// 返回 err 让 transport 重投时，同一 ID 才能再次进入投递路径，
		// 否则会被 seen() 判重永久丢弃。
		if b.seen != nil {
			b.seen.forget(msg.ID)
		}
		b.counters.decodeErrors.Add(1)
		b.report(StageDecode, msg.Topic, msg.ID, err)
		return err
	}
	// 用 WithoutCancel 剥离 transport ctx 的取消信号，仅保留其 value（防回环依赖它）。
	// PublishWithContext 是异步投递：入队即返回，handler 稍后在 loop 协程执行前会检查
	// ctx.Err()。若沿用 transport ctx，broker 在 handleRemote 返回后 ack 并 cancel，
	// 会使本地 handler 全部被跳过——远端消息静默丢失却已计成功并向 transport ack。
	remoteCtx := markRemoteContext(context.WithoutCancel(ctx), msg)
	if err := b.bus.PublishWithContext(remoteCtx, msg.Topic, payload); err != nil {
		// 本地投递失败属暂时性故障（总线繁忙/排空/关闭）：撤销去重标记，
		// 使 transport 重投的同一消息能再次进入投递路径，避免消息被静默判重丢弃。
		if b.seen != nil {
			b.seen.forget(msg.ID)
		}
		b.counters.localPublishErrors.Add(1)
		b.report(StageLocalPublish, msg.Topic, msg.ID, err)
		return err
	}
	b.counters.inboundPublished.Add(1)
	return nil
}

func (b *Bridge) validatePatterns() error {
	caps := b.transport.Capabilities()
	if caps.Wildcard {
		for _, pattern := range b.options.remotePatterns {
			if strings.TrimSpace(pattern) == "" {
				return ErrInvalidPattern
			}
		}
		return nil
	}
	for _, pattern := range b.options.remotePatterns {
		if strings.TrimSpace(pattern) == "" {
			return ErrInvalidPattern
		}
		if isWildcardPattern(pattern) {
			return ErrWildcardUnsupported
		}
	}
	return nil
}

func (b *Bridge) isClosed() bool {
	return b.closedFlag.Load()
}

// report 将 Bridge 内部错误派发给用户配置的 ErrorHandler。
//
// 调用点均位于内部锁之外，因此这里同步调用 handler 并用 recover 隔离用户回调 panic。
// 生产环境下 handler 仍应快速返回，耗时日志/告警建议自行投递到有界队列，避免拖慢
// publish worker 或 transport 回调链路。
//
// 约束：禁止在 ErrorHandler 内调用 b.Close()——report 常在 publish worker 线程内触发，
// 而 Close 会等待该 worker 退出，于是形成 worker 等待自身退出的自死锁。
func (b *Bridge) report(stage ErrorStage, topic, messageID string, err error) {
	if err == nil || b == nil || b.options.errorHandler == nil {
		return
	}
	event := ErrorEvent{Stage: stage, Topic: topic, MessageID: messageID, Err: err}
	defer func() { _ = recover() }()
	b.options.errorHandler(event)
}

func mergeHeaders(static map[string]string, dynamic map[string]string) map[string]string {
	if len(static) == 0 && len(dynamic) == 0 {
		return nil
	}
	merged := make(map[string]string, len(static)+len(dynamic))
	maps.Copy(merged, static)
	maps.Copy(merged, dynamic)
	return merged
}

func isWildcardPattern(pattern string) bool {
	for _, part := range strings.FieldsFunc(pattern, func(r rune) bool { return r == '.' || r == '/' }) {
		switch part {
		case "#", "+", "*":
			return true
		}
	}
	return false
}
