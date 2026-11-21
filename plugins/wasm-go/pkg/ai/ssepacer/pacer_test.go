package ssepacer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/iface"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestParseLimit(t *testing.T) {
	require.Equal(t, uint64(0), ParseLimit(""))
	require.Equal(t, uint64(0), ParseLimit("0"))
	require.Equal(t, uint64(0), ParseLimit("-5"))
	require.Equal(t, uint64(0), ParseLimit(" 20"))
	require.Equal(t, uint64(0), ParseLimit("20 "))
	require.Equal(t, uint64(0), ParseLimit("020"))
	require.Equal(t, uint64(0), ParseLimit("abc"))
	require.Equal(t, uint64(20), ParseLimit("20"))
	require.Equal(t, uint64(40), ParseLimit("40"))
}

func TestStreamTokenCounterSplitInvariance(t *testing.T) {
	samples := []string{
		"hello",
		"hello world from modelfusion gateway",
		"tok1 tok2 tok3 tok4 tok5 ",
		"你好世界，欢迎使用流式限速！",
		`{"city":"beijing","unit":"celsius","days":3}`,
		"supercalifragilisticexpialidocious",
	}

	for _, sample := range samples {
		whole := CountText(sample)
		require.Greater(t, whole, 0, "sample=%q", sample)

		// Split at every possible single-byte boundary (including mid-UTF8 rune).
		var byteWise StreamTokenCounter
		byteSum := 0
		for i := 0; i < len(sample); i++ {
			byteSum += byteWise.Count(sample[i : i+1])
		}
		require.Equal(t, whole, byteSum, "single-byte split mismatch for %q", sample)
		require.Equal(t, whole, byteWise.Total(), "single-byte total mismatch for %q", sample)

		// Split in arbitrary uneven chunks (1, 2, 3, 5 bytes).
		var uneven StreamTokenCounter
		unevenSum := 0
		step := 1
		for i := 0; i < len(sample); {
			end := i + step
			if end > len(sample) {
				end = len(sample)
			}
			unevenSum += uneven.Count(sample[i:end])
			i = end
			step = (step % 5) + 1
		}
		require.Equal(t, whole, unevenSum, "uneven split mismatch for %q", sample)
	}

	// Explicit doc example: "hel" + "lo" == "hello" == 1 token.
	var c StreamTokenCounter
	require.Equal(t, 1, c.Count("hel")+c.Count("lo"))
	require.Equal(t, 1, CountText("hello"))
}

func makeChatDeltaEvent(id, content string) []byte {
	payload, _ := json.Marshal(map[string]any{
		"id":     id,
		"object": "chat.completion.chunk",
		"choices": []map[string]any{
			{"index": 0, "delta": map[string]any{"content": content}, "finish_reason": nil},
		},
	})
	return []byte("data: " + string(payload) + "\n\n")
}

func TestPerStreamIsolationUserAVsUserB(t *testing.T) {
	// Fast upstream pushes 240 single-token SSE events + [DONE].
	// User A (20 tok/s) opens 2 concurrent streams (e.g. via 2 API keys).
	// User B (40 tok/s) opens 1 concurrent stream.
	const totalEvents = 240
	var upstream bytes.Buffer
	for i := 0; i < totalEvents; i++ {
		upstream.Write(makeChatDeltaEvent("chatcmpl-1", fmt.Sprintf("w%d ", i)))
	}
	upstream.WriteString("data: [DONE]\n\n")
	payload := upstream.Bytes()

	type streamCapture struct {
		id              uint32
		pacer           *StreamPacer
		events          []timedBatch
		finished        bool
		doneInLastBatch bool
		allBytes        bytes.Buffer
	}

	start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	sched := NewScheduler()
	var currentSimTime time.Time

	makeStream := func(id uint32, rate uint64) *streamCapture {
		sc := &streamCapture{
			id:    id,
			pacer: NewStreamPacer(DefaultConfig(rate, ProtocolChatCompletions)),
		}
		sc.pacer.Push(payload, true)
		sched.Register(id, sc.pacer, func(batch []byte, endStream bool) error {
			sc.events = append(sc.events, timedBatch{
				at:        currentSimTime,
				data:      append([]byte(nil), batch...),
				endStream: endStream,
			})
			sc.allBytes.Write(batch)
			if endStream {
				sc.finished = true
				sc.doneInLastBatch = bytes.Contains(batch, []byte("data: [DONE]"))
			} else {
				require.NotContains(t, string(batch), "data: [DONE]", "terminal [DONE] must not be emitted before final batch")
			}
			return nil
		})
		return sc
	}

	userA1 := makeStream(1, 20)
	userA2 := makeStream(2, 20)
	userB1 := makeStream(3, 40)

	// Drive shared 100ms timer until all streams complete.
	for tick := 0; tick < 200 && sched.ActiveCount() > 0; tick++ {
		currentSimTime = start.Add(time.Duration(tick) * 100 * time.Millisecond)
		sched.Tick(currentSimTime)
	}

	require.Equal(t, 0, sched.ActiveCount())

	for _, tc := range []struct {
		name      string
		sc        *streamCapture
		minRate   float64
		maxRate   float64
		maxBurst1 float64 // max tokens in any 1s window
	}{
		{"userA-stream1-key1", userA1, 18, 22, 26},
		{"userA-stream2-key2", userA2, 18, 22, 26},
		{"userB-stream1", userB1, 36, 44, 52},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.True(t, tc.sc.finished)
			require.True(t, tc.sc.doneInLastBatch)

			// Verify every single token arrived in exact order.
			assembled := reassembleChatContent(tc.sc.allBytes.Bytes())
			require.Equal(t, totalEvents, CountText(assembled))

			// Compute sustained rate between first content batch and last content batch.
			var firstTime, lastTime time.Time
			firstTokens := 0
			totalTokens := 0
			type tokenPoint struct {
				at     time.Time
				tokens int
			}
			var points []tokenPoint
			for _, b := range tc.sc.events {
				toks := CountText(reassembleChatContent(b.data))
				if toks == 0 {
					continue
				}
				if firstTime.IsZero() {
					firstTime = b.at
					firstTokens = toks
				}
				lastTime = b.at
				totalTokens += toks
				points = append(points, tokenPoint{at: b.at, tokens: toks})
			}
			elapsed := lastTime.Sub(firstTime).Seconds()
			require.Greater(t, elapsed, 1.0)
			sustained := float64(totalTokens-firstTokens) / elapsed
			require.GreaterOrEqual(t, sustained, tc.minRate, "rate=%.2f", sustained)
			require.LessOrEqual(t, sustained, tc.maxRate, "rate=%.2f", sustained)

			// Check short-window (1s) burst cap.
			for i := range points {
				windowTokens := 0
				for j := i; j < len(points) && points[j].at.Sub(points[i].at) < time.Second; j++ {
					windowTokens += points[j].tokens
				}
				require.LessOrEqual(t, float64(windowTokens), tc.maxBurst1, "1s burst exceeded: %d", windowTokens)
			}
		})
	}
}

type timedBatch struct {
	at        time.Time
	data      []byte
	endStream bool
}

func TestSlowUpstreamForwardsImmediatelyWithoutExtraWait(t *testing.T) {
	// User limit is 20 tok/s, upstream sends 1 token every 200ms (5 tok/s).
	start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	p := NewStreamPacer(DefaultConfig(20, ProtocolChatCompletions))

	for i := 0; i < 20; i++ {
		now := start.Add(time.Duration(i) * 200 * time.Millisecond)
		ev := makeChatDeltaEvent("slow-1", fmt.Sprintf("tok%d ", i))
		p.Push(ev, false)
		batch, done := p.Drain(now)
		require.False(t, done)
		require.Equal(t, string(ev), string(batch), "slow upstream event %d must forward immediately", i)
		require.False(t, p.HasPending())
		require.Equal(t, 0, p.QueuedBytes())
	}

	p.Push([]byte("data: [DONE]\n\n"), true)
	batch, done := p.Drain(start.Add(20 * 200 * time.Millisecond))
	require.True(t, done)
	require.Equal(t, "data: [DONE]\n\n", string(batch))
}

