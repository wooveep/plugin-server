package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/ai/ssepacer"
	"github.com/higress-group/wasm-go/pkg/ai/streamusage"
	"github.com/higress-group/wasm-go/pkg/ai/tokenestimate"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type stubPlainSSEHttpContext struct {
	wrapper.HttpContext
	ctxMap map[string]any
}

func newStubPlainSSEHttpContext() *stubPlainSSEHttpContext {
	return &stubPlainSSEHttpContext{ctxMap: make(map[string]any)}
}

func (c *stubPlainSSEHttpContext) SetContext(key string, value interface{}) {
	c.ctxMap[key] = value
}

func (c *stubPlainSSEHttpContext) GetContext(key string) interface{} {
	return c.ctxMap[key]
}

func (c *stubPlainSSEHttpContext) GetBoolContext(key string, defaultValue bool) bool {
	if v, ok := c.ctxMap[key].(bool); ok {
		return v
	}
	return defaultValue
}

func (c *stubPlainSSEHttpContext) GetStringContext(key, defaultValue string) string {
	if v, ok := c.ctxMap[key].(string); ok {
		return v
	}
	return defaultValue
}

func (c *stubPlainSSEHttpContext) ContextID() uint32 { return 77 }

func TestManagedNativeResponsesEstimatedOutputContinuesPastOneMiB(t *testing.T) {
	_, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption())
	defer reset()

	stream := newManagedNativeStream(managedProtocolResponses, false, true)
	state := &managedExecutionState{
		callID: "call-long-responses-1",
		config: &managedExecutionConfig{
			release: managedRelease{
				PublicModel: "gpt-4o",
				Descriptor:  managedDescriptor{UpstreamModel: "gpt-4o"},
			},
		},
		router: &managedRouterResponse{native: stream},
	}

	created := []byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_long\",\"model\":\"gpt-4o\",\"status\":\"in_progress\"}}\n\n")
	stream.push(created, nil)

	// 1024-byte chunk where each "a,b," (4 bytes) tokenizes cleanly into multiple tokens (>256/chunk).
	chunkText := strings.Repeat("a,b,", 256)
	require.Equal(t, 1024, len(chunkText))
	deltaEvent := []byte(fmt.Sprintf("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", chunkText))

	// Deliver >1 MiB (1025 * 1024 = 1,049,600 bytes) without usage tail.
	for i := 0; i < 1025; i++ {
		stream.push(deltaEvent, nil)
	}
	publishManagedRouterStreamEstimate(state)
	require.True(t, stream.textLimited, "terminal sample text buffer must hit its 1 MiB cap")
	require.Zero(t, stream.text.Len(), "1 MiB terminal sample buffer cap must remain unchanged")
	obsAtCap, ok := streamusage.ReadStream()
	require.True(t, ok)
	atCap := obsAtCap.Output
	require.Equal(t, stream.estimatedOutput(), atCap)
	require.Greater(t, atCap, int64(263168))

	// Deliver an additional 32,768 bytes (32 * 1024) without usage tail.
	for i := 0; i < 32; i++ {
		stream.push(deltaEvent, nil)
	}
	publishManagedRouterStreamEstimate(state)
	obsAfterExtra, ok := streamusage.ReadStream()
	require.True(t, ok)
	afterExtra := obsAfterExtra.Output
	require.Equal(t, stream.estimatedOutput(), afterExtra)
	require.Greater(t, afterExtra, atCap, "reported native Responses output estimate must keep increasing after 1 MiB cap")
	require.Greater(t, afterExtra, int64(263168))
	require.Zero(t, stream.text.Len(), "terminal sample text buffer must remain capped and cleared")
}

type noopPlainSSEVMContext struct{ types.DefaultVMContext }

func (*noopPlainSSEVMContext) NewPluginContext(uint32) types.PluginContext {
	return &noopPlainSSEPluginContext{}
}

