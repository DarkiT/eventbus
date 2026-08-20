package eventbus

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"sync/atomic"
)

const maxSubscribeRetry = 16

func (e *EventBus) getOrCreateChannel(normalizedTopic string) *channel {
	for range maxSubscribeRetry {
		if existing, ok := e.channels.Load(normalizedTopic); ok {
			if existing.closed.Load() {
				e.channels.CompareAndDelete(normalizedTopic, existing)
				continue
			}
			return existing
		}

		candidate := newChannel(normalizedTopic, e.bufferSize, e)
		// Publish 通过 trie 匹配通配符。必须先让 pattern 对 Match 可见，再把
		// channel 放入 map，否则会出现「channel 已在、索引未插入」的漏投窗口。
		e.topicIndex.Insert(normalizedTopic)
		ch, loaded := e.channels.LoadOrStore(normalizedTopic, candidate)
		if loaded {
			candidate.close()
			if ch.closed.Load() {
				e.channels.CompareAndDelete(normalizedTopic, ch)
				continue
			}
			return ch
		}
		return candidate
	}

	return nil
}

func (e *EventBus) subscribeWithRetry(normalizedTopic string, subscribe func(*channel) error) error {
	for range maxSubscribeRetry {
		e.registryMu.Lock()
		if err := e.checkClosed(); err != nil {
			e.registryMu.Unlock()
			return err
		}

		ch := e.getOrCreateChannel(normalizedTopic)
		if ch == nil {
			e.registryMu.Unlock()
			return ErrChannelClosed
		}

		err := subscribe(ch)
		if err == nil {
			e.registryMu.Unlock()
			return nil
		}

		if ch.totalHandlerCount() == 0 {
			e.tryRemoveEmptyChannelLocked(normalizedTopic, ch)
		}

		if errors.Is(err, ErrChannelClosed) {
			e.channels.CompareAndDelete(normalizedTopic, ch)
			e.topicIndex.Remove(normalizedTopic)
			e.registryMu.Unlock()
			continue
		}

		e.registryMu.Unlock()
		return err
	}

	return ErrChannelClosed
}

// Subscribe 订阅主题
func (e *EventBus) Subscribe(topic string, handler any) error {
	return e.SubscribeWithPriority(topic, handler, 0)
}

// SubscribeOnce 一次性订阅，处理器仅执行一次后自动退订
func (e *EventBus) SubscribeOnce(topic string, handler any) error {
	return e.SubscribeOnceWithPriority(topic, handler, 0)
}

// SubscribeOnceWithPriority 带优先级的一次性订阅
// 使用 atomic.Bool 确保并发场景下只执行一次，并在首次执行后自动退订。
//
// 退订身份与传入的 handler 对齐：Unsubscribe(topic, handler) 可在触发前取消。
// 每次订阅使用独立内部 ID，同一代码位置的多个闭包不会在首次触发后互相删除。
func (e *EventBus) SubscribeOnceWithPriority(topic string, handler any, priority int) error {
	if err := e.checkClosed(); err != nil {
		return err
	}

	if err := validateTopic(topic); err != nil {
		return err
	}

	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return err
	}

	// 先复用签名校验，确认是否需要 context 参数
	info, err := newHandlerInfo(handler, priority, false)
	if err != nil {
		return err
	}

	var done atomic.Bool
	onceID := "once_" + strconv.FormatUint(e.nextSequence(), 10)
	originalID := info.ID

	callOriginal := func(ctx context.Context, t string, payload any) {
		if info.handlerCtxFn != nil {
			info.handlerCtxFn(ctx, t, payload)
			return
		}
		if info.handlerFn != nil {
			info.handlerFn(t, payload)
			return
		}
		if info.expectsContext {
			info.fn.Call([]reflect.Value{reflect.ValueOf(ctx), reflect.ValueOf(t), reflectArg(payload, info.fn.Type().In(2))})
			return
		}
		info.fn.Call([]reflect.Value{reflect.ValueOf(t), reflectArg(payload, info.fn.Type().In(1))})
	}

	if info.expectsContext {
		wrapped := func(ctx context.Context, t string, payload any) {
			if !done.CompareAndSwap(false, true) {
				return
			}
			defer func() { _ = e.UnsubscribeByID(topic, onceID) }()
			callOriginal(ctx, t, payload)
		}
		return e.subscribeOnceHandler(normalizedTopic, handler, wrapped, priority, onceID, originalID)
	}

	wrapped := func(t string, payload any) {
		if !done.CompareAndSwap(false, true) {
			return
		}
		defer func() { _ = e.UnsubscribeByID(topic, onceID) }()
		callOriginal(context.Background(), t, payload)
	}
	return e.subscribeOnceHandler(normalizedTopic, handler, wrapped, priority, onceID, originalID)
}