func TestCancellationReleasesQueueWhileOtherStreamContinues(t *testing.T) {
	var upstream bytes.Buffer
	for i := 0; i < 100; i++ {
		upstream.Write(makeChatDeltaEvent("cancel-test", fmt.Sprintf("w%d ", i)))
	}
	upstream.WriteString("data: [DONE]\n\n")

	start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	sched := NewScheduler()

	p1 := NewStreamPacer(DefaultConfig(20, ProtocolChatCompletions))
	p2 := NewStreamPacer(DefaultConfig(20, ProtocolChatCompletions))
	p1.Push(upstream.Bytes(), true)
	p2.Push(upstream.Bytes(), true)

	var s1Out, s2Out bytes.Buffer
	s2Finished := false
	sched.Register(10, p1, func(batch []byte, endStream bool) error {
		s1Out.Write(batch)
		return nil
	})
	sched.Register(20, p2, func(batch []byte, endStream bool) error {
		s2Out.Write(batch)
		if endStream {
			s2Finished = true
		}
		return nil
	})

	// Advance 5 ticks so both have active backlogs.
	for tick := 0; tick < 5; tick++ {
		sched.Tick(start.Add(time.Duration(tick) * 100 * time.Millisecond))
	}
	require.Greater(t, p1.QueuedBytes(), 0)
	require.Greater(t, p2.QueuedBytes(), 0)

	// Cancel stream 1.
	sched.Cancel(10)
	require.True(t, p1.Cancelled())
	require.Equal(t, 0, p1.QueuedBytes())
	require.False(t, p1.HasPending())
	require.Equal(t, 1, sched.ActiveCount())
	s1LenAfterCancel := s1Out.Len()

	// Continue ticking: stream 1 receives nothing more, stream 2 finishes completely.
	for tick := 5; tick < 100 && sched.ActiveCount() > 0; tick++ {
		sched.Tick(start.Add(time.Duration(tick) * 100 * time.Millisecond))
	}
	require.Equal(t, s1LenAfterCancel, s1Out.Len())
	require.True(t, s2Finished)
	require.Equal(t, 0, sched.ActiveCount())
	require.Equal(t, 100, CountText(reassembleChatContent(s2Out.Bytes())))
}

func TestDeliverErrorAutoCancelsStream(t *testing.T) {
	p := NewStreamPacer(DefaultConfig(20, ProtocolChatCompletions))
	for i := 0; i < 20; i++ {
		p.Push(makeChatDeltaEvent("err-test", fmt.Sprintf("w%d ", i)), false)
	}
	p.Push([]byte("data: [DONE]\n\n"), true)

	sched := NewScheduler()
	sched.Register(99, p, func(batch []byte, endStream bool) error {
		return errors.New("stream reset by client")
	})
	sched.Tick(time.Now())
	require.True(t, p.Cancelled())
	require.Equal(t, 0, p.QueuedBytes())
	require.Equal(t, 0, sched.ActiveCount())
}

func TestProtocolAwareSplittingAndChunkSplitEquivalence(t *testing.T) {
	t.Run("chat_completions_content_reasoning_tool_args_and_heartbeats", func(t *testing.T) {
		longText := "The quick brown fox jumps over the lazy dog repeatedly in a single large SSE chunk."
		longArgs := `{"location":"San Francisco, CA","unit":"celsius","include_hourly":true,"days":7}`

		// Form A: one giant content chunk + heartbeat + giant tool_calls chunk + usage + [DONE]
		var formA bytes.Buffer
		formA.WriteString(": keep-alive\n\n")
		formA.WriteString(`data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":` + mustJSON(longText) + `},"finish_reason":null}]}` + "\n\n")
		formA.WriteString(`data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":` + mustJSON(longArgs) + `}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":42}}` + "\n\n")
		formA.WriteString("data: [DONE]\n\n")

		// Form B: same text and tool args split into tiny 3-byte deltas
		var formB bytes.Buffer
		formB.WriteString(": keep-alive\n\n")
		for i := 0; i < len(longText); i += 3 {
			end := min(i+3, len(longText))
			delta := map[string]any{"content": longText[i:end]}
			if i == 0 {
				delta["role"] = "assistant"
			}
			b, _ := json.Marshal(map[string]any{
				"id": "c1", "object": "chat.completion.chunk",
				"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": nil}},
			})
			formB.WriteString("data: " + string(b) + "\n\n")
		}
		for i := 0; i < len(longArgs); i += 3 {
			end := min(i+3, len(longArgs))
			tc := map[string]any{"index": 0, "function": map[string]any{"arguments": longArgs[i:end]}}
			if i == 0 {
				tc["id"] = "call_1"
				tc["type"] = "function"
				tc["function"].(map[string]any)["name"] = "get_weather"
			}
			var finish any
			if end == len(longArgs) {
				finish = "tool_calls"
			}
			chunk := map[string]any{
				"id": "c1", "object": "chat.completion.chunk",
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{"tool_calls": []any{tc}}, "finish_reason": finish}},
			}
			if end == len(longArgs) {
				chunk["usage"] = map[string]any{"prompt_tokens": 10, "completion_tokens": 42}
			}
			b, _ := json.Marshal(chunk)
			formB.WriteString("data: " + string(b) + "\n\n")
		}
		formB.WriteString("data: [DONE]\n\n")

		outA, tokensA, batchesA := drainAllAt100ms(formA.Bytes(), 20, ProtocolChatCompletions)
		outB, tokensB, batchesB := drainAllAt100ms(formB.Bytes(), 20, ProtocolChatCompletions)

		require.Greater(t, batchesA, 3, "oversized single chunk must be split and paced across multiple ticks")
		require.Greater(t, batchesB, 3)
		require.Equal(t, tokensA, tokensB, "different chunking splits must count identical total tokens")
		require.Equal(t, longText, reassembleChatContent(outA))
		require.Equal(t, longText, reassembleChatContent(outB))
		require.Equal(t, longArgs, reassembleChatToolArgs(outA))
		require.Equal(t, longArgs, reassembleChatToolArgs(outB))
		require.Contains(t, string(outA), ": keep-alive\n\n")
		require.Contains(t, string(outA), `"completion_tokens":42`)
		require.True(t, strings.HasSuffix(string(outA), "data: [DONE]\n\n"))
	})

	t.Run("openai_responses", func(t *testing.T) {
		longText := "Responses streaming output text that spans many tokens for smooth pacing."
		var sse bytes.Buffer
		sse.WriteString("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")
		sse.WriteString("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":" + mustJSON(longText) + "}\n\n")
		sse.WriteString("event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"text\":" + mustJSON(longText) + "}\n\n")
		sse.WriteString("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\"}}\n\n")

		out, _, batches := drainAllAt100ms(sse.Bytes(), 10, ProtocolResponses)
		require.Greater(t, batches, 3)

		var got strings.Builder
		var lastEvent string
		for _, ev := range parseAllEvents(out) {
			if ev.EventName != "" {
				lastEvent = ev.EventName
			}
			if ev.EventName == "response.output_text.delta" {
				got.WriteString(gjson.GetBytes(ev.Data, "delta").String())
			}
		}
		require.Equal(t, longText, got.String())
		require.Equal(t, "response.completed", lastEvent)
	})

	t.Run("anthropic_messages", func(t *testing.T) {
		longThinking := "Let me think step by step about this problem carefully."
		longText := "Here is the final concise answer from Claude Messages streaming."
		var sse bytes.Buffer
		sse.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":12,\"output_tokens\":0}}}\n\n")
		sse.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":" + mustJSON(longThinking) + "}}\n\n")
		sse.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":" + mustJSON(longText) + "}}\n\n")
		sse.WriteString("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":30}}\n\n")
		sse.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")

		out, _, batches := drainAllAt100ms(sse.Bytes(), 10, ProtocolMessages)
		require.Greater(t, batches, 4)

		var gotThinking, gotText strings.Builder
		var lastEvent string
		for _, ev := range parseAllEvents(out) {
			if ev.EventName != "" {
				lastEvent = ev.EventName
			}
			if ev.EventName == "content_block_delta" {
				switch gjson.GetBytes(ev.Data, "delta.type").String() {
				case "thinking_delta":
					gotThinking.WriteString(gjson.GetBytes(ev.Data, "delta.thinking").String())
				case "text_delta":
					gotText.WriteString(gjson.GetBytes(ev.Data, "delta.text").String())
				}
			}
		}
		require.Equal(t, longThinking, gotThinking.String())
		require.Equal(t, longText, gotText.String())
		require.Equal(t, "message_stop", lastEvent)
	})
}

