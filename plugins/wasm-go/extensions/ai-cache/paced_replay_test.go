package main

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/ai/executionfacts"
	"github.com/higress-group/wasm-go/pkg/ai/protocol"
	"github.com/higress-group/wasm-go/pkg/ai/ssepacer"
	"github.com/higress-group/wasm-go/pkg/test"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestPacedLocalSSEReplaySplitsAndDripsWhilePreservingIdentityAndUsage(t *testing.T) {
	test.RunGoTest(t, func(t *testing.T) {
		rawCfg := nativeCacheExecutionConfig(t, true)
		host, status := test.NewTestHost(rawCfg)
		defer host.Reset()
		require.Equal(t, types.OnPluginStartStatusOK, status)

		// Install deterministic clock and capture paced injections.
		simNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
		var injectedBatches [][]byte
		var endStreamFlags []bool
		origHooks := aiCacheSSEPacer.Hooks
		t.Cleanup(func() { aiCacheSSEPacer.Hooks = origHooks })
		aiCacheSSEPacer.Hooks = ssepacer.WasmDeliverHooks{
			SetEffectiveContext: func(contextID uint32) error { return nil },
			InjectEncodedData: func(body []byte, endStream bool) error {
				injectedBatches = append(injectedBatches, append([]byte(nil), body...))
				endStreamFlags = append(endStreamFlags, endStream)
				return nil
			},
			ResumeHttpResponse: func() error { return nil },
			Now:                func() time.Time { return simNow },
		}

		reqBody := []byte(`{"model":"public-alias","stream":true,"messages":[{"role":"user","content":"tell me a long story"}]}`)
		headers := append(nativeCacheExecutionHeaders(true),
			[2]string{ssepacer.Header, "20"},
		)
		host.InitHttp()
		require.NoError(t, host.SetProperty([]string{ssepacer.Property}, []byte("20")))
		action := host.CallOnHttpRequestHeaders(headers)
		require.Equal(t, types.HeaderStopIteration, action)
		action = host.CallOnHttpRequestBody(reqBody)
		require.Equal(t, types.ActionPause, action)

		// Complete native registration via console lookup; upstream provider calls must stay 0.
		completeNativeCacheRegistration(t, host)

		// Build a cached record with a long single-chunk SSE answer (20+ words) and inflated historical usage.
		longAnswer := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron pi rho sigma tau upsilon"
		recordJSON := nativeCacheExecutionRecordWithAnswer(t, reqBody, longAnswer)
		host.CallOnRedisCall(0, test.CreateRedisRespString(recordJSON))

		// Verify local reply was sent with DeliveryBridgeHeader & current-delivery estimated usage, and 0 upstream sends.
		localResp := host.GetLocalResponse()
		require.NotNil(t, localResp)
		require.Equal(t, uint32(200), localResp.StatusCode)
		var hasBridge, hasReqID bool
		for _, h := range localResp.Headers {
			if strings.EqualFold(h[0], executionfacts.DeliveryBridgeHeader) && h[1] != "" {
				hasBridge = true
			}
			if strings.EqualFold(h[0], "x-request-id") && h[1] == nativeCacheOriginalCall {
				hasReqID = true
			}
		}
		require.True(t, hasBridge, "local paced replay must preserve DeliveryBridgeHeader")
		require.True(t, hasReqID, "local paced replay must preserve original call x-request-id")
		// Historical supplier usage (9007199254740993) must NOT appear in replayed body.
		require.NotContains(t, string(localResp.Data), "9007199254740993")

		// Now drive the response phase that Envoy runs for local replies:
		// Envoy's Utility::prepareLocalReply injects content-length matching the
		// unsplit local body before calling onHttpResponseHeaders.
		respHeaders := append([][2]string{{":status", "200"}, {"content-length", strconv.Itoa(len(localResp.Data))}}, localResp.Headers...)
		respAction := host.CallOnHttpResponseHeaders(respHeaders)
		require.Equal(t, types.ActionContinue, respAction)
		for _, h := range host.GetResponseHeaders() {
			require.NotEqual(t, "content-length", strings.ToLower(h[0]), "paced local SSE replay must remove stale content-length header")
		}
		bodyAction := host.CallOnHttpResponseBody(localResp.Data)
		require.Equal(t, types.DataStopIterationNoBuffer, bodyAction, "paced SSE cache replay must pause end_stream instead of dumping in one burst")
		require.Equal(t, 1, aiCacheSSEPacer.Scheduler.ActiveCount())

		// Advance 100ms ticks and verify multiple paced batches are emitted, with [DONE] only on the final batch.
		for tick := 0; tick < 50 && aiCacheSSEPacer.Scheduler.ActiveCount() > 0; tick++ {
			simNow = simNow.Add(100 * time.Millisecond)
			aiCacheSSEPacer.Tick()
		}
		require.Equal(t, 0, aiCacheSSEPacer.Scheduler.ActiveCount())
		require.Greater(t, len(injectedBatches), 3, "cached SSE answer must drip across multiple paced batches")

		var combined bytes.Buffer
		for i, batch := range injectedBatches {
			combined.Write(batch)
			isLast := i == len(injectedBatches)-1
			require.Equal(t, isLast, endStreamFlags[i], "endStream must be true only on the final batch")
			if !isLast {
				require.NotContains(t, string(batch), "data: [DONE]")
			}
		}
		require.Contains(t, string(injectedBatches[len(injectedBatches)-1]), "data: [DONE]")

		// Reassemble content from all paced SSE frames and confirm exact match.
		var reassembled strings.Builder
		for _, block := range strings.Split(combined.String(), "\n\n") {
			for _, line := range strings.Split(block, "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				payload := strings.TrimPrefix(line, "data: ")
				if payload == "[DONE]" {
					continue
				}
				reassembled.WriteString(gjson.Get(payload, "choices.0.delta.content").String())
			}
		}
		require.Equal(t, longAnswer, reassembled.String())
	})
}

