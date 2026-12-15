package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/koltsovdev/pandbox/internal/auth"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

const terminalSubprotocol = "pandbox.terminal.v2"

type terminalAPI struct {
	service              *terminal.Service
	sessions             sessionAPI
	workspace            *workspace.Manager
	terminalPingInterval time.Duration
	terminalPingTimeout  time.Duration
	terminalPing         func(context.Context, *websocket.Conn) error
}

func (api terminalAPI) pingPolicy() (time.Duration, time.Duration, func(context.Context, *websocket.Conn) error) {
	interval, timeout := api.terminalPingInterval, api.terminalPingTimeout
	if interval <= 0 {
		interval = 10 * time.Second
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ping := api.terminalPing
	if ping == nil {
		ping = func(ctx context.Context, connection *websocket.Conn) error { return connection.Ping(ctx) }
	}
	return interval, timeout, ping
}

func (api terminalAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/sessions/{id}/terminals", api.sessions.authorize("terminals:read", api.list))
	mux.HandleFunc("POST /v1/sessions/{id}/terminals", api.sessions.authorize("terminals:write", api.open))
	mux.HandleFunc("GET /v1/terminals/{id}", api.sessions.authorize("terminals:read", api.get))
	mux.HandleFunc("PATCH /v1/terminals/{id}", api.sessions.authorize("terminals:write", api.rename))
	mux.HandleFunc("DELETE /v1/terminals/{id}", api.sessions.authorize("terminals:write", api.close))
	mux.HandleFunc("POST /v1/sessions/{id}/close", api.sessions.authorize("sessions:write", api.closeHeadless))
	mux.HandleFunc("POST /v1/sessions/{id}/close-answers", api.sessions.authorize("sessions:write", api.answerClose))
	mux.HandleFunc("GET /v1/terminals/{id}/attach", api.attach)
	mux.HandleFunc("POST /v1/terminals/{id}/attachments", api.prepareAttachment)
	mux.HandleFunc("POST /v1/terminals/{id}/terminate", api.sessions.authorize("terminals:write", api.terminate))
}

func (api terminalAPI) prepareAttachment(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ClientSessionID         string `json:"client_session_id"`
		Generation              int64  `json:"generation"`
		RuntimeIncarnation      string `json:"runtime_incarnation"`
		DesiredAccess           string `json:"desired_access"`
		ExpectedControllerEpoch int64  `json:"expected_controller_epoch"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	access := "control"
	if input.DesiredAccess == "observe" {
		access = "observe"
	}
	ownerID, _, _, authErr := api.authorizeAttachment(r, access)
	if authErr != nil {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "Valid terminal credentials are required")
		return
	}
	if !api.loginTerminalBrowserAuthorized(r, ownerID, r.PathValue("id")) {
		writeAPIError(w, http.StatusForbidden, "terminal_forbidden", "This terminal is not available to the current session")
		return
	}
	operationID := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	record, err := api.service.PrepareAttachment(r.Context(), ownerID, r.PathValue("id"), input.ClientSessionID, operationID, input.DesiredAccess, input.Generation, input.RuntimeIncarnation, input.ExpectedControllerEpoch)
	if errors.Is(err, terminal.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Tab not found")
		return
	}
	if err != nil {
		var agentErr *appRuntime.AgentError
		if errors.Is(err, terminal.ErrConflict) || errors.As(err, &agentErr) {
			writeAPIError(w, http.StatusConflict, "attachment_conflict", "Attachment intent does not match the current Tab")
			return
		}
		logRequestError(r, "prepare terminal attachment", err)
		writeAPIError(w, http.StatusServiceUnavailable, "terminal_unavailable", "Attachment intent could not be prepared")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"attachment": map[string]any{"id": operationID, "terminal_id": record.ID, "generation": record.Generation, "runtime_incarnation": record.RuntimeIncarnation, "client_session_id": input.ClientSessionID, "desired_access": input.DesiredAccess, "expected_controller_epoch": input.ExpectedControllerEpoch, "expires_in": 60}})
}

func (api terminalAPI) list(w http.ResponseWriter, r *http.Request, ownerID string) {
	includeClosed := r.URL.Query().Get("include_closed") == "true"
	pageSize := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, parseErr := strconv.Atoi(raw)
		if parseErr != nil || parsed < 1 || parsed > 100 {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "limit must be between 1 and 100")
			return
		}
		pageSize = parsed
	}
	visible, nextCursor, err := api.service.ListPage(r.Context(), ownerID, r.PathValue("id"), r.URL.Query().Get("cursor"), pageSize, includeClosed)
	if errors.Is(err, terminal.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Sandbox not found")
		return
	}
	if errors.Is(err, terminal.ErrConflict) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "cursor is invalid")
		return
	}
	if err != nil {
		logRequestError(r, "list terminals", err)
		writeAPIError(w, http.StatusServiceUnavailable, "terminal_unavailable", "Tabs could not be loaded")
		return
	}
	limit, limitErr := api.service.Limit(r.Context(), ownerID, r.PathValue("id"))
	if limitErr != nil {
		logRequestError(r, "load terminal limit", limitErr)
		writeAPIError(w, http.StatusServiceUnavailable, "terminal_unavailable", "Tab capacity could not be loaded")
		return
	}
	if visible == nil {
		visible = []terminal.Record{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"terminals": visible, "terminal_limit": limit, "next_cursor": nextCursor})
}

func (api terminalAPI) open(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		Title        string   `json:"title"`
		Argv         []string `json:"argv"`
		WorkingDir   string   `json:"working_dir"`
		Environment  []string `json:"environment"`
		Columns      uint     `json:"columns"`
		Rows         uint     `json:"rows"`
		LaunchKind   string   `json:"launch_kind"`
		RecapEnabled *bool    `json:"recap_enabled"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	record, err := api.service.Open(r.Context(), terminal.OpenRequest{OwnerID: ownerID, SessionID: r.PathValue("id"), OperationID: strings.TrimSpace(r.Header.Get("Idempotency-Key")), Title: input.Title, LaunchKind: input.LaunchKind, Argv: input.Argv, WorkingDir: input.WorkingDir, Environment: input.Environment, Columns: input.Columns, Rows: input.Rows, RecapEnabled: input.RecapEnabled})
	if terminal.IsOpenRejectedBeforeAcceptance(err) {
		if api.workspace != nil {
			api.workspace.Invalidate(ownerID)
		}
		code, message := record.OpenErrorCode, record.OpenErrorMessage
		if code == "" {
			code, message = "terminal_conflict", "Terminal cannot be opened in its current state"
		}
		payload := map[string]string{"code": code, "message": message, "operation_outcome": appRuntime.AgentAcceptanceRejectedBeforeAcceptance}
		if record.OpenErrorReason != "" {
			payload["reason"] = record.OpenErrorReason
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": payload})
		return
	}
	if writeAgentLaunchError(w, err) {
		return
	}
	if errors.Is(err, terminal.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Session not found")
		return
	}
	if api.workspace != nil {
		api.workspace.Invalidate(ownerID)
	}
	if errors.Is(err, terminal.ErrHeadlessSandbox) {
		writeAPIError(w, http.StatusConflict, "headless_terminal_forbidden", "Headless sandboxes do not create terminals")
		return
	}
	if errors.Is(err, terminal.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "terminal_conflict", "Terminal cannot be opened in its current state")
		return
	}
	if errors.Is(err, terminal.ErrUnsupportedRuntime) {
		writeAPIError(w, http.StatusConflict, "runtime_contract_mismatch", "The sandbox runtime does not match the current terminal contract")
		return
	}
	var agentErr *appRuntime.AgentError
	if errors.As(err, &agentErr) && agentErr.Acceptance == appRuntime.AgentAcceptanceRejectedBeforeAcceptance {
		writeTerminalOperationError(w, http.StatusConflict, agentErr.Code, agentErr.Message, agentErr.Acceptance)
		return
	}
	if err != nil {
		logRequestError(r, "open terminal", err)
		writeAPIError(w, http.StatusServiceUnavailable, "terminal_unavailable", "Terminal could not be opened")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"terminal": record})
}