func TestGatewayPacerBackpressureAndPassthrough(t *testing.T) {
	// Rate 0 = zero-overhead direct passthrough.
	gp := NewGatewayPacer()
	raw := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	require.Equal(t, raw, gp.HandleChunk(nil, nil, raw, false))
	require.Equal(t, 0, gp.Scheduler.ActiveCount())

	// Backpressure triggers DataStopIterationAndWatermark when buffer hits MaxBufferBytes,
	// and resumes via ResumeHttpResponse once drained below low-water mark.
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	resumed := false
	injected := 0
	gp.Hooks = WasmDeliverHooks{
		SetEffectiveContext: func(contextID uint32) error { return nil },
		InjectEncodedData: func(body []byte, endStream bool) error {
			injected += len(body)
			return nil
		},
		ResumeHttpResponse: func() error {
			resumed = true
			return nil
		},
		Now: func() time.Time { return now },
	}

	cfg := DefaultConfig(10, ProtocolChatCompletions)
	cfg.MaxBufferBytes = 256
	state := &GatewayStreamState{
		ContextID: 7,
		Pacer:     NewStreamPacer(cfg),
	}
	mockCtx := &stubStreamCtx{ctxID: 7}

	// First chunk drains initial allowance and leaves backlog.
	var burst bytes.Buffer
	for i := 0; i < 15; i++ {
		burst.Write(makeChatDeltaEvent("bp", fmt.Sprintf("word%d ", i)))
	}
	_ = gp.HandleChunk(mockCtx, state, burst.Bytes(), false)
	// Second chunk while allowance is 0 and buffer > 256 triggers watermark backpressure.
	_ = gp.HandleChunk(mockCtx, state, makeChatDeltaEvent("bp", "overflow "), false)
	require.True(t, state.Backpressured)
	require.Equal(t, types.DataStopIterationAndWatermark, mockCtx.action)

	// Advance ticks until buffer drains below low-water mark and resumes upstream.
	for i := 1; i <= 30 && !resumed; i++ {
		now = now.Add(100 * time.Millisecond)
		gp.Tick()
	}
	require.True(t, resumed, "backpressured stream must resume once below low-water mark")
	require.Greater(t, injected, 0)
}

type stubStreamCtx struct {
	ctxID  uint32
	action types.Action
	paused bool
}

func (s *stubStreamCtx) ContextID() uint32                          { return s.ctxID }
func (s *stubStreamCtx) SetStreamingResponseAction(a types.Action)  { s.action = a }
func (s *stubStreamCtx) NeedPauseStreamingResponse()                { s.paused = true }
func (s *stubStreamCtx) Scheme() string                             { return "" }
func (s *stubStreamCtx) Host() string                               { return "" }
func (s *stubStreamCtx) Path() string                               { return "" }
func (s *stubStreamCtx) Method() string                             { return "" }
func (s *stubStreamCtx) SetContext(string, interface{})             {}
func (s *stubStreamCtx) GetContext(string) interface{}              { return nil }
func (s *stubStreamCtx) GetBoolContext(string, bool) bool           { return false }
func (s *stubStreamCtx) GetStringContext(string, string) string     { return "" }
func (s *stubStreamCtx) GetByteSliceContext(string, []byte) []byte  { return nil }
func (s *stubStreamCtx) GetUserAttribute(string) interface{}        { return nil }
func (s *stubStreamCtx) SetUserAttribute(string, interface{})       {}
func (s *stubStreamCtx) SetUserAttributeMap(map[string]interface{}) {}
func (s *stubStreamCtx) GetUserAttributeMap() map[string]interface{} {
	return nil
}
func (s *stubStreamCtx) WriteUserAttributeToLog() error               { return nil }
func (s *stubStreamCtx) WriteUserAttributeToLogWithKey(string) error  { return nil }
func (s *stubStreamCtx) WriteUserAttributeToTrace() error             { return nil }
func (s *stubStreamCtx) DontReadRequestBody()                         {}
func (s *stubStreamCtx) DontReadResponseBody()                        {}
func (s *stubStreamCtx) BufferRequestBody()                           {}
func (s *stubStreamCtx) BufferResponseBody()                          {}
func (s *stubStreamCtx) PushBuffer([]byte)                            {}
func (s *stubStreamCtx) PopBuffer() []byte                            { return nil }
func (s *stubStreamCtx) BufferQueueSize() int                         { return 0 }
func (s *stubStreamCtx) DisableReroute()                              {}
func (s *stubStreamCtx) SetRequestBodyBufferLimit(uint32)             {}
func (s *stubStreamCtx) SetResponseBodyBufferLimit(uint32)            {}
func (s *stubStreamCtx) RouteCall(string, string, [][2]string, []byte, iface.RouteResponseCallback) error {
	return nil
}
func (s *stubStreamCtx) GetExecutionPhase() iface.HTTPExecutionPhase { return iface.EncodeData }
func (s *stubStreamCtx) HasRequestBody() bool                        { return false }
func (s *stubStreamCtx) HasResponseBody() bool                       { return true }
func (s *stubStreamCtx) IsWebsocket() bool                           { return false }
func (s *stubStreamCtx) IsBinaryRequestBody() bool                   { return false }
func (s *stubStreamCtx) IsBinaryResponseBody() bool                  { return false }

func drainAllAt100ms(raw []byte, rate uint64, proto Protocol) ([]byte, int, int) {
	start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	p := NewStreamPacer(DefaultConfig(rate, proto))
	p.Push(raw, true)
	var out bytes.Buffer
	batches := 0
	for tick := 0; tick < 500; tick++ {
		b, done := p.Drain(start.Add(time.Duration(tick) * 100 * time.Millisecond))
		if len(b) > 0 {
			out.Write(b)
			batches++
		}
		if done {
			break
		}
	}
	return out.Bytes(), p.TotalTokens(), batches
}

func parseAllEvents(raw []byte) []SSEEvent {
	var f sseFramer
	return f.Push(raw)
}

func reassembleChatContent(raw []byte) string {
	var b strings.Builder
	for _, ev := range parseAllEvents(raw) {
		if len(ev.Data) == 0 || bytes.Equal(bytes.TrimSpace(ev.Data), []byte("[DONE]")) {
			continue
		}
		b.WriteString(gjson.GetBytes(ev.Data, "choices.0.delta.content").String())
	}
	return b.String()
}

