package workspace

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

func TestMobileFramesLimits(t *testing.T) {
	weekly := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	c, a := mobileExampleTime(8, 0).Add(123*time.Millisecond), mobileExampleTime(9, 0)
	status := IntegrationStatus{
		Login: &LoginFlow{ID: "secret"}, GitHub: true, GitLab: true, OpenAI: true,
		Codex: CodexConnectionStatus{State: "recovering", Generation: "secret", SubscriptionLimits: &agents.SubscriptionUsage{Plan: "pro", MeasuredAt: c,
			Windows: []agents.SubscriptionWindow{
				{DurationMinutes: 300, UsedPercent: 42, ResetsAt: mobileExampleTime(0, 0).Add(4 * time.Hour), MeasuredAt: c},
				{DurationMinutes: 10080, UsedPercent: 31, ResetsAt: weekly, MeasuredAt: c},
			}}},
		Claude: ClaudeConnectionStatus{State: "verified", Diagnostic: "secret", SubscriptionLimits: &agents.SubscriptionUsage{Plan: "max", MeasuredAt: a,
			Windows: []agents.SubscriptionWindow{{Scope: "sonnet", DurationMinutes: 10080, UsedPercent: 15, ResetsAt: weekly, MeasuredAt: a}}}},
	}
	frame, err := encodeMobileChunk("m9Qx2kVt", limitsResource(status))
	mobileFrameGolden(t, "workspace_snapshot_chunk_subscription_limits.json", frame, err)
	status.Codex = CodexConnectionStatus{State: "not_connected"}
	status.Claude.State = "not_connected"
	frame, err = encodeMobileUpsert(13, limitsResource(status))
	mobileFrameGolden(t, "workspace_upsert_subscription_limits_disconnected.json", frame, err)
	status.Codex = CodexConnectionStatus{State: "reconnect_required", credentialsSaved: true}
	frame, err = encodeMobileUpsert(14, limitsResource(status))
	mobileFrameGolden(t, "workspace_upsert_subscription_limits_unmeasured.json", frame, err)
	status.Codex.SubscriptionLimits = &agents.SubscriptionUsage{MeasuredAt: mobileExampleTime(7, 0)}
	status.Claude = ClaudeConnectionStatus{State: "saved"}
	frame, err = encodeMobileUpsert(15, limitsResource(status))
	mobileFrameGolden(t, "workspace_upsert_subscription_limits_unlimited.json", frame, err)
}

func TestMobileFramesVoice(t *testing.T) {
	frame, err := encodeMobileChunk("m9Qx2kVt", voiceResource(true))
	mobileFrameGolden(t, "workspace_snapshot_chunk_voice.json", frame, err)
	frame, err = encodeMobileUpsert(16, voiceResource(false))
	mobileFrameGolden(t, "workspace_upsert_voice.json", frame, err)
}

func TestMobileLimitsBounds(t *testing.T) {
	usage := &agents.SubscriptionUsage{Plan: hostile(mobileview.CardLabelBytes), MeasuredAt: standTime(0)}
	for range mobileview.CardWindows + 1 {
		usage.Windows = append(usage.Windows, agents.SubscriptionWindow{Scope: hostile(mobileview.CardLabelBytes + 1), DurationMinutes: math.MaxInt64, UsedPercent: 100, ResetsAt: standTime(5), MeasuredAt: standTime(0)})
	}
	status := IntegrationStatus{Codex: CodexConnectionStatus{SubscriptionLimits: usage}, Claude: ClaudeConnectionStatus{State: "saved", SubscriptionLimits: usage}}
	resource := limitsResource(status)
	data := resource.data.(mobileLimitsData)
	for _, agent := range []mobileview.Subscription{data.Codex, data.Claude} {
		if !agent.Usage.WindowsTruncated || len(agent.Usage.Windows) != mobileview.CardWindows || len(agent.Usage.Windows[0].Scope) != mobileview.CardLabelBytes {
			t.Fatal("unexpected window bounds")
		}
	}
	if _, err := encodeMobileChunk(hostile(mobileview.CardIDBytes), resource); err != nil {
		t.Fatal(err)
	}
}

func TestMobileLimitsSavedLogin(t *testing.T) {
	reader := &claudeStatusReader{status: integrations.Status{Codex: integrations.CodexConnectionStatus{CredentialsSaved: true, State: "reconnect_required"}}}
	status, err := (ServiceSource{Integrations: reader}).IntegrationStatus(t.Context(), "owner")
	if err != nil || !limitsResource(status).data.(mobileLimitsData).Codex.Connected {
		t.Fatalf("saved login: %v", err)
	}
}

func TestMobileLimitAndQuestionUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		s.hold("integrations")
		phone := s.mustSubscribe("device")
		initial := available(t, phone)
		if !strings.Contains(string(initial[0].Payload), `"integrations":"pending"`) {
			t.Fatal(payloads(initial))
		}
		for _, f := range initial {
			if slices.Contains([]string{mobileKindLimits, mobileKindVoice, mobileKindRepositories, mobileKindAgent}, f.Kind) {
				t.Fatalf("%s before the first read", f.Kind)
			}
		}
		// Connections and settings events have their own tests.
		frames := func() []mobileFrame {
			return slices.DeleteFunc(numbered(decodeMobile(t, available(t, phone))), func(f mobileFrame) bool {
				return f.Kind == mobileKindRepositories || f.Kind == mobileKindAgent || f.Kind == mobileKindSettings
			})
		}
		update := func(change func(*standSource)) []mobileFrame {
			source.change(change)
			s.manager.InvalidateIntegrations("owner")
			s.flush()
			return frames()
		}
		source.change(func(src *standSource) { src.integrationErr = errStand })
		s.release("integrations")
		if failed := frames(); len(failed) != 1 || failed[0].Kind != "integrations" || string(failed[0].Data) != `{"status":"degraded"}` {
			t.Fatalf("before first successful read: %+v", failed)
		}
		first := update(func(src *standSource) { src.integrationErr = nil })
		if len(first) != 3 || first[0].Kind != mobileKindLimits ||
			first[1].Kind != mobileKindVoice || string(first[1].Data) != `{"available":false,"max_seconds":900}` ||
			first[2].Kind != "integrations" || string(first[2].Data) != `{"status":"healthy"}` {
			t.Fatalf("initial integrations: %+v", first)
		}
		check := func(set []mobileFrame, want string) {
			t.Helper()
			if len(set) != 1 || string(set[0].Data) != want {
				t.Fatalf("got %+v, want %s", set, want)
			}
		}
		check(update(func(src *standSource) {
			src.integration.Codex = CodexConnectionStatus{State: "connected", Generation: "first", SubscriptionLimits: &agents.SubscriptionUsage{Plan: "pro", MeasuredAt: standTime(1)}}
		}), `{"codex":{"connected":true,"usage":{"plan":"pro","measured_at":"2026-12-02T12:01:00Z","windows":[]}},"claude":{"connected":false}}`)
		check(update(func(src *standSource) { src.integrationErr = errStand }), `{"status":"degraded"}`)
		other := s.mustSubscribe("another")
		joined := strings.Join(payloads(available(t, other)), "")
		if !strings.Contains(joined, `"integrations":"degraded"`) || !strings.Contains(joined, `"plan":"pro"`) {
			t.Fatal(joined)
		}
		check(update(func(src *standSource) { src.integrationErr = nil }), `{"status":"healthy"}`)
		check(update(func(src *standSource) {
			src.integration.Codex = CodexConnectionStatus{State: "connected", Generation: "second"}
		}), `{"codex":{"connected":true},"claude":{"connected":false}}`)
		check(update(func(src *standSource) { src.integration.Codex = CodexConnectionStatus{State: "not_connected"} }), `{"codex":{"connected":false},"claude":{"connected":false}}`)
		for _, numbers := range [][]int64{{7, 8}, {7, 9}, nil} {
			source.change(func(src *standSource) {
				v := src.conversations["headless"]
				v.OpenQuestions = numbers
				src.conversations["headless"] = v
			})
			s.manager.Invalidate("owner")
			s.flush()
			changed := frames()
			var card mobileview.SessionCard
			if len(changed) != 1 || changed[0].Kind != "session" || json.Unmarshal(changed[0].Data, &card) != nil || !slices.Equal(card.OpenQuestions, numbers) {
				t.Fatalf("questions %v: %+v", numbers, changed)
			}
		}
	})
}

func TestMobileVoiceUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		phone := s.mustSubscribe("device")
		available(t, phone)

		// Even diagnostics containing a key or its masked form must stay private.
		reader := &claudeStatusReader{status: integrations.Status{
			OpenAI: true, GitLab: true,
			Claude: integrations.ClaudeConnectionStatus{State: "not_connected", Diagnostic: "sk-canary-8Jpr"},
			Codex:  integrations.CodexConnectionStatus{State: "not_connected", Reason: "sk-...8Jpr"},
		}}
		connected, err := (ServiceSource{Integrations: reader}).IntegrationStatus(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		read := func(sub *Subscription) []mobileFrame {
			t.Helper()
			frames := decodeMobile(t, available(t, sub))
			for _, f := range frames {
				for _, part := range []string{"sk-", "canary", "8Jpr"} {
					if strings.Contains(f.ID, part) || strings.Contains(string(f.Data), part) {
						t.Fatal("mobile workspace exposed part of the key")
					}
				}
			}
			return frames
		}
		update := func(status IntegrationStatus, err error) []mobileFrame {
			source.change(func(src *standSource) { src.integration, src.integrationErr = status, err })
			s.manager.InvalidateIntegrations("owner")
			s.flush()
			return slices.DeleteFunc(numbered(read(phone)), func(f mobileFrame) bool { return f.Kind == mobileKindAgent || f.Kind == mobileKindSettings })
		}
		checkVoice := func(frames []mobileFrame, data string) {
			t.Helper()
			if len(frames) != 1 || frames[0].Type != "resource.upsert" || frames[0].Kind != "voice" ||
				frames[0].ID != "owner" || string(frames[0].Data) != data {
				t.Fatalf("want one voice update %s, got %+v", data, frames)
			}
		}
		checkVoice(update(connected, nil), `{"available":true,"max_seconds":900}`)
		connected.VoiceMaxSeconds++
		if frames := update(connected, nil); len(frames) != 0 {
			t.Fatalf("unchanged availability: %+v", frames)
		}
		failed := update(IntegrationStatus{}, errStand)
		if len(failed) != 1 || failed[0].Kind != "integrations" || string(failed[0].Data) != `{"status":"degraded"}` {
			t.Fatalf("on read failure: %+v", failed)
		}
		joined := read(s.mustSubscribe("another"))
		if !slices.ContainsFunc(joined, func(f mobileFrame) bool {
			return f.Type == "snapshot.chunk" && f.Kind == "voice" && f.ID == "owner" && string(f.Data) == `{"available":true,"max_seconds":900}`
		}) {
			t.Fatal("degraded snapshot lost last known availability")
		}
		recovered := update(connected, nil)
		if len(recovered) != 1 || recovered[0].Kind != "integrations" || string(recovered[0].Data) != `{"status":"healthy"}` {
			t.Fatalf("on recovery: %+v", recovered)
		}
		connected.OpenAI = false
		checkVoice(update(connected, nil), `{"available":false,"max_seconds":900}`)
	})
}
