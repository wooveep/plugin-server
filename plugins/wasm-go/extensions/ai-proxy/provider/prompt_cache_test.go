package provider

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/ai/balanceidentity"
	"github.com/higress-group/wasm-go/pkg/ai/serviceidentity"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func longStableDocument(label string, repeat int) string {
	unit := "ModelFusion explicit prompt caching verification block for " + label + " containing deterministic technical documentation, API specifications, and compliance policies. "
	return strings.Repeat(unit, repeat)
}

func TestResolvePromptCacheCapabilityMatrix(t *testing.T) {
	bailianBJ := ResolvePromptCacheCapability(PromptCacheTargetInput{
		Supplier:   providerTypeQwen,
		Host:       "dashscope.aliyuncs.com",
		Model:      "qwen-plus",
		WireFormat: WireChatCompletions,
	})
	require.True(t, bailianBJ.Supported)
	require.Equal(t, PromptCacheInRequestBreakpoint, bailianBJ.Mechanism)
	require.Equal(t, int64(1024), bailianBJ.MinPrefixTokens)
	require.Equal(t, "cn-beijing", bailianBJ.Region)

	bailianVL := ResolvePromptCacheCapability(PromptCacheTargetInput{
		Supplier:   providerTypeQwen,
		Host:       "dashscope.aliyuncs.com",
		Model:      "qwen3-vl-plus",
		WireFormat: WireChatCompletions,
	})
	require.True(t, bailianVL.Supported)
	require.Equal(t, PromptCacheInRequestBreakpoint, bailianVL.Mechanism)
	require.Equal(t, int64(1024), bailianVL.MinPrefixTokens)
	require.Equal(t, "cn-beijing", bailianVL.Region)

	for _, model := range []string{
		"qwen3-vl-plus-2025-12-19",
		"qwen3-vl-flash",
		"qwen-vl-max",
		"qwen-vl-plus",
		"qwen3.8-max",
		"qwen3.8-omni-flash",
		"qwen4-max",
	} {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:   providerTypeQwen,
			Host:       "dashscope.aliyuncs.com",
			Model:      model,
			WireFormat: WireChatCompletions,
		})
		require.True(t, cap.Supported, "expected Bailian Beijing model %s to support explicit cache", model)
		require.Equal(t, PromptCacheInRequestBreakpoint, cap.Mechanism)
		require.Equal(t, int64(1024), cap.MinPrefixTokens)
	}

	bailianAnthropicBJ := ResolvePromptCacheCapability(PromptCacheTargetInput{
		Supplier:   providerTypeQwen,
		Host:       "dashscope.aliyuncs.com",
		Model:      "qwen3.5-plus-2026-02-01",
		WireFormat: WireAnthropicMessages,
	})
	require.True(t, bailianAnthropicBJ.Supported)
	require.Equal(t, "cn-beijing", bailianAnthropicBJ.Region)

	claudeCap := ResolvePromptCacheCapability(PromptCacheTargetInput{
		Supplier:   providerTypeClaude,
		Host:       "api.anthropic.com",
		Model:      "claude-sonnet-4-5-20250929",
		WireFormat: WireAnthropicMessages,
	})
	require.True(t, claudeCap.Supported)
	require.Equal(t, PromptCacheInRequestBreakpoint, claudeCap.Mechanism)
	require.Equal(t, int64(1024), claudeCap.MinPrefixTokens)

	claudeOpus46 := ResolvePromptCacheCapability(PromptCacheTargetInput{
		Supplier:   providerTypeClaude,
		Host:       "api.anthropic.com",
		Model:      "claude-opus-4-6",
		WireFormat: WireAnthropicMessages,
	})
	require.True(t, claudeOpus46.Supported)
	require.Equal(t, int64(4096), claudeOpus46.MinPrefixTokens)

	geminiCap := ResolvePromptCacheCapability(PromptCacheTargetInput{
		Supplier:   providerTypeGemini,
		Host:       "generativelanguage.googleapis.com",
		Model:      "gemini-2.5-flash",
		WireFormat: WireGeminiGenerateContent,
	})
	require.True(t, geminiCap.Supported)
	require.Equal(t, PromptCacheIndependentResource, geminiCap.Mechanism)
	require.Equal(t, int64(1024), geminiCap.MinPrefixTokens)

	// Implicit-only, unverified Responses, or unknown targets must fall back to Supported=false.
	for _, input := range []PromptCacheTargetInput{
		{Supplier: providerTypeOpenAI, Host: "api.openai.com", Model: "gpt-4o", WireFormat: WireChatCompletions},
		{Supplier: providerTypeDeepSeek, Host: "api.deepseek.com", Model: "deepseek-chat", WireFormat: WireChatCompletions},
		{Supplier: providerTypeQwen, Host: "dashscope.aliyuncs.com", Model: "qwen-plus", WireFormat: WireOpenAIResponses},
		{Supplier: providerTypeQwen, Host: "dashscope.aliyuncs.com", Model: "qwen-plus", WireFormat: WireOpenAIResponses, ExplicitMechanism: PromptCacheInRequestBreakpoint, ExplicitMinPrefix: 1024},
		{Supplier: providerTypeQwen, Host: "unknown.example.com", Model: "qwen-plus", WireFormat: WireChatCompletions},
		{Supplier: providerTypeQwen, Host: "dashscope.aliyuncs.com", Model: "unknown-model", WireFormat: WireChatCompletions},
		{Supplier: providerTypeQwen, Host: "dashscope.aliyuncs.com", Model: "qwen-mt-plus", WireFormat: WireChatCompletions},
		{Supplier: providerTypeClaude, Host: "api.anthropic.com", Model: "claude-sonnet-4-5", WireFormat: WireChatCompletions},
	} {
		require.False(t, ResolvePromptCacheCapability(input).Supported, "%+v", input)
	}
}

func TestApplyInRequestExplicitPromptCache_BailianAndClaude(t *testing.T) {
	doc := longStableDocument("spec-v1", 80)

	t.Run("bailian chat injects only on last stable block before dynamic user turn", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:   providerTypeQwen,
			Host:       "dashscope.aliyuncs.com",
			Model:      "qwen-plus",
			WireFormat: WireChatCompletions,
		})
		body, err := json.Marshal(map[string]any{
			"model": "qwen-plus",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "What is Q1?"},
			},
		})
		require.NoError(t, err)
		orig := bytes.Clone(body)

		out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
		require.NoError(t, err)
		require.True(t, applied)
		// Input slice must never be mutated.
		require.Equal(t, orig, body)
		require.Equal(t, "ephemeral", gjson.GetBytes(out, "messages.0.content.0.cache_control.type").String())
		require.Equal(t, doc, gjson.GetBytes(out, "messages.0.content.0.text").String())
		require.False(t, gjson.GetBytes(out, "messages.1.content.0.cache_control").Exists())
		require.Equal(t, "What is Q1?", gjson.GetBytes(out, "messages.1.content").String())
	})

	t.Run("claude messages injects on legal system content block", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:   providerTypeClaude,
			Host:       "api.anthropic.com",
			Model:      "claude-sonnet-4-5-20250929",
			WireFormat: WireAnthropicMessages,
		})
		body, err := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-5-20250929",
			"max_tokens": 256,
			"system":     doc,
			"messages": []map[string]any{
				{"role": "user", "content": "Explain section 3"},
			},
		})
		require.NoError(t, err)

		out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
		require.NoError(t, err)
		require.True(t, applied)
		require.True(t, gjson.GetBytes(out, "system").IsArray())
		require.Equal(t, "text", gjson.GetBytes(out, "system.0.type").String())
		require.Equal(t, doc, gjson.GetBytes(out, "system.0.text").String())
		require.Equal(t, "ephemeral", gjson.GetBytes(out, "system.0.cache_control.type").String())
		require.False(t, gjson.GetBytes(out, "messages.0.cache_control").Exists())
	})

	t.Run("short prefix, dynamic-only, and mixed single block do not inject", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:   providerTypeQwen,
			Host:       "dashscope.aliyuncs.com",
			Model:      "qwen-plus",
			WireFormat: WireChatCompletions,
		})
		cases := []map[string]any{
			{
				"model": "qwen-plus",
				"messages": []map[string]any{
					{"role": "system", "content": "short system prompt"},
					{"role": "user", "content": "hi"},
				},
			},
			{
				"model": "qwen-plus",
				"messages": []map[string]any{
					{"role": "user", "content": "only dynamic question"},
				},
			},
			{
				// Long doc and question mixed in one user string without clear boundary.
				"model": "qwen-plus",
				"messages": []map[string]any{
					{"role": "user", "content": doc + "\nQuestion: summarize"},
				},
			},
		}
		for _, tc := range cases {
			body, err := json.Marshal(tc)
			require.NoError(t, err)
			out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
			require.NoError(t, err)
			require.False(t, applied)
			require.Equal(t, body, out)
		}
	})

	t.Run("preserves client-specified breakpoint, position, TTL, and count", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:   providerTypeClaude,
			Host:       "api.anthropic.com",
			Model:      "claude-sonnet-4-5-20250929",
			WireFormat: WireAnthropicMessages,
		})
		body, err := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-5-20250929",
			"max_tokens": 256,
			"system": []map[string]any{
				{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral", "ttl": "1h"}},
				{"type": "text", "text": "extra uncached system note"},
			},
			"messages": []map[string]any{
				{"role": "user", "content": "Q1"},
			},
		})
		require.NoError(t, err)

		out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
		require.NoError(t, err)
		require.False(t, applied)
		require.Equal(t, body, out)
		require.Equal(t, "1h", gjson.GetBytes(out, "system.0.cache_control.ttl").String())
		require.False(t, gjson.GetBytes(out, "system.1.cache_control").Exists())
	})
}

