package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/higress/plugins/wasm-go/extensions/ai-proxy/config"
	supplier "github.com/alibaba/higress/plugins/wasm-go/extensions/ai-proxy/provider"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/ai/balanceidentity"
	"github.com/higress-group/wasm-go/pkg/ai/bodybasis"
	"github.com/higress-group/wasm-go/pkg/ai/clientresponse"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func promptCacheLongDoc(label string) string {
	return strings.Repeat("ModelFusion prompt cache stable document "+label+" specification, architecture notes, and compliance guidance for explicit caching tests. ", 90)
}

func bailianBeijingChatFixture(t *testing.T, model string) map[string]interface{} {
	t.Helper()
	fixture := managedConfigFixture()
	fixture["provider"] = json.RawMessage(`{"type":"qwen","apiTokens":["controlled-upstream-key"],"qwenEnableCompatible":true,"qwenEnableSearch":false}`)
	release := fixture["_modelfusion_execution"].(managedRelease)
	release.Descriptor.UpstreamModel = model
	release.Descriptor.RegionEndpointRef = "cn-beijing"
	release.Descriptor.AdapterRef = "ai-proxy.native-text.v1:openai_chat:openai_chat"
	release.Descriptor.Transport.PathAdapterRef = release.Descriptor.AdapterRef
	release.Descriptor.Transport.Host = "dashscope.aliyuncs.com"
	release.Descriptor.Transport.SNI = "dashscope.aliyuncs.com"
	descRaw, err := json.Marshal(release.Descriptor)
	require.NoError(t, err)
	release.Descriptor.DescriptorDigest, err = managedDescriptorDigest(descRaw)
	require.NoError(t, err)
	fixture["_modelfusion_execution"] = release

	settings := fixture["managed_execution"].(managedSettings)
	settings.Authority = "dashscope.aliyuncs.com"
	settings.InputProtocol = managedProtocolChat
	settings.UpstreamProtocol = managedProtocolChat
	settings.UpstreamPath = "/compatible-mode/v1/chat/completions"
	settings.ResponseProfile = clientresponse.Qwen
	fixture["managed_execution"] = settings
	return fixture
}

func claudeMessagesFixture(t *testing.T, model string) map[string]interface{} {
	t.Helper()
	fixture := managedConfigFixture()
	fixture["provider"] = json.RawMessage(`{"type":"claude","apiTokens":["controlled-upstream-key"]}`)
	release := fixture["_modelfusion_execution"].(managedRelease)
	release.Descriptor.UpstreamModel = model
	release.Descriptor.RegionEndpointRef = "us-east-1"
	release.Descriptor.AdapterRef = "ai-proxy.native-text.v1:anthropic_messages:anthropic_messages"
	release.Descriptor.Transport.PathAdapterRef = release.Descriptor.AdapterRef
	release.Descriptor.Transport.Host = "api.anthropic.com"
	release.Descriptor.Transport.SNI = "api.anthropic.com"
	descRaw, err := json.Marshal(release.Descriptor)
	require.NoError(t, err)
	release.Descriptor.DescriptorDigest, err = managedDescriptorDigest(descRaw)
	require.NoError(t, err)
	fixture["_modelfusion_execution"] = release

	settings := fixture["managed_execution"].(managedSettings)
	settings.Authority = "api.anthropic.com"
	settings.InputProtocol = managedProtocolMessages
	settings.UpstreamProtocol = managedProtocolMessages
	settings.UpstreamPath = "/v1/messages"
	fixture["managed_execution"] = settings
	return fixture
}

func geminiManagedFixture(t *testing.T, model, accountID string) map[string]interface{} {
	return geminiManagedFixtureWithCredential(t, model, accountID, "credential-1", "controlled-upstream-key")
}

func geminiManagedFixtureWithCredential(t *testing.T, model, accountID, credRef, credValue string) map[string]interface{} {
	t.Helper()
	fixture := managedConfigFixture()
	fixture["provider"] = json.RawMessage(`{"type":"gemini","apiTokens":["` + credValue + `"]}`)
	release := fixture["_modelfusion_execution"].(managedRelease)
	release.Descriptor.UpstreamModel = model
	release.Descriptor.ProviderAccountID = accountID
	release.Descriptor.RegionEndpointRef = "global"
	release.Descriptor.AdapterRef = "ai-proxy.native-text.v1:openai_chat:openai_chat"
	release.Descriptor.Transport.PathAdapterRef = release.Descriptor.AdapterRef
	release.Descriptor.Transport.Host = "generativelanguage.googleapis.com"
	release.Descriptor.Transport.SNI = "generativelanguage.googleapis.com"
	release.CredentialRef = credRef
	descRaw, err := json.Marshal(release.Descriptor)
	require.NoError(t, err)
	release.Descriptor.DescriptorDigest, err = managedDescriptorDigest(descRaw)
	require.NoError(t, err)
	fixture["_modelfusion_execution"] = release

	settings := fixture["managed_execution"].(managedSettings)
	settings.Authority = "generativelanguage.googleapis.com"
	settings.InputProtocol = managedProtocolChat
	settings.UpstreamProtocol = managedProtocolChat
	settings.UpstreamPath = "/v1beta/models/" + model + ":generateContent"
	settings.CredentialValue = credValue
	fixture["managed_execution"] = settings
	return fixture
}

func bailianBeijingResponsesFixture(t *testing.T, model string) map[string]interface{} {
	t.Helper()
	fixture := managedConfigFixture()
	fixture["provider"] = json.RawMessage(`{"type":"qwen","apiTokens":["controlled-upstream-key"],"qwenEnableCompatible":true,"qwenEnableSearch":false}`)
	release := fixture["_modelfusion_execution"].(managedRelease)
	release.Descriptor.UpstreamModel = model
	release.Descriptor.RegionEndpointRef = "cn-beijing"
	release.Descriptor.AdapterRef = "ai-proxy.native-text.v1:openai_responses:openai_responses"
	release.Descriptor.Transport.PathAdapterRef = release.Descriptor.AdapterRef
	release.Descriptor.Transport.Host = "dashscope.aliyuncs.com"
	release.Descriptor.Transport.SNI = "dashscope.aliyuncs.com"
	descRaw, err := json.Marshal(release.Descriptor)
	require.NoError(t, err)
	release.Descriptor.DescriptorDigest, err = managedDescriptorDigest(descRaw)
	require.NoError(t, err)
	fixture["_modelfusion_execution"] = release

	settings := fixture["managed_execution"].(managedSettings)
	settings.Authority = "dashscope.aliyuncs.com"
	settings.InputProtocol = managedProtocolResponses
	settings.UpstreamProtocol = managedProtocolResponses
	settings.UpstreamPath = "/compatible-mode/v1/responses"
	settings.ResponseProfile = clientresponse.Qwen
	fixture["managed_execution"] = settings
	return fixture
}

func respondPromptCacheRedisMiss(t *testing.T, h *managedHost) {
	t.Helper()
	lookups := h.host.GetRedisCalloutAttributesFromContext(h.id)
	require.Len(t, lookups, 1, "expected Redis GET lookup for Gemini prompt cache on cold miss")
	h.host.CallOnRedisCallResponse(lookups[0].CalloutID, 0, []byte("$-1\r\n"))
}

func startManagedWithIdentity(t *testing.T, h *managedHost, original, mapped []byte, tenantID, principalID string) {
	t.Helper()
	basis, err := bodybasis.Capture(original)
	require.NoError(t, err)
	headers := [][2]string{
		{":method", "POST"},
		{":path", "/v1/chat/completions"},
		{":authority", "gateway.example"},
		{"content-type", "application/json"},
		{managedCallHeader, "50000000-0000-0000-0000-000000000001"},
		{managedAdmissionReleaseHeader, "release-1"},
		{managedAdmissionOccurredHeader, "2026-10-27T10:00:00Z"},
	}
	headers = append(headers, balanceidentity.Snapshot{
		AccountID:            "10000000-0000-0000-0000-000000000001",
		APIKeyID:             "20000000-0000-0000-0000-000000000001",
		CredentialGeneration: "1",
		TenantID:             tenantID,
		PrincipalID:          principalID,
	}.Headers()...)
	headers = append(headers, basis.Headers()...)
	require.Equal(t, types.HeaderStopIteration, h.host.CallOnRequestHeaders(h.id, headers, false))
	require.Equal(t, types.ActionPause, h.host.CallOnRequestBody(h.id, mapped, true))
}

