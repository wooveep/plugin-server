package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/higress/plugins/wasm-go/extensions/ai-proxy/config"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/ai/ssepacer"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestResponsesAsyncTerminalWaitsForPacedQueueFlush is the Spec #1 (P1)
// regression test: when managed Router persists continuation aliases in Redis
// asynchronously while >1 KB of prior Responses SSE events are still queued in
// ssepacer (e.g. 1 token/s), the Redis callback must enqueue response.completed
// into the same stream's pacer queue instead of directly injecting endStream=true
// and closing the stream prematurely.
func TestResponsesAsyncTerminalWaitsForPacedQueueFlush(t *testing.T) {
	origVM := proxywasm.GetVMContext()
	t.Cleanup(func() {
		if origVM != nil {
			proxywasm.SetVMContext(origVM)
		}
	})
	h := responsesIncidentRouter(t, "auto")
	require.NoError(t, h.host.SetProperty([]string{ssepacer.Property}, []byte("1")))

	origHooks := aiProxySSEPacer.Hooks
	t.Cleanup(func() { aiProxySSEPacer.Hooks = origHooks })

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	type injectedRecord struct {
		body      []byte
		endStream bool
	}
	var (
		injected      []injectedRecord
		allDownstream bytes.Buffer
		endStreamSeen bool
	)
	aiProxySSEPacer.Hooks = ssepacer.WasmDeliverHooks{
		SetEffectiveContext: func(contextID uint32) error { return nil },
		InjectEncodedData: func(body []byte, endStream bool) error {
			require.False(t, endStreamSeen, "no data may be injected after endStream=true")
			injected = append(injected, injectedRecord{
				body:      append([]byte(nil), body...),
				endStream: endStream,
			})
			allDownstream.Write(body)
			if endStream {
				endStreamSeen = true
				h.host.CompleteHttpContext(h.id)
			}
			return nil
		},
		ResumeHttpResponse: func() error { return nil },
		Now:                func() time.Time { return now },
	}

	h.host.CallOnResponseHeaders(h.id, [][2]string{{":status", "200"}, {"content-type", "text/event-stream"}}, false)

	// Build a Responses stream with >1 KB of text delta events followed by
	// response.output_text.done and response.completed.
	var expectedText strings.Builder
	var priorChunk bytes.Buffer
	priorChunk.WriteString("event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_paced_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"upstream-model\"}}\n\n")
	priorChunk.WriteString("event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":1,\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"in_progress\",\"content\":[]}}\n\n")
	priorChunk.WriteString("event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"sequence_number\":2,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\"}}\n\n")
	seq := 3
	for i := 0; i < 16; i++ {
		delta := fmt.Sprintf("segment%02d ", i)
		expectedText.WriteString(delta)
		encoded, err := json.Marshal(delta)
		require.NoError(t, err)
		fmt.Fprintf(&priorChunk, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":%d,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":%s}\n\n", seq, string(encoded))
		seq++
	}
	require.Greater(t, priorChunk.Len(), 1024, "prior SSE events must exceed 1 KB")

	// Deliver prior events (endOfStream=false). At 1 tok/s, most events stay queued.
	h.host.CallOnResponseBody(h.id, priorChunk.Bytes(), false)
	if syncBody := h.host.GetCurrentResponseBody(h.id); len(syncBody) > 0 {
		allDownstream.Write(syncBody)
	}

	pacerState, ok := h.ctx.GetContext(ctxSSEPacerState).(*ssepacer.GatewayStreamState)
	require.True(t, ok && pacerState != nil)
	require.Greater(t, pacerState.Pacer.QueuedBytes(), 1024, "expected >1 KB queued in ssepacer before terminal arrives")

	// Deliver final upstream chunk containing response.output_text.done + response.completed.
	fullTextJSON, err := json.Marshal(expectedText.String())
	require.NoError(t, err)
	var terminalChunk bytes.Buffer
	fmt.Fprintf(&terminalChunk, "event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"sequence_number\":%d,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"text\":%s}\n\n", seq, string(fullTextJSON))
	seq++
	fmt.Fprintf(&terminalChunk, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":%d,\"response\":{\"id\":\"resp_paced_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"upstream-model\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":%s}]}],\"usage\":{\"input_tokens\":17,\"output_tokens\":16,\"total_tokens\":33}}}\n\n", seq, string(fullTextJSON))

	h.host.CallOnResponseBody(h.id, terminalChunk.Bytes(), true)

	// Managed router paused to persist continuation aliases in Redis.
	writes := h.host.GetRedisCalloutAttributesFromContext(h.id)
	require.Len(t, writes, 1)

	// Redis responds immediately while >1 KB of prior events are still queued!
	h.host.CallOnRedisCallResponse(writes[0].CalloutID, 0, []byte(":1\r\n"))

	// Critical Spec #1 assertions:
	// 1. Stream must NOT be closed yet!
	require.False(t, endStreamSeen, "Redis callback must NOT inject endStream=true while prior events are queued")
	require.False(t, pacerState.Pacer.Cancelled(), "pacer queue must NOT be cancelled/dropped")
	require.Greater(t, pacerState.Pacer.QueuedBytes(), 1024, "prior events + terminal must remain queued for paced draining")

	// Drive ticks at 100ms until the stream finishes naturally.
	for tick := 1; tick <= 1000 && !endStreamSeen; tick++ {
		now = now.Add(100 * time.Millisecond)
		tickAIProxySSEPacer()
	}

	require.True(t, endStreamSeen, "stream must finish with endStream=true after draining all queued events")
	require.NotEmpty(t, injected)
	require.True(t, injected[len(injected)-1].endStream, "only the final injected batch may carry endStream=true")
	for i := 0; i < len(injected)-1; i++ {
		require.False(t, injected[i].endStream, "non-final batch %d must not carry endStream=true", i)
		require.NotContains(t, string(injected[i].body), "response.completed", "terminal event must not appear before final batch")
	}
	require.Contains(t, string(injected[len(injected)-1].body), "response.completed", "final batch must carry response.completed")

	// Reassemble every downstream SSE event and verify exact text, terminal-last order, and monotonic sequence_number.
	var (
		gotText   strings.Builder
		lastEvent string
		prevSeq   int64 = -1
	)
	for _, block := range bytes.Split(allDownstream.Bytes(), []byte("\n\n")) {
		block = bytes.TrimSpace(block)
		if len(block) == 0 {
			continue
		}
		var eventName string
		var data []byte
		for _, line := range bytes.Split(block, []byte("\n")) {
			line = bytes.TrimSuffix(line, []byte("\r"))
			if bytes.HasPrefix(line, []byte("event:")) {
				eventName = strings.TrimSpace(string(line[6:]))
			} else if bytes.HasPrefix(line, []byte("data:")) {
				data = bytes.TrimSpace(line[5:])
			}
		}
		if len(data) == 0 {
			continue
		}
		if eventName == "" {
			eventName = gjson.GetBytes(data, "type").String()
		}
		lastEvent = eventName
		if seqField := gjson.GetBytes(data, "sequence_number"); seqField.Exists() && seqField.Type == gjson.Number {
			require.Greater(t, seqField.Int(), prevSeq, "sequence_number must stay strictly monotonic")
			prevSeq = seqField.Int()
		}
		if eventName == "response.output_text.delta" {
			gotText.WriteString(gjson.GetBytes(data, "delta").String())
		}
	}
	require.Equal(t, expectedText.String(), gotText.String(), "complete reassembled text must match upstream")
	require.Equal(t, "response.completed", lastEvent, "response.completed must be the final event")
}

