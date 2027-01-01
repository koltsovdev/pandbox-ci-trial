package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

type sessionAPI struct {
	service      *session.Service
	auth         authAPI
	lifecycleCtx context.Context
	workspace    *workspace.Manager
	// mobileUploads bounds a device's uploads in progress; tests set their own.
	mobileUploads *deviceSlots
	// deleteOperation deletes a session; tests set their own, the service's
	// otherwise.
	deleteOperation func(ctx context.Context, ownerID, id string, opts session.DeleteOptions) (session.CloseReport, string, error)
}

func (api sessionAPI) register(mux routes) {
	mux.HandleFunc("GET /v1/sessions", api.authorize("sessions:read", api.list))
	mux.HandleFunc("POST /v1/sessions", api.authorize("sessions:write", api.create))
	mux.HandleFunc("POST /v1/sessions/resolve-creation", api.authorize("sessions:write", api.resolveCreation))
	mux.HandleFunc("GET /v1/sessions/{id}", api.authorize("sessions:read", api.get))
	mux.HandleFunc("PATCH /v1/sessions/{id}", api.authorize("sessions:write", api.patchSession))
	mux.HandleFunc("GET /v1/instance", api.authorize("sessions:read", api.instance))
	mux.HandleFunc("PATCH /v1/sessions/{id}/agent-selection", api.authorize("sessions:write", api.updateAgentSelection))
	mux.HandleFunc("GET /v1/sessions/{id}/close-check", api.authorize("sessions:read", api.closeCheck))
	mux.HandleFunc("POST /v1/sessions/{id}/services/{service_id}/retry", api.authorize("sessions:write", api.retryService))
	mux.HandleFunc("DELETE /v1/sessions/{id}", api.authorize("sessions:write", api.delete))
	mux.HandleFunc("PUT /v1/sessions/{id}/files/{name}", api.authorize("sessions:write", api.uploadFile))
	mux.HandleFunc("GET /v1/sessions/{id}/files/{name}", api.authorize("sessions:read", api.readFile))
}

func (api sessionAPI) retryService(w http.ResponseWriter, r *http.Request, ownerID string) {
	record, err := api.service.RetryService(r.Context(), ownerID, r.PathValue("id"), r.PathValue("service_id"))
	switch {
	case errors.Is(err, session.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "Session not found")
	case errors.Is(err, session.ErrInvalidInput), errors.Is(err, session.ErrOperationPending):
		writeAPIError(w, http.StatusConflict, "service_retry_unavailable", "Service is not in a retryable state")
	case err != nil:
		logRequestError(r, "retry session service", err)
		writeAPIError(w, http.StatusServiceUnavailable, "service_retry_unavailable", "Service retry could not be accepted")
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"session": record})
	}
}

func (api sessionAPI) readFile(w http.ResponseWriter, r *http.Request, ownerID string) {
	content, err := api.service.ReadFile(r.Context(), ownerID, r.PathValue("id"), r.PathValue("name"))
	if errors.Is(err, session.ErrNotFound) || errors.Is(err, appRuntime.ErrFileNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "File not found")
		return
	}
	if errors.Is(err, session.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "File request is invalid")
		return
	}
	if err != nil {
		logRequestError(r, "read session file", err)
		writeAPIError(w, http.StatusServiceUnavailable, "file_unavailable", "File could not be read")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": r.PathValue("name")}))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}

func (api sessionAPI) uploadFile(w http.ResponseWriter, r *http.Request, ownerID string) {
	if r.Header.Get("Content-Type") != "application/octet-stream" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/octet-stream")
		return
	}
	if principal, call := mobileCaller(r); call == mobileCallVerified {
		// The body is held in memory until the session is checked: a device
		// uploads a bounded number of files at once, refused before reading.
		uploads := api.mobileUploads
		if uploads == nil {
			uploads = mobileUploadSlots
		}
		release, ok := uploads.acquire(principal.Device.ID)
		if !ok {
			w.Header().Set("Retry-After", "2")
			writeAPIError(w, http.StatusTooManyRequests, "too_many_uploads", "This device has too many uploads in progress")
			return
		}
		defer release()
	}
	content, err := io.ReadAll(http.MaxBytesReader(w, r.Body, session.MaxUploadBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "upload_too_large", "File exceeds the upload limit")
		} else if errors.Is(err, context.DeadlineExceeded) {
			writeAPIError(w, http.StatusRequestTimeout, "upload_timeout", "File upload timed out")
		} else {
			writeAPIError(w, http.StatusBadRequest, "upload_interrupted", "File upload was interrupted")
		}
		return
	}
	destination, err := api.service.UploadFile(r.Context(), ownerID, r.PathValue("id"), r.PathValue("name"), content)
	if errors.Is(err, session.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Session not found")
		return
	}
	if errors.Is(err, session.ErrInvalidInput) {
		writeAPIError(w, http.StatusConflict, "upload_unavailable", "File cannot be uploaded to this session")
		return
	}
	if err != nil {
		logRequestError(r, "upload session file", err)
		writeAPIError(w, http.StatusServiceUnavailable, "upload_unavailable", "File could not be uploaded")
		return
	}
	if _, call := mobileCaller(r); call == mobileCallVerified {
		// A device is never told a workspace path: the stored file's name,
		// the key it sends back in a message's attachments.
		name, _ := session.AttachmentName(r.PathValue("name"))
		writeJSON(w, http.StatusCreated, map[string]string{"file": name})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"path": destination})
}