func reassembleChatToolArgs(raw []byte) string {
	var b strings.Builder
	for _, ev := range parseAllEvents(raw) {
		if len(ev.Data) == 0 || bytes.Equal(bytes.TrimSpace(ev.Data), []byte("[DONE]")) {
			continue
		}
		b.WriteString(gjson.GetBytes(ev.Data, "choices.0.delta.tool_calls.0.function.arguments").String())
	}
	return b.String()
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestGatewayPacerBackpressureTriggersEvenWhenSmallBatchFlushes(t *testing.T) {
	// Spec #2 regression: 20 tok/s, 512B high-water mark, 8 normal text events
	// arriving every 100ms for 12 batches.
	// Enforces Envoy's filter.h:1071 contract: InjectEncodedData MUST NEVER be
	// invoked from inside OnHttpResponseBody (HandleChunk); all backpressured
	// draining happens out-of-band in Tick(), and upstream resumes at low-water.
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	gp := NewGatewayPacer()
	var injected bytes.Buffer
	resumedCount := 0
	inBodyCallback := false
	gp.Hooks = WasmDeliverHooks{
		SetEffectiveContext: func(contextID uint32) error { return nil },
		InjectEncodedData: func(body []byte, endStream bool) error {
			require.False(t, inBodyCallback, "InjectEncodedData MUST NOT be called inside OnHttpResponseBody callback (Envoy filter.h:1071)")
			injected.Write(body)
			return nil
		},
		ResumeHttpResponse: func() error {
			require.False(t, inBodyCallback, "ResumeHttpResponse MUST NOT be called inside OnHttpResponseBody callback")
			resumedCount++
			return nil
		},
		Now: func() time.Time { return now },
	}

	cfg := DefaultConfig(20, ProtocolChatCompletions)
	cfg.MaxBufferBytes = 512
	state := &GatewayStreamState{
		ContextID: 42,
		Pacer:     NewStreamPacer(cfg),
	}
	mockCtx := &stubStreamCtx{ctxID: 42}

	makeBatch := func(batchIdx int) []byte {
		var buf bytes.Buffer
		for i := 0; i < 8; i++ {
			buf.Write(makeChatDeltaEvent("bp-steady", fmt.Sprintf("b%dw%d ", batchIdx, i)))
		}
		return buf.Bytes()
	}

	// Batch 0 at t=0: 8 events (~900B > 512B). Must pause without calling InjectEncodedData inside callback.
	inBodyCallback = true
	syncOut := gp.HandleChunk(mockCtx, state, makeBatch(0), false)
	inBodyCallback = false
	require.Equal(t, backpressureWatermarkProbe, syncOut, "when entering watermark backpressure, callback returns the 3-byte SSE comment probe to trip Envoy's watermark buffer")
	require.Equal(t, 0, injected.Len(), "InjectEncodedData must not run inside OnHttpResponseBody")
	require.True(t, state.Backpressured, "high-water mark must trigger when complete queued frames exceed MaxBufferBytes")
	require.Equal(t, types.DataStopIterationAndWatermark, mockCtx.action)
	require.Equal(t, 0, resumedCount)

	// Simulate 11 more batches: while backpressured, upstream is paused until
	// out-of-band ticks drain down to <= low-water (256B), then resumes.
	maxQueuedObserved := state.Pacer.QueuedBytes()
	batchesPushed := 1
	for step := 1; step <= 120 && batchesPushed < 12; step++ {
		now = now.Add(100 * time.Millisecond)
		if !state.Backpressured {
			inBodyCallback = true
			out := gp.HandleChunk(mockCtx, state, makeBatch(batchesPushed), false)
			inBodyCallback = false
			if len(out) > 0 {
				injected.Write(out)
			}
			batchesPushed++
			if q := state.Pacer.QueuedBytes(); q > maxQueuedObserved {
				maxQueuedObserved = q
			}
			require.True(t, state.Backpressured, "batch %d should re-trigger backpressure before unbounded growth", batchesPushed-1)
			require.Equal(t, types.DataStopIterationAndWatermark, mockCtx.action)
		} else {
			gp.Tick()
			if state.Pacer.QueuedFrameBytes() > cfg.MaxBufferBytes/2 {
				require.True(t, state.Backpressured, "must stay backpressured above low-water mark")
			}
		}
	}
	require.Equal(t, 12, batchesPushed, "all 12 batches should eventually be accepted after draining to low-water")
	require.GreaterOrEqual(t, resumedCount, 11, "upstream must resume once drained to low-water")
	require.Less(t, maxQueuedObserved, 2048, "queued bytes must remain bounded instead of growing to ~9KB")

	// Drain remaining frames and verify every single token arrived intact.
	inBodyCallback = true
	endOut := gp.HandleChunk(mockCtx, state, []byte("data: [DONE]\n\n"), true)
	inBodyCallback = false
	if len(endOut) > 0 {
		injected.Write(endOut)
	}
	for step := 0; step < 120 && !state.Pacer.Finished(); step++ {
		now = now.Add(100 * time.Millisecond)
		gp.Tick()
	}
	require.True(t, state.Pacer.Finished())
	require.Equal(t, 12*8, CountText(reassembleChatContent(injected.Bytes())))
}

func TestGatewayPacerIncompleteLargeEventDoesNotDeadlock(t *testing.T) {
	// Round-2 Spec #2 regression: delivering the first >2 MiB of a single
	// incomplete SSE event (no \n\n terminator yet) must NOT pause upstream
	// reading, because ticks have 0 complete events to emit and would deadlock.
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	gp := NewGatewayPacer()
	var downstream bytes.Buffer
	inBodyCallback := false
	resumedCount := 0
	gp.Hooks = WasmDeliverHooks{
		SetEffectiveContext: func(contextID uint32) error { return nil },
		InjectEncodedData: func(body []byte, endStream bool) error {
			require.False(t, inBodyCallback, "InjectEncodedData must never be called inside HandleChunk")
			downstream.Write(body)
			return nil
		},
		ResumeHttpResponse: func() error {
			resumedCount++
			return nil
		},
		Now: func() time.Time { return now },
	}

	cfg := DefaultConfig(500000, ProtocolChatCompletions)
	cfg.MaxBufferBytes = DefaultMaxBufferBytes // 2 MiB
	state := &GatewayStreamState{
		ContextID: 77,
		Pacer:     NewStreamPacer(cfg),
	}
	mockCtx := &stubStreamCtx{ctxID: 77}

	// Build a single SSE event whose prefix alone is >2 MiB without \n\n.
	largeWord := strings.Repeat("a", 2*1024*1024+128)
	part1 := []byte(`data: {"id":"big-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"` + largeWord)
	part2 := []byte(` tail"},"finish_reason":"stop"}]}` + "\n\n")

	inBodyCallback = true
	out1 := gp.HandleChunk(mockCtx, state, part1, false)
	inBodyCallback = false
	require.Empty(t, out1)
	require.False(t, state.Backpressured, "must NOT pause upstream when 0 complete events are queued")
	require.Equal(t, types.ActionContinue, mockCtx.action, "upstream must remain readable to deliver the rest of the event")

	// 100 ticks pass while waiting for the rest of the event: no deadlock, no panic.
	for i := 0; i < 100; i++ {
		now = now.Add(100 * time.Millisecond)
		gp.Tick()
	}
	require.False(t, state.Backpressured)

	// Remaining bytes + \n\n arrive -> event completes and is queued/drained cleanly.
	inBodyCallback = true
	out2 := gp.HandleChunk(mockCtx, state, part2, false)
	inBodyCallback = false
	if len(out2) > 0 {
		downstream.Write(out2)
	}
	// If the completed >2 MiB event triggered backpressure, ticks must drain it and resume.
	for i := 0; i < 200 && state.Backpressured; i++ {
		now = now.Add(100 * time.Millisecond)
		gp.Tick()
	}
	require.False(t, state.Backpressured, "backpressure after event completion must clear on ticks")

	inBodyCallback = true
	out3 := gp.HandleChunk(mockCtx, state, []byte("data: [DONE]\n\n"), true)
	inBodyCallback = false
	if len(out3) > 0 {
		downstream.Write(out3)
	}
	for i := 0; i < 200 && !state.Pacer.Finished(); i++ {
		now = now.Add(100 * time.Millisecond)
		gp.Tick()
	}
	require.True(t, state.Pacer.Finished())
	require.Equal(t, largeWord+" tail", reassembleChatContent(downstream.Bytes()))
	require.True(t, strings.HasSuffix(downstream.String(), "data: [DONE]\n\n"))
}

func TestHighRateLimit1000TokPerSecSustains300TokPerSecWithoutBacklog(t *testing.T) {
	// Round-2 Spec #3 regression: with 1,000 tok/s configured, an upstream
	// sending 30 single-token events every 100ms (300 tok/s) must deliver all
	// 300 tokens within 1 second with zero sustained backlog (previously capped
	// at 200 tok/s by a fixed burst cap of 20).
	start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	p := NewStreamPacer(DefaultConfig(1000, ProtocolChatCompletions))

	var delivered bytes.Buffer
	for step := 0; step < 10; step++ {
		now := start.Add(time.Duration(step) * 100 * time.Millisecond)
		var chunk bytes.Buffer
		for j := 0; j < 30; j++ {
			chunk.Write(makeChatDeltaEvent("fast-1k", fmt.Sprintf("t%d_%d ", step, j)))
		}
		p.Push(chunk.Bytes(), false)
		batch, done := p.Drain(now)
		require.False(t, done)
		delivered.Write(batch)
		require.Equal(t, 0, p.QueuedBytes(), "step %d must not accumulate backlog when upstream (300 tok/s) < limit (1000 tok/s)", step)
	}

	require.Equal(t, 300, CountText(reassembleChatContent(delivered.Bytes())))
}

func TestSplitSSEPreservesIDAndRetryMetadata(t *testing.T) {
	// Round-2 Spec #4 regression: splitting an SSE event carrying id: rsp-7
	// and retry: 1500 must preserve both metadata fields and reassembled text.
	t.Run("chat_completions", func(t *testing.T) {
		longText := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu"
		raw := []byte(
			"id: rsp-7\n" +
				"retry: 1500\n" +
				`data: {"id":"c-meta","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":` + mustJSON(longText) + `},"finish_reason":"stop"}]}` + "\n\n" +
				"data: [DONE]\n\n",
		)
		out, _, batches := drainAllAt100ms(raw, 20, ProtocolChatCompletions)
		require.Greater(t, batches, 2)

		events := parseAllEvents(out)
		var contentEvents []SSEEvent
		var lastEventID, lastRetry string
		for _, ev := range events {
			if ev.HasRetry {
				lastRetry = ev.Retry
			}
			if ev.HasID {
				lastEventID = ev.ID
			}
			if !bytes.Equal(bytes.TrimSpace(ev.Data), []byte("[DONE]")) {
				contentEvents = append(contentEvents, ev)
			}
		}
		require.Greater(t, len(contentEvents), 2, "event must be split into multiple pieces")
		require.True(t, contentEvents[0].HasRetry, "first split piece must carry retry metadata")
		require.Equal(t, "1500", lastRetry)
		require.True(t, contentEvents[len(contentEvents)-1].HasID, "last split piece must carry id metadata")
		require.Equal(t, "rsp-7", lastEventID)
		require.Equal(t, longText, reassembleChatContent(out))
		require.True(t, strings.HasSuffix(string(out), "data: [DONE]\n\n"))
	})

	t.Run("responses_with_sequence_number", func(t *testing.T) {
		longText := "one two three four five six seven eight nine ten eleven twelve"
		raw := []byte(
			"id: rsp-7\n" +
				"retry: 1500\n" +
				"event: response.output_text.delta\n" +
				`data: {"type":"response.output_text.delta","sequence_number":3,"delta":` + mustJSON(longText) + `}` + "\n\n" +
				"id: rsp-8\n" +
				"event: response.completed\n" +
				`data: {"type":"response.completed","sequence_number":4,"response":{"id":"resp_meta","status":"completed"}}` + "\n\n",
		)
		out, _, _ := drainAllAt100ms(raw, 20, ProtocolResponses)
		events := parseAllEvents(out)
		require.Greater(t, len(events), 3)

		var gotText strings.Builder
		var seenIDs []string
		var seenRetry string
		var prevSeq int64 = -1
		for _, ev := range events {
			if ev.HasRetry {
				seenRetry = ev.Retry
			}
			if ev.HasID {
				seenIDs = append(seenIDs, ev.ID)
			}
			seq := gjson.GetBytes(ev.Data, "sequence_number").Int()
			require.Greater(t, seq, prevSeq)
			prevSeq = seq
			if ev.EventName == "response.output_text.delta" {
				gotText.WriteString(gjson.GetBytes(ev.Data, "delta").String())
			}
		}
		require.Equal(t, "1500", seenRetry)
		require.Equal(t, []string{"rsp-7", "rsp-8"}, seenIDs)
		require.Equal(t, longText, gotText.String())
	})
}

func TestResponsesSplitSequenceNumberStrictlyMonotonic(t *testing.T) {
	// Spec #3 regression: splitting a Responses delta with sequence_number=7
	// must assign strictly monotonic sequence_numbers across all split pieces
	// AND all subsequent Responses events including response.completed.
	for _, proto := range []Protocol{ProtocolResponses, ProtocolAuto} {
		t.Run(string(proto), func(t *testing.T) {
			delta1 := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu "
			delta2 := "nu xi omicron pi rho sigma tau upsilon phi chi psi omega"

			var sse bytes.Buffer
			sse.WriteString("event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_seq\"}}\n\n")
			sse.WriteString("event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"sequence_number\":1,\"response\":{\"id\":\"resp_seq\"}}\n\n")
			sse.WriteString("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":7,\"output_index\":0,\"content_index\":0,\"delta\":" + mustJSON(delta1) + "}\n\n")
			sse.WriteString("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":8,\"output_index\":0,\"content_index\":0,\"delta\":" + mustJSON(delta2) + "}\n\n")
			sse.WriteString("event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"sequence_number\":9,\"text\":" + mustJSON(delta1+delta2) + "}\n\n")
			sse.WriteString("event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":10,\"response\":{\"id\":\"resp_seq\",\"status\":\"completed\"}}\n\n")

			out, _, batches := drainAllAt100ms(sse.Bytes(), 10, proto)
			require.Greater(t, batches, 4)

			events := parseAllEvents(out)
			require.Greater(t, len(events), 8, "delta events must have been split")

			var (
				prevSeq   int64 = -1
				gotText   strings.Builder
				lastEvent string
				seqList   []int64
			)
			for _, ev := range events {
				require.True(t, gjson.ValidBytes(ev.Data), "invalid JSON in split event: %s", string(ev.Data))
				seq := gjson.GetBytes(ev.Data, "sequence_number")
				require.True(t, seq.Exists() && seq.Type == gjson.Number, "missing sequence_number in %s", ev.EventName)
				seqVal := seq.Int()
				require.Greater(t, seqVal, prevSeq, "sequence_number must be strictly monotonic; got %d after %d (%v)", seqVal, prevSeq, seqList)
				prevSeq = seqVal
				seqList = append(seqList, seqVal)
				lastEvent = ev.EventName
				if ev.EventName == "response.output_text.delta" {
					gotText.WriteString(gjson.GetBytes(ev.Data, "delta").String())
				}
			}
			require.Equal(t, delta1+delta2, gotText.String())
			require.Equal(t, "response.completed", lastEvent)
		})
	}
}

func TestSplitSingleLargeFrameLinearAllocations(t *testing.T) {
	// Spec #4 regression: splitting a ~5 KB vs ~10 KB single Chat SSE frame at
	// 20 tok/s must scale linearly (~2x), not quadratically (~4x / 12.75 MB).
	buildFrame := func(approxBytes int) ([]byte, string) {
		var text strings.Builder
		for i := 0; text.Len() < approxBytes; i++ {
			fmt.Fprintf(&text, "word%d ", i)
		}
		s := text.String()
		raw := []byte(`data: {"id":"cache-replay-1","object":"chat.completion.chunk","created":1732150000,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":` + mustJSON(s) + `},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":1500}}` + "\n\n" + "data: [DONE]\n\n")
		return raw, s
	}

	frame5K, text5K := buildFrame(5000)
	frame10K, text10K := buildFrame(10000)

	// Verify semantic correctness on both frames first.
	drainAll := func(raw []byte) []byte {
		start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
		p := NewStreamPacer(DefaultConfig(20, ProtocolChatCompletions))
		p.Push(raw, true)
		var out bytes.Buffer
		for tick := 0; tick < 5000; tick++ {
			b, done := p.Drain(start.Add(time.Duration(tick) * 100 * time.Millisecond))
			if len(b) > 0 {
				out.Write(b)
			}
			if done {
				return out.Bytes()
			}
		}
		t.Fatalf("failed to drain frame within 5000 ticks")
		return nil
	}
	require.Equal(t, text5K, reassembleChatContent(drainAll(frame5K)))
	require.Equal(t, text10K, reassembleChatContent(drainAll(frame10K)))

	benchPush := func(frame []byte) testing.BenchmarkResult {
		return testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				p := NewStreamPacer(DefaultConfig(20, ProtocolChatCompletions))
				p.Push(frame, true)
			}
		})
	}

	res5K := benchPush(frame5K)
	res10K := benchPush(frame10K)
	bytes5K := res5K.AllocedBytesPerOp()
	bytes10K := res10K.AllocedBytesPerOp()
	ratio := float64(bytes10K) / float64(bytes5K)
	t.Logf("5KB (%dB): %d B/op, %d ns/op | 10KB (%dB): %d B/op, %d ns/op | ratio=%.2fx",
		len(frame5K), bytes5K, res5K.NsPerOp(), len(frame10K), bytes10K, res10K.NsPerOp(), ratio)

	require.Less(t, ratio, 2.6, "allocations must scale linearly (~2x), not quadratically (~4x): 5KB=%d B/op 10KB=%d B/op", bytes5K, bytes10K)
	require.Less(t, bytes10K, int64(2*1024*1024), "10KB frame split should allocate well under 2 MiB (was 12.75 MiB)")
}