func TestPromptCache_BailianBeijingColdWarmAndNegatives_SyncAndSSE(t *testing.T) {
	doc := promptCacheLongDoc("bailian-d1")
	for _, streaming := range []bool{false, true} {
		mode := "sync"
		if streaming {
			mode = "sse"
		}
		t.Run("cold_"+mode, func(t *testing.T) {
			h1 := newManagedHost(t, bailianBeijingChatFixture(t, "qwen-plus"))
			orig1, _ := json.Marshal(map[string]any{
				"model": "public-model", "stream": streaming,
				"messages": []map[string]any{
					{"role": "system", "content": doc},
					{"role": "user", "content": "Q1: summarize section 1"},
				},
			})
			mapped1, _ := json.Marshal(map[string]any{
				"model": "qwen-plus", "stream": streaming,
				"messages": []map[string]any{
					{"role": "system", "content": doc},
					{"role": "user", "content": "Q1: summarize section 1"},
				},
			})
			h1.start(t, orig1, mapped1)

			callouts1 := h1.host.GetCalloutAttributesFromContext(h1.id)
			require.Len(t, callouts1, 1)
			sent1 := callouts1[0].Body
			require.Equal(t, "ephemeral", gjson.GetBytes(sent1, "messages.0.content.0.cache_control.type").String())
			require.False(t, gjson.GetBytes(sent1, "messages.1.cache_control").Exists())
			require.Equal(t, "Q1: summarize section 1", gjson.GetBytes(sent1, "messages.1.content").String())

			state1 := h1.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState)
			require.Equal(t, managedCacheExplicit, state1.cacheMode)

			if streaming {
				h1.response(t, [][2]string{{":status", "200"}, {"content-type", "text/event-stream"}}, []byte(
					"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen-plus\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"A1\"},\"finish_reason\":\"stop\"}]}\n\n"+
						"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen-plus\",\"choices\":[],\"usage\":{\"prompt_tokens\":2200,\"completion_tokens\":20,\"prompt_tokens_details\":{\"cached_tokens\":0,\"cache_creation_input_tokens\":2123}}}\n\n"+
						"data: [DONE]\n\n"))
			} else {
				h1.response(t, [][2]string{{":status", "200"}, {"content-type", "application/json"}}, []byte(
					`{"id":"c1","object":"chat.completion","model":"qwen-plus","choices":[{"index":0,"message":{"role":"assistant","content":"A1"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2200,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":0,"cache_creation_input_tokens":2123}}}`))
			}
			require.NotNil(t, state1.lastAttempt)
			require.Equal(t, "2123", state1.lastAttempt.Envelope().Usage.Quantities["cache_write"])
		})

		t.Run("warm_"+mode, func(t *testing.T) {
			h2 := newManagedHost(t, bailianBeijingChatFixture(t, "qwen-plus"))
			orig2, _ := json.Marshal(map[string]any{
				"model": "public-model", "stream": streaming,
				"messages": []map[string]any{
					{"role": "system", "content": doc},
					{"role": "user", "content": "Q2: summarize section 2"},
				},
			})
			mapped2, _ := json.Marshal(map[string]any{
				"model": "qwen-plus", "stream": streaming,
				"messages": []map[string]any{
					{"role": "system", "content": doc},
					{"role": "user", "content": "Q2: summarize section 2"},
				},
			})
			h2.start(t, orig2, mapped2)

			callouts2 := h2.host.GetCalloutAttributesFromContext(h2.id)
			require.Len(t, callouts2, 1)
			require.Equal(t, "ephemeral", gjson.GetBytes(callouts2[0].Body, "messages.0.content.0.cache_control.type").String())
			state2 := h2.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState)
			require.Equal(t, managedCacheExplicit, state2.cacheMode)

			if streaming {
				h2.response(t, [][2]string{{":status", "200"}, {"content-type", "text/event-stream"}}, []byte(
					"data: {\"id\":\"c2\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen-plus\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"A2\"},\"finish_reason\":\"stop\"}]}\n\n"+
						"data: {\"id\":\"c2\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen-plus\",\"choices\":[],\"usage\":{\"prompt_tokens\":2205,\"completion_tokens\":25,\"prompt_tokens_details\":{\"cached_tokens\":2123,\"cache_creation_input_tokens\":0}}}\n\n"+
						"data: [DONE]\n\n"))
			} else {
				h2.response(t, [][2]string{{":status", "200"}, {"content-type", "application/json"}}, []byte(
					`{"id":"c2","object":"chat.completion","model":"qwen-plus","choices":[{"index":0,"message":{"role":"assistant","content":"A2"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2205,"completion_tokens":25,"prompt_tokens_details":{"cached_tokens":2123,"cache_creation_input_tokens":0}}}`))
			}
			require.NotNil(t, state2.lastAttempt)
			require.Equal(t, "2123", state2.lastAttempt.Envelope().Usage.Quantities["cache_hit"])
			require.Equal(t, "0", state2.lastAttempt.Envelope().Usage.Quantities["cache_write"])
			require.Equal(t, string(managedCacheExplicit), state2.lastAttempt.Envelope().Usage.Quantities["cache_read_mode"])
		})
	}

	t.Run("negative_short_prefix", func(t *testing.T) {
		hShort := newManagedHost(t, bailianBeijingChatFixture(t, "qwen-plus"))
		origShort := []byte(`{"model":"public-model","messages":[{"role":"system","content":"short"},{"role":"user","content":"hi"}]}`)
		mappedShort := []byte(`{"model":"qwen-plus","messages":[{"role":"system","content":"short"},{"role":"user","content":"hi"}]}`)
		hShort.start(t, origShort, mappedShort)
		callouts := hShort.host.GetCalloutAttributesFromContext(hShort.id)
		require.Len(t, callouts, 1)
		require.False(t, strings.Contains(string(callouts[0].Body), "cache_control"))
		require.Equal(t, managedCacheImplicit, hShort.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).cacheMode)
	})

	t.Run("negative_dynamic_only", func(t *testing.T) {
		hDyn := newManagedHost(t, bailianBeijingChatFixture(t, "qwen-plus"))
		origDyn := []byte(`{"model":"public-model","messages":[{"role":"user","content":"only question"}]}`)
		mappedDyn := []byte(`{"model":"qwen-plus","messages":[{"role":"user","content":"only question"}]}`)
		hDyn.start(t, origDyn, mappedDyn)
		calloutsDyn := hDyn.host.GetCalloutAttributesFromContext(hDyn.id)
		require.Len(t, calloutsDyn, 1)
		require.False(t, strings.Contains(string(calloutsDyn[0].Body), "cache_control"))
	})

	t.Run("negative_implicit_only_openai", func(t *testing.T) {
		hOpenAI := newManagedHost(t)
		origLong, _ := json.Marshal(map[string]any{
			"model": "public-model",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		mappedLong, _ := json.Marshal(map[string]any{
			"model": "upstream-model",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		hOpenAI.start(t, origLong, mappedLong)
		calloutsOpenAI := hOpenAI.host.GetCalloutAttributesFromContext(hOpenAI.id)
		require.Len(t, calloutsOpenAI, 1)
		require.False(t, strings.Contains(string(calloutsOpenAI[0].Body), "cache_control"))
		require.Equal(t, managedCacheImplicit, hOpenAI.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).cacheMode)
	})
}

func TestPromptCache_ClaudeMessagesSystemBlockAndClientPreservation(t *testing.T) {
	doc := promptCacheLongDoc("claude-sys")
	for _, streaming := range []bool{false, true} {
		mode := "sync"
		if streaming {
			mode = "sse"
		}
		t.Run("claude_system_block_"+mode, func(t *testing.T) {
			h := newManagedHost(t, claudeMessagesFixture(t, "claude-sonnet-4-5-20250929"))
			orig, _ := json.Marshal(map[string]any{
				"model": "public-model", "max_tokens": 128, "stream": streaming,
				"system":   doc,
				"messages": []map[string]any{{"role": "user", "content": "Question"}},
			})
			mapped, _ := json.Marshal(map[string]any{
				"model": "claude-sonnet-4-5-20250929", "max_tokens": 128, "stream": streaming,
				"system":   doc,
				"messages": []map[string]any{{"role": "user", "content": "Question"}},
			})
			h.start(t, orig, mapped)
			callouts := h.host.GetCalloutAttributesFromContext(h.id)
			require.Len(t, callouts, 1)
			sent := callouts[0].Body
			require.True(t, gjson.GetBytes(sent, "system").IsArray())
			require.Equal(t, "ephemeral", gjson.GetBytes(sent, "system.0.cache_control.type").String())
			require.Equal(t, doc, gjson.GetBytes(sent, "system.0.text").String())
			require.Equal(t, managedCacheExplicit, h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).cacheMode)
		})
	}

	t.Run("client_specified_marker_and_ttl_preserved", func(t *testing.T) {
		h := newManagedHost(t, claudeMessagesFixture(t, "claude-sonnet-4-5-20250929"))
		orig, _ := json.Marshal(map[string]any{
			"model": "public-model", "max_tokens": 128,
			"system": []map[string]any{
				{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral", "ttl": "1h"}},
				{"type": "text", "text": "trailing system text"},
			},
			"messages": []map[string]any{{"role": "user", "content": "Question"}},
		})
		mapped, _ := json.Marshal(map[string]any{
			"model": "claude-sonnet-4-5-20250929", "max_tokens": 128,
			"system": []map[string]any{
				{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral", "ttl": "1h"}},
				{"type": "text", "text": "trailing system text"},
			},
			"messages": []map[string]any{{"role": "user", "content": "Question"}},
		})
		h.start(t, orig, mapped)
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		sent := callouts[0].Body
		require.Equal(t, "1h", gjson.GetBytes(sent, "system.0.cache_control.ttl").String())
		require.False(t, gjson.GetBytes(sent, "system.1.cache_control").Exists())
		require.Equal(t, 1, strings.Count(string(sent), `"cache_control"`))
	})
}

func TestPromptCache_RawPassthroughPreservesExactBytes(t *testing.T) {
	doc := promptCacheLongDoc("passthrough")
	cfg := []byte(`{
		"protocol_mode":"passthrough",
		"provider":{
			"type":"qwen",
			"apiTokens":["controlled-upstream-key"],
			"qwenDomain":"dashscope.aliyuncs.com",
			"qwenEnableCompatible":true
		}
	}`)
	vm := wrapper.NewCommonVmCtx("ai-proxy",
		wrapper.ParseConfig(func(value gjson.Result, pluginConfig *config.PluginConfig) error {
			pluginConfig.FromJson(value)
			if err := pluginConfig.Validate(); err != nil {
				return err
			}
			return pluginConfig.Complete()
		}),
		wrapper.ProcessRequestHeaders(onHttpRequestHeader),
		wrapper.ProcessRequestBody(onHttpRequestBody),
	)
	host, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption().WithVMContext(vm).WithPluginConfiguration(cfg))
	t.Cleanup(reset)
	host.RegisterForeignFunction("declare_property", func([]byte) []byte { return []byte{0} })
	host.RegisterForeignFunction("get_log_level", func([]byte) []byte { return []byte{0, 0, 0, 0} })
	require.Equal(t, types.OnVMStartStatusOK, host.StartVM())
	require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())

	id := host.InitializeHttpContext()
	host.CallOnRequestHeaders(id, [][2]string{
		{":authority", "gateway.example"},
		{":path", "/compatible-mode/v1/chat/completions"},
		{":method", "POST"},
		{"content-type", "application/json"},
	}, false)
	rawBody := []byte(`{"model":"qwen-plus","messages":[{"role":"system","content":"` + doc + `"},{"role":"user","content":"Q1"}]}`)
	action := host.CallOnRequestBody(id, rawBody, true)
	require.Equal(t, types.ActionContinue, action)
	require.True(t, bytes.Equal(rawBody, host.GetCurrentRequestBody(id)), "raw passthrough body must remain byte-for-byte identical")
}

func TestPromptCache_TargetFailoverIsolationBetweenSupportedAndUnsupported(t *testing.T) {
	doc := promptCacheLongDoc("failover")
	originalBody, _ := json.Marshal(map[string]any{
		"model": "qwen-plus",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q1"},
		},
	})

	t.Run("supported_primary_receives_marker", func(t *testing.T) {
		hPrimary := newManagedHost(t, bailianBeijingChatFixture(t, "qwen-plus"))
		hPrimary.start(t, []byte(`{"model":"public-model","messages":[{"role":"user","content":"Q1"}]}`), originalBody)
		primaryCallouts := hPrimary.host.GetCalloutAttributesFromContext(hPrimary.id)
		require.Len(t, primaryCallouts, 1)
		require.Equal(t, "ephemeral", gjson.GetBytes(primaryCallouts[0].Body, "messages.0.content.0.cache_control.type").String())
	})

	t.Run("unsupported_backup_has_no_leaked_marker", func(t *testing.T) {
		hBackup := newManagedHost(t)
		backupBody, _ := json.Marshal(map[string]any{
			"model": "upstream-model",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		hBackup.start(t, []byte(`{"model":"public-model","messages":[{"role":"user","content":"Q1"}]}`), backupBody)
		backupCallouts := hBackup.host.GetCalloutAttributesFromContext(hBackup.id)
		require.Len(t, backupCallouts, 1)
		require.False(t, strings.Contains(string(backupCallouts[0].Body), "cache_control"))
		require.False(t, strings.Contains(string(backupCallouts[0].Body), "cachedContent"))
		require.Equal(t, managedCacheImplicit, hBackup.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).cacheMode)
	})
}

func TestPromptCache_GeminiIndependentCachedContents_LifecycleAndFallback(t *testing.T) {
	doc := promptCacheLongDoc("gemini-lifecycle")
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	origNow := managedPromptCacheNow
	t.Cleanup(func() {
		managedPromptCacheNow = origNow
		globalManagedPromptCache.reset()
	})
	managedPromptCacheNow = func() time.Time { return fixedNow }

	const (
		tenant1 = "30000000-0000-0000-0000-000000000001"
		user1   = "40000000-0000-0000-0000-000000000001"
		user2   = "40000000-0000-0000-0000-000000000002"
	)

	for _, streaming := range []bool{false, true} {
		mode := "sync"
		if streaming {
			mode = "sse"
		}
		t.Run("lifecycle_"+mode, func(t *testing.T) {
			globalManagedPromptCache.reset()
			fixedNow = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

			orig1, _ := json.Marshal(map[string]any{
				"model": "public-model", "stream": streaming,
				"messages": []map[string]any{
					{"role": "system", "content": doc},
					{"role": "user", "content": "Q1"},
				},
			})
			mapped1, _ := json.Marshal(map[string]any{
				"model": "gemini-2.5-flash", "stream": streaming,
				"messages": []map[string]any{
					{"role": "system", "content": doc},
					{"role": "user", "content": "Q1"},
				},
			})
			orig2, _ := json.Marshal(map[string]any{
				"model": "public-model", "stream": streaming,
				"messages": []map[string]any{
					{"role": "system", "content": doc},
					{"role": "user", "content": "Q2"},
				},
			})
			mapped2, _ := json.Marshal(map[string]any{
				"model": "gemini-2.5-flash", "stream": streaming,
				"messages": []map[string]any{
					{"role": "system", "content": doc},
					{"role": "user", "content": "Q2"},
				},
			})

			t.Run("1_cold_create_and_generate", func(t *testing.T) {
				h1 := newManagedHost(t, geminiManagedFixture(t, "gemini-2.5-flash", "acct-A"))
				startManagedWithIdentity(t, h1, orig1, mapped1, tenant1, user1)
				respondPromptCacheRedisMiss(t, h1)

				callouts := h1.host.GetCalloutAttributesFromContext(h1.id)
				require.Len(t, callouts, 1)
				createPath := ""
				for _, hdr := range callouts[0].Headers {
					if hdr[0] == ":path" {
						createPath = hdr[1]
					}
				}
				require.Equal(t, "/v1beta/cachedContents", createPath)
				require.Equal(t, "models/gemini-2.5-flash", gjson.GetBytes(callouts[0].Body, "model").String())

				h1.host.CallOnHttpCallResponse(callouts[0].CalloutID,
					[][2]string{{":status", "200"}, {"content-type", "application/json"}},
					nil,
					[]byte(`{"name":"cachedContents/cold-1","expireTime":"2026-11-21T10:05:00Z","usageMetadata":{"totalTokenCount":2100}}`),
				)

				callouts = h1.host.GetCalloutAttributesFromContext(h1.id)
				require.Len(t, callouts, 1)
				genBody1 := callouts[0].Body
				require.Equal(t, "cachedContents/cold-1", gjson.GetBytes(genBody1, "cachedContent").String())
				require.False(t, gjson.GetBytes(genBody1, "systemInstruction").Exists())
				require.Equal(t, "Q1", gjson.GetBytes(genBody1, "contents.0.parts.0.text").String())

				state1 := h1.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState)
				require.Equal(t, managedCacheExplicit, state1.cacheMode)
				require.Equal(t, "created", state1.promptCacheStatus)
				require.Equal(t, int64(2100), state1.promptCacheAuxTokens)
				require.Contains(t, state1.requestText, "ModelFusion prompt cache stable document gemini-lifecycle")

				if streaming {
					h1.host.CallOnHttpCallResponse(callouts[0].CalloutID,
						[][2]string{{":status", "200"}, {"content-type", "text/event-stream"}},
						nil,
						[]byte("data: {\"candidates\":[{\"index\":0,\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Ans1\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":2110,\"cachedContentTokenCount\":2100,\"candidatesTokenCount\":5,\"totalTokenCount\":2115}}\n\n"),
					)
				} else {
					h1.host.CallOnHttpCallResponse(callouts[0].CalloutID,
						[][2]string{{":status", "200"}, {"content-type", "application/json"}},
						nil,
						[]byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"Ans1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2110,"cachedContentTokenCount":2100,"candidatesTokenCount":5,"totalTokenCount":2115}}`),
					)
				}
				require.NotNil(t, state1.lastAttempt)
				require.Equal(t, "2100", state1.lastAttempt.Envelope().Usage.Quantities["cache_hit"])
				require.Equal(t, string(managedCacheExplicit), state1.lastAttempt.Envelope().Usage.Quantities["cache_read_mode"])
			})

			t.Run("2_warm_reuse_same_scope", func(t *testing.T) {
				h2 := newManagedHost(t, geminiManagedFixture(t, "gemini-2.5-flash", "acct-A"))
				startManagedWithIdentity(t, h2, orig2, mapped2, tenant1, user1)
				callouts2 := h2.host.GetCalloutAttributesFromContext(h2.id)
				require.Len(t, callouts2, 1, "warm hit must not call cachedContents again")
				require.Equal(t, "cachedContents/cold-1", gjson.GetBytes(callouts2[0].Body, "cachedContent").String())
				require.Equal(t, "Q2", gjson.GetBytes(callouts2[0].Body, "contents.0.parts.0.text").String())
				require.Equal(t, "reused", h2.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).promptCacheStatus)
			})

			t.Run("3_scope_isolation_different_account", func(t *testing.T) {
				hDiffAcct := newManagedHost(t, geminiManagedFixture(t, "gemini-2.5-flash", "acct-B"))
				startManagedWithIdentity(t, hDiffAcct, orig2, mapped2, tenant1, user1)
				respondPromptCacheRedisMiss(t, hDiffAcct)
				calloutsDiffAcct := hDiffAcct.host.GetCalloutAttributesFromContext(hDiffAcct.id)
				require.Len(t, calloutsDiffAcct, 1)
				require.Contains(t, string(calloutsDiffAcct[0].Body), `"ttl":"300s"`)
			})

			t.Run("4_scope_isolation_different_user", func(t *testing.T) {
				hDiffUser := newManagedHost(t, geminiManagedFixture(t, "gemini-2.5-flash", "acct-A"))
				startManagedWithIdentity(t, hDiffUser, orig2, mapped2, tenant1, user2)
				respondPromptCacheRedisMiss(t, hDiffUser)
				calloutsDiffUser := hDiffUser.host.GetCalloutAttributesFromContext(hDiffUser.id)
				require.Len(t, calloutsDiffUser, 1)
				require.Contains(t, string(calloutsDiffUser[0].Body), `"ttl":"300s"`)
			})

			t.Run("5_expiry_recreates_resource", func(t *testing.T) {
				fixedNow = time.Date(2026, 11, 21, 10, 6, 0, 0, time.UTC)
				hExp := newManagedHost(t, geminiManagedFixture(t, "gemini-2.5-flash", "acct-A"))
				startManagedWithIdentity(t, hExp, orig2, mapped2, tenant1, user1)
				respondPromptCacheRedisMiss(t, hExp)
				calloutsExp := hExp.host.GetCalloutAttributesFromContext(hExp.id)
				require.Len(t, calloutsExp, 1)
				require.Contains(t, string(calloutsExp[0].Body), `"ttl":"300s"`)
			})
		})
	}

	t.Run("create_failure_falls_back_once_to_full_prompt_generation", func(t *testing.T) {
		globalManagedPromptCache.reset()
		fixedNow = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

		orig, _ := json.Marshal(map[string]any{
			"model": "public-model",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q-fallback"},
			},
		})
		mapped, _ := json.Marshal(map[string]any{
			"model": "gemini-2.5-flash",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q-fallback"},
			},
		})
		h := newManagedHost(t, geminiManagedFixture(t, "gemini-2.5-flash", "acct-fail"))
		startManagedWithIdentity(t, h, orig, mapped, tenant1, user1)
		respondPromptCacheRedisMiss(t, h)

		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		h.host.CallOnHttpCallResponse(callouts[0].CalloutID,
			[][2]string{{":status", "500"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"error":{"code":500,"message":"internal error"}}`),
		)

		callouts = h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		fallbackBody := callouts[0].Body
		require.False(t, gjson.GetBytes(fallbackBody, "cachedContent").Exists())
		require.Equal(t, doc, gjson.GetBytes(fallbackBody, "systemInstruction.parts.0.text").String())
		require.Equal(t, "Q-fallback", gjson.GetBytes(fallbackBody, "contents.0.parts.0.text").String())

		state := h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState)
		require.Equal(t, "create_failed", state.promptCacheStatus)
		require.Equal(t, 500, state.promptCacheAuxStatus)
		require.Equal(t, managedCacheImplicit, state.cacheMode)
	})
}

func TestPromptCache_GeminiEmptyProviderAccountIsolatesByCredential(t *testing.T) {
	doc := promptCacheLongDoc("gemini-empty-acct")
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	origNow := managedPromptCacheNow
	t.Cleanup(func() {
		managedPromptCacheNow = origNow
		globalManagedPromptCache.reset()
	})
	managedPromptCacheNow = func() time.Time { return fixedNow }
	globalManagedPromptCache.reset()

	const (
		tenant1 = "30000000-0000-0000-0000-000000000001"
		user1   = "40000000-0000-0000-0000-000000000001"
	)
	orig, _ := json.Marshal(map[string]any{
		"model": "public-model",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q1"},
		},
	})
	mapped, _ := json.Marshal(map[string]any{
		"model": "gemini-2.5-flash",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q1"},
		},
	})

	t.Run("project_a_creates_resource", func(t *testing.T) {
		// Project A: empty ProviderAccountID, CredentialRef = "cred-proj-a".
		hA := newManagedHost(t, geminiManagedFixtureWithCredential(t, "gemini-2.5-flash", "", "cred-proj-a", "key-proj-a"))
		startManagedWithIdentity(t, hA, orig, mapped, tenant1, user1)
		respondPromptCacheRedisMiss(t, hA)

		calloutsA := hA.host.GetCalloutAttributesFromContext(hA.id)
		require.Len(t, calloutsA, 1)
		require.Contains(t, string(calloutsA[0].Body), `"ttl":"300s"`)
		hA.host.CallOnHttpCallResponse(calloutsA[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/proj-a-1","expireTime":"2026-11-21T10:05:00Z","usageMetadata":{"totalTokenCount":2100}}`),
		)
		genA := hA.host.GetCalloutAttributesFromContext(hA.id)
		require.Len(t, genA, 1)
		require.Equal(t, "cachedContents/proj-a-1", gjson.GetBytes(genA[0].Body, "cachedContent").String())
	})

	t.Run("project_b_creates_separate_resource", func(t *testing.T) {
		// Project B: same tenant/user/endpoint/model/prefix, empty ProviderAccountID,
		// different CredentialRef = "cred-proj-b" -> MUST NOT reuse proj-a-1.
		hB := newManagedHost(t, geminiManagedFixtureWithCredential(t, "gemini-2.5-flash", "", "cred-proj-b", "key-proj-b"))
		startManagedWithIdentity(t, hB, orig, mapped, tenant1, user1)
		respondPromptCacheRedisMiss(t, hB)

		calloutsB := hB.host.GetCalloutAttributesFromContext(hB.id)
		require.Len(t, calloutsB, 1)
		require.Contains(t, string(calloutsB[0].Body), `"ttl":"300s"`, "different credential with empty provider_account_id must create a separate cachedContents resource")
		require.False(t, gjson.GetBytes(calloutsB[0].Body, "cachedContent").Exists())
	})

	// Also verify fallback isolation when both ProviderAccountID and CredentialRef are empty.
	s1 := &managedExecutionState{
		config: &managedExecutionConfig{
			release:  managedRelease{Descriptor: managedDescriptor{UpstreamModel: "gemini-2.5-flash", Transport: managedTransport{Host: "generativelanguage.googleapis.com"}}},
			settings: managedSettings{CredentialValue: "secret-a"},
		},
	}
	s2 := &managedExecutionState{
		config: &managedExecutionConfig{
			release:  managedRelease{Descriptor: managedDescriptor{UpstreamModel: "gemini-2.5-flash", Transport: managedTransport{Host: "generativelanguage.googleapis.com"}}},
			settings: managedSettings{CredentialValue: "secret-b"},
		},
	}
	require.NotEqual(t, managedPromptCacheScopeKey(s1, "digest-1"), managedPromptCacheScopeKey(s2, "digest-1"))
}

