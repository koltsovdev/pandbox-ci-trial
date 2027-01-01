package httpapi

import (
	"bytes"
	"context"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

var updateWebStream = flag.Bool("update-web-stream", false, "rewrite the recorded browser and service streams")

// The stream of a browser and of a service token is the one recorded
// before a device got its own signal frames: events with their data, a
// gap, caught_up with the participants, and end with the snapshot.
func TestBrowserAndServiceStreamsAreUnchanged(t *testing.T) {
	sessions, err := session.NewService(secretSessions{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	fixture := newPairServiceFixture()
	fixture.pair.CreatedAt, fixture.pair.UpdatedAt, fixture.pair.StoppedAt = at, at, &at
	fixture.pair.Status, fixture.pair.EventSeq = conversation.StatusStopped, 4
	fixture.pair.Participants[0].ExecutionID, fixture.pair.Participants[0].Generation = "execution-1", 1
	fixture.pair.Participants[0].ActiveTools = []conversation.ActiveTool{{ID: "tool-1", Name: "Bash", Input: "go test ./..."}}
	fixture.events = []conversation.Event{
		{Seq: 1, Type: conversation.EventUserInput, Role: conversation.Primary, At: at, Data: map[string]any{"message_id": "m1", "text": "hello"}},
		{Seq: 2, Type: conversation.EventAgentText, Role: conversation.Primary, At: at, Data: map[string]any{"text": "hi"}},
		{Seq: 4, Type: conversation.EventConversationStatus, At: at, Data: map[string]any{"status": "stopped"}},
	}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Sessions, cfg.Conversations = sessions, fixture })
	_, serviceToken, _ := f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:read"})
	for name, r := range map[string]*http.Request{
		"browser": withBrowser(httptest.NewRequest(http.MethodGet, "/v1/conversations/p1/events", nil), f.browser, false),
		"service": withBearer(httptest.NewRequest(http.MethodGet, "/v1/conversations/p1/events", nil), serviceToken),
	} {
		result := f.serve(r)
		got := []byte(result.Header().Get("Cache-Control") + "\n" + result.Header().Get("Content-Type") + "\n" + result.Body.String())
		path := filepath.Join("testdata", "stream_"+name+".txt")
		if *updateWebStream {
			if err := os.WriteFile(path, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s stream changed:\n%s\nwant\n%s", name, got, want)
		}
	}
}
