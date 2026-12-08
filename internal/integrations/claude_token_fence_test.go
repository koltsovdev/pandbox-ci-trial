package integrations

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

var changedClaudeSettings = appRuntime.ClaudeContextSettings{Threshold: 200000, PercentageBase: "window", AutoCompact: true}

// The launcher exits 79 (token_replaced) when the published generation moved,
// which a settings-only save also does. The check result still belongs to the token.
func TestClaudeSettingsSaveDuringCheckKeepsTokenEvidence(t *testing.T) {
	for _, test := range []struct{ outcome, state, reason string }{
		{"token_replaced", "check_failed", "settings_changed"},
		{"authentication_failed", "reconnect_required", "provider_authentication_failed"},
		{"success", "verified", "provider_accepted"},
	} {
		t.Run(test.outcome, func(t *testing.T) {
			s, r, _ := newClaudeCheckFixture(t)
			entered, release := make(chan struct{}), make(chan struct{})
			r.onClaudeCheck = func() string {
				close(entered)
				<-release
				return `{"outcome":"` + test.outcome + `"}`
			}
			if err := s.CheckClaudeConnection(context.Background(), "owner"); err != nil {
				t.Fatal(err)
			}
			<-entered
			if err := s.SetClaudeContextSettings(context.Background(), "owner", changedClaudeSettings); err != nil {
				t.Fatal(err)
			}
			close(release)
			status := awaitClaudeCheck(t, s)
			if status.Revision != 2 || status.State != test.state || status.Reason != test.reason {
				t.Fatalf("status=%+v", status)
			}
		})
	}
}

func TestClaudeSettingsSaveBeforeRequestReportsSettingsChange(t *testing.T) {
	s, _, _ := newClaudeCheckFixture(t)
	if err := s.SetClaudeContextSettings(context.Background(), "owner", changedClaudeSettings); err != nil {
		t.Fatal(err)
	}
	check := claudeCheck{ID: "check", Revision: 1, Phase: "prepare"}
	c, record, _ := s.loadClaude(context.Background(), "owner")
	c.Check = &check
	if err := s.saveClaude(context.Background(), "owner", record, c); err != nil {
		t.Fatal(err)
	}
	if reason := s.prepareClaudeRequest(context.Background(), "owner", check); reason != "settings_changed" {
		t.Fatalf("reason=%q", reason)
	}
	if err := s.ConnectClaude(context.Background(), "owner", "replacement"); err != nil {
		t.Fatal(err)
	}
	if reason := s.prepareClaudeRequest(context.Background(), "owner", check); reason != "token_replaced" {
		t.Fatalf("reason=%q", reason)
	}
}

func TestClaudeFailureEvidenceSurvivesSettingsSaveButNotTokenReplacement(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprint("replaced=", replaced), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, base, w := newClaudeCheckFixture(t)
				if err := s.SetClaudeContextSettings(context.Background(), "owner", changedClaudeSettings); err != nil {
					t.Fatal(err)
				}
				if replaced {
					if err := s.ConnectClaude(context.Background(), "owner", "replacement"); err != nil {
						t.Fatal(err)
					}
				}
				// Recorded by a turn launched under revision 1, before the settings save.
				rt := &claudeEventRuntime{claudePublisherFixture: base, failure: fmt.Sprintf(`{"state":"reconnect_required","revision":1,"time":%d}`, time.Now().UnixMilli())}
				s.runtime, s.agentRuntime = rt, rt
				s.ConfigureClaude("base", w)
				w.records["affected"] = session.Record{ID: "affected", OwnerID: "owner", ContainerID: "affected-container", Status: session.StateReady, RuntimeReachable: true, Tools: []session.Tool{{Name: "claude"}}}
				startClaudeOnly(s)
				synctest.Wait()
				s.NotifyAgentFailure("owner", "affected", "claude")
				synctest.Wait()
				status, err := s.claudeStatus(context.Background(), "owner")
				if err != nil || (status.State == "reconnect_required") == replaced || status.CanLaunch != replaced {
					t.Fatalf("status=%+v err=%v", status, err)
				}
			})
		})
	}
}

func TestClaudeFailureReadPicksNewestSameTokenRecordWithoutFollowingLinks(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is unavailable")
	}
	directory := t.TempDir()
	for _, revision := range []int{3, 5, 9} {
		if err := os.WriteFile(filepath.Join(directory, fmt.Sprintf("claude-auth-failure-%d.json", revision)), []byte(fmt.Sprintf(`{"revision":%d}`, revision)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(directory, "claude-auth-failure-3.json"), filepath.Join(directory, "claude-auth-failure-7.json")); err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(claudeFailureRead, "/home/sandbox/.pandbox/", directory+"/", 1)
	for _, test := range []struct{ first, last, want string }{{"2", "6", `{"revision":5}`}, {"2", "8", ""}, {"4", "4", ""}, {"1", "3", `{"revision":3}`}} {
		output, err := exec.Command(node, "-e", script, test.first, test.last).Output()
		if err != nil || string(output) != test.want {
			t.Fatalf("range %s..%s output=%q err=%v", test.first, test.last, output, err)
		}
	}
}