func TestPromptCache_GeminiSharedAcrossWorkersAndPods(t *testing.T) {
	doc := promptCacheLongDoc("gemini-shared")
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	origNow := managedPromptCacheNow
	t.Cleanup(func() {
		managedPromptCacheNow = origNow
		globalManagedPromptCache.reset()
	})
	managedPromptCacheNow = func() time.Time { return fixedNow }

	const (
		tenant1 = "30000000-0000-0000-0000-000000000001"
		user1   = "40000000-0000-0000-0000-000000000001"
	)
	orig1, _ := json.Marshal(map[string]any{
		"model": "public-model",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q1"},
		},
	})
	mapped1, _ := json.Marshal(map[string]any{
		"model": "gemini-2.5-flash",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q1"},
		},
	})
	orig2, _ := json.Marshal(map[string]any{
		"model": "public-model",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q2"},
		},
	})
	mapped2, _ := json.Marshal(map[string]any{
		"model": "gemini-2.5-flash",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q2"},
		},
	})

	t.Run("shared_data_reuses_across_wasm_workers_on_same_pod", func(t *testing.T) {
		globalManagedPromptCache.reset()
		h := newManagedHost(t, geminiManagedFixture(t, "gemini-2.5-flash", "acct-shared"))

		// Worker 1 creates cachedContents/worker-shared-1 and writes to proxy-wasm SharedData.
		startManagedWithIdentity(t, h, orig1, mapped1, tenant1, user1)
		respondPromptCacheRedisMiss(t, h)
		callouts1 := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts1, 1)
		h.host.CallOnHttpCallResponse(callouts1[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/worker-shared-1","expireTime":"2026-11-21T10:05:00Z","usageMetadata":{"totalTokenCount":2100}}`),
		)
		gen1 := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, gen1, 1)
		require.Equal(t, "cachedContents/worker-shared-1", gjson.GetBytes(gen1[0].Body, "cachedContent").String())

		// Simulate a second Wasm worker thread on the same Envoy host: per-worker memory map is empty,
		// but Envoy host SharedData retains the entry.
		globalManagedPromptCache.reset()

		id2 := h.host.InitializeHttpContext()
		h.id = id2
		startManagedWithIdentity(t, h, orig2, mapped2, tenant1, user1)

		// Must hit SharedData synchronously: 0 Redis GETs and 0 cachedContents creates.
		require.Empty(t, h.host.GetRedisCalloutAttributesFromContext(id2))
		callouts2 := h.host.GetCalloutAttributesFromContext(id2)
		require.Len(t, callouts2, 1, "second Wasm worker must only dispatch generation")
		require.Equal(t, "cachedContents/worker-shared-1", gjson.GetBytes(callouts2[0].Body, "cachedContent").String())
		require.Equal(t, "Q2", gjson.GetBytes(callouts2[0].Body, "contents.0.parts.0.text").String())
		require.Equal(t, "reused", h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).promptCacheStatus)
	})

	t.Run("redis_reuses_across_separate_pods", func(t *testing.T) {
		globalManagedPromptCache.reset()
		// Pod 2 has completely fresh HostEmulator (empty local map AND empty SharedData).
		hPod2 := newManagedHost(t, geminiManagedFixture(t, "gemini-2.5-flash", "acct-pod"))
		startManagedWithIdentity(t, hPod2, orig2, mapped2, tenant1, user1)

		// Pod 2 queries Redis GET and receives the valid entry previously stored by Pod 1.
		lookups := hPod2.host.GetRedisCalloutAttributesFromContext(hPod2.id)
		require.Len(t, lookups, 1)
		payload, err := encodeManagedPromptCacheEntry(managedPromptCacheEntry{
			ResourceName: "cachedContents/pod1-resource",
			ExpiresAt:    fixedNow.Add(5 * time.Minute),
		})
		require.NoError(t, err)
		respBulk := []byte(fmt.Sprintf("$%d\r\n%s\r\n", len(payload), payload))
		hPod2.host.CallOnRedisCallResponse(lookups[0].CalloutID, 0, respBulk)

		// Pod 2 must dispatch ONLY generation referencing cachedContents/pod1-resource (0 creates).
		callouts := hPod2.host.GetCalloutAttributesFromContext(hPod2.id)
		require.Len(t, callouts, 1)
		require.Equal(t, "cachedContents/pod1-resource", gjson.GetBytes(callouts[0].Body, "cachedContent").String())
		require.Equal(t, "Q2", gjson.GetBytes(callouts[0].Body, "contents.0.parts.0.text").String())
		require.Equal(t, "reused", hPod2.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).promptCacheStatus)
	})
}