func TestExtractGeminiCacheablePrefixAndBuildBody(t *testing.T) {
	cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
		Supplier:   providerTypeGemini,
		Host:       "generativelanguage.googleapis.com",
		Model:      "gemini-2.5-flash",
		WireFormat: WireGeminiGenerateContent,
	})
	doc := longStableDocument("gemini-doc", 80)

	body, err := json.Marshal(map[string]any{
		"systemInstruction": map[string]any{
			"parts": []map[string]any{{"text": doc}},
		},
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]any{{"text": "Answer Q1"}}},
		},
		"generationConfig": map[string]any{"temperature": 0.2},
	})
	require.NoError(t, err)

	split, ok, err := ExtractGeminiCacheablePrefix(body, cap)
	require.NoError(t, err)
	require.True(t, ok)
	require.GreaterOrEqual(t, split.PrefixTokens, int64(1024))
	require.Equal(t, "models/gemini-2.5-flash", gjson.GetBytes(split.CreateBody, "model").String())
	require.Equal(t, "300s", gjson.GetBytes(split.CreateBody, "ttl").String())
	require.Equal(t, doc, gjson.GetBytes(split.CreateBody, "systemInstruction.parts.0.text").String())

	genBody, err := BuildGeminiCachedGenerateBody(split, "cachedContents/abc123")
	require.NoError(t, err)
	require.Equal(t, "cachedContents/abc123", gjson.GetBytes(genBody, "cachedContent").String())
	require.False(t, gjson.GetBytes(genBody, "systemInstruction").Exists())
	require.Equal(t, "Answer Q1", gjson.GetBytes(genBody, "contents.0.parts.0.text").String())
	require.InDelta(t, 0.2, gjson.GetBytes(genBody, "generationConfig.temperature").Float(), 1e-9)

	// Already carrying cachedContent must not split again.
	_, ok, err = ExtractGeminiCacheablePrefix(genBody, cap)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestPromptCache_BailianResponsesDoesNotInjectCacheControl(t *testing.T) {
	doc := longStableDocument("bailian-responses", 80)
	body, err := json.Marshal(map[string]any{
		"model": "qwen-plus",
		"input": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "What is Q1?"},
		},
	})
	require.NoError(t, err)

	cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
		Supplier:   providerTypeQwen,
		Host:       "dashscope.aliyuncs.com",
		Model:      "qwen-plus",
		WireFormat: WireOpenAIResponses,
	})
	require.False(t, cap.Supported)

	// Even if a caller manually constructs a Responses capability, in-request
	// breakpoint injection must not write cache_control into input[].content[].
	forced := PromptCacheCapability{
		Supported:       true,
		Mechanism:       PromptCacheInRequestBreakpoint,
		MinPrefixTokens: 1024,
		Provider:        providerTypeQwen,
		WireFormat:      WireOpenAIResponses,
		Model:           "qwen-plus",
	}
	out, applied, err := ApplyInRequestExplicitPromptCache(body, forced)
	require.NoError(t, err)
	require.False(t, applied)
	require.Equal(t, body, out)
	require.NotContains(t, string(out), "cache_control")
}

func TestPromptCache_UnmanagedNativeDashScopeFirstEncounterAndShortPrefix(t *testing.T) {
	doc := longStableDocument("native-dashscope", 80)
	var cfg ProviderConfig
	cfg.FromJson(gjson.Parse(`{
		"type":"qwen",
		"apiTokens":["test-token"],
		"qwenDomain":"dashscope.aliyuncs.com",
		"qwenEnableCompatible":false
	}`))
	p, err := (&qwenProviderInitializer{}).CreateProvider(cfg)
	require.NoError(t, err)
	qwen := p.(*qwenProvider)

	t.Run("cold_long_prefix_injects_cache_control_on_native_input_messages", func(t *testing.T) {
		reqBody, err := json.Marshal(map[string]any{
			"model": "qwen-plus",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q1: summarize"},
			},
		})
		require.NoError(t, err)

		headers := http.Header{}
		out, err := qwen.TransformRequestBodyHeaders(newMockMultipartHttpContext(), ApiNameChatCompletion, reqBody, headers)
		require.NoError(t, err)
		require.Equal(t, "ephemeral", gjson.GetBytes(out, "input.messages.0.content.0.cache_control.type").String())
		require.Equal(t, doc, gjson.GetBytes(out, "input.messages.0.content.0.text").String())
		require.False(t, gjson.GetBytes(out, "input.messages.1.cache_control").Exists())
		require.Equal(t, "Q1: summarize", gjson.GetBytes(out, "input.messages.1.content").String())
	})

	t.Run("short_prefix_does_not_inject_cache_control", func(t *testing.T) {
		reqBody, err := json.Marshal(map[string]any{
			"model": "qwen-plus",
			"messages": []map[string]any{
				{"role": "system", "content": "short system prompt"},
				{"role": "user", "content": "hi"},
			},
		})
		require.NoError(t, err)

		headers := http.Header{}
		out, err := qwen.TransformRequestBodyHeaders(newMockMultipartHttpContext(), ApiNameChatCompletion, reqBody, headers)
		require.NoError(t, err)
		require.NotContains(t, string(out), "cache_control")
		require.Equal(t, "short system prompt", gjson.GetBytes(out, "input.messages.0.content").String())
	})
}