type noopPlainSSEPluginContext struct{ types.DefaultPluginContext }

func (*noopPlainSSEPluginContext) NewHttpContext(uint32) types.HttpContext {
	return &types.DefaultHttpContext{}
}

func TestObservePlainSSEStreamBeforePacePublishesBeforePacing(t *testing.T) {
	origVM := proxywasm.GetVMContext()
	t.Cleanup(func() {
		if origVM != nil {
			proxywasm.SetVMContext(origVM)
		}
	})
	host, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption().WithVMContext(&noopPlainSSEVMContext{}))
	defer reset()
	require.Equal(t, types.OnVMStartStatusOK, host.StartVM())
	require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())

	origNow := plainSSETPMNow
	defer func() { plainSSETPMNow = origNow }()
	fixedNow := time.UnixMilli(1700000123456)
	plainSSETPMNow = func() time.Time { return fixedNow }

	id := host.InitializeHttpContext()
	host.CallOnRequestHeaders(id, [][2]string{
		{":authority", "example.com"},
		{":path", "/v1/chat/completions"},
		{":method", "POST"},
		{"x-request-id", "req-plain-sse-1"},
	}, false)
	host.CallOnResponseHeaders(id, [][2]string{
		{":status", "200"},
		{"content-type", "text/event-stream; charset=utf-8"},
	}, false)

	ctx := newStubPlainSSEHttpContext()
	require.True(t, markPlainSSEResponseHeaders(ctx))

	// Build a multi-event plain passthrough SSE burst with CRLF framing.
	var textParts []string
	var burst strings.Builder
	for i := 0; i < 15; i++ {
		piece := fmt.Sprintf("token-%02d ", i)
		textParts = append(textParts, piece)
		fmt.Fprintf(&burst, "data: {\"id\":\"chatcmpl-1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\r\n\r\n", piece)
	}
	burst.WriteString("data: [DONE]\r\n\r\n")
	raw := []byte(burst.String())

	// Split across a \r\n boundary to also verify continuous framing.
	split := strings.Index(burst.String(), "\r\n\r\n") + 1
	observePlainSSEStreamBeforePace(ctx, raw[:split], false)
	observePlainSSEStreamBeforePace(ctx, raw[split:], true)

	obs, ok := streamusage.ReadStream()
	require.True(t, ok, "plain passthrough SSE must publish streamusage.StreamProperty before pacing")
	require.Equal(t, "plain-sse:req-plain-sse-1", obs.CallID)
	require.Equal(t, "gpt-4o", obs.Model)
	require.Equal(t, fixedNow.UnixMilli(), obs.ObservedAtMS)

	wantOut, err := tokenestimate.Count("gpt-4o", textParts[0])
	require.NoError(t, err)
	require.GreaterOrEqual(t, obs.Output, wantOut*int64(len(textParts))/2)
	require.Greater(t, obs.Output, int64(20))

	// Managed router streams must be skipped (they publish via publishManagedRouterStreamEstimate).
	require.NoError(t, streamusage.ClearStream())
	managedCtx := newStubPlainSSEHttpContext()
	managedCtx.SetContext(ctxPlainSSEResponseIsStream, true)
	managedCtx.SetContext(managedExecutionContextKey, &managedExecutionState{router: &managedRouterResponse{}})
	observePlainSSEStreamBeforePace(managedCtx, raw, true)
	_, ok = streamusage.ReadStream()
	require.False(t, ok, "managed router streams must not be double-observed by plain SSE observer")
}

