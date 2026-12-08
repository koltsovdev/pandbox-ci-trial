package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

func TestCloseResponseDistinguishesInvalidRejectedUnavailableAndAccepted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		state  terminal.CloseState
		status int
		code   string
	}{
		{"invalid", terminal.ErrInvalidCloseRequest, "", 400, "invalid_request"},
		{"non-headless", terminal.ErrHeadlessCloseRequired, "", 400, "headless_close_required"},
		{"stale", terminal.ErrConflict, "", 409, "close_conflict"},
		{"missing", terminal.ErrNotFound, "", 404, "not_found"},
		{"missing-sandbox", session.ErrNotFound, "", 404, "not_found"},
		{"policy", terminal.ErrClosePolicyUnavailable, "", 503, "close_unavailable"},
		{"closing", nil, terminal.CloseClosing, 202, ""},
		{"deleting", nil, terminal.CloseDeleting, 202, ""},
		{"question", nil, terminal.CloseQuestion, 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := httptest.NewRecorder()
			terminalAPI{}.writeCloseOperation(result, httptest.NewRequest(http.MethodPost, "/", nil), "owner", terminal.CloseOperation{State: tc.state}, tc.err)
			if result.Code != tc.status || !strings.Contains(result.Body.String(), tc.code) {
				t.Fatalf("response=%d %s", result.Code, result.Body.String())
			}
		})
	}
}