func TestPromptCache_OpenAIResponsesNativeBreakpointAndFallbacks(t *testing.T) {
	doc := longStableDocument("openai-responses-v1", 80)

	for _, model := range []string{"gpt-5.6", "gpt-5.6-2026-10-01", "gpt-6.2-sol"} {
		t.Run("positive_"+model, func(t *testing.T) {
			cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
				Supplier:   providerTypeOpenAI,
				Host:       "api.openai.com",
				Model:      model,
				WireFormat: WireOpenAIResponses,
			})
			require.True(t, cap.Supported, "expected OpenAI Responses model %s to support explicit caching", model)
			require.Equal(t, PromptCacheInRequestBreakpoint, cap.Mechanism)
			require.Equal(t, int64(1024), cap.MinPrefixTokens)
			require.Equal(t, 30*time.Minute, cap.DefaultTTL)

			body, err := json.Marshal(map[string]any{
				"model": model,
				"input": []map[string]any{
					{"role": "developer", "content": doc},
					{"role": "user", "content": "What is Q1?"},
				},
			})
			require.NoError(t, err)

			out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
			require.NoError(t, err)
			require.True(t, applied)
			require.Equal(t, "input_text", gjson.GetBytes(out, "input.0.content.0.type").String())
			require.Equal(t, doc, gjson.GetBytes(out, "input.0.content.0.text").String())
			require.Equal(t, "explicit", gjson.GetBytes(out, "input.0.content.0.prompt_cache_breakpoint.mode").String())
			require.False(t, gjson.GetBytes(out, "input.0.content.0.cache_control").Exists())
			require.Equal(t, "What is Q1?", gjson.GetBytes(out, "input.1.content").String())
		})
	}

	t.Run("explicit_binding_override_allowed_for_openai_responses_with_12h_ttl", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:          providerTypeOpenAI,
			Host:              "api.openai.com",
			Model:             "gpt-6.2-sol",
			WireFormat:        WireOpenAIResponses,
			ExplicitMechanism: PromptCacheInRequestBreakpoint,
			ExplicitMinPrefix: 1024,
			ExplicitTTL:       12 * time.Hour,
		})
		require.True(t, cap.Supported)
		require.Equal(t, 12*time.Hour, cap.DefaultTTL)

		body, err := json.Marshal(map[string]any{
			"model": "gpt-6.2-sol",
			"input": []map[string]any{
				{"role": "developer", "content": []map[string]any{{"type": "input_text", "text": doc}}},
				{"role": "user", "content": "Q1"},
			},
		})
		require.NoError(t, err)
		out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
		require.NoError(t, err)
		require.True(t, applied)
		require.Equal(t, "explicit", gjson.GetBytes(out, "input.0.content.0.prompt_cache_breakpoint.mode").String())
		require.Equal(t, "12h", gjson.GetBytes(out, "input.0.content.0.prompt_cache_breakpoint.ttl").String())
	})

	t.Run("negative_older_models_and_non_official_hosts", func(t *testing.T) {
		for _, wire := range []WireFormat{WireOpenAIResponses, WireChatCompletions} {
			for _, tc := range []PromptCacheTargetInput{
				{Supplier: providerTypeOpenAI, Host: "api.openai.com", Model: "gpt-4o", WireFormat: wire},
				{Supplier: providerTypeOpenAI, Host: "api.openai.com", Model: "gpt-4.1", WireFormat: wire},
				{Supplier: providerTypeOpenAI, Host: "api.openai.com", Model: "gpt-5", WireFormat: wire},
				{Supplier: providerTypeOpenAI, Host: "api.openai.com", Model: "gpt-5.5", WireFormat: wire},
				{Supplier: providerTypeOpenAI, Host: "proxy.example.com", Model: "gpt-5.6", WireFormat: wire},
			} {
				require.False(t, ResolvePromptCacheCapability(tc).Supported, "expected unsupported: %+v", tc)
			}
		}
	})

	t.Run("openai_chat_completions_uses_prompt_cache_breakpoint_sync_and_sse", func(t *testing.T) {
		for _, model := range []string{"gpt-5.6", "gpt-5.6-2026-10-01", "gpt-6.2-sol"} {
			for _, stream := range []bool{false, true} {
				cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
					Supplier:   providerTypeOpenAI,
					Host:       "api.openai.com",
					Model:      model,
					WireFormat: WireChatCompletions,
				})
				require.True(t, cap.Supported, "expected OpenAI Chat model %s to support explicit caching", model)
				require.Equal(t, PromptCacheInRequestBreakpoint, cap.Mechanism)
				require.Equal(t, int64(1024), cap.MinPrefixTokens)
				require.Equal(t, 30*time.Minute, cap.DefaultTTL)

				body, err := json.Marshal(map[string]any{
					"model":  model,
					"stream": stream,
					"messages": []map[string]any{
						{"role": "developer", "content": doc},
						{"role": "user", "content": "What is Q1?"},
					},
				})
				require.NoError(t, err)

				out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
				require.NoError(t, err)
				require.True(t, applied)
				require.Equal(t, "text", gjson.GetBytes(out, "messages.0.content.0.type").String())
				require.Equal(t, doc, gjson.GetBytes(out, "messages.0.content.0.text").String())
				require.Equal(t, "explicit", gjson.GetBytes(out, "messages.0.content.0.prompt_cache_breakpoint.mode").String())
				require.False(t, gjson.GetBytes(out, "messages.0.content.0.cache_control").Exists())
				require.Equal(t, "What is Q1?", gjson.GetBytes(out, "messages.1.content").String())
			}
		}
	})

	t.Run("openai_chat_completions_preserves_client_breakpoint_and_ttl", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:    providerTypeOpenAI,
			Host:        "api.openai.com",
			Model:       "gpt-5.6",
			WireFormat:  WireChatCompletions,
			ExplicitTTL: 12 * time.Hour,
		})
		body, err := json.Marshal(map[string]any{
			"model": "gpt-5.6",
			"messages": []map[string]any{
				{
					"role": "developer",
					"content": []map[string]any{
						{"type": "text", "text": doc, "prompt_cache_breakpoint": map[string]string{"mode": "explicit", "ttl": "12h"}},
						{"type": "text", "text": "trailing note"},
					},
				},
				{"role": "user", "content": "Q1"},
			},
		})
		require.NoError(t, err)
		out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
		require.NoError(t, err)
		require.False(t, applied)
		require.Equal(t, body, out)
		require.Equal(t, "12h", gjson.GetBytes(out, "messages.0.content.0.prompt_cache_breakpoint.ttl").String())
		require.False(t, gjson.GetBytes(out, "messages.0.content.1.prompt_cache_breakpoint").Exists())
		require.False(t, gjson.GetBytes(out, "messages.0.content.0.cache_control").Exists())
	})

	t.Run("openai_responses_supports_sync_and_sse_cold_prefix", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:   providerTypeOpenAI,
			Host:       "api.openai.com",
			Model:      "gpt-5.6",
			WireFormat: WireOpenAIResponses,
		})
		for _, stream := range []bool{false, true} {
			body, err := json.Marshal(map[string]any{
				"model":  "gpt-5.6",
				"stream": stream,
				"input": []map[string]any{
					{"role": "developer", "content": doc},
					{"role": "user", "content": "What is Q1?"},
				},
			})
			require.NoError(t, err)
			out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
			require.NoError(t, err)
			require.True(t, applied)
			require.Equal(t, "input_text", gjson.GetBytes(out, "input.0.content.0.type").String())
			require.Equal(t, "explicit", gjson.GetBytes(out, "input.0.content.0.prompt_cache_breakpoint.mode").String())
			require.False(t, gjson.GetBytes(out, "input.0.content.0.cache_control").Exists())
		}
	})

	t.Run("client_supplied_prompt_cache_breakpoint_preserved_verbatim", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:   providerTypeOpenAI,
			Host:       "api.openai.com",
			Model:      "gpt-5.6",
			WireFormat: WireOpenAIResponses,
		})
		body, err := json.Marshal(map[string]any{
			"model": "gpt-5.6",
			"input": []map[string]any{
				{
					"role": "developer",
					"content": []map[string]any{
						{"type": "input_text", "text": doc, "prompt_cache_breakpoint": map[string]string{"mode": "explicit", "ttl": "12h"}},
						{"type": "input_text", "text": "trailing note"},
					},
				},
				{"role": "user", "content": "Q1"},
			},
		})
		require.NoError(t, err)
		out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
		require.NoError(t, err)
		require.False(t, applied)
		require.Equal(t, body, out)
		require.Equal(t, "12h", gjson.GetBytes(out, "input.0.content.0.prompt_cache_breakpoint.ttl").String())
		require.False(t, gjson.GetBytes(out, "input.0.content.1.prompt_cache_breakpoint").Exists())
	})
}

func TestPromptCache_ClaudeOneHourTTLAndClientPreservation(t *testing.T) {
	doc := longStableDocument("claude-ttl-1h", 80)

	t.Run("bound_ttl_3600_emits_1h_breakpoint", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:    providerTypeClaude,
			Host:        "api.anthropic.com",
			Model:       "claude-sonnet-4-5-20250929",
			WireFormat:  WireAnthropicMessages,
			ExplicitTTL: time.Hour,
		})
		require.True(t, cap.Supported)
		require.Equal(t, time.Hour, cap.DefaultTTL)

		body, err := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-5-20250929",
			"max_tokens": 128,
			"system":     doc,
			"messages":   []map[string]any{{"role": "user", "content": "Q1"}},
		})
		require.NoError(t, err)

		out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
		require.NoError(t, err)
		require.True(t, applied)
		require.Equal(t, "ephemeral", gjson.GetBytes(out, "system.0.cache_control.type").String())
		require.Equal(t, "1h", gjson.GetBytes(out, "system.0.cache_control.ttl").String())
	})

	t.Run("default_5m_ttl_omits_ttl_field", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:   providerTypeClaude,
			Host:       "api.anthropic.com",
			Model:      "claude-sonnet-4-5-20250929",
			WireFormat: WireAnthropicMessages,
		})
		body, err := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-5-20250929",
			"max_tokens": 128,
			"system":     doc,
			"messages":   []map[string]any{{"role": "user", "content": "Q1"}},
		})
		require.NoError(t, err)

		out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
		require.NoError(t, err)
		require.True(t, applied)
		require.Equal(t, "ephemeral", gjson.GetBytes(out, "system.0.cache_control.type").String())
		require.False(t, gjson.GetBytes(out, "system.0.cache_control.ttl").Exists())
	})

	t.Run("client_supplied_ttl_preserved_even_when_bound_ttl_is_3600", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:    providerTypeClaude,
			Host:        "api.anthropic.com",
			Model:       "claude-sonnet-4-5-20250929",
			WireFormat:  WireAnthropicMessages,
			ExplicitTTL: time.Hour,
		})
		body, err := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-5-20250929",
			"max_tokens": 128,
			"system": []map[string]any{
				{"type": "text", "text": doc, "cache_control": map[string]string{"type": "ephemeral", "ttl": "5m"}},
			},
			"messages": []map[string]any{{"role": "user", "content": "Q1"}},
		})
		require.NoError(t, err)

		out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
		require.NoError(t, err)
		require.False(t, applied)
		require.Equal(t, body, out)
		require.Equal(t, "5m", gjson.GetBytes(out, "system.0.cache_control.ttl").String())
	})
}