func TestObservePlainSSEStreamAfterResponseHeadersReleased(t *testing.T) {
	origVM := proxywasm.GetVMContext()
	t.Cleanup(func() {
		if origVM != nil {
			proxywasm.SetVMContext(origVM)
		}
	})
	host, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption().WithVMContext(&noopPlainSSEVMContext{}))
	defer reset()
	require.Equal(t, types.OnVMStartStatusOK, host.StartVM())
	require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())

	origNow := plainSSETPMNow
	defer func() { plainSSETPMNow = origNow }()
	upstreamArrival := time.UnixMilli(1700000500000)
	plainSSETPMNow = func() time.Time { return upstreamArrival }

	id := host.InitializeHttpContext()
	host.CallOnRequestHeaders(id, [][2]string{
		{":authority", "example.com"},
		{":path", "/v1/chat/completions"},
		{":method", "POST"},
		{"x-request-id", "req-plain-sse-released-headers"},
	}, false)
	host.CallOnResponseHeaders(id, [][2]string{
		{":status", "200"},
		{"content-type", "text/event-stream; charset=utf-8"},
	}, false)

	// 1. Response-headers phase caches SSE flag while Envoy's response header map is live.
	ctx := newStubPlainSSEHttpContext()
	require.True(t, markPlainSSEResponseHeaders(ctx))

	// 2. Simulate Higress/Envoy releasing the response header map once onHttpResponseHeaders returns.
	require.NoError(t, proxywasm.RemoveHttpResponseHeader("content-type"))
	_, err := proxywasm.GetHttpResponseHeader("content-type")
	require.Error(t, err, "response header map must be unavailable during response body phase")

	// 3. Upstream delivers a full burst at upstreamArrival before downstream pacing delays delivery.
	var burst strings.Builder
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&burst, "data: {\"id\":\"chatcmpl-2\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"word-%02d \"}}]}\n\n", i)
	}
	burst.WriteString("data: [DONE]\n\n")
	raw := []byte(burst.String())

	observePlainSSEStreamBeforePace(ctx, raw, true)

	obs, ok := streamusage.ReadStream()
	require.True(t, ok, "plain passthrough SSE must still publish streamusage.StreamProperty after response headers are released")
	require.Equal(t, "plain-sse:req-plain-sse-released-headers", obs.CallID)
	require.Equal(t, "gpt-4o", obs.Model)
	require.Equal(t, upstreamArrival.UnixMilli(), obs.ObservedAtMS, "tokens must be attributed to upstream arrival window")
	require.Greater(t, obs.Output, int64(30))

	// 4. Negative check: uncached ctx must NOT read response headers or publish even if headers exist.
	require.NoError(t, streamusage.ClearStream())
	require.NoError(t, proxywasm.AddHttpResponseHeader("content-type", "text/event-stream"))
	uncachedCtx := newStubPlainSSEHttpContext()
	observePlainSSEStreamBeforePace(uncachedCtx, raw, true)
	_, ok = streamusage.ReadStream()
	require.False(t, ok, "body callback must rely solely on cached response-header flag and never read response headers")

	// 5. Negative check: non-SSE response cached as false must not publish.
	require.NoError(t, proxywasm.ReplaceHttpResponseHeader("content-type", "application/json"))
	jsonCtx := newStubPlainSSEHttpContext()
	require.False(t, markPlainSSEResponseHeaders(jsonCtx))
	observePlainSSEStreamBeforePace(jsonCtx, raw, true)
	_, ok = streamusage.ReadStream()
	require.False(t, ok, "non-SSE response must not publish streamusage.StreamProperty")
}