func TestAppendJSONStringEscaping(t *testing.T) {
	samples := []string{
		"",
		"plain ascii 123",
		`quotes "and" \backslashes\`,
		"line1\nline2\r\ntab\there\b\f\x00\x1f",
		"你好世界 🚀 <script>&amp;</script>",
		"line\u2028para\u2029sep",
	}
	for _, s := range samples {
		encoded := appendJSONString(nil, s)
		var decoded string
		require.NoError(t, json.Unmarshal(encoded, &decoded), "invalid JSON for %q: %s", s, string(encoded))
		require.Equal(t, s, decoded)
	}
}

// envoyWatermarkSim faithfully models Envoy's ActiveStreamEncoderFilter +
// WatermarkBuffer state machine (filter_manager.cc:215-263, 1719-1728,
// 1904-1911, 2026-2043 & watermark_buffer.cc:119-161).
type envoyWatermarkSim struct {
	t                      *testing.T
	bufferLimit            uint32
	highWatermark          uint64
	lowWatermark           uint64
	aboveHighWatermark     bool
	encoderFilterStreaming bool
	stoppedSingleIteration bool
	observedEndStream      bool
	bufferedResponseData   bytes.Buffer
	upstreamReadDisabled   bool
	pauseTransitions       int
	resumeTransitions      int
	maxEnvoyBufferedBytes  int
	downstream             bytes.Buffer
	eofCount               int
}

func newEnvoyWatermarkSim(t *testing.T) *envoyWatermarkSim {
	t.Helper()
	return &envoyWatermarkSim{
		t:             t,
		bufferLimit:   1024 * 1024,
		highWatermark: 1024 * 1024,
		lowWatermark:  512 * 1024,
	}
}

func (s *envoyWatermarkSim) checkHighWatermark() {
	if s.highWatermark == 0 || uint64(s.bufferedResponseData.Len()) <= s.highWatermark {
		return
	}
	if !s.aboveHighWatermark {
		s.aboveHighWatermark = true
		if s.encoderFilterStreaming {
			s.upstreamReadDisabled = true
			s.pauseTransitions++
		} else {
			s.t.Fatalf("Envoy responseDataTooLarge with encoder_filters_streaming_=false -> 500 ResponsePayloadTooLarge")
		}
	}
}

func (s *envoyWatermarkSim) checkLowWatermark() {
	if !s.aboveHighWatermark || (s.highWatermark != 0 && uint64(s.bufferedResponseData.Len()) > s.lowWatermark) {
		return
	}
	s.aboveHighWatermark = false
	s.upstreamReadDisabled = false
	s.resumeTransitions++
}

func (s *envoyWatermarkSim) setBufferLimit(limit uint32) error {
	s.bufferLimit = limit
	s.highWatermark = uint64(limit)
	s.lowWatermark = uint64(limit) / 2
	s.checkHighWatermark()
	s.checkLowWatermark()
	return nil
}

func (s *envoyWatermarkSim) onFilterResponse(replaced []byte, action types.Action, endStream bool) {
	if endStream {
		s.observedEndStream = true
	}
	switch action {
	case types.ActionContinue:
		if s.stoppedSingleIteration {
			s.bufferedResponseData.Write(replaced)
			s.continueEncoding()
		} else {
			s.downstream.Write(replaced)
			if endStream {
				s.eofCount++
			}
		}
	case types.DataStopIterationAndWatermark:
		s.stoppedSingleIteration = true
		s.encoderFilterStreaming = true
		s.bufferedResponseData.Write(replaced)
		if s.bufferedResponseData.Len() > s.maxEnvoyBufferedBytes {
			s.maxEnvoyBufferedBytes = s.bufferedResponseData.Len()
		}
		s.checkHighWatermark()
	case types.DataStopIterationAndBuffer:
		s.stoppedSingleIteration = true
		s.encoderFilterStreaming = false
		s.bufferedResponseData.Write(replaced)
		if s.bufferedResponseData.Len() > s.maxEnvoyBufferedBytes {
			s.maxEnvoyBufferedBytes = s.bufferedResponseData.Len()
		}
		s.checkHighWatermark()
	case types.DataStopIterationNoBuffer:
		s.stoppedSingleIteration = true
	}
}

func (s *envoyWatermarkSim) injectEncodedData(body []byte, endStream bool) error {
	require.Equal(s.t, 0, s.eofCount, "no data may be injected after EOF")
	s.downstream.Write(body)
	if endStream {
		s.eofCount++
	}
	return nil
}

func (s *envoyWatermarkSim) continueEncoding() error {
	s.stoppedSingleIteration = false
	if s.bufferedResponseData.Len() > 0 {
		s.downstream.Write(s.bufferedResponseData.Bytes())
		s.bufferedResponseData.Reset()
		s.checkLowWatermark()
	}
	if s.observedEndStream {
		s.eofCount++
	}
	return nil
}

func TestEnvoyWatermarkBackpressurePauseResumeAndBoundedQueue(t *testing.T) {
	// Spec #2 (P1) regression: verifies real Envoy watermark pause at 2 MiB
	// high-water, resume at 1 MiB low-water, bounded Wasm + Envoy buffer peaks
	// when doubling upstream size (4 MiB vs 8 MiB), single large event, split
	// half-frame across chunks, and cancel during backlog.
	runBoundedBackpressure := func(totalUpstreamBytes int) (maxWasmQueue int, maxEnvoyBuf int, pauses int, resumes int) {
		sim := newEnvoyWatermarkSim(t)
		now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

		gp := NewGatewayPacer()
		gp.Hooks = WasmDeliverHooks{
			SetEffectiveContext:   func(uint32) error { return nil },
			InjectEncodedData:     sim.injectEncodedData,
			ResumeHttpResponse:    sim.continueEncoding,
			SetEncoderBufferLimit: sim.setBufferLimit,
			Now:                   func() time.Time { return now },
		}

		// Use 2 MiB default high-water / 1 MiB low-water at 2000 tok/s so the
		// simulation finishes quickly in unit test while exercising exact 2 MiB / 1 MiB thresholds.
		cfg := DefaultConfig(2000, ProtocolChatCompletions)
		require.Equal(t, DefaultMaxBufferBytes, cfg.MaxBufferBytes)
		state := &GatewayStreamState{
			ContextID: 42,
			Pacer:     NewStreamPacer(cfg),
		}
		mockCtx := &stubStreamCtx{ctxID: 42}

		var expectedText strings.Builder
		var upstream []byte
		idx := 0
		for len(upstream) < totalUpstreamBytes {
			tok := fmt.Sprintf("w%05d ", idx)
			expectedText.WriteString(tok)
			upstream = append(upstream, makeChatDeltaEvent("bp", tok)...)
			idx++
		}
		upstream = append(upstream, []byte("data: [DONE]\n\n")...)

		const chunkSize = 64 * 1024
		offset := 0
		for step := 0; step < 50000 && sim.eofCount == 0; step++ {
			// Upstream feeds chunks only while Envoy has NOT disabled upstream reads.
			for !sim.upstreamReadDisabled && offset < len(upstream) {
				end := offset + chunkSize
				endOfStream := false
				if end >= len(upstream) {
					end = len(upstream)
					endOfStream = true
				}
				chunk := upstream[offset:end]
				offset = end

				mockCtx.action = types.ActionContinue
				replaced := gp.HandleChunk(mockCtx, state, chunk, endOfStream)
				if q := state.Pacer.QueuedBytes(); q > maxWasmQueue {
					maxWasmQueue = q
				}
				sim.onFilterResponse(replaced, mockCtx.action, endOfStream)
			}
			now = now.Add(100 * time.Millisecond)
			gp.Tick()
		}

		require.Equal(t, 1, sim.eofCount, "terminal EOF must be delivered exactly once")
		require.Equal(t, expectedText.String(), reassembleChatContent(sim.downstream.Bytes()))
		require.Contains(t, sim.downstream.String(), "data: [DONE]\n\n")
		require.Greater(t, sim.pauseTransitions, 0, "must trigger Envoy high-watermark pause")
		require.Greater(t, sim.resumeTransitions, 0, "must trigger Envoy low-watermark resume")
		return maxWasmQueue, sim.maxEnvoyBufferedBytes, sim.pauseTransitions, sim.resumeTransitions
	}

	peak4M, envoy4M, pauses4M, resumes4M := runBoundedBackpressure(4 * 1024 * 1024)
	peak8M, envoy8M, pauses8M, resumes8M := runBoundedBackpressure(8 * 1024 * 1024)

	// Doubling upstream from 4 MiB to 8 MiB must keep Wasm queue peak bounded near 2 MiB + 1 chunk.
	maxAllowed := DefaultMaxBufferBytes + 256*1024
	require.LessOrEqual(t, peak4M, maxAllowed, "4 MiB stream Wasm queue must stay bounded near 2 MiB")
	require.LessOrEqual(t, peak8M, maxAllowed, "8 MiB stream Wasm queue must stay bounded near 2 MiB")
	require.Equal(t, len(backpressureWatermarkProbe), envoy4M, "Envoy buffer holds only 3-byte SSE probe")
	require.Equal(t, len(backpressureWatermarkProbe), envoy8M, "Envoy buffer holds only 3-byte SSE probe")
	require.Greater(t, pauses8M, pauses4M, "8 MiB stream should undergo more pause/resume cycles than 4 MiB")
	require.Equal(t, pauses4M, resumes4M)
	require.Equal(t, pauses8M, resumes8M)

	t.Run("split_half_frame_and_cancel_during_backlog", func(t *testing.T) {
		sim := newEnvoyWatermarkSim(t)
		now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
		gp := NewGatewayPacer()
		gp.Hooks = WasmDeliverHooks{
			SetEffectiveContext:   func(uint32) error { return nil },
			InjectEncodedData:     sim.injectEncodedData,
			ResumeHttpResponse:    sim.continueEncoding,
			SetEncoderBufferLimit: sim.setBufferLimit,
			Now:                   func() time.Time { return now },
		}
		cfg := DefaultConfig(20, ProtocolChatCompletions)
		cfg.MaxBufferBytes = 512
		state := &GatewayStreamState{ContextID: 99, Pacer: NewStreamPacer(cfg)}
		mockCtx := &stubStreamCtx{ctxID: 99}

		// Push > 512 bytes of complete events plus a half-frame cut mid-JSON.
		var buf bytes.Buffer
		for i := 0; i < 20; i++ {
			buf.Write(makeChatDeltaEvent("hf", fmt.Sprintf("t%02d ", i)))
		}
		half := makeChatDeltaEvent("hf", "tail ")
		buf.Write(half[:len(half)/2])

		replaced := gp.HandleChunk(mockCtx, state, buf.Bytes(), false)
		sim.onFilterResponse(replaced, mockCtx.action, false)
		require.True(t, state.Backpressured)
		require.True(t, sim.upstreamReadDisabled)

		// Cancel during backlog releases queue cleanly.
		gp.Cancel(state)
		require.Equal(t, 0, state.Pacer.QueuedBytes())
		require.Equal(t, 0, gp.Scheduler.ActiveCount())
		require.False(t, state.Backpressured)
	})
}

func TestNativeGeminiAndDashScopeSSEPacing(t *testing.T) {
	// Spec #3 (P1) regression: native Gemini (candidates[].content.parts[].text)
	// and native DashScope (output.choices[].message.content & output.text,
	// both incremental and cumulative modes) must obey per-stream rate limits.
	makeGeminiEvent := func(text string, finishReason string) []byte {
		if finishReason != "" {
			return []byte(fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":%s}]},"finishReason":%s}],"usageMetadata":{"candidatesTokenCount":120}}`+"\n\n", mustJSON(text), mustJSON(finishReason)))
		}
		return []byte(fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":%s}]}}]}`+"\n\n", mustJSON(text)))
	}
	makeDashScopeChoiceEvent := func(text string, finishReason string) []byte {
		return []byte(fmt.Sprintf(`data: {"output":{"choices":[{"finish_reason":%s,"message":{"role":"assistant","content":%s}}]},"request_id":"req-ds"}`+"\n\n", mustJSON(finishReason), mustJSON(text)))
	}
	makeDashScopeTextEvent := func(text string, finishReason string) []byte {
		return []byte(fmt.Sprintf(`data: {"output":{"text":%s,"finish_reason":%s},"request_id":"req-ds-txt"}`+"\n\n", mustJSON(text), mustJSON(finishReason)))
	}

	reassembleGemini := func(raw []byte) (string, string) {
		var sb strings.Builder
		var lastFinish string
		var f sseFramer
		for _, ev := range f.Push(raw) {
			if ev.IsComment || len(ev.Data) == 0 {
				continue
			}
			doc := gjson.ParseBytes(ev.Data)
			doc.Get("candidates").ForEach(func(_, c gjson.Result) bool {
				if fr := c.Get("finishReason").String(); fr != "" {
					lastFinish = fr
				}
				c.Get("content.parts").ForEach(func(_, p gjson.Result) bool {
					sb.WriteString(p.Get("text").String())
					return true
				})
				return true
			})
		}
		return sb.String(), lastFinish
	}

	reassembleDashScopeChoices := func(raw []byte, cumulative bool) (string, string) {
		var sb strings.Builder
		var lastText, lastFinish string
		var f sseFramer
		for _, ev := range f.Push(raw) {
			if ev.IsComment || len(ev.Data) == 0 {
				continue
			}
			doc := gjson.ParseBytes(ev.Data)
			c0 := doc.Get("output.choices.0")
			if fr := c0.Get("finish_reason").String(); fr != "" && fr != "null" {
				lastFinish = fr
			}
			txt := c0.Get("message.content").String()
			if cumulative {
				if txt != "" {
					require.True(t, strings.HasPrefix(txt, lastText), "cumulative snapshot %q must extend previous %q", txt, lastText)
					lastText = txt
				}
			} else {
				sb.WriteString(txt)
			}
		}
		if cumulative {
			return lastText, lastFinish
		}
		return sb.String(), lastFinish
	}

	runRateCheck := func(t *testing.T, raw []byte, rate uint64) ([]byte, float64) {
		t.Helper()
		start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
		p := NewStreamPacer(DefaultConfig(rate, ProtocolAuto))
		p.Push(raw, true)
		var out bytes.Buffer
		var firstEmit, lastEmit time.Time
		totalTokens := 0
		for tick := 0; tick < 5000; tick++ {
			now := start.Add(time.Duration(tick) * 100 * time.Millisecond)
			b, done := p.Drain(now)
			if len(b) > 0 {
				if firstEmit.IsZero() {
					firstEmit = now
				}
				lastEmit = now
				out.Write(b)
			}
			if done {
				totalTokens = p.TotalTokens()
				break
			}
		}
		require.True(t, p.Finished())
		elapsed := lastEmit.Sub(firstEmit).Seconds()
		require.Greater(t, elapsed, 0.0)
		return out.Bytes(), float64(totalTokens) / elapsed
	}

	t.Run("gemini_120_events_concurrent_20_and_40_tok_per_sec", func(t *testing.T) {
		var raw bytes.Buffer
		var expected strings.Builder
		for i := 0; i < 120; i++ {
			tok := fmt.Sprintf("g%03d ", i)
			expected.WriteString(tok)
			if i == 119 {
				raw.Write(makeGeminiEvent(tok, "STOP"))
			} else {
				raw.Write(makeGeminiEvent(tok, ""))
			}
		}

		// User A: 2 concurrent streams at 20 tok/s; User B: 1 stream at 40 tok/s.
		outA1, rateA1 := runRateCheck(t, raw.Bytes(), 20)
		outA2, rateA2 := runRateCheck(t, raw.Bytes(), 20)
		outB, rateB := runRateCheck(t, raw.Bytes(), 40)

		require.InDelta(t, 20.0, rateA1, 2.0)
		require.InDelta(t, 20.0, rateA2, 2.0)
		require.InDelta(t, 40.0, rateB, 4.0)

		for _, out := range [][]byte{outA1, outA2, outB} {
			got, fin := reassembleGemini(out)
			require.Equal(t, expected.String(), got)
			require.Equal(t, "STOP", fin)
		}
	})

	t.Run("dashscope_incremental_120_events_20_and_40_tok_per_sec", func(t *testing.T) {
		var raw bytes.Buffer
		var expected strings.Builder
		for i := 0; i < 120; i++ {
			tok := fmt.Sprintf("d%03d ", i)
			expected.WriteString(tok)
			raw.Write(makeDashScopeChoiceEvent(tok, "null"))
		}
		raw.Write(makeDashScopeChoiceEvent("", "stop"))

		outA1, rateA1 := runRateCheck(t, raw.Bytes(), 20)
		outA2, rateA2 := runRateCheck(t, raw.Bytes(), 20)
		outB, rateB := runRateCheck(t, raw.Bytes(), 40)

		require.InDelta(t, 20.0, rateA1, 2.0)
		require.InDelta(t, 20.0, rateA2, 2.0)
		require.InDelta(t, 40.0, rateB, 4.0)

		for _, out := range [][]byte{outA1, outA2, outB} {
			got, fin := reassembleDashScopeChoices(out, false)
			require.Equal(t, expected.String(), got)
			require.Equal(t, "stop", fin)
		}
	})

	t.Run("dashscope_cumulative_choices_and_split_preserves_cumulative_semantics", func(t *testing.T) {
		var raw bytes.Buffer
		var cumulative strings.Builder
		for i := 0; i < 60; i++ {
			cumulative.WriteString(fmt.Sprintf("c%02d ", i))
			raw.Write(makeDashScopeChoiceEvent(cumulative.String(), "null"))
		}
		// Add an oversized cumulative jump (30 tokens in one frame) that must be split
		// while preserving cumulative snapshots on every intermediate emitted frame!
		for i := 60; i < 90; i++ {
			cumulative.WriteString(fmt.Sprintf("c%02d ", i))
		}
		raw.Write(makeDashScopeChoiceEvent(cumulative.String(), "null"))
		// Terminal frame repeats the full cumulative snapshot with finish_reason="stop".
		raw.Write(makeDashScopeChoiceEvent(cumulative.String(), "stop"))

		out, measuredRate := runRateCheck(t, raw.Bytes(), 20)
		require.InDelta(t, 20.0, measuredRate, 2.5)
		got, fin := reassembleDashScopeChoices(out, true)
		require.Equal(t, cumulative.String(), got)
		require.Equal(t, "stop", fin)
	})

	t.Run("dashscope_output_text_cumulative", func(t *testing.T) {
		var raw bytes.Buffer
		var cumulative strings.Builder
		for i := 0; i < 60; i++ {
			cumulative.WriteString(fmt.Sprintf("tx%02d ", i))
			raw.Write(makeDashScopeTextEvent(cumulative.String(), "null"))
		}
		raw.Write(makeDashScopeTextEvent(cumulative.String(), "stop"))

		out, measuredRate := runRateCheck(t, raw.Bytes(), 20)
		require.InDelta(t, 20.0, measuredRate, 2.5)

		var lastText, lastFinish string
		var f sseFramer
		for _, ev := range f.Push(out) {
			if ev.IsComment || len(ev.Data) == 0 {
				continue
			}
			doc := gjson.ParseBytes(ev.Data)
			if fr := doc.Get("output.finish_reason").String(); fr != "" && fr != "null" {
				lastFinish = fr
			}
			txt := doc.Get("output.text").String()
			require.True(t, strings.HasPrefix(txt, lastText))
			lastText = txt
		}
		require.Equal(t, cumulative.String(), lastText)
		require.Equal(t, "stop", lastFinish)
	})
}

