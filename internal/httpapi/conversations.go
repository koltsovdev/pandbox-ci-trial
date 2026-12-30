package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/session"
)

// conversationAPI is /v1/conversations, the client-neutral entry
// into the conversation engine; docs/conversation-contract.md is its
// contract.
type conversationAPI struct {
	service         ConversationService
	sessions        sessionAPI
	mattermostLinks func(context.Context, string) (map[string]bool, error)
	// profiles is read only for a device's recent configurations.
	profiles      profileLister
	telegramLinks func(context.Context, string) (map[string]bool, error)
	// keepalive and revalidate are shortened by tests.
	keepalive, revalidate time.Duration
	// streams bounds the event streams per mobile device; nil is the
	// process-wide mobileStreamSlots.
	streams *deviceSlots
}

func (api conversationAPI) register(mux routes) {
	api.registerHistory(mux)
	api.registerControlledTurns(mux)
	mux.HandleFunc("POST /v1/conversations", api.sessions.authorize("sessions:write", api.create))
	mux.HandleFunc("GET /v1/conversations/recent-configurations", api.sessions.authorize("sessions:read", api.recentConfigurations))
	mux.HandleFunc("GET /v1/conversations/{id}", api.sessions.authorize("sessions:read", api.get))
	mux.HandleFunc("POST /v1/conversations/{id}/stop", api.sessions.authorize("sessions:write", api.stop))
	mux.HandleFunc("GET /v1/conversations/{id}/events", api.sessions.authorize("sessions:read", api.events))
	mux.HandleFunc("POST /v1/conversations/{id}/messages", api.sessions.authorize("sessions:write", api.sendMessage))
	mux.HandleFunc("GET /v1/conversations/{id}/messages/{message_id}", api.sessions.authorize("sessions:read", api.getMessage))
	mux.HandleFunc("PATCH /v1/conversations/{id}/messages/{message_id}", api.sessions.authorize("sessions:write", api.editMessage))
	mux.HandleFunc("DELETE /v1/conversations/{id}/messages/{message_id}", api.sessions.authorize("sessions:write", api.cancelMessage))
	mux.HandleFunc("POST /v1/conversations/{id}/participants/{role}/cancel", api.sessions.authorize("sessions:write", api.cancelTurn))
	mux.HandleFunc("PATCH /v1/conversations/{id}/participants/{role}/selection", api.sessions.authorize("sessions:write", api.changeParticipantSelection))
	mux.HandleFunc("PATCH /v1/conversations/{id}/messenger", api.sessions.authorize("sessions:write", api.changeMessenger))

}

func (api conversationAPI) changeParticipantSelection(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		Model    string `json:"model"`
		Effort   string `json:"effort"`
		Expected struct {
			Model  *string `json:"model"`
			Effort *string `json:"effort"`
		} `json:"expected"`
		Kind        json.RawMessage `json:"kind"`
		ServiceTier json.RawMessage `json:"service_tier"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Kind != nil || input.ServiceTier != nil {
		writeAPIError(w, http.StatusBadRequest, "selection_unsupported", "Only the model and reasoning effort can change")
		return
	}
	if input.Expected.Model == nil || input.Expected.Effort == nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Expected model and reasoning effort are required")
		return
	}
	result, err := api.service.ChangeParticipantSelection(r.Context(), conversation.SelectionChangeRequest{
		OwnerID: ownerID, ConversationID: r.PathValue("id"), Role: conversation.Role(r.PathValue("role")),
		Model: input.Model, Effort: input.Effort, Expected: conversation.ModelEffort{Model: *input.Expected.Model, Effort: *input.Expected.Effort},
	})
	if err == nil {
		writeJSON(w, http.StatusOK, result)
		return
	}
	writeConversationCommandError(w, r, "change participant selection", "selection", err)
}

func (api conversationAPI) changeMessenger(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		Mode     session.MessengerMode `json:"mode"`
		Expected session.MessengerMode `json:"expected"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if !input.Mode.Known() || !input.Expected.Known() {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Mode and expected must be off, project or all")
		return
	}
	result, err := api.service.ChangeMessenger(r.Context(), ownerID, r.PathValue("id"), input.Mode, input.Expected)
	if err == nil {
		writeJSON(w, http.StatusOK, result)
		return
	}
	writeConversationCommandError(w, r, "change messenger", "messenger position", err)
}