func writeTerminalOperationError(w http.ResponseWriter, status int, code, message, outcome string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{
		"code":              code,
		"message":           message,
		"operation_outcome": outcome,
	}})
}

func (api terminalAPI) rename(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		Title *string `json:"title"`
		recapPatch
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Enabled != nil || input.Revision != nil {
		if !api.sessions.writeOriginAllowed(w, r) {
			return
		}
		if input.Title != nil || !input.valid() {
			writeInvalidRecapPatch(w)
			return
		}
		record, err := api.service.SetRecapEnabled(r.Context(), ownerID, r.PathValue("id"), *input.Revision, *input.Enabled)
		writeRecapUpdate(w, r, "terminal", record, err)
		return
	}
	title := ""
	if input.Title != nil {
		title = *input.Title
	}
	record, err := api.service.Rename(r.Context(), ownerID, r.PathValue("id"), title)
	if errors.Is(err, terminal.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Tab not found")
		return
	}
	if api.workspace != nil {
		api.workspace.Invalidate(ownerID)
	}
	if errors.Is(err, terminal.ErrConflict) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Tab title is invalid")
		return
	}
	if err != nil {
		logRequestError(r, "rename terminal", err)
		writeAPIError(w, http.StatusServiceUnavailable, "terminal_unavailable", "Tab could not be renamed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"terminal": record})
}

func (api terminalAPI) close(w http.ResponseWriter, r *http.Request, ownerID string) {
	force := r.URL.Query().Get("force")
	if force != "" && force != "true" && force != "false" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid force close flag")
		return
	}
	record, operation, err := api.service.CloseTab(r.Context(), ownerID, r.PathValue("id"), strings.TrimSpace(r.Header.Get("Idempotency-Key")), force == "true")
	if errors.Is(err, terminal.ErrInvalidCloseRequest) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "A valid close idempotency key is required")
		return
	}
	if errors.Is(err, terminal.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Tab not found")
		return
	}
	if api.workspace != nil {
		api.workspace.Invalidate(ownerID)
	}
	if errors.Is(err, terminal.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "terminal_conflict", "Tab cannot be closed in its current state")
		return
	}
	if err != nil {
		logRequestError(r, "close terminal", err)
		writeAPIError(w, http.StatusServiceUnavailable, "terminal_unavailable", "Tab could not be closed")
		return
	}
	status := http.StatusAccepted
	if record.ClosedAt != nil && !operation.State.Pending() {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"terminal": record, "close": operation})
}