func TestStandaloneCRAndMixedLineEndingSSEFraming(t *testing.T) {
	// Spec #4 (P2) regression: standalone CR ("\r\r"), LF ("\n\n"), CRLF
	// ("\r\n\r\n"), mixed endings, and cross-chunk CRLF splits must terminate
	// SSE events and pace continuously even while the stream stays open.
	t.Run("standalone_cr_60_events_paced_while_open", func(t *testing.T) {
		start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
		p := NewStreamPacer(DefaultConfig(20, ProtocolAuto))

		var raw bytes.Buffer
		var expected strings.Builder
		for i := 0; i < 60; i++ {
			tok := fmt.Sprintf("cr%02d ", i)
			expected.WriteString(tok)
			fmt.Fprintf(&raw, "data: {\"id\":\"cr\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\r\r", mustJSON(tok))
		}

		// Push with endOfStream=false (connection stays OPEN!).
		p.Push(raw.Bytes(), false)
		require.Greater(t, p.QueuedFrameBytes(), 0, "events terminated by \\r\\r must be framed immediately while stream is open")

		var out bytes.Buffer
		var firstEmit, lastEmit time.Time
		for tick := 0; tick < 500; tick++ {
			now := start.Add(time.Duration(tick) * 100 * time.Millisecond)
			b, done := p.Drain(now)
			require.False(t, done, "stream is still open")
			if len(b) > 0 {
				if firstEmit.IsZero() {
					firstEmit = now
				}
				lastEmit = now
				out.Write(b)
			}
			if !p.HasQueuedFrames() {
				break
			}
		}

		require.False(t, p.HasQueuedFrames(), "all 60 events must drain while connection stays open")
		elapsed := lastEmit.Sub(firstEmit).Seconds()
		require.InDelta(t, 20.0, float64(p.TotalTokens())/elapsed, 2.5)

		// Now close stream with [DONE]\r\r.
		p.Push([]byte("data: [DONE]\r\r"), true)
		finalBatch, done := p.Drain(lastEmit.Add(100 * time.Millisecond))
		require.True(t, done)
		out.Write(finalBatch)

		// Reassemble via sseFramer (handles \r\r) and verify exact text + [DONE].
		var f sseFramer
		var got strings.Builder
		sawDone := false
		for _, ev := range f.Push(out.Bytes()) {
			if bytes.Equal(bytes.TrimSpace(ev.Data), []byte("[DONE]")) {
				sawDone = true
				continue
			}
			got.WriteString(gjson.GetBytes(ev.Data, "choices.0.delta.content").String())
		}
		require.Equal(t, expected.String(), got.String())
		require.True(t, sawDone)
	})

	t.Run("mixed_endings_and_cross_chunk_crlf_splits", func(t *testing.T) {
		chunks := [][]byte{
			[]byte("event: msg\rdata: {\"choices\":[{\"delta\":{\"content\":\"one \"}}]}\r"),
			[]byte("\r"), // completes \r\r
			[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"two \"}}]}\r"),
			[]byte("\n\r"), // completes line1 \r\n + blank line \r
			[]byte("\ndata: {\"choices\":[{\"delta\":{\"content\":\"three \"}}]}\n\n"), // leading \n swallowed as part of previous \r\n
			[]byte("id: 42\rdata: {\"choices\":[{\"delta\":{\"content\":\"four\"}}]}\r\n\n"),
			[]byte("data: [DONE]\r\r"),
		}
		var f sseFramer
		var got strings.Builder
		var sawID string
		var sawEvent string
		sawDone := false
		for _, c := range chunks {
			for _, ev := range f.Push(c) {
				require.False(t, ev.IsComment, "no spurious blank events should be emitted across split CRLF")
				if ev.EventName != "" {
					sawEvent = ev.EventName
				}
				if ev.HasID {
					sawID = ev.ID
				}
				if bytes.Equal(bytes.TrimSpace(ev.Data), []byte("[DONE]")) {
					sawDone = true
					continue
				}
				got.WriteString(gjson.GetBytes(ev.Data, "choices.0.delta.content").String())
			}
		}
		require.Equal(t, 0, f.BufferedBytes())
		require.Equal(t, "one two three four", got.String())
		require.Equal(t, "msg", sawEvent)
		require.Equal(t, "42", sawID)
		require.True(t, sawDone)
	})
}

