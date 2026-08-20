package eventbus

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"time"
)

var (
	contextType            = reflect.TypeFor[context.Context]()
	errorInterface         = reflect.TypeFor[error]()
	errPublishAnySatisfied = errors.New("publish sync any satisfied")
)

// isBatchError 判断错误是否为 BatchError
func isBatchError(err error) bool {
	var be BatchError
	return errors.As(err, &be)
}

// newHandlerInfo 构建处理器信息，并校验函数签名
func newHandlerInfo(handler any, priority int, isResponse bool) (*HandlerInfo, error) {
	if handler == nil {
		return nil, ErrHandlerIsNotFunc
	}

	// 快速路径：检查是否为具体的ResponseHandler类型
	if isResponse {
		switch h := handler.(type) {
		case ResponseHandler:
			fn := reflect.ValueOf(h)
			id := fn.Pointer()
			return &HandlerInfo{
				fn:             fn,
				responseFn:     h,
				Priority:       priority,
				ID:             id,
				HandlerID:      "handler_" + strconv.FormatUint(uint64(id), 10),
				IsResponse:     true,
				expectsContext: false,
			}, nil
		case ResponseHandlerWithContext:
			fn := reflect.ValueOf(h)
			id := fn.Pointer()
			return &HandlerInfo{
				fn:             fn,
				responseCtxFn:  h,
				Priority:       priority,
				ID:             id,
				HandlerID:      "handler_" + strconv.FormatUint(uint64(id), 10),
				IsResponse:     true,
				expectsContext: true,
			}, nil
		case func(topic string, payload any) (any, error):
			fn := reflect.ValueOf(h)
			id := fn.Pointer()
			return &HandlerInfo{
				fn:             fn,
				responseFn:     h,
				Priority:       priority,
				ID:             id,
				HandlerID:      "handler_" + strconv.FormatUint(uint64(id), 10),
				IsResponse:     true,
				expectsContext: false,
			}, nil
		case func(ctx context.Context, topic string, payload any) (any, error):
			fn := reflect.ValueOf(h)
			id := fn.Pointer()
			return &HandlerInfo{
				fn:             fn,
				responseCtxFn:  h,
				Priority:       priority,
				ID:             id,
				HandlerID:      "handler_" + strconv.FormatUint(uint64(id), 10),
				IsResponse:     true,
				expectsContext: true,
			}, nil
		}
	}

	// 普通处理器快路径：常见签名可绕过反射调用
	if !isResponse {
		switch h := handler.(type) {
		case func(topic string, payload any):
			fn := reflect.ValueOf(h)
			id := fn.Pointer()
			return &HandlerInfo{
				fn:             fn,
				handlerFn:      h,
				Priority:       priority,
				ID:             id,
				HandlerID:      "handler_" + strconv.FormatUint(uint64(id), 10),
				IsResponse:     false,
				expectsContext: false,
			}, nil
		case func(ctx context.Context, topic string, payload any):
			fn := reflect.ValueOf(h)
			id := fn.Pointer()
			return &HandlerInfo{
				fn:             fn,
				handlerCtxFn:   h,
				Priority:       priority,
				ID:             id,
				HandlerID:      "handler_" + strconv.FormatUint(uint64(id), 10),
				IsResponse:     false,
				expectsContext: true,
			}, nil
		}
	}

	// 通用路径：使用反射验证
	fn := reflect.ValueOf(handler)
	if !fn.IsValid() || fn.Kind() != reflect.Func {
		return nil, ErrHandlerIsNotFunc
	}

	typ := fn.Type()
	paramIndex := 0
	expectsContext := false
	if typ.NumIn() > 0 && typ.In(0) == contextType {
		expectsContext = true
		paramIndex = 1
	}

	// 需要 topic 和 payload 两个参数
	if typ.NumIn() != paramIndex+2 {
		return nil, ErrHandlerParamNum
	}
	if typ.In(paramIndex).Kind() != reflect.String {
		return nil, ErrHandlerFirstParam
	}

	if isResponse {
		if typ.NumOut() != 2 {
			return nil, ErrResponseReturnNum
		}
		if !typ.Out(1).Implements(errorInterface) {
			return nil, ErrResponseReturnType
		}
	} else if typ.NumOut() != 0 {
		return nil, ErrHandlerReturnNum
	}

	id := fn.Pointer()
	return &HandlerInfo{
		fn:             fn,
		Priority:       priority,
		ID:             id,
		HandlerID:      "handler_" + strconv.FormatUint(uint64(id), 10),
		IsResponse:     isResponse,
		expectsContext: expectsContext,
	}, nil
}

