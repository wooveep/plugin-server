package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/ai/balanceidentity"
	"github.com/higress-group/wasm-go/pkg/ai/serviceidentity"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/resp"
)

type simulatedSharedRedis struct {
	mu       sync.Mutex
	values   map[string]string
	ttlMS    map[string]int64
	getCalls int
	setCalls int
}

func newSimulatedSharedRedis() *simulatedSharedRedis {
	return &simulatedSharedRedis{
		values: make(map[string]string),
		ttlMS:  make(map[string]int64),
	}
}

func (s *simulatedSharedRedis) handleCallout(t *testing.T, host proxytest.HostEmulator, callout proxytest.RedisCalloutAttribute) {
	t.Helper()
	val, _, err := resp.NewReader(bytes.NewReader(callout.Query)).ReadValue()
	require.NoError(t, err, "redis callout must be valid RESP")
	arr := val.Array()
	require.GreaterOrEqual(t, len(arr), 2, "redis command must have op and key")
	op := strings.ToUpper(arr[0].String())
	key := arr[1].String()

	s.mu.Lock()
	switch op {
	case "GET":
		s.getCalls++
		stored, ok := s.values[key]
		s.mu.Unlock()
		if !ok {
			host.CallOnRedisCallResponse(callout.CalloutID, 0, []byte("$-1\r\n"))
			return
		}
		host.CallOnRedisCallResponse(callout.CalloutID, 0, []byte(fmt.Sprintf("$%d\r\n%s\r\n", len(stored), stored)))
	case "SET":
		s.setCalls++
		if len(arr) >= 3 {
			s.values[key] = arr[2].String()
		}
		if len(arr) >= 5 && strings.EqualFold(arr[3].String(), "PX") {
			if ttl, parseErr := strconv.ParseInt(arr[4].String(), 10, 64); parseErr == nil {
				s.ttlMS[key] = ttl
			}
		}
		s.mu.Unlock()
		host.CallOnRedisCallResponse(callout.CalloutID, 0, []byte("+OK\r\n"))
	default:
		s.mu.Unlock()
		t.Fatalf("unexpected redis command: %s", op)
	}
}

func (s *simulatedSharedRedis) drain(t *testing.T, host proxytest.HostEmulator, contextID uint32) int {
	t.Helper()
	total := 0
	for _, cid := range []uint32{contextID, proxytest.PluginContextID} {
		callouts := host.GetRedisCalloutAttributesFromContext(cid)
		for _, callout := range callouts {
			s.handleCallout(t, host, callout)
		}
		total += len(callouts)
	}
	return total
}

type unmanagedGeminiTestPluginConfig struct {
	provider *geminiProvider
}

func newUnmanagedGeminiTestHost(t *testing.T, apiKey string, withRedis bool) (proxytest.HostEmulator, func()) {
	t.Helper()
	providerObj := map[string]any{
		"type":      "gemini",
		"apiTokens": []string{apiKey},
	}
	if withRedis {
		providerObj["redis"] = map[string]any{
			"service_name": "redis.default.svc.cluster.local",
			"service_port": 6379,
			"database":     1,
			"timeout":      1500,
		}
	}
	pluginCfgBytes, err := json.Marshal(providerObj)
	require.NoError(t, err)

	vm := wrapper.NewCommonVmCtx("ai-proxy-gemini-r4-test",
		wrapper.ParseConfig(func(json gjson.Result, cfg *unmanagedGeminiTestPluginConfig) error {
			var providerCfg ProviderConfig
			providerCfg.FromJson(json)
			if err := providerCfg.Validate(); err != nil {
				return err
			}
			p, err := CreateProvider(providerCfg)
			if err != nil {
				return err
			}
			cfg.provider = p.(*geminiProvider)
			return nil
		}),
		wrapper.ProcessRequestHeaders(func(ctx wrapper.HttpContext, cfg unmanagedGeminiTestPluginConfig) types.Action {
			cfg.provider.config.SetApiTokenInUse(ctx)
			_ = cfg.provider.OnRequestHeaders(ctx, ApiNameChatCompletion)
			return types.HeaderStopIteration
		}),
		wrapper.ProcessRequestBody(func(ctx wrapper.HttpContext, cfg unmanagedGeminiTestPluginConfig, body []byte) types.Action {
			action, reqErr := cfg.provider.OnRequestBody(ctx, ApiNameChatCompletion, body)
			require.NoError(t, reqErr)
			return action
		}),
	)
	host, reset := proxytest.NewHostEmulator(
		proxytest.NewEmulatorOption().
			WithVMContext(vm).
			WithPluginConfiguration(pluginCfgBytes),
	)
	var once sync.Once
	cleanup := func() { once.Do(reset) }
	t.Cleanup(cleanup)
	host.RegisterForeignFunction("declare_property", func([]byte) []byte { return []byte{0} })
	host.RegisterForeignFunction("get_log_level", func([]byte) []byte { return []byte{0, 0, 0, 0} })
	require.Equal(t, types.OnVMStartStatusOK, host.StartVM())
	require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())
	return host, cleanup
}