func TestDashScopeExplicitIncrementalSharedPrefixNoDuplication(t *testing.T) {
	// Round-4 Spec #1 (P1): when DashScopeIncremental is explicitly true
	// (parameters.incremental_output=true), consecutive deltas that happen to
	// share an identical prefix must NEVER switch StreamPacer to cumulative
	// mode or duplicate prior text when splitting.
	delta1 := "Step 1: check "
	delta2 := "Step 1: check status alpha beta gamma delta epsilon zeta eta theta iota 123"
	require.Equal(t, 89, len(delta1)+len(delta2))
	require.True(t, strings.HasPrefix(delta2, delta1))

	var raw bytes.Buffer
	fmt.Fprintf(&raw, `data: {"output":{"choices":[{"finish_reason":"null","message":{"role":"assistant","content":%s}}]},"request_id":"req-inc-1"}`+"\n\n", mustJSON(delta1))
	fmt.Fprintf(&raw, `data: {"output":{"choices":[{"finish_reason":"null","message":{"role":"assistant","content":%s}}]},"request_id":"req-inc-1"}`+"\n\n", mustJSON(delta2))
	raw.WriteString(`data: {"output":{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":""}}]},"request_id":"req-inc-1"}` + "\n\n")

	inc := true
	cfg := DefaultConfig(20, ProtocolAuto)
	cfg.DashScopeIncremental = &inc
	p := NewStreamPacer(cfg)
	p.Push(raw.Bytes(), true)

	start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	for tick := 0; tick < 500; tick++ {
		b, done := p.Drain(start.Add(time.Duration(tick) * 100 * time.Millisecond))
		out.Write(b)
		if done {
			break
		}
	}
	require.True(t, p.Finished())

	var f sseFramer
	var reassembled strings.Builder
	var lastFinish string
	for _, ev := range f.Push(out.Bytes()) {
		if ev.IsComment || len(ev.Data) == 0 {
			continue
		}
		doc := gjson.ParseBytes(ev.Data)
		c0 := doc.Get("output.choices.0")
		if fr := c0.Get("finish_reason").String(); fr != "" && fr != "null" {
			lastFinish = fr
		}
		reassembled.WriteString(c0.Get("message.content").String())
	}
	require.Equal(t, delta1+delta2, reassembled.String())
	require.Equal(t, 89, len(reassembled.String()))
	require.Equal(t, "stop", lastFinish)
}

