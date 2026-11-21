package main

import (
	"errors"
	"strconv"
	"strings"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/tidwall/gjson"
)

const (
	// sseOutputRateLimitProperty is the request-scoped FilterState key shared with
	// downstream SSE pacing filters (ai-proxy / ai-cache).
	sseOutputRateLimitProperty = "modelfusion.sse_output_tokens_per_second.v1"
	// sseOutputRateLimitHeader is the trusted internal request header carrying the
	// authenticated user's per-stream SSE output limit in tokens/second.
	sseOutputRateLimitHeader = "x-modelfusion-sse-output-tokens-per-second"
)

func parseConsumerSSEOutputRateLimit(item gjson.Result) (uint64, error) {
	value := item.Get("sse_output_tokens_per_second")
	if !value.Exists() || value.Type == gjson.Null {
		return 0, nil
	}
	if value.Type != gjson.Number {
		return 0, errors.New("consumer sse_output_tokens_per_second must be a non-negative integer")
	}
	raw := strings.TrimSpace(value.Raw)
	limit, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, errors.New("consumer sse_output_tokens_per_second must be a non-negative integer")
	}
	return limit, nil
}

// clearSSEOutputRateLimit resets the request-scoped FilterState to "0" (non-empty,
// as required by the proxy-wasm SDK) and strips any client-supplied internal header.
func clearSSEOutputRateLimit() error {
	if err := proxywasm.SetProperty([]string{sseOutputRateLimitProperty}, []byte("0")); err != nil {
		return err
	}
	if err := proxywasm.RemoveHttpRequestHeader(sseOutputRateLimitHeader); err != nil && !errors.Is(err, types.ErrorStatusNotFound) {
		return err
	}
	return nil
}

// publishSSEOutputRateLimit installs the authenticated consumer's per-stream SSE
// output rate limit into FilterState and the trusted internal header.
func publishSSEOutputRateLimit(limit uint64) error {
	if limit == 0 {
		return nil
	}
	formatted := strconv.FormatUint(limit, 10)
	if err := proxywasm.SetProperty([]string{sseOutputRateLimitProperty}, []byte(formatted)); err != nil {
		return err
	}
	return proxywasm.ReplaceHttpRequestHeader(sseOutputRateLimitHeader, formatted)
}
