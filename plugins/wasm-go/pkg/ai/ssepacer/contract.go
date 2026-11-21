// Package ssepacer implements per-HTTP-stream SSE output pacing (tokens/sec)
// shared by live upstream streaming responses and local cache replays.
//
// Counting policy:
//   - Counts incremental output across content text, reasoning/thinking text,
//     and tool-call argument deltas using a lightweight, zero-cold-start,
//     split-invariant UTF-8 lexical token counter (StreamTokenCounter).
//   - Heartbeats/comments, metadata frames, usage-only frames, duplicate
//     summary frames (e.g. response.output_text.done), and terminal markers
//     ([DONE], message_stop, response.completed/incomplete/failed) cost 0
//     tokens while remaining strictly ordered in the per-stream FIFO queue.
//   - Oversized splittable text/reasoning/tool-arg deltas are split into valid
//     protocol-encoded incremental SSE events so pacing stays smooth.
package ssepacer

import (
	"errors"
	"strconv"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
)

const (
	// Property is the request-scoped FilterState key populated by key-auth
	// after authentication. It carries a canonical decimal uint64 string
	// (tokens/sec), or "0" when unlimited.
	Property = "modelfusion.sse_output_tokens_per_second.v1"

	// Header is the internal request header stripped by key-auth on entry and
	// optionally populated after authentication as a fallback when FilterState
	// is unavailable.
	Header = "x-modelfusion-sse-output-tokens-per-second"
)

// ParseLimit parses a canonical positive decimal uint64 tokens/sec value.
// Returns 0 for empty, "0", or non-canonical/invalid values.
func ParseLimit(raw string) uint64 {
	if raw == "" || raw == "0" {
		return 0
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 || strconv.FormatUint(v, 10) != raw {
		return 0
	}
	return v
}

// ReadPropertyLimit reads the authenticated user's SSE output tokens/sec limit
// from request FilterState only (safe to call in response phases without
// touching request headers). Returns 0 when unlimited/unset.
func ReadPropertyLimit() uint64 {
	raw, err := proxywasm.GetProperty([]string{Property})
	if err == nil && len(raw) > 0 {
		return ParseLimit(string(raw))
	}
	return 0
}

// ReadLimit reads the authenticated user's SSE output tokens/sec limit from
// request FilterState, falling back to the internal request header only when
// FilterState is absent. Returns 0 when unlimited/unset.
func ReadLimit() uint64 {
	if limit := ReadPropertyLimit(); limit > 0 {
		return limit
	}
	raw, err := proxywasm.GetProperty([]string{Property})
	if err == nil && len(raw) > 0 {
		return ParseLimit(string(raw))
	}
	if err != nil && !errors.Is(err, types.ErrorStatusNotFound) {
		return 0
	}
	headerVal, herr := proxywasm.GetHttpRequestHeader(Header)
	if herr != nil {
		return 0
	}
	return ParseLimit(headerVal)
}
