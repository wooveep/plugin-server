package ssepacer

import (
	"sort"
	"time"
)

// DeliverFunc writes a paced SSE batch to a specific HTTP stream context.
// Returning a non-nil error indicates the downstream stream is gone/closed
// and triggers immediate cancellation & cleanup.
type DeliverFunc func(batch []byte, endStream bool) error

type scheduledStream struct {
	id      uint32
	pacer   *StreamPacer
	deliver DeliverFunc
}

// Scheduler drives multiple active StreamPacers from a single shared Wasm
// OnTick callback. Each stream maintains completely independent rate, clock
// allowance, and FIFO queue.
type Scheduler struct {
	streams map[uint32]*scheduledStream
}

// NewScheduler creates an empty shared tick scheduler.
func NewScheduler() *Scheduler {
	return &Scheduler{
		streams: make(map[uint32]*scheduledStream),
	}
}

// Register adds or updates an active paced stream in the scheduler.
func (s *Scheduler) Register(id uint32, pacer *StreamPacer, deliver DeliverFunc) {
	if pacer == nil || deliver == nil || pacer.Cancelled() || pacer.Finished() {
		return
	}
	if s.streams == nil {
		s.streams = make(map[uint32]*scheduledStream)
	}
	s.streams[id] = &scheduledStream{
		id:      id,
		pacer:   pacer,
		deliver: deliver,
	}
}

// Unregister removes a stream from tick wakeups without mutating its pacer.
func (s *Scheduler) Unregister(id uint32) {
	delete(s.streams, id)
}

// Cancel cancels a stream's pacer (releasing queued data) and unregisters it.
func (s *Scheduler) Cancel(id uint32) {
	if entry, ok := s.streams[id]; ok {
		entry.pacer.Cancel()
		delete(s.streams, id)
	}
}

// ActiveCount returns the number of currently registered streams.
func (s *Scheduler) ActiveCount() int {
	return len(s.streams)
}

// Tick drains all registered streams at timestamp now and delivers any ready
// batches. Finished or errored streams are automatically unregistered.
func (s *Scheduler) Tick(now time.Time) {
	if len(s.streams) == 0 {
		return
	}
	ids := make([]uint32, 0, len(s.streams))
	for id := range s.streams {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	for _, id := range ids {
		entry, ok := s.streams[id]
		if !ok {
			continue
		}
		if entry.pacer.Cancelled() || entry.pacer.Finished() {
			delete(s.streams, id)
			continue
		}
		batch, endStream := entry.pacer.Drain(now)
		if len(batch) == 0 && !endStream {
			continue
		}
		if err := entry.deliver(batch, endStream); err != nil {
			entry.pacer.Cancel()
			delete(s.streams, id)
			continue
		}
		if endStream {
			delete(s.streams, id)
		}
	}
}
