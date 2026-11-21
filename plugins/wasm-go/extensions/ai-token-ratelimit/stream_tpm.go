package main

import (
	"bytes"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/wasm-go/pkg/ai/observedusage"
	"github.com/higress-group/wasm-go/pkg/ai/streamusage"
	"github.com/higress-group/wasm-go/pkg/ai/tokenestimate"
	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
	"github.com/tidwall/resp"
)

const (
	defaultStreamFlushInterval  = time.Second
	maxEstimateRequestBodyBytes = 2 * 1024 * 1024
	maxSSEEventBufferBytes      = 4 * 1024 * 1024
)

var (
	nowFunc                 = time.Now
	setEffectiveContextFunc = proxywasm.SetEffectiveContext
	activeStreams           = newStreamRegistry()
)

type streamRegistry struct {
	nextID  uint64
	streams map[uint64]*streamState
}

func newStreamRegistry() *streamRegistry {
	return &streamRegistry{streams: make(map[uint64]*streamState)}
}

func (r *streamRegistry) register(s *streamState) {
	if s == nil || s.id != 0 {
		return
	}
	r.nextID++
	s.id = r.nextID
	r.streams[s.id] = s
}

func (r *streamRegistry) unregister(s *streamState) {
	if s == nil || s.id == 0 {
		return
	}
	delete(r.streams, s.id)
	s.id = 0
}

func (r *streamRegistry) flushDue() {
	now := nowFunc()
	for _, s := range r.streams {
		s.syncObservedUsageFromContext()
		s.flushDeltaAt(now, false)
	}
}

func flushActiveStreams() {
	activeStreams.flushDue()
}

type streamState struct {
	id                     uint64
	contextID              uint32
	rootContextID          uint32
	rules                  []MatchedRule
	redisClient            wrapper.RedisClient
	admitted               bool
	isJSON                 bool
	statusOK               bool
	streamRequested        bool
	responseHeadersSeen    bool
	model                  string
	callID                 string
	inputEstimated         bool
	reqBodyBuf             []byte
	reqBodyOverflow        bool
	estimatedInput         int64
	reportedInput          int64
	estimatedOutput        int64
	reportedOutput         int64
	committed              int64
	lastFlushAt            time.Time
	lastObservedAtMS       int64
	flushInterval          time.Duration
	finished               bool
	sse                    sseEventAssembler
	anthropicInput         int64
	anthropicCacheCreation int64
	anthropicCacheRead     int64
	anthropicOutput        int64
}

func newAdmittedStreamState(rules []MatchedRule, redisClient wrapper.RedisClient, flushInterval time.Duration) *streamState {
	if flushInterval <= 0 {
		flushInterval = defaultStreamFlushInterval
	}
	return &streamState{
		rules:         rules,
		redisClient:   redisClient,
		admitted:      true,
		statusOK:      true,
		flushInterval: flushInterval,
	}
}

func (s *streamState) appendRequestBodyChunk(chunk []byte, endOfStream bool) {
	if s == nil || !s.admitted || s.inputEstimated || s.reqBodyOverflow {
		return
	}
	if len(chunk) > 0 {
		if len(s.reqBodyBuf)+len(chunk) > maxEstimateRequestBodyBytes {
			s.reqBodyOverflow = true
			s.reqBodyBuf = nil
			return
		}
		s.reqBodyBuf = append(s.reqBodyBuf, chunk...)
	}
	if endOfStream {
		body := s.reqBodyBuf
		s.reqBodyBuf = nil
		s.estimateRequestBodyOnce(body)
	}
}

func (s *streamState) estimateRequestBodyOnce(body []byte) {
	if s == nil || !s.admitted || s.inputEstimated || len(body) == 0 || len(body) > maxEstimateRequestBodyBytes {
		return
	}
	if !utf8.Valid(body) || !gjson.ValidBytes(body) {
		return
	}
	s.inputEstimated = true
	if gjson.GetBytes(body, "stream").Bool() {
		s.streamRequested = true
	}
	if model := gjson.GetBytes(body, "model").String(); model != "" {
		s.model = model
	}
	text := tokenestimate.RequestText(body)
	if text == "" {
		return
	}
	if count, err := tokenestimate.Count(s.model, text); err == nil && count > 0 {
		s.estimatedInput = count
	}
}

func (s *streamState) applyLogicalInputFilterState() {
	if logicalIn, ok := streamusage.ReadLogicalInput(); ok && logicalIn > s.estimatedInput {
		s.estimatedInput = logicalIn
	}
}

func (s *streamState) applyStreamObservation(obs streamusage.StreamObservation) {
	if obs.CallID != "" {
		s.callID = obs.CallID
	}
	if obs.Model != "" && s.model == "" {
		s.model = obs.Model
	}
	if obs.Input > s.reportedInput {
		s.reportedInput = obs.Input
	}
	if obs.Output > s.reportedOutput {
		s.reportedOutput = obs.Output
	}
	if obs.ObservedAtMS > s.lastObservedAtMS {
		s.lastObservedAtMS = obs.ObservedAtMS
	}
}

