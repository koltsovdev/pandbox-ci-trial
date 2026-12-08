package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

const authorizedProject = `{"id":42,"name":"project","default_branch":"main","http_url_to_repo":"https://gitlab.example/group/project.git"}`

func TestConcurrentProjectReadsDedupAndDoNotInheritCallerCancellation(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			_, _ = fmt.Fprint(w, authorizedProject)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	client, _ := NewClient(server.URL, fixedToken("secret"))
	client.http = server.Client()
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	first, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	firstDone, followerDone := make(chan error, 1), make(chan error, 1)
	go func() { _, err := client.Project(first, "owner", 42); firstDone <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first read did not start")
	}
	go func() {
		project, err := client.Project(ctx, "owner", 42)
		if err == nil && project.ID != 42 {
			err = fmt.Errorf("unexpected project %d", project.ID)
		}
		followerDone <- err
	}()
	waitForProjectReaders(t, ctx, client, 2)
	cancelFirst()
	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller = %v", err)
	}
	close(release)
	if err := <-followerDone; err != nil || calls.Load() != 1 {
		t.Fatalf("follower = %v, upstream requests = %d", err, calls.Load())
	}
}

func waitForProjectReaders(t *testing.T, ctx context.Context, client *Client, want int) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		client.projects.mu.Lock()
		call := client.projects.inFlight[projectKey("owner", "secret", 42)]
		joined := call != nil && call.readers == want
		client.projects.mu.Unlock()
		if joined {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("did not observe %d readers on one upstream request", want)
		case <-ticker.C:
		}
	}
}

type ownerTokens map[string]string

func (ts ownerTokens) GitLabToken(_ context.Context, owner string) (string, error) {
	return ts[owner], nil
}

func TestProjectMetadataCacheScopesCredentialAndNeverOverridesLiveDenial(t *testing.T) {
	var calls atomic.Int32
	var denied atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if denied.Load() || r.Header.Get("PRIVATE-TOKEN") != "secret" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprint(w, authorizedProject)
	}))
	defer server.Close()
	tokens := ownerTokens{"owner": "secret", "other": "secret"}
	client, _ := NewClient(server.URL, tokens)
	client.http = server.Client()
	ctx := t.Context()
	for _, owner := range []string{"owner", "owner", "other"} {
		if _, err := client.ProjectMetadata(ctx, owner, 42); err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("metadata made %d upstream requests for two owners", got)
	}
	tokens["owner"] = "rotated"
	if _, err := client.ProjectMetadata(ctx, "owner", 42); !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("rotated credential reused cached entry: %v", err)
	}
	denied.Store(true)
	if _, err := client.Project(ctx, "other", 42); !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("live access reused cached entry: %v", err)
	}
	if _, err := client.ProjectMetadata(ctx, "other", 42); !errors.Is(err, ErrResourceNotFound) || calls.Load() != 5 {
		t.Fatalf("metadata retained revoked data: %v, requests = %d", err, calls.Load())
	}
}
