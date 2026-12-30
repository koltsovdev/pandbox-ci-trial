package httpapi

import (
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

func (api conversationAPI) registerHistory(mux routes) {
	// Devices may list conversations and download exported files.
	// Only the browser may read raw history.
	browser, browserOrMobile := api.sessions.auth.authorizeOwnerBrowser, api.sessions.auth.authorizeOwnerBrowserOrMobile
	mux.HandleFunc("GET /v1/sessions/{id}/conversations", browserOrMobile("Conversation history", api.sessionConversations))
	mux.HandleFunc("GET /v1/conversations/{id}/history", browser("Conversation history", api.history))
	mux.HandleFunc("GET /v1/conversations/{id}/history/{seq}/file", browserOrMobile("Conversation files", api.historyFile))
}

func (api conversationAPI) sessionConversations(w http.ResponseWriter, r *http.Request, ownerID string) {
	w.Header().Set("Cache-Control", "no-store")
	conversations, err := api.service.SessionConversations(r.Context(), ownerID, r.PathValue("id"))
	if err != nil {
		writeConversationError(w, r, "list sandbox conversations", err)
		return
	}
	type item struct {
		conversation.HistoryConversation
		Integration        string `json:"integration,omitempty"`
		IntegrationUnknown bool   `json:"integration_unknown,omitempty"`
	}
	result := make([]item, 0, len(conversations))
	var links chatintegrations.ConversationLinks
	if len(conversations) > 0 {
		// An unavailable link store must not prevent reading saved history.
		links = chatintegrations.ReadConversationLinks(r.Context(), ownerID, api.mattermostLinks, api.telegramLinks)
	}
	for _, c := range conversations {
		entry := item{HistoryConversation: c}
		switch integration := links.Integration(c.ID); integration {
		case chatintegrations.IntegrationMattermost, chatintegrations.IntegrationTelegram:
			entry.Integration = string(integration)
		case chatintegrations.IntegrationUnknown:
			entry.IntegrationUnknown = true
		}
		result = append(result, entry)
	}
	index := canonicalConversation(conversations)
	if _, call := mobileCaller(r); call == mobileCallVerified {
		view := mobileview.SessionConversations{Conversations: make([]mobileview.SessionConversation, 0, len(conversations))}
		for _, c := range conversations {
			view.Conversations = append(view.Conversations, mobileview.SessionConversation{ID: c.ID, Status: string(c.Status), CreatedAt: c.CreatedAt,
				LinkedChat: linkedChat(links, c.ID)})
		}
		if index >= 0 {
			view.Current = &view.Conversations[index]
		}
		writeJSON(w, http.StatusOK, view)
		return
	}
	var current *item
	if index >= 0 {
		current = &result[index]
	}
	writeJSON(w, http.StatusOK, map[string]any{"conversations": result, "current": current})
}

// On an upgraded installation, the open-sandbox index still identifies any
// existing launch. Multiple closed historical records have no default.
func canonicalConversation(items []conversation.HistoryConversation) int {
	open, openCount, canonical := -1, 0, -1
	for i, item := range items {
		if item.Canonical {
			canonical = i
		}
		if !item.Status.Terminal() {
			open, openCount = i, openCount+1
		}
	}
	if openCount == 1 {
		return open
	}
	if canonical >= 0 {
		return canonical
	}
	if len(items) == 1 {
		return 0
	}
	return -1
}

func historyCursor(query url.Values, key string) (*uint64, error) {
	values, exists := query[key]
	if !exists {
		return nil, nil
	}
	if len(values) != 1 {
		return nil, conversation.ErrInvalidInput
	}
	seq, err := strconv.ParseUint(values[0], 10, 63)
	return &seq, err
}

func (api conversationAPI) history(w http.ResponseWriter, r *http.Request, ownerID string) {
	w.Header().Set("Cache-Control", "no-store")
	query, err := url.ParseQuery(r.URL.RawQuery)
	before, beforeErr := historyCursor(query, "before_seq")
	after, afterErr := historyCursor(query, "after_seq")
	if err != nil || beforeErr != nil || afterErr != nil {
		writeConversationError(w, r, "read conversation history", conversation.ErrInvalidInput)
		return
	}
	page, err := api.service.History(r.Context(), ownerID, r.PathValue("id"), conversation.HistoryQuery{Before: before, After: after})
	if err != nil {
		writeConversationError(w, r, "read conversation history", err)
		return
	}
	writeJSON(w, http.StatusOK, page)
	if logger, _ := r.Context().Value(loggerContextKey{}).(*slog.Logger); logger != nil {
		logger.LogAttrs(r.Context(), slog.LevelInfo, "Conversation history page", historyPageAttrs(r.PathValue("id"), before, after, page)...)
	}
}

func historyPageAttrs(id string, before, after *uint64, page conversation.HistoryPage) []slog.Attr {
	direction := "initial"
	var b, a uint64
	if before != nil {
		direction, b = "older", *before
	}
	if after != nil {
		direction, a = "newer", *after
	}
	// A floor above zero is the durable retention floor; no derived reason.
	o := page.Observation
	return []slog.Attr{
		slog.String("event", "conversation_history_page"), slog.String("conversation_id", id),
		slog.String("sandbox_id", o.SessionID), slog.String("session_id", o.SessionID),
		slog.String("history_direction", direction), slog.Uint64("history_before", b), slog.Uint64("history_after", a),
		slog.Uint64("history_floor", page.Floor),
		slog.Bool("history_has_more", page.HasMore), slog.Int("history_events", len(page.Events)),
		slog.Uint64("history_first_seq", o.FirstSeq), slog.Uint64("history_last_seq", o.LastSeq),
		slog.Uint64("history_continuation_seq", o.ContinuationSeq), slog.String("history_continuation_kind", o.ContinuationKind),
	}
}

func (api conversationAPI) historyFile(w http.ResponseWriter, r *http.Request, ownerID string) {
	w.Header().Set("Cache-Control", "no-store")
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 63)
	if err != nil {
		writeConversationError(w, r, "read conversation file", conversation.ErrInvalidInput)
		return
	}
	name, data, err := api.service.HistoryFile(r.Context(), ownerID, r.PathValue("id"), seq)
	switch {
	case errors.Is(err, conversation.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "File not found")
	case err != nil:
		writeConversationError(w, r, "read conversation file", err)
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}
