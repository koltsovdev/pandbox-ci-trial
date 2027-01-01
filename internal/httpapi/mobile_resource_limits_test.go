package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/koltsovdev/pandbox/internal/workspace"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

const (
	countPath   = "/v1/settings/sandbox-count"
	outputPath  = "/v1/settings/execution-output"
	historyPath = "/v1/settings/conversation-history"
)

type preparedProfiles struct {
	*editableProfiles
	*preparationFixture
}

type preparedWorkspace struct {
	*mobileWorkspaceSource
	*preparationFixture
}

type limitsFixture struct {
	*mobileHTTPFixture
	t           *testing.T
	logs        bytes.Buffer
	token       string
	phone       *workspace.Subscription
	count       *sandboxSettingsFixture
	output      *outputPolicyFixture
	history     *historyFixture
	preparation *preparationFixture
}

// newLimitsFixture runs inside a synctest bubble.
func newLimitsFixture(t *testing.T) *limitsFixture {
	t.Helper()
	preparation := &preparationFixture{}
	manager, err := workspace.NewManager(t.Context(), preparedWorkspace{&mobileWorkspaceSource{}, preparation}, workspace.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	sessions, err := session.NewService(secretSessions{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	f := &limitsFixture{t: t,
		count:       &sandboxSettingsFixture{count: session.SandboxCount{Used: 7, Maximum: 32, Ceiling: session.MaxSandboxLimit, Revision: 3}},
		output:      &outputPolicyFixture{policy: installation.OutputPolicy{OwnerID: "SECRET", Revision: 2, Requested: 1 << 30, Effective: 1 << 30, Retained: 4096, UsageKnown: true, Status: "applied"}},
		history:     &historyFixture{view: ConversationHistoryView{Policy: ConversationHistoryPolicy{LimitBytes: 1 << 30, MinBytes: 64 << 20, MaxBytes: 1 << 40}, Usage: ConversationHistoryUsage{State: "estimating", Estimating: true, Collections: []ConversationHistoryPart{}, Categories: []ConversationHistoryPart{}}}},
		preparation: preparation}
	f.mobileHTTPFixture = newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Workspace, cfg.Logger, cfg.Sessions = manager, slog.New(slog.NewJSONHandler(&f.logs, nil)), sessions
		cfg.SandboxCount, cfg.OutputStorage, cfg.ConversationHistory = f.count, f.output, f.history
		cfg.Profiles = preparedProfiles{newEditableProfiles(), f.preparation}
	})
	f.token = f.signIn()
	if f.phone, err = manager.SubscribeMobile(t.Context(), auth.OwnerID, deviceID(f.token)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.phone.Close)
	f.heard()
	return f
}

func (f *limitsFixture) device(method, path, body string) *httptest.ResponseRecorder {
	result := f.serve(withBearer(jsonRequest(method, path, json.RawMessage(body)), f.token))
	if strings.Contains(result.Body.String(), "SECRET") {
		f.t.Fatalf("%s %s told %s", method, path, result.Body)
	}
	return result
}

func (f *limitsFixture) heard() (sections []string) {
	f.t.Helper()
	synctest.Wait()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for {
		frame, err := f.phone.NextFrame(ctx)
		if err != nil {
			return sections
		}
		var got deviceFrame
		if json.Unmarshal(frame.Payload, &got) == nil && got.Kind == "settings" {
			sections = append(sections, got.ID)
		}
	}
}

func (f *limitsFixture) wantHeard(step string, sections ...string) {
	f.t.Helper()
	if got := f.heard(); strings.Join(got, " ") != strings.Join(sections, " ") {
		f.t.Fatalf("%s: events of %q, want %q", step, got, sections)
	}
}

func TestMobileSandboxMaximum(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLimitsFixture(t)
		goldenMobileResponse(t, "sandbox_count.json", f.device(http.MethodGet, countPath, "null"))
		// The answer has the revision the next change needs.
		if result := f.device(http.MethodPut, countPath, `{"expected_revision":3,"maximum":5}`); result.Code != http.StatusOK ||
			strings.TrimSpace(result.Body.String()) != `{"used":7,"maximum":5,"ceiling":100,"revision":4}` {
			t.Fatalf("change = %d %s", result.Code, result.Body)
		}
		f.wantHeard("a change", "resources")
		if lines := changes(t, &f.logs); len(lines) != 1 || lines[0]["action"] != "PUT "+countPath || lines[0]["outcome"] != nil || lines[0]["new_value"] != `{"maximum":5}` {
			t.Fatalf("a change left %v", lines)
		}
		for body, want := range map[string]struct {
			status int
			code   string
		}{
			`{"expected_revision":3,"maximum":6}`:   {409, "revision_conflict"},
			`{"expected_revision":4,"maximum":0}`:   {400, "invalid_sandbox_maximum"},
			`{"expected_revision":4,"maximum":101}`: {400, "invalid_sandbox_maximum"},
			`{"maximum":6}`:                         {400, "invalid_request"},
		} {
			wantError(t, f.device(http.MethodPut, countPath, body), want.status, want.code)
		}
		f.wantHeard("refusals")
		if lines := changes(t, &f.logs); len(lines) != 0 || f.count.count.Maximum != 5 {
			t.Fatalf("refusals left %v and %+v", lines, f.count.count)
		}

		f.count.saveErr = &writeoutcome.UnconfirmedError{Err: errors.New("lost")}
		wantError(t, f.device(http.MethodPut, countPath, `{"expected_revision":4,"maximum":6}`), http.StatusServiceUnavailable, "sandbox_count_unavailable")
		f.wantHeard("a lost answer", "resources")
		if lines := changes(t, &f.logs); len(lines) != 1 || lines[0]["outcome"] != "unconfirmed" || lines[0]["new_value"] != `{"maximum":6}` {
			t.Fatalf("a lost answer left %v", lines)
		}

		f.count.saveErr = nil
		// Revoked while the setting is read: nothing is written.
		f.count.onLoad = func() {
			if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(f.token)); err != nil {
				t.Error(err)
			}
		}
		wantMobile401(t, f.device(http.MethodPut, countPath, `{"expected_revision":4,"maximum":6}`), "revoked")
		if lines := changes(t, &f.logs); len(lines) != 0 || f.count.count.Maximum != 5 {
			t.Fatalf("a revoked device left %v and %+v", lines, f.count.count)
		}
		f.wantHeard("a revoked device")
	})
}

