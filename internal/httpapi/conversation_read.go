package httpapi

import (
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const conversationReadRoute = "PUT /v1/conversations/{id}/read"

func (api conversationAPI) registerRead(mux routes) {
	a := api.sessions.auth
	mux.HandleFunc(conversationReadRoute, principalOrMobile(a.mutation(a.authorizeOwnerPrincipal("Read places", api.markRead)), api.markRead))
}

// markRead records how far the owner has read a conversation. through is the
// last journal sequence the reader has shown, that one included.
func (api conversationAPI) markRead(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	w.Header().Set("Cache-Control", "no-store")
	var input struct {
		Through *uint64 `json:"through"`
	}
	if !api.sessions.auth.decodeChange(w, r, &input) {
		return
	}
	if input.Through == nil {
		writeConversationError(w, r, "mark conversation read", conversation.ErrInvalidInput)
		return
	}
	switch err := api.service.MarkRead(r.Context(), principal.Owner.ID, r.PathValue("id"), *input.Through); {
	case errors.Is(err, conversation.ErrReadPosition):
		writeAPIError(w, http.StatusBadRequest, "invalid_read_position", "The read position is above the published events")
	case err != nil:
		writeConversationError(w, r, "mark conversation read", err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
