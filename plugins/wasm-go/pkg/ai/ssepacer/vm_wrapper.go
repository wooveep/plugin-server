package ssepacer

import (
	"errors"
	"reflect"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
)

const (
	ctxKeyContextID               = "__ssepacer_context_id"
	ctxKeyStreamingResponseAction = "__ssepacer_streaming_response_action"
)

// SetCtx registers a wrapper VM context decorated so that each HTTP stream's
// Envoy contextID is captured on wrapper.HttpContext and streaming response
// body callbacks can return custom flow-control actions without modifying the
// shared pkg/wrapper package.
func SetCtx[PluginConfig any](pluginName string, options ...wrapper.CtxOption[PluginConfig]) {
	proxywasm.SetVMContext(&wrappedCommonVMContext[PluginConfig]{
		VMContext: wrapper.NewCommonVmCtx(pluginName, options...),
	})
}

type wrappedCommonVMContext[PluginConfig any] struct {
	types.VMContext
}

func (w *wrappedCommonVMContext[PluginConfig]) NewPluginContext(contextID uint32) types.PluginContext {
	return &wrappedCommonPluginContext[PluginConfig]{
		PluginContext: w.VMContext.NewPluginContext(contextID),
	}
}

type wrappedCommonPluginContext[PluginConfig any] struct {
	types.PluginContext
}

func (w *wrappedCommonPluginContext[PluginConfig]) NewHttpContext(contextID uint32) types.HttpContext {
	raw := w.PluginContext.NewHttpContext(contextID)
	if commonCtx, ok := raw.(*wrapper.CommonHttpCtx[PluginConfig]); ok {
		commonCtx.SetContext(ctxKeyContextID, contextID)
		return &wrappedCommonHttpContext[PluginConfig]{CommonHttpCtx: commonCtx}
	}
	if httpCtx, ok := raw.(wrapper.HttpContext); ok {
		httpCtx.SetContext(ctxKeyContextID, contextID)
		return &wrappedHttpContext{
			HttpContext: raw,
			httpCtx:     httpCtx,
		}
	}
	return raw
}

type wrappedCommonHttpContext[PluginConfig any] struct {
	*wrapper.CommonHttpCtx[PluginConfig]
}

func (w *wrappedCommonHttpContext[PluginConfig]) OnHttpResponseBody(bodySize int, endOfStream bool) types.Action {
	action := w.CommonHttpCtx.OnHttpResponseBody(bodySize, endOfStream)
	if override, ok := consumeStreamingResponseAction(w.CommonHttpCtx); ok {
		return override
	}
	return action
}

// WrapVMContext wraps a types.VMContext so created HTTP contexts record their
// contextID and honor per-chunk streaming response action overrides.
func WrapVMContext(inner types.VMContext) types.VMContext {
	return &wrappedVMContext{VMContext: inner}
}

type wrappedVMContext struct {
	types.VMContext
}

func (w *wrappedVMContext) NewPluginContext(contextID uint32) types.PluginContext {
	return &wrappedPluginContext{PluginContext: w.VMContext.NewPluginContext(contextID)}
}

type wrappedPluginContext struct {
	types.PluginContext
}

func (w *wrappedPluginContext) NewHttpContext(contextID uint32) types.HttpContext {
	raw := w.PluginContext.NewHttpContext(contextID)
	if httpCtx, ok := raw.(wrapper.HttpContext); ok {
		httpCtx.SetContext(ctxKeyContextID, contextID)
		return &wrappedHttpContext{
			HttpContext: raw,
			httpCtx:     httpCtx,
		}
	}
	return raw
}

type wrappedHttpContext struct {
	types.HttpContext
	httpCtx wrapper.HttpContext
}

func (w *wrappedHttpContext) GetContext(key string) interface{} {
	if w.httpCtx != nil {
		return w.httpCtx.GetContext(key)
	}
	return nil
}

// GetMatchConfig forwards reflection-based config inspection used by pkg/test's
// TestHost.GetMatchConfig to the underlying wrapper.CommonHttpCtx.
func (w *wrappedHttpContext) GetMatchConfig() (any, error) {
	if w.HttpContext != nil {
		v := reflect.ValueOf(w.HttpContext)
		if v.Kind() == reflect.Ptr && !v.IsNil() {
			if method := v.MethodByName("GetMatchConfig"); method.IsValid() {
				results := method.Call(nil)
				if len(results) == 2 {
					var err error
					if results[1].Interface() != nil {
						err = results[1].Interface().(error)
					}
					return results[0].Interface(), err
				}
			}
		}
	}
	return nil, errors.New("http context is not a common http context")
}

func (w *wrappedHttpContext) OnHttpResponseBody(bodySize int, endOfStream bool) types.Action {
	action := w.HttpContext.OnHttpResponseBody(bodySize, endOfStream)
	if w.httpCtx != nil {
		if override, ok := consumeStreamingResponseAction(w.httpCtx); ok {
			return override
		}
	}
	return action
}

func contextIDFromHttpContext(ctx wrapper.HttpContext) uint32 {
	if ctx == nil {
		return 0
	}
	if id, ok := ctx.GetContext(ctxKeyContextID).(uint32); ok && id != 0 {
		return id
	}
	if provider, ok := ctx.(contextIDProvider); ok {
		return provider.ContextID()
	}
	return 0
}

func setStreamingResponseAction(ctx wrapper.HttpContext, action types.Action) {
	if ctx == nil {
		return
	}
	ctx.SetContext(ctxKeyStreamingResponseAction, action)
	if setter, ok := ctx.(streamingActionSetter); ok {
		setter.SetStreamingResponseAction(action)
	}
	if action == types.DataStopIterationNoBuffer {
		ctx.NeedPauseStreamingResponse()
	}
}

func consumeStreamingResponseAction(ctx wrapper.HttpContext) (types.Action, bool) {
	if ctx == nil {
		return 0, false
	}
	action, ok := ctx.GetContext(ctxKeyStreamingResponseAction).(types.Action)
	if !ok || action == 0 {
		return 0, false
	}
	if action != types.DataStopIterationNoBuffer {
		ctx.SetContext(ctxKeyStreamingResponseAction, types.Action(0))
	}
	return action, true
}
