package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type RecapDefaultsStore interface {
	recap.DefaultReader
	SaveRecapDefault(context.Context, string, int64, bool) (recap.Setting, error)
}

type recapPatch struct {
	Enabled  *bool  `json:"recap_enabled"`
	Revision *int64 `json:"expected_revision"`
}

func (p recapPatch) valid() bool {
	return p.Enabled != nil && p.Revision != nil && *p.Revision >= 0
}

func registerRecapDefaults(mux routes, auth authAPI, store RecapDefaultsStore, changed func(owner string)) {
	setting := ownerSetting[recap.Setting]{
		path: "/v1/settings/session-recap", title: "Session summary defaults", savedName: "default",
		unavailableCode: "session_recap_defaults_unavailable", conflictMessage: "The session summary default changed.",
		load: store.LoadRecapDefault, describe: func(saved recap.Setting) string {
			if saved.Enabled {
				return "On"
			}
			return "Off"
		},
		device:  func(saved recap.Setting) any { return mobileview.FromRecapDefault(saved) },
		changed: changed,
	}
	setting.register(mux, auth, func(w http.ResponseWriter, r *http.Request, owner string) {
		var input recapPatch
		if !auth.decodeChange(w, r, &input) {
			return
		}
		if !input.valid() {
			writeInvalidRecapPatch(w)
			return
		}
		saved, err := store.SaveRecapDefault(r.Context(), owner, *input.Revision, *input.Enabled)
		setting.notify(owner, err)
		if errors.Is(err, recap.ErrRevisionConflict) {
			setting.conflict(w, r, owner)
			return
		}
		setting.respond(w, r, saved, err)
	})
}

func (api sessionAPI) patchSession(w http.ResponseWriter, r *http.Request, owner string) {
	if _, call := mobileCaller(r); call == mobileCallVerified {
		api.renameSession(w, r, owner)
		return
	}
	api.updateSession(w, r, owner)
}

// updateSession routes a session PATCH to its one operation: a body with a
// title renames the session, any other one changes its recap setting. Each
// operation validates its own body and records its own audit event.
func (api sessionAPI) updateSession(w http.ResponseWriter, r *http.Request, owner string) {
	if renameRequested(r) {
		api.renameSession(w, r, owner)
		return
	}
	api.updateSessionRecap(w, r, owner)
}

// renameRequested reports whether the PATCH body names a title. It reads
// the bounded body ahead and leaves it in place for the strict decoder:
// a body it cannot read or parse is routed as a recap change, which
// answers it as before.
func renameRequested(r *http.Request) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBody+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(body, &fields) != nil {
		return false
	}
	_, title := fields["title"]
	return title
}

// sessionAudit records one session PATCH operation's outcome under its own
// event when the request ends. No title, token or recap text is logged.
func sessionAudit(r *http.Request, message, event string, outcome *string) func() {
	return func() {
		if logger, _ := r.Context().Value(loggerContextKey{}).(*slog.Logger); logger != nil {
			logger.InfoContext(r.Context(), message, "event", event, "session_id", safeResourceID(r.PathValue("id")), "outcome", *outcome)
		}
	}
}

func (api sessionAPI) updateSessionRecap(w http.ResponseWriter, r *http.Request, owner string) {
	outcome := "origin_forbidden"
	defer sessionAudit(r, "Session recap setting", "session_recap_setting", &outcome)()
	if !api.writeOriginAllowed(w, r) {
		return
	}
	var patch struct {
		Enabled  json.RawMessage `json:"recap_enabled"`
		Revision json.RawMessage `json:"expected_revision"`
	}
	outcome = "invalid_patch"
	if !decodeJSON(w, r, &patch) {
		return
	}
	var input recapPatch
	if (patch.Enabled != nil && json.Unmarshal(patch.Enabled, &input.Enabled) != nil) ||
		(patch.Revision != nil && json.Unmarshal(patch.Revision, &input.Revision) != nil) {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", "Request body must be valid JSON")
		return
	}
	if !input.valid() {
		writeInvalidRecapPatch(w)
		return
	}
	record, err := api.service.SetRecapEnabled(r.Context(), owner, r.PathValue("id"), *input.Revision, *input.Enabled)
	switch {
	case err == nil:
		outcome = "disabled"
		if *input.Enabled {
			outcome = "enabled"
		}
	case errors.Is(err, recap.ErrRevisionConflict):
		outcome = "revision_conflict"
	case errors.Is(err, session.ErrNotFound):
		outcome = "not_found"
	case errors.Is(err, session.ErrInvalidInput):
		outcome = "unsupported"
	default:
		outcome = "unavailable"
	}
	writeRecapUpdate(w, r, "session", record, err)
}

