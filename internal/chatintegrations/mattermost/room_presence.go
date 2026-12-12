package mattermost

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

const (
	roomPresenceInterval        = 2 * time.Second
	roomPresenceTimeout         = 2 * time.Second
	roomPresenceMinReadInterval = 250 * time.Millisecond
	roomPresenceTTL             = 15 * time.Second
)

type channelHeaderPolicy struct {
	mode       credentials.ChannelHeaderMode
	generation uint64
	ctx        context.Context
}

// channelHeaderSetting belongs to one worker. Its mode context fences queued
// requests without stopping the worker or any of its delivery readers.
type channelHeaderSetting struct {
	mu     sync.Mutex
	policy channelHeaderPolicy
	cancel context.CancelFunc
}

func (s *channelHeaderSetting) current(parent context.Context, initial credentials.ChannelHeaderMode) channelHeaderPolicy {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.policy.ctx == nil {
		s.change(parent, initial.Effective())
	}
	return s.policy
}

func (s *channelHeaderSetting) update(parent context.Context, initial, next credentials.ChannelHeaderMode) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.policy.ctx == nil {
		s.change(parent, initial.Effective())
	}
	if next = next.Effective(); next == s.policy.mode {
		return false
	}
	s.change(parent, next)
	return true
}

func (s *channelHeaderSetting) change(parent context.Context, mode credentials.ChannelHeaderMode) {
	if s.cancel != nil {
		s.cancel()
	}
	ctx, cancel := context.WithCancel(parent)
	s.policy = channelHeaderPolicy{mode: mode, generation: s.policy.generation + 1, ctx: ctx}
	s.cancel = cancel
}

type headerPublication struct {
	ctx       context.Context
	header    channelHeader
	at        time.Time
	sessionID string
	summary   string
}

func (p headerPublication) current(now time.Time) bool {
	return p.ctx != nil && p.ctx.Err() == nil && now.Before(p.at.Add(roomPresenceTTL))
}

type headerSandbox struct {
	name, taskDescription, recap string
}

type observedRoom struct {
	snapshot conversation.Snapshot
	at       time.Time
}

// roomPresence observes current state even while post delivery is outstanding.
type roomPresence struct {
	observe              func(context.Context) (conversation.Snapshot, error)
	watchEvents          func(context.Context) (<-chan struct{}, error)
	releaseWaiter        func(<-chan struct{})
	readHeaderSandbox    func(context.Context, string) (headerSandbox, error)
	beginSummaryDispatch func(context.Context, string, string) (context.Context, func(), error)
	headerMode           func() channelHeaderPolicy
	headerWritten        func(string)
	wake                 chan struct{}
	client               client
	pacer                *delivery.Pacer
	checkLink            func(context.Context) error
	logger               *slog.Logger
	channelID            string
	botID                string
	recovery             *outputRecovery
	// The indicator writer owns capability discovery. Clearing can use
	// its result after the writer has stopped.
	ccSupport  ccSessionSupport
	ccCleared  bool
	ccWarnings *ccSessionWarnings
}

var errDecorationPaused = errors.New("chat output is waiting for delivery")

func (p *roomPresence) writeDecoration(ctx context.Context, send func(context.Context) error) error {
	if p.recovery.deliveryBlocked() {
		return errDecorationPaused
	}
	return p.pacer.Attempt(ctx, p.checkLink, func(ctx context.Context) error {
		if p.recovery.deliveryBlocked() {
			return errDecorationPaused
		}
		return send(ctx)
	})
}