// installKeyAuthBalanceFilterState installs the request-scoped FilterState
// marker written by key-auth's removeBalanceIdentityHeaders() after stripping
// client-supplied x-modelfusion-* headers and before installing authenticated
// balanceidentity headers.
func installKeyAuthBalanceFilterState(t *testing.T, host proxytest.HostEmulator) {
	t.Helper()
	require.NoError(t, host.SetProperty([]string{serviceidentity.Property}, []byte("{}")))
}

func geminiBalanceIdentityHeaders(tenantID, principalID string) [][2]string {
	headers := [][2]string{
		{":method", "POST"},
		{":path", "/v1/chat/completions"},
		{":authority", "gateway.example"},
		{"content-type", "application/json"},
	}
	headers = append(headers, balanceidentity.Snapshot{
		AccountID:            "10000000-0000-0000-0000-000000000001",
		APIKeyID:             "20000000-0000-0000-0000-000000000001",
		CredentialGeneration: "1",
		TenantID:             tenantID,
		PrincipalID:          principalID,
	}.Headers()...)
	return headers
}

func collectAllEmulatorLogs(host proxytest.HostEmulator) string {
	var all []string
	all = append(all, host.GetTraceLogs()...)
	all = append(all, host.GetDebugLogs()...)
	all = append(all, host.GetInfoLogs()...)
	all = append(all, host.GetWarnLogs()...)
	all = append(all, host.GetErrorLogs()...)
	all = append(all, host.GetCriticalLogs()...)
	return strings.Join(all, "\n")
}

// Spec #5 (P1 R3): Unmanaged Gemini creation must NEVER log API key, headers,
// request prefix, or response body at INFO, WARN, or DEBUG levels.
func TestPromptCache_UnmanagedGeminiCreationNeverLogsSecretsOrPrefix(t *testing.T) {
	const (
		apiKeyMarker = "SYNTHETIC-GEMINI-KEY-SECRET-98765"
		prefixMarker = "SYNTHETIC-PREFIX-DOC-SECRET-54321"
		respMarker   = "SYNTHETIC-RESPONSE-SECRET-11223"
		tenant1      = "30000000-0000-0000-0000-000000000001"
		user1        = "40000000-0000-0000-0000-000000000001"
	)
	doc := longStableDocument(prefixMarker, 90)
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	origNow := unmanagedGeminiPromptCacheNow
	t.Cleanup(func() {
		unmanagedGeminiPromptCacheNow = origNow
		globalUnmanagedGeminiPromptCache.Reset()
	})
	unmanagedGeminiPromptCacheNow = func() time.Time { return fixedNow }

	for _, tc := range []struct {
		name       string
		status     string
		respBody   string
		wantCached bool
	}{
		{
			name:       "create_success_no_secret_or_prefix_in_logs",
			status:     "200",
			respBody:   fmt.Sprintf(`{"name":"cachedContents/%s","expireTime":"2026-11-21T10:05:00Z"}`, respMarker),
			wantCached: true,
		},
		{
			name:       "create_failure_fallback_no_secret_or_prefix_in_logs",
			status:     "500",
			respBody:   fmt.Sprintf(`{"error":{"code":500,"message":"upstream detail %s"}}`, respMarker),
			wantCached: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			globalUnmanagedGeminiPromptCache.Reset()
			host, _ := newUnmanagedGeminiTestHost(t, apiKeyMarker, false)
			installKeyAuthBalanceFilterState(t, host)
			body, err := json.Marshal(map[string]any{
				"model": "gemini-2.5-flash",
				"messages": []map[string]any{
					{"role": "system", "content": doc},
					{"role": "user", "content": "Q1"},
				},
			})
			require.NoError(t, err)

			id := host.InitializeHttpContext()
			require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id, geminiBalanceIdentityHeaders(tenant1, user1), false))
			require.Equal(t, types.ActionPause, host.CallOnRequestBody(id, body, true))

			callouts := host.GetCalloutAttributesFromContext(id)
			require.Len(t, callouts, 1)
			require.Contains(t, callouts[0].Headers, [2]string{geminiApiKeyHeader, apiKeyMarker}, "callout must send the real API key header")
			host.CallOnHttpCallResponse(callouts[0].CalloutID,
				[][2]string{{":status", tc.status}, {"content-type", "application/json"}},
				nil,
				[]byte(tc.respBody),
			)

			finalBody := host.GetCurrentRequestBody(id)
			if tc.wantCached {
				require.Equal(t, "cachedContents/"+respMarker, gjson.GetBytes(finalBody, "cachedContent").String())
			} else {
				require.False(t, gjson.GetBytes(finalBody, "cachedContent").Exists())
			}

			allLogs := collectAllEmulatorLogs(host)
			require.NotContains(t, allLogs, apiKeyMarker, "API key must NEVER appear in any gateway log level")
			require.NotContains(t, allLogs, prefixMarker, "user prefix must NEVER appear in any gateway log level")
			require.NotContains(t, allLogs, respMarker, "response body must NEVER appear in any gateway log level")
		})
	}
}