// renameSession renames a session. A write without a definite answer is
// settled by reading the session back (session.Service.Rename): a title
// the store committed is confirmed, a newer rename that won is answered
// with the stored session (409 session_rename_superseded). Every outcome
// that may have changed the session invalidates the owner's workspace.
func (api sessionAPI) renameSession(w http.ResponseWriter, r *http.Request, owner string) {
	outcome := "origin_forbidden"
	defer sessionAudit(r, "Session rename", "session_rename", &outcome)()
	if !api.writeOriginAllowed(w, r) {
		return
	}
	var patch map[string]json.RawMessage
	outcome = "invalid_patch"
	if !decodeJSON(w, r, &patch) {
		return
	}
	var title string
	if len(patch) != 1 || json.Unmarshal(patch["title"], &title) != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "A rename requires only a session title")
		return
	}
	principal, call := mobileCaller(r)
	if call == mobileCallVerified {
		if refusal := api.auth.recheckDevice(r, principal); refusal != nil {
			outcome = "device_refused"
			refusal.write(w)
			return
		}
	}
	record, err := api.service.Rename(r.Context(), owner, r.PathValue("id"), title)
	var result any = record
	if call == mobileCallVerified {
		result = mobileview.FromSession(record, false)
	}
	switch {
	case errors.Is(err, session.ErrInvalidTitle):
		outcome = "invalid_title"
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Session name must be 1 to 80 characters")
	case errors.Is(err, session.ErrNotFound):
		outcome = "not_found"
		writeAPIError(w, http.StatusNotFound, "not_found", "Session not found")
	case errors.Is(err, session.ErrInvalidInput):
		outcome = "unsupported"
		writeAPIError(w, http.StatusConflict, "session_rename_unavailable", "This session cannot be renamed")
	case errors.Is(err, session.ErrRenameSuperseded):
		outcome = "superseded"
		api.invalidateWorkspace(owner)
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{"code": "session_rename_superseded", "message": "A newer rename replaced this name"}, "session": result})
	case err != nil:
		outcome = "unavailable"
		logRequestError(r, "rename session", err)
		// The write may have reached the store, possibly followed by a newer
		// rename back to the old title: the next workspace read shows what
		// it holds.
		api.invalidateWorkspace(owner)
		writeAPIError(w, http.StatusServiceUnavailable, "session_rename_unavailable", "The rename could not be confirmed")
	default:
		outcome = "renamed"
		api.invalidateWorkspace(owner)
		writeJSON(w, http.StatusOK, map[string]any{"session": result})
	}
}

func (api sessionAPI) invalidateWorkspace(owner string) {
	if api.workspace != nil {
		api.workspace.Invalidate(owner)
	}
}

func writeInvalidRecapPatch(w http.ResponseWriter) {
	writeAPIError(w, http.StatusBadRequest, "invalid_request", "recap_enabled and expected_revision (0 or more) are required")
}

func writeRecapUpdate(w http.ResponseWriter, r *http.Request, key string, record any, err error) {
	switch {
	case errors.Is(err, recap.ErrRevisionConflict):
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": map[string]string{"code": "revision_conflict", "message": "Summary setting changed. Check the saved setting."},
			key:     record,
		})
	case errors.Is(err, session.ErrNotFound), errors.Is(err, terminal.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "Summary target not found")
	case errors.Is(err, session.ErrInvalidInput), errors.Is(err, terminal.ErrConflict):
		writeAPIError(w, http.StatusConflict, "recap_unavailable", "This target does not support a summary")
	case err != nil:
		logRequestError(r, "update recap setting", err)
		writeAPIError(w, http.StatusServiceUnavailable, "recap_unavailable", "Summary setting could not be confirmed")
	default:
		writeJSON(w, http.StatusOK, map[string]any{key: record})
	}
}
