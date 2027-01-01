package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

// ConversationService is the V1 conversation engine behind /v1/conversations.
type ConversationService interface {
	controlledConversationService
	SessionConversations(ctx context.Context, ownerID, sessionID string) ([]conversation.HistoryConversation, error)
	History(ctx context.Context, ownerID, id string, query conversation.HistoryQuery) (conversation.HistoryPage, error)
	HistoryFile(ctx context.Context, ownerID, id string, seq uint64) (string, []byte, error)
	MarkRead(ctx context.Context, ownerID, id string, through uint64) error
	Create(context.Context, conversation.CreateRequest) (conversation.Conversation, error)
	Get(context.Context, string, string) (conversation.Conversation, error)
	SendMessage(context.Context, conversation.SendRequest) (conversation.Message, error)
	Message(ctx context.Context, ownerID, conversationID, messageID string) (conversation.Message, error)
	EditMessage(context.Context, conversation.EditRequest) (conversation.Message, error)
	CancelMessage(ctx context.Context, ownerID, conversationID, messageID string) (conversation.Message, error)
	RequestOperation(context.Context, conversation.OperationRequestInput) (conversation.Operation, error)
	ChangeParticipantSelection(context.Context, conversation.SelectionChangeRequest) (conversation.SelectionChangeResult, error)
	ChangeMessenger(context.Context, string, string, session.MessengerMode, session.MessengerMode) (conversation.MessengerChangeResult, error)
	Stop(context.Context, string, string) (conversation.Conversation, error)
	Events(context.Context, string, string, uint64, int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error)
	ReleaseWaiter(string, <-chan struct{})
	RecentConfigurations(ctx context.Context, ownerID string) ([]conversation.RecentConfiguration, error)
}

// conversationEventBatch bounds the events one read of the stream takes.
const conversationEventBatch = 200