func TestPromptCache_BailianResponsesFallbackAndQwen3VLPlusSupport(t *testing.T) {
	doc := promptCacheLongDoc("bailian-spec10-11")

	t.Run("bailian_responses_falls_back_to_normal_generation", func(t *testing.T) {
		h := newManagedHost(t, bailianBeijingResponsesFixture(t, "qwen-plus"))
		orig, _ := json.Marshal(map[string]any{
			"model": "public-model",
			"input": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		mapped, _ := json.Marshal(map[string]any{
			"model": "qwen-plus",
			"input": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		basis, err := bodybasis.Capture(orig)
		require.NoError(t, err)
		headers := [][2]string{
			{":method", "POST"},
			{":path", "/v1/responses"},
			{":authority", "gateway.example"},
			{"content-type", "application/json"},
			{managedCallHeader, "50000000-0000-0000-0000-000000000009"},
			{managedAdmissionReleaseHeader, "release-1"},
			{managedAdmissionOccurredHeader, "2026-10-27T10:00:00Z"},
		}
		headers = append(headers, balanceidentity.Snapshot{
			AccountID:            "10000000-0000-0000-0000-000000000001",
			APIKeyID:             "20000000-0000-0000-0000-000000000001",
			CredentialGeneration: "1",
			TenantID:             "30000000-0000-0000-0000-000000000001",
			PrincipalID:          "40000000-0000-0000-0000-000000000001",
		}.Headers()...)
		headers = append(headers, basis.Headers()...)
		require.Equal(t, types.HeaderStopIteration, h.host.CallOnRequestHeaders(h.id, headers, false))
		require.Equal(t, types.ActionPause, h.host.CallOnRequestBody(h.id, mapped, true))

		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		require.NotContains(t, string(callouts[0].Body), "cache_control")
		state := h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState)
		require.Equal(t, managedCacheImplicit, state.cacheMode)
	})

	t.Run("bailian_beijing_qwen3_vl_plus_chat_injects_breakpoint", func(t *testing.T) {
		h := newManagedHost(t, bailianBeijingChatFixture(t, "qwen3-vl-plus"))
		orig, _ := json.Marshal(map[string]any{
			"model": "public-model",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Describe the diagram"},
			},
		})
		mapped, _ := json.Marshal(map[string]any{
			"model": "qwen3-vl-plus",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Describe the diagram"},
			},
		})
		h.start(t, orig, mapped)
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		require.Equal(t, "ephemeral", gjson.GetBytes(callouts[0].Body, "messages.0.content.0.cache_control.type").String())
		require.Equal(t, managedCacheExplicit, h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).cacheMode)

		// Verify supplier receipt distinction: capability resolution + request injection
		// does not fabricate a supplier cache_write receipt when supplier reports 0.
		h.response(t, [][2]string{{":status", "200"}, {"content-type", "application/json"}}, []byte(
			`{"id":"vl1","object":"chat.completion","model":"qwen3-vl-plus","choices":[{"index":0,"message":{"role":"assistant","content":"Done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2200,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":0,"cache_creation_input_tokens":0}}}`))
		state := h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState)
		require.NotNil(t, state.lastAttempt)
		require.Equal(t, "0", state.lastAttempt.Envelope().Usage.Quantities["cache_write"])
		require.Equal(t, supplier.PromptCacheInRequestBreakpoint, resolveManagedPromptCacheCapability(state.config, false).Mechanism)
	})
}

