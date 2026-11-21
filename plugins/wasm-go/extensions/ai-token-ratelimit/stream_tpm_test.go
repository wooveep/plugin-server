package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/ai/streamusage"
	"github.com/higress-group/wasm-go/pkg/test"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/resp"
)

func fastFlushGlobalConfig(t *testing.T, limit int64, flushMS int64) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"rule_name":                "ai-token-stream-test",
		"global_threshold":         map[string]any{"token_per_minute": limit},
		"redis":                    map[string]any{"service_name": "redis.static", "service_port": 6379, "timeout": 1000},
		"rejected_code":            429,
		"rejected_msg":             "Too many AI token requests",
		"stream_flush_interval_ms": flushMS,
	})
	require.NoError(t, err)
	return data
}

func extractRedisIncrements(t *testing.T, calls []proxytest.RedisCalloutAttribute) []int64 {
	t.Helper()
	deltas := make([]int64, 0, len(calls))
	for _, c := range calls {
		query, _, err := resp.NewReader(bytes.NewReader(c.Query)).ReadValue()
		require.NoError(t, err)
		args := query.Array()
		// EVAL script numkeys key1 ... threshold1 window1 added1 ...
		require.GreaterOrEqual(t, len(args), 7)
		added, err := strconv.ParseInt(args[len(args)-1].String(), 10, 64)
		require.NoError(t, err)
		deltas = append(deltas, added)
	}
	return deltas
}

