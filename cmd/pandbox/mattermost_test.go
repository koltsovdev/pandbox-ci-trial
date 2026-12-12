package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type mattermostRunStore struct {
	fakePersistenceStore
	conversation.Repository
	mattermost.Links
	started chan struct{}
	once    sync.Once
}

func (*mattermostRunStore) ListOpenConversations(context.Context) ([]conversation.Conversation, error) {
	return nil, nil
}

func (*mattermostRunStore) ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error) {
	return nil, nil
}

func (*mattermostRunStore) ProjectEnvironmentProfiles(_ context.Context, profiles []environment.Profile, _ tools.ServiceConfig, _ time.Time) ([]environment.Profile, error) {
	return profiles, nil
}

func (*mattermostRunStore) LoadTabClose(context.Context, string) (terminal.CloseOperation, error) {
	return terminal.CloseOperation{}, terminal.ErrNotFound
}

func (*mattermostRunStore) PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	return nil, nil
}

func (s *mattermostRunStore) CredentialByID(ctx context.Context, id string) (credentials.Record, error) {
	if id == credentials.MattermostKind+":"+credentials.MattermostName {
		s.once.Do(func() { close(s.started) })
	}
	return s.fakePersistenceStore.CredentialByID(ctx, id)
}

func TestRunStartsAndServesMattermostIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := &mattermostRunStore{started: make(chan struct{})}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	result := make(chan error, 1)
	go func() {
		result <- runWithDependencies(ctx, func(key string) string {
			if key == "PANDBOX_ENCRYPTION_KEY" {
				return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
			}
			return ""
		}, slog.New(slog.NewTextHandler(io.Discard, nil)), func(string, string) (net.Listener, error) {
			return listener, nil
		}, func(context.Context, string) (persistenceStore, error) { return store, nil },
			func(context.Context, string, *slog.Logger) (sandboxRuntime, error) { return &fakeSandboxRuntime{}, nil })
	}()

	select {
	case <-store.started:
	case err := <-result:
		t.Fatalf("production run ended before starting the integration: %v", err)
	case <-ctx.Done():
		t.Fatal("production run did not start the Mattermost lifecycle")
	}
	base := "http://" + listener.Addr().String() + "/api/v1/integrations/mattermost"
	client := &http.Client{Timeout: 3 * time.Second}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "", http.StatusUnauthorized},
		{http.MethodDelete, "", http.StatusUnauthorized},
		{http.MethodPost, "/action", http.StatusBadRequest},
	} {
		request, err := http.NewRequestWithContext(ctx, tc.method, base+tc.path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != tc.want {
			t.Fatalf("%s %s = %d, want %d", tc.method, tc.path, response.StatusCode, tc.want)
		}
	}
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("production run did not stop")
	}
}