// Spec #6 (P2 R4): Unmanaged Gemini must isolate cachedContents by authenticated
// FilterState tenant/user and provider credential, and must NEVER trust spoofed
// raw x-modelfusion-* headers when authenticated FilterState is absent.
func TestPromptCache_UnmanagedGeminiTenantUserCredentialAndMissingIdentityIsolation(t *testing.T) {
	const (
		tenantA = "30000000-0000-0000-0000-000000000001"
		tenantB = "30000000-0000-0000-0000-000000000002"
		user1   = "40000000-0000-0000-0000-000000000001"
		user2   = "40000000-0000-0000-0000-000000000002"
	)
	doc := longStableDocument("unmanaged-isolation", 90)
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	origNow := unmanagedGeminiPromptCacheNow
	t.Cleanup(func() {
		unmanagedGeminiPromptCacheNow = origNow
		globalUnmanagedGeminiPromptCache.Reset()
	})
	unmanagedGeminiPromptCacheNow = func() time.Time { return fixedNow }

	makeBody := func(q string) []byte {
		b, err := json.Marshal(map[string]any{
			"model": "gemini-2.5-flash",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{"role": "user", "content": q},
			},
		})
		require.NoError(t, err)
		return b
	}

	t.Run("same_user_reuses_different_user_and_tenant_create_new", func(t *testing.T) {
		globalUnmanagedGeminiPromptCache.Reset()
		host, _ := newUnmanagedGeminiTestHost(t, "gemini-key-a", false)
		installKeyAuthBalanceFilterState(t, host)

		// 1. Tenant A, User 1 creates resource-a1.
		id1 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id1, geminiBalanceIdentityHeaders(tenantA, user1), false))
		require.Equal(t, types.ActionPause, host.CallOnRequestBody(id1, makeBody("Q1-A1"), true))
		callouts1 := host.GetCalloutAttributesFromContext(id1)
		require.Len(t, callouts1, 1)
		host.CallOnHttpCallResponse(callouts1[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/res-a1","expireTime":"2026-11-21T11:00:00Z"}`),
		)
		require.Equal(t, "cachedContents/res-a1", gjson.GetBytes(host.GetCurrentRequestBody(id1), "cachedContent").String())

		// 2. Same Tenant A, same User 1 reuses resource-a1 (0 creates).
		id2 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id2, geminiBalanceIdentityHeaders(tenantA, user1), false))
		require.Equal(t, types.ActionContinue, host.CallOnRequestBody(id2, makeBody("Q2-A1"), true))
		require.Empty(t, host.GetCalloutAttributesFromContext(id2))
		require.Equal(t, "cachedContents/res-a1", gjson.GetBytes(host.GetCurrentRequestBody(id2), "cachedContent").String())

		// 3. Same Tenant A, DIFFERENT User 2 must create its own resource (1 create).
		id3 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id3, geminiBalanceIdentityHeaders(tenantA, user2), false))
		require.Equal(t, types.ActionPause, host.CallOnRequestBody(id3, makeBody("Q1-A2"), true))
		callouts3 := host.GetCalloutAttributesFromContext(id3)
		require.Len(t, callouts3, 1, "different user in same tenant must create a separate resource")
		host.CallOnHttpCallResponse(callouts3[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/res-a2","expireTime":"2026-11-21T11:00:00Z"}`),
		)
		require.Equal(t, "cachedContents/res-a2", gjson.GetBytes(host.GetCurrentRequestBody(id3), "cachedContent").String())

		// 4. DIFFERENT Tenant B, same User 1 must create its own resource (1 create).
		id4 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id4, geminiBalanceIdentityHeaders(tenantB, user1), false))
		require.Equal(t, types.ActionPause, host.CallOnRequestBody(id4, makeBody("Q1-B1"), true))
		callouts4 := host.GetCalloutAttributesFromContext(id4)
		require.Len(t, callouts4, 1, "different tenant must create a separate resource")
		host.CallOnHttpCallResponse(callouts4[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/res-b1","expireTime":"2026-11-21T11:00:00Z"}`),
		)
		require.Equal(t, "cachedContents/res-b1", gjson.GetBytes(host.GetCurrentRequestBody(id4), "cachedContent").String())
	})

	t.Run("different_provider_credential_creates_new", func(t *testing.T) {
		globalUnmanagedGeminiPromptCache.Reset()
		hostA, resetA := newUnmanagedGeminiTestHost(t, "gemini-key-account-1", false)
		installKeyAuthBalanceFilterState(t, hostA)
		idA := hostA.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, hostA.CallOnRequestHeaders(idA, geminiBalanceIdentityHeaders(tenantA, user1), false))
		require.Equal(t, types.ActionPause, hostA.CallOnRequestBody(idA, makeBody("Q1-cred1"), true))
		calloutsA := hostA.GetCalloutAttributesFromContext(idA)
		require.Len(t, calloutsA, 1)
		hostA.CallOnHttpCallResponse(calloutsA[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/cred1","expireTime":"2026-11-21T11:00:00Z"}`),
		)
		resetA()

		// Same tenant + user + prefix, but different provider API key -> must create new!
		hostB, _ := newUnmanagedGeminiTestHost(t, "gemini-key-account-2", false)
		installKeyAuthBalanceFilterState(t, hostB)
		idB := hostB.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, hostB.CallOnRequestHeaders(idB, geminiBalanceIdentityHeaders(tenantA, user1), false))
		require.Equal(t, types.ActionPause, hostB.CallOnRequestBody(idB, makeBody("Q2-cred2"), true))
		calloutsB := hostB.GetCalloutAttributesFromContext(idB)
		require.Len(t, calloutsB, 1, "different provider credential must create a separate resource")
	})

	t.Run("missing_trusted_identity_creates_for_current_request_without_sharing", func(t *testing.T) {
		globalUnmanagedGeminiPromptCache.Reset()
		host, _ := newUnmanagedGeminiTestHost(t, "gemini-key-anon", true)
		installKeyAuthBalanceFilterState(t, host)

		anonHeaders := [][2]string{
			{":method", "POST"},
			{":path", "/v1/chat/completions"},
			{":authority", "gateway.example"},
			{"content-type", "application/json"},
		}

		// Q1 without identity: creates resource for THIS request only.
		id1 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id1, anonHeaders, false))
		require.Equal(t, types.ActionPause, host.CallOnRequestBody(id1, makeBody("Q1-anon"), true))
		require.Empty(t, host.GetRedisCalloutAttributesFromContext(id1), "missing identity must NOT query Redis")
		callouts1 := host.GetCalloutAttributesFromContext(id1)
		require.Len(t, callouts1, 1)
		host.CallOnHttpCallResponse(callouts1[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/anon-once-1","expireTime":"2026-11-21T11:00:00Z"}`),
		)
		require.Equal(t, "cachedContents/anon-once-1", gjson.GetBytes(host.GetCurrentRequestBody(id1), "cachedContent").String())
		require.Empty(t, host.GetRedisCalloutAttributesFromContext(id1), "missing identity must NOT persist to Redis")
		require.Empty(t, host.GetRedisCalloutAttributesFromContext(proxytest.PluginContextID), "missing identity must NOT persist to Redis in background")

		// Q2 without identity: must NOT reuse Q1's resource; creates its own.
		id2 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id2, anonHeaders, false))
		require.Equal(t, types.ActionPause, host.CallOnRequestBody(id2, makeBody("Q2-anon"), true))
		require.Empty(t, host.GetRedisCalloutAttributesFromContext(id2), "missing identity must NOT query Redis")
		callouts2 := host.GetCalloutAttributesFromContext(id2)
		require.Len(t, callouts2, 1, "missing identity must never reuse another request's resource")
		host.CallOnHttpCallResponse(callouts2[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/anon-once-2","expireTime":"2026-11-21T11:00:00Z"}`),
		)
		require.Equal(t, "cachedContents/anon-once-2", gjson.GetBytes(host.GetCurrentRequestBody(id2), "cachedContent").String())
		require.Empty(t, host.GetRedisCalloutAttributesFromContext(id2), "missing identity must NOT persist to Redis")
	})

	t.Run("spoofed_raw_headers_without_filterstate_never_share", func(t *testing.T) {
		globalUnmanagedGeminiPromptCache.Reset()
		// Route WITHOUT key-auth: serviceidentity.Property FilterState is NOT set.
		host, _ := newUnmanagedGeminiTestHost(t, "gemini-key-spoof", true)

		spoofedHeaders := geminiBalanceIdentityHeaders(tenantA, user1)

		// Q1 sends valid-format spoofed x-modelfusion-* headers without key-auth FilterState:
		// must create for THIS request only and NEVER query or write Redis/SharedData/memory.
		id1 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id1, spoofedHeaders, false))
		require.Equal(t, types.ActionPause, host.CallOnRequestBody(id1, makeBody("Q1-spoof"), true))
		require.Empty(t, host.GetRedisCalloutAttributesFromContext(id1), "spoofed raw headers without FilterState must NOT query Redis")
		callouts1 := host.GetCalloutAttributesFromContext(id1)
		require.Len(t, callouts1, 1)
		host.CallOnHttpCallResponse(callouts1[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/spoof-once-1","expireTime":"2026-11-21T11:00:00Z"}`),
		)
		require.Equal(t, "cachedContents/spoof-once-1", gjson.GetBytes(host.GetCurrentRequestBody(id1), "cachedContent").String())
		require.Empty(t, host.GetRedisCalloutAttributesFromContext(id1), "spoofed raw headers without FilterState must NOT persist to Redis")
		require.Empty(t, host.GetRedisCalloutAttributesFromContext(proxytest.PluginContextID), "spoofed raw headers without FilterState must NOT persist to Redis in background")

		// Q2 sends the exact same spoofed headers: must NOT reuse Q1's resource!
		id2 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id2, spoofedHeaders, false))
		require.Equal(t, types.ActionPause, host.CallOnRequestBody(id2, makeBody("Q2-spoof"), true))
		require.Empty(t, host.GetRedisCalloutAttributesFromContext(id2), "spoofed raw headers without FilterState must NOT query Redis")
		callouts2 := host.GetCalloutAttributesFromContext(id2)
		require.Len(t, callouts2, 1, "spoofed raw headers without authenticated FilterState must NEVER share cachedContents across requests")
		host.CallOnHttpCallResponse(callouts2[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/spoof-once-2","expireTime":"2026-11-21T11:00:00Z"}`),
		)
		require.Equal(t, "cachedContents/spoof-once-2", gjson.GetBytes(host.GetCurrentRequestBody(id2), "cachedContent").String())
		require.Empty(t, host.GetRedisCalloutAttributesFromContext(id2), "spoofed raw headers without FilterState must NOT persist to Redis")
	})

	t.Run("serviceidentity_filterstate_reuses_within_service_principal", func(t *testing.T) {
		globalUnmanagedGeminiPromptCache.Reset()
		host, _ := newUnmanagedGeminiTestHost(t, "gemini-key-svc", false)
		svcSnap := serviceidentity.Snapshot{
			Service:              "ai-memory",
			APIKeyID:             "20000000-0000-4000-8000-000000000009",
			CredentialGeneration: "1",
			TenantID:             tenantA,
			PrincipalID:          user1,
		}
		stateRaw, err := json.Marshal(svcSnap)
		require.NoError(t, err)
		require.NoError(t, host.SetProperty([]string{serviceidentity.Property}, stateRaw))

		svcHeaders := append([][2]string{
			{":method", "POST"},
			{":path", "/v1/chat/completions"},
			{":authority", "gateway.example"},
			{"content-type", "application/json"},
		}, svcSnap.Headers()...)

		id1 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id1, svcHeaders, false))
		require.Equal(t, types.ActionPause, host.CallOnRequestBody(id1, makeBody("Q1-svc"), true))
		callouts1 := host.GetCalloutAttributesFromContext(id1)
		require.Len(t, callouts1, 1)
		host.CallOnHttpCallResponse(callouts1[0].CalloutID,
			[][2]string{{":status", "200"}, {"content-type", "application/json"}},
			nil,
			[]byte(`{"name":"cachedContents/svc-1","expireTime":"2026-11-21T11:00:00Z"}`),
		)

		id2 := host.InitializeHttpContext()
		require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id2, svcHeaders, false))
		require.Equal(t, types.ActionContinue, host.CallOnRequestBody(id2, makeBody("Q2-svc"), true))
		require.Empty(t, host.GetCalloutAttributesFromContext(id2))
		require.Equal(t, "cachedContents/svc-1", gjson.GetBytes(host.GetCurrentRequestBody(id2), "cachedContent").String())
	})
}