// limitChanges lower both limits, which removes data.
var limitChanges = []struct{ path, body, answer, value, conflict, invalid, invalidCode, unavailable string }{
	{outputPath, `{"expected_revision":2,"execution_output_storage_limit_bytes":4194304}`, `"revision":3,"execution_output_storage_limit_bytes":4194304`,
		`{"execution_output_storage_limit_bytes":4194304}`, `{"expected_revision":1,"execution_output_storage_limit_bytes":4194304}`,
		`{"expected_revision":2,"execution_output_storage_limit_bytes":4194303}`, "invalid_storage_limit", "storage_policy_unavailable"},
	{historyPath, `{"expected_revision":0,"conversation_history_limit_bytes":67108864}`, `"revision":1,"conversation_history_limit_bytes":67108864`,
		`{"conversation_history_limit_bytes":67108864}`, `{"expected_revision":1,"conversation_history_limit_bytes":67108864}`,
		`{"expected_revision":0,"conversation_history_limit_bytes":67108863}`, "invalid_history_limit", "history_settings_unavailable"},
}

func TestMobileRetentionLimits(t *testing.T) {
	for _, change := range limitChanges {
		t.Run(change.path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newLimitsFixture(t)
				want := map[string]string{
					outputPath: `{"policy":{"usage_known":true,"revision":2,"execution_output_storage_limit_bytes":1073741824,"effective_limit_bytes":1073741824,"retained_bytes":4096,"status":"applied","min_bytes":4194304,"max_bytes":9007199254740991}}`,
					historyPath: `{"policy":{"revision":0,"conversation_history_limit_bytes":1073741824,"min_bytes":67108864,"max_bytes":1099511627776},` +
						`"usage":{"state":"estimating","over_limit":false,"estimating":true,"collections":[],"categories":[]}}`,
				}[change.path]
				if result := f.device(http.MethodGet, change.path, "null"); result.Code != http.StatusOK || strings.TrimSpace(result.Body.String()) != want {
					t.Fatalf("read = %d %s", result.Code, result.Body)
				}
				wantError(t, f.device(http.MethodPut, change.path, change.conflict), http.StatusConflict, "revision_conflict")
				wantError(t, f.device(http.MethodPut, change.path, change.invalid), http.StatusBadRequest, change.invalidCode)
				f.wantHeard("a read and refusals")
				if lines := changes(t, &f.logs); len(lines) != 0 {
					t.Fatalf("refusals left %v", lines)
				}

				lost := &writeoutcome.UnconfirmedError{Err: errors.New("lost")}
				f.output.saveErr, f.history.saveErr = lost, lost
				wantError(t, f.device(http.MethodPut, change.path, change.body), http.StatusServiceUnavailable, change.unavailable)
				f.wantHeard("a lost answer", "resources")
				if lines := changes(t, &f.logs); len(lines) != 1 || lines[0]["outcome"] != "unconfirmed" || lines[0]["new_value"] != change.value {
					t.Fatalf("a lost answer left %v", lines)
				}
				f.output.saveErr, f.history.saveErr = nil, nil

				time.Sleep(11 * time.Minute) // the gate records the next use
				f.store.mu.Lock()
				f.store.onTouch = func(ctx context.Context) {
					if err := f.service.RevokeMobileDevice(ctx, auth.OwnerID, deviceID(f.token)); err != nil {
						t.Error(err)
					}
				}
				f.store.mu.Unlock()
				wantMobile401(t, f.device(http.MethodPut, change.path, change.body), "revoked")
				if f.output.writes != 0 || f.history.writes != 0 {
					t.Fatal("a revoked device lowered a limit")
				}

				f.token = f.signIn()
				if result := f.device(http.MethodPut, change.path, change.body); result.Code != http.StatusOK || !strings.Contains(result.Body.String(), change.answer) {
					t.Fatalf("change = %d %s", result.Code, result.Body)
				}
				if lines := changes(t, &f.logs); len(lines) != 1 || lines[0]["action"] != "PUT "+change.path || lines[0]["outcome"] != nil || lines[0]["new_value"] != change.value {
					t.Fatalf("a change left %v", lines)
				}
			})
		})
	}
}

