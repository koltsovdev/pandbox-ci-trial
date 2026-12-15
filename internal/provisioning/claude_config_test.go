package provisioning

import (
	"context"
	"encoding/json"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/session"
)

func TestWorkspaceClaudeOnboardingAndPermissions(t *testing.T) {
	for _, full := range []bool{false, true} {
		name := "standard"
		expected := "default"
		if full {
			name = "full"
			expected = "bypassPermissions"
		}
		t.Run(name, func(t *testing.T) {
			runtime := &workspaceRuntime{}
			workspace := Workspace{Runtime: runtime}
			record := session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Tools: []session.Tool{{Name: "claude", Version: "2.1.310", FullAccess: full}, {Name: "codex", FullAccess: !full}}}
			if err := workspace.Prepare(context.Background(), record); err != nil {
				t.Fatal(err)
			}
			var state struct {
				Onboarded bool   `json:"hasCompletedOnboarding"`
				Theme     string `json:"theme"`
				Projects  map[string]struct {
					Trusted   bool `json:"hasTrustDialogAccepted"`
					Onboarded bool `json:"hasCompletedProjectOnboarding"`
				} `json:"projects"`
			}
			if err := json.Unmarshal(fileContent(runtime.files, "/home/sandbox/.claude.json"), &state); err != nil {
				t.Fatal(err)
			}
			if !state.Onboarded || state.Theme == "" || len(state.Projects) != 1 || !state.Projects["/workspace/repo"].Trusted || !state.Projects["/workspace/repo"].Onboarded {
				t.Fatalf("onboarding = %+v", state)
			}
			var settings struct {
				Permissions struct {
					Mode string `json:"defaultMode"`
				} `json:"permissions"`
				Skip bool `json:"skipDangerousModePermissionPrompt"`
			}
			if err := json.Unmarshal(fileContent(runtime.files, "/home/sandbox/.claude/settings.json"), &settings); err != nil {
				t.Fatal(err)
			}
			if settings.Permissions.Mode != expected || settings.Skip != full {
				t.Fatalf("settings = %+v", settings)
			}
			for _, file := range runtime.files {
				if file.mode != 0600 {
					t.Fatalf("config permissions = %o", file.mode)
				}
			}
			assertWorkspaceIdentities(t, runtime.sandboxes, "container", "session")
		})
	}
}

func TestClaudeConfigurationUsesBoundHomeWithoutReadingCredentials(t *testing.T) {
	runtime := &workspaceRuntime{}
	credentials := &workspaceCredentials{}
	workspace := Workspace{Runtime: runtime, Credentials: credentials}
	profile := appRuntime.ProcessProfile{ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), Home: "/home/custom"}
	record := session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", RuntimeProfile: &profile, Tools: []session.Tool{{Name: "claude"}}}
	if _, err := workspace.MaterializeWorkspace(context.Background(), record, session.PreparationPlan{TargetProfileID: profile.ID, TargetProfileDigest: profile.Digest}); err != nil {
		t.Fatal(err)
	}
	if len(credentials.requested) != 0 || len(runtime.files) != 3 || fileContent(runtime.files, "/home/custom/.claude.json") == nil || fileContent(runtime.files, "/home/custom/.claude/settings.json") == nil {
		t.Fatalf("unexpected materialization: files=%+v credentials=%v", runtime.files, credentials.requested)
	}
}