func (api terminalAPI) get(w http.ResponseWriter, r *http.Request, ownerID string) {
	record, err := api.service.Get(r.Context(), ownerID, r.PathValue("id"))
	if errors.Is(err, terminal.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Terminal not found")
		return
	}
	if err != nil {
		logRequestError(r, "load terminal", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "Could not load terminal")
		return
	}
	if record.EffectivePurpose() == terminal.PurposeCodexLogin && !api.loginTerminalBrowserAuthorized(r, ownerID, record.ID) {
		writeAPIError(w, http.StatusForbidden, "terminal_forbidden", "This terminal is not available to the current session")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"terminal": record})
}

func (api terminalAPI) terminate(w http.ResponseWriter, r *http.Request, ownerID string) {
	current, _ := api.service.Get(r.Context(), ownerID, r.PathValue("id"))
	record, err := api.service.Terminate(r.Context(), ownerID, r.PathValue("id"), strings.TrimSpace(r.Header.Get("Idempotency-Key")))
	if errors.Is(err, terminal.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Terminal not found")
		return
	}
	if api.workspace != nil {
		api.workspace.Invalidate(ownerID)
	}
	if errors.Is(err, terminal.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "terminal_conflict", "Terminal cannot be terminated in its current state")
		return
	}
	if err != nil {
		logRequestError(r, "terminate terminal", err)
		writeAPIError(w, http.StatusServiceUnavailable, "terminal_unavailable", "Terminal could not be terminated")
		return
	}
	status := http.StatusAccepted
	if current.State == terminal.StateEnded {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"terminal": record})
}

