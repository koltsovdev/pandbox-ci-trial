package terminal

import (
	"context"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

type recapDefaultTerminals struct {
	*terminalRepository
	enabled bool
	reads   int
}

func (r *recapDefaultTerminals) LoadRecapDefault(context.Context, string) (recap.Setting, error) {
	r.reads++
	return recap.Setting{Enabled: r.enabled}, nil
}

func TestAgentTabRecapDefaultAndFrozenInitialRecovery(t *testing.T) {
	svc, inner, _ := newTerminalService(t)
	defer svc.Shutdown()
	repo := &recapDefaultTerminals{terminalRepository: inner}
	svc.repository = repo
	request := OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "explicit-open",
		Title: "Codex", LaunchKind: "codex", Argv: []string{"codex"}, WorkingDir: "/workspace"}
	tab, err := svc.Open(t.Context(), request)
	if err != nil || tab.RecapEnabled == nil || *tab.RecapEnabled || repo.reads != 1 {
		t.Fatalf("new tab = %v, %v, %d reads", tab.RecapEnabled, err, repo.reads)
	}
	repo.enabled = true
	replay, err := svc.Open(t.Context(), request)
	if err != nil || replay.ID != tab.ID || replay.RecapEnabled == nil || *replay.RecapEnabled || repo.reads != 1 {
		t.Fatalf("replayed tab = %v, %v, %d reads", replay.RecapEnabled, err, repo.reads)
	}
	off := false
	request.RecapEnabled = &off
	if _, err := svc.Open(t.Context(), request); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed recap input accepted: %v", err)
	}

	sandbox, err := svc.sessions.Get(t.Context(), "owner", "session")
	if err != nil {
		t.Fatal(err)
	}
	sandbox.InitialTerminal = &session.InitialTerminalIntent{OperationID: "initial", LaunchKind: request.LaunchKind,
		Title: request.Title, Argv: request.Argv, WorkingDir: request.WorkingDir, FrozenRecapEnabled: &off}
	if err := svc.RecoverSession(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	initial, err := repo.TerminalByOperation(t.Context(), "session", "initial")
	if err != nil || initial.RecapEnabled == nil || *initial.RecapEnabled || repo.reads != 1 {
		t.Fatalf("delayed initial tab = %v, %v, %d reads", initial.RecapEnabled, err, repo.reads)
	}
}