func writeConversationCommandError(w http.ResponseWriter, r *http.Request, operation, readBack string, err error) {
	var refusal *conversation.SelectionChangeRefusal
	switch {
	case errors.As(err, &refusal):
		status := http.StatusConflict
		switch refusal.Code {
		case "selection_unsupported", "invalid_model", "invalid_effort":
			status = http.StatusBadRequest
		case "participant_not_found":
			status = http.StatusNotFound
		case "checking_background_work":
			w.Header().Set("Retry-After", "1")
		}
		detail := map[string]string{"code": refusal.Code, "message": refusal.Message}
		if refusal.State != "" {
			detail["reason"] = refusal.State
		}
		writeJSON(w, status, map[string]any{"error": detail})
	case errors.Is(err, conversation.ErrUnconfirmed):
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, http.StatusServiceUnavailable, "conversation_unconfirmed", "The outcome is not confirmed yet; read the current "+readBack+" before retrying")
	default:
		writeConversationError(w, r, operation, err)
	}
}

// cancelTurn accepts a cancel of the participant's running turn (step 3):
// 202 with the operation, whose operation.state events tell the rest. The
// body ({"expected_turn_id"}) is optional, except from a device.
func (api conversationAPI) cancelTurn(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		ExpectedTurnID string `json:"expected_turn_id"`
	}
	if !decodeOptionalJSON(w, r, &input) {
		return
	}
	// Without a turn the cancel takes whatever turn runs now: a device's
	// button drawn from an older snapshot would cancel the next turn.
	if _, call := mobileCaller(r); call == mobileCallVerified && strings.TrimSpace(input.ExpectedTurnID) == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "expected_turn_id is required from the mobile app")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if strings.TrimSpace(key) == "" {
		writeAPIError(w, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key header is required")
		return
	}
	o, err := api.service.RequestOperation(r.Context(), conversation.OperationRequestInput{OwnerID: ownerID, ConversationID: r.PathValue("id"),
		Role: conversation.Role(r.PathValue("role")), Kind: conversation.OperationCancel, IdempotencyKey: key, ExpectedTurnID: input.ExpectedTurnID})
	if err != nil {
		writeOperationError(w, r, "cancel turn", err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"operation": operationForCaller(r, o)})
}

// writeOperationError answers an operation command.
func writeOperationError(w http.ResponseWriter, r *http.Request, operation string, err error) {
	switch {
	case errors.Is(err, conversation.ErrUnconfirmed):
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, http.StatusServiceUnavailable, "conversation_unconfirmed", "The outcome is not known yet; repeat the request with the same Idempotency-Key")
	case errors.Is(err, conversation.ErrIdempotencyConflict):
		writeAPIError(w, http.StatusConflict, "idempotency_conflict", "Idempotency-Key was used for a different request")
	case errors.Is(err, conversation.ErrOperationInProgress):
		writeAPIError(w, http.StatusConflict, "operation_in_progress", "An operation of this participant is in progress")
	case errors.Is(err, conversation.ErrTurnChanged):
		writeAPIError(w, http.StatusConflict, "turn_changed", "The running turn is not the expected one")
	case errors.Is(err, conversation.ErrTurnNotCancelable):
		writeAPIError(w, http.StatusConflict, "turn_not_cancelable", "The running turn cannot be canceled alone")
	case errors.Is(err, conversation.ErrTurnUnknown):
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, http.StatusServiceUnavailable, "turn_unknown", "The participant's current turn is unknown; retrying may not resolve this state")
	case errors.Is(err, conversation.ErrUnavailable):
		writeAPIError(w, http.StatusConflict, "conversation_not_active", "Conversation does not take operations now")
	default:
		writeConversationError(w, r, operation, err)
	}
}

