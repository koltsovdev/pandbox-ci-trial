package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/koltsovdev/pandbox/internal/session"
)

type SandboxCountStore interface {
	LoadSandboxCount(context.Context, string) (session.SandboxCount, error)
	SaveSandboxMaximum(context.Context, int64, int) error
}

func registerSandboxCount(mux routes, auth authAPI, store SandboxCountStore, changed func(owner string)) {
	setting := ownerSetting[session.SandboxCount]{
		path: "/v1/settings/sandbox-count", title: "Sandbox count settings", savedName: "maximum",
		unavailableCode: "sandbox_count_unavailable", conflictMessage: "The sandbox maximum changed in another session.",
		load:     store.LoadSandboxCount,
		describe: func(saved session.SandboxCount) string { return strconv.Itoa(saved.Maximum) },
		device:   func(count session.SandboxCount) any { return count },
		changed:  changed,
	}
	setting.register(mux, auth, func(w http.ResponseWriter, r *http.Request, owner string) {
		var input struct {
			Revision *int64 `json:"expected_revision"`
			Maximum  *int   `json:"maximum"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		if input.Revision == nil || *input.Revision < 0 || input.Maximum == nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "expected_revision (0 or more) and maximum are required")
			return
		}
		if *input.Maximum < 1 || *input.Maximum > session.MaxSandboxLimit {
			writeAPIError(w, http.StatusBadRequest, "invalid_sandbox_maximum", fmt.Sprintf("The maximum must be a whole number from 1 to %d", session.MaxSandboxLimit))
			return
		}
		journalValue(w, map[string]any{"maximum": *input.Maximum})
		// Read first: a failed read after the write would hide a saved maximum.
		count, err := store.LoadSandboxCount(r.Context(), owner)
		if err == nil {
			// The reads took time: the owner may have revoked the device meanwhile.
			if writeDeviceRefusal(w, auth.deviceMayWrite(r)(r.Context())) {
				return
			}
			err = store.SaveSandboxMaximum(r.Context(), *input.Revision, *input.Maximum)
			setting.notify(owner, err)
		}
		switch {
		case errors.Is(err, session.ErrSandboxCountConflict):
			setting.conflict(w, r, owner)
		case err != nil:
			setting.respond(w, r, session.SandboxCount{}, err)
		default:
			count.Maximum, count.Revision = *input.Maximum, *input.Revision+1
			setting.respond(w, r, count, nil)
		}
	})
}
