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

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

// ConversationService is the V1 conversation engine behind /v1/conversations.
type ConversationService interface {
	controlledConversationService
	SessionConversations(ctx context.Context, ownerID, sessionID string) ([]conversation.HistoryConversation, error)
	History(ctx context.Context, ownerID, id string, query conversation.HistoryQuery) (conversation.HistoryPage, error)
	HistoryFile(ctx context.Context, ownerID, id string, seq uint64) (string, []byte, error)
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
func (api conversationAPI) events(w http.ResponseWriter, r *http.Request, ownerID string) {
	id := r.PathValue("id")
	cursor := uint64(0)
	raw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("after"))
	}
	if raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_cursor", "Event cursor must be an unsigned integer")
			return
		}
		cursor = parsed
	}
	events, wake, p, err := api.service.Events(r.Context(), ownerID, id, cursor, conversationEventBatch)
	if err != nil {
		writeConversationError(w, r, "read conversation events", err)
		return
	}
	keepaliveEvery, revalidateEvery := api.keepalive, api.revalidate
	if keepaliveEvery <= 0 {
		keepaliveEvery = 15 * time.Second
	}
	if revalidateEvery <= 0 {
		revalidateEvery = 10 * time.Second
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	write := func(frame string) error {
		if err := controller.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		if _, err := w.Write([]byte(frame)); err != nil {
			return err
		}
		return controller.Flush()
	}
	if err := write(": conversation events\n\n"); err != nil {
		api.service.ReleaseWaiter(id, wake)
		return
	}
	keepalive := time.NewTicker(keepaliveEvery)
	defer keepalive.Stop()
	revalidate := time.NewTicker(revalidateEvery)
	defer revalidate.Stop()
	caughtUp := false
	for ; ; events, wake, p, err = api.service.Events(r.Context(), ownerID, id, cursor, conversationEventBatch) {
		if err != nil {
			if r.Context().Err() == nil {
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
			cursor = through
			return nil
		}
		for _, event := range events {
			// A long backlog is revalidated between frames, like a quiet stream.
			if !api.stillAuthorized(revalidate.C, r) {
				api.service.ReleaseWaiter(id, wake)
				return
			}
			if event.Seq > cursor+1 {
				if err := skip(event.Seq - 1); err != nil {
					api.service.ReleaseWaiter(id, wake)
					return
				}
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
		if len(events) > 0 {
			continue
		}
		// The conversation was read before its events: an event it counts as
		// served that the store did not return has expired.
		if served := p.Snapshot().EventSeq; cursor < served {
			if err := skip(served); err != nil {
				api.service.ReleaseWaiter(id, wake)
				return
			}
		}
		if !caughtUp {
			caughtUp = true
			data, _ := json.Marshal(p.CaughtUp(cursor))
			if err := write(fmt.Sprintf("event: caught_up\ndata: %s\n\n", data)); err != nil {
				api.service.ReleaseWaiter(id, wake)
				return
			}
		}
		if p.Status.Terminal() && cursor >= p.EventSeq {
			api.service.ReleaseWaiter(id, wake)
			data, _ := json.Marshal(map[string]any{"conversation": p.Snapshot()})
			_ = write(fmt.Sprintf("event: end\ndata: %s\n\n", data))
			return
		}
	wait:
		for {
			select {
			case <-r.Context().Done():
				api.service.ReleaseWaiter(id, wake)
				return
			case <-wake:
				break wait
			case <-keepalive.C:
				if err := write(": keepalive\n\n"); err != nil {
					api.service.ReleaseWaiter(id, wake)
					return
				}
			case <-revalidate.C:
				if !api.authorized(r) {
					api.service.ReleaseWaiter(id, wake)
					return
				}
			}
		}
	}
}

// stillAuthorized rechecks the credentials when the revalidation period is due.
func (api conversationAPI) stillAuthorized(due <-chan time.Time, r *http.Request) bool {
	select {
	case <-due:
		return api.authorized(r)
	default:
		return true
	}
}

func (api conversationAPI) authorized(r *http.Request) bool {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	authorization := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(authorization, "Bearer ") {
		_, err := api.sessions.auth.service.AuthenticateService(ctx, strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer ")), "sessions:read")
		return err == nil
	}
	_, err := api.sessions.auth.service.AuthenticatePrincipal(ctx, r)
	return err == nil
}