// TestPacedSSERemovesStaleContentLengthHeader is the Round-2 Spec #1 (P1)
// regression test: when upstream sends a fixed Content-Length header on an SSE
// response and pacing splits the frames into a larger body, ai-proxy must
// remove content-length in onHttpResponseHeaders so HTTP/1.1 clients do not
// truncate before receiving the complete text and [DONE].
func TestPacedSSERemovesStaleContentLengthHeader(t *testing.T) {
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
		WithPluginConfiguration([]byte(`{"provider":{"type":"openai","apiTokens":["sk-test"]}}`)).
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
	var seenContextID uint32
	endStreamSeen := false
	aiProxySSEPacer.Hooks = ssepacer.WasmDeliverHooks{
		SetEffectiveContext: func(contextID uint32) error {
			seenContextID = contextID
			return nil
		},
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
	reqAction := host.CallOnRequestHeaders(id, [][2]string{
		{":authority", "example.com"},
		{":path", "/v1/chat/completions"},
		{":method", "POST"},
		{"content-type", "application/json"},
	}, false)
	require.Equal(t, types.HeaderStopIteration, reqAction)
	bodyAction := host.CallOnRequestBody(id, []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`), true)
	require.Equal(t, types.ActionContinue, bodyAction)

	answer := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron"
	rawSSE := []byte(`data: {"id":"chatcmpl-cl","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"` + answer + `"},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n")

	// Upstream responds with a fixed content-length matching the unsplit SSE body.
	respHdrAction := host.CallOnResponseHeaders(id, [][2]string{
		{":status", "200"},
		{"content-type", "text/event-stream"},
		{"content-length", fmt.Sprintf("%d", len(rawSSE))},
	}, false)
	require.Equal(t, types.ActionContinue, respHdrAction)
	for _, hdr := range host.GetCurrentResponseHeaders(id) {
		require.NotEqual(t, "content-length", strings.ToLower(hdr[0]), "paced SSE must remove stale content-length header")
	}

	// Paced SSE pauses end_stream and drips split frames over 100ms ticks.
	respBodyAction := host.CallOnResponseBody(id, rawSSE, true)
	require.Equal(t, types.DataStopIterationNoBuffer, respBodyAction)
	for tick := 1; tick <= 200 && !endStreamSeen; tick++ {
		now = now.Add(100 * time.Millisecond)
		tickAIProxySSEPacer()
	}

	require.True(t, endStreamSeen)
	require.Equal(t, id, seenContextID, "ssepacer.SetCtx/WrapVMContext must capture Envoy contextID without pkg/wrapper edits")
	require.Greater(t, allDownstream.Len(), len(rawSSE), "split SSE body is larger than original unsplit Content-Length")
	require.Contains(t, allDownstream.String(), "data: [DONE]\n\n")

	var got strings.Builder
	for _, block := range bytes.Split(allDownstream.Bytes(), []byte("\n\n")) {
		for _, line := range bytes.Split(block, []byte("\n")) {
			if !bytes.HasPrefix(line, []byte("data: ")) {
				continue
			}
			payload := bytes.TrimPrefix(line, []byte("data: "))
			if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
				continue
			}
			got.WriteString(gjson.GetBytes(payload, "choices.0.delta.content").String())
		}
	}
	require.Equal(t, answer, got.String())
	host.CompleteHttpContext(id)
}

// TestPacedSSERulesOnlyConfigRegistersTickAndDrains is the regression test for
// native-published WasmPlugins with defaultConfigDisable: true (rules-only
// _rules_ config where ParseRuleConfig skips parseGlobalConfig and only runs
// parseOverrideRuleConfig). It drives the real host.Tick() -> OnTick path to
// verify tickAIProxySSEPacer is registered once per reload and drains paced SSE
// streams to [DONE].
func TestPacedSSERulesOnlyConfigRegistersTickAndDrains(t *testing.T) {
	origVM := proxywasm.GetVMContext()
	t.Cleanup(func() {
		if origVM != nil {
			proxywasm.SetVMContext(origVM)
		}
	})
	vm := ssepacer.WrapVMContext(wrapper.NewCommonVmCtx(
		pluginName,
		wrapper.PrePluginStartOrReload[config.PluginConfig](prePluginStartOrReload),
		wrapper.ParseOverrideConfig(parseGlobalConfig, parseOverrideRuleConfig),
		wrapper.ProcessRequestHeaders(onHttpRequestHeader),
		wrapper.ProcessRequestBody(onHttpRequestBody),
		wrapper.ProcessResponseHeaders(onHttpResponseHeaders),
		wrapper.ProcessStreamingResponseBody(onStreamingResponseBody),
		wrapper.ProcessResponseBody(onHttpResponseBody),
		wrapper.ProcessStreamDone(onAIProxyStreamDone),
	))
	rulesOnlyCfg := []byte(`{
		"_rules_": [
			{
				"_match_route_": ["route-a"],
				"provider": {"type": "openai", "apiTokens": ["sk-a"]}
			},
			{
				"_match_route_": ["route-b"],
				"provider": {"type": "openai", "apiTokens": ["sk-b"]}
			}
		]
	}`)
	opt := proxytest.NewEmulatorOption().
		WithPluginConfiguration(rulesOnlyCfg).
		WithVMContext(vm)
	host, reset := proxytest.NewHostEmulator(opt)
	defer reset()
	host.RegisterForeignFunction("declare_property", func([]byte) []byte { return []byte{0} })
	host.RegisterForeignFunction("get_log_level", func([]byte) []byte { return []byte{0, 0, 0, 0} })
	require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())
	require.Equal(t, uint32(100), host.GetTickPeriod(), "rules-only config must register 100ms tick period")

	// Simulate a reload and confirm tick registration remains active and idempotent.
	require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())
	require.Equal(t, uint32(100), host.GetTickPeriod(), "reloaded rules-only config must keep 100ms tick period")

	origHooks := aiProxySSEPacer.Hooks
	t.Cleanup(func() { aiProxySSEPacer.Hooks = origHooks })

	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	var (
		allDownstream bytes.Buffer
		endStreamSeen bool
		nowCalls      int
	)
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
		Now: func() time.Time {
			nowCalls++
			return now
		},
	}

	id := host.InitializeHttpContext()
	require.NoError(t, host.SetProperty([]string{"route_name"}, []byte("route-a")))
	require.NoError(t, host.SetProperty([]string{ssepacer.Property}, []byte("20")))
	require.NoError(t, host.SetProperty([]string{"response", "code_details"}, []byte("via_upstream")))
	require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id, [][2]string{
		{":authority", "example.com"},
		{":path", "/v1/chat/completions"},
		{":method", "POST"},
		{"content-type", "application/json"},
	}, false))
	require.Equal(t, types.ActionContinue, host.CallOnRequestBody(id, []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`), true))

	answer := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron"
	rawSSE := []byte(`data: {"id":"chatcmpl-rules-only","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"` + answer + `"},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n")
	require.Equal(t, types.ActionContinue, host.CallOnResponseHeaders(id, [][2]string{
		{":status", "200"},
		{"content-type", "text/event-stream"},
	}, false))
	require.Equal(t, types.DataStopIterationNoBuffer, host.CallOnResponseBody(id, rawSSE, true))

	// Drive real host.Tick() -> CommonPluginCtx.OnTick -> tickAIProxySSEPacer.
	// First tick checks idempotency: despite 2 _rules_ entries, tickAIProxySSEPacer
	// must be invoked exactly once per OnTick (1 Now() call for the active stream).
	nowCalls = 0
	now = now.Add(200 * time.Millisecond)
	host.Tick()
	require.Equal(t, 1, nowCalls, "tickAIProxySSEPacer must be registered once even with multiple _rules_ entries")

	for i := 0; i < 10 && !endStreamSeen; i++ {
		time.Sleep(105 * time.Millisecond)
		now = now.Add(500 * time.Millisecond)
		host.Tick()
	}

	require.True(t, endStreamSeen, "OnTick must drain paced SSE stream to endStream=true under rules-only config")
	require.Contains(t, allDownstream.String(), "data: [DONE]\n\n")

	var got strings.Builder
	for _, block := range bytes.Split(allDownstream.Bytes(), []byte("\n\n")) {
		for _, line := range bytes.Split(block, []byte("\n")) {
			if !bytes.HasPrefix(line, []byte("data: ")) {
				continue
			}
			payload := bytes.TrimPrefix(line, []byte("data: "))
			if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
				continue
			}
			got.WriteString(gjson.GetBytes(payload, "choices.0.delta.content").String())
		}
	}
	require.Equal(t, answer, got.String())
	host.CompleteHttpContext(id)
}
