package main

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/higress-group/wasm-go/pkg/ai/clientresponse"
	"github.com/higress-group/wasm-go/pkg/ai/mfjson"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestManagedChatDirectClampsOutputBudget(t *testing.T) {
	limit := int32(32768)
	for _, tc := range []struct {
		name     string
		mode     string
		limits   string
		expected string
		cap      *int32
	}{
		{"max_tokens", "auto", `,"max_tokens":393216`, `,"max_tokens":32768`, &limit},
		{"max_completion_tokens", "auto", `,"max_completion_tokens":393216`, `,"max_completion_tokens":32768`, &limit},
		{"passthrough", "passthrough", `,"max_completion_tokens":393216`, `,"max_completion_tokens":32768`, &limit},
		{"below_limit", "auto", `,"max_tokens":512`, `,"max_tokens":512`, &limit},
		{"at_limit", "auto", `,"max_completion_tokens":32768`, `,"max_completion_tokens":32768`, &limit},
		{"client_budget_omitted", "auto", "", "", &limit},
		{"model_limit_omitted", "auto", `,"max_tokens":393216`, `,"max_tokens":393216`, nil},
		{"invalid_types", "auto", `,"max_tokens":393216.5,"max_completion_tokens":"393216"`, `,"max_tokens":393216.5,"max_completion_tokens":"393216"`, &limit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := clientresponse.OpenAI
			if tc.mode == "passthrough" {
				profile = ""
			}
			fixture := responseModeFixture("qwen", managedProtocolChat, managedProtocolChat, tc.mode, profile)
			settings := fixture["managed_execution"].(managedSettings)
			settings.MaxOutputTokens = tc.cap
			settings.SendTransport, settings.StreamProjection = "router", tc.mode == "auto"
			settings.UpstreamPath = "/compatible-mode/v1/chat/completions"
			fixture["managed_execution"] = settings
			h := newManagedHost(t, fixture)
			release := fixture["_modelfusion_execution"].(managedRelease)
			require.NoError(t, h.host.SetProperty([]string{"cluster_name"}, []byte(release.Descriptor.ClusterRef)))

			const body = `{"model":%q,"messages":[{"role":"user","content":"hello"}],"temperature":0.2%s}`
			h.start(t, []byte(fmt.Sprintf(body, release.PublicModel, tc.limits)),
				[]byte(fmt.Sprintf(body, release.Descriptor.UpstreamModel, tc.limits)))
			require.JSONEq(t, fmt.Sprintf(body, release.Descriptor.UpstreamModel, tc.expected),
				string(h.host.GetCurrentRequestBody(h.id)))
		})
	}
}

func TestManagedChatDirectUsesFallbackModelOutputBudget(t *testing.T) {
	fixture := managedTextFixture(t, true)
	directory := fixture[managedTextDirectoryField].(managedTextDirectory)
	for index, limit := range []int{1024, 32768} {
		entry := &directory.Targets[index]
		var err error
		entry.Proxy, err = sjson.SetBytes(entry.Proxy, "managed_execution.max_output_tokens", limit)
		require.NoError(t, err)
		proxyDigest, err := mfjson.Digest(entry.Proxy)
		require.NoError(t, err)
		entry.Execution, err = sjson.SetBytes(entry.Execution, "descriptor.proxy_digest", proxyDigest)
		require.NoError(t, err)
		descriptorDigest, err := managedDescriptorDigest([]byte(gjson.GetBytes(entry.Execution, "descriptor").Raw))
		require.NoError(t, err)
		entry.Execution, err = sjson.SetBytes(entry.Execution, "descriptor.descriptor_digest", descriptorDigest)
		require.NoError(t, err)
	}
	fixture[managedTextDirectoryField] = directory
	fixture["_modelfusion_execution"] = directory.Targets[0].Execution
	fixture["managed_execution"].(map[string]interface{})["max_output_tokens"] = 1024
	request := []byte(`{"model":"public-model","messages":[{"role":"user","content":"hello"}],"max_completion_tokens":393216}`)
	h := newManagedTextHost(t, fixture)
	h.start(t, request, bytes.Replace(request, []byte("public-model"), []byte("upstream-model"), 1))
	respondManagedTextHealth(t, h, map[string]bool{"credential-1": true})
	primary := h.host.GetCalloutAttributesFromContext(h.id)
	require.Len(t, primary, 1)
	require.EqualValues(t, 1024, gjson.GetBytes(primary[0].Body, "max_completion_tokens").Int())
	h.host.CallOnHttpCallResponse(primary[0].CalloutID,
		[][2]string{{":status", "503"}, {"content-type", "application/json"}}, nil, []byte(`{"error":{"message":"fixture unavailable"}}`))
	respondManagedTextHealth(t, h, map[string]bool{"second-credential": true})
	respondManagedTextHealth(t, h, map[string]bool{"second-credential": true})
	secondary := h.host.GetCalloutAttributesFromContext(h.id)
	require.Len(t, secondary, 1)
	require.Equal(t, "second-upstream-model", gjson.GetBytes(secondary[0].Body, "model").String())
	require.EqualValues(t, 32768, gjson.GetBytes(secondary[0].Body, "max_completion_tokens").Int())
}