func TestPromptCache_GeminiSharedDataBoundedAndPurgesExpired(t *testing.T) {
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	origNow := managedPromptCacheNow
	t.Cleanup(func() {
		managedPromptCacheNow = origNow
		globalManagedPromptCache.reset()
	})
	managedPromptCacheNow = func() time.Time { return fixedNow }
	globalManagedPromptCache.reset()

	_ = newManagedHost(t, geminiManagedFixture(t, "gemini-2.5-flash", "acct-bounded"))

	// 1. Write 3 unique prefixes, advance past expiry, verify queries miss and
	// expired entries are purged from underlying SharedData shards.
	keys := []string{"prefix-a", "prefix-b", "prefix-c"}
	for i, k := range keys {
		putSharedPromptCacheEntry(k, managedPromptCacheEntry{
			ResourceName: fmt.Sprintf("cachedContents/exp-%d", i),
			ExpiresAt:    fixedNow.Add(5 * time.Minute),
		}, fixedNow)
	}
	for i, k := range keys {
		entry, hit := getSharedPromptCacheEntry(k, fixedNow)
		require.True(t, hit)
		require.Equal(t, fmt.Sprintf("cachedContents/exp-%d", i), entry.ResourceName)
	}

	// Advance past expiry.
	afterExpiry := fixedNow.Add(6 * time.Minute)
	for _, k := range keys {
		_, hit := getSharedPromptCacheEntry(k, afterExpiry)
		require.False(t, hit, "expired key %s must miss", k)
	}
	// Verify every shard has 0 remaining expired entries.
	for shardIdx := 0; shardIdx < supplier.PromptCacheSharedShardCount; shardIdx++ {
		shardKey := fmt.Sprintf("%s%d", supplier.PromptCacheSharedShardKeyPrefix, shardIdx)
		raw, _, err := proxywasm.GetSharedData(shardKey)
		if err != nil || len(raw) == 0 {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		require.Empty(t, m, "expired entries must be purged from shard %s", shardKey)
	}

	// 2. Continuously write many unique non-expired prefixes (> shard capacity)
	// and verify total underlying SharedData entries stay strictly bounded.
	totalToWrite := supplier.PromptCacheSharedShardCount*supplier.PromptCacheSharedMaxPerShard + 200
	for i := 0; i < totalToWrite; i++ {
		putSharedPromptCacheEntry(fmt.Sprintf("unique-prefix-%05d", i), managedPromptCacheEntry{
			ResourceName: fmt.Sprintf("cachedContents/r-%05d", i),
			ExpiresAt:    afterExpiry.Add(time.Duration(i+1) * time.Second),
		}, afterExpiry)
	}
	totalEntries := 0
	for shardIdx := 0; shardIdx < supplier.PromptCacheSharedShardCount; shardIdx++ {
		shardKey := fmt.Sprintf("%s%d", supplier.PromptCacheSharedShardKeyPrefix, shardIdx)
		raw, _, err := proxywasm.GetSharedData(shardKey)
		if err != nil || len(raw) == 0 {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		require.LessOrEqual(t, len(m), supplier.PromptCacheSharedMaxPerShard, "shard %s exceeded per-shard bound", shardKey)
		totalEntries += len(m)
	}
	require.LessOrEqual(t, totalEntries, supplier.PromptCacheSharedShardCount*supplier.PromptCacheSharedMaxPerShard)
	require.Greater(t, totalEntries, 0)
	// Also verify no unbounded per-prefix keys were created in SharedData.
	_, _, legacyErr := proxywasm.GetSharedData(supplier.PromptCacheRedisKeyPrefix + "unique-prefix-00000")
	require.Error(t, legacyErr, "must not write unbounded per-prefix SharedData keys")
}

func TestPromptCache_GeminiCancelledQ1PersistsCreatedResourceForQ2(t *testing.T) {
	doc := promptCacheLongDoc("gemini-q1-cancel")
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	origNow := managedPromptCacheNow
	t.Cleanup(func() {
		managedPromptCacheNow = origNow
		globalManagedPromptCache.reset()
	})
	managedPromptCacheNow = func() time.Time { return fixedNow }
	globalManagedPromptCache.reset()

	const (
		tenant1 = "30000000-0000-0000-0000-000000000001"
		user1   = "40000000-0000-0000-0000-000000000001"
	)
	orig1, _ := json.Marshal(map[string]any{
		"model": "public-model",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q1 cancelled"},
		},
	})
	mapped1, _ := json.Marshal(map[string]any{
		"model": "gemini-2.5-flash",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q1 cancelled"},
		},
	})
	orig2, _ := json.Marshal(map[string]any{
		"model": "public-model",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q2 reuses Q1 resource"},
		},
	})
	mapped2, _ := json.Marshal(map[string]any{
		"model": "gemini-2.5-flash",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q2 reuses Q1 resource"},
		},
	})

	h := newManagedHost(t, geminiManagedFixture(t, "gemini-2.5-flash", "acct-cancel"))
	startManagedWithIdentity(t, h, orig1, mapped1, tenant1, user1)
	respondPromptCacheRedisMiss(t, h)

	callouts1 := h.host.GetCalloutAttributesFromContext(h.id)
	require.Len(t, callouts1, 1)

	// Q1 cancels while /v1beta/cachedContents is still in flight.
	state1 := h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState)
	state1.closed = true
	if state1.text != nil {
		state1.text.closed = true
	}

	// Supplier still returns a valid 1-hour cachedContents resource.
	h.host.CallOnHttpCallResponse(callouts1[0].CalloutID,
		[][2]string{{":status", "200"}, {"content-type", "application/json"}},
		nil,
		[]byte(`{"name":"cachedContents/q1-cancelled-1h","expireTime":"2026-11-21T11:00:00Z","usageMetadata":{"totalTokenCount":2100}}`),
	)
	// Q1 must NOT dispatch generation since it was cancelled.
	require.Empty(t, h.host.GetCalloutAttributesFromContext(h.id))
	require.Equal(t, "cachedContents/q1-cancelled-1h", state1.promptCacheResourceName)

	// Q2 with same account & prefix (even on another worker with empty local memory)
	// must reuse cachedContents/q1-cancelled-1h with 0 new create calls.
	globalManagedPromptCache.reset()
	id2 := h.host.InitializeHttpContext()
	h.id = id2
	startManagedWithIdentity(t, h, orig2, mapped2, tenant1, user1)

	require.Empty(t, h.host.GetRedisCalloutAttributesFromContext(id2))
	callouts2 := h.host.GetCalloutAttributesFromContext(id2)
	require.Len(t, callouts2, 1, "Q2 must dispatch only generation and 0 create calls")
	require.Equal(t, "cachedContents/q1-cancelled-1h", gjson.GetBytes(callouts2[0].Body, "cachedContent").String())
	require.Equal(t, "Q2 reuses Q1 resource", gjson.GetBytes(callouts2[0].Body, "contents.0.parts.0.text").String())
	require.Equal(t, "reused", h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).promptCacheStatus)
}