// events serves the conversation's events as SSE. The id of every frame is
// the event sequence, so a client resumes with Last-Event-ID. Events the
// store no longer keeps (retention) are marked with a gap frame, each
// backlog is followed by a caught_up frame, and the stream ends with an
// "end" frame once the conversation is terminal and all events were sent.
//
// A mobile device gets signals only: it reads the conversation's content
// elsewhere. Its conversation frame is one per batch of stored events,
// with the batch's last seq and nothing of the events; caught_up and end
// carry the published seq read from the conversation, never the client's
// cursor or the state seq. gap and error frames are the same as for
// everyone.
func (api conversationAPI) events(w http.ResponseWriter, r *http.Request, ownerID string) {
	id := r.PathValue("id")
	principal, call := mobileCaller(r)
	mobile := call == mobileCallVerified
	cursor := uint64(0)
	raw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("after"))
	}
	if raw != "" {
		// A device's cursor is a stored sequence, which the store keeps as a
		// signed 64-bit integer.
		bits := 64
		if mobile {
			bits = 63
		}
		parsed, err := strconv.ParseUint(raw, 10, bits)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_cursor", "Event cursor must be an unsigned integer")
			return
		}
		cursor = parsed
	}
	keepaliveEvery, revalidateEvery := api.keepalive, api.revalidate
	if keepaliveEvery <= 0 {
		keepaliveEvery = eventKeepalive
	}
	if revalidateEvery <= 0 {
		revalidateEvery = eventRevalidation
	}
	ctx, release := api.sessions.auth.openEventStream(w, r, principal, api.streams)
	if release == nil {
		return
	}
	defer release()
	events, wake, p, err := api.service.Events(ctx, ownerID, id, cursor, conversationEventBatch)
	if err != nil {
		writeConversationError(w, r, "read conversation events", err)
		return
	}
	write := eventWriter(ctx, w, mobile)
	if err := write(": conversation events\n\n"); err != nil {
		api.service.ReleaseWaiter(id, wake)
		return
	}
	keepalive := time.NewTicker(keepaliveEvery)
	defer keepalive.Stop()
	// The inline recheck is the browser's and service token's; a device is
	// rechecked by revalidateMobileStream, whose end the context carries.
	var revalidateDue <-chan time.Time
	if !mobile {
		revalidate := time.NewTicker(revalidateEvery)
		defer revalidate.Stop()
		revalidateDue = revalidate.C
	}
	caughtUp := false
	// sent is the last seq a frame named (a device's signal, caught_up or a
	// gap): within this stream a device is never told a lower seq afterwards.
	sent := uint64(0)
	// For a device the recheck runs in revalidateMobileStream; the inline
	// checks below only see whether it ended the stream.
	authorized := func() bool {
		if mobile {
			return ctx.Err() == nil
		}
		return api.sessions.auth.streamAuthorized(r)
	}
	for ; ; events, wake, p, err = api.service.Events(ctx, ownerID, id, cursor, conversationEventBatch) {
		if err != nil {
			if ctx.Err() == nil {
				data, _ := json.Marshal(map[string]any{"code": "source_unavailable", "retryable": true})
				_ = write(fmt.Sprintf("event: error\ndata: %s\n\n", data))
			}
			return
		}
		// Events are dense: a seq the store does not return expired.
		skip := func(through uint64) error {
			data, _ := json.Marshal(map[string]any{"from_seq": cursor + 1, "through_seq": through, "reason": "retention_expired"})
			if err := write(fmt.Sprintf("id: %d\nevent: gap\ndata: %s\n\n", through, data)); err != nil {
				return err
			}
			cursor, sent = through, through
			return nil
		}
		for _, event := range events {
			// A long backlog is revalidated between frames, like a quiet stream.
			if !stillAuthorized(revalidateDue, authorized) {
				api.service.ReleaseWaiter(id, wake)
				return
			}
			if event.Seq > cursor+1 {
				if err := skip(event.Seq - 1); err != nil {
					api.service.ReleaseWaiter(id, wake)
					return
				}
			}
			if mobile {
				cursor = event.Seq
				continue
			}
			data, err := json.Marshal(event.Wire())
			if err != nil {
				api.service.ReleaseWaiter(id, wake)
				return
			}
			if err := write(fmt.Sprintf("id: %d\nevent: conversation\ndata: %s\n\n", event.Seq, data)); err != nil {
				api.service.ReleaseWaiter(id, wake)
				return
			}
			cursor = event.Seq
		}
		if mobile && len(events) > 0 {
			// One signal for the batch: the last stored seq it read.
			if err := write(fmt.Sprintf("id: %d\nevent: conversation\ndata: {\"seq\":%d}\n\n", cursor, cursor)); err != nil {
				api.service.ReleaseWaiter(id, wake)
				return
			}
			sent = cursor
		}
		if len(events) > 0 {
			continue
		}
		// The conversation was read before its events: an event it counts as
		// served that the store did not return has expired.
		served := p.Snapshot().EventSeq
		if mobile && cursor > served && cursor > sent {
			// A device's cursor past what is published proves nothing:
			// signals go on from the published edge, read again at once, as
			// an event published while the conversation was read woke no one
			// yet.
			cursor = max(served, sent)
			api.service.ReleaseWaiter(id, wake)
			continue
		}
		if cursor < served {
			if err := skip(served); err != nil {
				api.service.ReleaseWaiter(id, wake)
				return
			}
		}
		// A device is told the published seq, or the last it was told.
		signal := func() []byte {
			data, _ := json.Marshal(map[string]uint64{"seq": max(served, sent)})
			return data
		}
		if !caughtUp {
			caughtUp = true
			var data []byte
			if mobile {
				data = signal()
			} else {
				data, _ = json.Marshal(p.CaughtUp(cursor))
			}
			if err := write(fmt.Sprintf("event: caught_up\ndata: %s\n\n", data)); err != nil {
				api.service.ReleaseWaiter(id, wake)
				return
			}
			if mobile {
				// caught_up named this seq too: a later read whose
				// conversation lags behind it must not lower the cursor.
				sent = max(served, sent)
			}
		}
		if p.Status.Terminal() && cursor >= p.EventSeq {
			api.service.ReleaseWaiter(id, wake)
			var data []byte
			if mobile {
				data = signal()
			} else {
				data, _ = json.Marshal(map[string]any{"conversation": p.Snapshot()})
			}
			_ = write(fmt.Sprintf("event: end\ndata: %s\n\n", data))
			return
		}
	wait:
		for {
			select {
			case <-ctx.Done():
				api.service.ReleaseWaiter(id, wake)
				return
			case <-wake:
				break wait
			case <-keepalive.C:
				if err := write(": keepalive\n\n"); err != nil {
					api.service.ReleaseWaiter(id, wake)
					return
				}
			case <-revalidateDue:
				if !authorized() {
					api.service.ReleaseWaiter(id, wake)
					return
				}
			}
		}
	}
}

