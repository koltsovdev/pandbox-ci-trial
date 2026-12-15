package mattermost

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

// ccSession is the Mattermost fork's sidebar indicator. Stock Mattermost
// receives the independent bot typing requests.
type ccSession struct {
	ccSessionStatus
	ActiveAt int64 `json:"active_at,omitempty"`
}

const (
	ccSessionRetryInterval   = 10 * time.Second
	ccSessionWarningInterval = 5 * time.Minute
)

type ccSessionStatus struct {
	Active  bool   `json:"active"`
	Bot     string `json:"bot,omitempty"`
	Since   int64  `json:"since,omitempty"`
	Working bool   `json:"working,omitempty"`
}

type ccSessionSupport uint8

const (
	ccSessionUnchecked ccSessionSupport = iota
	ccSessionUnavailable
	ccSessionAvailable
)

type ccSessionWarnings struct {
	generation string
	next       time.Time
}

// The caller holds room.mu and has joined any previous observer before
// sharing the room's warning deadline with a new writer or a final clear.
func (r *room) ccWarningsFor(generation string) *ccSessionWarnings {
	if r.ccWarnings == nil || r.ccWarnings.generation != generation {
		r.ccWarnings = &ccSessionWarnings{generation: generation}
	}
	return r.ccWarnings
}

// The fork always emits cc_session, including a literal null for a channel
// with no saved indicator. Stock omits the key and rejects a cc_session-only
// patch, so detect the extension with a read before sending any writes.
func (p *roomPresence) discoverCcSession(ctx context.Context) {
	if p.ccSupport != ccSessionUnchecked {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, roomPresenceTimeout)
	defer cancel()
	if p.checkLink(ctx) != nil {
		return
	}
	channel, err := p.client.channel(ctx, p.channelID)
	if err != nil || channel.ID != p.channelID {
		return // retry on a fresh observation; typing runs independently
	}
	p.ccSupport = ccSessionUnavailable
	if channel.CcSession != nil {
		p.ccSupport = ccSessionAvailable
	}
}

func visibleCcSession(snapshot conversation.Snapshot) ccSessionStatus {
	// Use the established Mattermost wire identity for both Solo and Pair.
	// The value stays the same as activity moves between participants.
	state := ccSessionStatus{Active: true, Bot: "codex-v2"}
	if !snapshot.CreatedAt.IsZero() {
		state.Since = snapshot.CreatedAt.UnixMilli()
	}
	for _, participant := range snapshot.Participants {
		if participant.Role.Valid() {
			state.Working = state.Working || conversation.ParticipantWorking(participant)
		}
	}
	return state
}

func (p *roomPresence) sendCcSessions(ctx context.Context, updates <-chan observedRoom) {
	var written ccSessionStatus
	var seen bool
	var next time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case observation := <-updates:
			now := time.Now()
			if p.recovery.deliveryBlocked() || now.Before(next) || !now.Before(observation.at.Add(roomPresenceTTL)) {
				continue
			}
			p.discoverCcSession(ctx)
			switch p.ccSupport {
			case ccSessionUnavailable:
				return
			case ccSessionUnchecked:
				next = time.Now().Add(ccSessionRetryInterval)
				continue
			}
			state := visibleCcSession(observation.snapshot)
			if seen && written == state {
				continue
			}
			err := p.patchCcSession(ctx, ccSession{ccSessionStatus: state, ActiveAt: now.UnixMilli()})
			if errors.Is(err, errDecorationPaused) {
				continue
			}
			if err == nil {
				written, seen = state, true
				p.resetCcWarning()
				continue
			}
			if ccSessionRejected(err) {
				p.ccSupport = ccSessionUnavailable
				return
			}
			if ccSessionAuthorityLost(err) {
				return
			}
			// A failed acknowledgement can leave the server on a different
			// state. Reassert the latest snapshot even if it matches the old ACK.
			if postMayHaveSucceeded(err) {
				seen = false
			}
			p.warnCcSession(ctx, "Mattermost channel indicator could not be written", err)
			delay := ccSessionRetryInterval
			var rate rateLimitError
			if errors.As(err, &rate) {
				delay = max(delay, rate.wait)
			}
			next = time.Now().Add(delay)
		}
	}
}

func (p *roomPresence) clearCcSession(ctx context.Context) {
	// The presence writer has been joined by both callers.
	if p.ccCleared || ctx.Err() != nil {
		return
	}
	p.discoverCcSession(ctx)
	if p.ccSupport != ccSessionAvailable {
		return
	}
	if err := p.patchCcSession(ctx, ccSession{}); err != nil {
		if ccSessionRejected(err) {
			p.ccSupport = ccSessionUnavailable
		} else {
			p.warnCcSession(ctx, "Mattermost channel indicator could not be cleared", err)
		}
		return
	}
	p.ccCleared = true
	p.resetCcWarning()
}

func ccSessionAuthorityLost(err error) bool {
	return errors.Is(err, delivery.ErrLinkChanged) || errors.Is(err, ErrNoLink) || errors.Is(err, errRoomAccessDenied)
}

func (p *roomPresence) warnCcSession(ctx context.Context, message string, err error) {
	if ctx.Err() != nil || ccSessionAuthorityLost(err) {
		return
	}
	if p.ccWarnings == nil {
		p.ccWarnings = &ccSessionWarnings{}
	}
	now := time.Now()
	if now.Before(p.ccWarnings.next) {
		return
	}
	p.ccWarnings.next = now.Add(ccSessionWarningInterval)
	p.logger.Warn(message, "channel_id", p.channelID, "error", err)
}

func (p *roomPresence) resetCcWarning() {
	if p.ccWarnings != nil {
		p.ccWarnings.next = time.Time{}
	}
}

func ccSessionRejected(err error) bool {
	return errors.Is(err, statusError(http.StatusBadRequest)) || errors.Is(err, statusError(http.StatusNotImplemented))
}

func (p *roomPresence) patchCcSession(ctx context.Context, state ccSession) error {
	ctx, cancel := context.WithTimeout(ctx, roomPresenceTimeout)
	defer cancel()
	send := func(ctx context.Context) error {
		// Check again after waiting for a write turn. A replaced observer
		// cannot put its indicator back or clear the new room's identity.
		if err := p.checkLink(ctx); err != nil {
			return err
		}
		return p.client.patchChannelCcSession(ctx, p.channelID, state)
	}
	if state.Active {
		return p.writeDecoration(ctx, send)
	}
	return p.pacer.Attempt(ctx, p.checkLink, send)
}
