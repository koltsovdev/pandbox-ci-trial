package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/environment"
)

type profileFailureLogStore struct {
	workerRepositoryStub
	profiles []environment.Profile
	saved    bool
	lookup   bool
}

func (s *profileFailureLogStore) RecordArtifactFailure(context.Context, string, string, int64, Failure) (bool, error) {
	return s.saved, nil
}

func (s *profileFailureLogStore) VisitActiveEnvironmentProfilesByWorkspaceBuild(ctx context.Context, key string, visit func(environment.Profile)) error {
	s.lookup = s.saved && key == "shared"
	if _, bounded := ctx.Deadline(); !bounded {
		return errors.New("lookup has no deadline")
	}
	for _, profile := range s.profiles {
		visit(profile)
	}
	return errors.New("PRIVATE_LOOKUP_ERROR")
}

func TestWorkspaceFailureLoggingUsesCurrentDesiredAfterSave(t *testing.T) {
	ctx, logs := captureProfileLogs(t)
	first := &environment.Resolution{WorkspaceBuildKey: "shared", EnvironmentFingerprint: "fingerprint-a"}
	second := &environment.Resolution{WorkspaceBuildKey: "shared", EnvironmentFingerprint: "fingerprint-b"}
	changed := &environment.Resolution{WorkspaceBuildKey: "new-key", EnvironmentFingerprint: "fingerprint-c"}
	store := &profileFailureLogStore{profiles: []environment.Profile{
		{ID: "a", Name: "PRIVATE_PROFILE_ONE", Revision: 3, Desired: first},
		{ID: "b", Name: "PRIVATE_PROFILE_TWO", Revision: 5, Desired: second},
		{ID: "c", Name: "Edited", Revision: 9, Desired: changed},
	}}
	w := &Worker{repository: store, id: "worker"}
	artifact := Artifact{Kind: ArtifactWorkspaceEnvironment, BuildKey: "shared", Generation: 7, ExecutionAttempts: 2}
	failure := errors.New("workspace failed")
	if ok, err := w.failArtifact(ctx, artifact, failure); err != nil || ok || store.lookup ||
		len(profileLogEvents(t, logs, "environment_profile_artifact_attempt_failed")) != 0 {
		t.Fatalf("unapplied failure: %v, %v, %s", ok, err, logs)
	}
	logs.Reset()
	store.saved = true
	if ok, err := w.failArtifact(ctx, artifact, failure); err != nil || !ok || !store.lookup {
		t.Fatalf("failure or lookup changed its outcome: %v, %v, %v", ok, err, store.lookup)
	}
	events := profileLogEvents(t, logs, "environment_profile_artifact_attempt_failed")
	if len(events) != 2 {
		t.Fatalf("profile correlations = %v", events)
	}
	for i, want := range []struct {
		id, fingerprint string
		revision        float64
	}{
		{"a", first.EnvironmentFingerprint, 3},
		{"b", second.EnvironmentFingerprint, 5},
	} {
		event := events[i]
		if event["profile_id"] != want.id || event["profile_name"] != nil ||
			event["profile_revision"] != want.revision || event["desired_fingerprint"] != want.fingerprint ||
			event["artifact_key"] != "shared" || event["artifact_generation"] != float64(7) || event["attempt"] != float64(2) ||
			event["reason_code"] != "build_failed" {
			t.Fatalf("correlation = %v", event)
		}
	}
	if strings.Contains(logs.String(), "PRIVATE_") || len(profileLogEvents(t, logs, "environment_profile_failure_lookup_incomplete")) != 1 {
		t.Fatal(logs.String())
	}
}

type profileLogCaptureKey struct{}

type profileLogHandler struct {
	slog.Handler
	capture *bytes.Buffer
}

func (h profileLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return ctx.Value(profileLogCaptureKey{}) == h.capture && h.Handler.Enabled(ctx, level)
}

func (h profileLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

func (h profileLogHandler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}

func captureProfileLogs(t *testing.T) (context.Context, *bytes.Buffer) {
	t.Helper()
	logs := new(bytes.Buffer)
	previous := slog.Default()
	slog.SetDefault(slog.New(profileLogHandler{Handler: slog.NewJSONHandler(logs, nil), capture: logs}))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return context.WithValue(t.Context(), profileLogCaptureKey{}, logs), logs
}

func profileLogEvents(t *testing.T, logs *bytes.Buffer, name string) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		if event["event"] == name {
			events = append(events, event)
		}
	}
	return events
}
