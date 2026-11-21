package ssepacer

import (
	"math"
	"time"
)

const (
	// DefaultMaxBufferBytes bounds per-stream queued SSE bytes before applying
	// upstream backpressure.
	DefaultMaxBufferBytes = 2 * 1024 * 1024

	// defaultBurstWindowSeconds caps short-window burst to 250ms of rate.
	defaultBurstWindowSeconds = 0.25
	// defaultInitialWindowSeconds grants 100ms (1 tick) initial allowance so
	// the first content event forwards immediately with zero artificial delay.
	defaultInitialWindowSeconds = 0.1
	// defaultMinBurstTokens ensures atomic small events never starve.
	defaultMinBurstTokens = 2.0
)

func defaultBurstTokens(rate float64) float64 {
	return math.Max(defaultMinBurstTokens, math.Ceil(rate*defaultBurstWindowSeconds))
}

// Config configures a single StreamPacer instance.
type Config struct {
	RateTokensPerSec float64
	BurstTokens      float64
	InitialTokens    float64
	SplitMaxTokens   int
	MaxBufferBytes   int
	Protocol         Protocol
	// DashScopeIncremental optionally forces DashScope incremental (true) or
	// cumulative (false) mode. When nil (default), StreamPacer auto-detects
	// cumulative vs incremental per candidate from incoming frames.
	DashScopeIncremental *bool
	Now                  func() time.Time
}

// DefaultConfig builds sensible per-stream pacing defaults for a user's
// tokens/sec limit.
func DefaultConfig(rateTokensPerSec uint64, proto Protocol) Config {
	rate := float64(rateTokensPerSec)
	burst := defaultBurstTokens(rate)
	initial := math.Min(burst, math.Max(1.0, rate*defaultInitialWindowSeconds))
	splitMax := int(math.Max(2, math.Round(rate*0.1)))
	if splitMax > int(burst) {
		splitMax = int(burst)
	}
	if splitMax < 1 {
		splitMax = 1
	}
	return Config{
		RateTokensPerSec: rate,
		BurstTokens:      burst,
		InitialTokens:    initial,
		SplitMaxTokens:   splitMax,
		MaxBufferBytes:   DefaultMaxBufferBytes,
		Protocol:         proto,
		Now:              time.Now,
	}
}

type queuedFrame struct {
	raw      []byte
	cost     float64
	terminal bool
}

type dashScopeCandidateKey struct {
	candidate int
	channel   deltaChannel
}

type dashScopeCandidateState struct {
	prev       string
	cumulative bool
}

// StreamPacer paces one HTTP SSE stream independently at its configured
// tokens/sec rate, preserving FIFO ordering, tool arguments, usage frames,
// heartbeats, and terminal-last semantics.
type StreamPacer struct {
	cfg              Config
	allowance        float64
	lastRefill       time.Time
	clockStarted     bool
	framer           sseFramer
	contentCounter   StreamTokenCounter
	reasoningCounter StreamTokenCounter
	toolArgsCounter  StreamTokenCounter
	dashScopeStates  map[dashScopeCandidateKey]*dashScopeCandidateState
	queue            []queuedFrame
	head             int
	queuedBytes      int
	respSeqOffset    int64
	respLastSeq      int64
	respSeqStarted   bool
	upstreamEnded    bool
	finished         bool
	cancelled        bool
}

// NewStreamPacer constructs a per-stream pacer.
func NewStreamPacer(cfg Config) *StreamPacer {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxBufferBytes <= 0 {
		cfg.MaxBufferBytes = DefaultMaxBufferBytes
	}
	if cfg.RateTokensPerSec > 0 {
		if cfg.BurstTokens <= 0 {
			cfg.BurstTokens = defaultBurstTokens(cfg.RateTokensPerSec)
		}
		if cfg.InitialTokens <= 0 {
			cfg.InitialTokens = math.Min(cfg.BurstTokens, math.Max(1.0, cfg.RateTokensPerSec*defaultInitialWindowSeconds))
		}
		if cfg.SplitMaxTokens <= 0 {
			cfg.SplitMaxTokens = int(math.Max(1, math.Round(cfg.RateTokensPerSec*0.1)))
		}
	}
	return &StreamPacer{
		cfg:       cfg,
		allowance: cfg.InitialTokens,
	}
}