func (api sessionAPI) closeCheck(w http.ResponseWriter, r *http.Request, ownerID string) {
	_, call := mobileCaller(r)
	var report session.CloseReport
	var confirmation session.CloseConfirmation
	var err error
	if call == mobileCallVerified {
		report, confirmation, err = api.service.CheckedCloseReport(r.Context(), ownerID, r.PathValue("id"))
	} else {
		report, err = api.service.CloseCheck(r.Context(), ownerID, r.PathValue("id"))
	}
	if errors.Is(err, session.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Session not found")
		return
	}
	if errors.Is(err, session.ErrSessionBusy) {
		writeAPIError(w, http.StatusConflict, "session_busy", "Session is busy")
		return
	}
	if err != nil {
		if call == mobileCallVerified && errors.Is(err, session.ErrDeletionActivityPending) {
			w.Header().Set("Retry-After", "5")
		}
		writeAPIError(w, http.StatusServiceUnavailable, "close_check_unavailable", "Session could not be inspected")
		return
	}
	if call == mobileCallVerified {
		view, truncated := mobileview.FromCloseReport(report)
		checked := struct {
			*mobileview.CloseCheck
			session.CloseConfirmation
		}{view, confirmation}
		writeJSON(w, http.StatusOK, map[string]any{"close_check": checked, "report_truncated": truncated})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"close_check": report})
}

