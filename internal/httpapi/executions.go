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

	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type executionAPI struct {
	service  *execution.Service
	sessions sessionAPI
}

func (api executionAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/sessions/{id}/executions", api.sessions.authorize("executions:write", api.create))
	mux.HandleFunc("GET /v1/sessions/{id}/executions", api.sessions.authorize("executions:read", api.list))
	mux.HandleFunc("GET /v1/executions/{id}", api.sessions.authorize("executions:read", api.get))
	mux.HandleFunc("POST /v1/executions/{id}/cancel", api.sessions.authorize("executions:write", api.cancel))
	mux.HandleFunc("GET /v1/executions/{id}/stream", api.sessions.authorize("executions:read", api.stream))
}

func (api executionAPI) create(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		Agent          *execution.AgentAnnotation `json:"agent,omitempty"`
		Argv           []string                   `json:"argv"`
		WorkingDir     string                     `json:"working_dir"`
		Environment    []string                   `json:"environment"`
		AcceptedAt     *time.Time                 `json:"accepted_at"`
		DeadlineAt     *time.Time                 `json:"deadline_at"`
		PolicyRevision string                     `json:"policy_revision"`
		TimeoutSeconds *int64                     `json:"timeout_seconds"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	var timeout time.Duration
	if input.TimeoutSeconds != nil {
		if *input.TimeoutSeconds < 1 || *input.TimeoutSeconds > 86400 {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "Execution timeout must be between 1 and 86400 seconds")
			return
		}
		timeout = time.Duration(*input.TimeoutSeconds) * time.Second
	}
	record, err := api.service.Create(r.Context(), execution.CreateRequest{Agent: input.Agent, OwnerID: ownerID, SessionID: r.PathValue("id"), IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key")), Argv: input.Argv, WorkingDir: input.WorkingDir, Environment: input.Environment, Timeout: timeout, AcceptedAt: input.AcceptedAt, DeadlineAt: input.DeadlineAt, PolicyRevision: input.PolicyRevision})
	if err != nil {
		if errors.Is(err, execution.ErrInvalidInput) {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "Execution request is invalid")
		} else if errors.Is(err, execution.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "not_found", "Session not found")
		} else if errors.Is(err, execution.ErrCapacity) {
			writeAPIError(w, http.StatusTooManyRequests, "execution_capacity", "Execution capacity is currently full")
		} else if errors.Is(err, execution.ErrUnsupportedRuntime) || errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired) {
			writeAPIError(w, http.StatusConflict, "runtime_upgrade_required", "Upgrade the sandbox runtime before starting a bounded execution")
		} else {
			logRequestError(r, "create execution", err)
			writeAPIError(w, http.StatusServiceUnavailable, "execution_unavailable", "Execution could not be started")
		}
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"execution": record})
}

func (api executionAPI) list(w http.ResponseWriter, r *http.Request, ownerID string) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	page, err := api.service.List(r.Context(), ownerID, r.PathValue("id"), strings.TrimSpace(r.URL.Query().Get("cursor")), limit)
	if errors.Is(err, execution.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Session not found")
		return
	}
	if errors.Is(err, execution.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Execution cursor or limit is invalid")
		return
	}
	if err != nil {
		logRequestError(r, "list executions", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Executions could not be loaded")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (api executionAPI) get(w http.ResponseWriter, r *http.Request, ownerID string) {
	record, err := api.service.Get(r.Context(), ownerID, r.PathValue("id"))
	if errors.Is(err, execution.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Execution not found")
		return
	}
	if err != nil {
		logRequestError(r, "load execution", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Execution could not be loaded")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"execution": record})
}

func (api executionAPI) cancel(w http.ResponseWriter, r *http.Request, ownerID string) {
	err := api.service.Cancel(r.Context(), ownerID, r.PathValue("id"))
	if errors.Is(err, execution.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", "Execution not found")
		return
	}
	if errors.Is(err, execution.ErrNotRunning) {
		writeAPIError(w, http.StatusConflict, "not_running", "Execution is not running")
		return
	}
	if err != nil {
		logRequestError(r, "cancel execution", err)
		writeAPIError(w, http.StatusServiceUnavailable, "execution_unavailable", "Execution could not be canceled")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (api executionAPI) stream(w http.ResponseWriter, r *http.Request, ownerID string) {
	var authDeadline <-chan time.Time
	var authTimer *time.Timer
	var revalidate <-chan time.Time
	var authTicker *time.Ticker
	bearer := strings.HasPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	if !bearer {
		principal, authErr := api.sessions.auth.service.AuthenticatePrincipal(r.Context(), r)
		if authErr != nil || principal.SessionExpiry == nil {
			writePrincipalError(w, authErr)
			return
		}
		deadline := *principal.SessionExpiry
		if principal.RecheckAt != nil && principal.RecheckAt.Before(deadline) {
			deadline = *principal.RecheckAt
		}
		authTimer = time.NewTimer(max(time.Until(deadline), 0))
		defer authTimer.Stop()
		authDeadline = authTimer.C
		authTicker = time.NewTicker(2 * time.Second)
		defer authTicker.Stop()
		revalidate = authTicker.C
	}
	if bearer {
		authTicker = time.NewTicker(10 * time.Second)
		defer authTicker.Stop()
		revalidate = authTicker.C
	}
	record, err := api.service.Get(r.Context(), ownerID, r.PathValue("id"))
	if err != nil {
		writeAPIError(w, http.StatusNotFound, "not_found", "Execution not found")
		return
	}
	sequence := uint64(0)
	if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
		sequence, err = strconv.ParseUint(raw, 10, 64)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_cursor", "Execution cursor must be an unsigned integer")
			return
		}
	}
	controller := http.NewResponseController(w)
	started, writeFailed := false, false
	writeFrame := func(kind string, payload any, cursor uint64) error {
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Accel-Buffering", "no")
			started = true
		}
		// Supported by net/http; test recorders may not implement deadlines.
		if err := controller.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		var frame string
		if kind == "output" {
			frame = fmt.Sprintf("id: %d\nevent: output\ndata: %s\n\n", cursor, data)
		} else {
			frame = fmt.Sprintf("event: %s\ndata: %s\n\n", kind, data)
		}
		if _, err = w.Write([]byte(frame)); err == nil {
			err = controller.Flush()
		}
		if err != nil {
			writeFailed = true
		}
		return err
	}
	delivery := executionSSE{api: api, request: r, ownerID: ownerID, id: record.ID, cursor: sequence, write: writeFrame, started: func() bool { return started }, authDeadline: authDeadline, revalidate: revalidate}
	err = delivery.run(r.Context())
	if err == nil || writeFailed || r.Context().Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	failure := &execution.StreamError{ID: record.ID, RuntimeIncarnation: record.RuntimeIncarnation, Code: "source_unavailable", Retryable: true}
	var typed *execution.StreamError
	if errors.As(err, &typed) {
		failure = typed
	} else {
		// The public contract reports only source_unavailable; keep the
		// metadata-only cause in the Manager log for diagnosis.
		logRequestError(r, "execution stream source unavailable", err)
	}
	// Permanent source errors retain their retry contract even before an
	// initial observation. Request cursor errors remain ordinary HTTP 400.
	if !started && !failure.Retryable && failure.Code != "invalid_cursor" {
		_ = writeFrame("error", failure, 0)
		return
	}
	if !started {
		status := http.StatusServiceUnavailable
		if failure.Code == "invalid_cursor" {
			status = http.StatusBadRequest
		}
		writeAPIError(w, status, failure.Code, "Execution stream is unavailable")
		return
	}
	_ = writeFrame("error", failure, 0)
}