func (e *EventBus) subscribeOnceHandler(normalizedTopic string, original, wrapped any, priority int, onceID string, originalID uintptr) error {
	wrappedInfo, err := newHandlerInfo(wrapped, priority, false)
	if err != nil {
		return err
	}
	wrappedInfo.ID = uintptr(e.nextSequence())
	wrappedInfo.CustomID = onceID
	wrappedInfo.HandlerID = onceID
	if originalID != 0 {
		wrappedInfo.extraIDs = []uintptr{originalID}
	}

	return e.subscribeWithRetry(normalizedTopic, func(ch *channel) error {
		return ch.subscribeHandlerInfo(wrappedInfo, original)
	})
}

// SubscribeHandle 订阅主题并返回退订函数。
//
// 适合闭包处理器：不必保留函数值或自拟 WithHandlerID，调用返回的 UnsubscribeFunc 即可精确退订。
// 可与 WithPriority / WithHandlerID 组合；未指定 ID 时自动分配稳定标识。
func (e *EventBus) SubscribeHandle(topic string, handler any, opts ...SubscribeOption) (UnsubscribeFunc, error) {
	if err := e.checkClosed(); err != nil {
		return nil, err
	}
	if err := validateTopic(topic); err != nil {
		return nil, err
	}

	options := collectSubscribeOptions(opts)
	id := options.customID
	if id == "" {
		id = "sub_" + strconv.FormatUint(e.nextSequence(), 10)
	}

	if err := e.SubscribeWithOptions(topic, handler, WithHandlerID(id), WithPriority(options.priority)); err != nil {
		return nil, err
	}

	var once atomic.Bool
	var unsubErr error
	return func() error {
		if once.CompareAndSwap(false, true) {
			unsubErr = e.UnsubscribeByID(topic, id)
		}
		return unsubErr
	}, nil
}

// SubscribeWithPriority 带优先级订阅
func (e *EventBus) SubscribeWithPriority(topic string, handler any, priority int) error {
	if err := e.checkClosed(); err != nil {
		return err
	}

	if err := validateTopic(topic); err != nil {
		return err
	}

	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return err
	}

	return e.subscribeWithRetry(normalizedTopic, func(ch *channel) error {
		return ch.subscribeWithPriority(handler, priority)
	})
}

// SubscribeWithOptions 使用 functional options 订阅主题。
//
// 适合需要稳定处理器 ID 的场景：闭包 handler 难以保留函数值时，可通过
// WithHandlerID 配合 UnsubscribeByID 优雅退订；WithPriority 可同时指定优先级。
func (e *EventBus) SubscribeWithOptions(topic string, handler any, opts ...SubscribeOption) error {
	if err := e.checkClosed(); err != nil {
		return err
	}
	if err := validateTopic(topic); err != nil {
		return err
	}

	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return err
	}

	options := collectSubscribeOptions(opts)
	info, err := newHandlerInfo(handler, options.priority, false)
	if err != nil {
		return err
	}
	applySubscribeOptions(info, options)

	return e.subscribeWithRetry(normalizedTopic, func(ch *channel) error {
		return ch.subscribeHandlerInfo(info, handler)
	})
}

// SubscribeWithFilter 订阅带过滤器的处理器
// 过滤器在处理器执行前调用，返回 false 则跳过该处理器
func (e *EventBus) SubscribeWithFilter(topic string, handler any, filter EventFilter) error {
	return e.SubscribeWithFilterAndPriority(topic, handler, filter, 0)
}

