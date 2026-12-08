package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDecodeJSONRequiresExactMediaTypeAndSingleValue(t *testing.T) {
	tests := []struct {
		name, contentType, body string
		wantStatus              int
	}{
		{name: "valid", contentType: "application/json; charset=utf-8", body: `{"value":"ok"}`, wantStatus: http.StatusOK},
		{name: "jsonp is not json", contentType: "application/jsonp", body: `{"value":"ok"}`, wantStatus: http.StatusUnsupportedMediaType},
		{name: "trailing malformed data", contentType: "application/json", body: `{"value":"ok"} broken`, wantStatus: http.StatusBadRequest},
		{name: "second value", contentType: "application/json", body: `{"value":"ok"} {"value":"two"}`, wantStatus: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
			request.Header.Set("Content-Type", tt.contentType)
			recorder := httptest.NewRecorder()
			var destination struct {
				Value string `json:"value"`
			}
			ok := decodeJSON(recorder, request, &destination)
			if tt.wantStatus == http.StatusOK {
				if !ok || destination.Value != "ok" {
					t.Fatalf("decode result ok=%t value=%q", ok, destination.Value)
				}
				return
			}
			if ok || recorder.Code != tt.wantStatus {
				t.Fatalf("decode result ok=%t status=%d want=%d", ok, recorder.Code, tt.wantStatus)
			}
		})
	}
}