func (api sessionAPI) delete(w http.ResponseWriter, r *http.Request, ownerID string) {
	opts := session.DeleteOptions{Force: r.URL.Query().Get("force") == "true", CancelCreation: r.URL.Query().Get("cancel_creation") == "true"}
	_, call := mobileCaller(r)
	mobile := call == mobileCallVerified
	if query := r.URL.Query(); mobile && query.Has("check_id") {
		opts.CheckID = query.Get("check_id")
		if opts.CheckID == "" || len(opts.CheckID) > 128 || len(query["check_id"]) != 1 || opts.Forced() {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "Expected one check_id without force or cancel_creation")
			return
		}
	}
	deleteOperation := api.deleteOperation
	if deleteOperation == nil {
		deleteOperation = api.service.DeleteOperation
	}
	// The request's context, as the web's: a client gone before admission
	// admits nothing; an admitted deletion is durable and runs on in the
	// lifecycle controller whatever happens to the request.
	report, operationID, err := deleteOperation(r.Context(), ownerID, r.PathValue("id"), opts)
	if api.workspace != nil {
		api.workspace.Invalidate(ownerID)
	}
	if errors.Is(err, session.ErrAgentWorking) {
		writeAPIError(w, http.StatusConflict, "agent_working", "The agent is still working")
		return
	}
	if errors.Is(err, session.ErrDecisionPending) {
		writeAPIError(w, http.StatusConflict, "decision_pending", "A decision is still pending")
		return
	}
	if errors.Is(err, session.ErrCreationAlreadyReady) {
		writeAPIError(w, http.StatusConflict, "sandbox_already_ready", "Sandbox creation can no longer be canceled")
		return
	}
	if errors.Is(err, session.ErrUnsafeClose) {
		if mobile {
			view, truncated := mobileview.FromCloseReport(report)
			answer := map[string]any{"error": map[string]string{"code": "unsaved_work", "message": "Session contains work that may be lost"},
				"close_check": view, "report_truncated": truncated, "reason_code": mobileview.DeletionReason(report.ReasonCode)}
			if operationID != "" {
				answer["deletion_operation_id"] = operationID
			}
			writeJSON(w, http.StatusConflict, answer)
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{"code": "unsaved_work", "message": "Session contains work that may be lost"}, "close_check": report})
		return
	}
	if mobile && operationID != "" && err != nil {
		// Admitted: whatever followed (the session gone by the time it was
		// read, a failed observation), the device learns the id.
		api.deletionAccepted(w, r, ownerID, operationID, err)
		return
	}
	if errors.Is(err, session.ErrExplicitForceRequired) {
		writeAPIError(w, http.StatusConflict, "explicit_force_required", "Sandbox can only be removed with explicit force confirmation")
		return
	}
	if errors.Is(err, session.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Session not found")
		return
	}
	if errors.Is(err, session.ErrSessionBusy) {
		writeAPIError(w, http.StatusConflict, "session_busy", "Session is busy")
		return
	}
	if mobile && err != nil {
		api.deletionAccepted(w, r, ownerID, operationID, err)
		return
	}
	if errors.Is(err, session.ErrOperationPending) {
		record, loadErr := api.service.Get(r.Context(), ownerID, r.PathValue("id"))
		if loadErr != nil {
			writeAPIError(w, http.StatusServiceUnavailable, "deletion_unavailable", "Deletion was accepted but its status could not be loaded")
			return
		}
		w.Header().Set("Location", "/v1/sessions/"+record.ID)
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusAccepted, map[string]any{"session": record})
		return
	}
	if err != nil {
		logRequestError(r, "delete session", err)
		writeAPIError(w, http.StatusServiceUnavailable, "deletion_unavailable", "Session could not be deleted")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deletionAccepted answers a device's deletion that neither finished nor
// was refused. One rule: 202 carries the id of the deletion this request was
// admitted into, and its outcome comes in the workspace stream; the
// session is added when it could be read. An error after admission (the
// wait, a failed read, a lost connection) does not hide the known id.
// Without an id nothing proves the request was applied (a force retry
// that was not confirmed): 503, not 202.
func (api sessionAPI) deletionAccepted(w http.ResponseWriter, r *http.Request, ownerID, operationID string, err error) {
	if operationID == "" {
		if !errors.Is(err, session.ErrOperationPending) {
			logRequestError(r, "delete session", err)
		}
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, http.StatusServiceUnavailable, "deletion_unavailable", "Could not confirm deletion")
		return
	}
	if !errors.Is(err, session.ErrOperationPending) && r.Context().Err() == nil {
		logRequestError(r, "observe accepted session deletion", err)
	}
	answer := map[string]any{"deletion_operation_id": operationID}
	if record, loadErr := api.service.Get(r.Context(), ownerID, r.PathValue("id")); loadErr == nil {
		answer["session"] = mobileview.FromSession(record, true)
		w.Header().Set("Location", "/v1/sessions/"+record.ID)
	}
	writeJSON(w, http.StatusAccepted, answer)
}

type sessionHandler func(http.ResponseWriter, *http.Request, string)

type requestAuthKindKey struct{}

const (
	authBrowser = "browser_cookie"
	authService = "service_bearer"
)

func requestAuthKind(ctx context.Context) string {
	kind, _ := ctx.Value(requestAuthKindKey{}).(string)
	return kind
}

func sandboxCreationOrigin(ctx context.Context) session.CreationOrigin {
	switch requestAuthKind(ctx) {
	case authBrowser, authMobile:
		return session.CreationOriginWeb
	case authService:
		return session.CreationOriginAPI
	default:
		return ""
	}
}

