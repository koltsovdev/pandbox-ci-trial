package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

// MarkRead answers for the fixture's conversation: events are published
// through 40, and the calls that reached the service are kept.
func (f *pairServiceFixture) MarkRead(_ context.Context, owner, id string, through uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, through)
	switch {
	case f.readErr != nil:
		return f.readErr
	case owner != f.pair.OwnerID || id != f.pair.ID:
		return conversation.ErrNotFound
	case through > 40:
		return conversation.ErrReadPosition
	}
	return nil
}

func (f *pairServiceFixture) takeReads() []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	reads := f.reads
	f.reads = nil
	return reads
}

func readRequest(path, body string) *http.Request {
	request := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	return request
}

func TestTheOwnerMarksAConversationRead(t *testing.T) {
	f, fixture, token, serviceToken := mobileConversationFixture(t)
	const path = "/v1/conversations/p1/read"
	callers := map[string]func(*http.Request) *http.Request{
		"browser": func(r *http.Request) *http.Request { return withBrowser(r, f.browser, true) },
		"device":  func(r *http.Request) *http.Request { return withBearer(r, token) },
	}
	for name, caller := range callers {
		put := func(path, body string) *httptest.ResponseRecorder {
			return f.serve(caller(readRequest(path, body)))
		}
		result := put(path, `{"through":40}`)
		if result.Code != http.StatusNoContent || result.Body.Len() != 0 || result.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: read = %d %q", name, result.Code, result.Body.String())
		}
		if reads := fixture.takeReads(); len(reads) != 1 || reads[0] != 40 {
			t.Fatalf("%s: marked %v", name, reads)
		}
		wantError(t, put(path, `{"through":41}`), http.StatusBadRequest, "invalid_read_position")
		wantError(t, put("/v1/conversations/other/read", `{"through":1}`), http.StatusNotFound, "not_found")
		fixture.takeReads()
		for _, body := range []string{`{}`, `{"through":null}`, `{"through":-1}`, `{"through":1.5}`, `{"through":"7"}`, `{"through":7,"seq":7}`, ``} {
			if result := put(path, body); result.Code != http.StatusBadRequest {
				t.Fatalf("%s: body %q = %d %s", name, body, result.Code, result.Body.String())
			}
		}
		if reads := fixture.takeReads(); len(reads) != 0 {
			t.Fatalf("%s: a refused body marked %v", name, reads)
		}
	}

	wantError(t, f.serve(withBearer(readRequest(path, `{"through":1}`), serviceToken)), http.StatusBadRequest, "ambiguous_credentials")
	foreign := withBrowser(readRequest(path, `{"through":1}`), f.browser, true)
	foreign.Header.Set("Origin", "https://elsewhere.example")
	wantError(t, f.serve(foreign), http.StatusForbidden, "origin_forbidden")
	if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(token)); err != nil {
		t.Fatal(err)
	}
	wantMobile401(t, f.serve(withBearer(readRequest(path, `{"through":1}`), token)), "revoked")
	if reads := fixture.takeReads(); len(reads) != 0 {
		t.Fatalf("a refused caller marked %v", reads)
	}
}

func TestAFailedReadPlaceIsUnavailable(t *testing.T) {
	f, fixture, token, _ := mobileConversationFixture(t)
	fixture.readErr = errors.New("write " + mobileSecret)
	result := f.serve(withBearer(readRequest("/v1/conversations/p1/read", `{"through":1}`), token))
	wantError(t, result, http.StatusServiceUnavailable, "conversation_unavailable")
	if strings.Contains(result.Body.String(), mobileSecret) {
		t.Fatalf("the answer names the cause: %s", result.Body.String())
	}
}
