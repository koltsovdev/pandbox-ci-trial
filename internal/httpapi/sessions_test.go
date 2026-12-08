package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
)

func TestSessionCreateMapsToolPreparationCapacityToTooManyRequests(t *testing.T) {
	if got := sessionCreateErrorStatus(tools.ErrPreparationCapacity); got != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want %d", got, http.StatusTooManyRequests)
	}
}

type failingUploadBody struct{ err error }

func (body failingUploadBody) Read([]byte) (int, error) { return 0, body.err }
func (body failingUploadBody) Close() error             { return nil }

func TestUploadFileDistinguishesLimitInterruptedBodyAndTimeout(t *testing.T) {
	tests := []struct {
		name string
		body io.ReadCloser
		want int
		code string
	}{
		{name: "limit", body: io.NopCloser(strings.NewReader(strings.Repeat("x", session.MaxUploadBytes+1))), want: http.StatusRequestEntityTooLarge, code: "upload_too_large"},
		{name: "interrupted", body: failingUploadBody{err: errors.New("client disconnected")}, want: http.StatusBadRequest, code: "upload_interrupted"},
		{name: "timeout", body: failingUploadBody{err: context.DeadlineExceeded}, want: http.StatusRequestTimeout, code: "upload_timeout"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPut, "/v1/sessions/session/files/image.png", nil)
			request.Header.Set("Content-Type", "application/octet-stream")
			request.Body = test.body
			recorder := httptest.NewRecorder()
			sessionAPI{}.uploadFile(recorder, request, "owner")
			if recorder.Code != test.want || !strings.Contains(recorder.Body.String(), `"code":"`+test.code+`"`) {
				t.Fatalf("response = %d %s, want %d %s", recorder.Code, recorder.Body.String(), test.want, test.code)
			}
		})
	}
}