func (api sessionAPI) authorize(scope string, next sessionHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A mobile request was authenticated by mobileGate; its principal comes
		// only from the context, and service-token scopes do not apply to it.
		switch principal, call := mobileCaller(r); call {
		case mobileCallVerified:
			next(w, r, principal.Owner.ID)
			return
		case mobileCallInconsistent:
			refuseInconsistentMobile(w, r)
			return
		}
		if authorization := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(authorization, "Bearer ") {
			if _, cookieErr := r.Cookie(auth.SessionCookieName); cookieErr == nil {
				writeAPIError(w, http.StatusBadRequest, "ambiguous_credentials", "Use either a browser session or a bearer token")
				return
			}
			if _, err := api.auth.service.AuthenticateService(r.Context(), strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer ")), scope); err != nil {
				writeAPIError(w, http.StatusUnauthorized, "unauthorized", "Valid service credentials are required")
				return
			}
			next(w, r.WithContext(context.WithValue(r.Context(), requestAuthKindKey{}, authService)), "owner")
			return
		}
		principal, err := api.auth.service.AuthenticatePrincipal(r.Context(), r)
		if err != nil {
			writePrincipalError(w, err)
			return
		}
		deadline := *principal.SessionExpiry
		if principal.RecheckAt != nil && principal.RecheckAt.Before(deadline) {
			deadline = *principal.RecheckAt
		}
		requestCtx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		next(w, r.WithContext(context.WithValue(requestCtx, requestAuthKindKey{}, authBrowser)), principal.Owner.ID)
	}
}

func (api sessionAPI) writeOriginAllowed(w http.ResponseWriter, r *http.Request) bool {
	// A device has no Origin; it is let through on the gate's proof of the
	// mobile kind in the request context, never on a missing header.
	if _, call := mobileCaller(r); call == mobileCallVerified {
		return true
	}
	if requestAuthKind(r.Context()) == authService || api.auth.validOrigin(r) {
		return true
	}
	writeAPIError(w, http.StatusForbidden, "origin_forbidden", "Request origin is not trusted")
	return false
}

func (api sessionAPI) list(w http.ResponseWriter, r *http.Request, ownerID string) {
	records, err := api.service.List(r.Context(), ownerID)
	if err != nil {
		logRequestError(r, "list sessions", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "Could not list sessions")
		return
	}
	if records == nil {
		records = []session.Record{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessionsForCaller(r, records)})
}

func (api sessionAPI) get(w http.ResponseWriter, r *http.Request, ownerID string) {
	record, err := api.service.Get(r.Context(), ownerID, r.PathValue("id"))
	if errors.Is(err, session.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Session not found")
		return
	}
	if err != nil {
		logRequestError(r, "load session", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "Could not load session")
		return
	}
	if _, call := mobileCaller(r); call == mobileCallVerified {
		writeJSON(w, http.StatusOK, map[string]any{"session": mobileview.DetailedSession(record, true)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": record})
}

func readSessionCreation(w http.ResponseWriter, r *http.Request, ownerID string) (session.CreateRequest, bool) {
	var input struct {
		ProfileID       string                         `json:"profile_id"`
		ProfileRevision int64                          `json:"profile_revision"`
		ReleaseID       string                         `json:"release_id,omitempty"`
		AgentFullAccess bool                           `json:"agent_full_access"`
		RepositoryID    string                         `json:"repository_id"`
		Capabilities    []string                       `json:"capabilities"`
		InitialTerminal *session.InitialTerminalIntent `json:"initial_terminal"`
		LaunchMode      string                         `json:"launch_mode"`
		TaskDescription string                         `json:"task_description"`
		AgentSelection  *session.AgentSelection        `json:"agent_selection"`
		RecapEnabled    *bool                          `json:"recap_enabled"`

		Checkout                      *session.Checkout `json:"checkout"`
		RepositoryOrigin              string            `json:"repository_origin"`
		ExcludeFromRecentRepositories bool              `json:"exclude_from_recent_repositories"`
	}
	if !decodeJSON(w, r, &input) {
		return session.CreateRequest{}, false
	}
	return session.CreateRequest{TaskDescription: input.TaskDescription, OwnerID: ownerID, RepositoryID: input.RepositoryID, Checkout: input.Checkout, RepositoryOrigin: input.RepositoryOrigin, ExcludeFromRecentRepositories: input.ExcludeFromRecentRepositories, Capabilities: input.Capabilities, IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key")), InitialTerminal: input.InitialTerminal, ProfileID: input.ProfileID, ProfileRevision: input.ProfileRevision, ReleaseID: input.ReleaseID, AgentFullAccess: input.AgentFullAccess, LaunchMode: input.LaunchMode, AgentSelection: input.AgentSelection, RecapEnabled: input.RecapEnabled, CreationOrigin: sandboxCreationOrigin(r.Context())}, true
}

func (api sessionAPI) resolveCreation(w http.ResponseWriter, r *http.Request, ownerID string) {
	if !api.writeOriginAllowed(w, r) {
		return
	}
	input, ok := readSessionCreation(w, r, ownerID)
	if !ok {
		return
	}
	record, err := api.service.ResolveCreation(r.Context(), input)
	outcome, reason := "accepted", ""
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]any{"outcome": outcome, "session": record})
	case errors.Is(err, session.ErrCreationNotAdmitted):
		outcome = "not_admitted"
		writeJSON(w, http.StatusOK, map[string]string{"outcome": outcome})
	case errors.Is(err, session.ErrInvalidInput):
		outcome, reason = "rejected", "invalid_request"
		writeAPIError(w, http.StatusBadRequest, reason, "Session request is invalid")
	default:
		outcome, reason = "unknown", "creation_resolution_unavailable"
		writeAPIError(w, http.StatusServiceUnavailable, reason, "Repeat resolution with the original key and request")
	}
	if logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger); ok {
		logger.Info("Session creation resolution", "event", "session_creation_resolution", "operation", "resolve_creation", "outcome", outcome, "reason_code", reason)
	}
}