func (api terminalAPI) attach(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(r.Header.Get("Authorization")) == "" && !api.sessions.auth.validOrigin(r) {
		writeAPIError(w, http.StatusForbidden, "origin_forbidden", "WebSocket origin is not trusted")
		return
	}
	if !containsProtocol(r.Header.Get("Sec-WebSocket-Protocol"), terminalSubprotocol) {
		w.Header().Set("Sec-WebSocket-Protocol", terminalSubprotocol)
		writeAPIError(w, http.StatusUpgradeRequired, "terminal_client_upgrade_required", "Terminal client must use pandbox.terminal.v2")
		return
	}
	clientID := strings.TrimSpace(r.URL.Query().Get("client_id"))
	intent := strings.TrimSpace(r.URL.Query().Get("intent"))
	access := strings.TrimSpace(r.URL.Query().Get("access"))
	controlOperationID := strings.TrimSpace(r.URL.Query().Get("control_operation_id"))
	desiredAccess := strings.TrimSpace(r.URL.Query().Get("desired_access"))
	expectedEpoch, _ := strconv.ParseInt(r.URL.Query().Get("expected_controller_epoch"), 10, 64)
	newIntent := controlOperationID != ""
	if clientID == "" || (!newIntent && intent != "attach" && intent != "resume") || (newIntent && desiredAccess != "observe" && desiredAccess != "acquire_or_resume" && desiredAccess != "takeover") || (access != "observe" && access != "control") {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "client_id, intent, and access are required")
		return
	}
	ownerID, revalidate, authDeadline, err := api.authorizeAttachment(r, access)
	if err != nil {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "Valid terminal credentials are required")
		return
	}
	if !api.loginTerminalBrowserAuthorized(r, ownerID, r.PathValue("id")) {
		writeAPIError(w, http.StatusForbidden, "terminal_forbidden", "This terminal is not available to the current session")
		return
	}
	attachmentID := appRuntime.NewRequestID("attachment")
	agentIntent := intent
	if newIntent {
		agentIntent = "resume"
	}
	if access == "observe" {
		agentIntent = "observe"
	}
	bridge, record, err := api.service.AttachWithIntent(r.Context(), ownerID, r.PathValue("id"), attachmentID, clientID, agentIntent, controlOperationID, desiredAccess, expectedEpoch)
	if errors.Is(err, terminal.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Terminal not found")
		return
	}
	if err != nil {
		logRequestError(r, "attach terminal", err)
		writeAPIError(w, http.StatusConflict, "terminal_unavailable", "Terminal could not be attached")
		return
	}
	connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{terminalSubprotocol}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		bridge.Close()
		return
	}
	defer connection.CloseNow()
	defer bridge.Close()
	connection.SetReadLimit(128 << 10)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	errCh := make(chan error, 3)
	var controllerEpoch atomic.Int64
	controllerEpoch.Store(record.ControllerEpoch)
	go func() {
		for {
			var message json.RawMessage
			if receiveErr := bridge.Receive(ctx, &message); receiveErr != nil {
				errCh <- receiveErr
				return
			}
			var metadata struct {
				Terminal struct {
					ControllerEpoch int64 `json:"controller_epoch"`
				} `json:"terminal"`
				ControllerEpoch int64 `json:"controller_epoch"`
			}
			_ = json.Unmarshal(message, &metadata)
			if metadata.Terminal.ControllerEpoch > 0 {
				controllerEpoch.Store(metadata.Terminal.ControllerEpoch)
			}
			if metadata.ControllerEpoch > 0 {
				controllerEpoch.Store(metadata.ControllerEpoch)
			}
			publicMessage := message
			var document map[string]any
			if json.Unmarshal(message, &document) == nil {
				if terminalValue, ok := document["terminal"].(map[string]any); ok {
					terminalValue["session_id"] = record.SessionID
					document["controller"] = terminalValue["controller_id"] == attachmentID
					if status, exists := terminalValue["status"]; exists {
						terminalValue["state"] = status
						delete(terminalValue, "status")
					}
					if encoded, encodeErr := json.Marshal(document); encodeErr == nil {
						publicMessage = encoded
					}
				}
			}
			if writeErr := connection.Write(ctx, websocket.MessageText, publicMessage); writeErr != nil {
				errCh <- writeErr
				return
			}
		}
	}()
	go func() {
		pingInterval, pingTimeout, ping := api.pingPolicy()
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				pingCtx, pingCancel := context.WithTimeout(ctx, pingTimeout)
				pingErr := ping(pingCtx, connection)
				pingCancel()
				if pingErr != nil {
					select {
					case errCh <- pingErr:
					case <-ctx.Done():
					}
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		for {
			kind, value, readErr := connection.Read(ctx)
			if readErr != nil {
				errCh <- readErr
				return
			}
			if access != "control" {
				errCh <- errors.New("read-only terminal attachment sent a mutation")
				return
			}
			message := map[string]any{"request_id": appRuntime.NewRequestID("terminal-client"), "runtime_incarnation": record.RuntimeIncarnation, "terminal_id": record.ID, "generation": record.Generation, "attachment_id": attachmentID}
			if kind == websocket.MessageBinary {
				message["type"] = "terminal.input"
				message["controller_epoch"] = controllerEpoch.Load()
				message["data"] = base64.StdEncoding.EncodeToString(value)
			} else {
				var control struct {
					Type    string `json:"type"`
					Columns uint   `json:"columns"`
					Rows    uint   `json:"rows"`
					Focused *bool  `json:"focused"`
				}
				if json.Unmarshal(value, &control) != nil {
					errCh <- errors.New("invalid terminal control frame")
					return
				}
				switch control.Type {
				case "resize":
					message["type"] = "terminal.resize"
					message["controller_epoch"] = controllerEpoch.Load()
					message["cols"] = control.Columns
					message["rows"] = control.Rows
				case "focus":
					if control.Focused == nil {
						errCh <- errors.New("terminal focus value is required")
						return
					}
					message["type"] = "terminal.focus"
					message["controller_epoch"] = controllerEpoch.Load()
					message["focused"] = *control.Focused
				default:
					errCh <- errors.New("unsupported terminal control frame")
					return
				}
			}
			if sendErr := bridge.Send(ctx, message); sendErr != nil {
				errCh <- sendErr
				return
			}
		}
	}()
	authentication := time.NewTicker(2 * time.Second)
	defer authentication.Stop()
	var deadline <-chan time.Time
	var deadlineTimer *time.Timer
	if !authDeadline.IsZero() {
		delay := time.Until(authDeadline)
		if delay < 0 {
			delay = 0
		}
		deadlineTimer = time.NewTimer(delay)
		deadline = deadlineTimer.C
		defer deadlineTimer.Stop()
	}
	for {
		select {
		case err := <-errCh:
			if err != nil && !errors.Is(err, io.EOF) {
				logRequestError(r, "terminal transport detached", err)
			}
			_ = connection.Close(websocket.StatusNormalClosure, "terminal detached")
			return
		case <-authentication.C:
			if authErr := revalidate(ctx); authErr != nil {
				_ = connection.Close(websocket.StatusPolicyViolation, "terminal access expired")
				return
			}
		case <-deadline:
			_ = connection.Close(websocket.StatusPolicyViolation, "terminal access expired")
			return
		case <-ctx.Done():
			return
		}
	}
}