func (s *streamState) applyDeliveryUsage(input, output int64) {
	if input > s.reportedInput {
		s.reportedInput = input
	}
	if output > s.reportedOutput {
		s.reportedOutput = output
	}
}

func (s *streamState) observedTotal() int64 {
	if !s.statusOK && s.reportedInput == 0 && s.reportedOutput == 0 && s.estimatedOutput == 0 {
		return 0
	}
	in := max(s.estimatedInput, s.reportedInput)
	out := max(s.estimatedOutput, s.reportedOutput)
	return in + out
}

func (s *streamState) syncObservedUsageFromContext() {
	if s == nil || s.finished || s.contextID == 0 {
		return
	}
	if err := setEffectiveContextFunc(s.contextID); err != nil {
		return
	}
	s.applyLogicalInputFilterState()
	if usage, ok := observedusage.Read(); ok {
		s.applyDeliveryUsage(usage.InputToken, usage.OutputToken)
	}
	if streamObs, ok := streamusage.ReadStream(); ok {
		s.applyStreamObservation(streamObs)
	}
	if s.rootContextID != 0 {
		_ = setEffectiveContextFunc(s.rootContextID)
	}
}

func (s *streamState) armAndRegisterStream() {
	if s == nil || s.finished || !s.admitted || len(s.rules) == 0 {
		return
	}
	if s.lastFlushAt.IsZero() {
		s.lastFlushAt = nowFunc()
	}
	activeStreams.register(s)
}

func (s *streamState) flushDeltaAt(now time.Time, force bool) {
	if s == nil || s.finished || !s.admitted || len(s.rules) == 0 || s.redisClient == nil {
		return
	}
	delta := s.observedTotal() - s.committed
	if delta <= 0 {
		return
	}
	if !force {
		if s.lastFlushAt.IsZero() {
			s.lastFlushAt = nowFunc()
			return
		}
		if now.Sub(s.lastFlushAt) < s.flushInterval {
			return
		}
	}
	s.lastFlushAt = now
	if err := evalResponseIncrement(s.redisClient, s.rules, delta); err != nil {
		return
	}
	s.committed += delta
}

func (s *streamState) finishAndRelease() {
	if s == nil {
		return
	}
	s.finished = true
	activeStreams.unregister(s)
}

func evalResponseIncrement(redisClient wrapper.RedisClient, rules []MatchedRule, added int64) error {
	if redisClient == nil || len(rules) == 0 || added <= 0 {
		return nil
	}
	n := len(rules)
	keys := make([]interface{}, n)
	args := make([]interface{}, 0, n*3)
	log.Debugf("ai-token-ratelimit: response phase accumulating delta=%d across %d rule(s)", added, n)
	for i, r := range rules {
		keys[i] = r.key
		args = append(args, r.count, r.window, added)
		log.Debugf("ai-token-ratelimit:   rule[%d] key=%s threshold=%d window=%ds added=%d",
			i, r.key, r.count, r.window, added)
	}
	err := redisClient.Eval(MultiKeyResponsePhaseScript, n, keys, args, func(response resp.Value) {
		incremented := response.Integer()
		log.Debugf("ai-token-ratelimit: response phase INCRBY done, %d/%d rule(s) updated", incremented, n)
	})
	if err != nil {
		log.Errorf("redis call failed: %v", err)
		return err
	}
	return nil
}

type sseEventAssembler struct {
	buf               []byte
	skipLF            bool
	discardUntilBlank bool
	lastWasLF         bool
}

func (a *sseEventAssembler) push(chunk []byte, endOfStream bool, onPayload func([]byte)) {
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
			payload := extractSSEPayload(eventBlock, false)
			a.buf = a.buf[:0]
			if len(payload) > 0 {
				onPayload(payload)
			}
			continue
		}
		if len(a.buf) >= maxSSEEventBufferBytes {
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
			if payload := extractSSEPayload(eventBlock, true); len(payload) > 0 {
				onPayload(payload)
			}
		}
	}
}