func (p *roomPresence) run(parent context.Context, initial conversation.Snapshot) {
	ctx, cancel := context.WithCancel(parent)
	var senders sync.WaitGroup
	typing := make(chan observedRoom, 1)
	headers := make(chan headerPublication, 1)
	ccSessions := make(chan observedRoom, 1)
	var terminal bool
	senders.Go(func() { p.sendTyping(ctx, typing) })
	senders.Go(func() { p.sendHeaders(ctx, headers) })
	senders.Go(func() { p.sendCcSessions(ctx, ccSessions) })
	defer func() {
		cancel()
		senders.Wait()
		if terminal {
			p.clearCcSession(parent)
		}
	}()

	var event <-chan struct{}
	defer func() {
		if event != nil {
			p.releaseWaiter(event)
		}
	}()
	var stateSeq uint64
	policy := p.headerMode()
	lastRead := time.Time{}
	for ctx.Err() == nil {
		if initial.ID != "" && initial.StateSeq >= stateSeq {
			if conversation.Status(initial.Status).Terminal() {
				terminal = true
				return
			}
			stateSeq = initial.StateSeq
			now := time.Now()
			publishPresence(typing, observedRoom{initial, now})
			if initial.Status != "stopping" {
				publishPresence(ccSessions, observedRoom{initial, now})
				if policy.ctx.Err() == nil {
					p.publishHeader(headers, policy, initial, now)
				}
			}
		}
		if !lastRead.IsZero() {
			timer := time.NewTimer(roomPresenceInterval)
			select {
			case <-ctx.Done():
			case <-policy.ctx.Done():
			case <-p.wake:
			case <-event:
				p.releaseWaiter(event)
				event = nil
			case <-timer.C:
			}
			timer.Stop()
		}
		if delay := time.Until(lastRead.Add(roomPresenceMinReadInterval)); delay > 0 && !wait(ctx, delay) {
			return
		}
		if ctx.Err() != nil {
			return
		}
		// Renew before reading. A publication during the read then wakes
		// the observer immediately, without a second read for the old wake.
		if event == nil && p.watchEvents != nil {
			watchCtx, cancelWatch := context.WithTimeout(ctx, roomPresenceTimeout)
			event, _ = p.watchEvents(watchCtx)
			cancelWatch()
		}
		policy = p.headerMode()
		lastRead = time.Now()
		readCtx, cancelRead := context.WithTimeout(ctx, roomPresenceTimeout)
		snapshot, err := p.observe(readCtx)
		cancelRead()
		switch {
		case err == nil:
			initial = snapshot
		case errors.Is(err, conversation.ErrNotFound):
			terminal = true
			return
		case errors.Is(err, errRoomAccessDenied), errors.Is(err, delivery.ErrLinkChanged):
			return
		default:
			initial = conversation.Snapshot{}
		}
	}
}

func (p *roomPresence) publishHeader(headers chan headerPublication, policy channelHeaderPolicy, snapshot conversation.Snapshot, now time.Time) {
	var sandbox headerSandbox
	if policy.mode != credentials.ChannelHeaderOff && snapshot.SessionID != "" && p.readHeaderSandbox != nil {
		read, cancel := context.WithTimeout(policy.ctx, roomPresenceTimeout)
		value, err := p.readHeaderSandbox(read, snapshot.SessionID)
		cancel()
		if err != nil {
			return
		}
		sandbox = value
	}
	header := formatChannelHeader(snapshot, sandbox.name, policy.mode)
	publication := headerPublication{ctx: policy.ctx, header: channelHeader{generation: policy.generation, text: header}, at: now}
	if policy.mode == credentials.ChannelHeaderFull && p.readHeaderSandbox != nil && header != "" {
		publication.sessionID, publication.summary = snapshot.SessionID, sandbox.recap
		prefix := sandbox.taskDescription
		if prefix == "" {
			prefix = sandbox.recap
		}
		publication.header.text = prependChannelRecap(header, prefix)
	}
	publishPresence(headers, publication)
}

// Each mailbox has one publisher and one consumer. If sending is slow, keep
// the latest observation instead of queuing presentations of past turns.
func publishPresence[T any](mailbox chan T, value T) {
	select {
	case <-mailbox:
	default:
	}
	mailbox <- value
}