func TestPacedLocalSSEReplayCancellationReleasesQueue(t *testing.T) {
	test.RunGoTest(t, func(t *testing.T) {
		rawCfg := nativeCacheExecutionConfig(t, true)
		host, status := test.NewTestHost(rawCfg)
		defer host.Reset()
		require.Equal(t, types.OnPluginStartStatusOK, status)

		reqBody := []byte(`{"model":"public-alias","stream":true,"messages":[{"role":"user","content":"cancel me"}]}`)
		headers := append(nativeCacheExecutionHeaders(true), [2]string{ssepacer.Header, "10"})
		host.InitHttp()
		require.NoError(t, host.SetProperty([]string{ssepacer.Property}, []byte("10")))
		host.CallOnHttpRequestHeaders(headers)
		host.CallOnHttpRequestBody(reqBody)
		completeNativeCacheRegistration(t, host)

		longAnswer := "one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen"
		recordJSON := nativeCacheExecutionRecordWithAnswer(t, reqBody, longAnswer)
		host.CallOnRedisCall(0, test.CreateRedisRespString(recordJSON))

		localResp := host.GetLocalResponse()
		require.NotNil(t, localResp)
		host.CallOnHttpResponseHeaders(localResp.Headers)
		bodyAction := host.CallOnHttpResponseBody(localResp.Data)
		require.Equal(t, types.DataStopIterationNoBuffer, bodyAction)
		require.Equal(t, 1, aiCacheSSEPacer.Scheduler.ActiveCount())

		// Client disconnects early -> OnHttpStreamDone must cancel and unregister pacer.
		host.CompleteHttp()
		require.Equal(t, 0, aiCacheSSEPacer.Scheduler.ActiveCount())
	})
}

func TestPacedLocalSSEReplayUnsetLimitPassesThroughWithoutPause(t *testing.T) {
	test.RunGoTest(t, func(t *testing.T) {
		rawCfg := nativeCacheExecutionConfig(t, true)
		host, status := test.NewTestHost(rawCfg)
		defer host.Reset()
		require.Equal(t, types.OnPluginStartStatusOK, status)

		reqBody := []byte(`{"model":"public-alias","stream":true,"messages":[{"role":"user","content":"no limit"}]}`)
		host.InitHttp()
		require.NoError(t, host.SetProperty([]string{ssepacer.Property}, []byte("0")))
		host.CallOnHttpRequestHeaders(nativeCacheExecutionHeaders(true))
		host.CallOnHttpRequestBody(reqBody)
		completeNativeCacheRegistration(t, host)

		longAnswer := "alpha beta gamma delta epsilon zeta eta theta iota kappa"
		recordJSON := nativeCacheExecutionRecordWithAnswer(t, reqBody, longAnswer)
		host.CallOnRedisCall(0, test.CreateRedisRespString(recordJSON))

		localResp := host.GetLocalResponse()
		require.NotNil(t, localResp)
		host.CallOnHttpResponseHeaders(localResp.Headers)
		bodyAction := host.CallOnHttpResponseBody(localResp.Data)
		require.Equal(t, types.ActionContinue, bodyAction, "unset limit must pass through without pausing")
		require.Equal(t, 0, aiCacheSSEPacer.Scheduler.ActiveCount())
	})
}

func nativeCacheExecutionRecordWithAnswer(t *testing.T, body []byte, answer string) string {
	t.Helper()
	adapter, _ := thinProtocolAdapterForKind(protocol.ProtocolChatCompletions)
	digest, err := adapter.BuildCacheDigest(protocol.RequestParseInput{Method: "POST", Path: "/native/custom-answer", Body: body})
	require.NoError(t, err)
	chunkJSON, err := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"index": 0, "delta": map[string]any{"content": answer}, "finish_reason": "stop"},
		},
	})
	require.NoError(t, err)
	respJSON, err := json.Marshal(map[string]any{
		"id":      "retained-source-id",
		"model":   "public-alias",
		"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": answer}, "finish_reason": "stop"}},
	})
	require.NoError(t, err)
	record := MaterializedReplayRecord{
		SchemaVersion: materializedRecordSchemaVersion, Tenant: nativeCacheTestCaller().TenantID, Consumer: nativeCacheTestCaller().PrincipalID,
		Route: nativeCacheTestRoute, Model: "public-alias", Protocol: protocol.ProtocolChatCompletions, CacheScope: "consumer",
		CachePolicyVersion: strconv.FormatInt(nativeCacheTestVersion, 10), RequestDigest: digest.Digest,
		SoftExpiresAt: time.Now().Unix() + 60, HardExpiresAt: time.Now().Unix() + 3600, FinishReason: "stop",
		Usage:            json.RawMessage(`{"prompt_tokens":9007199254740993,"completion_tokens":0,"total_tokens":9007199254740993}`),
		Response:         respJSON,
		StreamReplayable: true,
		StreamChunks:     []json.RawMessage{chunkJSON},
	}
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	return string(raw)
}
