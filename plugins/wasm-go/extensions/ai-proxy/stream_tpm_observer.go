package main

import (
	"bytes"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/wasm-go/pkg/ai/streamusage"
	"github.com/higress-group/wasm-go/pkg/ai/tokenestimate"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

const (
	ctxPlainSSETPMObserver      = "plain_sse_tpm_observer"
	ctxPlainSSEResponseIsStream = "plain_sse_response_is_stream"
	maxPlainSSEEventBufferBytes = 4 * 1024 * 1024
)

var plainSSETPMNow = time.Now

type plainDashScopeKey struct {
	candidate int
	field     string
}

type plainDashScopeState struct {
	prev       string
	cumulative bool
}

type plainSSETPMObserver struct {
	callID                 string
	model                  string
	assembler              plainSSEAssembler
	dashScopeIncremental   *bool
	dashScopeStates        map[plainDashScopeKey]*plainDashScopeState
	logicalInput           int64
	reportedInput          int64
	estimatedOutput        int64
	reportedOutput         int64
	anthropicInput         int64
	anthropicCacheCreation int64
	anthropicCacheRead     int64
	anthropicOutput        int64
	publishedInput         int64
	publishedOutput        int64
	published              bool
}

// markPlainSSEResponseHeaders inspects the response Content-Type header during
// onHttpResponseHeaders (while Envoy's response header map is still live) and
// caches whether this response is an SSE stream on ctx. Higress releases the
// response header map once onHttpResponseHeaders returns, so body callbacks
// must only read the cached boolean and never call GetHttpResponseHeader.
func markPlainSSEResponseHeaders(ctx wrapper.HttpContext) bool {
	if ctx == nil {
		return false
	}
	contentType, err := proxywasm.GetHttpResponseHeader("content-type")
	isSSE := err == nil && strings.Contains(strings.ToLower(contentType), "text/event-stream")
	ctx.SetContext(ctxPlainSSEResponseIsStream, isSSE)
	return isSSE
}

// observePlainSSEStreamBeforePace incrementally parses upstream plain passthrough
// SSE chunks and publishes cumulative observed token counts + arrival timestamp
// into streamusage.StreamProperty BEFORE downstream SSE pacing buffers or
// delays delivery to downstream filters.
func observePlainSSEStreamBeforePace(ctx wrapper.HttpContext, chunk []byte, isLastChunk bool) {
	if ctx == nil || (len(chunk) == 0 && !isLastChunk) {
		return
	}
	// Managed router streams already publish via publishManagedRouterStreamEstimate.
	if s, _ := ctx.GetContext(managedExecutionContextKey).(*managedExecutionState); s != nil && s.router != nil {
		return
	}
	if !isPlainSSEResponse(ctx) {
		return
	}
	obs, _ := ctx.GetContext(ctxPlainSSETPMObserver).(*plainSSETPMObserver)
	if obs == nil {
		obs = newPlainSSETPMObserver(ctx)
		ctx.SetContext(ctxPlainSSETPMObserver, obs)
	}
	obs.push(chunk, isLastChunk)
}

func isPlainSSEResponse(ctx wrapper.HttpContext) bool {
	return ctx != nil && ctx.GetBoolContext(ctxPlainSSEResponseIsStream, false)
}

func newPlainSSETPMObserver(ctx wrapper.HttpContext) *plainSSETPMObserver {
	callID := "plain-sse"
	if reqID, err := proxywasm.GetHttpRequestHeader("x-request-id"); err == nil && reqID != "" {
		if len(reqID) > 240 {
			reqID = reqID[:240]
		}
		callID = "plain-sse:" + reqID
	} else if p, ok := ctx.(interface{ ContextID() uint32 }); ok && p.ContextID() != 0 {
		callID = fmt.Sprintf("plain-sse-%d", p.ContextID())
	}
	model := ctx.GetStringContext("finalRequestModel", "")
	if model == "" {
		model = ctx.GetStringContext("originalRequestModel", "")
	}
	return &plainSSETPMObserver{
		callID:               callID,
		model:                model,
		dashScopeIncremental: resolveDashScopeIncrementalMode(ctx),
	}
}

func (o *plainSSETPMObserver) push(chunk []byte, isLastChunk bool) {
	if logicalIn, ok := streamusage.ReadLogicalInput(); ok && logicalIn > o.logicalInput {
		o.logicalInput = logicalIn
	}
	o.assembler.push(chunk, isLastChunk, func(payload []byte) {
		o.observePayload(payload)
	})
	input := max(o.logicalInput, o.reportedInput)
	output := max(o.estimatedOutput, o.reportedOutput)
	if input == 0 && output == 0 {
		return
	}
	if !o.published || input > o.publishedInput || output > o.publishedOutput {
		if err := streamusage.PublishStream(streamusage.StreamObservation{
			CallID:       o.callID,
			Model:        o.model,
			Input:        input,
			Output:       output,
			ObservedAtMS: plainSSETPMNow().UnixMilli(),
		}); err == nil {
			o.published = true
			o.publishedInput = input
			o.publishedOutput = output
		}
	}
}

func (o *plainSSETPMObserver) observePayload(payload []byte) {
	if !utf8.Valid(payload) || !gjson.ValidBytes(payload) {
		return
	}
	doc := gjson.ParseBytes(payload)
	eventType := doc.Get("type").String()
	if eventType == "ping" || eventType == "error" || (doc.Get("error").Exists() && doc.Get("error").Type != gjson.Null) {
		return
	}
	if o.model == "" {
		for _, path := range []string{"model", "response.model", "message.model", "modelVersion"} {
			if m := doc.Get(path).String(); m != "" {
				o.model = m
				break
			}
		}
	}

	switch eventType {
	case "response.output_text.delta", "response.function_call_arguments.delta",
		"response.reasoning_text.delta", "response.reasoning_summary_text.delta",
		"response.custom_tool_call_input.delta", "response.refusal.delta":
		if delta := doc.Get("delta"); delta.Type == gjson.String && delta.String() != "" {
			if n, err := tokenestimate.Count(o.model, delta.String()); err == nil && n > 0 {
				o.estimatedOutput += n
			}
		}
	case "response.output_text.done":
		if text := doc.Get("text"); text.Type == gjson.String && text.String() != "" {
			if n, err := tokenestimate.Count(o.model, text.String()); err == nil && n > o.estimatedOutput {
				o.estimatedOutput = n
			}
		}
	case "response.completed", "response.incomplete", "response.failed":
		if text := tokenestimate.ResponseText(payload); text != "" {
			if n, err := tokenestimate.Count(o.model, text); err == nil && n > o.estimatedOutput {
				o.estimatedOutput = n
			}
		}
	case "content_block_delta":
		delta := doc.Get("delta")
		var piece string
		switch delta.Get("type").String() {
		case "text_delta":
			piece = delta.Get("text").String()
		case "input_json_delta":
			piece = delta.Get("partial_json").String()
		case "thinking_delta":
			piece = delta.Get("thinking").String()
		default:
			piece = delta.Get("text").String()
		}
		if piece != "" {
			if n, err := tokenestimate.Count(o.model, piece); err == nil && n > 0 {
				o.estimatedOutput += n
			}
		}
	case "message_start", "message_delta", "message_stop", "content_block_start", "content_block_stop":
		// Handled by Anthropic usage extraction below.
	default:
		var deltaParts []string
		var fullParts []string
		doc.Get("choices").ForEach(func(_, choice gjson.Result) bool {
			if delta := choice.Get("delta"); delta.IsObject() {
				collectPlainSSEChoiceText(&deltaParts, delta)
			}
			if msg := choice.Get("message"); msg.IsObject() {
				collectPlainSSEChoiceText(&fullParts, msg)
			}
			if t := choice.Get("text"); t.Type == gjson.String && t.String() != "" {
				deltaParts = append(deltaParts, t.String())
			}
			return true
		})
		doc.Get("candidates").ForEach(func(_, candidate gjson.Result) bool {
			candidate.Get("content.parts").ForEach(func(_, part gjson.Result) bool {
				if t := part.Get("text"); t.Type == gjson.String && t.String() != "" {
					deltaParts = append(deltaParts, t.String())
				}
				if fc := part.Get("functionCall"); fc.Exists() && fc.Type != gjson.Null {
					deltaParts = append(deltaParts, fc.Raw)
				}
				return true
			})
			return true
		})
		o.collectDashScopeOutputDeltas(&deltaParts, doc)
		if len(deltaParts) > 0 {
			if n, err := tokenestimate.Count(o.model, strings.Join(deltaParts, "")); err == nil && n > 0 {
				o.estimatedOutput += n
			}
		}
		if len(fullParts) > 0 {
			if n, err := tokenestimate.Count(o.model, strings.Join(fullParts, "")); err == nil && n > o.estimatedOutput {
				o.estimatedOutput = n
			}
		}
	}

	if eventType == "message_start" || eventType == "message_delta" || doc.Get("message.usage").IsObject() {
		o.extractAnthropicUsage(doc)
		return
	}
	if usage := doc.Get("usage"); usage.IsObject() {
		if in := firstPlainSSEPositiveInt(usage, "prompt_tokens", "input_tokens"); in > o.reportedInput {
			o.reportedInput = in
		}
		if out := firstPlainSSEPositiveInt(usage, "completion_tokens", "output_tokens"); out > o.reportedOutput {
			o.reportedOutput = out
		}
	}
	if usage := doc.Get("response.usage"); usage.IsObject() {
		if in := firstPlainSSEPositiveInt(usage, "input_tokens", "prompt_tokens"); in > o.reportedInput {
			o.reportedInput = in
		}
		if out := firstPlainSSEPositiveInt(usage, "output_tokens", "completion_tokens"); out > o.reportedOutput {
			o.reportedOutput = out
		}
	}
	if um := doc.Get("usageMetadata"); um.IsObject() {
		if in := firstPlainSSEPositiveInt(um, "promptTokenCount"); in > o.reportedInput {
			o.reportedInput = in
		}
		out := firstPlainSSEPositiveInt(um, "candidatesTokenCount") + firstPlainSSEPositiveInt(um, "thoughtsTokenCount")
		if out > o.reportedOutput {
			o.reportedOutput = out
		}
	}
}

func (o *plainSSETPMObserver) extractAnthropicUsage(doc gjson.Result) {
	update := func(u gjson.Result) {
		if !u.IsObject() {
			return
		}
		if v := u.Get("input_tokens").Int(); v > o.anthropicInput {
			o.anthropicInput = v
		}
		if v := u.Get("cache_creation_input_tokens").Int(); v > o.anthropicCacheCreation {
			o.anthropicCacheCreation = v
		}
		if v := u.Get("cache_read_input_tokens").Int(); v > o.anthropicCacheRead {
			o.anthropicCacheRead = v
		}
		if v := u.Get("output_tokens").Int(); v > o.anthropicOutput {
			o.anthropicOutput = v
		}
	}
	update(doc.Get("message.usage"))
	update(doc.Get("usage"))
	if totalIn := o.anthropicInput + o.anthropicCacheCreation + o.anthropicCacheRead; totalIn > o.reportedInput {
		o.reportedInput = totalIn
	}
	if o.anthropicOutput > o.reportedOutput {
		o.reportedOutput = o.anthropicOutput
	}
}

func (o *plainSSETPMObserver) collectDashScopeOutputDeltas(deltaParts *[]string, doc gjson.Result) {
	if choices := doc.Get("output.choices"); choices.IsArray() {
		for idx, choice := range choices.Array() {
			fr := choice.Get("finish_reason").String()
			msg := choice.Get("message")
			if !msg.IsObject() {
				continue
			}
			if v := msg.Get("content"); v.Type == gjson.String && v.String() != "" {
				if d := o.resolveDashScopeText(idx, "content", v.String(), fr); d != "" {
					*deltaParts = append(*deltaParts, d)
				}
			} else if v.IsArray() {
				var partText strings.Builder
				v.ForEach(func(_, item gjson.Result) bool {
					if t := item.Get("text"); t.Type == gjson.String && t.String() != "" {
						partText.WriteString(t.String())
					}
					return true
				})
				if partText.Len() > 0 {
					if d := o.resolveDashScopeText(idx, "content", partText.String(), fr); d != "" {
						*deltaParts = append(*deltaParts, d)
					}
				}
			}
			if v := msg.Get("reasoning_content"); v.Type == gjson.String && v.String() != "" {
				if d := o.resolveDashScopeText(idx, "reasoning_content", v.String(), fr); d != "" {
					*deltaParts = append(*deltaParts, d)
				}
			}
			if tcs := msg.Get("tool_calls"); tcs.IsArray() {
				for tcIdx, tc := range tcs.Array() {
					if args := tc.Get("function.arguments"); args.Type == gjson.String && args.String() != "" {
						if d := o.resolveDashScopeText(idx, fmt.Sprintf("tool:%d", tcIdx), args.String(), fr); d != "" {
							*deltaParts = append(*deltaParts, d)
						}
					}
				}
			}
		}
		return
	}
	if t := doc.Get("output.text"); t.Type == gjson.String && t.String() != "" {
		fr := doc.Get("output.finish_reason").String()
		if d := o.resolveDashScopeText(-1, "text", t.String(), fr); d != "" {
			*deltaParts = append(*deltaParts, d)
		}
	}
}

func (o *plainSSETPMObserver) resolveDashScopeText(candidate int, field, curr, finishReason string) string {
	if o.dashScopeStates == nil {
		o.dashScopeStates = make(map[plainDashScopeKey]*plainDashScopeState)
	}
	key := plainDashScopeKey{candidate: candidate, field: field}
	st, ok := o.dashScopeStates[key]
	if !ok {
		st = &plainDashScopeState{}
		if o.dashScopeIncremental != nil {
			st.cumulative = !*o.dashScopeIncremental
		}
		o.dashScopeStates[key] = st
	}

	prev := st.prev
	var delta string
	if o.dashScopeIncremental != nil {
		if st.cumulative {
			if prev != "" && len(curr) >= len(prev) && strings.HasPrefix(curr, prev) {
				delta = curr[len(prev):]
			} else {
				delta = curr
			}
		} else {
			delta = curr
		}
		st.prev = curr
		return delta
	}

	if st.cumulative {
		if prev != "" && len(curr) >= len(prev) && strings.HasPrefix(curr, prev) {
			delta = curr[len(prev):]
		} else {
			delta = curr
		}
	} else if prev != "" && len(curr) > len(prev) && strings.HasPrefix(curr, prev) {
		st.cumulative = true
		delta = curr[len(prev):]
	} else if prev != "" && curr == prev && finishReason != "" && finishReason != "null" {
		st.cumulative = true
		delta = ""
	} else {
		delta = curr
	}
	st.prev = curr
	return delta
}

func collectPlainSSEChoiceText(parts *[]string, obj gjson.Result) {
	for _, key := range []string{"content", "reasoning_content", "reasoning"} {
		if v := obj.Get(key); v.Type == gjson.String && v.String() != "" {
			*parts = append(*parts, v.String())
		}
	}
	obj.Get("tool_calls").ForEach(func(_, tc gjson.Result) bool {
		if args := tc.Get("function.arguments"); args.Type == gjson.String && args.String() != "" {
			*parts = append(*parts, args.String())
		}
		return true
	})
}

func firstPlainSSEPositiveInt(obj gjson.Result, keys ...string) int64 {
	for _, k := range keys {
		if v := obj.Get(k); v.Exists() && v.Int() > 0 {
			return v.Int()
		}
	}
	return 0
}

type plainSSEAssembler struct {
	buf               []byte
	skipLF            bool
	discardUntilBlank bool
	lastWasLF         bool
}

func (a *plainSSEAssembler) push(chunk []byte, endOfStream bool, onPayload func([]byte)) {
	for _, b := range chunk {
		if a.skipLF {
			a.skipLF = false
			if b == '\n' {
				continue
			}
		}
		if b == '\r' {
			b = '\n'
			a.skipLF = true
		}
		if a.discardUntilBlank {
			if b == '\n' {
				if a.lastWasLF {
					a.discardUntilBlank = false
					a.lastWasLF = false
					a.buf = a.buf[:0]
				} else {
					a.lastWasLF = true
				}
			} else {
				a.lastWasLF = false
			}
			continue
		}
		if b == '\n' && len(a.buf) > 0 && a.buf[len(a.buf)-1] == '\n' {
			eventBlock := a.buf[:len(a.buf)-1]
			payload := extractPlainSSEPayload(eventBlock, false)
			a.buf = a.buf[:0]
			if len(payload) > 0 {
				onPayload(payload)
			}
			continue
		}
		if len(a.buf) >= maxPlainSSEEventBufferBytes {
			a.discardUntilBlank = true
			a.lastWasLF = b == '\n'
			a.buf = nil
			continue
		}
		a.buf = append(a.buf, b)
	}
	if endOfStream {
		if a.discardUntilBlank {
			a.discardUntilBlank = false
			a.lastWasLF = false
			a.buf = nil
			return
		}
		if len(a.buf) > 0 {
			eventBlock := a.buf
			a.buf = nil
			if payload := extractPlainSSEPayload(eventBlock, true); len(payload) > 0 {
				onPayload(payload)
			}
		}
	}
}

func extractPlainSSEPayload(eventBlock []byte, allowRawJSON bool) []byte {
	var data []byte
	for _, line := range bytes.Split(eventBlock, []byte("\n")) {
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			part := bytes.TrimSpace(line[5:])
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, part...)
		}
	}
	if len(data) == 0 {
		if allowRawJSON {
			trimmed := bytes.TrimSpace(eventBlock)
			if len(trimmed) > 0 && gjson.ValidBytes(trimmed) {
				return trimmed
			}
		}
		return nil
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		return nil
	}
	return data
}