// Spec #5 (P2 R4): Unmanaged Gemini cross-Pod reuse wired via normal plugin
// config parsing (NO test setters), verified with two independent plugin instances.
func TestPromptCache_UnmanagedGeminiCrossPodRedisReuse(t *testing.T) {
	const (
		tenant1 = "30000000-0000-0000-0000-000000000001"
		user1   = "40000000-0000-0000-0000-000000000001"
	)
	doc := longStableDocument("unmanaged-cross-pod", 90)
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	origNow := unmanagedGeminiPromptCacheNow
	t.Cleanup(func() {
		unmanagedGeminiPromptCacheNow = origNow
		globalUnmanagedGeminiPromptCache.Reset()
	})
	unmanagedGeminiPromptCacheNow = func() time.Time { return fixedNow }
	globalUnmanagedGeminiPromptCache.Reset()

	sharedRedis := newSimulatedSharedRedis()

	// Pod 1: initialized through normal config parsing with trusted Redis config.
	hostPod1, resetPod1 := newUnmanagedGeminiTestHost(t, "gemini-key-pod", true)
	installKeyAuthBalanceFilterState(t, hostPod1)
	body1, err := json.Marshal(map[string]any{
		"model": "gemini-2.5-flash",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q1-pod1"},
		},
	})
	require.NoError(t, err)

	id1 := hostPod1.InitializeHttpContext()
	require.Equal(t, types.HeaderStopIteration, hostPod1.CallOnRequestHeaders(id1, geminiBalanceIdentityHeaders(tenant1, user1), false))
	require.Equal(t, types.ActionPause, hostPod1.CallOnRequestBody(id1, body1, true))

	// Pod 1 issues real Redis GET -> miss -> dispatches POST /v1beta/cachedContents.
	require.Equal(t, 1, sharedRedis.drain(t, hostPod1, id1))
	require.Equal(t, 1, sharedRedis.getCalls)

	callouts1 := hostPod1.GetCalloutAttributesFromContext(id1)
	require.Len(t, callouts1, 1)
	hostPod1.CallOnHttpCallResponse(callouts1[0].CalloutID,
		[][2]string{{":status", "200"}, {"content-type", "application/json"}},
		nil,
		[]byte(`{"name":"cachedContents/pod1-shared-1h","expireTime":"2026-11-21T11:00:00Z"}`),
	)
	require.Equal(t, 1, sharedRedis.drain(t, hostPod1, id1))
	require.Equal(t, 1, sharedRedis.setCalls)
	for _, ttl := range sharedRedis.ttlMS {
		require.Equal(t, int64(time.Hour/time.Millisecond), ttl, "Redis TTL must match supplier expireTime")
	}
	resetPod1()

	// Pod 2: completely independent plugin instance initialized through normal
	// config parsing (fresh worker memory AND empty SharedData), same shared Redis.
	globalUnmanagedGeminiPromptCache.Reset()
	hostPod2, _ := newUnmanagedGeminiTestHost(t, "gemini-key-pod", true)
	installKeyAuthBalanceFilterState(t, hostPod2)
	body2, err := json.Marshal(map[string]any{
		"model": "gemini-2.5-flash",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q2-pod2"},
		},
	})
	require.NoError(t, err)

	id2 := hostPod2.InitializeHttpContext()
	require.Equal(t, types.HeaderStopIteration, hostPod2.CallOnRequestHeaders(id2, geminiBalanceIdentityHeaders(tenant1, user1), false))
	require.Equal(t, types.ActionPause, hostPod2.CallOnRequestBody(id2, body2, true))

	// Pod 2 issues real Redis GET -> hit -> reuses Pod 1's resource with 0 create calls!
	require.Equal(t, 1, sharedRedis.drain(t, hostPod2, id2))
	require.Equal(t, 2, sharedRedis.getCalls)
	require.Empty(t, hostPod2.GetCalloutAttributesFromContext(id2), "Pod 2 must reuse via Redis with 0 create calls")
	finalBody2 := hostPod2.GetCurrentRequestBody(id2)
	require.Equal(t, "cachedContents/pod1-shared-1h", gjson.GetBytes(finalBody2, "cachedContent").String())
	require.Equal(t, "Q2-pod2", gjson.GetBytes(finalBody2, "contents.0.parts.0.text").String())
}