func TestPromptCache_CapabilityTableGeminiNonTextAndBailianBeijingOnly(t *testing.T) {
	// Spec #11: non-text Gemini models must NOT be classified as context-cache supported.
	for _, model := range []string{
		"gemini-2.5-flash-image",
		"gemini-2.5-flash-image-preview",
		"gemini-2.5-flash-preview-tts",
		"gemini-2.5-flash-native-audio-dialog",
		"imagen-3.0-generate-002",
		"veo-2.0-generate-001",
	} {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:   providerTypeGemini,
			Host:       "generativelanguage.googleapis.com",
			Model:      model,
			WireFormat: WireGeminiGenerateContent,
		})
		require.False(t, cap.Supported, "expected non-text Gemini model %s to be unsupported", model)
	}

	// Positive control: standard Gemini text models remain supported.
	for _, model := range []string{"gemini-2.5-flash", "gemini-2.5-flash-lite", "gemini-2.5-pro"} {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:   providerTypeGemini,
			Host:       "generativelanguage.googleapis.com",
			Model:      model,
			WireFormat: WireGeminiGenerateContent,
		})
		require.True(t, cap.Supported, "expected Gemini text model %s to be supported", model)
		require.Equal(t, PromptCacheIndependentResource, cap.Mechanism)
	}

	// Bailian only connects to the Beijing node (dashscope.aliyuncs.com, workspace *.dashscope.aliyuncs.com, cn-beijing / beijing).
	for _, input := range []PromptCacheTargetInput{
		{
			Supplier:   providerTypeQwen,
			Host:       "dashscope.aliyuncs.com",
			Model:      "qwen3.7-plus",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "ws-12345.dashscope.aliyuncs.com",
			Model:      "qwen-plus",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "llm-abc123.cn-beijing.maas.aliyuncs.com",
			Model:      "qwen-plus",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "dashscope.aliyuncs.com",
			Model:      "qwen-doc-turbo",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "llm-abc123.cn-beijing.maas.aliyuncs.com",
			Model:      "qwen-doc-turbo",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:          providerTypeQwen,
			RegionEndpointRef: "cn-beijing",
			Model:             "qwen3.7-plus",
			WireFormat:        WireChatCompletions,
		},
		{
			Supplier:       providerTypeQwen,
			ExplicitRegion: "beijing",
			Model:          "qwen3.7-plus",
			WireFormat:     WireAnthropicMessages,
		},
	} {
		cap := ResolvePromptCacheCapability(input)
		require.True(t, cap.Supported, "expected Bailian Beijing target to be supported: %+v", input)
		require.Equal(t, PromptCacheInRequestBreakpoint, cap.Mechanism)
		require.Equal(t, "cn-beijing", cap.Region)
		require.Equal(t, int64(1024), cap.MinPrefixTokens)
	}

	// Non-Beijing Bailian endpoints/regions and implicit-only qwen-max must return Supported=false.
	for _, input := range []PromptCacheTargetInput{
		{
			Supplier:   providerTypeQwen,
			Host:       "dashscope.aliyuncs.com",
			Model:      "qwen-max",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "ws-12345.dashscope.aliyuncs.com",
			Model:      "qwen-max",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "llm-abc123.cn-beijing.maas.aliyuncs.com",
			Model:      "qwen-max",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "llm-abc123.ap-southeast-1.maas.aliyuncs.com",
			Model:      "qwen-plus",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "llm-abc123.us-east-1.maas.aliyuncs.com",
			Model:      "qwen3.7-plus",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "dashscope-intl.aliyuncs.com",
			Model:      "qwen3.5-plus-2026-02-01",
			WireFormat: WireAnthropicMessages,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "dashscope-us.aliyuncs.com",
			Model:      "qwen3.7-plus",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "ws-intl.dashscope.aliyuncs.com",
			Model:      "qwen-plus",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:   providerTypeQwen,
			Host:       "ws-us.dashscope.aliyuncs.com",
			Model:      "qwen-plus",
			WireFormat: WireChatCompletions,
		},
		{
			Supplier:          providerTypeQwen,
			RegionEndpointRef: "ap-southeast-1",
			Model:             "qwen-plus",
			WireFormat:        WireChatCompletions,
		},
		{
			Supplier:          providerTypeQwen,
			RegionEndpointRef: "us-east-1",
			Model:             "qwen3.7-plus",
			WireFormat:        WireChatCompletions,
		},
		{
			Supplier:       providerTypeQwen,
			ExplicitRegion: "us-virginia",
			Model:          "qwen3.7-plus",
			WireFormat:     WireAnthropicMessages,
		},
		{
			Supplier:       providerTypeQwen,
			Host:           "dashscope-intl.aliyuncs.com",
			ExplicitRegion: "cn-beijing",
			Model:          "qwen-plus",
			WireFormat:     WireChatCompletions,
		},
	} {
		require.False(t, ResolvePromptCacheCapability(input).Supported, "expected unsupported Bailian target: %+v", input)
	}
}

func TestPromptCache_StablePrefixBoundaryForMultimodalQuestion(t *testing.T) {
	doc := longStableDocument("vl-stable-doc", 80)
	longQuestion := longStableDocument("dynamic-user-question", 80)

	capChat := ResolvePromptCacheCapability(PromptCacheTargetInput{
		Supplier:   providerTypeQwen,
		Host:       "dashscope.aliyuncs.com",
		Model:      "qwen3-vl-plus",
		WireFormat: WireChatCompletions,
	})
	require.True(t, capChat.Supported)

	t.Run("fixed_document_plus_question_is_marked", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"model": "qwen3-vl-plus",
			"messages": []map[string]any{
				{
					"role": "user",
					"content": []map[string]any{
						{"type": "text", "text": doc},
						{"type": "text", "text": "Summarize section 2."},
					},
				},
			},
		})
		require.NoError(t, err)

		out, applied, err := ApplyInRequestExplicitPromptCache(body, capChat)
		require.NoError(t, err)
		require.True(t, applied)
		require.Equal(t, "ephemeral", gjson.GetBytes(out, "messages.0.content.0.cache_control.type").String())
		require.False(t, gjson.GetBytes(out, "messages.0.content.1.cache_control").Exists())
	})

	t.Run("single_user_message_long_question_plus_image_is_not_marked_chat", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"model": "qwen3-vl-plus",
			"messages": []map[string]any{
				{
					"role": "user",
					"content": []map[string]any{
						{"type": "text", "text": longQuestion},
						{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/chart.png"}},
					},
				},
			},
		})
		require.NoError(t, err)

		out, applied, err := ApplyInRequestExplicitPromptCache(body, capChat)
		require.NoError(t, err)
		require.False(t, applied)
		require.Equal(t, body, out)
		require.NotContains(t, string(out), "cache_control")
	})

	t.Run("single_user_message_long_question_plus_image_is_not_marked_dashscope_multimodal", func(t *testing.T) {
		capMM := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:   providerTypeQwen,
			Host:       "dashscope.aliyuncs.com",
			Model:      "qwen3-vl-plus",
			WireFormat: WireDashScopeMultimodal,
		})
		require.True(t, capMM.Supported)

		body, err := json.Marshal(map[string]any{
			"model": "qwen3-vl-plus",
			"input": map[string]any{
				"messages": []map[string]any{
					{
						"role": "user",
						"content": []map[string]any{
							{"text": longQuestion},
							{"image": "https://example.com/chart.png"},
						},
					},
				},
			},
		})
		require.NoError(t, err)

		out, applied, err := ApplyInRequestExplicitPromptCache(body, capMM)
		require.NoError(t, err)
		require.False(t, applied)
		require.Equal(t, body, out)
		require.NotContains(t, string(out), "cache_control")
	})
}

