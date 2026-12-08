package session

import (
	"github.com/koltsovdev/pandbox/internal/environment"
	"testing"
)

func TestMixedProfilePermissionsStayWithSelectedAgent(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		for _, mode := range []string{LaunchInteractive, LaunchHeadless} {
			for _, full := range []bool{false, true} {
				repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
				setTestReadyProfile(repo, environment.Tool{ID: "codex", Version: "0.154.0"}, environment.Tool{ID: "claude", Version: "2.1.311"})
				service, err := NewService(repo, &fakeRuntime{repository: repo}, passProvisioner{}, fixedImages("image"))
				if err != nil {
					t.Fatal(err)
				}
				request := CreateRequest{OwnerID: "owner", ProfileID: "default", ProfileRevision: 1, IdempotencyKey: "permissions", LaunchMode: mode, AgentFullAccess: full}
				if mode == LaunchHeadless {
					request.AgentSelection = &AgentSelection{Kind: kind, Model: catalogSelection(kind).Model, Effort: "high"}
				} else {
					request.InitialTerminal = &InitialTerminalIntent{OperationID: "initial", Title: kind, LaunchKind: kind, Argv: []string{kind}, WorkingDir: "/workspace/repo"}
				}
				accepted, err := service.Create(t.Context(), request)
				if err != nil {
					t.Fatal(err)
				}
				if len(accepted.Tools) != 2 {
					t.Fatal(accepted.Tools)
				}
				for _, tool := range accepted.Tools {
					want := full && tool.Name == kind
					if tool.FullAccess != want {
						t.Fatalf("provider=%s mode=%s full=%t tool=%+v want=%t", kind, mode, full, tool, want)
					}
				}
			}
		}
	}
}
