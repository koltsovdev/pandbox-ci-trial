package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestMobileFramesIntegrations(t *testing.T) {
	now, checked := mobileExampleTime(10, 0), mobileExampleTime(9, 0)
	until := now.Add(time.Minute)
	status := integrations.Status{GitLab: true, OpenAI: true,
		Claude: integrations.ClaudeConnectionStatus{State: "verified", Reason: "provider_accepted", CanLaunch: true, Published: true, CheckedAt: &checked,
			CheckPhase: "cleanup", AuthMethod: "secret", Diagnostic: "secret", Revision: 7,
			ContextSettings: appRuntime.ClaudeContextSettings{AutoCompact: true, Threshold: 400000, PercentageBase: "threshold"}},
		Codex: integrations.CodexConnectionStatus{State: "connected", CanLaunch: true, CheckedAt: &checked, FreshUntil: &until, AccessExpiresAt: &until,
			Generation: "secret", InstanceID: "secret"}}
	example := func(name string, view mobileview.Integrations) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"integrations": view})
		mobileFrameGolden(t, name, Frame{Payload: payload}, err)
	}
	running, none := true, false
	example("integrations.json", MobileIntegrations(status, &running, now))
	// The check expired after the read: as agent_connection says it.
	if view := MobileIntegrations(status, &none, until); view.Codex.State != "unavailable" || view.Codex.CanLaunch || view.Codex.ReasonCode != "verification_stale" {
		t.Fatalf("an expired connection = %+v", view.Codex)
	}
	example("integrations_not_connected.json", MobileIntegrations(integrations.Status{
		Claude: integrations.ClaudeConnectionStatus{State: "not_connected", ContextSettings: appRuntime.DefaultClaudeContextSettings()},
		Codex:  integrations.CodexConnectionStatus{State: "not_connected"}}, &none, now))

	// The record is broken: the status says so, the sign-in is not known.
	example("integrations_sign_in_unread.json", MobileIntegrations(integrations.Status{
		Claude: integrations.ClaudeConnectionStatus{State: "not_connected", ContextSettings: appRuntime.DefaultClaudeContextSettings()},
		Codex:  integrations.CodexConnectionStatus{State: "unavailable", Reason: "connection_metadata_invalid"}}, nil, now))

	frame, err := encodeMobileUpsert(22, settingsSignal(settingsIntegrations, 3))
	mobileFrameGolden(t, "workspace_upsert_settings.json", frame, err)
}

// settingsFrames are the settings events a device can read now.
func settingsFrames(t *testing.T, subscription *Subscription) []string {
	t.Helper()
	var result []string
	for _, frame := range decodeMobile(t, available(t, subscription)) {
		if frame.Kind != mobileKindSettings {
			continue
		}
		if frame.Type != "resource.upsert" {
			t.Fatalf("a settings event in %s", frame.Type)
		}
		result = append(result, frame.ID+string(frame.Data))
	}
	return result
}

func TestMobileSettingsEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		before := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		defer slog.SetDefault(before)

		until := time.Now().Add(24 * time.Hour)
		source := standWorkspace()
		source.integration = IntegrationStatus{Claude: ClaudeConnectionStatus{State: "saved", CanLaunch: true, Published: true},
			Codex: CodexConnectionStatus{State: "connected", CanLaunch: true, FreshUntil: &until, AccessExpiresAt: &until}}
		s := newStand(t, source, func(cfg *Config) { cfg.RefreshEvery = time.Hour })
		phone, browser := s.mustSubscribe("device"), s.mustSubscribe("")
		read := func(edit func(*standSource)) {
			source.change(edit)
			s.manager.InvalidateIntegrations("owner")
			s.flush()
		}
		want := func(step string, expected ...string) {
			t.Helper()
			if got := settingsFrames(t, phone); !slices.Equal(got, expected) {
				t.Fatalf("%s: %q, want %q", step, got, expected)
			}
		}
		want("the first view")
		read(func(*standSource) {})
		want("the same view")

		revision := 0
		event := func(section string) string {
			revision++
			payload, _ := json.Marshal(map[string]int{"revision": revision})
			return section + string(payload)
		}
		for name, edit := range map[string]func(*IntegrationStatus){
			"gitlab":       func(v *IntegrationStatus) { v.GitLab = true },
			"github":       func(v *IntegrationStatus) { v.GitHub = true },
			"openai":       func(v *IntegrationStatus) { v.OpenAI = true },
			"claude state": func(v *IntegrationStatus) { v.Claude.State = "verified" },
			"check":        func(v *IntegrationStatus) { v.Claude.CheckPhase = "request" },
			"check stage":  func(v *IntegrationStatus) { v.Claude.CheckPhase = "cleanup" },
			"published":    func(v *IntegrationStatus) { v.Claude.Published = false },
			"context":      func(v *IntegrationStatus) { v.Claude.ContextSettings.Threshold = 200000 },
			"codex reason": func(v *IntegrationStatus) { v.Codex.Reason = "provider_error" },
			"sign-in":      func(v *IntegrationStatus) { v.signIn.running = true },
		} {
			read(func(src *standSource) { edit(&src.integration) })
			want(name, event("integrations"))
		}

		// What the page does not show is no event: a repeated check, a later
		// deadline, the limits, an inner revision.
		read(func(src *standSource) {
			now, later := time.Now(), until.Add(time.Hour)
			src.integration.Claude.CheckedAt, src.integration.Claude.Revision = &now, 9
			src.integration.Codex.CheckedAt, src.integration.Codex.FreshUntil, src.integration.Codex.Generation = &now, &later, "next"
		})
		want("times alone")

		// A failed read keeps the view, and the next one compares with it.
		read(func(src *standSource) { src.integrationErr = errStand })
		want("unread")
		read(func(src *standSource) { src.integrationErr = nil })
		want("read again, unchanged")
		read(func(src *standSource) { src.integrationErr = errStand; src.integration.GitLab = false })
		want("changed, unread")
		read(func(src *standSource) { src.integrationErr = nil })
		want("changed, read", event("integrations"))

		// A sign-in alone may be unreadable: it stays as it was, the rest is
		// told, and the log has a line.
		if strings.Contains(logs.String(), "stage=sign_in") {
			t.Fatal("a sign-in failure logged before one")
		}
		read(func(src *standSource) { src.integration.signIn = signInState{err: errStand} })
		want("sign-in unread")
		if !strings.Contains(logs.String(), "stage=sign_in outcome=read_failed") {
			t.Fatal("an unread sign-in left no trace")
		}
		read(func(src *standSource) { src.integration.GitHub = false })
		want("sign-in still unread, a host changed", event("integrations"))
		// A page read meanwhile went without the sign-in, so it is told.
		read(func(src *standSource) { src.integration.signIn = signInState{running: true} })
		want("sign-in read again, running", event("integrations"))
		read(func(*standSource) {})
		want("sign-in still running")
		read(func(src *standSource) { src.integration.signIn = signInState{} })
		want("sign-in ended", event("integrations"))
		read(func(src *standSource) { src.integration.signIn = signInState{err: errStand} })
		want("no sign-in, unread")
		read(func(src *standSource) { src.integration.signIn = signInState{} })
		want("no sign-in, read again")

		s.manager.NotifySettings("owner", SettingsIcons)
		s.manager.NotifySettings("owner", SettingsAccount)
		s.manager.NotifySettings("another owner", SettingsAccount)
		want("icons and account", event("icons"), event("account"))

		for _, frame := range available(t, browser) {
			if frame.Kind == mobileKindSettings {
				t.Fatalf("a settings event reached the web: %s", frame.Payload)
			}
		}
		// A device that joins now has the events in its page's own read.
		if got := settingsFrames(t, s.mustSubscribe("another")); len(got) != 0 {
			t.Fatalf("a snapshot carried %q", got)
		}
	})
}

// A heartbeat announces the deadline once, and the renewal after it once.
func TestMobileSettingsEventsOfAnExpiredConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		connect := func(src *standSource) {
			until := time.Now().Add(90 * time.Second)
			src.integration.Codex = CodexConnectionStatus{State: "connected", CanLaunch: true, FreshUntil: &until, AccessExpiresAt: &until}
		}
		source.change(connect)
		s := newStand(t, source, func(cfg *Config) { cfg.RefreshEvery = time.Hour })
		phone := s.mustSubscribe("device")
		want := func(step string, count int) {
			t.Helper()
			if got := settingsFrames(t, phone); len(got) != count {
				t.Fatalf("%s: %q, want %d", step, got, count)
			}
		}
		want("connected", 0)
		s.advance(100 * time.Second)
		want("expired", 1)
		s.advance(30 * time.Second)
		want("still expired", 0)
		source.change(connect)
		s.manager.InvalidateIntegrations("owner")
		s.flush()
		want("renewed", 1)
		s.advance(30 * time.Second)
		want("still connected", 0)
	})
}

// A connection past its deadline is refused at once, and its heartbeat may
// come after a check has renewed it. A page read in between has the refusal.
func TestMobileSettingsEventForAConnectionRenewedAfterItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		connect := func(src *standSource) {
			until := time.Now().Add(90 * time.Second)
			src.integration.Codex = CodexConnectionStatus{State: "connected", CanLaunch: true, FreshUntil: &until, AccessExpiresAt: &until}
		}
		source.change(connect)
		s := newStand(t, source, func(cfg *Config) { cfg.RefreshEvery, cfg.HeartbeatEvery = time.Hour, time.Hour })
		phone := s.mustSubscribe("device")
		renew := func() {
			source.change(connect)
			s.manager.InvalidateIntegrations("owner")
			s.flush()
		}
		if got := settingsFrames(t, phone); len(got) != 0 {
			t.Fatalf("the first view: %q", got)
		}
		s.advance(80 * time.Second)
		renew()
		if got := settingsFrames(t, phone); len(got) != 0 {
			t.Fatalf("renewed in time: %q", got)
		}
		s.advance(91 * time.Second)
		if got := settingsFrames(t, phone); len(got) != 0 {
			t.Fatalf("expired with no heartbeat: %q", got)
		}
		renew()
		if got := settingsFrames(t, phone); len(got) != 1 {
			t.Fatalf("renewed after the deadline: %q", got)
		}
		renew()
		if got := settingsFrames(t, phone); len(got) != 0 {
			t.Fatalf("renewed again: %q", got)
		}
	})
}

