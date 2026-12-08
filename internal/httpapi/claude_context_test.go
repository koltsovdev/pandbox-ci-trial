package httpapi

import (
	"encoding/json"
	"errors"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClaudeContextHTTPRejectsInvalidSettingsBeforeMutation(t *testing.T) {
	for _, body := range []string{
		`{}`, `{"threshold":400000,"percentage_base":"threshold"}`,
		`{"auto_compact":true,"threshold":99999,"percentage_base":"threshold"}`,
		`{"auto_compact":false,"threshold":1000001,"percentage_base":"window"}`,
		`{"auto_compact":true,"threshold":400000,"percentage_base":"unknown"}`,
		`{"auto_compact":true,"threshold":400000.5,"percentage_base":"window"}`,
		`{"auto_compact":true,"threshold":400000,"percentage_base":"window","extra":1}`,
	} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPut, "/api/v1/integrations/claude/context", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		// A nil service makes reaching the mutation an immediate test failure.
		(integrationAPI{}).setClaudeContext(response, request, auth.Owner{ID: "owner"})
		if response.Code != http.StatusBadRequest {
			t.Fatal(body, response.Code, response.Body)
		}
	}
}

func TestClaudeContextHTTPDistinguishesSavedPendingDeliveryFromSaveFailure(t *testing.T) {
	for _, test := range []struct {
		err  error
		code string
	}{
		{errors.Join(integrations.ErrClaudeContextDeliveryPending, errors.New("publisher unavailable")), "delivery_pending"},
		{errors.New("credential store unavailable"), "dependency_unavailable"},
	} {
		response := httptest.NewRecorder()
		writeClaudeContextFailure(response, test.err)
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if response.Code != http.StatusServiceUnavailable || json.Unmarshal(response.Body.Bytes(), &body) != nil || body.Error.Code != test.code {
			t.Fatal(test.code, response.Code, response.Body)
		}
	}
}
