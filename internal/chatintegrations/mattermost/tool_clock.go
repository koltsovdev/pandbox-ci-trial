package mattermost

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

const (
	firstToolTick     = time.Second
	toolTickInterval  = 5 * time.Second
	toolUpdateTimeout = 2 * time.Second
)

// A binding is made by a confirmed start, never by a snapshot. The renderer
// owns its lifetime. The clock goroutine shares only the mark, eligibility
// and per-card write order with the renderer.
type toolClock struct {
	started time.Time
	seq     uint64
	stopRun context.CancelFunc
	ticking atomic.Bool
	mark    atomic.Pointer[string]
	order   sync.Mutex
	shown   string // guarded by order
	warning providerWarning
}

func newToolClock(event conversation.Event, mark string) *toolClock {
	clock := &toolClock{seq: event.Seq, started: event.ToolStartedAt()}
	clock.mark.Store(&mark)
	return clock
}

func (c *toolClock) footer(now time.Time) string {
	if mark := c.mark.Load(); mark != nil && *mark != "" {
		return *mark
	}
	if c.started.IsZero() {
		return "in progress"
	}
	seconds := max(0, int64(now.Sub(c.started)/time.Second))
	if seconds >= 3600 {
		return fmt.Sprintf("in progress · %d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	}
	return fmt.Sprintf("in progress · %d:%02d", seconds/60, seconds%60)
}

func (c *toolClock) stop() {
	c.ticking.Store(false)
	if c.stopRun != nil {
		c.stopRun()
		c.stopRun = nil
	}
}

func (s *eventSender) startToolClock(tool *toolCardPost, current conversation.Conversation, key toolCardKey) {
	if s.toolClockCtx == nil || key.Generation <= 0 || !toolStillRunning(current, key, tool.clock.seq) {
		return
	}
	clock := tool.clock
	ctx, cancel := context.WithCancel(s.toolClockCtx)
	clock.stopRun = cancel
	clock.shown = tool.post.Props["attachments"].([]outputCard)[0].Footer
	clock.ticking.Store(true)
	s.toolClocks.Go(func() {
		runToolTicks(ctx, func() { s.paintToolClock(tool, time.Now()) })
	})
}

func runToolTicks(ctx context.Context, tick func()) {
	for delay := firstToolTick; wait(ctx, delay); delay = toolTickInterval {
		tick()
	}
}

func (s *eventSender) observeToolClocks(current conversation.Conversation) {
	for key, tool := range s.toolPosts {
		if tool.clock.ticking.Load() && !toolStillRunning(current, key, tool.clock.seq) {
			tool.clock.stop()
		}
	}
}

func toolStillRunning(current conversation.Conversation, key toolCardKey, startedSeq uint64) bool {
	if current.Status != conversation.StatusActive || current.StopStatus != "" {
		return false
	}
	if current.EventSeq < startedSeq {
		return true // this snapshot predates the confirmed start event
	}
	agent := current.View(key.Role)
	if agent.Generation != key.Generation || (key.ExecutionID != "" && agent.ExecutionID != key.ExecutionID) {
		return false
	}
	return agent.ToolsOverflow || slices.ContainsFunc(agent.ActiveTools, func(active conversation.ActiveTool) bool {
		return active.ID == key.ID && active.TurnID == key.Turn.ID
	})
}

func (s *eventSender) paintToolClock(tool *toolCardPost, now time.Time) {
	clock := tool.clock
	if s.pacer == nil || s.checkLink == nil || s.busy.Load() || s.recovery.deliveryBlocked() || !clock.ticking.Load() || !clock.order.TryLock() {
		return
	}
	defer clock.order.Unlock()
	p := s.toolPostAppearance(tool.post, "", clock.footer(now))
	footer := p.Props["attachments"].([]outputCard)[0].Footer
	if footer == clock.shown {
		return
	}
	// Stopping the clock cancels its next tick, but lets an in-flight edit
	// finish. Mattermost has no versioned PATCH, so a timed-out edit can
	// still land after the terminal write despite local ordering.
	ctx, cancel := context.WithTimeout(s.toolClockCtx, toolUpdateTimeout)
	defer cancel()
	var attempted bool
	err := s.pacer.Attempt(ctx, s.checkLink, func(ctx context.Context) error {
		if !clock.ticking.Load() || s.busy.Load() || s.recovery.deliveryBlocked() {
			return nil
		}
		attempted = true
		return s.worker.client.editPost(ctx, p.ID, p.Message, p.Props)
	})
	if err == nil && attempted {
		clock.shown = footer
		clock.warning = providerWarning{}
	} else if err != nil && s.toolClockCtx.Err() == nil {
		clock.warning.log(s.worker.service.deps.Logger, "could not update Mattermost tool clock", s.channelID, "edit_tool_clock", err)
	}
}
