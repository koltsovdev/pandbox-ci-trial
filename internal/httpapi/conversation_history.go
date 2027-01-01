package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// ConversationHistory is the owner's limit of the stored conversation
// history and what the history keeper knows of its use.
type ConversationHistory interface {
	HistorySettings(context.Context) (ConversationHistoryView, error)
	UpdateHistoryLimit(ctx context.Context, expectedRevision, limit int64) (ConversationHistoryView, error)
}

var (
	ErrConversationHistoryLimitInvalid = errors.New("invalid conversation history limit")
	ErrConversationHistoryConflict     = errors.New("conversation history settings changed")
)

// ConversationHistoryView is the answer of the settings route.
type ConversationHistoryView struct {
	Policy ConversationHistoryPolicy `json:"policy"`
	Usage  ConversationHistoryUsage  `json:"usage"`
}

// ConversationHistoryPolicy is the limit with its bounds.
type ConversationHistoryPolicy struct {
	Revision   int64 `json:"revision"`
	LimitBytes int64 `json:"conversation_history_limit_bytes"`
	MinBytes   int64 `json:"min_bytes"`
	MaxBytes   int64 `json:"max_bytes"`
}

// ConversationHistoryUsage is the last complete estimate of the use: the
// sum of the stored documents as each was read, not a snapshot. State is
// complete, estimating (none complete yet), failed or unknown; UsedBytes
// and the breakdown are set only for complete.
type ConversationHistoryUsage struct {
	State        string                    `json:"state"`
	UsedBytes    *int64                    `json:"used_bytes,omitempty"`
	OverLimit    bool                      `json:"over_limit"`
	ObservedFrom *time.Time                `json:"observed_from,omitempty"`
	ObservedAt   *time.Time                `json:"observed_at,omitempty"`
	Estimating   bool                      `json:"estimating"`
	Collections  []ConversationHistoryPart `json:"collections"`
	Categories   []ConversationHistoryPart `json:"categories"`
	Error        string                    `json:"error,omitempty"`
}

// ConversationHistoryPart is one collection or category of the use.
type ConversationHistoryPart struct {
	Name           string     `json:"name"`
	UsedBytes      int64      `json:"used_bytes"`
	Records        *int64     `json:"records,omitempty"`
	OldestRecordAt *time.Time `json:"oldest_record_at,omitempty"`
}

type conversationHistoryAPI struct {
	history ConversationHistory
	auth    authAPI
	changed func(owner string)
}

func (api conversationHistoryAPI) register(mux routes) {
	// Like the execution output storage.
	storage := outputStorageAPI{auth: api.auth}
	mux.HandleFunc("GET /v1/settings/conversation-history", api.auth.authorizeOwnerBrowserOrMobile("Storage settings", api.get))
	mux.HandleFunc("PUT /v1/settings/conversation-history", ownerOrMobile(api.auth.mutation(storage.authorize(api.update)), api.update))
}

func (api conversationHistoryAPI) get(w http.ResponseWriter, r *http.Request, _ string) {
	view, err := api.history.HistorySettings(r.Context())
	api.respond(w, r, view, err)
}

func (api conversationHistoryAPI) update(w http.ResponseWriter, r *http.Request, owner string) {
	var input struct {
		Revision *int64 `json:"expected_revision"`
		Limit    *int64 `json:"conversation_history_limit_bytes"`
	}
	if !api.auth.decodeChange(w, r, &input) {
		return
	}
	if input.Revision == nil || *input.Revision < 0 || input.Limit == nil {
		writeAPIError(w, 400, "invalid_request", "expected_revision (0 or more) and conversation_history_limit_bytes are required")
		return
	}
	journalValue(w, map[string]any{"conversation_history_limit_bytes": *input.Limit})
	view, err := api.history.UpdateHistoryLimit(r.Context(), *input.Revision, *input.Limit)
	tellSaved(api.changed, owner, err)
	api.respond(w, r, view, err)
}

func (api conversationHistoryAPI) respond(w http.ResponseWriter, r *http.Request, view ConversationHistoryView, err error) {
	switch {
	case errors.Is(err, ErrConversationHistoryLimitInvalid):
		writeAPIError(w, 400, "invalid_history_limit", "Conversation history limit is invalid")
	case errors.Is(err, ErrConversationHistoryConflict):
		writeAPIError(w, 409, "revision_conflict", "History settings changed; reload before saving")
	case err != nil:
		logRequestError(r, "conversation history settings", err)
		writeAPIError(w, 503, "history_settings_unavailable", "Conversation history settings are unavailable")
	default:
		writeJSON(w, 200, view)
	}
}
