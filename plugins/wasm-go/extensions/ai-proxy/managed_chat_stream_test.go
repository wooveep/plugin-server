package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	"github.com/higress-group/wasm-go/pkg/ai/clientresponse"
	"github.com/higress-group/wasm-go/pkg/ai/streamusage"
	"github.com/stretchr/testify/require"
)

func TestManagedChatStreamObservesOriginalUsageAcrossChunks(t *testing.T) {
	body := []byte("\ufeff: keep-alive\r\n\r\n")
	body = append(body, []byte("data: {\"model\":\"qwen-plus\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"答\",\"reasoning_content\":\"想\"},\"finish_reason\":null}]}\r\n\r\n")...)
	body = append(body, []byte("data: {\"choices\":[{\"index\":0,\"finish_reason\":\"stop\"}]}\r\n\r\n")...)
	body = append(body, []byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":21,\"completion_tokens\":3,\"total_tokens\":24}}\r\n\r\n")...)
	const done = "data: [DONE]\r\n\r\n"
	body = append(body, done...)

	for _, size := range []int{1, 2, 11, len(body)} {
		stream := managedChatStream{collectText: true}
		for offset := 0; offset < len(body); offset += size {
			stream.push(body[offset:min(offset+size, len(body))])
		}
		observed := stream.observation()
		require.Equal(t, "succeeded", observed.ExecutionResult, "chunk size %d", size)
		require.Equal(t, "reported", observed.Usage.Status)
		require.Equal(t, "21", observed.Usage.Quantities["input"])
		require.Equal(t, "3", observed.Usage.Quantities["output"])
		require.Equal(t, "qwen-plus", observed.ResponseModel)
		require.True(t, stream.thinking)
		require.Equal(t, "答", stream.text.String())
	}

	var interrupted managedChatStream
	interrupted.push(bytes.TrimSuffix(body, []byte(done)))
	observed := interrupted.observation()
	require.Equal(t, "unknown", observed.ExecutionResult)
	require.Equal(t, "missing", observed.Usage.Status)
}

func TestRouterChatProjectionEmitsContentBeforeTerminalUsage(t *testing.T) {
	policy := clientresponse.Policy{Protocol: clientresponse.Chat, Profile: clientresponse.Qwen,
		PublicModel: "sales-model", UpstreamModel: "upstream-model", IncludeUsage: true}
	s := &managedExecutionState{router: &managedRouterResponse{
		chat: &managedChatStream{}, projection: clientresponse.NewStreamProjection(policy),
	}}
	first := []byte("data: {\"id\":\"chatcmpl-demo\",\"model\":\"upstream-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"}}]}\n\n")
	require.Empty(t, projectManagedRouterChunk(nil, s, first[:len(first)-1], false))
	early := projectManagedRouterChunk(nil, s, first[len(first)-1:], false)
	require.Contains(t, string(early), `"content":"Hello"`)
	require.Contains(t, string(early), `"model":"sales-model"`)
	require.NotContains(t, string(early), `"prompt_tokens"`)
	require.NotContains(t, string(early), "[DONE]")

	tail := []byte("data: {\"id\":\"chatcmpl-demo\",\"model\":\"upstream-model\",\"choices\":[{\"index\":0,\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"chatcmpl-demo\",\"model\":\"upstream-model\",\"choices\":[],\"usage\":{\"prompt_tokens\":21,\"completion_tokens\":3,\"total_tokens\":24}}\n\n" +
		"data: [DONE]\n\n")
	output := projectManagedRouterChunk(nil, s, tail, false)
	require.NotContains(t, string(output), "[DONE]")
	final := projectManagedRouterChunk(nil, s, nil, true)
	require.Contains(t, string(final), `"prompt_tokens":21`)
	require.Equal(t, 1, bytes.Count(final, []byte("[DONE]")))
}

func TestManagedChatStreamEstimatedOutputContinuesPastOneMiB(t *testing.T) {
	_, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption())
	defer reset()

	stream := &managedChatStream{collectText: true}
	state := &managedExecutionState{
		callID: "call-long-chat-1",
		config: &managedExecutionConfig{
			release: managedRelease{
				PublicModel: "gpt-4o",
				Descriptor:  managedDescriptor{UpstreamModel: "gpt-4o"},
			},
		},
		router: &managedRouterResponse{chat: stream},
	}

	// 1024-byte chunk where each "a,b," (4 bytes) tokenizes cleanly into multiple tokens (>256/chunk).
	chunkText := strings.Repeat("a,b,", 256)
	require.Equal(t, 1024, len(chunkText))
	event := []byte(fmt.Sprintf("data: {\"id\":\"chatcmpl-long\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", chunkText))

	// Deliver >1 MiB (1025 * 1024 = 1,049,600 bytes) without cumulative usage.
	for i := 0; i < 1025; i++ {
		stream.push(event)
	}
	publishManagedRouterStreamEstimate(state)
	require.True(t, stream.textLimited, "terminal sample text buffer must hit its 1 MiB cap")
	require.Zero(t, stream.text.Len(), "1 MiB terminal sample buffer cap must remain unchanged")
	obsAtCap, ok := streamusage.ReadStream()
	require.True(t, ok)
	atCap := obsAtCap.Output
	require.Equal(t, stream.estimatedOutput(), atCap)
	require.Greater(t, atCap, int64(263168))

	// Deliver an additional 32,768 bytes (32 * 1024) without cumulative usage.
	for i := 0; i < 32; i++ {
		stream.push(event)
	}
	publishManagedRouterStreamEstimate(state)
	obsAfterExtra, ok := streamusage.ReadStream()
	require.True(t, ok)
	afterExtra := obsAfterExtra.Output
	require.Equal(t, stream.estimatedOutput(), afterExtra)
	require.Greater(t, afterExtra, atCap, "reported output estimate must keep increasing after 1 MiB cap")
	require.Greater(t, afterExtra, int64(263168))
	require.Zero(t, stream.text.Len(), "terminal sample text buffer must remain capped and cleared")
}