// stillAuthorized rechecks the credentials when the revalidation period is due.
func stillAuthorized(due <-chan time.Time, authorized func() bool) bool {
	select {
	case <-due:
		return authorized()
	default:
		return true
	}
}

const (
	eventKeepalive    = 15 * time.Second
	eventRevalidation = 10 * time.Second
)

func (api authAPI) openEventStream(w http.ResponseWriter, r *http.Request, principal auth.Principal, slots *deviceSlots) (context.Context, func()) {
	// ctx is the stream's own context. For a mobile device it is also ended
	// by a recheck that runs apart from reads and writes, so a revoked device
	// loses the stream within one period plus the recheck budget, and at most
	// one write budget more for a write already in progress
	// (mobileRevocationBound). A device's periods are fixed.
	ctx := r.Context()
	if principal.Device == nil {
		return ctx, func() {}
	}

	if slots == nil {
		slots = mobileStreamSlots
	}
	release, ok := slots.acquire(principal.Device.ID)
	if !ok {
		w.Header().Set("Retry-After", "5")
		writeAPIError(w, http.StatusTooManyRequests, "too_many_streams", "This device has too many open event streams")
		return nil, nil
	}

	ctx, cancel := context.WithCancel(ctx)
	go api.revalidateMobileStream(ctx, cancel, principal, mobileRevalidateEvery)
	return ctx, func() { cancel(); release() }
}

func eventWriter(ctx context.Context, w http.ResponseWriter, mobile bool) func(string) error {
	writeBudget := 5 * time.Second
	if mobile {
		writeBudget = mobileWriteBudget
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	if mobile {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	return func(frame string) error {
		// Nothing is written once the stream's context ended, and no write
		// outlives the context's deadline (for a device, its token expiry).
		if err := ctx.Err(); err != nil {
			return err
		}
		// Behind the proxy the deadline covers one write. Served over HTTP/2
		// directly, a device's write deadline would have to be cleared after
		// each Flush, or an idle stream would break before its keepalive.
		deadline := time.Now().Add(writeBudget)
		if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
			deadline = end
		}
		if err := controller.SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		if _, err := w.Write([]byte(frame)); err != nil {
			return err
		}
		return controller.Flush()
	}
}

// revalidateMobileStream rechecks the streaming device every period, each
// time within its own budget, and ends the stream when the device no longer
// authenticates or the check cannot be made. It reads only: last use is not
// recorded.
func (api authAPI) revalidateMobileStream(ctx context.Context, end context.CancelFunc, principal auth.Principal, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		check, cancel := context.WithTimeout(ctx, mobileRevalidateTimeout)
		err := api.service.RevalidateMobile(check, principal)
		cancel()
		if err != nil {
			end()
			return
		}
	}
}

// streamAuthorized rechecks a browser or service credential from the request.
func (api authAPI) streamAuthorized(r *http.Request) bool {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	authorization := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(authorization, "Bearer ") {
		_, err := api.service.AuthenticateService(ctx, strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer ")), "sessions:read")
		return err == nil
	}
	_, err := api.service.AuthenticatePrincipal(ctx, r)
	return err == nil
}