func extractSSEPayload(eventBlock []byte, allowRawJSON bool) []byte {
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

func observeSSEPayload(s *streamState, payload []byte) {
	if !utf8.Valid(payload) || !gjson.ValidBytes(payload) {
		return
	}
	doc := gjson.ParseBytes(payload)
	eventType := doc.Get("type").String()
	if eventType == "ping" || eventType == "error" || (doc.Get("error").Exists() && doc.Get("error").Type != gjson.Null) {
		return
	}
	if s.model == "" {
		for _, path := range []string{"model", "response.model", "message.model", "modelVersion"} {
			if m := doc.Get(path).String(); m != "" {
				s.model = m
				break
			}
		}
	}

	// 1. Incremental vs terminal full-text output estimation.
	switch eventType {
	case "response.output_text.delta", "response.function_call_arguments.delta",
		"response.reasoning_text.delta", "response.reasoning_summary_text.delta",
		"response.custom_tool_call_input.delta", "response.refusal.delta":
		if delta := doc.Get("delta"); delta.Type == gjson.String && delta.String() != "" {
			if n, err := tokenestimate.Count(s.model, delta.String()); err == nil && n > 0 {
				s.estimatedOutput += n
			}
		}
	case "response.output_text.done":
		if text := doc.Get("text"); text.Type == gjson.String && text.String() != "" {
			if n, err := tokenestimate.Count(s.model, text.String()); err == nil && n > s.estimatedOutput {
				s.estimatedOutput = n
			}
		}
	case "response.completed", "response.incomplete", "response.failed":
		if text := tokenestimate.ResponseText(payload); text != "" {
			if n, err := tokenestimate.Count(s.model, text); err == nil && n > s.estimatedOutput {
				s.estimatedOutput = n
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
			if n, err := tokenestimate.Count(s.model, piece); err == nil && n > 0 {
				s.estimatedOutput += n
			}
		}
	case "message_start", "message_delta", "message_stop", "content_block_start", "content_block_stop":
		// Handled by Anthropic usage extraction below; no duplicate output text here.
	default:
		// OpenAI Chat Completions / Legacy Completions / Gemini / DashScope.
		var deltaParts []string
		var fullParts []string
		doc.Get("choices").ForEach(func(_, choice gjson.Result) bool {
			if delta := choice.Get("delta"); delta.IsObject() {
				collectChoiceText(&deltaParts, delta)
			}
			if msg := choice.Get("message"); msg.IsObject() {
				collectChoiceText(&fullParts, msg)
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
		if len(deltaParts) > 0 {
			if n, err := tokenestimate.Count(s.model, strings.Join(deltaParts, "")); err == nil && n > 0 {
				s.estimatedOutput += n
			}
		}
		if len(fullParts) > 0 {
			if n, err := tokenestimate.Count(s.model, strings.Join(fullParts, "")); err == nil && n > s.estimatedOutput {
				s.estimatedOutput = n
			}
		}
	}

	// 2. Provider usage extraction (monotonic high-water marks; never double-counts).
	if eventType == "message_start" || eventType == "message_delta" || doc.Get("message.usage").IsObject() {
		extractAnthropicSSEUsage(s, doc)
		return
	}
	if usage := doc.Get("usage"); usage.IsObject() {
		if in := firstPositiveInt(usage, "prompt_tokens", "input_tokens"); in > s.reportedInput {
			s.reportedInput = in
		}
		if out := firstPositiveInt(usage, "completion_tokens", "output_tokens"); out > s.reportedOutput {
			s.reportedOutput = out
		}
	}
	if usage := doc.Get("response.usage"); usage.IsObject() {
		if in := firstPositiveInt(usage, "input_tokens", "prompt_tokens"); in > s.reportedInput {
			s.reportedInput = in
		}
		if out := firstPositiveInt(usage, "output_tokens", "completion_tokens"); out > s.reportedOutput {
			s.reportedOutput = out
		}
	}
	if um := doc.Get("usageMetadata"); um.IsObject() {
		if in := firstPositiveInt(um, "promptTokenCount"); in > s.reportedInput {
			s.reportedInput = in
		}
		out := firstPositiveInt(um, "candidatesTokenCount") + firstPositiveInt(um, "thoughtsTokenCount")
		if out > s.reportedOutput {
			s.reportedOutput = out
		}
	}
}

func extractAnthropicSSEUsage(s *streamState, doc gjson.Result) {
	update := func(u gjson.Result) {
		if !u.IsObject() {
			return
		}
		if v := u.Get("input_tokens").Int(); v > s.anthropicInput {
			s.anthropicInput = v
		}
		if v := u.Get("cache_creation_input_tokens").Int(); v > s.anthropicCacheCreation {
			s.anthropicCacheCreation = v
		}
		if v := u.Get("cache_read_input_tokens").Int(); v > s.anthropicCacheRead {
			s.anthropicCacheRead = v
		}
		if v := u.Get("output_tokens").Int(); v > s.anthropicOutput {
			s.anthropicOutput = v
		}
	}
	update(doc.Get("message.usage"))
	update(doc.Get("usage"))
	if totalIn := s.anthropicInput + s.anthropicCacheCreation + s.anthropicCacheRead; totalIn > s.reportedInput {
		s.reportedInput = totalIn
	}
	if s.anthropicOutput > s.reportedOutput {
		s.reportedOutput = s.anthropicOutput
	}
}

func collectChoiceText(parts *[]string, obj gjson.Result) {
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

func firstPositiveInt(obj gjson.Result, keys ...string) int64 {
	for _, k := range keys {
		if v := obj.Get(k); v.Exists() && v.Int() > 0 {
			return v.Int()
		}
	}
	return 0
}
