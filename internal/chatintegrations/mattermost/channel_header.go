package mattermost

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

const (
	channelHeaderInterval     = 2 * time.Second
	channelHeaderTimeout      = 2 * time.Second
	channelHeaderClearTimeout = 5 * time.Second
	channelHeaderMaxRunes     = 1024
)

var errHeaderClearTimeout = errors.New("channel header clear timed out")

var errHeaderRecapChanged = errors.New("session recap changed while publishing header")
var errHeaderRecapUnconfirmed = fmt.Errorf("header acknowledgement lost: %w", errHeaderRecapChanged)

func prependChannelRecap(header, summary string) string {
	return chatintegrations.PrependChatSummary(header, summary, channelHeaderMaxRunes)
}

func formatChannelHeader(snapshot conversation.Snapshot, sandboxName string, mode credentials.ChannelHeaderMode) string {
	return chatintegrations.FormatChatHeader(snapshot, sandboxName, mode)
}

type channelHeader struct {
	generation uint64
	text       string
}

type writtenChannelHeader struct {
	link       Link
	generation string
	text       string
}

// The caller holds room.mu and has joined the presence writer. Keep the link
// until the clear attempt so its generation can still fence the write.
func (w *worker) clearClosedChannelHeader(ctx context.Context, r *room, link Link, generation string) {
	written := r.writtenHeader.Load()
	policy := w.channelHeader.current(w.ctx, w.config.ChannelHeaderMode)
	if written == nil || written.link != link || written.generation != generation || policy.mode == credentials.ChannelHeaderOff || ctx.Err() != nil {
		return
	}
	request, cancel := context.WithTimeoutCause(policy.ctx, channelHeaderClearTimeout, errHeaderClearTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	authority := outputAuthority{worker: w, checkpoints: roomCheckpoints{store: w.service.deps.Links, link: link},
		generation: generation, owner: w.boundUser()}
	err := w.outputPacer.Attempt(request, authority.checkOnce, func(ctx context.Context) error {
		current, err := w.client.channel(ctx, link.ChannelID)
		if err != nil || current.Header != written.text {
			return err
		}
		if err := authority.checkIdentity(ctx); err != nil {
			return err
		}
		return w.client.patchChannelHeader(ctx, link.ChannelID, "")
	})
	if errors.Is(context.Cause(request), errHeaderClearTimeout) {
		w.service.deps.Logger.Warn("Mattermost channel header could not be cleared", "channel_id", link.ChannelID, "error", errHeaderClearTimeout)
		return
	}
	if err != nil && request.Err() == nil && !errors.Is(err, delivery.ErrLinkChanged) && !errors.Is(err, ErrNoLink) &&
		!errors.Is(err, errRoomAccessDenied) {
		w.service.deps.Logger.Warn("Mattermost channel header could not be cleared", "channel_id", link.ChannelID, "error", err)
	}
}

// channelHeaderWriter is used by one sender per channel. A canceled mode
// context fences queued writes when the operator changes the setting.
type channelHeaderWriter struct {
	client      client
	channelID   string
	patch       func(context.Context, string) error
	generation  uint64
	lastWritten string
	confirmed   bool
	next        time.Time
	checkRemote bool
	failures    int
	forbidden   bool
}

func (w *channelHeaderWriter) send(ctx context.Context, now time.Time, header channelHeader) error {
	if w.generation != header.generation {
		w.generation, w.lastWritten, w.checkRemote, w.confirmed = header.generation, "", true, false
		w.failures, w.forbidden = 0, false
	}
	if ctx.Err() != nil || header.text == "" || header.text == w.lastWritten || now.Before(w.next) || w.forbidden {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, channelHeaderTimeout)
	defer cancel()
	w.next = now.Add(channelHeaderInterval)
	if w.checkRemote {
		current, err := w.client.channel(ctx, w.channelID)
		if err != nil {
			return w.failed(now, err)
		}
		// A restored writer needs an acknowledged write before Close
		// can clear the header, even if a previous attempt took effect.
		if w.confirmed && current.Header == header.text {
			w.lastWritten, w.checkRemote, w.failures = header.text, false, 0
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.patch(ctx, header.text); err != nil {
		if errors.Is(err, errHeaderRecapChanged) {
			if errors.Is(err, errHeaderRecapUnconfirmed) {
				w.lastWritten, w.checkRemote = "", true
			}
			return err
		}
		w.checkRemote = postMayHaveSucceeded(err)
		if w.checkRemote {
			w.lastWritten = ""
		}
		return w.failed(now, err)
	}
	w.lastWritten, w.checkRemote, w.failures = header.text, false, 0
	w.confirmed = true
	return nil
}

func (w *channelHeaderWriter) failed(now time.Time, err error) error {
	var status statusError
	if errors.As(err, &status) && (status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound) {
		w.forbidden = true
	}
	w.failures++
	delay := channelHeaderInterval << min(w.failures-1, 4)
	var rate rateLimitError
	if errors.As(err, &rate) {
		delay = max(delay, rate.wait)
	}
	w.next = now.Add(delay)
	return err
}