// Between the snapshot and the server's first read a device may already have
// read its page. A change in that gap is in the first view, so it is told.
func TestMobileSettingsEventBeforeTheFirstView(t *testing.T) {
	for name, changed := range map[string]bool{"unchanged": false, "changed": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := standWorkspace()
				s := newStand(t, source, func(cfg *Config) { cfg.RefreshEvery = time.Hour })
				s.hold("integrations")
				phone := s.mustSubscribe("device")
				want := 0
				if changed {
					source.change(func(src *standSource) { src.integration.GitLab = true })
					s.manager.InvalidateIntegrations("owner")
					want = 1
				}
				s.release("integrations")
				s.flush()
				if got := settingsFrames(t, phone); len(got) != want {
					t.Fatalf("events = %q, want %d", got, want)
				}
			})
		})
	}
}

// The real services tell a device of a saved host, of a sign-in and of its
// unreadable record, without a refresh and without a fake in between.
func TestRealIntegrationChangesReachADevice(t *testing.T) {
	repo := &projectionCredentials{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repo, vault)
	service, err := integrations.NewServiceWithCatalog(t.Context(), t.Context(), credentialService, publicationOwner{}, publicationOwner{}, credentialPublisher{}, publicationCatalog{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	source := ServiceSource{Integrations: service}
	cfg := DefaultConfig()
	cfg.RefreshEvery, cfg.ActivityEvery, cfg.HeartbeatEvery = time.Hour, time.Hour, time.Hour
	m, err := NewManager(t.Context(), credentialProjectionSource{Source: &inventorySource{source: &memorySource{}}, IntegrationSource: source}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	credentialService.SetChangeNotifier(m.InvalidateIntegrations)
	service.SetChangeNotifier(m.InvalidateIntegrations)
	phone, err := m.SubscribeMobile(t.Context(), "owner", "device")
	if err != nil {
		t.Fatal(err)
	}
	defer phone.Close()
	await := func(step string, accept func(mobileFrame) bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		for {
			frame, err := phone.NextFrame(ctx)
			if err != nil {
				t.Fatalf("%s: %v", step, err)
			}
			if decoded := decodeMobile(t, []Frame{frame}); accept(decoded[0]) {
				return
			}
		}
	}
	event := func(f mobileFrame) bool { return f.Kind == mobileKindSettings && f.ID == "integrations" }
	view := func() mobileview.Integrations {
		t.Helper()
		status, err := service.Status(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		running, err := service.SignInRunning(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		return MobileIntegrations(status, &running, time.Now())
	}
	// The first read may come before the snapshot or after it.
	await("first read", func(f mobileFrame) bool {
		return f.Type == "snapshot.begin" && strings.Contains(string(f.Data), `"integrations":"healthy"`) ||
			f.Type == "source.health" && f.Kind == mobileSourceIntegrations && strings.Contains(string(f.Data), mobileHealthHealthy)
	})
	if err := service.ConnectGitLab(t.Context(), "owner", "gitlab-token"); err != nil {
		t.Fatal(err)
	}
	await("gitlab", event)
	if got := view(); !got.GitLab.Connected || *got.Codex.SignInRunning {
		t.Fatalf("view = %+v", got)
	}

	connection := func(value string) {
		t.Helper()
		if _, err := credentialService.Put(t.Context(), "owner", "codex", "connection", []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	connection(`{"schema_version":1,"revision":1,"phase":"awaiting_authorization","generation":"sign-in","session_id":"codex-owner"}`)
	await("sign-in", event)
	if got := view(); !*got.Codex.SignInRunning || got.Codex.CanLaunch {
		t.Fatalf("view = %+v", got.Codex)
	}

	// The status names a broken record; the sign-in cannot be told from it.
	connection(`{"schema_version":"not a number"}`)
	status, err := source.IntegrationStatus(t.Context(), "owner")
	if err != nil || status.signIn.err == nil || status.Codex.Reason != "connection_metadata_invalid" {
		t.Fatalf("broken record = %+v, %v", status.signIn, err)
	}
	if _, err := service.SignInRunning(t.Context(), "owner"); err == nil || errors.Is(err, integrations.ErrLoginFlowNotFound) {
		t.Fatalf("sign-in of a broken record = %v", err)
	}
}