// Enabled reports whether pacing is active (RateTokensPerSec > 0).
func (p *StreamPacer) Enabled() bool {
	return p.cfg.RateTokensPerSec > 0
}

// Push ingests an upstream SSE chunk and marks whether upstream has ended.
func (p *StreamPacer) Push(chunk []byte, endOfStream bool) {
	if p.cancelled || p.finished {
		return
	}
	events := p.framer.Push(chunk)
	for _, ev := range events {
		p.enqueueEvent(ev)
	}
	if endOfStream {
		p.upstreamEnded = true
		if trailing := p.framer.Flush(); len(trailing) > 0 {
			ev := parseSSEEvent(trailing)
			p.enqueueEvent(ev)
		}
	}
}

func (p *StreamPacer) enqueueEvent(ev SSEEvent) {
	info := analyzeEvent(p.cfg.Protocol, ev)
	if info.protocol == ProtocolDashScope && len(info.dashScopeTexts) > 0 {
		p.resolveDashScopeDelta(&info)
	}
	hasRespSeq := info.protocol == ProtocolResponses && info.hasSeq
	var seqBase int64
	if hasRespSeq {
		seqBase = info.seqNum + p.respSeqOffset
		if p.respSeqStarted && seqBase <= p.respLastSeq {
			seqBase = p.respLastSeq + 1
		}
	}
	if info.split != nil && p.cfg.SplitMaxTokens > 0 {
		if subPieces := splitEvent(ev, info.split, p.cfg.SplitMaxTokens, hasRespSeq, seqBase); len(subPieces) > 1 {
			for _, sp := range subPieces {
				p.appendFrame(sp.raw, p.countChannel(info.split.channel, sp.text), false)
			}
			if hasRespSeq {
				lastAssigned := seqBase + int64(len(subPieces)-1)
				p.respLastSeq = lastAssigned
				p.respSeqStarted = true
				p.respSeqOffset = lastAssigned - info.seqNum
			}
			return
		}
	}
	raw := ev.Raw
	if hasRespSeq {
		if seqBase != info.seqNum {
			raw = rewriteResponsesSeq(ev, seqBase)
		}
		p.respLastSeq = seqBase
		p.respSeqStarted = true
		p.respSeqOffset = seqBase - info.seqNum
	}
	p.appendFrame(raw, p.countDelta(info), info.terminal)
}