// SubscribeWithFilterAndPriority 订阅带过滤器和优先级的处理器
func (e *EventBus) SubscribeWithFilterAndPriority(topic string, handler any, filter EventFilter, priority int) error {
	if err := e.checkClosed(); err != nil {
		return err
	}
	if handler == nil {
		return ErrHandlerIsNotFunc
	}
	if err := validateTopic(topic); err != nil {
		return err
	}

	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return err
	}

	info, err := newHandlerInfo(handler, priority, false)
	if err != nil {
		return err
	}
	info.filter = filter

	return e.subscribeWithRetry(normalizedTopic, func(ch *channel) error {
		return ch.subscribeHandlerInfo(info, handler)
	})
}

// SubscribeWithResponse 订阅支持返回值的处理器（默认优先级0）
func (e *EventBus) SubscribeWithResponse(topic string, handler ResponseHandler) error {
	return e.SubscribeWithResponseAndPriority(topic, handler, 0)
}

// SubscribeWithResponseAndPriority 带优先级的响应订阅
func (e *EventBus) SubscribeWithResponseAndPriority(topic string, handler ResponseHandler, priority int) error {
	if err := e.checkClosed(); err != nil {
		return err
	}

	if handler == nil {
		return ErrHandlerIsNotFunc
	}

	if err := validateTopic(topic); err != nil {
		return err
	}

	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return err
	}

	return e.subscribeWithRetry(normalizedTopic, func(ch *channel) error {
		return ch.subscribeWithResponse(handler, priority)
	})
}

// SubscribeWithResponseContext 订阅支持context的响应处理器（默认优先级0）
func (e *EventBus) SubscribeWithResponseContext(topic string, handler ResponseHandlerWithContext) error {
	return e.SubscribeWithResponseContextAndPriority(topic, handler, 0)
}

// SubscribeWithResponseContextAndPriority 带优先级的context响应订阅
func (e *EventBus) SubscribeWithResponseContextAndPriority(topic string, handler ResponseHandlerWithContext, priority int) error {
	if err := e.checkClosed(); err != nil {
		return err
	}

	if handler == nil {
		return ErrHandlerIsNotFunc
	}

	if err := validateTopic(topic); err != nil {
		return err
	}

	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return err
	}

	return e.subscribeWithRetry(normalizedTopic, func(ch *channel) error {
		return ch.subscribeWithResponse(handler, priority)
	})
}

// SubscribeReliable 订阅可靠处理器：处理失败（返回 error 或 panic）时按配置自动重试，
// 所有尝试均失败或遇到不可重试错误后触发死信回调（若配置）。
//
// 零配置即采用安全默认：3 次尝试、指数 jitter 退避（100ms 起、封顶 1s）、对所有错误重试。
// 通过 RetryOption 自定义：WithMaxAttempts、WithBackoff、WithRetryIf、WithDeadLetter。
//
// 重试为同步语义——在某条消息重试期间，同 topic 后续消息会排队等待，请据此控制
// handler 耗时与退避时长。异步投递路径下重试使用 channel 生命周期 ctx：Close 时中断、
// drain 时不中断（尽力让已入队消息完成）；同步投递路径下使用调用方 ctx。
func (e *EventBus) SubscribeReliable(topic string, handler ReliableHandler, opts ...RetryOption) error {
	if err := e.checkClosed(); err != nil {
		return err
	}
	if handler == nil {
		return ErrHandlerIsNotFunc
	}
	if err := validateTopic(topic); err != nil {
		return err
	}

	normalizedTopic, err := normalizeTopic(topic)
	if err != nil {
		return err
	}

	fn := reflect.ValueOf(handler)
	info := &HandlerInfo{
		fn:          fn,
		reliableFn:  handler,
		ID:          fn.Pointer(),
		HandlerID:   "handler_" + strconv.FormatUint(uint64(fn.Pointer()), 10),
		retryConfig: applyRetryOptions(opts),
	}

	return e.subscribeWithRetry(normalizedTopic, func(ch *channel) error {
		return ch.subscribeHandlerInfo(info, handler)
	})
}
