package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/test"
	"github.com/stretchr/testify/require"
)

func sseRateLimitConfigFixture(globalAuth bool, allow []string, consumers []map[string]any) json.RawMessage {
	cfg := map[string]any{
		"global_auth": globalAuth,
		"keys":        []string{"Authorization"},
		"in_header":   true,
		"consumers":   consumers,
	}
	if allow != nil {
		cfg["allow"] = allow
	}
	raw, _ := json.Marshal(cfg)
	return raw
}

func headerValue(headers [][2]string, name string) (string, bool) {
	for _, pair := range headers {
		if strings.EqualFold(pair[0], name) {
			return pair[1], true
		}
	}
	return "", false
}

func TestSSEOutputRateLimitPropagatesForAllCredentialsOfSameConsumer(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		cfg := sseRateLimitConfigFixture(true, nil, []map[string]any{
			{
				"name":                         "alice",
				"tenant":                       "tenant-a",
				"credentials":                  []string{"alice-key-1", "alice-key-2"},
				"sse_output_tokens_per_second": 20,
			},
			{
				"name":        "bob",
				"tenant":      "tenant-a",
				"credentials": []string{"bob-key-1"},
			},
		})

		for _, cred := range []string{"alice-key-1", "alice-key-2"} {
			t.Run("alice-"+cred, func(t *testing.T) {
				host, status := test.NewTestHost(cfg)
				defer host.Reset()
				require.Equal(t, types.OnPluginStartStatusOK, status)

				action := host.CallOnHttpRequestHeaders([][2]string{
					{":authority", "example.test"},
					{":path", "/v1/chat/completions"},
					{":method", "POST"},
					{"Authorization", "Bearer " + cred},
					{sseOutputRateLimitHeader, "999"},
				})
				require.Equal(t, types.ActionContinue, action)
				require.Nil(t, host.GetLocalResponse())

				prop, err := host.GetProperty([]string{sseOutputRateLimitProperty})
				require.NoError(t, err)
				require.Equal(t, "20", string(prop))

				val, ok := headerValue(host.GetRequestHeaders(), sseOutputRateLimitHeader)
				require.True(t, ok)
				require.Equal(t, "20", val)
				host.CompleteHttp()
			})
		}

		t.Run("unset-consumer-clears-spoofed-header", func(t *testing.T) {
			host, status := test.NewTestHost(cfg)
			defer host.Reset()
			require.Equal(t, types.OnPluginStartStatusOK, status)

			action := host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "example.test"},
				{":path", "/v1/chat/completions"},
				{":method", "POST"},
				{"Authorization", "Bearer bob-key-1"},
				{sseOutputRateLimitHeader, "999"},
			})
			require.Equal(t, types.ActionContinue, action)
			require.Nil(t, host.GetLocalResponse())

			prop, err := host.GetProperty([]string{sseOutputRateLimitProperty})
			require.NoError(t, err)
			require.Equal(t, "0", string(prop))

			_, ok := headerValue(host.GetRequestHeaders(), sseOutputRateLimitHeader)
			require.False(t, ok)
			host.CompleteHttp()
		})
	})
}

func TestSSEOutputRateLimitNotPublishedOnDeniedOrPublicRoute(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		t.Run("denied-consumer", func(t *testing.T) {
			cfg := sseRateLimitConfigFixture(true, []string{"bob"}, []map[string]any{
				{
					"name":                         "alice",
					"tenant":                       "tenant-a",
					"credentials":                  []string{"alice-key-1"},
					"sse_output_tokens_per_second": 20,
				},
				{
					"name":        "bob",
					"tenant":      "tenant-a",
					"credentials": []string{"bob-key-1"},
				},
			})
			host, status := test.NewTestHost(cfg)
			defer host.Reset()
			require.Equal(t, types.OnPluginStartStatusOK, status)

			host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "example.test"},
				{":path", "/v1/chat/completions"},
				{":method", "POST"},
				{"Authorization", "Bearer alice-key-1"},
				{sseOutputRateLimitHeader, "999"},
			})
			require.NotNil(t, host.GetLocalResponse())
			require.Equal(t, uint32(403), host.GetLocalResponse().StatusCode)

			prop, err := host.GetProperty([]string{sseOutputRateLimitProperty})
			require.NoError(t, err)
			require.Equal(t, "0", string(prop))

			_, ok := headerValue(host.GetRequestHeaders(), sseOutputRateLimitHeader)
			require.False(t, ok)
			host.CompleteHttp()
		})

		t.Run("public-route-strips-spoofed-header", func(t *testing.T) {
			cfg := sseRateLimitConfigFixture(false, nil, []map[string]any{
				{
					"name":                         "alice",
					"tenant":                       "tenant-a",
					"credentials":                  []string{"alice-key-1"},
					"sse_output_tokens_per_second": 20,
				},
			})
			host, status := test.NewTestHost(cfg)
			defer host.Reset()
			require.Equal(t, types.OnPluginStartStatusOK, status)

			action := host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "example.test"},
				{":path", "/public"},
				{":method", "GET"},
				{sseOutputRateLimitHeader, "50"},
			})
			require.Equal(t, types.ActionContinue, action)
			require.Nil(t, host.GetLocalResponse())

			prop, err := host.GetProperty([]string{sseOutputRateLimitProperty})
			require.NoError(t, err)
			require.Equal(t, "0", string(prop))

			_, ok := headerValue(host.GetRequestHeaders(), sseOutputRateLimitHeader)
			require.False(t, ok)
			host.CompleteHttp()
		})
	})
}

func TestSSEOutputRateLimitRejectsInvalidConfig(t *testing.T) {
	test.RunTest(t, func(t *testing.T) {
		for name, value := range map[string]any{
			"negative": -5,
			"float":    12.5,
			"string":   "20",
			"bool":     true,
		} {
			t.Run(name, func(t *testing.T) {
				cfg := sseRateLimitConfigFixture(true, nil, []map[string]any{
					{
						"name":                         "alice",
						"tenant":                       "tenant-a",
						"credentials":                  []string{"alice-key-1"},
						"sse_output_tokens_per_second": value,
					},
				})
				host, status := test.NewTestHost(cfg)
				defer host.Reset()
				require.NotEqual(t, types.OnPluginStartStatusOK, status)
			})
		}
	})
}