func (p *roomPresence) sendTyping(ctx context.Context, updates <-chan observedRoom) {
	timer := time.NewTimer(0)
	timer.Stop()
	defer timer.Stop()
	var typing roomTyping
	var warning providerWarning
	for ctx.Err() == nil {
		var tick <-chan time.Time
		if !p.recovery.deliveryBlocked() && typing.activeAt(maxTime(time.Now(), typing.next)) {
			timer.Reset(time.Until(typing.next))
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case observation := <-updates:
			typing.observe(observation.snapshot, observation.at)
		case <-tick:
			select {
			case observation := <-updates:
				typing.observe(observation.snapshot, observation.at)
			default:
			}
		}
		timer.Stop()
		if p.recovery.deliveryBlocked() {
			continue
		}
		if err := typing.send(ctx, time.Now(), func(ctx context.Context) error {
			return p.writeDecoration(ctx, func(ctx context.Context) error {
				err := p.client.typing(ctx, p.botID, p.channelID)
				if err == nil {
					warning = providerWarning{}
				}
				return err
			})
		}); err != nil && !errors.Is(err, errDecorationPaused) && ctx.Err() == nil {
			warning.log(p.logger, "Mattermost typing could not be sent", p.channelID, "send_typing", err)
		}
	}
}

func (p *roomPresence) sendHeaders(ctx context.Context, updates <-chan headerPublication) {
	timer := time.NewTimer(0)
	timer.Stop()
	defer timer.Stop()
	var publication headerPublication
	var warning providerWarning
	writer := channelHeaderWriter{client: p.client, channelID: p.channelID, patch: func(ctx context.Context, text string) error {
		return p.writeDecoration(ctx, func(ctx context.Context) error {
			if err := p.patchHeader(ctx, publication, text); err != nil {
				return err
			}
			warning = providerWarning{}
			if p.headerWritten != nil {
				p.headerWritten(text)
			}
			return nil
		})
	}}
	for ctx.Err() == nil {
		var tick <-chan time.Time
		if !p.recovery.deliveryBlocked() && publication.current(maxTime(time.Now(), writer.next)) && publication.header.text != "" &&
			publication.header.text != writer.lastWritten && !writer.forbidden {
			timer.Reset(time.Until(writer.next))
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case publication = <-updates:
		case <-tick:
			select {
			case publication = <-updates:
			default:
			}
		}
		timer.Stop()
		if !publication.current(time.Now()) || p.recovery.deliveryBlocked() {
			continue
		}
		requestCtx, cancel := context.WithCancel(publication.ctx)
		stop := context.AfterFunc(ctx, cancel)
		err := writer.send(requestCtx, time.Now(), publication.header)
		stop()
		cancel()
		if errors.Is(err, errHeaderRecapChanged) {
			publication = headerPublication{}
			select {
			case p.wake <- struct{}{}:
			default:
			}
		} else if err != nil && !errors.Is(err, errDecorationPaused) && ctx.Err() == nil && publication.ctx.Err() == nil {
			warning.log(p.logger, "Mattermost channel header could not be written", p.channelID, "write_header", err)
		}
	}
}

func (p *roomPresence) patchHeader(ctx context.Context, publication headerPublication, text string) error {
	if publication.sessionID == "" {
		return p.client.patchChannelHeader(ctx, p.channelID, text)
	}
	if p.beginSummaryDispatch == nil {
		current, err := p.readHeaderSandbox(ctx, publication.sessionID)
		if err != nil {
			return err
		}
		if current.recap != publication.summary {
			return errHeaderRecapChanged
		}
		return p.client.patchChannelHeader(ctx, p.channelID, text)
	}
	request, end, err := p.beginSummaryDispatch(ctx, publication.sessionID, publication.summary)
	if err != nil {
		return err
	}
	if request == nil {
		return errHeaderRecapChanged
	}
	defer end()
	if err := request.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errHeaderRecapChanged
	}
	err = p.client.patchChannelHeader(request, p.channelID, text)
	if err != nil && request.Err() != nil && ctx.Err() == nil {
		if postMayHaveSucceeded(err) {
			return errHeaderRecapUnconfirmed
		}
		return errHeaderRecapChanged
	}
	return err
}

func maxTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}