func (api terminalAPI) authorizeAttachment(r *http.Request, access string) (string, func(context.Context) error, time.Time, error) {
	requiredScope := "terminals:read"
	if access == "control" {
		requiredScope = "terminals:write"
	}
	if authorization := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(authorization, "Bearer ") {
		if _, cookieErr := r.Cookie(auth.SessionCookieName); cookieErr == nil {
			return "", nil, time.Time{}, errors.New("ambiguous browser and bearer credentials")
		}
		rawToken := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer "))
		if _, err := api.sessions.auth.service.AuthenticateService(r.Context(), rawToken, requiredScope); err != nil {
			return "", nil, time.Time{}, err
		}
		return "owner", func(ctx context.Context) error {
			_, err := api.sessions.auth.service.AuthenticateService(ctx, rawToken, requiredScope)
			return err
		}, time.Time{}, nil
	}
	principal, err := api.sessions.auth.service.AuthenticatePrincipal(r.Context(), r)
	if err != nil {
		return "", nil, time.Time{}, err
	}
	deadline := *principal.SessionExpiry
	if principal.RecheckAt != nil && principal.RecheckAt.Before(deadline) {
		deadline = *principal.RecheckAt
	}
	return principal.Owner.ID, func(ctx context.Context) error {
		_, err := api.sessions.auth.service.AuthenticateRequest(ctx, r)
		return err
	}, deadline, nil
}