func TestPromptCache_UnmanagedGeminiRedisConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "missing_service_name",
			raw:     `{"type":"gemini","apiTokens":["k"],"redis":{"service_port":6379}}`,
			wantErr: "missing service_name",
		},
		{
			name:    "invalid_service_port",
			raw:     `{"type":"gemini","apiTokens":["k"],"redis":{"service_name":"redis.local","service_port":70000}}`,
			wantErr: "invalid service_port",
		},
		{
			name:    "invalid_timeout",
			raw:     `{"type":"gemini","apiTokens":["k"],"redis":{"service_name":"redis.local","timeout":0}}`,
			wantErr: "invalid timeout",
		},
		{
			name:    "invalid_database",
			raw:     `{"type":"gemini","apiTokens":["k"],"redis":{"service_name":"redis.local","database":-1}}`,
			wantErr: "invalid database",
		},
		{
			name: "valid_snake_case_defaults",
			raw:  `{"type":"gemini","apiTokens":["k"],"redis":{"service_name":"redis.local"}}`,
		},
		{
			name: "valid_camel_case",
			raw:  `{"type":"gemini","apiTokens":["k"],"promptCacheRedis":{"serviceName":"redis.local","servicePort":6380,"timeout":2000}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg ProviderConfig
			cfg.FromJson(gjson.Parse(tc.raw))
			err := cfg.Validate()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.NotNil(t, cfg.promptCacheRedis)
			}
		})
	}
}

// Spec #8 (P2 R3): Unmanaged Gemini cancelled Q1 persists created resource for Q2
// and does not resume/generate on Q1.
func TestPromptCache_UnmanagedGeminiCancelledQ1PersistsResourceForQ2(t *testing.T) {
	const (
		tenant1 = "30000000-0000-0000-0000-000000000001"
		user1   = "40000000-0000-0000-0000-000000000001"
	)
	doc := longStableDocument("unmanaged-cancel", 90)
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	origNow := unmanagedGeminiPromptCacheNow
	t.Cleanup(func() {
		unmanagedGeminiPromptCacheNow = origNow
		globalUnmanagedGeminiPromptCache.Reset()
	})
	unmanagedGeminiPromptCacheNow = func() time.Time { return fixedNow }
	globalUnmanagedGeminiPromptCache.Reset()

	sharedRedis := newSimulatedSharedRedis()
	host, _ := newUnmanagedGeminiTestHost(t, "gemini-key-cancel", true)
	installKeyAuthBalanceFilterState(t, host)

	body1, err := json.Marshal(map[string]any{
		"model": "gemini-2.5-flash",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q1-cancelled"},
		},
	})
	require.NoError(t, err)

	id1 := host.InitializeHttpContext()
	require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id1, geminiBalanceIdentityHeaders(tenant1, user1), false))
	require.Equal(t, types.ActionPause, host.CallOnRequestBody(id1, body1, true))
	require.Equal(t, 1, sharedRedis.drain(t, host, id1))

	callouts1 := host.GetCalloutAttributesFromContext(id1)
	require.Len(t, callouts1, 1)

	// Q1 cancels while /v1beta/cachedContents is still in flight.
	host.CompleteHttpContext(id1)

	// Provider returns a valid 1-hour resource after Q1 is already cancelled.
	host.CallOnHttpCallResponse(callouts1[0].CalloutID,
		[][2]string{{":status", "200"}, {"content-type", "application/json"}},
		nil,
		[]byte(`{"name":"cachedContents/unmanaged-cancelled-1h","expireTime":"2026-11-21T11:00:00Z"}`),
	)

	// Q1 must NOT have sent a generate body / resumed, AND resource must be persisted in Redis + SharedData.
	require.Equal(t, 1, sharedRedis.drain(t, host, id1))
	require.Equal(t, 1, sharedRedis.setCalls, "created resource must be persisted to Redis even after Q1 cancels")

	// Q2 on another worker (empty local memory) must reuse with 0 create calls.
	globalUnmanagedGeminiPromptCache.Reset()
	body2, err := json.Marshal(map[string]any{
		"model": "gemini-2.5-flash",
		"messages": []map[string]any{
			{"role": "system", "content": doc},
			{"role": "user", "content": "Q2-reuses"},
		},
	})
	require.NoError(t, err)

	id2 := host.InitializeHttpContext()
	require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id2, geminiBalanceIdentityHeaders(tenant1, user1), false))
	require.Equal(t, types.ActionContinue, host.CallOnRequestBody(id2, body2, true))
	require.Empty(t, host.GetCalloutAttributesFromContext(id2), "Q2 must reuse with 0 extra create calls")
	finalBody2 := host.GetCurrentRequestBody(id2)
	require.Equal(t, "cachedContents/unmanaged-cancelled-1h", gjson.GetBytes(finalBody2, "cachedContent").String())
	require.Equal(t, "Q2-reuses", gjson.GetBytes(finalBody2, "contents.0.parts.0.text").String())
}

// Spec #9 (P2 R3): Unmanaged Gemini with URL image in user message must still
// trigger cachedContents creation/reuse for a qualified system prefix.
func TestPromptCache_UnmanagedGeminiURLImageTriggersCacheCreateAndReuse(t *testing.T) {
	const (
		tenant1 = "30000000-0000-0000-0000-000000000001"
		user1   = "40000000-0000-0000-0000-000000000001"
	)
	doc := longStableDocument("unmanaged-url-image", 90)
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	origNow := unmanagedGeminiPromptCacheNow
	t.Cleanup(func() {
		unmanagedGeminiPromptCacheNow = origNow
		globalUnmanagedGeminiPromptCache.Reset()
	})
	unmanagedGeminiPromptCacheNow = func() time.Time { return fixedNow }
	globalUnmanagedGeminiPromptCache.Reset()

	host, _ := newUnmanagedGeminiTestHost(t, "gemini-key-image", false)
	installKeyAuthBalanceFilterState(t, host)
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}

	makeImageBody := func(q, imgURL string) []byte {
		b, err := json.Marshal(map[string]any{
			"model": "gemini-2.5-flash",
			"messages": []map[string]any{
				{"role": "system", "content": doc},
				{
					"role": "user",
					"content": []map[string]any{
						{"type": "text", "text": q},
						{"type": "image_url", "image_url": map[string]any{"url": imgURL}},
					},
				},
			},
		})
		require.NoError(t, err)
		return b
	}

	// Q1: qualified system doc D + user question with URL image.
	id1 := host.InitializeHttpContext()
	require.Equal(t, types.HeaderStopIteration, host.CallOnRequestHeaders(id1, geminiBalanceIdentityHeaders(tenant1, user1), false))
	require.Equal(t, types.ActionPause, host.CallOnRequestBody(id1, makeImageBody("Describe Q1 image", "https://images.example.com/cat.png"), true))

	// First callout is the URL image download.
	imgCallouts := host.GetCalloutAttributesFromContext(id1)
	require.Len(t, imgCallouts, 1)
	host.CallOnHttpCallResponse(imgCallouts[0].CalloutID,
		[][2]string{{":status", "200"}, {"content-type", "image/png"}},
		nil,
		pngBytes,
	)

	// Image completion must route through prompt cache and issue 1 POST /v1beta/cachedContents!
	cacheCallouts := host.GetCalloutAttributesFromContext(id1)
	require.Len(t, cacheCallouts, 1, "URL image completion must trigger /v1beta/cachedContents creation for qualified system prefix")
	require.Equal(t, "models/gemini-2.5-flash", gjson.GetBytes(cacheCallouts[0].Body, "model").String())
	require.Equal(t, doc, gjson.GetBytes(cacheCallouts[0].Body, "systemInstruction.parts.0.text").String())

	host.CallOnHttpCallResponse(cacheCallouts[0].CalloutID,
		[][2]string{{":status", "200"}, {"content-type", "application/json"}},
		nil,
		[]byte(`{"name":"cachedContents/url-img-1","expireTime":"2026-11-21T11:00:00Z"}`),
	)

	finalBody1 := host.GetCurrentRequestBody(id1)
	require.Equal(t, "cachedContents/url-img-1", gjson.GetBytes(finalBody1, "cachedContent").String())
	require.False(t, gjson.GetBytes(finalBody1, "system_instruction").Exists())
	require.False(t, gjson.GetBytes(finalBody1, "systemInstruction").Exists())
	require.Equal(t, "Describe Q1 image", gjson.GetBytes(finalBody1, "contents.0.parts.0.text").String())
	require.Equal(t, "image/png", gjson.GetBytes(finalBody1, "contents.0.parts.1.inlineData.mimeType").String())
}