// TestPacedSSEDashScopeIncrementalSharedPrefixNoDuplication is the Round-4
// Spec #1 (P1) end-to-end regression test through ai-proxy: when a DashScope
// passthrough request sets parameters.incremental_output=true and two normal
// incremental deltas share an identical prefix totaling 89 chars, the paced
// downstream SSE must reassemble to exact 89 chars (never 447).
func TestPacedSSEDashScopeIncrementalSharedPrefixNoDuplication(t *testing.T) {
	origVM := proxywasm.GetVMContext()
	t.Cleanup(func() {
		if origVM != nil {
			proxywasm.SetVMContext(origVM)
		}
	})
	vm := ssepacer.WrapVMContext(wrapper.NewCommonVmCtx(
		pluginName,
		wrapper.ParseOverrideConfig(parseGlobalConfig, parseOverrideRuleConfig),
		wrapper.ProcessRequestHeaders(onHttpRequestHeader),
		wrapper.ProcessRequestBody(onHttpRequestBody),
		wrapper.ProcessResponseHeaders(onHttpResponseHeaders),
		wrapper.ProcessStreamingResponseBody(onStreamingResponseBody),
		wrapper.ProcessResponseBody(onHttpResponseBody),
		wrapper.ProcessStreamDone(onAIProxyStreamDone),
	))
	opt := proxytest.NewEmulatorOption().
		WithPluginConfiguration([]byte(`{"protocol_mode":"passthrough","provider":{"type":"qwen","protocol":"original","apiTokens":["sk-test"]}}`)).
		WithVMContext(vm)
	host, reset := proxytest.NewHostEmulator(opt)
	defer reset()
	host.RegisterForeignFunction("declare_property", func([]byte) []byte { return []byte{0} })
	host.RegisterForeignFunction("get_log_level", func([]byte) []byte { return []byte{0, 0, 0, 0} })
	require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())

	origHooks := aiProxySSEPacer.Hooks
	t.Cleanup(func() { aiProxySSEPacer.Hooks = origHooks })

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	var allDownstream bytes.Buffer
	endStreamSeen := false
	aiProxySSEPacer.Hooks = ssepacer.WasmDeliverHooks{
		SetEffectiveContext: func(contextID uint32) error { return nil },
		InjectEncodedData: func(body []byte, endStream bool) error {
			allDownstream.Write(body)
			if endStream {
				endStreamSeen = true
			}
			return nil
		},
		ResumeHttpResponse: func() error { return nil },
		Now:                func() time.Time { return now },
	}

	id := host.InitializeHttpContext()
	require.NoError(t, host.SetProperty([]string{ssepacer.Property}, []byte("20")))
	require.NoError(t, host.SetProperty([]string{"response", "code_details"}, []byte("via_upstream")))
	host.CallOnRequestHeaders(id, [][2]string{
		{":authority", "dashscope.aliyuncs.com"},
		{":path", "/api/v1/services/aigc/text-generation/generation"},
		{":method", "POST"},
		{"content-type", "application/json"},
		{"x-dashscope-sse", "enable"},
	}, false)
	host.CallOnRequestBody(id, []byte(`{"model":"qwen-plus","input":{"messages":[{"role":"user","content":"hi"}]},"parameters":{"result_format":"message","incremental_output":true}}`), true)

	host.CallOnResponseHeaders(id, [][2]string{
		{":status", "200"},
		{"content-type", "text/event-stream; charset=utf-8"},
	}, false)

	delta1 := "Step 1: check "
	delta2 := "Step 1: check status alpha beta gamma delta epsilon zeta eta theta iota 123"
	require.Equal(t, 89, len(delta1)+len(delta2))
	require.True(t, strings.HasPrefix(delta2, delta1))

	d1JSON, err := json.Marshal(delta1)
	require.NoError(t, err)
	d2JSON, err := json.Marshal(delta2)
	require.NoError(t, err)

	var rawSSE bytes.Buffer
	fmt.Fprintf(&rawSSE, "data: {\"output\":{\"choices\":[{\"finish_reason\":\"null\",\"message\":{\"role\":\"assistant\",\"content\":%s}}]},\"request_id\":\"req-ds-inc\"}\n\n", d1JSON)
	fmt.Fprintf(&rawSSE, "data: {\"output\":{\"choices\":[{\"finish_reason\":\"null\",\"message\":{\"role\":\"assistant\",\"content\":%s}}]},\"request_id\":\"req-ds-inc\"}\n\n", d2JSON)
	rawSSE.WriteString("data: {\"output\":{\"choices\":[{\"finish_reason\":\"stop\",\"message\":{\"role\":\"assistant\",\"content\":\"\"}}]},\"request_id\":\"req-ds-inc\"}\n\n")

	host.CallOnResponseBody(id, rawSSE.Bytes(), true)
	for tick := 1; tick <= 200 && !endStreamSeen; tick++ {
		now = now.Add(100 * time.Millisecond)
		tickAIProxySSEPacer()
	}
	require.True(t, endStreamSeen)

	var got strings.Builder
	for _, block := range bytes.Split(allDownstream.Bytes(), []byte("\n\n")) {
		for _, line := range bytes.Split(block, []byte("\n")) {
			if !bytes.HasPrefix(line, []byte("data:")) {
				continue
			}
			payload := bytes.TrimSpace(line[5:])
			got.WriteString(gjson.GetBytes(payload, "output.choices.0.message.content").String())
		}
	}
	require.Equal(t, delta1+delta2, got.String())
	require.Equal(t, 89, len(got.String()))
	host.CompleteHttpContext(id)
}