// maxMessageBody bounds a message request: 100 000 characters at their
// largest JSON escape (a surrogate pair, 12 bytes) and the request's other
// fields. A larger body is a message that is too large.
const maxMessageBody = 2 << 20

// decodeMessageJSON reads a message request; one over maxMessageBody is 413
// message_too_large, like a text that does not fit one live input.
func decodeMessageJSON(w http.ResponseWriter, r *http.Request, destination any) bool {
	return decodeJSONWithin(w, r, destination, maxMessageBody, func() {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "message_too_large", "Message does not fit one live input of the agent")
	})
}

func (api conversationAPI) sendMessage(w http.ResponseWriter, r *http.Request, ownerID string) {
	if !api.sessions.writeOriginAllowed(w, r) {
		return
	}
	var input struct {
		To          conversation.Role `json:"to"`
		Text        string            `json:"text"`
		Delivery    string            `json:"delivery"`
		Attachments []attachmentInput `json:"attachments"`
		// ClientRef is read the same way for every credential kind.
		ClientRef string `json:"client_ref"`
	}
	if !decodeMessageJSON(w, r, &input) {
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if strings.TrimSpace(key) == "" {
		writeAPIError(w, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key header is required")
		return
	}
	m, err := api.service.SendMessage(r.Context(), conversation.SendRequest{OwnerID: ownerID, ConversationID: r.PathValue("id"),
		IdempotencyKey: key, To: input.To, Text: input.Text, Delivery: input.Delivery, Attachments: attachmentNames(input.Attachments),
		ClientRef: input.ClientRef, FromWeb: quotedAsWeb(r)})
	if errors.Is(err, conversation.ErrUnconfirmed) {
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, http.StatusServiceUnavailable, "conversation_unconfirmed", "The outcome is not known yet; repeat the request with the same Idempotency-Key")
		return
	}
	if err != nil {
		writeMessageError(w, r, "send message", m, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"message": messageForCaller(r, m)})
}

// mobileInputQuotedAsWeb: the owner types a device's message as in the
// web, so a linked Telegram or Mattermost chat quotes it the same way;
// otherwise the chat would show the agent's answer to a message it never
// saw.
const mobileInputQuotedAsWeb = true

// quotedAsWeb is whether a message is the owner's own input to quote in a
// linked chat: the kind comes from the authenticated context, never from
// the request.
func quotedAsWeb(r *http.Request) bool {
	switch requestAuthKind(r.Context()) {
	case authBrowser:
		return true
	case authMobile:
		_, call := mobileCaller(r)
		return call == mobileCallVerified && mobileInputQuotedAsWeb
	}
	return false
}

func (api conversationAPI) getMessage(w http.ResponseWriter, r *http.Request, ownerID string) {
	m, err := api.service.Message(r.Context(), ownerID, r.PathValue("id"), r.PathValue("message_id"))
	if err != nil {
		writeMessageError(w, r, "load message", m, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": messageForCaller(r, m)})
}

func (api conversationAPI) editMessage(w http.ResponseWriter, r *http.Request, ownerID string) {
	// An edit changes the text only; attachments is an unknown
	// field here (400), the files of the current version stay.
	var input struct {
		Text             string `json:"text"`
		ExpectedRevision int    `json:"expected_revision"`
	}
	if !decodeMessageJSON(w, r, &input) {
		return
	}
	m, err := api.service.EditMessage(r.Context(), conversation.EditRequest{OwnerID: ownerID, ConversationID: r.PathValue("id"), MessageID: r.PathValue("message_id"),
		Text: input.Text, ExpectedRevision: input.ExpectedRevision})
	if err != nil {
		writeMessageError(w, r, "edit message", m, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": messageJSON(m)})
}

func (api conversationAPI) cancelMessage(w http.ResponseWriter, r *http.Request, ownerID string) {
	m, err := api.service.CancelMessage(r.Context(), ownerID, r.PathValue("id"), r.PathValue("message_id"))
	if err != nil {
		writeMessageError(w, r, "cancel message", m, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": messageJSON(m)})
}

// attachmentInput is one file a message names: an uploaded
// file of the session's attachment directory. Its path is V1's to derive.
type attachmentInput struct {
	File string `json:"file"`
}

func attachmentNames(input []attachmentInput) []string {
	if len(input) == 0 {
		return nil
	}
	names := make([]string, len(input))
	for index, attachment := range input {
		names[index] = attachment.File
	}
	return names
}

// messageJSON is a message as the API serves it: absent attachments are an
// empty list.
func messageJSON(m conversation.Message) conversation.Message {
	if m.Attachments == nil {
		m.Attachments = []conversation.FileAttachment{}
	}
	return m
}

// writeMessageError answers a message command. A refusal about the
// message itself carries the message as stored, so its state tells what
// happened.
func writeMessageError(w http.ResponseWriter, r *http.Request, operation string, m conversation.Message, err error) {
	refuse := func(status int, code, text string) {
		writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": text}, "message": messageForCaller(r, m)})
	}
	switch {
	case errors.Is(err, conversation.ErrMessageNotPending):
		refuse(http.StatusConflict, "message_not_pending", "Message is no longer accepted: it is sending or has an outcome")
	case errors.Is(err, conversation.ErrRevisionConflict):
		refuse(http.StatusConflict, "revision_conflict", "Message was changed meanwhile")
	case errors.Is(err, conversation.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "Conversation or message not found")
	case errors.Is(err, conversation.ErrIdempotencyConflict):
		writeAPIError(w, http.StatusConflict, "idempotency_conflict", "Idempotency-Key was used for a different message")
	case errors.Is(err, conversation.ErrMessageTooLarge):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "message_too_large", "Message does not fit one live input of the agent")
	case errors.Is(err, conversation.ErrUnsupportedCommand):
		writeAPIError(w, http.StatusBadRequest, "unsupported_command", "The message runs a command that switches the agent's session (/clear, /reset, /new), which is not supported")
	case errors.Is(err, conversation.ErrInboxFull):
		w.Header().Set("Retry-After", "5")
		writeAPIError(w, http.StatusTooManyRequests, "inbox_full", "Too many messages wait for this participant")
	case errors.Is(err, conversation.ErrTurnNotCancelable):
		writeAPIError(w, http.StatusConflict, "turn_not_cancelable", "The running turn cannot be canceled alone; send the message with delivery steer")
	case errors.Is(err, conversation.ErrTurnUnknown):
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, http.StatusServiceUnavailable, "turn_unknown", "The participant's current turn is unknown; retrying may not resolve this state")
	case errors.Is(err, conversation.ErrUnavailable):
		writeAPIError(w, http.StatusConflict, "conversation_not_active", "Conversation does not take messages now")
	case errors.Is(err, conversation.ErrUnconfirmed):
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, http.StatusServiceUnavailable, "conversation_unconfirmed", "The conversation state is not confirmed stored yet; read the message again before changing it")
	default:
		writeConversationError(w, r, operation, err)
	}
}

func (api conversationAPI) create(w http.ResponseWriter, r *http.Request, ownerID string) {
	if !api.sessions.writeOriginAllowed(w, r) {
		return
	}
	var input struct {
		ProfileID       string `json:"profile_id"`
		ProfileRevision int64  `json:"profile_revision"`
		ReleaseID       string `json:"release_id"`
		RepositoryID    string `json:"repository_id"`
		TaskDescription string `json:"task_description"`
		AgentFullAccess bool   `json:"agent_full_access"`
		// SessionID adopts this existing headless sandbox instead of
		// creating one.
		SessionID    string                           `json:"session_id"`
		Participants []conversation.CreateParticipant `json:"participants"`
		// Messenger is an option of the sandbox a create makes:
		// with session_id it is absent, whatever its value.
		Messenger      json.RawMessage `json:"messenger"`
		MessengerScope json.RawMessage `json:"messenger_scope"`
		// AskQuestions is an option of a new sandbox too; absent is off.
		AskQuestions bool `json:"ask_questions"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	// Linking a chat is not done from a phone: any messenger field, even
	// false or null, is refused, before the rest of the form.
	if _, call := mobileCaller(r); call == mobileCallVerified && (input.Messenger != nil || input.MessengerScope != nil) {
		writeAPIError(w, http.StatusForbidden, "mobile_option_forbidden", "Messenger options are not available from the mobile app")
		return
	}
	var legacy *bool
	if input.Messenger != nil && json.Unmarshal(input.Messenger, &legacy) != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", "Request body must be valid JSON")
		return
	}
	if (legacy != nil || input.MessengerScope != nil) && input.SessionID != "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "messenger is an option of a new sandbox; an adoption takes the choice of its sandbox")
		return
	}
	if input.AskQuestions && input.SessionID != "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "ask_questions is an option of a new sandbox")
		return
	}
	messenger := legacy != nil && *legacy
	var scope string
	if input.MessengerScope != nil && (json.Unmarshal(input.MessengerScope, &scope) != nil || scope == "" ||
		(input.Messenger != nil && legacy == nil) ||
		!session.ValidMessengerCreate(messenger, scope, strings.TrimSpace(input.RepositoryID))) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Project messenger requires messenger_scope project, a repository, and absent or false messenger")
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		writeAPIError(w, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key header is required")
		return
	}
	request := conversation.CreateRequest{OwnerID: ownerID, IdempotencyKey: key, ProfileID: input.ProfileID,
		RespondAsync:    input.SessionID == "" && strings.EqualFold(strings.TrimSpace(r.Header.Get("Prefer")), "respond-async"),
		ProfileRevision: input.ProfileRevision, ReleaseID: input.ReleaseID, RepositoryID: input.RepositoryID,
		TaskDescription: input.TaskDescription, AgentFullAccess: input.AgentFullAccess, SessionID: input.SessionID,
		Messenger: messenger, MessengerScope: scope, AskQuestions: input.AskQuestions}
	if err := request.SetParticipants(input.Participants); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "participants must be primary, or primary and peer")
		return
	}
	api.createResponse(w, r, request)
}

func (api conversationAPI) createResponse(w http.ResponseWriter, r *http.Request, request conversation.CreateRequest) {
	request.CreationOrigin = sandboxCreationOrigin(r.Context())
	c, err := api.service.Create(r.Context(), request)
	switch {
	case errors.Is(err, conversation.ErrInvalidInput):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Conversation request is invalid")
	case errors.Is(err, conversation.ErrUnsupportedServiceTier):
		writeAPIError(w, http.StatusBadRequest, "unsupported_selection", "service_tier is unsupported for this agent")
	case errors.Is(err, conversation.ErrIdempotencyConflict):
		writeAPIError(w, http.StatusConflict, "idempotency_conflict", "Idempotency-Key was used for a different conversation request")
	case errors.Is(err, conversation.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "Sandbox not found")
	case errors.Is(err, conversation.ErrSandboxClosing):
		writeAPIError(w, http.StatusConflict, "sandbox_closing", "The sandbox is being closed; no new conversation starts in it")
	case errors.Is(err, conversation.ErrSandboxBusy):
		writeAPIError(w, http.StatusConflict, "sandbox_busy", "Sandbox is not free for a conversation: not ready, another open conversation or a running agent")
	case errors.Is(err, conversation.ErrSandboxCheck):
		logRequestError(r, "check sandbox to adopt", err)
		w.Header().Set("Retry-After", "5")
		writeAPIError(w, http.StatusServiceUnavailable, "sandbox_check_unavailable", "Whether the sandbox is free could not be read; retry shortly")
	case errors.Is(err, conversation.ErrUnconfirmed):
		writeConversationError(w, r, "read back conversation create", err)
	case err != nil:
		writeSessionCreateError(w, r, err)
	default:
		if request.RespondAsync {
			w.Header().Set("Preference-Applied", "respond-async")
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"conversation": api.conversationForCaller(r, request.OwnerID, c)})
	}
}

// profileLister reads an owner's live environment profiles.
type profileLister interface {
	ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error)
}

// recentConfigurations lists the owner's last successful configurations,
// newest first, in the shape of a create's fields.
func (api conversationAPI) recentConfigurations(w http.ResponseWriter, r *http.Request, ownerID string) {
	entries, err := api.service.RecentConfigurations(r.Context(), ownerID)
	if err != nil {
		writeConversationError(w, r, "list recent configurations", err)
		return
	}
	if entries == nil {
		entries = []conversation.RecentConfiguration{}
	}
	result := map[string]any{"configurations": entries}
	var models []session.RecentAgentModel
	if reader, ok := api.service.(interface {
		RecentAgentModels(context.Context, string) ([]session.RecentAgentModel, error)
	}); ok {
		models, err = reader.RecentAgentModels(r.Context(), ownerID)
		if err != nil {
			writeConversationError(w, r, "list recent agent models", err)
			return
		}
		if models != nil {
			result["models"] = models
		}
	}
	if _, call := mobileCaller(r); call == mobileCallVerified {
		// A device repeats a configuration on the profile's current state:
		// whether the profile is still there is read here, once, and a
		// failed read is no refusal. Without a configuration that needs
		// them, the profiles are not read.
		var profiles []environment.Profile
		if mobileview.NeedsProfiles(entries) {
			if api.profiles == nil {
				writeAPIError(w, http.StatusServiceUnavailable, "profiles_unavailable", "Environment profiles are unavailable")
				return
			}
			profiles, err = api.profiles.ListEnvironmentProfiles(r.Context(), ownerID)
			if err != nil {
				logRequestError(r, "list environment profiles", err)
				writeAPIError(w, http.StatusServiceUnavailable, "profiles_unavailable", "Environment profiles are unavailable")
				return
			}
		}
		writeJSON(w, http.StatusOK, mobileview.FromRecentConfigurations(entries, models, profiles))
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (api conversationAPI) get(w http.ResponseWriter, r *http.Request, ownerID string) {
	c, err := api.service.Get(r.Context(), ownerID, r.PathValue("id"))
	if err != nil {
		writeConversationError(w, r, "load conversation", err)
		return
	}
	if _, call := mobileCaller(r); call == mobileCallVerified {
		writeJSON(w, http.StatusOK, map[string]any{"conversation": mobileview.DetailedConversation(c, api.linkedChat(r, ownerID, c.ID))})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"conversation": c.Snapshot()})
}

func (api conversationAPI) stop(w http.ResponseWriter, r *http.Request, ownerID string) {
	c, err := api.service.Stop(r.Context(), ownerID, r.PathValue("id"))
	if err != nil {
		writeConversationError(w, r, "stop conversation", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"conversation": api.conversationForCaller(r, ownerID, c)})
}

func writeConversationError(w http.ResponseWriter, r *http.Request, operation string, err error) {
	switch {
	case errors.Is(err, conversation.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "Conversation not found")
	case errors.Is(err, conversation.ErrInvalidInput):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Conversation request is invalid")
	case errors.Is(err, conversation.ErrSandboxClosing):
		writeAPIError(w, http.StatusConflict, "sandbox_closing", "The sandbox is closing. Try again if it stays open.")
	case errors.Is(err, conversation.ErrStopped):
		writeAPIError(w, http.StatusConflict, "conversation_stopped", "Conversation is stopped")
	case errors.Is(err, conversation.ErrRecovering):
		w.Header().Set("Retry-After", "5")
		writeAPIError(w, http.StatusServiceUnavailable, "conversation_recovering", "Conversations are recovering after a restart; retry shortly")
	case errors.Is(err, conversation.ErrBacklog):
		w.Header().Set("Retry-After", "5")
		writeAPIError(w, http.StatusServiceUnavailable, "conversation_backlog", "Conversation events wait for storage; retry shortly")
	case errors.Is(err, conversation.ErrUnconfirmed):
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, http.StatusServiceUnavailable, "conversation_unconfirmed", "The conversation state could not be confirmed; read it again shortly")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeAPIError(w, http.StatusServiceUnavailable, "conversation_busy", "Conversation did not answer in time")
	default:
		logRequestError(r, operation, err)
		writeAPIError(w, http.StatusServiceUnavailable, "conversation_unavailable", "Conversation is unavailable")
	}
}