func TestDashScopeMixedTextAndToolCallsNotDuplicated(t *testing.T) {
	// Round-4 Spec #2 (P1): a native DashScope event containing both long text
	// and tool_calls must NEVER duplicate tool_calls across split text chunks.
	longText := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron pi rho sigma tau upsilon phi chi psi omega"

	runCase := func(t *testing.T, toolArgs string) {
		t.Helper()
		var raw bytes.Buffer
		fmt.Fprintf(
			&raw,
			`data: {"output":{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":%s,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":%s}}]}}]},"request_id":"req-tc-1"}`+"\n\n",
			mustJSON(longText),
			mustJSON(toolArgs),
		)

		inc := true
		cfg := DefaultConfig(20, ProtocolAuto)
		cfg.DashScopeIncremental = &inc
		p := NewStreamPacer(cfg)
		p.Push(raw.Bytes(), true)

		start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
		var out bytes.Buffer
		for tick := 0; tick < 500; tick++ {
			b, done := p.Drain(start.Add(time.Duration(tick) * 100 * time.Millisecond))
			out.Write(b)
			if done {
				break
			}
		}
		require.True(t, p.Finished())

		var f sseFramer
		var reassembled strings.Builder
		toolCallCount := 0
		var gotToolName, gotToolArgs, lastFinish string
		for _, ev := range f.Push(out.Bytes()) {
			if ev.IsComment || len(ev.Data) == 0 {
				continue
			}
			doc := gjson.ParseBytes(ev.Data)
			c0 := doc.Get("output.choices.0")
			if fr := c0.Get("finish_reason").String(); fr != "" && fr != "null" {
				lastFinish = fr
			}
			reassembled.WriteString(c0.Get("message.content").String())
			if tcs := c0.Get("message.tool_calls"); tcs.IsArray() {
				for _, tc := range tcs.Array() {
					toolCallCount++
					gotToolName = tc.Get("function.name").String()
					gotToolArgs = tc.Get("function.arguments").String()
				}
			}
		}
		require.Equal(t, 1, toolCallCount, "tool_call must appear exactly once, never duplicated across split chunks")
		require.Equal(t, "get_weather", gotToolName)
		require.Equal(t, toolArgs, gotToolArgs)
		require.Equal(t, longText, reassembled.String())
		require.Equal(t, "tool_calls", lastFinish)
		require.Greater(t, p.TotalTokens(), 20, "mixed event tokens must still be counted for pacing")
	}

	t.Run("with_arguments", func(t *testing.T) {
		runCase(t, `{"city":"Beijing","unit":"celsius"}`)
	})
	t.Run("with_empty_arguments", func(t *testing.T) {
		runCase(t, "")
	})
}
