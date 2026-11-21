package ssepacer

import (
	"bytes"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Protocol identifies the SSE wire protocol of the stream.
type Protocol string

const (
	ProtocolAuto            Protocol = ""
	ProtocolChatCompletions Protocol = "chat_completions"
	ProtocolResponses       Protocol = "responses"
	ProtocolMessages        Protocol = "messages"
	ProtocolGemini          Protocol = "gemini"
	ProtocolDashScope       Protocol = "dashscope"
)

// SSEEvent is one complete framed SSE block (terminated by a blank line).
type SSEEvent struct {
	Raw       []byte
	EventName string
	ID        string
	HasID     bool
	Retry     string
	HasRetry  bool
	Data      []byte
	IsComment bool
}

// sseFramer incrementally splits arbitrary byte chunks into complete SSE events
// per WHATWG HTML SSE line-ending rules: CRLF ("\r\n"), LF ("\n"), and
// standalone CR ("\r") are all valid line endings, and any blank line (two
// consecutive line endings, including "\r\r") terminates an event immediately
// even while the connection stays open.
type sseFramer struct {
	buf          []byte
	lineHasBytes bool
	pendingLF    bool
}

func (f *sseFramer) Push(chunk []byte) []SSEEvent {
	var events []SSEEvent
	emit := func() {
		raw := make([]byte, len(f.buf))
		copy(raw, f.buf)
		f.buf = f.buf[:0]
		events = append(events, parseSSEEvent(raw))
	}
	for i := 0; i < len(chunk); i++ {
		b := chunk[i]
		if f.pendingLF {
			f.pendingLF = false
			if b == '\n' {
				if len(f.buf) > 0 {
					f.buf = append(f.buf, '\n')
				}
				continue
			}
		}
		if b == '\n' {
			f.buf = append(f.buf, '\n')
			if !f.lineHasBytes {
				emit()
			}
			f.lineHasBytes = false
			continue
		}
		if b == '\r' {
			f.buf = append(f.buf, '\r')
			if i+1 < len(chunk) && chunk[i+1] == '\n' {
				f.buf = append(f.buf, '\n')
				i++
			} else if i+1 == len(chunk) {
				f.pendingLF = true
			}
			if !f.lineHasBytes {
				emit()
			}
			f.lineHasBytes = false
			continue
		}
		f.buf = append(f.buf, b)
		f.lineHasBytes = true
	}
	if len(f.buf) == 0 {
		f.buf = nil
	}
	return events
}

func (f *sseFramer) Flush() []byte {
	f.lineHasBytes = false
	f.pendingLF = false
	if len(f.buf) == 0 {
		return nil
	}
	rem := make([]byte, len(f.buf))
	copy(rem, f.buf)
	f.buf = nil
	return rem
}

func (f *sseFramer) BufferedBytes() int {
	return len(f.buf)
}

func (f *sseFramer) Reset() {
	f.buf = nil
	f.lineHasBytes = false
	f.pendingLF = false
}

func splitSSELines(b []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i := 0; i < len(b); i++ {
		if b[i] == '\n' {
			lines = append(lines, b[start:i])
			start = i + 1
		} else if b[i] == '\r' {
			lines = append(lines, b[start:i])
			if i+1 < len(b) && b[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start <= len(b) {
		lines = append(lines, b[start:])
	}
	return lines
}

func parseSSEEvent(raw []byte) SSEEvent {
	ev := SSEEvent{Raw: raw}
	trimmed := bytes.TrimRight(raw, "\r\n")
	if len(trimmed) == 0 {
		ev.IsComment = true
		return ev
	}
	var dataParts [][]byte
	hasNonComment := false
	for _, line := range splitSSELines(trimmed) {
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		hasNonComment = true
		if bytes.HasPrefix(line, []byte("event:")) {
			ev.EventName = strings.TrimSpace(string(line[6:]))
		} else if bytes.HasPrefix(line, []byte("id:")) {
			val := line[3:]
			if len(val) > 0 && val[0] == ' ' {
				val = val[1:]
			}
			// Per WHATWG SSE spec, ignore id fields containing U+0000 NULL.
			if bytes.IndexByte(val, 0) < 0 {
				ev.ID = string(val)
				ev.HasID = true
			}
		} else if bytes.HasPrefix(line, []byte("retry:")) {
			val := line[6:]
			if len(val) > 0 && val[0] == ' ' {
				val = val[1:]
			}
			ev.Retry = string(val)
			ev.HasRetry = true
		} else if bytes.HasPrefix(line, []byte("data:")) {
			payload := line[5:]
			if len(payload) > 0 && payload[0] == ' ' {
				payload = payload[1:]
			}
			dataParts = append(dataParts, payload)
		}
	}
	if !hasNonComment {
		ev.IsComment = true
		return ev
	}
	if len(dataParts) == 1 {
		ev.Data = dataParts[0]
	} else if len(dataParts) > 1 {
		ev.Data = bytes.Join(dataParts, []byte("\n"))
	}
	return ev
}

type deltaChannel int

const (
	channelContent deltaChannel = iota
	channelReasoning
	channelToolArgs
)

type dashScopeCandidateText struct {
	candidate    int
	channel      deltaChannel
	text         string
	finishReason string
}

type extractedDelta struct {
	protocol       Protocol
	content        string
	reasoning      string
	toolArgs       string
	terminal       bool
	hasSeq         bool
	seqNum         int64
	split          *splittableDelta
	dashScopeTexts []dashScopeCandidateText
}

type splittableDelta struct {
	protocol         Protocol
	channel          deltaChannel
	text             string
	cumulative       bool
	cumulativePrefix string
	jsonPath         string
	finishPath       string
	finishNullRaw    []byte
	usagePath        string
	isChatTool       bool
	chatHasRole      bool
	chatFinish       gjson.Result
	chatUsage        gjson.Result
	dashScopeCand    int
}

func analyzeEvent(proto Protocol, ev SSEEvent) extractedDelta {
	if ev.IsComment || len(ev.Data) == 0 {
		return extractedDelta{}
	}
	trimmedData := bytes.TrimSpace(ev.Data)
	if bytes.Equal(trimmedData, []byte("[DONE]")) {
		return extractedDelta{terminal: true}
	}
	if !gjson.ValidBytes(trimmedData) {
		return extractedDelta{}
	}
	obj := gjson.ParseBytes(trimmedData)
	eventType := ev.EventName
	if eventType == "" {
		eventType = obj.Get("type").String()
	}

	resolved := proto
	if resolved == ProtocolAuto {
		resolved = detectEventProtocol(eventType, obj)
	}

	var out extractedDelta
	switch resolved {
	case ProtocolResponses:
		out = analyzeResponsesEvent(eventType, obj)
		if seq := obj.Get("sequence_number"); seq.Exists() && seq.Type == gjson.Number {
			out.hasSeq = true
			out.seqNum = seq.Int()
		}
	case ProtocolMessages:
		out = analyzeMessagesEvent(eventType, obj)
	case ProtocolChatCompletions:
		out = analyzeChatEvent(obj)
	case ProtocolGemini:
		out = analyzeGeminiEvent(obj)
	case ProtocolDashScope:
		out = analyzeDashScopeEvent(obj)
	default:
		return extractedDelta{}
	}
	out.protocol = resolved
	return out
}

func detectEventProtocol(eventType string, obj gjson.Result) Protocol {
	if strings.HasPrefix(eventType, "response.") {
		return ProtocolResponses
	}
	switch eventType {
	case "message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop", "ping":
		return ProtocolMessages
	}
	if obj.Get("choices").IsArray() {
		return ProtocolChatCompletions
	}
	if obj.Get("candidates").IsArray() {
		return ProtocolGemini
	}
	if obj.Get("output.choices").IsArray() || obj.Get("output.text").Type == gjson.String {
		return ProtocolDashScope
	}
	return ProtocolAuto
}

func analyzeResponsesEvent(eventType string, obj gjson.Result) extractedDelta {
	switch eventType {
	case "response.output_text.delta":
		text := obj.Get("delta").String()
		if text == "" {
			return extractedDelta{}
		}
		return extractedDelta{
			content: text,
			split: &splittableDelta{
				protocol: ProtocolResponses,
				channel:  channelContent,
				text:     text,
				jsonPath: "delta",
			},
		}
	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		text := obj.Get("delta").String()
		if text == "" {
			return extractedDelta{}
		}
		return extractedDelta{
			reasoning: text,
			split: &splittableDelta{
				protocol: ProtocolResponses,
				channel:  channelReasoning,
				text:     text,
				jsonPath: "delta",
			},
		}
	case "response.function_call_arguments.delta":
		text := obj.Get("delta").String()
		if text == "" {
			return extractedDelta{}
		}
		return extractedDelta{
			toolArgs: text,
			split: &splittableDelta{
				protocol: ProtocolResponses,
				channel:  channelToolArgs,
				text:     text,
				jsonPath: "delta",
			},
		}
	case "response.completed", "response.incomplete", "response.failed":
		return extractedDelta{terminal: true}
	default:
		// response.output_text.done, response.created, response.in_progress, etc. cost 0 tokens.
		return extractedDelta{}
	}
}

func analyzeMessagesEvent(eventType string, obj gjson.Result) extractedDelta {
	switch eventType {
	case "content_block_delta":
		deltaType := obj.Get("delta.type").String()
		switch deltaType {
		case "text_delta":
			text := obj.Get("delta.text").String()
			if text == "" {
				return extractedDelta{}
			}
			return extractedDelta{
				content: text,
				split: &splittableDelta{
					protocol: ProtocolMessages,
					channel:  channelContent,
					text:     text,
					jsonPath: "delta.text",
				},
			}
		case "thinking_delta":
			text := obj.Get("delta.thinking").String()
			if text == "" {
				return extractedDelta{}
			}
			return extractedDelta{
				reasoning: text,
				split: &splittableDelta{
					protocol: ProtocolMessages,
					channel:  channelReasoning,
					text:     text,
					jsonPath: "delta.thinking",
				},
			}
		case "input_json_delta":
			text := obj.Get("delta.partial_json").String()
			if text == "" {
				return extractedDelta{}
			}
			return extractedDelta{
				toolArgs: text,
				split: &splittableDelta{
					protocol: ProtocolMessages,
					channel:  channelToolArgs,
					text:     text,
					jsonPath: "delta.partial_json",
				},
			}
		}
		return extractedDelta{}
	case "message_stop":
		return extractedDelta{terminal: true}
	default:
		// message_start, content_block_start, content_block_stop, message_delta, ping cost 0.
		return extractedDelta{}
	}
}

func analyzeChatEvent(obj gjson.Result) extractedDelta {
	choices := obj.Get("choices")
	if !choices.IsArray() {
		return extractedDelta{}
	}
	arr := choices.Array()
	if len(arr) == 0 {
		// Usage-only chunk (choices: []) costs 0 tokens.
		return extractedDelta{}
	}

	var out extractedDelta
	var contentBuf, reasoningBuf, toolBuf strings.Builder
	for _, choice := range arr {
		delta := choice.Get("delta")
		if v := delta.Get("content"); v.Type == gjson.String && v.String() != "" {
			contentBuf.WriteString(v.String())
		}
		if v := delta.Get("reasoning_content"); v.Type == gjson.String && v.String() != "" {
			reasoningBuf.WriteString(v.String())
		} else if v := delta.Get("reasoning"); v.Type == gjson.String && v.String() != "" {
			reasoningBuf.WriteString(v.String())
		}
		if tcs := delta.Get("tool_calls"); tcs.IsArray() {
			tcs.ForEach(func(_, tc gjson.Result) bool {
				if args := tc.Get("function.arguments"); args.Type == gjson.String && args.String() != "" {
					toolBuf.WriteString(args.String())
				}
				return true
			})
		}
		if fc := delta.Get("function_call.arguments"); fc.Type == gjson.String && fc.String() != "" {
			toolBuf.WriteString(fc.String())
		}
		// Legacy completions streaming text field
		if v := choice.Get("text"); v.Type == gjson.String && v.String() != "" {
			contentBuf.WriteString(v.String())
		}
	}
	out.content = contentBuf.String()
	out.reasoning = reasoningBuf.String()
	out.toolArgs = toolBuf.String()

	// Single-choice frames with a single populated text/reasoning/tool channel
	// can be safely split into valid incremental Chat Completions frames.
	if len(arr) == 1 {
		c0 := arr[0]
		d0 := c0.Get("delta")
		hasContent := out.content != "" && d0.Get("content").Type == gjson.String
		hasReasoning := out.reasoning != ""
		hasTool := out.toolArgs != ""
		channels := 0
		if hasContent {
			channels++
		}
		if hasReasoning {
			channels++
		}
		if hasTool {
			channels++
		}
		if channels == 1 {
			sd := &splittableDelta{
				protocol:    ProtocolChatCompletions,
				chatHasRole: d0.Get("role").Exists(),
				chatFinish:  c0.Get("finish_reason"),
				chatUsage:   obj.Get("usage"),
			}
			switch {
			case hasContent:
				sd.channel = channelContent
				sd.text = out.content
				sd.jsonPath = "choices.0.delta.content"
				out.split = sd
			case hasReasoning:
				sd.channel = channelReasoning
				sd.text = out.reasoning
				if d0.Get("reasoning_content").Type == gjson.String {
					sd.jsonPath = "choices.0.delta.reasoning_content"
				} else {
					sd.jsonPath = "choices.0.delta.reasoning"
				}
				out.split = sd
			case hasTool && len(d0.Get("tool_calls").Array()) == 1 && d0.Get("tool_calls.0.function.arguments").Type == gjson.String:
				sd.channel = channelToolArgs
				sd.text = out.toolArgs
				sd.jsonPath = "choices.0.delta.tool_calls.0.function.arguments"
				sd.isChatTool = true
				out.split = sd
			}
		}
	}
	return out
}

func analyzeGeminiEvent(obj gjson.Result) extractedDelta {
	candidates := obj.Get("candidates")
	if !candidates.IsArray() {
		return extractedDelta{}
	}
	arr := candidates.Array()
	if len(arr) == 0 {
		return extractedDelta{}
	}

	var out extractedDelta
	var contentBuf, reasoningBuf, toolBuf strings.Builder
	hasFinish := false
	for _, cand := range arr {
		if fr := cand.Get("finishReason"); fr.Type == gjson.String && fr.String() != "" {
			hasFinish = true
		}
		parts := cand.Get("content.parts")
		if !parts.IsArray() {
			continue
		}
		parts.ForEach(func(_, part gjson.Result) bool {
			if t := part.Get("text"); t.Type == gjson.String && t.String() != "" {
				if part.Get("thought").Bool() {
					reasoningBuf.WriteString(t.String())
				} else {
					contentBuf.WriteString(t.String())
				}
			}
			if fc := part.Get("functionCall"); fc.Exists() && fc.Type != gjson.Null {
				if args := fc.Get("args"); args.Exists() && args.Raw != "" {
					toolBuf.WriteString(args.Raw)
				}
			}
			return true
		})
	}
	out.content = contentBuf.String()
	out.reasoning = reasoningBuf.String()
	out.toolArgs = toolBuf.String()
	if hasFinish && out.content == "" && out.reasoning == "" && out.toolArgs == "" {
		out.terminal = true
	}

	if len(arr) == 1 {
		c0 := arr[0]
		parts := c0.Get("content.parts").Array()
		if len(parts) == 1 && out.toolArgs == "" {
			p0 := parts[0]
			if t := p0.Get("text"); t.Type == gjson.String && t.String() != "" {
				ch := channelContent
				if p0.Get("thought").Bool() {
					ch = channelReasoning
				}
				out.split = &splittableDelta{
					protocol:   ProtocolGemini,
					channel:    ch,
					text:       t.String(),
					jsonPath:   "candidates.0.content.parts.0.text",
					finishPath: "candidates.0.finishReason",
					usagePath:  "usageMetadata",
					chatFinish: c0.Get("finishReason"),
					chatUsage:  obj.Get("usageMetadata"),
				}
			}
		}
	}
	return out
}

func analyzeDashScopeEvent(obj gjson.Result) extractedDelta {
	var out extractedDelta
	var contentBuf, reasoningBuf, toolBuf strings.Builder
	hasFinish := false

	choices := obj.Get("output.choices")
	if choices.IsArray() {
		arr := choices.Array()
		hasToolCalls := false
		for idx, choice := range arr {
			fr := choice.Get("finish_reason").String()
			if fr != "" && fr != "null" {
				hasFinish = true
			}
			msg := choice.Get("message")
			if !msg.IsObject() {
				continue
			}
			if v := msg.Get("content"); v.Type == gjson.String && v.String() != "" {
				contentBuf.WriteString(v.String())
				out.dashScopeTexts = append(out.dashScopeTexts, dashScopeCandidateText{
					candidate:    idx,
					channel:      channelContent,
					text:         v.String(),
					finishReason: fr,
				})
			} else if v.IsArray() {
				var partText strings.Builder
				v.ForEach(func(_, item gjson.Result) bool {
					if t := item.Get("text"); t.Type == gjson.String && t.String() != "" {
						partText.WriteString(t.String())
					}
					return true
				})
				if partText.Len() > 0 {
					s := partText.String()
					contentBuf.WriteString(s)
					out.dashScopeTexts = append(out.dashScopeTexts, dashScopeCandidateText{
						candidate:    idx,
						channel:      channelContent,
						text:         s,
						finishReason: fr,
					})
				}
			}
			if v := msg.Get("reasoning_content"); v.Type == gjson.String && v.String() != "" {
				reasoningBuf.WriteString(v.String())
				out.dashScopeTexts = append(out.dashScopeTexts, dashScopeCandidateText{
					candidate:    idx,
					channel:      channelReasoning,
					text:         v.String(),
					finishReason: fr,
				})
			}
			if tcs := msg.Get("tool_calls"); tcs.IsArray() && len(tcs.Array()) > 0 {
				hasToolCalls = true
				tcs.ForEach(func(_, tc gjson.Result) bool {
					if args := tc.Get("function.arguments"); args.Type == gjson.String && args.String() != "" {
						toolBuf.WriteString(args.String())
					}
					return true
				})
			}
		}

		out.toolArgs = toolBuf.String()
		if len(arr) == 1 && !hasToolCalls && out.toolArgs == "" {
			c0 := arr[0]
			m0 := c0.Get("message")
			hasContent := m0.Get("content").Type == gjson.String && m0.Get("content").String() != ""
			hasReasoning := m0.Get("reasoning_content").Type == gjson.String && m0.Get("reasoning_content").String() != ""
			if hasContent != hasReasoning {
				sd := &splittableDelta{
					protocol:      ProtocolDashScope,
					finishPath:    "output.choices.0.finish_reason",
					finishNullRaw: []byte(`"null"`),
					usagePath:     "usage",
					chatFinish:    c0.Get("finish_reason"),
					chatUsage:     obj.Get("usage"),
					dashScopeCand: 0,
				}
				if c0.Get("finish_reason").Type == gjson.Null {
					sd.finishNullRaw = []byte("null")
				}
				if hasContent {
					sd.channel = channelContent
					sd.text = m0.Get("content").String()
					sd.jsonPath = "output.choices.0.message.content"
				} else {
					sd.channel = channelReasoning
					sd.text = m0.Get("reasoning_content").String()
					sd.jsonPath = "output.choices.0.message.reasoning_content"
				}
				out.split = sd
			}
		}
	} else if t := obj.Get("output.text"); t.Type == gjson.String {
		fr := obj.Get("output.finish_reason").String()
		if fr != "" && fr != "null" {
			hasFinish = true
		}
		if t.String() != "" {
			contentBuf.WriteString(t.String())
			out.dashScopeTexts = append(out.dashScopeTexts, dashScopeCandidateText{
				candidate:    -1,
				channel:      channelContent,
				text:         t.String(),
				finishReason: fr,
			})
			sd := &splittableDelta{
				protocol:      ProtocolDashScope,
				channel:       channelContent,
				text:          t.String(),
				jsonPath:      "output.text",
				finishPath:    "output.finish_reason",
				finishNullRaw: []byte(`"null"`),
				usagePath:     "usage",
				chatFinish:    obj.Get("output.finish_reason"),
				chatUsage:     obj.Get("usage"),
				dashScopeCand: -1,
			}
			if obj.Get("output.finish_reason").Type == gjson.Null {
				sd.finishNullRaw = []byte("null")
			}
			out.split = sd
		}
	}

	out.content = contentBuf.String()
	out.reasoning = reasoningBuf.String()
	out.toolArgs = toolBuf.String()
	if hasFinish && out.content == "" && out.reasoning == "" && out.toolArgs == "" {
		out.terminal = true
	}
	return out
}

type splitPiece struct {
	raw  []byte
	text string
}

type splitFrameTemplate struct {
	prefix   []byte
	mid      []byte
	suffix   []byte
	hasSeq   bool
	seqFirst bool
}

func (t *splitFrameTemplate) render(piece string, seqNum int64) []byte {
	// Pre-size for JSON string quotes + minor escaping overhead + decimal seq.
	capHint := len(t.prefix) + len(t.mid) + len(t.suffix) + len(piece) + 24
	buf := make([]byte, 0, capHint)
	if !t.hasSeq {
		buf = append(buf, t.prefix...)
		buf = appendJSONString(buf, piece)
		buf = append(buf, t.suffix...)
		return buf
	}
	if t.seqFirst {
		buf = append(buf, t.prefix...)
		buf = strconv.AppendInt(buf, seqNum, 10)
		buf = append(buf, t.mid...)
		buf = appendJSONString(buf, piece)
		buf = append(buf, t.suffix...)
		return buf
	}
	buf = append(buf, t.prefix...)
	buf = appendJSONString(buf, piece)
	buf = append(buf, t.mid...)
	buf = strconv.AppendInt(buf, seqNum, 10)
	buf = append(buf, t.suffix...)
	return buf
}

func buildSplitFrameTemplate(ssePrefix, tmplJSON []byte, jsonPath string, hasSeq bool) (*splitFrameTemplate, bool) {
	val := gjson.GetBytes(tmplJSON, jsonPath)
	if !val.Exists() || val.Type != gjson.String || val.Index <= 0 || val.Index+len(val.Raw) > len(tmplJSON) {
		return nil, false
	}
	valStart := val.Index
	valEnd := val.Index + len(val.Raw)

	if !hasSeq {
		prefix := make([]byte, 0, len(ssePrefix)+valStart)
		prefix = append(prefix, ssePrefix...)
		prefix = append(prefix, tmplJSON[:valStart]...)
		suffix := make([]byte, 0, len(tmplJSON)-valEnd+2)
		suffix = append(suffix, tmplJSON[valEnd:]...)
		suffix = append(suffix, '\n', '\n')
		return &splitFrameTemplate{prefix: prefix, suffix: suffix}, true
	}

	seq := gjson.GetBytes(tmplJSON, "sequence_number")
	if !seq.Exists() || seq.Type != gjson.Number || seq.Index <= 0 || seq.Index+len(seq.Raw) > len(tmplJSON) {
		return nil, false
	}
	seqStart := seq.Index
	seqEnd := seq.Index + len(seq.Raw)

	if seqEnd <= valStart {
		prefix := make([]byte, 0, len(ssePrefix)+seqStart)
		prefix = append(prefix, ssePrefix...)
		prefix = append(prefix, tmplJSON[:seqStart]...)
		mid := append([]byte(nil), tmplJSON[seqEnd:valStart]...)
		suffix := make([]byte, 0, len(tmplJSON)-valEnd+2)
		suffix = append(suffix, tmplJSON[valEnd:]...)
		suffix = append(suffix, '\n', '\n')
		return &splitFrameTemplate{
			prefix:   prefix,
			mid:      mid,
			suffix:   suffix,
			hasSeq:   true,
			seqFirst: true,
		}, true
	}
	if valEnd <= seqStart {
		prefix := make([]byte, 0, len(ssePrefix)+valStart)
		prefix = append(prefix, ssePrefix...)
		prefix = append(prefix, tmplJSON[:valStart]...)
		mid := append([]byte(nil), tmplJSON[valEnd:seqStart]...)
		suffix := make([]byte, 0, len(tmplJSON)-seqEnd+2)
		suffix = append(suffix, tmplJSON[seqEnd:]...)
		suffix = append(suffix, '\n', '\n')
		return &splitFrameTemplate{
			prefix:   prefix,
			mid:      mid,
			suffix:   suffix,
			hasSeq:   true,
			seqFirst: false,
		}, true
	}
	return nil, false
}

// splitEvent splits an oversized splittable SSE event into valid incremental
// protocol SSE events whose text pieces each have <= maxTokens tokens.
// It strips the oversized text once into a small JSON skeleton and reuses
// compiled prefix/suffix templates so allocations scale linearly with input length.
// Returns nil if splitting is unnecessary or fails.
func splitEvent(ev SSEEvent, sd *splittableDelta, maxTokens int, hasSeq bool, seqStart int64) []splitPiece {
	if sd == nil || maxTokens <= 0 || sd.text == "" {
		return nil
	}
	pieces := splitTextByTokens(sd.text, maxTokens)
	if len(pieces) <= 1 {
		return nil
	}

	baseData := bytes.TrimSpace(ev.Data)
	// Strip the oversized text field ONCE into a tiny skeleton (~100-300 bytes)
	// so all template mutations and per-piece renders stay O(1) in original length.
	target := gjson.GetBytes(baseData, sd.jsonPath)
	var skeleton []byte
	if target.Exists() && target.Type == gjson.String && target.Index > 0 && target.Index+len(target.Raw) <= len(baseData) {
		skeleton = make([]byte, 0, len(baseData)-len(target.Raw)+2)
		skeleton = append(skeleton, baseData[:target.Index]...)
		skeleton = append(skeleton, '"', '"')
		skeleton = append(skeleton, baseData[target.Index+len(target.Raw):]...)
	} else {
		var err error
		skeleton, err = sjson.SetBytes(append([]byte(nil), baseData...), sd.jsonPath, "")
		if err != nil {
			return nil
		}
	}

	firstPrefix := buildSSEPrefix(ev.EventName, false, "", ev.HasRetry, ev.Retry)
	midPrefix := buildSSEPrefix(ev.EventName, false, "", false, "")
	lastPrefix := buildSSEPrefix(ev.EventName, ev.HasID, ev.ID, false, "")

	var firstTmpl, midTmpl, lastTmpl *splitFrameTemplate
	if sd.protocol == ProtocolChatCompletions {
		firstJSON := append([]byte(nil), skeleton...)
		var err error
		if sd.chatFinish.Exists() && sd.chatFinish.Type != gjson.Null {
			firstJSON, err = sjson.SetRawBytes(firstJSON, "choices.0.finish_reason", []byte("null"))
			if err != nil {
				return nil
			}
		}
		if sd.chatUsage.Exists() {
			firstJSON, err = sjson.DeleteBytes(firstJSON, "usage")
			if err != nil {
				return nil
			}
		}

		stripNonFirst := func(src []byte) ([]byte, error) {
			dst := append([]byte(nil), src...)
			var derr error
			if sd.chatHasRole {
				dst, derr = sjson.DeleteBytes(dst, "choices.0.delta.role")
				if derr != nil {
					return nil, derr
				}
			}
			if sd.isChatTool {
				for _, f := range []string{"choices.0.delta.tool_calls.0.id", "choices.0.delta.tool_calls.0.type", "choices.0.delta.tool_calls.0.function.name"} {
					dst, derr = sjson.DeleteBytes(dst, f)
					if derr != nil {
						return nil, derr
					}
				}
			}
			return dst, nil
		}

		midJSON, err := stripNonFirst(firstJSON)
		if err != nil {
			return nil
		}
		lastJSON, err := stripNonFirst(skeleton)
		if err != nil {
			return nil
		}

		var ok bool
		if firstTmpl, ok = buildSplitFrameTemplate(firstPrefix, firstJSON, sd.jsonPath, false); !ok {
			return nil
		}
		if midTmpl, ok = buildSplitFrameTemplate(midPrefix, midJSON, sd.jsonPath, false); !ok {
			return nil
		}
		if lastTmpl, ok = buildSplitFrameTemplate(lastPrefix, lastJSON, sd.jsonPath, false); !ok {
			return nil
		}
	} else if sd.protocol == ProtocolGemini || sd.protocol == ProtocolDashScope {
		nonLastJSON := append([]byte(nil), skeleton...)
		var err error
		if sd.finishPath != "" && sd.chatFinish.Exists() && sd.chatFinish.Type != gjson.Null {
			if len(sd.finishNullRaw) > 0 {
				nonLastJSON, err = sjson.SetRawBytes(nonLastJSON, sd.finishPath, sd.finishNullRaw)
			} else {
				nonLastJSON, err = sjson.DeleteBytes(nonLastJSON, sd.finishPath)
			}
			if err != nil {
				return nil
			}
		}
		if sd.usagePath != "" && sd.chatUsage.Exists() {
			nonLastJSON, err = sjson.DeleteBytes(nonLastJSON, sd.usagePath)
			if err != nil {
				return nil
			}
		}
		var ok bool
		if firstTmpl, ok = buildSplitFrameTemplate(firstPrefix, nonLastJSON, sd.jsonPath, false); !ok {
			return nil
		}
		if midTmpl, ok = buildSplitFrameTemplate(midPrefix, nonLastJSON, sd.jsonPath, false); !ok {
			return nil
		}
		if lastTmpl, ok = buildSplitFrameTemplate(lastPrefix, skeleton, sd.jsonPath, false); !ok {
			return nil
		}
	} else if ev.HasRetry || ev.HasID {
		var ok bool
		if firstTmpl, ok = buildSplitFrameTemplate(firstPrefix, skeleton, sd.jsonPath, hasSeq); !ok {
			return nil
		}
		if midTmpl, ok = buildSplitFrameTemplate(midPrefix, skeleton, sd.jsonPath, hasSeq); !ok {
			return nil
		}
		if lastTmpl, ok = buildSplitFrameTemplate(lastPrefix, skeleton, sd.jsonPath, hasSeq); !ok {
			return nil
		}
	} else {
		tmpl, ok := buildSplitFrameTemplate(midPrefix, skeleton, sd.jsonPath, hasSeq)
		if !ok {
			return nil
		}
		firstTmpl, midTmpl, lastTmpl = tmpl, tmpl, tmpl
	}

	out := make([]splitPiece, len(pieces))
	lastIdx := len(pieces) - 1
	var cumulativeBuf strings.Builder
	if sd.cumulative {
		cumulativeBuf.WriteString(sd.cumulativePrefix)
	}
	for i, piece := range pieces {
		tmpl := midTmpl
		if i == 0 {
			tmpl = firstTmpl
		} else if i == lastIdx {
			tmpl = lastTmpl
		}
		renderText := piece
		if sd.cumulative {
			cumulativeBuf.WriteString(piece)
			renderText = cumulativeBuf.String()
		}
		out[i] = splitPiece{
			raw:  tmpl.render(renderText, seqStart+int64(i)),
			text: piece,
		}
	}
	return out
}

func rewriteResponsesSeq(ev SSEEvent, newSeq int64) []byte {
	baseData := bytes.TrimSpace(ev.Data)
	seq := gjson.GetBytes(baseData, "sequence_number")
	var updated []byte
	if seq.Exists() && seq.Type == gjson.Number && seq.Index > 0 && seq.Index+len(seq.Raw) <= len(baseData) {
		updated = make([]byte, 0, len(baseData)+8)
		updated = append(updated, baseData[:seq.Index]...)
		updated = strconv.AppendInt(updated, newSeq, 10)
		updated = append(updated, baseData[seq.Index+len(seq.Raw):]...)
	} else {
		var err error
		updated, err = sjson.SetBytes(append([]byte(nil), baseData...), "sequence_number", newSeq)
		if err != nil {
			return ev.Raw
		}
	}
	return encodeSSEEvent(ev, updated)
}

func appendJSONString(dst []byte, s string) []byte {
	const hexDigits = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' {
				i++
				continue
			}
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '"':
				dst = append(dst, '\\', '"')
			case '\\':
				dst = append(dst, '\\', '\\')
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0x0f])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\ufffd`...)
			i += size
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, '\\', 'u', '2', '0', '2', hexDigits[r&0x0f])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	dst = append(dst, '"')
	return dst
}

func buildSSEPrefix(eventName string, hasID bool, id string, hasRetry bool, retry string) []byte {
	capHint := len("data: ")
	if hasRetry {
		capHint += len("retry: ") + len(retry) + 1
	}
	if hasID {
		capHint += len("id: ") + len(id) + 1
	}
	if eventName != "" {
		capHint += len("event: ") + len(eventName) + 1
	}
	prefix := make([]byte, 0, capHint)
	if hasRetry {
		prefix = append(prefix, "retry: "...)
		prefix = append(prefix, retry...)
		prefix = append(prefix, '\n')
	}
	if hasID {
		prefix = append(prefix, "id: "...)
		prefix = append(prefix, id...)
		prefix = append(prefix, '\n')
	}
	if eventName != "" {
		prefix = append(prefix, "event: "...)
		prefix = append(prefix, eventName...)
		prefix = append(prefix, '\n')
	}
	prefix = append(prefix, "data: "...)
	return prefix
}

func encodeSSEEvent(ev SSEEvent, data []byte) []byte {
	prefix := buildSSEPrefix(ev.EventName, ev.HasID, ev.ID, ev.HasRetry, ev.Retry)
	out := make([]byte, 0, len(prefix)+len(data)+2)
	out = append(out, prefix...)
	out = append(out, data...)
	out = append(out, '\n', '\n')
	return out
}

// splitTextByTokens splits text on UTF-8 rune boundaries so each piece counts
// at most maxTokens tokens under StreamTokenCounter.
func splitTextByTokens(text string, maxTokens int) []string {
	if maxTokens <= 0 || text == "" {
		return []string{text}
	}
	var c StreamTokenCounter
	var pieces []string
	start := 0
	pieceTokens := 0
	for i := 0; i < len(text); {
		_, size := utf8.DecodeRuneInString(text[i:])
		delta := c.Count(text[i : i+size])
		if pieceTokens > 0 && pieceTokens+delta > maxTokens {
			pieces = append(pieces, text[start:i])
			start = i
			pieceTokens = delta
		} else {
			pieceTokens += delta
		}
		i += size
	}
	if start < len(text) {
		pieces = append(pieces, text[start:])
	}
	return pieces
}