func TestPromptCache_ClaudeBoundOneHourTTLEndToEnd(t *testing.T) {
	doc := promptCacheLongDoc("claude-bound-1h")
	fixture := claudeMessagesFixture(t, "claude-sonnet-4-5-20250929")
	settings := fixture["managed_execution"].(managedSettings)
	settings.PromptCache = &managedPromptCacheSettings{TTLSeconds: 3600}
	fixture["managed_execution"] = settings

	t.Run("bound_ttl_3600_emits_1h", func(t *testing.T) {
		h := newManagedHost(t, fixture)
		orig, _ := json.Marshal(map[string]any{
			"model": "public-model", "max_tokens": 128,
			"system":   doc,
			"messages": []map[string]any{{"role": "user", "content": "Q1"}},
		})
		mapped, _ := json.Marshal(map[string]any{
			"model": "claude-sonnet-4-5-20250929", "max_tokens": 128,
			"system":   doc,
			"messages": []map[string]any{{"role": "user", "content": "Q1"}},
		})
		h.start(t, orig, mapped)
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		require.Equal(t, "ephemeral", gjson.GetBytes(callouts[0].Body, "system.0.cache_control.type").String())
		require.Equal(t, "1h", gjson.GetBytes(callouts[0].Body, "system.0.cache_control.ttl").String())
	})

	t.Run("client_supplied_ttl_preserved_verbatim", func(t *testing.T) {
		h := newManagedHost(t, fixture)
		orig, _ := json.Marshal(map[string]any{
			"model": "public-model", "max_tokens": 128,
			"system": []map[string]any{
				{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral", "ttl": "5m"}},
			},
			"messages": []map[string]any{{"role": "user", "content": "Q1"}},
		})
		mapped, _ := json.Marshal(map[string]any{
			"model": "claude-sonnet-4-5-20250929", "max_tokens": 128,
			"system": []map[string]any{
				{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral", "ttl": "5m"}},
			},
			"messages": []map[string]any{{"role": "user", "content": "Q1"}},
		})
		h.start(t, orig, mapped)
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		require.Equal(t, "5m", gjson.GetBytes(callouts[0].Body, "system.0.cache_control.ttl").String())
	})
}

// Standards #5 (P2): When catalog/control plane explicitly sets prompt_cache.enabled=false,
// the gateway must disable prompt caching BEFORE falling back to builtin capability inference.
func TestPromptCache_ExplicitDisabledOverridesBuiltinCapability(t *testing.T) {
	doc := promptCacheLongDoc("standards5-enabled-flag")
	boolPtr := func(v bool) *bool { return &v }

	orig, _ := json.Marshal(map[string]any{
		"model": "public-model",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q1"},
		},
	})
	mappedQwen, _ := json.Marshal(map[string]any{
		"model": "qwen-plus",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q1"},
		},
	})

	t.Run("bailian_beijing_qwen_plus_explicit_false_skips_breakpoint", func(t *testing.T) {
		fixture := bailianBeijingChatFixture(t, "qwen-plus")
		settings := fixture["managed_execution"].(managedSettings)
		settings.PromptCache = &managedPromptCacheSettings{Enabled: boolPtr(false)}
		fixture["managed_execution"] = settings

		h := newManagedHost(t, fixture)
		h.start(t, orig, mappedQwen)
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		require.NotContains(t, string(callouts[0].Body), "cache_control", "prompt_cache.enabled=false must suppress builtin capability inference")
		state := h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState)
		require.False(t, resolveManagedPromptCacheCapability(state.config, false).Supported)
	})

	t.Run("bailian_beijing_qwen_plus_explicit_true_injects_breakpoint", func(t *testing.T) {
		fixture := bailianBeijingChatFixture(t, "qwen-plus")
		settings := fixture["managed_execution"].(managedSettings)
		settings.PromptCache = &managedPromptCacheSettings{Enabled: boolPtr(true)}
		fixture["managed_execution"] = settings

		h := newManagedHost(t, fixture)
		h.start(t, orig, mappedQwen)
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		require.Equal(t, "ephemeral", gjson.GetBytes(callouts[0].Body, "messages.0.content.0.cache_control.type").String())
	})

	t.Run("bailian_beijing_qwen_plus_omitted_legacy_injects_breakpoint", func(t *testing.T) {
		fixture := bailianBeijingChatFixture(t, "qwen-plus")
		settings := fixture["managed_execution"].(managedSettings)
		settings.PromptCache = nil
		fixture["managed_execution"] = settings

		h := newManagedHost(t, fixture)
		h.start(t, orig, mappedQwen)
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		require.Equal(t, "ephemeral", gjson.GetBytes(callouts[0].Body, "messages.0.content.0.cache_control.type").String())
	})

	t.Run("gemini_explicit_false_skips_cached_contents_create", func(t *testing.T) {
		globalManagedPromptCache.reset()
		fixture := geminiManagedFixture(t, "gemini-2.5-flash", "acct-disabled")
		settings := fixture["managed_execution"].(managedSettings)
		settings.PromptCache = &managedPromptCacheSettings{Enabled: boolPtr(false)}
		fixture["managed_execution"] = settings

		mappedGemini, _ := json.Marshal(map[string]any{
			"model": "gemini-2.5-flash",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		h := newManagedHost(t, fixture)
		h.start(t, orig, mappedGemini)
		require.Empty(t, h.host.GetRedisCalloutAttributesFromContext(h.id))
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1, "enabled=false must dispatch generation directly with 0 cachedContents creates")
		require.False(t, gjson.GetBytes(callouts[0].Body, "cachedContent").Exists())
	})

	t.Run("bailian_beijing_qwen_plus_explicit_false_preserves_client_supplied_cache_control", func(t *testing.T) {
		fixture := bailianBeijingChatFixture(t, "qwen-plus")
		settings := fixture["managed_execution"].(managedSettings)
		settings.PromptCache = &managedPromptCacheSettings{Enabled: boolPtr(false)}
		fixture["managed_execution"] = settings

		clientWithCC, _ := json.Marshal(map[string]any{
			"model": "qwen-plus",
			"messages": []map[string]any{
				{
					"role": "system",
					"content": []map[string]any{
						{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral"}},
					},
				},
				{"role": "user", "content": "Q1"},
			},
		})
		h := newManagedHost(t, fixture)
		h.start(t, orig, clientWithCC)
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		require.Equal(t, "ephemeral", gjson.GetBytes(callouts[0].Body, "messages.0.content.0.cache_control.type").String())
	})
}

func TestPromptCache_StripUnsupportedClientFieldsAndFailoverIsolation(t *testing.T) {
	doc := promptCacheLongDoc("strip-unsupported")

	t.Run("bailian_qwen_max_strips_client_cache_control_and_meters_implicit", func(t *testing.T) {
		h := newManagedHost(t, bailianBeijingChatFixture(t, "qwen-max"))
		origBody, _ := json.Marshal(map[string]any{
			"model": "public-model",
			"tools": []map[string]any{
				{"type": "function", "cache_control": map[string]string{"type": "ephemeral"}, "function": map[string]any{"name": "get_weather"}},
			},
			"messages": []map[string]any{
				{
					"role": "system",
					"content": []map[string]any{
						{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral"}},
					},
				},
				{"role": "user", "content": "Q1"},
			},
		})
		mappedBody, _ := json.Marshal(map[string]any{
			"model": "qwen-max",
			"tools": []map[string]any{
				{"type": "function", "cache_control": map[string]string{"type": "ephemeral"}, "function": map[string]any{"name": "get_weather"}},
			},
			"messages": []map[string]any{
				{
					"role": "system",
					"content": []map[string]any{
						{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral"}},
					},
				},
				{"role": "user", "content": "Q1"},
			},
		})
		h.start(t, origBody, mappedBody)
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		sent := callouts[0].Body
		require.False(t, gjson.GetBytes(sent, "messages.0.content.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(sent, "tools.0.cache_control").Exists())
		require.Equal(t, doc, gjson.GetBytes(sent, "messages.0.content.0.text").String())
		require.Equal(t, "get_weather", gjson.GetBytes(sent, "tools.0.function.name").String())
		require.Equal(t, managedCacheImplicit, h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).cacheMode)
	})

	t.Run("deepseek_chat_strips_client_cache_control_and_meters_implicit", func(t *testing.T) {
		fixture := managedConfigFixture()
		fixture["provider"] = json.RawMessage(`{"type":"deepseek","apiTokens":["ds-key"]}`)
		release := fixture["_modelfusion_execution"].(managedRelease)
		release.Descriptor.UpstreamModel = "deepseek-chat"
		release.Descriptor.Transport.Host = "api.deepseek.com"
		release.Descriptor.Transport.SNI = "api.deepseek.com"
		descRaw, err := json.Marshal(release.Descriptor)
		require.NoError(t, err)
		release.Descriptor.DescriptorDigest, err = managedDescriptorDigest(descRaw)
		require.NoError(t, err)
		fixture["_modelfusion_execution"] = release
		settings := fixture["managed_execution"].(managedSettings)
		settings.Authority = "api.deepseek.com"
		fixture["managed_execution"] = settings

		h := newManagedHost(t, fixture)
		origBody, _ := json.Marshal(map[string]any{
			"model": "public-model",
			"messages": []map[string]any{
				{"role": "system", "content": []map[string]any{{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral"}}}},
				{"role": "user", "content": "Q1"},
			},
		})
		mappedBody, _ := json.Marshal(map[string]any{
			"model": "deepseek-chat",
			"messages": []map[string]any{
				{"role": "system", "content": []map[string]any{{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral"}}}},
				{"role": "user", "content": "Q1"},
			},
		})
		h.start(t, origBody, mappedBody)
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		require.False(t, gjson.GetBytes(callouts[0].Body, "messages.0.content.0.cache_control").Exists())
		require.Equal(t, doc, gjson.GetBytes(callouts[0].Body, "messages.0.content.0.text").String())
		require.Equal(t, managedCacheImplicit, h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).cacheMode)
	})

	t.Run("openai_gpt_4o_strips_cache_control_breakpoint_and_options", func(t *testing.T) {
		fixture := managedConfigFixture()
		release := fixture["_modelfusion_execution"].(managedRelease)
		release.Descriptor.UpstreamModel = "gpt-4o"
		release.Descriptor.Transport.Host = "api.openai.com"
		release.Descriptor.Transport.SNI = "api.openai.com"
		descRaw, err := json.Marshal(release.Descriptor)
		require.NoError(t, err)
		release.Descriptor.DescriptorDigest, err = managedDescriptorDigest(descRaw)
		require.NoError(t, err)
		fixture["_modelfusion_execution"] = release
		settings := fixture["managed_execution"].(managedSettings)
		settings.Authority = "api.openai.com"
		fixture["managed_execution"] = settings

		h := newManagedHost(t, fixture)
		origBody, _ := json.Marshal(map[string]any{
			"model":                "public-model",
			"prompt_cache_options": map[string]any{"ttl": "12h"},
			"messages": []map[string]any{
				{
					"role": "system",
					"content": []map[string]any{
						{
							"type":                    "text",
							"text":                    doc,
							"cache_control":           map[string]string{"type": "ephemeral"},
							"prompt_cache_breakpoint": map[string]string{"mode": "explicit", "ttl": "30m"},
						},
					},
				},
				{"role": "user", "content": "Q1"},
			},
		})
		mappedBody, _ := json.Marshal(map[string]any{
			"model":                "gpt-4o",
			"prompt_cache_options": map[string]any{"ttl": "12h"},
			"messages": []map[string]any{
				{
					"role": "system",
					"content": []map[string]any{
						{
							"type":                    "text",
							"text":                    doc,
							"cache_control":           map[string]string{"type": "ephemeral"},
							"prompt_cache_breakpoint": map[string]string{"mode": "explicit", "ttl": "30m"},
						},
					},
				},
				{"role": "user", "content": "Q1"},
			},
		})
		h.start(t, origBody, mappedBody)
		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		sent := callouts[0].Body
		require.False(t, gjson.GetBytes(sent, "prompt_cache_options").Exists())
		require.False(t, gjson.GetBytes(sent, "messages.0.content.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(sent, "messages.0.content.0.prompt_cache_breakpoint").Exists())
		require.Equal(t, doc, gjson.GetBytes(sent, "messages.0.content.0.text").String())
		require.Equal(t, managedCacheImplicit, h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).cacheMode)
	})

	t.Run("bailian_responses_strips_client_cache_control_and_meters_implicit", func(t *testing.T) {
		h := newManagedHost(t, bailianBeijingResponsesFixture(t, "qwen-plus"))
		origBody, _ := json.Marshal(map[string]any{
			"model": "public-model",
			"input": []map[string]any{
				{
					"role": "system",
					"content": []map[string]any{
						{"type": "input_text", "text": doc, "cache_control": map[string]string{"type": "ephemeral"}},
					},
				},
				{"role": "user", "content": "Q1"},
			},
		})
		mappedBody, _ := json.Marshal(map[string]any{
			"model": "qwen-plus",
			"input": []map[string]any{
				{
					"role": "system",
					"content": []map[string]any{
						{"type": "input_text", "text": doc, "cache_control": map[string]string{"type": "ephemeral"}},
					},
				},
				{"role": "user", "content": "Q1"},
			},
		})
		basis, err := bodybasis.Capture(origBody)
		require.NoError(t, err)
		headers := [][2]string{
			{":method", "POST"},
			{":path", "/v1/responses"},
			{":authority", "gateway.example"},
			{"content-type", "application/json"},
			{managedCallHeader, "50000000-0000-0000-0000-000000000019"},
			{managedAdmissionReleaseHeader, "release-1"},
			{managedAdmissionOccurredHeader, "2026-10-27T10:00:00Z"},
		}
		headers = append(headers, balanceidentity.Snapshot{
			AccountID:            "10000000-0000-0000-0000-000000000001",
			APIKeyID:             "20000000-0000-0000-0000-000000000001",
			CredentialGeneration: "1",
			TenantID:             "30000000-0000-0000-0000-000000000001",
			PrincipalID:          "40000000-0000-0000-0000-000000000001",
		}.Headers()...)
		headers = append(headers, basis.Headers()...)
		require.Equal(t, types.HeaderStopIteration, h.host.CallOnRequestHeaders(h.id, headers, false))
		require.Equal(t, types.ActionPause, h.host.CallOnRequestBody(h.id, mappedBody, true))

		callouts := h.host.GetCalloutAttributesFromContext(h.id)
		require.Len(t, callouts, 1)
		require.False(t, gjson.GetBytes(callouts[0].Body, "input.0.content.0.cache_control").Exists())
		require.Equal(t, doc, gjson.GetBytes(callouts[0].Body, "input.0.content.0.text").String())
		require.Equal(t, managedCacheImplicit, h.ctx.GetContext(managedExecutionContextKey).(*managedExecutionState).cacheMode)
	})

	t.Run("gemini_2_5_flash_image_strips_cachedContent_on_independent_path", func(t *testing.T) {
		h := newManagedHost(t, geminiManagedFixture(t, "gemini-2.5-flash-image", "acct-img"))
		managed := h.cfg.ManagedExecution.(*managedExecutionConfig)
		state := &managedExecutionState{
			config: managed,
		}
		geminiReq := managedProtocolRequest{
			Body: []byte(`{"cachedContent":"cachedContents/legacy","cached_content":"cachedContents/legacy2","contents":[{"role":"user","parts":[{"text":"draw a tree"}]}]}`),
		}
		orig := bytes.Clone(geminiReq.Body)

		applyManagedInRequestPromptCache(state.config, &geminiReq)
		require.False(t, gjson.GetBytes(geminiReq.Body, "cachedContent").Exists())
		require.False(t, gjson.GetBytes(geminiReq.Body, "cached_content").Exists())
		require.Equal(t, "draw a tree", gjson.GetBytes(geminiReq.Body, "contents.0.parts.0.text").String())

		// Also verify prepareManagedIndependentPromptCache strips if invoked directly on unsupported target.
		directReq := managedProtocolRequest{Body: bytes.Clone(orig)}
		outReq, async := prepareManagedIndependentPromptCache(h.ctx, state, bodybasis.Snapshot{}, directReq)
		require.False(t, async)
		require.False(t, gjson.GetBytes(outReq.Body, "cachedContent").Exists())
		require.False(t, gjson.GetBytes(outReq.Body, "cached_content").Exists())
		require.Equal(t, "draw a tree", gjson.GetBytes(outReq.Body, "contents.0.parts.0.text").String())
	})

	t.Run("failover_unsupported_attempt1_strips_supported_attempt2_preserves_original_client_cache_control", func(t *testing.T) {
		clientBody, _ := json.Marshal(map[string]any{
			"model": "qwen-max",
			"messages": []map[string]any{
				{
					"role": "system",
					"content": []map[string]any{
						{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral"}},
					},
				},
				{"role": "user", "content": "Q1"},
			},
		})
		origSnapshot := bytes.Clone(clientBody)

		t.Run("attempt1_unsupported_qwen_max_strips_without_mutating_client_body", func(t *testing.T) {
			h1 := newManagedHost(t, bailianBeijingChatFixture(t, "qwen-max"))
			attempt1 := managedProtocolRequest{Body: clientBody}
			applyManagedInRequestPromptCache(h1.cfg.ManagedExecution.(*managedExecutionConfig), &attempt1)
			require.False(t, gjson.GetBytes(attempt1.Body, "messages.0.content.0.cache_control").Exists())
			// Original client buffer must remain completely untouched for failover!
			require.Equal(t, origSnapshot, clientBody)
		})

		t.Run("attempt2_supported_qwen_plus_preserves_original_client_cache_control", func(t *testing.T) {
			h2 := newManagedHost(t, bailianBeijingChatFixture(t, "qwen-plus"))
			attempt2 := managedProtocolRequest{Body: clientBody}
			applyManagedInRequestPromptCache(h2.cfg.ManagedExecution.(*managedExecutionConfig), &attempt2)
			require.Equal(t, "ephemeral", gjson.GetBytes(attempt2.Body, "messages.0.content.0.cache_control.type").String())
			require.Equal(t, doc, gjson.GetBytes(attempt2.Body, "messages.0.content.0.text").String())
		})
	})

	t.Run("raw_passthrough_with_client_cache_control_on_unsupported_model_remains_byte_identical", func(t *testing.T) {
		cfg := []byte(`{
			"protocol_mode":"passthrough",
			"provider":{
				"type":"qwen",
				"apiTokens":["controlled-upstream-key"],
				"qwenDomain":"dashscope.aliyuncs.com",
				"qwenEnableCompatible":true
			}
		}`)
		vm := wrapper.NewCommonVmCtx("ai-proxy",
			wrapper.ParseConfig(func(value gjson.Result, pluginConfig *config.PluginConfig) error {
				pluginConfig.FromJson(value)
				if err := pluginConfig.Validate(); err != nil {
					return err
				}
				return pluginConfig.Complete()
			}),
			wrapper.ProcessRequestHeaders(onHttpRequestHeader),
			wrapper.ProcessRequestBody(onHttpRequestBody),
		)
		host, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption().WithVMContext(vm).WithPluginConfiguration(cfg))
		t.Cleanup(reset)
		host.RegisterForeignFunction("declare_property", func([]byte) []byte { return []byte{0} })
		host.RegisterForeignFunction("get_log_level", func([]byte) []byte { return []byte{0, 0, 0, 0} })
		require.Equal(t, types.OnVMStartStatusOK, host.StartVM())
		require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())

		id := host.InitializeHttpContext()
		host.CallOnRequestHeaders(id, [][2]string{
			{":authority", "gateway.example"},
			{":path", "/compatible-mode/v1/chat/completions"},
			{":method", "POST"},
			{"content-type", "application/json"},
		}, false)
		rawBody := []byte(`{"model":"qwen-max","messages":[{"role":"system","content":[{"type":"text","text":"doc","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":"Q1"}]}`)
		require.Equal(t, types.ActionContinue, host.CallOnRequestBody(id, rawBody, true))
		require.True(t, bytes.Equal(rawBody, host.GetCurrentRequestBody(id)), "raw passthrough must never strip client cache_control")
	})
}
