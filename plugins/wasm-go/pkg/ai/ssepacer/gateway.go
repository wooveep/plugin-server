package ssepacer

import (
	"strconv"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
)

const (
	// backpressureWatermarkTriggerLimit lowers Envoy's encoder watermark buffer
	// limit to 1 byte while the Wasm pacer is above high-water so the 3-byte
	// valid SSE comment probe (":\n\n") placed into Envoy's streaming watermark
	// buffer immediately triggers onEncoderFilterAboveWriteBufferHighWatermark()
	// and disables upstream reads without risking a 500 ResponsePayloadTooLarge.
	backpressureWatermarkTriggerLimit uint32 = 1

	// defaultEncoderBufferLimit restores Envoy's standard 1 MiB encoder buffer
	// limit once the Wasm pacer drains to or below the low-water mark (1 MiB),
	// triggering responseDataDrained() -> onEncoderFilterBelowWriteBufferLowWatermark()
	// and resuming upstream reads.
	defaultEncoderBufferLimit uint32 = 1024 * 1024
)

var backpressureWatermarkProbe = []byte(":\n\n")

// Optional interfaces satisfied by wrapper.CommonHttpCtx.
type contextIDProvider interface {
	ContextID() uint32
}

type streamingActionSetter interface {
	SetStreamingResponseAction(action types.Action)
}

// WasmDeliverHooks allows tests to intercept proxywasm context switching,
// data injection, encoder buffer watermark updates, and response resume
// without modifying production logic.
type WasmDeliverHooks struct {
	SetEffectiveContext   func(contextID uint32) error
	InjectEncodedData     func(body []byte, endStream bool) error
	ResumeHttpResponse    func() error
	SetEncoderBufferLimit func(limit uint32) error
	Now                   func() time.Time
}

func (h WasmDeliverHooks) withDefaults() WasmDeliverHooks {
	mocked := h.SetEffectiveContext != nil || h.InjectEncodedData != nil || h.ResumeHttpResponse != nil
	if h.SetEffectiveContext == nil {
		h.SetEffectiveContext = proxywasm.SetEffectiveContext
	}
	if h.InjectEncodedData == nil {
		h.InjectEncodedData = proxywasm.InjectEncodedDataToFilterChain
	}
	if h.ResumeHttpResponse == nil {
		h.ResumeHttpResponse = proxywasm.ResumeHttpResponse
	}
	if h.SetEncoderBufferLimit == nil {
		if mocked {
			h.SetEncoderBufferLimit = func(uint32) error { return nil }
		} else {
			h.SetEncoderBufferLimit = func(limit uint32) error {
				return proxywasm.SetProperty([]string{"set_encoder_buffer_limit"}, []byte(strconv.FormatUint(uint64(limit), 10)))
			}
		}
	}
	if h.Now == nil {
		h.Now = time.Now
	}
	return h
}

// GatewayStreamState holds per-HTTP-stream pacing state attached to a
// wrapper.HttpContext.
type GatewayStreamState struct {
	ContextID            uint32
	Pacer                *StreamPacer
	Registered           bool
	Backpressured        bool
	EnvoyWatermarkPrimed bool
}

// GatewayPacer integrates StreamPacer and Scheduler with proxy-wasm streaming
// response callbacks (shared by ai-proxy and ai-cache).
type GatewayPacer struct {
	Scheduler *Scheduler
	Hooks     WasmDeliverHooks
}

// NewGatewayPacer creates a GatewayPacer with default proxywasm hooks.
func NewGatewayPacer() *GatewayPacer {
	return &GatewayPacer{
		Scheduler: NewScheduler(),
		Hooks:     WasmDeliverHooks{}.withDefaults(),
	}
}

// Tick advances all registered streams using the configured clock.
func (g *GatewayPacer) Tick() {
	hooks := g.Hooks.withDefaults()
	g.Scheduler.Tick(hooks.Now())
}