func TestPromptCache_UnmanagedGeminiChatCreateReuseShortAndFallback(t *testing.T) {
	doc := longStableDocument("unmanaged-gemini", 90)
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	origNow := unmanagedGeminiPromptCacheNow
	t.Cleanup(func() {
		unmanagedGeminiPromptCacheNow = origNow
		globalUnmanagedGeminiPromptCache.Reset()
	})
	unmanagedGeminiPromptCacheNow = func() time.Time { return fixedNow }
	globalUnmanagedGeminiPromptCache.Reset()

	newGeminiHost := func(t *testing.T) (proxytest.HostEmulator, *geminiProvider) {
		t.Helper()
		var cfg ProviderConfig
		cfg.FromJson(gjson.Parse(`{
			"type":"gemini",
			"apiTokens":["unmanaged-gemini-key"]
		}`))
		p, err := (&geminiProviderInitializer{}).CreateProvider(cfg)
		require.NoError(t, err)
		gp := p.(*geminiProvider)

		vm := wrapper.NewCommonVmCtx("ai-proxy-gemini-test",
			wrapper.ProcessRequestHeaders(func(ctx wrapper.HttpContext, _ struct{}) types.Action {
				_ = gp.OnRequestHeaders(ctx, ApiNameChatCompletion)
				return types.HeaderStopIteration
			}),
			wrapper.ProcessRequestBody(func(ctx wrapper.HttpContext, _ struct{}, body []byte) types.Action {
				action, reqErr := gp.OnRequestBody(ctx, ApiNameChatCompletion, body)
				require.NoError(t, reqErr)
				return action
			}),
		)
		host, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption().WithVMContext(vm))
		t.Cleanup(reset)
		host.RegisterForeignFunction("declare_property", func([]byte) []byte { return []byte{0} })
		host.RegisterForeignFunction("get_log_level", func([]byte) []byte { return []byte{0, 0, 0, 0} })
		require.Equal(t, types.OnVMStartStatusOK, host.StartVM())
		require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())
		require.NoError(t, host.SetProperty([]string{serviceidentity.Property}, []byte("{}")))
		return host, gp
	}

	reqHeaders := append([][2]string{
		{":method", "POST"},
		{":path", "/v1/chat/completions"},
		{":authority", "gateway.example"},
		{"content-type", "application/json"},
	}, balanceidentity.Snapshot{
		AccountID:            "10000000-0000-0000-0000-000000000001",
		APIKeyID:             "20000000-0000-0000-0000-000000000001",
		CredentialGeneration: "1",
		TenantID:             "30000000-0000-0000-0000-000000000001",
		PrincipalID:          "40000000-0000-0000-0000-000000000001",
	}.Headers()...)

	t.Run("cold_create_then_warm_reuse", func(t *testing.T) {
		globalUnmanagedGeminiPromptCache.Reset()
		host, _ := newGeminiHost(t)

		body1, err := json.Marshal(map[string]any{
			"model": "gemini-2.5-flash",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		require.NoError(t, err)

		id1 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id1, reqHeaders, false))
		require.Equal(t, types.ActionPause, host.CallOnRequestBody(id1, body1, true))

		callouts1 := host.GetCalloutAttributesFromContext(id1)
		require.Len(t, callouts1, 1, "cold unmanaged Gemini request must call /v1beta/cachedContents")
		require.Equal(t, "models/gemini-2.5-flash", gjson.GetBytes(callouts1[0].Body, "model").String())
		require.Equal(t, doc, gjson.GetBytes(callouts1[0].Body, "systemInstruction.parts.0.text").String())

		host.CallOnHttpCallResponse(callouts1[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/unmanaged-1","expireTime":"2026-11-21T10:05:00Z"}`),
		)
		finalBody1 := host.GetCurrentRequestBody(id1)
		require.Equal(t, "cachedContents/unmanaged-1", gjson.GetBytes(finalBody1, "cachedContent").String())
		require.False(t, gjson.GetBytes(finalBody1, "system_instruction").Exists())
		require.False(t, gjson.GetBytes(finalBody1, "systemInstruction").Exists())
		require.Equal(t, "Q1", gjson.GetBytes(finalBody1, "contents.0.parts.0.text").String())

		// Warm reuse on Q2 with same prefix: 0 create callouts.
		body2, err := json.Marshal(map[string]any{
			"model": "gemini-2.5-flash",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q2"},
			},
		})
		require.NoError(t, err)

		id2 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id2, reqHeaders, false))
		require.Equal(t, types.ActionContinue, host.CallOnRequestBody(id2, body2, true))
		require.Empty(t, host.GetCalloutAttributesFromContext(id2), "warm reuse must issue 0 create calls")

		finalBody2 := host.GetCurrentRequestBody(id2)
		require.Equal(t, "cachedContents/unmanaged-1", gjson.GetBytes(finalBody2, "cachedContent").String())
		require.Equal(t, "Q2", gjson.GetBytes(finalBody2, "contents.0.parts.0.text").String())
	})

	t.Run("short_prefix_skips_create_and_sends_normal_generation", func(t *testing.T) {
		globalUnmanagedGeminiPromptCache.Reset()
		host, _ := newGeminiHost(t)

		shortBody, err := json.Marshal(map[string]any{
			"model": "gemini-2.5-flash",
			"messages": []map[string]any{
				{"role": "system", "content": "short system prompt"},
				{"role": "user", "content": "hi"},
			},
		})
		require.NoError(t, err)

		id := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id, reqHeaders, false))
		require.Equal(t, types.ActionContinue, host.CallOnRequestBody(id, shortBody, true))
		require.Empty(t, host.GetCalloutAttributesFromContext(id))

		finalBody := host.GetCurrentRequestBody(id)
		require.False(t, gjson.GetBytes(finalBody, "cachedContent").Exists())
		require.Equal(t, "short system prompt", gjson.GetBytes(finalBody, "system_instruction.parts.0.text").String())
	})

	t.Run("create_failure_falls_back_to_normal_full_prompt_generation", func(t *testing.T) {
		globalUnmanagedGeminiPromptCache.Reset()
		host, _ := newGeminiHost(t)

		body, err := json.Marshal(map[string]any{
			"model": "gemini-2.5-flash",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q-fallback"},
			},
		})
		require.NoError(t, err)

		id := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id, reqHeaders, false))
		require.Equal(t, types.ActionPause, host.CallOnRequestBody(id, body, true))

		callouts := host.GetCalloutAttributesFromContext(id)
		require.Len(t, callouts, 1)
		host.CallOnHttpCallResponse(callouts[0].CalloutID,
			[][2]string{{":status", "500"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"error":{"code":500,"message":"upstream failure"}}`),
		)

		finalBody := host.GetCurrentRequestBody(id)
		require.False(t, gjson.GetBytes(finalBody, "cachedContent").Exists())
		require.Equal(t, doc, gjson.GetBytes(finalBody, "system_instruction.parts.0.text").String())
		require.Equal(t, "Q-fallback", gjson.GetBytes(finalBody, "contents.0.parts.0.text").String())
	})
}

func TestPromptCache_UnmanagedOpenAIRewritableEntryInjectsBreakpoint(t *testing.T) {
	doc := longStableDocument("unmanaged-openai-r4", 80)

	runOpenAIRequest := func(t *testing.T, cfgJSON string, apiName ApiName, path string, body []byte) []byte {
		t.Helper()
		var cfg ProviderConfig
		cfg.FromJson(gjson.Parse(cfgJSON))
		p, err := (&openaiProviderInitializer{}).CreateProvider(cfg)
		require.NoError(t, err)
		op := p.(*openaiProvider)

		vm := wrapper.NewCommonVmCtx("ai-proxy-openai-test",
			wrapper.ProcessRequestHeaders(func(ctx wrapper.HttpContext, _ struct{}) types.Action {
				_ = op.OnRequestHeaders(ctx, apiName)
				return types.HeaderStopIteration
			}),
			wrapper.ProcessRequestBody(func(ctx wrapper.HttpContext, _ struct{}, reqBody []byte) types.Action {
				action, reqErr := op.OnRequestBody(ctx, apiName, reqBody)
				require.NoError(t, reqErr)
				return action
			}),
		)
		host, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption().WithVMContext(vm))
		defer reset()
		host.RegisterForeignFunction("declare_property", func([]byte) []byte { return []byte{0} })
		host.RegisterForeignFunction("get_log_level", func([]byte) []byte { return []byte{0, 0, 0, 0} })
		require.Equal(t, types.OnVMStartStatusOK, host.StartVM())
		require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())

		id := host.InitializeHttpContext()
		headers := [][2]string{
			{":method", "POST"},
			{":path", path},
			{":authority", "gateway.example"},
			{"content-type", "application/json"},
		}
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id, headers, false))
		require.Equal(t, types.ActionContinue, host.CallOnRequestBody(id, body, true))
		return host.GetCurrentRequestBody(id)
	}

	t.Run("chat_completions_gpt56_injects_breakpoint", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"model": "gpt-5.6",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		require.NoError(t, err)

		out := runOpenAIRequest(t, `{"type":"openai","apiTokens":["sk-test"]}`, ApiNameChatCompletion, "/v1/chat/completions", body)
		require.Equal(t, "explicit", gjson.GetBytes(out, "messages.0.content.0.prompt_cache_breakpoint.mode").String())
		require.False(t, gjson.GetBytes(out, "messages.0.content.0.cache_control").Exists())
	})

	t.Run("responses_gpt56_injects_breakpoint", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"model": "gpt-5.6",
			"input": []map[string]any{
				{"role": "developer", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		require.NoError(t, err)

		out := runOpenAIRequest(t, `{"type":"openai","apiTokens":["sk-test"]}`, ApiNameResponses, "/v1/responses", body)
		require.Equal(t, "explicit", gjson.GetBytes(out, "input.0.content.0.prompt_cache_breakpoint.mode").String())
		require.False(t, gjson.GetBytes(out, "input.0.content.0.cache_control").Exists())
	})

	t.Run("original_protocol_and_custom_proxy_domain_do_not_inject", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"model": "gpt-5.6",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		require.NoError(t, err)

		outOrig := runOpenAIRequest(t, `{"type":"openai","protocol":"original","apiTokens":["sk-test"]}`, ApiNameChatCompletion, "/v1/chat/completions", body)
		require.False(t, gjson.GetBytes(outOrig, "messages.0.content.0.prompt_cache_breakpoint").Exists())

		outProxy := runOpenAIRequest(t, `{"type":"openai","openaiCustomUrl":"https://proxy.example.com/v1/chat/completions","apiTokens":["sk-test"]}`, ApiNameChatCompletion, "/v1/chat/completions", body)
		require.False(t, gjson.GetBytes(outProxy, "messages.0.content.0.prompt_cache_breakpoint").Exists())
	})
}

func TestPromptCache_OpenAIRequestLevelTTLOverridesBindingDefault(t *testing.T) {
	doc := longStableDocument("openai-req-ttl", 80)

	t.Run("chat_inherits_request_level_30m_over_binding_12h", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:    providerTypeOpenAI,
			Host:        "api.openai.com",
			Model:       "gpt-5.6",
			WireFormat:  WireChatCompletions,
			ExplicitTTL: 12 * time.Hour,
		})
		require.True(t, cap.Supported)
		require.Equal(t, 12*time.Hour, cap.DefaultTTL)

		body, err := json.Marshal(map[string]any{
			"model":                "gpt-5.6",
			"prompt_cache_options": map[string]any{"ttl": "30m"},
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		require.NoError(t, err)

		out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
		require.NoError(t, err)
		require.True(t, applied)
		require.Equal(t, "explicit", gjson.GetBytes(out, "messages.0.content.0.prompt_cache_breakpoint.mode").String())
		require.Equal(t, "30m", gjson.GetBytes(out, "messages.0.content.0.prompt_cache_breakpoint.ttl").String())
	})

	t.Run("responses_inherits_request_level_30m_over_binding_12h", func(t *testing.T) {
		cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
			Supplier:    providerTypeOpenAI,
			Host:        "api.openai.com",
			Model:       "gpt-5.6",
			WireFormat:  WireOpenAIResponses,
			ExplicitTTL: 12 * time.Hour,
		})
		require.True(t, cap.Supported)
		require.Equal(t, 12*time.Hour, cap.DefaultTTL)

		body, err := json.Marshal(map[string]any{
			"model":                "gpt-5.6",
			"prompt_cache_options": map[string]any{"ttl": "30m"},
			"input": []map[string]any{
				{"role": "developer", "content": doc},
				{"role": "user", "content": "Q1"},
			},
		})
		require.NoError(t, err)

		out, applied, err := ApplyInRequestExplicitPromptCache(body, cap)
		require.NoError(t, err)
		require.True(t, applied)
		require.Equal(t, "explicit", gjson.GetBytes(out, "input.0.content.0.prompt_cache_breakpoint.mode").String())
		require.Equal(t, "30m", gjson.GetBytes(out, "input.0.content.0.prompt_cache_breakpoint.ttl").String())
	})
}

func TestPromptCache_GeminiStablePrefixBoundaryWithQuestionAndImage(t *testing.T) {
	cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
		Supplier:   providerTypeGemini,
		Host:       "generativelanguage.googleapis.com",
		Model:      "gemini-2.5-flash",
		WireFormat: WireGeminiGenerateContent,
	})
	require.True(t, cap.Supported)

	longQuestion := longStableDocument("gemini-dynamic-question", 180)
	fixedDoc := longStableDocument("gemini-fixed-doc", 90)
	imgPart := map[string]any{
		"inlineData": map[string]any{
			"mimeType": "image/png",
			"data":     "iVBORw0KGgo=",
		},
	}

	t.Run("single_turn_long_question_plus_image_not_cached", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"contents": []map[string]any{
				{
					"role": "user",
					"parts": []map[string]any{
						{"text": longQuestion},
						imgPart,
					},
				},
			},
		})
		require.NoError(t, err)

		_, ok, err := ExtractGeminiCacheablePrefix(body, cap)
		require.NoError(t, err)
		require.False(t, ok, "single turn dynamic question + image must not be moved into cachedContents")
	})

	t.Run("single_turn_image_plus_long_question_not_cached", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"contents": []map[string]any{
				{
					"role": "user",
					"parts": []map[string]any{
						imgPart,
						{"text": longQuestion},
					},
				},
			},
		})
		require.NoError(t, err)

		_, ok, err := ExtractGeminiCacheablePrefix(body, cap)
		require.NoError(t, err)
		require.False(t, ok, "single turn image + dynamic question must not be moved into cachedContents")
	})

	t.Run("system_instruction_plus_question_and_image_is_cached", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"systemInstruction": map[string]any{
				"parts": []map[string]any{{"text": fixedDoc}},
			},
			"contents": []map[string]any{
				{
					"role": "user",
					"parts": []map[string]any{
						{"text": "What is in this chart?"},
						imgPart,
					},
				},
			},
		})
		require.NoError(t, err)

		split, ok, err := ExtractGeminiCacheablePrefix(body, cap)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, fixedDoc, gjson.GetBytes(split.CreateBody, "systemInstruction.parts.0.text").String())
		require.False(t, gjson.GetBytes(split.CreateBody, "contents").Exists())
		require.Len(t, split.SuffixContents, 1)
		require.Equal(t, "What is in this chart?", gjson.GetBytes(split.SuffixContents[0], "parts.0.text").String())
		require.Equal(t, "image/png", gjson.GetBytes(split.SuffixContents[0], "parts.1.inlineData.mimeType").String())
	})

	t.Run("fixed_doc_plus_question_and_image_caches_only_fixed_doc", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"contents": []map[string]any{
				{
					"role": "user",
					"parts": []map[string]any{
						{"text": fixedDoc},
						{"text": "Compare this chart with section 2."},
						imgPart,
					},
				},
			},
		})
		require.NoError(t, err)

		split, ok, err := ExtractGeminiCacheablePrefix(body, cap)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, fixedDoc, gjson.GetBytes(split.CreateBody, "contents.0.parts.0.text").String())
		require.Len(t, gjson.GetBytes(split.CreateBody, "contents.0.parts").Array(), 1)
		require.Len(t, split.SuffixContents, 1)
		require.Equal(t, "Compare this chart with section 2.", gjson.GetBytes(split.SuffixContents[0], "parts.0.text").String())
		require.Equal(t, "image/png", gjson.GetBytes(split.SuffixContents[0], "parts.1.inlineData.mimeType").String())
	})
}

func TestStripExplicitPromptCacheFields(t *testing.T) {
	t.Run("chat_completions_strips_cache_control_and_openai_breakpoints_without_mutating_input", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"model":                "gpt-4o",
			"prompt_cache_options": map[string]any{"ttl": "12h"},
			"tools": []map[string]any{
				{
					"type":          "function",
					"cache_control": map[string]string{"type": "ephemeral"},
					"function": map[string]any{
						"name": "lookup",
						"parameters": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"cache_control": map[string]any{"type": "string"},
							},
						},
					},
				},
			},
			"messages": []map[string]any{
				{
					"role":                    "system",
					"cache_control":           map[string]string{"type": "ephemeral"},
					"prompt_cache_breakpoint": map[string]string{"mode": "explicit"},
					"content": []map[string]any{
						{
							"type":                    "text",
							"text":                    "stable instructions",
							"cache_control":           map[string]string{"type": "ephemeral"},
							"prompt_cache_breakpoint": map[string]string{"mode": "explicit", "ttl": "30m"},
						},
					},
				},
				{"role": "user", "content": "mention cache_control literally"},
			},
		})
		require.NoError(t, err)
		orig := bytes.Clone(body)

		out, stripped, err := StripExplicitPromptCacheFields(WireChatCompletions, body)
		require.NoError(t, err)
		require.True(t, stripped)
		require.Equal(t, orig, body, "input byte slice must never be mutated")
		require.False(t, gjson.GetBytes(out, "prompt_cache_options").Exists())
		require.False(t, gjson.GetBytes(out, "tools.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(out, "messages.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(out, "messages.0.prompt_cache_breakpoint").Exists())
		require.False(t, gjson.GetBytes(out, "messages.0.content.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(out, "messages.0.content.0.prompt_cache_breakpoint").Exists())
		// Text and tool schema properties are preserved verbatim.
		require.Equal(t, "stable instructions", gjson.GetBytes(out, "messages.0.content.0.text").String())
		require.Equal(t, "mention cache_control literally", gjson.GetBytes(out, "messages.1.content").String())
		require.Equal(t, "string", gjson.GetBytes(out, "tools.0.function.parameters.properties.cache_control.type").String())
		require.False(t, HasExplicitPromptCacheMarker(out, WireChatCompletions))
	})

	t.Run("openai_responses_strips_input_markers_and_options", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"model":                "qwen-plus",
			"cache_control":        map[string]string{"type": "ephemeral"},
			"prompt_cache_options": map[string]any{"ttl": "30m"},
			"input": []map[string]any{
				{
					"role":          "developer",
					"cache_control": map[string]string{"type": "ephemeral"},
					"content": []map[string]any{
						{
							"type":                    "input_text",
							"text":                    "system doc",
							"cache_control":           map[string]string{"type": "ephemeral"},
							"prompt_cache_breakpoint": map[string]string{"mode": "explicit"},
						},
					},
				},
				{"role": "user", "content": "Q1"},
			},
		})
		require.NoError(t, err)

		out, stripped, err := StripExplicitPromptCacheFields(WireOpenAIResponses, body)
		require.NoError(t, err)
		require.True(t, stripped)
		require.False(t, gjson.GetBytes(out, "cache_control").Exists())
		require.False(t, gjson.GetBytes(out, "prompt_cache_options").Exists())
		require.False(t, gjson.GetBytes(out, "input.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(out, "input.0.content.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(out, "input.0.content.0.prompt_cache_breakpoint").Exists())
		require.Equal(t, "system doc", gjson.GetBytes(out, "input.0.content.0.text").String())
		require.Equal(t, "Q1", gjson.GetBytes(out, "input.1.content").String())
		require.False(t, HasExplicitPromptCacheMarker(out, WireOpenAIResponses))
	})

	t.Run("anthropic_messages_strips_system_tools_messages_and_nested_tool_result", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"model":         "claude-unsupported",
			"cache_control": map[string]string{"type": "ephemeral"},
			"system": []map[string]any{
				{"type": "text", "text": "sys", "cache_control": map[string]string{"type": "ephemeral"}},
			},
			"tools": []map[string]any{
				{"name": "t1", "cache_control": map[string]string{"type": "ephemeral"}},
			},
			"messages": []map[string]any{
				{
					"role": "user",
					"content": []map[string]any{
						{
							"type":        "tool_result",
							"tool_use_id": "tu_1",
							"content": []map[string]any{
								{"type": "text", "text": "result text", "cache_control": map[string]string{"type": "ephemeral"}},
							},
						},
					},
				},
			},
		})
		require.NoError(t, err)

		out, stripped, err := StripExplicitPromptCacheFields(WireAnthropicMessages, body)
		require.NoError(t, err)
		require.True(t, stripped)
		require.False(t, gjson.GetBytes(out, "cache_control").Exists())
		require.False(t, gjson.GetBytes(out, "system.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(out, "tools.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(out, "messages.0.content.0.content.0.cache_control").Exists())
		require.Equal(t, "sys", gjson.GetBytes(out, "system.0.text").String())
		require.Equal(t, "result text", gjson.GetBytes(out, "messages.0.content.0.content.0.text").String())
		require.False(t, HasExplicitPromptCacheMarker(out, WireAnthropicMessages))
	})

	t.Run("dashscope_strips_input_messages_and_parameters_tools", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"model": "qwen-max",
			"input": map[string]any{
				"messages": []map[string]any{
					{
						"role":          "system",
						"cache_control": map[string]string{"type": "ephemeral"},
						"content": []map[string]any{
							{"text": "dashscope doc", "cache_control": map[string]string{"type": "ephemeral"}},
						},
					},
				},
			},
			"parameters": map[string]any{
				"tools": []map[string]any{
					{"type": "function", "cache_control": map[string]string{"type": "ephemeral"}},
				},
			},
		})
		require.NoError(t, err)

		out, stripped, err := StripExplicitPromptCacheFields(WireDashScopeText, body)
		require.NoError(t, err)
		require.True(t, stripped)
		require.False(t, gjson.GetBytes(out, "input.messages.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(out, "input.messages.0.content.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(out, "parameters.tools.0.cache_control").Exists())
		require.Equal(t, "dashscope doc", gjson.GetBytes(out, "input.messages.0.content.0.text").String())
	})

	t.Run("gemini_strips_cachedContent_and_cached_content", func(t *testing.T) {
		body := []byte(`{"cachedContent":"cachedContents/abc","cached_content":"cachedContents/def","contents":[{"role":"user","parts":[{"text":"draw a cat"}]}]}`)
		orig := bytes.Clone(body)

		out, stripped, err := StripExplicitPromptCacheFields(WireGeminiGenerateContent, body)
		require.NoError(t, err)
		require.True(t, stripped)
		require.Equal(t, orig, body)
		require.False(t, gjson.GetBytes(out, "cachedContent").Exists())
		require.False(t, gjson.GetBytes(out, "cached_content").Exists())
		require.Equal(t, "draw a cat", gjson.GetBytes(out, "contents.0.parts.0.text").String())
	})

	t.Run("noop_when_no_cache_fields_present", func(t *testing.T) {
		body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`)
		out, stripped, err := StripExplicitPromptCacheFields(WireChatCompletions, body)
		require.NoError(t, err)
		require.False(t, stripped)
		require.Equal(t, body, out)
	})
}