func (p *StreamPacer) resolveDashScopeDelta(info *extractedDelta) {
	if p.dashScopeStates == nil {
		p.dashScopeStates = make(map[dashScopeCandidateKey]*dashScopeCandidateState)
	}
	info.content = ""
	info.reasoning = ""
	for _, entry := range info.dashScopeTexts {
		key := dashScopeCandidateKey{candidate: entry.candidate, channel: entry.channel}
		st, ok := p.dashScopeStates[key]
		if !ok {
			st = &dashScopeCandidateState{}
			if p.cfg.DashScopeIncremental != nil {
				st.cumulative = !*p.cfg.DashScopeIncremental
			}
			p.dashScopeStates[key] = st
		}

		prev := st.prev
		curr := entry.text
		var delta string
		isCumulative := st.cumulative
		if p.cfg.DashScopeIncremental != nil {
			if isCumulative {
				if prev != "" && len(curr) >= len(prev) && curr[:len(prev)] == prev {
					delta = curr[len(prev):]
				} else {
					delta = curr
				}
				st.prev = curr
			} else {
				delta = curr
				st.prev = curr
			}
		} else {
			if isCumulative {
				if prev != "" && len(curr) >= len(prev) && curr[:len(prev)] == prev {
					delta = curr[len(prev):]
				} else {
					delta = curr
				}
				st.prev = curr
			} else if prev != "" && len(curr) > len(prev) && curr[:len(prev)] == prev {
				// Strictly extending previous snapshot: switch to cumulative mode.
				st.cumulative = true
				isCumulative = true
				delta = curr[len(prev):]
				st.prev = curr
			} else if prev != "" && curr == prev && entry.finishReason != "" && entry.finishReason != "null" {
				// Terminal frame repeating full snapshot with finish_reason set.
				st.cumulative = true
				isCumulative = true
				delta = ""
				st.prev = curr
			} else {
				delta = curr
				st.prev = curr
			}
		}

		if delta != "" {
			switch entry.channel {
			case channelContent:
				info.content += delta
			case channelReasoning:
				info.reasoning += delta
			}
		}
		if info.split != nil && info.split.dashScopeCand == entry.candidate && info.split.channel == entry.channel {
			info.split.text = delta
			info.split.cumulative = isCumulative
			if isCumulative {
				info.split.cumulativePrefix = prev
			}
		}
	}
	if info.split != nil && info.split.text == "" {
		info.split = nil
	}
}

func (p *StreamPacer) countChannel(ch deltaChannel, text string) float64 {
	if text == "" {
		return 0
	}
	switch ch {
	case channelContent:
		return float64(p.contentCounter.Count(text))
	case channelReasoning:
		return float64(p.reasoningCounter.Count(text))
	case channelToolArgs:
		return float64(p.toolArgsCounter.Count(text))
	default:
		return 0
	}
}

func (p *StreamPacer) countDelta(info extractedDelta) float64 {
	var tokens int
	if info.content != "" {
		tokens += p.contentCounter.Count(info.content)
	}
	if info.reasoning != "" {
		tokens += p.reasoningCounter.Count(info.reasoning)
	}
	if info.toolArgs != "" {
		tokens += p.toolArgsCounter.Count(info.toolArgs)
	}
	return float64(tokens)
}

func (p *StreamPacer) appendFrame(raw []byte, cost float64, terminal bool) {
	if len(raw) == 0 {
		return
	}
	p.queue = append(p.queue, queuedFrame{
		raw:      raw,
		cost:     cost,
		terminal: terminal,
	})
	p.queuedBytes += len(raw)
}

// Drain emits all queued frames permitted by the monotonic clock allowance at
// time now. Returns the concatenated SSE bytes to write downstream and whether
// the stream has completely finished (endStream == true only after every
// preceding frame and any terminal event have been emitted).
func (p *StreamPacer) Drain(now time.Time) ([]byte, bool) {
	if p.cancelled || p.finished {
		return nil, false
	}
	p.refill(now)

	var batch []byte
	for p.head < len(p.queue) {
		f := p.queue[p.head]
		if f.cost > 0 {
			threshold := f.cost
			if threshold > p.cfg.BurstTokens {
				// Prevent deadlock on an atomic non-splittable event larger than burst.
				threshold = p.cfg.BurstTokens
			}
			if p.allowance+1e-9 < threshold {
				break
			}
			p.allowance -= f.cost
		}
		batch = append(batch, f.raw...)
		p.queuedBytes -= len(f.raw)
		p.queue[p.head] = queuedFrame{}
		p.head++
	}
	p.compactQueue()

	if p.head == len(p.queue) && p.upstreamEnded {
		p.finished = true
		return batch, true
	}
	return batch, false
}

func (p *StreamPacer) refill(now time.Time) {
	if !p.clockStarted {
		p.lastRefill = now
		p.clockStarted = true
		return
	}
	elapsed := now.Sub(p.lastRefill).Seconds()
	if elapsed <= 0 {
		return
	}
	p.lastRefill = now
	p.allowance += elapsed * p.cfg.RateTokensPerSec
	if p.allowance > p.cfg.BurstTokens {
		p.allowance = p.cfg.BurstTokens
	}
}