// TestObservePlainSSEStreamNativeDashScopeMidStreamTPM is the Round-4 Spec #3
// (P1) regression test: passthrough native DashScope text streams (72 deltas
// without usage tail) must grow mid-stream TPM proportionally before the
// terminal frame (matching Chat), and cumulative snapshots must only count
// newly arrived delta text.
func TestObservePlainSSEStreamNativeDashScopeMidStreamTPM(t *testing.T) {
	origVM := proxywasm.GetVMContext()
	t.Cleanup(func() {
		if origVM != nil {
			proxywasm.SetVMContext(origVM)
		}
	})
	host, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption().WithVMContext(&noopPlainSSEVMContext{}))
	defer reset()
	require.Equal(t, types.OnVMStartStatusOK, host.StartVM())
	require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())

	origNow := plainSSETPMNow
	defer func() { plainSSETPMNow = origNow }()
	fixedNow := time.UnixMilli(1700000900000)
	plainSSETPMNow = func() time.Time { return fixedNow }

	id := host.InitializeHttpContext()
	host.CallOnRequestHeaders(id, [][2]string{
		{":authority", "dashscope.aliyuncs.com"},
		{":path", "/api/v1/services/aigc/text-generation/generation"},
		{":method", "POST"},
		{"x-request-id", "req-ds-tpm-1"},
	}, false)
	host.CallOnResponseHeaders(id, [][2]string{
		{":status", "200"},
		{"content-type", "text/event-stream; charset=utf-8"},
	}, false)

	piece := "hello world "

	t.Run("incremental_72_deltas_matches_chat_before_terminal", func(t *testing.T) {
		// 1. Baseline: 72 Chat Completions text deltas without usage tail or [DONE].
		require.NoError(t, streamusage.ClearStream())
		chatCtx := newStubPlainSSEHttpContext()
		chatCtx.SetContext("finalRequestModel", "qwen-plus")
		require.True(t, markPlainSSEResponseHeaders(chatCtx))
		for i := 0; i < 72; i++ {
			chunk := []byte(fmt.Sprintf("data: {\"id\":\"chat-72\",\"model\":\"qwen-plus\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", piece))
			observePlainSSEStreamBeforePace(chatCtx, chunk, false)
		}
		chatObs, ok := streamusage.ReadStream()
		require.True(t, ok)
		require.Greater(t, chatObs.Output, int64(100))

		// 2. Native DashScope: 72 identical incremental text deltas without usage tail or terminal frame.
		require.NoError(t, streamusage.ClearStream())
		dsCtx := newStubPlainSSEHttpContext()
		dsCtx.SetContext("finalRequestModel", "qwen-plus")
		dsCtx.SetContext(ctxDashScopeIncremental, true)
		require.True(t, markPlainSSEResponseHeaders(dsCtx))

		var midOutput int64
		for i := 0; i < 72; i++ {
			chunk := []byte(fmt.Sprintf("data: {\"output\":{\"choices\":[{\"finish_reason\":\"null\",\"message\":{\"role\":\"assistant\",\"content\":%q}}]},\"request_id\":\"req-ds-72\"}\n\n", piece))
			observePlainSSEStreamBeforePace(dsCtx, chunk, false)
			if i == 35 {
				obsMid, ok := streamusage.ReadStream()
				require.True(t, ok)
				midOutput = obsMid.Output
			}
		}
		dsObs, ok := streamusage.ReadStream()
		require.True(t, ok)
		require.Greater(t, midOutput, int64(0), "mid-stream TPM must grow before all deltas arrive")
		require.Greater(t, dsObs.Output, midOutput, "mid-stream TPM must keep growing proportionally")
		require.Equal(t, chatObs.Output, dsObs.Output, "native DashScope 72-delta mid-stream TPM must match Chat")
	})

	t.Run("cumulative_snapshots_count_only_newly_arrived_delta", func(t *testing.T) {
		require.NoError(t, streamusage.ClearStream())
		dsCtx := newStubPlainSSEHttpContext()
		dsCtx.SetContext("finalRequestModel", "qwen-plus")
		dsCtx.SetContext(ctxDashScopeIncremental, false)
		require.True(t, markPlainSSEResponseHeaders(dsCtx))

		var full strings.Builder
		for i := 0; i < 20; i++ {
			full.WriteString(fmt.Sprintf("word%02d ", i))
			chunk := []byte(fmt.Sprintf("data: {\"output\":{\"choices\":[{\"finish_reason\":\"null\",\"message\":{\"role\":\"assistant\",\"content\":%q}}]},\"request_id\":\"req-ds-cum\"}\n\n", full.String()))
			observePlainSSEStreamBeforePace(dsCtx, chunk, false)
		}
		obsBeforeTerminal, ok := streamusage.ReadStream()
		require.True(t, ok)
		wantSingle, err := tokenestimate.Count("qwen-plus", "word00 ")
		require.NoError(t, err)
		require.Equal(t, wantSingle*20, obsBeforeTerminal.Output, "cumulative snapshots must count only newly arrived delta text, not re-count prefix")

		// Terminal frame repeating the full cumulative snapshot must not add output tokens.
		termChunk := []byte(fmt.Sprintf("data: {\"output\":{\"choices\":[{\"finish_reason\":\"stop\",\"message\":{\"role\":\"assistant\",\"content\":%q}}]},\"request_id\":\"req-ds-cum\"}\n\n", full.String()))
		observePlainSSEStreamBeforePace(dsCtx, termChunk, true)
		obsAfterTerminal, ok := streamusage.ReadStream()
		require.True(t, ok)
		require.Equal(t, obsBeforeTerminal.Output, obsAfterTerminal.Output)
	})

	t.Run("output_text_reasoning_and_tool_args", func(t *testing.T) {
		require.NoError(t, streamusage.ClearStream())
		dsCtx := newStubPlainSSEHttpContext()
		dsCtx.SetContext("finalRequestModel", "qwen-plus")
		dsCtx.SetContext(ctxDashScopeIncremental, true)
		require.True(t, markPlainSSEResponseHeaders(dsCtx))

		observePlainSSEStreamBeforePace(dsCtx, []byte(`data: {"output":{"text":"legacy text chunk one ","finish_reason":"null"},"request_id":"r1"}`+"\n\n"), false)
		obs1, ok := streamusage.ReadStream()
		require.True(t, ok)
		require.Greater(t, obs1.Output, int64(0))

		observePlainSSEStreamBeforePace(dsCtx, []byte(`data: {"output":{"choices":[{"finish_reason":"null","message":{"role":"assistant","reasoning_content":"thinking step by step ","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{\"city\":\"Beijing\"}"}}]}}]}}`+"\n\n"), false)
		obs2, ok := streamusage.ReadStream()
		require.True(t, ok)
		require.Greater(t, obs2.Output, obs1.Output)
	})
}