// HandleChunk feeds an SSE chunk into state.Pacer and returns the bytes to
// emit synchronously from OnHttpStreamingResponseBody. When backlog remains on
// endOfStream or backpressure triggers, it pauses the stream and registers it
// with the shared tick scheduler. It never calls InjectEncodedData inside the
// response body callback (preserving Envoy's filter.h callback contract).
func (g *GatewayPacer) HandleChunk(ctx wrapper.HttpContext, state *GatewayStreamState, chunk []byte, endOfStream bool) []byte {
	if state == nil || state.Pacer == nil || !state.Pacer.Enabled() {
		return chunk
	}
	if state.ContextID == 0 {
		state.ContextID = contextIDFromHttpContext(ctx)
	}
	hooks := g.Hooks.withDefaults()
	now := hooks.Now()

	state.Pacer.Push(chunk, endOfStream)

	if endOfStream {
		if state.Backpressured || state.EnvoyWatermarkPrimed {
			state.Backpressured = false
			state.EnvoyWatermarkPrimed = false
			_ = hooks.SetEncoderBufferLimit(defaultEncoderBufferLimit)
		}
		if state.Pacer.CanDrainAll(now) {
			batch, _ := state.Pacer.Drain(now)
			if state.Registered {
				g.Scheduler.Unregister(state.ContextID)
				state.Registered = false
			}
			setStreamingResponseAction(ctx, types.ActionContinue)
			return batch
		}
		// Hold end_stream until all queued frames (including terminal event)
		// are emitted on subsequent out-of-band ticks.
		g.register(state)
		setStreamingResponseAction(ctx, types.DataStopIterationNoBuffer)
		return nil
	}

	if state.Pacer.Backpressured() || (state.Backpressured && !state.Pacer.BelowLowWater()) {
		state.Backpressured = true
		g.register(state)
		setStreamingResponseAction(ctx, types.DataStopIterationAndWatermark)
		if !state.EnvoyWatermarkPrimed {
			_ = hooks.SetEncoderBufferLimit(backpressureWatermarkTriggerLimit)
			state.EnvoyWatermarkPrimed = true
			return append([]byte(nil), backpressureWatermarkProbe...)
		}
		return nil
	}

	batch, _ := state.Pacer.Drain(now)
	if state.Pacer.HasQueuedFrames() {
		g.register(state)
	}
	state.Backpressured = false
	setStreamingResponseAction(ctx, types.ActionContinue)
	return batch
}

// HoldUpstreamEnd clears upstream backpressure state when the caller pauses
// end-of-stream for an asynchronous operation (such as Redis persistence) so
// ticks draining below the low-water mark will not prematurely resume the
// paused end-of-stream callback.
func (g *GatewayPacer) HoldUpstreamEnd(state *GatewayStreamState) {
	if state != nil {
		wasPrimed := state.EnvoyWatermarkPrimed
		state.Backpressured = false
		state.EnvoyWatermarkPrimed = false
		if wasPrimed {
			_ = g.Hooks.withDefaults().SetEncoderBufferLimit(defaultEncoderBufferLimit)
		}
	}
}

// EnqueueAsync appends an asynchronously produced SSE chunk (such as a delayed
// terminal event) into the stream's FIFO pacer queue and flushes whatever
// allowance permits. endStream=true is only injected once all preceding queued
// frames and this chunk have been drained.
func (g *GatewayPacer) EnqueueAsync(ctx wrapper.HttpContext, state *GatewayStreamState, chunk []byte, endOfStream bool) error {
	hooks := g.Hooks.withDefaults()
	if state == nil || state.Pacer == nil || !state.Pacer.Enabled() {
		return hooks.InjectEncodedData(chunk, endOfStream)
	}
	if state.Pacer.Cancelled() || state.Pacer.Finished() {
		return nil
	}
	if state.ContextID == 0 {
		state.ContextID = contextIDFromHttpContext(ctx)
	}
	if endOfStream {
		state.Backpressured = false
	}
	now := hooks.Now()
	state.Pacer.Push(chunk, endOfStream)

	batch, endStream := state.Pacer.Drain(now)
	if len(batch) > 0 || endStream {
		if state.ContextID != 0 {
			if err := hooks.SetEffectiveContext(state.ContextID); err != nil {
				g.Cancel(state)
				return err
			}
		}
		if err := hooks.InjectEncodedData(batch, endStream); err != nil {
			g.Cancel(state)
			return err
		}
		if endStream {
			if state.Registered {
				g.Scheduler.Unregister(state.ContextID)
				state.Registered = false
			}
			state.Backpressured = false
			return nil
		}
	}
	if state.Pacer.HasPending() || (endOfStream && !state.Pacer.Finished()) {
		g.register(state)
	}
	return nil
}

// Cancel immediately releases queued data and unregisters the stream.
func (g *GatewayPacer) Cancel(state *GatewayStreamState) {
	if state == nil {
		return
	}
	if state.Pacer != nil {
		state.Pacer.Cancel()
	}
	if state.Registered {
		g.Scheduler.Unregister(state.ContextID)
		state.Registered = false
	}
	state.Backpressured = false
	state.EnvoyWatermarkPrimed = false
}

func (g *GatewayPacer) register(state *GatewayStreamState) {
	if state.Registered {
		return
	}
	state.Registered = true
	hooks := g.Hooks.withDefaults()
	g.Scheduler.Register(state.ContextID, state.Pacer, func(batch []byte, endStream bool) error {
		if err := hooks.SetEffectiveContext(state.ContextID); err != nil {
			return err
		}
		if err := hooks.InjectEncodedData(batch, endStream); err != nil {
			return err
		}
		if endStream {
			state.Registered = false
			state.Backpressured = false
			state.EnvoyWatermarkPrimed = false
			return nil
		}
		if state.Backpressured && state.Pacer.BelowLowWater() {
			state.Backpressured = false
			if state.EnvoyWatermarkPrimed {
				state.EnvoyWatermarkPrimed = false
				_ = hooks.SetEncoderBufferLimit(defaultEncoderBufferLimit)
			}
			_ = hooks.ResumeHttpResponse()
		}
		return nil
	})
}