func TestStreamingTPMGrowthBeforeTerminalFrame(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		cfg := fastFlushGlobalConfig(t, 1000, 50)
		host, status := test.NewTestHost(cfg)
		defer host.Reset()
		require.Equal(t, types.OnPluginStartStatusOK, status)

		require.Equal(t, types.HeaderStopAllIterationAndWatermark, host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "example.com"}, {":path", "/v1/chat/completions"}, {":method", "POST"},
		}))
		host.CallOnRedisCall(0, multiRuleResp([3]int{1000, 0, 60}))

		reqBody := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"Explain streaming token rate limiting in detail."}]}`)
		require.Equal(t, types.ActionContinue, host.CallOnHttpRequestBody(reqBody))
		// Request phase does not write to Redis yet so non-streaming JSON stays single-write.
		require.Empty(t, host.GetRedisCalloutAttributes())

		host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "text/event-stream"}})

		// First chunk arrives immediately (< 50ms flush interval): buffered, no Redis write yet.
		chunk1 := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Streaming token estimation allows \"}}]}\n\n")
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(chunk1, false))
		require.Empty(t, host.GetRedisCalloutAttributes())

		// Wait past flush interval; second chunk triggers mid-stream Redis flush before terminal frame.
		time.Sleep(65 * time.Millisecond)
		chunk2 := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"real time visibility before the stream finishes.\"}}]}\n\n")
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(chunk2, false))

		calls := host.GetRedisCalloutAttributes()
		require.Len(t, calls, 1, "must flush positive delta mid-stream after flush interval")
		deltas := extractRedisIncrements(t, calls)
		require.Greater(t, deltas[0], int64(10), "first mid-stream delta must include logical input + output")
		host.CallOnRedisCall(0, []byte(":1\r\n"))

		// More content arrives, then upstream pauses; periodic OnTick flushes the new delta without another chunk.
		chunk3 := []byte("data: {\"choices\":[{\"delta\":{\"content\":\" Even if upstream pauses, tick flushes.\"}}]}\n\n")
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(chunk3, false))
		require.Empty(t, host.GetRedisCalloutAttributes())

		time.Sleep(110 * time.Millisecond)
		host.Tick()
		calls = host.GetRedisCalloutAttributes()
		require.Len(t, calls, 1, "periodic OnTick must flush new positive delta")
		deltas2 := extractRedisIncrements(t, calls)
		require.Greater(t, deltas2[0], int64(0))
		host.CallOnRedisCall(0, []byte(":1\r\n"))

		// Terminal [DONE] with no new content adds 0 delta.
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte("data: [DONE]\n\n"), true))
		require.Empty(t, host.GetRedisCalloutAttributes())
		host.CompleteHttp()
	})
}

func TestEarlyDisconnectRetainsFlushedDeltaAndReleasesState(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		cfg := fastFlushGlobalConfig(t, 1000, 50)
		host, status := test.NewTestHost(cfg)
		defer host.Reset()
		require.Equal(t, types.OnPluginStartStatusOK, status)

		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "example.com"}, {":path", "/v1/chat/completions"}, {":method", "POST"},
		})
		host.CallOnRedisCall(0, multiRuleResp([3]int{1000, 0, 60}))
		host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "text/event-stream"}})

		// Content arrives: first chunk arms the flush window, wait past interval, second chunk flushes.
		chunk1 := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"First batch of \"}}]}\n\n")
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(chunk1, false))
		time.Sleep(65 * time.Millisecond)
		chunk2 := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"streamed tokens for early disconnect test.\"}}]}\n\n")
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(chunk2, false))
		calls := host.GetRedisCalloutAttributes()
		require.Len(t, calls, 1)
		flushed := extractRedisIncrements(t, calls)[0]
		require.Greater(t, flushed, int64(0))
		host.CallOnRedisCall(0, []byte(":1\r\n"))

		// Small tail chunk arrives within < 50ms, then client disconnects WITHOUT endOfStream.
		chunk3 := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"tail\"}}]}\n\n")
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(chunk3, false))
		require.Empty(t, host.GetRedisCalloutAttributes())

		// CompleteHttp triggers OnHttpStreamDone, releasing stream state while keeping already-flushed delta in Redis.
		host.CompleteHttp()

		// Subsequent ticks must not flush released stream.
		time.Sleep(110 * time.Millisecond)
		host.Tick()
		require.Empty(t, host.GetRedisCalloutAttributes())
	})
}

func TestConcurrentStreamsExceedLimitContinueAccumulating(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		// Verify Lua script no longer skips INCRBY when current > threshold.
		require.NotContains(t, MultiKeyResponsePhaseScript, "current <= threshold")
		require.Contains(t, MultiKeyResponsePhaseScript, "if added > 0 then")

		cfg := fastFlushGlobalConfig(t, 100, 50)
		host, status := test.NewTestHost(cfg)
		defer host.Reset()
		require.Equal(t, types.OnPluginStartStatusOK, status)

		// Simulated Redis counter for the 60s window.
		var redisCount int64
		const threshold int64 = 100

		// Admit 3 concurrent streams before any of them finishes (all see redisCount == 0).
		ctxIDs := make([]uint32, 3)
		for i := range ctxIDs {
			id := host.InitializeHttpContext()
			ctxIDs[i] = id
			require.Equal(t, types.HeaderStopAllIterationAndWatermark, host.CallOnRequestHeaders(id, [][2]string{
				{":authority", "example.com"}, {":path", "/v1/chat/completions"}, {":method", "POST"},
			}, false))
			calls := host.GetRedisCalloutAttributesFromContext(id)
			require.Len(t, calls, 1)
			host.CallOnRedisCallResponse(calls[0].CalloutID, 0, multiRuleResp([3]int{int(threshold), int(redisCount), 60}))
			require.Equal(t, types.ActionContinue, host.CallOnResponseHeaders(id, [][2]string{
				{":status", "200"}, {"content-type", "text/event-stream"},
			}, false))
		}

		// Each of the 3 admitted streams reports 60 tokens (total 180 > 100).
		for i, id := range ctxIDs {
			frame := []byte(`data: {"usage":{"prompt_tokens":20,"completion_tokens":40,"total_tokens":60}}` + "\n\n")
			require.Equal(t, types.ActionContinue, host.CallOnResponseBody(id, frame, true))
			calls := host.GetRedisCalloutAttributesFromContext(id)
			require.Len(t, calls, 1, "stream %d must flush its 60 tokens even after threshold is exceeded", i+1)
			delta := extractRedisIncrements(t, calls)[0]
			require.Equal(t, int64(60), delta)
			// Apply updated Lua script semantics: always INCRBY for admitted stream.
			redisCount += delta
			host.CallOnRedisCallResponse(calls[0].CalloutID, 0, []byte(":1\r\n"))
			host.CompleteHttpContext(id)
		}
		require.Equal(t, int64(180), redisCount, "all 3 concurrent streams must contribute to Redis (60 -> 120 -> 180)")

		// 4th request arrives when redisCount (180) > threshold (100): must be rejected with 429 and 0 delta.
		id4 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopAllIterationAndWatermark, host.CallOnRequestHeaders(id4, [][2]string{
			{":authority", "example.com"}, {":path", "/v1/chat/completions"}, {":method", "POST"},
		}, false))
		calls4 := host.GetRedisCalloutAttributesFromContext(id4)
		require.Len(t, calls4, 1)
		host.CallOnRedisCallResponse(calls4[0].CalloutID, 0, multiRuleResp([3]int{int(threshold), int(redisCount), 60}))

		localResp := host.GetSentLocalResponse(id4)
		require.NotNil(t, localResp)
		require.Equal(t, uint32(429), localResp.StatusCode)
		// Even if stream completes, 0 response-phase Redis writes occur.
		host.CompleteHttpContext(id4)
		require.Empty(t, host.GetRedisCalloutAttributesFromContext(id4))
	})
}

func TestWindowBoundaryCrossingAttributesDeltasToEachWindow(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		cfg := fastFlushGlobalConfig(t, 1000, 50)
		host := startResponseTest(t, cfg, "text/event-stream")
		defer host.Reset()

		// Simulate window 1 starting with 40 existing tokens and TTL 5s.
		window1 := int64(40)
		window2 := int64(0)

		// Window 1: stream produces 30 tokens and flushes after flush interval.
		frame0 := []byte("data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(frame0, false))
		time.Sleep(65 * time.Millisecond)
		frame1 := []byte("data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":20,\"total_tokens\":30}}\n\n")
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(frame1, false))
		calls := host.GetRedisCalloutAttributes()
		require.Len(t, calls, 1)
		d1 := extractRedisIncrements(t, calls)[0]
		require.Equal(t, int64(30), d1)
		window1 += d1
		host.CallOnRedisCall(0, []byte(":1\r\n"))

		// Window 1 expires (TTL reaches 0); stream continues in window 2 with +25 new tokens (total 55).
		time.Sleep(65 * time.Millisecond)
		frame2 := []byte("data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":45,\"total_tokens\":55}}\n\n")
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(frame2, true))
		calls = host.GetRedisCalloutAttributes()
		require.Len(t, calls, 1)
		d2 := extractRedisIncrements(t, calls)[0]
		require.Equal(t, int64(25), d2, "second window must receive only the positive delta arrived in window 2")
		window2 += d2
		host.CallOnRedisCall(0, []byte(":1\r\n"))

		require.Equal(t, int64(70), window1)
		require.Equal(t, int64(25), window2)
		host.CompleteHttp()
	})
}

func TestAnthropicMessagesSSECountsCacheWriteReadAndOutputOnce(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		// Case 1: Plain SSE fallback path without request body -> 300 + 100 + 600 + 50 = 1050.
		t.Run("plain-sse-fallback", func(t *testing.T) {
			cfg := fastFlushGlobalConfig(t, 10000, 50)
			host := startResponseTest(t, cfg, "text/event-stream")
			defer host.Reset()

			startEv := []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-3-7-sonnet\",\"usage\":{\"input_tokens\":300,\"cache_creation_input_tokens\":100,\"cache_read_input_tokens\":600,\"output_tokens\":1}}}\n\n")
			deltaText := []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello cached world\"}}\n\n")
			pingEv := []byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")
			msgDelta := []byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":50}}\n\n")
			stopEv := []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")

			require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(startEv, false))
			require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(deltaText, false))
			require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(pingEv, false))
			time.Sleep(65 * time.Millisecond)
			require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(msgDelta, false))
			calls := host.GetRedisCalloutAttributes()
			require.NotEmpty(t, calls, "must flush mid-stream before message_stop")
			var totalFlushed int64
			for _, d := range extractRedisIncrements(t, calls) {
				require.Greater(t, d, int64(0))
				totalFlushed += d
			}
			require.Equal(t, int64(1050), totalFlushed)
			for range calls {
				host.CallOnRedisCall(0, []byte(":1\r\n"))
			}

			// Terminal message_stop adds 0 extra delta.
			require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(stopEv, true))
			require.Empty(t, host.GetRedisCalloutAttributes())
			host.CompleteHttp()
		})

		// Case 2: Request body / logical input already included the cached prefix (1000);
		// provider reports 300 + 100 + 600 = 1000 -> cached prefix is NOT double-counted!
		t.Run("with-logical-input-no-double-count", func(t *testing.T) {
			cfg := fastFlushGlobalConfig(t, 10000, 1000)
			host, status := test.NewTestHost(cfg)
			defer host.Reset()
			require.Equal(t, types.OnPluginStartStatusOK, status)

			host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "example.com"}, {":path", "/v1/messages"}, {":method", "POST"},
			})
			host.CallOnRedisCall(0, multiRuleResp([3]int{10000, 0, 60}))
			// Pre-replacement logical input is 1000 tokens.
			require.NoError(t, host.SetProperty([]string{streamusage.LogicalInputProperty}, []byte("1000")))
			host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "text/event-stream"}})

			sse := strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"model":"claude-3-7-sonnet","usage":{"input_tokens":300,"cache_creation_input_tokens":100,"cache_read_input_tokens":600,"output_tokens":1}}}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":50}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``, ``,
			}, "\n")
			require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte(sse), true))
			assertResponseIncrement(t, host, 1050, 1)
			host.CompleteHttp()
		})
	})
}

func TestSSEHeartbeatCumulativeUsageAndTerminalFullTextDeduplication(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		cfg := fastFlushGlobalConfig(t, 1000, 50)
		host := startResponseTest(t, cfg, "text/event-stream")
		defer host.Reset()

		// Split an SSE event across two chunks + interleave heartbeat comments & ping.
		fullDelta := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello world from streaming responses API\"}\n\n"
		split := len(fullDelta) / 2
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte(": keep-alive\n\n"+fullDelta[:split]), false))
		require.Empty(t, host.GetRedisCalloutAttributes())

		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte(fullDelta[split:]), false))
		time.Sleep(65 * time.Millisecond)
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte("data: {\"type\":\"ping\"}\n\n"), false))
		calls := host.GetRedisCalloutAttributes()
		require.Len(t, calls, 1)
		firstDelta := extractRedisIncrements(t, calls)[0]
		require.Greater(t, firstDelta, int64(0))
		host.CallOnRedisCall(0, []byte(":1\r\n"))

		// Duplicate cumulative usage frames with same output count add 0 delta.
		time.Sleep(65 * time.Millisecond)
		dupUsage := fmt.Sprintf("data: {\"response\":{\"usage\":{\"input_tokens\":0,\"output_tokens\":%d}}}\n\n", firstDelta)
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte(dupUsage+dupUsage), false))
		require.Empty(t, host.GetRedisCalloutAttributes(), "duplicate cumulative usage must add 0 delta")

		// Terminal full-text frames echoing the exact same text add 0 delta.
		doneFrame := "data: {\"type\":\"response.output_text.done\",\"text\":\"Hello world from streaming responses API\"}\n\n"
		completedFrame := "data: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"Hello world from streaming responses API\"}]}],\"usage\":{\"input_tokens\":0,\"output_tokens\":" + strconv.FormatInt(firstDelta, 10) + "}}}\n\n"
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte(doneFrame+completedFrame), true))
		require.Empty(t, host.GetRedisCalloutAttributes(), "terminal full-text echoing already-counted output must add 0 delta")
		host.CompleteHttp()
	})
}

func TestStreamReadsRouterFilterStateAndPreservesLogicalInput(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		cfg := fastFlushGlobalConfig(t, 10000, 50)
		host := startResponseTest(t, cfg, "text/event-stream")
		defer host.Reset()

		// Simulate provider cache resource replacing a long prefix (2000 logical input tokens).
		require.NoError(t, host.SetProperty([]string{streamusage.LogicalInputProperty}, []byte("2000")))

		// Router publishes incremental stream observation before downstream pacing.
		obs0 := `{"version":"1","call_id":"call-router-1","model":"gemini-2.5-pro","input":"120","output":"10","observed_at_ms":1700000600100}`
		require.NoError(t, host.SetProperty([]string{streamusage.StreamProperty}, []byte(obs0)))
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte(": paced\n\n"), false))

		obs1 := `{"version":"1","call_id":"call-router-1","model":"gemini-2.5-pro","input":"120","output":"30","observed_at_ms":1700000601000}`
		require.NoError(t, host.SetProperty([]string{streamusage.StreamProperty}, []byte(obs1)))
		time.Sleep(65 * time.Millisecond)
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte(": paced\n\n"), false))

		calls := host.GetRedisCalloutAttributes()
		require.Len(t, calls, 1)
		// Preserves 2000 pre-replacement logical input + 30 output = 2030.
		require.Equal(t, int64(2030), extractRedisIncrements(t, calls)[0])
		host.CallOnRedisCall(0, []byte(":1\r\n"))

		// Next upstream chunk arrives with cumulative output 85 -> only +55 delta written.
		obs2 := `{"version":"1","call_id":"call-router-1","model":"gemini-2.5-pro","input":"120","output":"85","observed_at_ms":1700000602100}`
		require.NoError(t, host.SetProperty([]string{streamusage.StreamProperty}, []byte(obs2)))
		time.Sleep(65 * time.Millisecond)
		require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte(": paced\n\n"), true))

		calls = host.GetRedisCalloutAttributes()
		require.Len(t, calls, 1)
		require.Equal(t, int64(55), extractRedisIncrements(t, calls)[0])
		host.CallOnRedisCall(0, []byte(":1\r\n"))
		host.CompleteHttp()
	})
}

func TestStreamRequestFlushesKnownInputBeforeResponseHeaders(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		t.Run("tick-flushes-input-before-response-headers", func(t *testing.T) {
			cfg := fastFlushGlobalConfig(t, 1000, 50)
			host, status := test.NewTestHost(cfg)
			defer host.Reset()
			require.Equal(t, types.OnPluginStartStatusOK, status)

			require.Equal(t, types.HeaderStopAllIterationAndWatermark, host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "example.com"}, {":path", "/v1/chat/completions"}, {":method", "POST"},
			}))
			host.CallOnRedisCall(0, multiRuleResp([3]int{1000, 0, 60}))

			reqBody := []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"Explain streaming token rate limiting in detail before upstream response headers arrive."}]}`)
			require.Equal(t, types.ActionContinue, host.CallOnHttpRequestBody(reqBody))
			require.Empty(t, host.GetRedisCalloutAttributes(), "must not flush synchronously before flush interval elapses")

			// Review counterexample: 50ms flush interval, wait 115ms before response headers arrive.
			time.Sleep(115 * time.Millisecond)
			host.Tick()

			calls := host.GetRedisCalloutAttributes()
			require.Len(t, calls, 1, "must flush known input delta to Redis before upstream response headers arrive")
			inputDelta := extractRedisIncrements(t, calls)[0]
			require.Greater(t, inputDelta, int64(5))
			host.CallOnRedisCall(0, []byte(":1\r\n"))

			// Subsequent response headers + output only flush incremental output delta (no double-counting input).
			host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "text/event-stream"}})
			done := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Short answer.\"}}]}\n\ndata: [DONE]\n\n")
			require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(done, true))
			calls = host.GetRedisCalloutAttributes()
			require.Len(t, calls, 1)
			outputDelta := extractRedisIncrements(t, calls)[0]
			require.Greater(t, outputDelta, int64(0))
			require.Less(t, outputDelta, inputDelta)
			host.CallOnRedisCall(0, []byte(":1\r\n"))
			host.CompleteHttp()
		})

		t.Run("early-cancel-before-headers-flushes-known-input", func(t *testing.T) {
			cfg := fastFlushGlobalConfig(t, 1000, 50)
			host, status := test.NewTestHost(cfg)
			defer host.Reset()
			require.Equal(t, types.OnPluginStartStatusOK, status)

			require.Equal(t, types.HeaderStopAllIterationAndWatermark, host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "example.com"}, {":path", "/v1/chat/completions"}, {":method", "POST"},
			}))
			host.CallOnRedisCall(0, multiRuleResp([3]int{1000, 0, 60}))

			reqBody := []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"Cancel while waiting for upstream headers."}]}`)
			require.Equal(t, types.ActionContinue, host.CallOnHttpRequestBody(reqBody))
			require.Empty(t, host.GetRedisCalloutAttributes())

			// Client cancels before response headers and before any tick fires.
			host.CompleteHttp()
			calls := host.GetRedisCalloutAttributes()
			require.Len(t, calls, 1, "early cancel of stream:true request must flush unflushed known input")
			require.Greater(t, extractRedisIncrements(t, calls)[0], int64(0))
			host.CallOnRedisCall(0, []byte(":1\r\n"))

			// Subsequent ticks must not flush released stream.
			time.Sleep(115 * time.Millisecond)
			host.Tick()
			require.Empty(t, host.GetRedisCalloutAttributes())
		})

		t.Run("non-streaming-json-preserves-single-write", func(t *testing.T) {
			cfg := fastFlushGlobalConfig(t, 1000, 50)
			host, status := test.NewTestHost(cfg)
			defer host.Reset()
			require.Equal(t, types.OnPluginStartStatusOK, status)

			require.Equal(t, types.HeaderStopAllIterationAndWatermark, host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "example.com"}, {":path", "/v1/chat/completions"}, {":method", "POST"},
			}))
			host.CallOnRedisCall(0, multiRuleResp([3]int{1000, 0, 60}))

			reqBody := []byte(`{"model":"gpt-4o","stream":false,"messages":[{"role":"user","content":"Non-streaming JSON request."}]}`)
			require.Equal(t, types.ActionContinue, host.CallOnHttpRequestBody(reqBody))

			time.Sleep(115 * time.Millisecond)
			host.Tick()
			require.Empty(t, host.GetRedisCalloutAttributes(), "non-streaming JSON must not flush before response EOS")

			host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "application/json"}})
			respBody := []byte(`{"usage":{"prompt_tokens":10,"completion_tokens":15,"total_tokens":25}}`)
			require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(respBody, true))
			assertResponseIncrement(t, host, 25, 1)
			host.CompleteHttp()
		})
	})
}

type fakeEvalRedisClient struct {
	wrapper.RedisClient
	evalFn func(added int64, callback wrapper.RedisResponseCallback) error
}

func (f *fakeEvalRedisClient) Eval(_ string, _ int, _, args []interface{}, callback wrapper.RedisResponseCallback) error {
	added, _ := args[len(args)-1].(int64)
	return f.evalFn(added, callback)
}

func TestFlushDeltaRetriesDefiniteSendFailureAndAvoidsDoubleCountOnUnknownOutcome(t *testing.T) {
	rules := []MatchedRule{{key: "k1", count: 1000, window: 60}}
	t0 := time.Unix(1700000000, 0)

	t.Run("definite-send-failure-retains-unsent-delta", func(t *testing.T) {
		var sent []int64
		failSend := true
		client := &fakeEvalRedisClient{
			evalFn: func(added int64, callback wrapper.RedisResponseCallback) error {
				if failSend {
					return errors.New("dispatch failed: cluster unavailable")
				}
				sent = append(sent, added)
				if callback != nil {
					callback(resp.IntegerValue(1))
				}
				return nil
			},
		}

		s := newAdmittedStreamState(rules, client, 50*time.Millisecond)
		s.reportedOutput = 30
		s.flushDeltaAt(t0, true)
		require.Empty(t, sent)
		require.Equal(t, int64(0), s.committed, "definite send failure must not advance committed")

		// Redis recovers and +2 tokens arrive; next flush tick writes 32.
		failSend = false
		s.reportedOutput = 32
		s.flushDeltaAt(t0.Add(60*time.Millisecond), false)
		require.Equal(t, []int64{32}, sent)
		require.Equal(t, int64(32), s.committed)
	})

	t.Run("dispatched-unknown-outcome-does-not-double-count", func(t *testing.T) {
		var sent []int64
		client := &fakeEvalRedisClient{
			evalFn: func(added int64, callback wrapper.RedisResponseCallback) error {
				sent = append(sent, added)
				// Dispatched (err == nil), but outcome is unknown / async error callback.
				if len(sent) == 1 && callback != nil {
					callback(resp.ErrorValue(errors.New("ERR timeout")))
				}
				return nil
			},
		}

		s := newAdmittedStreamState(rules, client, 50*time.Millisecond)
		s.reportedOutput = 30
		s.flushDeltaAt(t0, true)
		require.Equal(t, []int64{30}, sent)
		require.Equal(t, int64(30), s.committed, "dispatched call must advance committed to avoid double-counting")

		// +2 tokens arrive; next flush tick writes only 2, not 32.
		s.reportedOutput = 32
		s.flushDeltaAt(t0.Add(60*time.Millisecond), false)
		require.Equal(t, []int64{30, 2}, sent)
		require.Equal(t, int64(32), s.committed)
	})
}

func TestSSEEventAssemblerHandlesSplitCRLFAndMixedLineEndings(t *testing.T) {
	runAssembler := func(chunks [][]byte) ([]string, int64) {
		var a sseEventAssembler
		s := newAdmittedStreamState(nil, nil, time.Second)
		var payloads []string
		for i, c := range chunks {
			a.push(c, i == len(chunks)-1, func(p []byte) {
				payloads = append(payloads, string(p))
				observeSSEPayload(s, p)
			})
		}
		return payloads, s.estimatedOutput
	}

	crlfStream := []byte(
		": keep-alive\r\n\r\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\"First chunk of streaming output \"}}]}\r\n\r\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\"Second chunk of streaming output.\"}}]}\r\n\r\n" +
			"data: [DONE]\r\n\r\n",
	)

	wantPayloads, wantTokens := runAssembler([][]byte{crlfStream})
	require.Len(t, wantPayloads, 2)
	require.Greater(t, wantTokens, int64(0))

	// Slice the CRLF stream at EVERY byte offset (including every \r/\n boundary).
	for split := 0; split <= len(crlfStream); split++ {
		gotPayloads, gotTokens := runAssembler([][]byte{crlfStream[:split], crlfStream[split:]})
		require.Equal(t, wantPayloads, gotPayloads, "mismatch at split offset %d", split)
		require.Equal(t, wantTokens, gotTokens, "token mismatch at split offset %d", split)
	}

	// Single-byte chunks across CRLF, LF, CR, and mixed line endings.
	variants := []struct {
		name string
		data []byte
	}{
		{"crlf-1byte", crlfStream},
		{"lf-1byte", bytes.ReplaceAll(crlfStream, []byte("\r\n"), []byte("\n"))},
		{"cr-1byte", bytes.ReplaceAll(crlfStream, []byte("\r\n"), []byte("\r"))},
		{"mixed-1byte", []byte(
			": keep-alive\r\n\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"First chunk of streaming output \"}}]}\n\r\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"Second chunk of streaming output.\"}}]}\r\r\n" +
				"data: [DONE]\r\r",
		)},
	}
	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			chunks := make([][]byte, len(tc.data))
			for i := range tc.data {
				chunks[i] = tc.data[i : i+1]
			}
			gotPayloads, gotTokens := runAssembler(chunks)
			require.Equal(t, wantPayloads, gotPayloads)
			require.Equal(t, wantTokens, gotTokens)
		})
	}
}

func TestPlainPassthroughSSEAttributesBurstToArrivalWindowUnderSlowPacing(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		// Build a realistic upstream plain passthrough SSE burst (~90+ output tokens)
		// that arrives all at once from upstream.
		var events []string
		for i := 0; i < 20; i++ {
			events = append(events, fmt.Sprintf(
				"data: {\"id\":\"chatcmpl-burst\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"word%02d streaming token burst \"}}]}\n\n",
				i,
			))
		}
		doneEvent := "data: [DONE]\n\n"
		fullBurst := []byte(strings.Join(events, "") + doneEvent)
		reqBody := []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"Generate a burst response for TPM window attribution."}]}`)

		// 1. Unlimited client: entire upstream burst passes straight through to ai-token-ratelimit in Window 1.
		var unlimitedWin1, unlimitedWin2 int64
		func() {
			cfg := fastFlushGlobalConfig(t, 10000, 50)
			host, status := test.NewTestHost(cfg)
			defer host.Reset()
			require.Equal(t, types.OnPluginStartStatusOK, status)

			require.Equal(t, types.HeaderStopAllIterationAndWatermark, host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "example.com"}, {":path", "/v1/chat/completions"}, {":method", "POST"},
			}))
			host.CallOnRedisCall(0, multiRuleResp([3]int{10000, 0, 60}))
			require.Equal(t, types.ActionContinue, host.CallOnHttpRequestBody(reqBody))
			host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "text/event-stream"}})

			require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(fullBurst, true))
			calls := host.GetRedisCalloutAttributes()
			require.Len(t, calls, 1)
			unlimitedWin1 = extractRedisIncrements(t, calls)[0]
			host.CallOnRedisCall(0, []byte(":1\r\n"))

			// Window 1 expires; stream is already done -> 0 in Window 2.
			host.CompleteHttp()
			require.Empty(t, host.GetRedisCalloutAttributes())
		}()
		require.Greater(t, unlimitedWin1, int64(80), "unlimited client must record the full burst in Window 1")

		// 2. 20 tok/s paced client: upstream delivers the exact same burst at t=0.
		// Pre-pacer plain SSE observer publishes cumulative output into streamusage.StreamProperty
		// at upstream arrival time, while downstream pacing only delivers 2 events initially and
		// delays the remaining 18 events + [DONE] until AFTER Window 1 expires.
		var pacedWin1, pacedWin2 int64
		func() {
			// Compute the exact output token count that pre-pacer plain SSE observer publishes at t=0.
			prePacerState := newAdmittedStreamState(nil, nil, time.Second)
			prePacerState.model = "gpt-4o"
			var a sseEventAssembler
			a.push(fullBurst, true, func(p []byte) { observeSSEPayload(prePacerState, p) })
			require.Greater(t, prePacerState.estimatedOutput, int64(60))

			cfg := fastFlushGlobalConfig(t, 10000, 50)
			host, status := test.NewTestHost(cfg)
			defer host.Reset()
			require.Equal(t, types.OnPluginStartStatusOK, status)

			require.Equal(t, types.HeaderStopAllIterationAndWatermark, host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "example.com"}, {":path", "/v1/chat/completions"}, {":method", "POST"},
			}))
			host.CallOnRedisCall(0, multiRuleResp([3]int{10000, 0, 60}))
			require.Equal(t, types.ActionContinue, host.CallOnHttpRequestBody(reqBody))
			host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "text/event-stream"}})

			// Upstream sends first 2 events at t=0: ai-proxy's pre-pacer observer writes partial
			// StreamProperty and downstream pacing releases those 2 events.
			firstPacedSlice := []byte(strings.Join(events[:2], ""))
			require.NoError(t, host.SetProperty([]string{streamusage.StreamProperty}, []byte(fmt.Sprintf(
				`{"version":"1","call_id":"plain-sse-paced","model":"gpt-4o","input":"0","output":"10","observed_at_ms":%d}`,
				time.Now().UnixMilli(),
			))))
			require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody(firstPacedSlice, false))
			require.Empty(t, host.GetRedisCalloutAttributes(), "within flush interval, buffered for tick")

			// Remaining 18 events arrive from upstream immediately at t=0: ai-proxy's pre-pacer
			// observer updates StreamProperty to the FULL burst, while downstream pacing holds
			// body delivery (NO CallOnHttpStreamingResponseBody arrives in ai-token-ratelimit).
			obsJSON := fmt.Sprintf(
				`{"version":"1","call_id":"plain-sse-paced","model":"gpt-4o","input":"0","output":"%d","observed_at_ms":%d}`,
				prePacerState.estimatedOutput,
				time.Now().UnixMilli(),
			)
			require.NoError(t, host.SetProperty([]string{streamusage.StreamProperty}, []byte(obsJSON)))

			// Still in Window 1: periodic OnTick fires while downstream pacer is holding the remaining
			// 18 events. OnTick must sync StreamProperty from the HTTP context via SetEffectiveContext
			// and flush the FULL burst into Window 1 (the upstream arrival window).
			time.Sleep(110 * time.Millisecond)
			host.Tick()
			calls := host.GetRedisCalloutAttributes()
			require.Len(t, calls, 1, "periodic OnTick must flush upstream-arrived burst into Window 1 even while pacer holds body")
			pacedWin1 = extractRedisIncrements(t, calls)[0]
			host.CallOnRedisCall(0, []byte(":1\r\n"))

			// Simulate Window 1 key expiry (TTL -> 0); now in Window 2, the 20 tok/s pacer drips out
			// the remaining 18 events + [DONE] to ai-token-ratelimit.
			time.Sleep(110 * time.Millisecond)
			for i := 2; i < len(events); i += 3 {
				end := min(i+3, len(events))
				require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte(strings.Join(events[i:end], "")), false))
			}
			require.Equal(t, types.ActionContinue, host.CallOnHttpStreamingResponseBody([]byte(doneEvent), true))
			for _, d := range extractRedisIncrements(t, host.GetRedisCalloutAttributes()) {
				pacedWin2 += d
			}
			host.CompleteHttp()
		}()

		require.Equal(t, unlimitedWin1, pacedWin1, "20 tok/s paced client must attribute the exact same burst to Window 1 as unlimited client")
		require.Zero(t, unlimitedWin2)
		require.Zero(t, pacedWin2, "post-expiry paced delivery of already-arrived upstream bytes must add 0 tokens to Window 2")
	})
}

