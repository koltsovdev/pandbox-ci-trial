package execution

import (
	"errors"
	"sync"
	"time"
)

// attachmentQueueBytes bounds the estimated bytes queued for one reader.
const attachmentQueueBytes = 512 << 10

// Only attachments buffer in-flight frames. Replay always comes from the
// runtime journal; a slow attachment is dropped independently of the producer.
type executionFanout struct {
	mu          sync.Mutex
	ready       chan struct{}
	once        sync.Once
	incarnation string
	seen        time.Time
	failure     error
	readers     map[*executionReader]struct{}
}
type executionReader struct {
	frames   chan StreamFrame
	done     chan struct{}
	bytes    int
	err      error
	terminal bool
}

func newExecutionFanout() *executionFanout {
	return &executionFanout{ready: make(chan struct{}), readers: map[*executionReader]struct{}{}}
}
func (h *executionFanout) observe(frame StreamFrame, incarnation string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.incarnation = incarnation
	h.seen = time.Now()
	h.failure = nil
	h.once.Do(func() { close(h.ready) })
	for r := range h.readers {
		size := frameSize(frame)
		if r.bytes+size > attachmentQueueBytes {
			h.drop(r, errors.New("execution reader is too slow"))
			continue
		}
		select {
		case r.frames <- frame:
			r.bytes += size
			if frame.Kind == "terminal" {
				r.terminal = true
			}
		default:
			h.drop(r, errors.New("execution reader is too slow"))
		}
	}
}
func frameSize(f StreamFrame) int {
	if f.Output != nil {
		return len(f.Output.Data) + 256
	}
	return 1024
}
func (h *executionFanout) drop(r *executionReader, err error) {
	delete(h.readers, r)
	r.err = err
	close(r.done)
}
func (h *executionFanout) disconnect(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen = time.Time{}
	h.failure = err
	for r := range h.readers {
		if r.terminal {
			continue
		}
		h.drop(r, err)
	}
	h.once.Do(func() { close(h.ready) })
}
func (s *Service) fanout(id string) *executionFanout {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.active[id]; a != nil {
		return a.fanout
	}
	return nil
}
func (s *Service) monitorCurrent(id, incarnation string) bool {
	h := s.fanout(id)
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.incarnation == incarnation && !h.seen.IsZero() && time.Since(h.seen) < streamLivenessInterval
}