func TestPromptCache_UnmanagedProvidersStripUnsupportedAndPreserveSupported(t *testing.T) {
	t.Run("qwen_compatible_strips_on_qwen_max_and_responses_preserves_on_qwen_plus", func(t *testing.T) {
		var cfg ProviderConfig
		cfg.FromJson(gjson.Parse(`{
			"type":"qwen",
			"apiTokens":["test-token"],
			"qwenDomain":"dashscope.aliyuncs.com",
			"qwenEnableCompatible":true
		}`))
		p, err := (&qwenProviderInitializer{}).CreateProvider(cfg)
		require.NoError(t, err)
		qwen := p.(*qwenProvider)

		// Unsupported qwen-max: strip cache_control.
		maxReq := []byte(`{"model":"qwen-max","messages":[{"role":"system","content":[{"type":"text","text":"doc","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":"hi"}]}`)
		outMax, err := qwen.TransformRequestBodyHeaders(newMockMultipartHttpContext(), ApiNameChatCompletion, maxReq, http.Header{})
		require.NoError(t, err)
		require.False(t, gjson.GetBytes(outMax, "messages.0.content.0.cache_control").Exists())
		require.Equal(t, "doc", gjson.GetBytes(outMax, "messages.0.content.0.text").String())

		// Unsupported Bailian Responses: strip cache_control.
		respReq := []byte(`{"model":"qwen-plus","input":[{"role":"developer","content":[{"type":"input_text","text":"doc","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":"hi"}]}`)
		outResp, err := qwen.TransformRequestBodyHeaders(newMockMultipartHttpContext(), ApiNameResponses, respReq, http.Header{})
		require.NoError(t, err)
		require.False(t, gjson.GetBytes(outResp, "input.0.content.0.cache_control").Exists())
		require.Equal(t, "doc", gjson.GetBytes(outResp, "input.0.content.0.text").String())

		// Supported qwen-plus: preserve client cache_control verbatim.
		plusReq := []byte(`{"model":"qwen-plus","messages":[{"role":"system","content":[{"type":"text","text":"doc","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":"hi"}]}`)
		outPlus, err := qwen.TransformRequestBodyHeaders(newMockMultipartHttpContext(), ApiNameChatCompletion, plusReq, http.Header{})
		require.NoError(t, err)
		require.Equal(t, "ephemeral", gjson.GetBytes(outPlus, "messages.0.content.0.cache_control.type").String())
	})

	runProviderRequest := func(t *testing.T, p Provider, apiName ApiName, path string, body []byte) []byte {
		t.Helper()
		hdrHandler := p.(RequestHeadersHandler)
		bodyHandler := p.(RequestBodyHandler)
		vm := wrapper.NewCommonVmCtx("ai-proxy-strip-provider-test",
			wrapper.ProcessRequestHeaders(func(ctx wrapper.HttpContext, _ struct{}) types.Action {
				_ = hdrHandler.OnRequestHeaders(ctx, apiName)
				return types.HeaderStopIteration
			}),
			wrapper.ProcessRequestBody(func(ctx wrapper.HttpContext, _ struct{}, reqBody []byte) types.Action {
				action, reqErr := bodyHandler.OnRequestBody(ctx, apiName, reqBody)
				require.NoError(t, reqErr)
				return action
			}),
		)
		host, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption().WithVMContext(vm))
		defer reset()
		host.RegisterForeignFunction("declare_property", func([]byte) []byte { return []byte{0} })
		host.RegisterForeignFunction("get_log_level", func([]byte) []byte { return []byte{0, 0, 0, 0} })
		require.Equal(t, types.OnVMStartStatusOK, host.StartVM())
		require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())

		id := host.InitializeHttpContext()
		headers := [][2]string{
			{":method", "POST"},
			{":path", path},
			{":authority", "gateway.example"},
			{"content-type", "application/json"},
		}
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id, headers, false))
		require.Equal(t, types.ActionContinue, host.CallOnRequestBody(id, body, true))
		return host.GetCurrentRequestBody(id)
	}

	t.Run("openai_strips_on_gpt_4o_chat_and_responses", func(t *testing.T) {
		var cfg ProviderConfig
		cfg.FromJson(gjson.Parse(`{"type":"openai","apiTokens":["sk-test"]}`))
		p, err := (&openaiProviderInitializer{}).CreateProvider(cfg)
		require.NoError(t, err)

		chatReq := []byte(`{"model":"gpt-4o","prompt_cache_options":{"ttl":"30m"},"messages":[{"role":"system","content":[{"type":"text","text":"doc","cache_control":{"type":"ephemeral"},"prompt_cache_breakpoint":{"mode":"explicit"}}]},{"role":"user","content":"hi"}]}`)
		outChat := runProviderRequest(t, p, ApiNameChatCompletion, "/v1/chat/completions", chatReq)
		require.False(t, gjson.GetBytes(outChat, "prompt_cache_options").Exists())
		require.False(t, gjson.GetBytes(outChat, "messages.0.content.0.cache_control").Exists())
		require.False(t, gjson.GetBytes(outChat, "messages.0.content.0.prompt_cache_breakpoint").Exists())
		require.Equal(t, "doc", gjson.GetBytes(outChat, "messages.0.content.0.text").String())

		respReq := []byte(`{"model":"gpt-4o","prompt_cache_options":{"ttl":"12h"},"input":[{"role":"developer","content":[{"type":"input_text","text":"doc","prompt_cache_breakpoint":{"mode":"explicit"}}]},{"role":"user","content":"hi"}]}`)
		outResp := runProviderRequest(t, p, ApiNameResponses, "/v1/responses", respReq)
		require.False(t, gjson.GetBytes(outResp, "prompt_cache_options").Exists())
		require.False(t, gjson.GetBytes(outResp, "input.0.content.0.prompt_cache_breakpoint").Exists())
		require.Equal(t, "doc", gjson.GetBytes(outResp, "input.0.content.0.text").String())
	})

	t.Run("claude_strips_on_unsupported_model_preserves_on_supported", func(t *testing.T) {
		var cfg ProviderConfig
		cfg.FromJson(gjson.Parse(`{"type":"claude","apiTokens":["sk-ant-test"]}`))
		p, err := (&claudeProviderInitializer{}).CreateProvider(cfg)
		require.NoError(t, err)

		unsupportedReq := []byte(`{"model":"claude-2.1","max_tokens":64,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`)
		outUnsupported := runProviderRequest(t, p, ApiNameAnthropicMessages, "/v1/messages", unsupportedReq)
		require.False(t, gjson.GetBytes(outUnsupported, "system.0.cache_control").Exists())
		require.Equal(t, "sys", gjson.GetBytes(outUnsupported, "system.0.text").String())

		supportedReq := []byte(`{"model":"claude-sonnet-4-5-20250929","max_tokens":64,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":"hi"}]}`)
		outSupported := runProviderRequest(t, p, ApiNameAnthropicMessages, "/v1/messages", supportedReq)
		require.Equal(t, "1h", gjson.GetBytes(outSupported, "system.0.cache_control.ttl").String())
	})

	t.Run("gemini_strips_cachedContent_on_gemini_2_5_flash_image", func(t *testing.T) {
		vm := wrapper.NewCommonVmCtx("ai-proxy-gemini-strip-test",
			wrapper.ProcessRequestHeaders(func(ctx wrapper.HttpContext, _ struct{}) types.Action {
				return types.HeaderStopIteration
			}),
			wrapper.ProcessRequestBody(func(ctx wrapper.HttpContext, _ struct{}, body []byte) types.Action {
				var cfg ProviderConfig
				cfg.FromJson(gjson.Parse(`{"type":"gemini","apiTokens":["gem-key"]}`))
				p, err := (&geminiProviderInitializer{}).CreateProvider(cfg)
				require.NoError(t, err)
				g := p.(*geminiProvider)
				ctx.SetContext(ctxKeyFinalRequestModel, "gemini-2.5-flash-image")
				action, err := g.applyUnmanagedGeminiPromptCache(ctx, body, false)
				require.NoError(t, err)
				return action
			}),
		)
		host, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption().WithVMContext(vm))
		defer reset()
		host.RegisterForeignFunction("declare_property", func([]byte) []byte { return []byte{0} })
		host.RegisterForeignFunction("get_log_level", func([]byte) []byte { return []byte{0, 0, 0, 0} })
		require.Equal(t, types.OnVMStartStatusOK, host.StartVM())
		require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())

		id := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id, [][2]string{
			{":method", "POST"},
			{":path", "/v1beta/models/gemini-2.5-flash-image:generateContent"},
			{":authority", "gateway.example"},
			{"content-type", "application/json"},
		}, false))
		raw := []byte(`{"cachedContent":"cachedContents/old","contents":[{"role":"user","parts":[{"text":"generate image"}]}]}`)
		require.Equal(t, types.ActionContinue, host.CallOnRequestBody(id, raw, true))
		replaced := host.GetCurrentRequestBody(id)
		require.False(t, gjson.GetBytes(replaced, "cachedContent").Exists())
		require.Equal(t, "generate image", gjson.GetBytes(replaced, "contents.0.parts.0.text").String())
	})

	t.Run("original_passthrough_never_strips_explicit_cache_fields", func(t *testing.T) {
		var cfg ProviderConfig
		cfg.FromJson(gjson.Parse(`{
			"type":"qwen",
			"protocol":"original",
			"apiTokens":["test-token"],
			"qwenDomain":"dashscope.aliyuncs.com",
			"qwenEnableCompatible":true
		}`))
		p, err := (&qwenProviderInitializer{}).CreateProvider(cfg)
		require.NoError(t, err)
		qwen := p.(*qwenProvider)

		raw := []byte(`{"model":"qwen-max","messages":[{"role":"system","content":[{"type":"text","text":"doc","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":"hi"}]}`)
		out, err := qwen.TransformRequestBodyHeaders(newMockMultipartHttpContext(), ApiNameChatCompletion, raw, http.Header{})
		require.NoError(t, err)
		require.Equal(t, "ephemeral", gjson.GetBytes(out, "messages.0.content.0.cache_control.type").String())
	})
}