func (api terminalAPI) loginTerminalBrowserAuthorized(r *http.Request, ownerID, terminalID string) bool {
	record, err := api.service.Get(r.Context(), ownerID, terminalID)
	if err != nil || record.EffectivePurpose() != terminal.PurposeCodexLogin {
		return err == nil
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		return false
	}
	_, err = api.service.AuthorizeTarget(r.Context(), ownerID, terminalID)
	return err == nil
}

func containsProtocol(header, expected string) bool {
	for _, value := range strings.Split(header, ",") {
		if strings.TrimSpace(value) == expected {
			return true
		}
	}
	return false
}

func (api terminalAPI) closeHeadless(w http.ResponseWriter, r *http.Request, ownerID string) {
	operation, err := api.service.CloseHeadless(r.Context(), ownerID, r.PathValue("id"), strings.TrimSpace(r.Header.Get("Idempotency-Key")))
	api.writeCloseOperation(w, r, ownerID, operation, err)
}
func (api terminalAPI) answerClose(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		OperationID string `json:"operation_id"`
		Answer      string `json:"answer"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	operation, err := api.service.AnswerClose(r.Context(), ownerID, r.PathValue("id"), input.OperationID, input.Answer)
	api.writeCloseOperation(w, r, ownerID, operation, err)
}
func (api terminalAPI) writeCloseOperation(w http.ResponseWriter, r *http.Request, ownerID string, operation terminal.CloseOperation, err error) {
	if api.workspace != nil {
		api.workspace.Invalidate(ownerID)
	}
	switch {
	case errors.Is(err, terminal.ErrInvalidCloseRequest):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "A valid close operation and offered answer are required")
	case errors.Is(err, terminal.ErrHeadlessCloseRequired):
		writeAPIError(w, http.StatusBadRequest, "headless_close_required", "Only headless sandboxes support session close")
	case errors.Is(err, terminal.ErrNotFound), errors.Is(err, session.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "Close operation not found")
	case errors.Is(err, terminal.ErrConflict):
		writeAPIError(w, http.StatusConflict, "close_conflict", "The sandbox changed; close it again")
	case err != nil:
		logRequestError(r, "close sandbox", err)
		writeAPIError(w, http.StatusServiceUnavailable, "close_unavailable", "Sandbox close failed; retry the same operation")
	default:
		status := http.StatusOK
		if operation.State.Pending() {
			status = http.StatusAccepted
		}
		writeJSON(w, status, map[string]any{"close": operation})
	}
}