// applySubscribeOptions 将订阅选项固化到处理器信息中。
//
// CustomID 会同步成为对外可见的 HandlerID，使响应式结果和 UnsubscribeByID 使用同一稳定标识。
func applySubscribeOptions(info *HandlerInfo, options subscribeOptions) {
	if info == nil {
		return
	}
	info.Priority = options.priority
	if options.customID == "" {
		return
	}
	info.CustomID = options.customID
	info.HandlerID = options.customID
}

// collectSubscribeOptions 合并订阅选项，nil option 会被忽略。
func collectSubscribeOptions(opts []SubscribeOption) subscribeOptions {
	var options subscribeOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	return options
}

// callHandler 调用普通处理器，优先走快路径，反射仅用于通用兜底。
func callHandler(info *HandlerInfo, ctx context.Context, topic string, payload any) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if info == nil {
		return false, nil
	}
	if info.filter != nil {
		filterTopic := topic
		if normalized, err := normalizeTopic(topic); err == nil {
			filterTopic = normalized
		}
		allowed, err := safeFilterInvoke(info.filter, filterTopic, payload)
		if err != nil {
			return false, err
		}
		if !allowed {
			return false, nil
		}
	}

	if info.handlerFn != nil {
		info.handlerFn(topic, payload)
		return true, nil
	}
	if info.handlerCtxFn != nil {
		info.handlerCtxFn(ctx, topic, payload)
		return true, nil
	}

	var args [3]reflect.Value
	n := 0
	if info.expectsContext {
		args[n] = reflect.ValueOf(ctx)
		n++
	}
	args[n] = reflect.ValueOf(topic)
	n++
	args[n] = reflectArg(payload, info.fn.Type().In(n))
	n++

	info.fn.Call(args[:n])
	return true, nil
}

// reflectArg 把 payload 转成可传给 reflect.Call 的 Value。
// 未加保护时 nil interface 的 ValueOf 是 Invalid，Call 会 panic。
func reflectArg(payload any, typ reflect.Type) reflect.Value {
	if payload == nil || typ == nil {
		if typ != nil {
			return reflect.Zero(typ)
		}
		return reflect.Zero(reflect.TypeFor[any]())
	}
	value := reflect.ValueOf(payload)
	if !value.IsValid() {
		return reflect.Zero(typ)
	}
	return value
}

// compareHandlerOrder 比较两个处理器的执行顺序：优先级高的先执行，同优先级按订阅顺序稳定排序。
func compareHandlerOrder(a, b *HandlerInfo) int {
	if a == nil || b == nil {
		switch {
		case a == nil && b == nil:
			return 0
		case a == nil:
			return 1
		default:
			return -1
		}
	}

	if a.Priority != b.Priority {
		return cmp.Compare(b.Priority, a.Priority)
	}

	if a.Sequence != b.Sequence {
		if a.Sequence < b.Sequence {
			return -1
		}
		return 1
	}

	if a.ID < b.ID {
		return -1
	}
	if a.ID > b.ID {
		return 1
	}
	return 0
}

// newPublishTimeoutError 统一构造超时错误，保留 ErrPublishTimeout 供 errors.Is 判断。
func newPublishTimeoutError(start time.Time) error {
	return fmt.Errorf("%w after %v", ErrPublishTimeout, time.Since(start))
}