func (p *StreamPacer) compactQueue() {
	if p.head == 0 {
		return
	}
	if p.head >= len(p.queue) {
		p.queue = p.queue[:0]
		p.head = 0
		return
	}
	if p.head >= 64 && p.head*2 >= len(p.queue) {
		remaining := copy(p.queue, p.queue[p.head:])
		clear(p.queue[remaining:])
		p.queue = p.queue[:remaining]
		p.head = 0
	}
}

// HasPending reports whether there are queued frames or unfinished upstream end.
func (p *StreamPacer) HasPending() bool {
	if p.cancelled || p.finished {
		return false
	}
	return p.head < len(p.queue) || p.framer.BufferedBytes() > 0
}

// CanDrainAll reports whether all currently queued frames can be emitted
// immediately at timestamp now without exceeding the current allowance.
func (p *StreamPacer) CanDrainAll(now time.Time) bool {
	if p.cancelled || p.finished {
		return true
	}
	avail := p.allowance
	if p.clockStarted {
		if elapsed := now.Sub(p.lastRefill).Seconds(); elapsed > 0 {
			avail += elapsed * p.cfg.RateTokensPerSec
			if avail > p.cfg.BurstTokens {
				avail = p.cfg.BurstTokens
			}
		}
	}
	for i := p.head; i < len(p.queue); i++ {
		cost := p.queue[i].cost
		if cost <= 0 {
			continue
		}
		threshold := cost
		if threshold > p.cfg.BurstTokens {
			threshold = p.cfg.BurstTokens
		}
		if avail+1e-9 < threshold {
			return false
		}
		avail -= cost
	}
	return true
}

// QueuedBytes returns the current buffered byte count (queued frames + partial SSE frame).
func (p *StreamPacer) QueuedBytes() int {
	return p.queuedBytes + p.framer.BufferedBytes()
}

// QueuedFrameBytes returns the byte count of complete SSE frames currently queued.
func (p *StreamPacer) QueuedFrameBytes() int {
	return p.queuedBytes
}

// HasQueuedFrames reports whether at least one complete SSE frame is queued.
func (p *StreamPacer) HasQueuedFrames() bool {
	return !p.cancelled && !p.finished && p.head < len(p.queue)
}

// Backpressured reports whether complete queued frames have reached MaxBufferBytes.
// Incomplete partial events still awaiting their SSE terminator never trigger
// backpressure because ticks have no complete frame to emit and would deadlock.
func (p *StreamPacer) Backpressured() bool {
	return p.head < len(p.queue) && p.queuedBytes >= p.cfg.MaxBufferBytes
}

// BelowLowWater reports whether complete queued frames have drained below half
// of MaxBufferBytes (or the complete-frame queue is empty).
func (p *StreamPacer) BelowLowWater() bool {
	return p.head >= len(p.queue) || p.queuedBytes <= p.cfg.MaxBufferBytes/2
}

// Cancel immediately releases all queued buffers and marks the stream cancelled.
func (p *StreamPacer) Cancel() {
	p.cancelled = true
	p.queue = nil
	p.head = 0
	p.queuedBytes = 0
	p.dashScopeStates = nil
	p.framer.Reset()
}

// Cancelled reports whether Cancel was called.
func (p *StreamPacer) Cancelled() bool {
	return p.cancelled
}

// Finished reports whether the stream emitted its final endStream batch.
func (p *StreamPacer) Finished() bool {
	return p.finished
}

// TotalTokens returns the cumulative tokens counted across content, reasoning,
// and tool arguments so far.
func (p *StreamPacer) TotalTokens() int {
	return p.contentCounter.Total() + p.reasoningCounter.Total() + p.toolArgsCounter.Total()
}