// A device hears of a change a browser made.
func TestMobileHearsOfABrowsersLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLimitsFixture(t)
		for _, change := range limitChanges {
			if result := f.serve(withBrowser(jsonRequest(http.MethodPut, change.path, json.RawMessage(change.body)), f.browser, true)); result.Code != http.StatusOK {
				t.Fatalf("a browser's change = %d %s", result.Code, result.Body)
			}
			f.wantHeard(change.path, "resources")
			if lines := changes(t, &f.logs); len(lines) != 0 {
				t.Fatalf("a browser's change left %v", lines)
			}
		}
	})
}

func TestMobilePreparationQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLimitsFixture(t)
		at := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
		status := tools.PreparationStatus{WorkerState: "blocked", ReasonCode: "artifact_storage_full", Reason: "SECRET", Revision: 5, ObservedAt: at, QueuedCount: 1, RetryCount: 1,
			Jobs:          []tools.PreparationSlot{{OperationID: "SECRET", WorkerID: "SECRET", BuildKey: "SECRET"}},
			ServiceImages: []environment.ServiceImageStatus{{ID: "mongo", Image: "SECRET", Reason: "SECRET"}},
			Queue: &tools.PreparationQueue{Omitted: 2, Items: []tools.PreparationQueueItem{
				{BuildKey: "SECRET", Kind: "tool", State: "active", Stage: "building", Component: "codex", Version: "1.2.3", StartedAt: &at, ProfileIDs: []string{"default", "go"}},
				{BuildKey: "SECRET", Kind: "check", State: "queued", Position: 1},
				{BuildKey: "SECRET", Kind: "workspace_environment", State: "retry", RetryAt: &at},
			}}}
		f.preparation.set(status, nil)
		const active = `"kind":"tool","state":"active","stage":"building","profile_ids":["default","go"],"component":"codex","version":"1.2.3","started_at":"2027-01-01T10:00:00Z"}`
		want := `{"worker_state":"blocked","reason_code":"artifact_storage_full","observed_at":"2027-01-01T10:00:00Z","revision":5,"queued_count":1,"retry_count":1,"blocked_count":0,"current":{` + active +
			`,"queue":{"items":[{` + active + `,{"kind":"check","state":"queued","profile_ids":[],"position":1},{"kind":"workspace_environment","state":"retry","profile_ids":[],"retry_at":"2027-01-01T10:00:00Z"}],"omitted":2}}`
		if result := f.device(http.MethodGet, "/v1/preparation", "null"); result.Code != http.StatusOK || strings.TrimSpace(result.Body.String()) != want {
			t.Fatalf("queue = %d %s, want %s", result.Code, result.Body, want)
		}
		// The server's own reading a minute later no longer has what the device saw.
		f.preparation.set(tools.PreparationStatus{}, nil)
		time.Sleep(time.Minute)
		f.wantHeard("a queue only the device saw", "preparation")
		time.Sleep(time.Minute)
		f.wantHeard("the same queue")

		status.Queue = nil
		f.preparation.set(status, nil)
		if result := f.device(http.MethodGet, "/v1/preparation", "null"); !strings.HasSuffix(strings.TrimSpace(result.Body.String()), `"current":null,"queue":null}`) {
			t.Fatalf("no details = %s", result.Body)
		}
		f.preparation.set(tools.PreparationStatus{}, errors.New("SECRET"))
		wantError(t, f.device(http.MethodGet, "/v1/preparation", "null"), http.StatusServiceUnavailable, "preparation_unavailable")
	})
}