func TestSSEEventAssemblerLargeBatchCompleteEventsAndOversizedRecovery(t *testing.T) {
	t.Run("279x15KB-single-batch-plus-1-normal", func(t *testing.T) {
		var a sseEventAssembler
		s := newAdmittedStreamState(nil, nil, time.Second)
		var parsedCount int

		// Each complete SSE event is >15 KiB; 279 * 15 KiB > 4 MiB maxSSEEventBufferBytes.
		padding := strings.Repeat("hello world ", 1280) // 15,360 bytes
		singleEvent := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", padding)
		require.Greater(t, len(singleEvent), 15*1024)

		var batch bytes.Buffer
		batch.Grow(279 * len(singleEvent))
		for i := 0; i < 279; i++ {
			batch.WriteString(singleEvent)
		}
		require.Greater(t, batch.Len(), maxSSEEventBufferBytes, "single callback batch must exceed 4 MiB")

		// Deliver all 279 complete events in a SINGLE callback.
		a.push(batch.Bytes(), false, func(p []byte) {
			parsedCount++
			observeSSEPayload(s, p)
		})
		require.Equal(t, 279, parsedCount, "all 279 complete events in >4 MiB batch must be parsed")

		// Follow with 1 normal event.
		normalEvent := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"final normal event\"}}]}\n\n")
		a.push(normalEvent, true, func(p []byte) {
			parsedCount++
			observeSSEPayload(s, p)
		})
		require.Equal(t, 280, parsedCount, "all 280 events (279 batch + 1 normal) must be parsed and counted")
		require.Greater(t, s.estimatedOutput, int64(280))
	})

	t.Run("oversized-single-incomplete-event-recovers-for-next-valid-event", func(t *testing.T) {
		var a sseEventAssembler
		var payloads []string

		// Single incomplete event > 4 MiB without blank line, terminated by \r\n\r\n,
		// followed by a valid normal event.
		oversized := make([]byte, maxSSEEventBufferBytes+1024)
		copy(oversized, []byte("data: "))
		for i := 6; i < len(oversized); i++ {
			oversized[i] = 'x'
		}
		oversized = append(oversized, '\r', '\n', '\r', '\n')
		validEvent := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"recovered cleanly\"}}]}\r\n\r\n")

		// Push oversized event in two chunks and valid event after boundary.
		a.push(oversized[:maxSSEEventBufferBytes+100], false, func(p []byte) {
			payloads = append(payloads, string(p))
		})
		a.push(append(oversized[maxSSEEventBufferBytes+100:], validEvent...), true, func(p []byte) {
			payloads = append(payloads, string(p))
		})

		require.Len(t, payloads, 1, "must discard only the oversized incomplete event and recover for subsequent valid event")
		require.Contains(t, payloads[0], "recovered cleanly")
	})
}