func (api sessionAPI) create(w http.ResponseWriter, r *http.Request, ownerID string) {
	input, ok := readSessionCreation(w, r, ownerID)
	if !ok {
		return
	}
	record, err := api.service.Create(r.Context(), input)
	if err != nil {
		writeSessionCreateError(w, r, err)
		return
	}
	if api.workspace != nil {
		api.workspace.Invalidate(ownerID)
	}
	status := http.StatusCreated
	if record.Status == session.StateProvisioning {
		status = http.StatusAccepted
		w.Header().Set("Location", "/v1/sessions/"+record.ID)
		w.Header().Set("Retry-After", "1")
	}
	writeJSON(w, status, map[string]any{"session": record})
}

func writeAgentLaunchError(w http.ResponseWriter, err error) bool {
	var readiness *appRuntime.AgentLaunchError
	if !errors.As(err, &readiness) {
		return false
	}
	status := http.StatusConflict
	if readiness.Temporary() {
		status = http.StatusServiceUnavailable
		seconds := int(readiness.RetryAfter.Round(time.Second) / time.Second)
		if seconds < 1 {
			seconds = 5
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
	}
	writeJSON(w, status, map[string]any{"error": map[string]string{
		"code": readiness.ErrorCode(), "message": readiness.Message(), "reason": readiness.Reason,
	}})
	return true
}

// writeUnsupportedSelection reports a model or effort outside the V1 catalog
// with a stable code and a message that names the rejected value.
func writeUnsupportedSelection(w http.ResponseWriter, err error) bool {
	var unsupported *session.UnsupportedSelectionError
	if !errors.As(err, &unsupported) {
		return false
	}
	writeAPIError(w, http.StatusBadRequest, "unsupported_agent_selection", unsupported.Error())
	return true
}

func sessionCreateErrorStatus(err error) int {
	if errors.Is(err, tools.ErrPreparationCapacity) {
		return http.StatusTooManyRequests
	}
	if errors.Is(err, session.ErrInvalidInput) || errors.Is(err, session.ErrToolUnavailable) {
		return http.StatusBadRequest
	}
	return http.StatusServiceUnavailable
}

// writeSessionCreateError maps sandbox creation failures; pair creation
// reuses it so both APIs report the same codes. A device gets the same
// codes, with the profile and session in their mobile views and no free
// text of V1's.
func writeSessionCreateError(w http.ResponseWriter, r *http.Request, err error) {
	_, call := mobileCaller(r)
	mobile := call == mobileCallVerified
	if errors.Is(err, session.ErrCreationNotAdmitted) {
		writeAPIError(w, http.StatusConflict, "creation_not_admitted", "This creation key was permanently closed")
		return
	}
	if writeUnsupportedSelection(w, err) {
		return
	}
	if errors.Is(err, environment.ErrProfileNotFound) {
		writeAPIError(w, http.StatusNotFound, "profile_not_found", "Environment profile was not found")
		return
	}
	if errors.Is(err, environment.ErrReleaseConflict) {
		writeAPIError(w, http.StatusConflict, "environment_release_conflict", "Environment release changed before admission")
		return
	}
	if errors.Is(err, environment.ErrProfileConflict) {
		writeAPIError(w, http.StatusConflict, "profile_revision_conflict", "Environment profile changed; reload its current revision")
		return
	}
	switch appRuntime.ProvisioningReason(err) {
	case "local_image_missing":
		writeAPIError(w, http.StatusConflict, "local_image_missing", "Prepared image is no longer available. Retry preparing this profile before creating a sandbox.")
		return
	case "engine_mismatch", "image_identity_mismatch", "image_platform_mismatch":
		writeAPIError(w, http.StatusServiceUnavailable, appRuntime.ProvisioningReason(err), "Prepared image does not match the Docker installation. Repair the installation and prepare this profile again.")
		return
	}
	var environmentError *session.EnvironmentPreparationError
	if errors.As(err, &environmentError) {
		code, status := "environment_preparing", http.StatusConflict
		if environmentError.Profile.Status == "failed" {
			code = "environment_failed"
		}
		if mobile {
			writeJSON(w, status, mobileEnvironmentRefusal(code, environmentError.Profile))
			return
		}
		writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": environmentError.Error()}, "profile": environmentError.Profile})
		return
	}
	var launch *appRuntime.AgentLaunchError
	if mobile && errors.As(err, &launch) {
		device := *launch
		device.Reason = mobileview.Code(launch.Reason)
		writeAgentLaunchError(w, &device)
		return
	}
	if writeAgentLaunchError(w, err) {
		return
	}
	var limitError *session.SandboxLimitError
	if errors.As(err, &limitError) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
			"code": "sandbox_limit_reached", "message": "Sandbox limit reached", "limit": limitError.Limit,
		}})
		return
	}
	var creationConflict *session.CreationConflictError
	if errors.As(err, &creationConflict) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   map[string]string{"code": creationConflict.Code, "message": "Session creation cannot be resumed"},
			"session": sessionForCaller(r, creationConflict.Session),
		})
		return
	}
	if errors.Is(err, appRuntime.ErrRuntimeCapabilityUnavailable) {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_capability_unavailable", "Docker installation capabilities are unavailable; repair the installation before creating a sandbox")
		return
	}
	var provisioningError *session.ProvisioningError
	if errors.As(err, &provisioningError) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":   map[string]string{"code": "provisioning_failed", "message": "Session provisioning failed and requires operator action"},
			"session": sessionForCaller(r, provisioningError.Session),
		})
		return
	}
	switch sessionCreateErrorStatus(err) {
	case http.StatusBadRequest:
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Session request is invalid")
	case http.StatusTooManyRequests:
		w.Header().Set("Retry-After", "5")
		writeAPIError(w, http.StatusTooManyRequests, "preparation_capacity", "Tool image preparation queue is full")
	default:
		logRequestError(r, "provision session", err)
		writeAPIError(w, http.StatusServiceUnavailable, "provisioning_unavailable", "Session could not be provisioned")
	}
}

// mobileEnvironmentRefusal is a device's refusal while the profile is not
// ready: the profile as a device reads it, and a message without the
// failure text, which can quote the build's output.
func mobileEnvironmentRefusal(code string, profile environment.Profile) map[string]any {
	message := "Environment profile is preparing"
	if code == "environment_failed" {
		message = "Environment profile preparation failed"
	}
	body := map[string]any{"error": map[string]string{"code": code, "message": message}}
	if mobileview.Visible(profile) {
		body["profile"] = mobileview.FromProfile(profile)
	}
	return body
}
