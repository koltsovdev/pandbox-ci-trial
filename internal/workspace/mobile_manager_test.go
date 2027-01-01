package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/recap"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// standWorkspace is an owner with a headless and an interactive session,
// a terminal, PID samples, integrations, profiles and an installation
// queue: every source of the web stream.
func standWorkspace() *standSource {
	source := newStandSource()
	working := true
	source.sessions = []session.Record{
		{ID: "headless", Title: "Release checks", Status: session.StateReady, LaunchMode: session.LaunchHeadless, RuntimeReachable: true,
			ActiveExecutions: 1, ViewRevision: 3, CreatedAt: standTime(0), UpdatedAt: standTime(1)},
		{ID: "interactive", Title: "Shell", Status: session.StateReady, LaunchMode: session.LaunchInteractive, RuntimeReachable: true,
			ViewRevision: 1, CreatedAt: standTime(2), UpdatedAt: standTime(2)},
	}
	source.terminals["interactive"] = []terminal.Record{{ID: "tab", SessionID: "interactive", Title: "bash", State: terminal.StateRunning, DisplayState: terminal.DisplayLive, RuntimeIncarnation: "runtime"}}
	source.conversations["headless"] = SessionConversation{Mode: SessionModePair, ActivityAt: standTime(3), Work: workSummary(working)}
	source.profiles = []environment.Profile{{ID: "profile", Name: "Go", Revision: 1, Status: "ready", CreatedAt: standTime(0), UpdatedAt: standTime(0)}}
	source.pid["headless"] = observability.PIDSample{SandboxID: "headless", RuntimeIncarnation: "runtime", PIDsCurrent: 12}
	source.integration = IntegrationStatus{GitLab: true, Codex: CodexConnectionStatus{State: "not_connected"}, Claude: ClaudeConnectionStatus{State: "not_connected"}}
	source.preparation = tools.PreparationStatus{WorkerState: "idle"}
	return source
}

func workSummary(working bool) *conversation.WorkSummary {
	return &conversation.WorkSummary{Working: working}
}

// The web stream is byte for byte the same with and without a phone on
// the same owner, sequences included.
func TestMobileLeavesTheWebStreamUnchanged(t *testing.T) {
	run := func(phone bool) (web []string, mobile []mobileFrame) {
		synctest.Test(t, func(t *testing.T) {
			source := standWorkspace()
			s := newStand(t, source)
			browser := s.mustSubscribe("")
			var device *Subscription
			if phone {
				device = s.mustSubscribe("device")
			}
			collect := func() string {
				frames := payloads(available(t, browser))
				if device != nil {
					mobile = append(mobile, decodeMobile(t, available(t, device))...)
				}
				return webStep(frames)
			}
			web = append(web, collect())
			steps := []func(){
				// Visible only to a device: a late rejection of a deletion.
				func() {
					source.sessions[0].Lifecycle.LastDeleteResult = &session.DeleteResult{OperationID: "op", Outcome: "rejected", Reason: "workspace_not_clean", CompletedAt: standTime(4)}
				},
				func() { source.sessions[0].Title = "Release checks, again" },
				func() { source.terminals["interactive"][0].Title = "zsh" },
				func() {
					source.pid["headless"] = observability.PIDSample{SandboxID: "headless", RuntimeIncarnation: "runtime", PIDsCurrent: 13}
				},
				func() { source.integration.GitHub = true },
			}
			for _, step := range steps {
				source.change(func(*standSource) { step() })
				s.manager.Invalidate("owner")
				s.manager.InvalidateIntegrations("owner")
				s.flush()
				web = append(web, collect())
			}
			s.manager.InvalidateConversations("owner", "headless")
			s.flush()
			web = append(web, collect())
			s.advance(61 * time.Second)
			web = append(web, collect())
		})
		return web, mobile
	}
	alone, _ := run(false)
	shared, mobile := run(true)
	if len(alone) == 0 || !slices.Equal(alone, shared) {
		t.Fatalf("web stream changed beside a phone:\nalone:  %d steps\nshared: %d steps\nfirst difference: %s", len(alone), len(shared), firstDifference(alone, shared))
	}
	if len(mobile) == 0 {
		t.Fatal("the phone received nothing")
	}
}

func firstDifference(a, b []string) string {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return fmt.Sprintf("#%d\n%s\n%s", i, a[i], b[i])
		}
	}
	return "length"
}

// A change only a device sees gives a mobile frame and no web frame; a
// change only the web sees gives no mobile frame.
func TestMobileAndWebChangesStayApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		browser := s.mustSubscribe("")
		device := s.mustSubscribe("device")
		s.advance(time.Second)
		available(t, browser)
		available(t, device)

		source.change(func(source *standSource) {
			source.sessions[0].Lifecycle.LastDeleteResult = &session.DeleteResult{OperationID: "op", Outcome: "rejected", Reason: "workspace_not_clean", CompletedAt: standTime(4)}
		})
		s.manager.Invalidate("owner")
		s.flush()
		if web := available(t, browser); len(web) != 0 {
			t.Fatalf("a device-only change reached the web: %s", payloads(web))
		}
		frames := numbered(decodeMobile(t, available(t, device)))
		if len(frames) != 1 || frames[0].Kind != "session" || frames[0].ID != "headless" || !strings.Contains(string(frames[0].Data), `"last_deletion_result"`) {
			t.Fatalf("device frames = %+v", frames)
		}

		for _, controlled := range []bool{true, false} {
			source.change(func(source *standSource) {
				v := source.conversations["headless"]
				v.ServiceControlled = controlled
				source.conversations["headless"] = v
			})
			s.manager.Invalidate("owner")
			s.flush()
			for _, stream := range []*Subscription{browser, device} {
				msg := nextSessionUpsert(t, stream)
				flag, present := msg.Data.(map[string]any)["service_controlled"]
				if msg.ID != "headless" || present != controlled || present && flag != true {
					t.Fatalf("service_controlled=%v: %+v", controlled, msg)
				}
			}
		}

		webOnly := []func(*standSource){
			func(source *standSource) { source.terminals["interactive"][0].Title = "zsh" },
			func(source *standSource) {
				source.pid["headless"] = observability.PIDSample{SandboxID: "headless", RuntimeIncarnation: "runtime", PIDsCurrent: 40}
			},
			func(source *standSource) { source.integration.VoiceMaxSeconds = 900 },
			func(source *standSource) { source.preparation.EffectiveConcurrency = 2 },
			func(source *standSource) {
				// An execution observation the conversation does not bind.
				source.sessions[1].ExecutionObservation = &appRuntime.ExecutionObservation{ExecutionID: "x", State: "observed"}
			},
		}
		for i, change := range webOnly {
			source.change(change)
			s.manager.Invalidate("owner")
			s.manager.InvalidateIntegrations("owner")
			s.manager.InvalidateSession("owner", "interactive")
			s.flush()
			s.advance(6 * time.Second)
			if web := available(t, browser); len(web) == 0 && i < 4 {
				t.Fatalf("web change %d published nothing", i)
			}
			if frames := numbered(decodeMobile(t, available(t, device))); len(frames) != 0 {
				t.Fatalf("web-only change %d reached the device: %+v", i, frames)
			}
		}
	})
}

// A device learns where a conversation is written from when that changes. A
// terminal session has no such field.
func TestMessengerLinkReachesADevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		link := func(value chatintegrations.ConversationIntegration) func(*standSource) {
			return func(source *standSource) {
				v := source.conversations["headless"]
				v.Integration = value
				source.conversations["headless"] = v
			}
		}
		source.change(link(chatintegrations.IntegrationNone))
		s := newStand(t, source)
		device := s.mustSubscribe("device")
		snapshot := make(map[string]string)
		for _, frame := range decodeMobile(t, available(t, device)) {
			if frame.Kind == "session" {
				snapshot[frame.ID] = string(frame.Data)
			}
		}
		if !strings.Contains(snapshot["headless"], `"session_integration":"none"`) {
			t.Fatalf("headless card: %s", snapshot["headless"])
		}
		if card := snapshot["interactive"]; card == "" || strings.Contains(card, "session_integration") {
			t.Fatalf("terminal card: %q", card)
		}
		// A full refresh and the signal of one sandbox send the same card; the
		// signal also names the sandbox whose conversations changed.
		refresh := func() { s.manager.Invalidate("owner") }
		signal := func() { s.manager.InvalidateConversations("owner", "headless") }
		for _, change := range []struct {
			value      chatintegrations.ConversationIntegration
			invalidate func()
			signaled   bool
		}{
			{chatintegrations.IntegrationTelegram, refresh, false}, {chatintegrations.IntegrationMattermost, refresh, false}, {chatintegrations.IntegrationNone, refresh, false},
			{chatintegrations.IntegrationTelegram, signal, true}, {chatintegrations.IntegrationNone, signal, true},
		} {
			value, invalidate := change.value, change.invalidate
			source.change(link(value))
			invalidate()
			s.flush()
			frames := numbered(decodeMobile(t, available(t, device)))
			if change.signaled {
				if len(frames) == 0 || frames[0].Kind != mobileKindConversationList || frames[0].ID != "headless" {
					t.Fatalf("%s: no signal in %+v", value, frames)
				}
				frames = frames[1:]
			}
			if len(frames) != 1 || frames[0].Type != "resource.upsert" || frames[0].ID != "headless" ||
				!strings.Contains(string(frames[0].Data), `"session_integration":"`+string(value)+`"`) {
				t.Fatalf("%s: device frames = %+v", value, frames)
			}
		}
	})
}

// A turn that leaves work behind, and the end of that work, each reach the
// browser and the device as one event.
func TestBackgroundWorkReachesBothStreams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		browser, device := s.mustSubscribe(""), s.mustSubscribe("device")
		available(t, browser)
		available(t, device)
		for _, step := range []struct {
			work        conversation.WorkSummary
			web, mobile string
		}{
			{conversation.WorkSummary{BackgroundOnly: true}, `{"working":false,"background":true}`, `{"state":"working","code":"background","live":true}`},
			{conversation.WorkSummary{Working: true, BackgroundOnly: true}, `{"working":true,"background":true}`, ""},
			// The provider answered the next turn, its start is not read yet:
			// the snake follows with no idle between.
			{conversation.WorkSummary{TurnRunning: true}, `{"working":true}`, `{"state":"working","code":"working","live":true}`},
			{conversation.WorkSummary{Working: true, TurnRunning: true}, "", ""},
			{conversation.WorkSummary{Working: true, Uncertain: true}, `{"working":true,"uncertain":true}`, ""},
			{conversation.WorkSummary{}, `{"working":false}`, `{"state":"idle","code":"idle","live":true}`},
		} {
			source.change(func(source *standSource) {
				v := source.conversations["headless"]
				v.Work = &step.work
				source.conversations["headless"] = v
			})
			s.manager.Invalidate("owner")
			s.flush()
			var web, mobile []string
			for _, frame := range available(t, browser) {
				var message struct {
					Kind string
					Data struct {
						Activity json.RawMessage `json:"conversation_activity"`
					}
				}
				if err := json.Unmarshal(frame.Payload, &message); err == nil && message.Kind == "session" {
					web = append(web, string(message.Data.Activity))
				}
			}
			for _, frame := range numbered(decodeMobile(t, available(t, device))) {
				var card struct{ Presentation json.RawMessage }
				if err := json.Unmarshal(frame.Data, &card); err != nil {
					t.Fatal(err)
				}
				mobile = append(mobile, string(card.Presentation))
			}
			// A device does not tell the two kinds of background work apart.
			if strings.Join(web, " ") != step.web || strings.Join(mobile, " ") != step.mobile {
				t.Fatalf("%+v: web %q, device %q", step.work, web, mobile)
			}
		}
	})
}

// Each change of a creation's stage is one event with the card; a stage read
// again with a newer revision is none.
func TestMobileCreationStages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		source.sessions[0].Status, source.sessions[0].ActiveExecutions = session.StateProvisioning, 0
		delete(source.conversations, "headless")
		at := func(state, stage, service string) func(*standSource) {
			return func(source *standSource) {
				source.sessions[0].ViewRevision++
				source.sessions[0].Provisioning = &session.ProvisioningProjection{State: state, Stage: stage, ServiceID: service,
					Revision: source.sessions[0].ViewRevision, LastProgressAt: time.Now()}
			}
		}
		source.change(at("running", "resolving_tools", ""))
		s := newStand(t, source)
		device := s.mustSubscribe("device")
		available(t, device)
		for _, step := range []struct{ state, stage, service, want string }{
			{"running", "preparing_services", "mongo", `{"state":"running","stage":"preparing_services","service_id":"mongo"}`},
			{"running", "preparing_services", "redis", `{"state":"running","stage":"preparing_services","service_id":"redis"}`},
			{"retry_wait", "cloning_repository", "", `{"state":"retry_wait","stage":"cloning_repository"}`},
			{"ready", "ready", "", `{"state":"ready"}`},
		} {
			for repeat := range 2 {
				source.change(at(step.state, step.stage, step.service))
				s.manager.Invalidate("owner")
				s.flush()
				frames := numbered(decodeMobile(t, available(t, device)))
				if repeat == 1 {
					if len(frames) != 0 {
						t.Fatalf("%s read again: %+v", step.stage, frames)
					}
					continue
				}
				var card struct {
					Provisioning json.RawMessage `json:"provisioning"`
				}
				if len(frames) != 1 || frames[0].Type != "resource.upsert" || frames[0].ID != "headless" ||
					json.Unmarshal(frames[0].Data, &card) != nil || string(card.Provisioning) != step.want {
					t.Fatalf("%s: %+v, want %s", step.stage, frames, step.want)
				}
			}
		}
	})
}

// Sentinels in every web-only field never reach a device, on any path.
func TestMobileStreamCarriesNoWebData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		source.change(func(source *standSource) {
			source.sessions[0].TaskDescription = "SENTINEL_TASK"
			source.sessions[0].Failure = "SENTINEL_FAILURE"
			source.sessions[0].Tools = []session.Tool{{Name: "SENTINEL_TOOL", Version: "1"}}
			source.sessions[1].InitialTerminal = &session.InitialTerminalIntent{OperationID: "SENTINEL_INITIAL", Title: "SENTINEL_INITIAL"}
			source.terminals["interactive"][0].Title = "SENTINEL_TERMINAL"
			source.integration.Login = &LoginFlow{ID: "SENTINEL_LOGIN", Error: "SENTINEL_INTEGRATION"}
			source.preparation.Reason = "SENTINEL_PREPARATION"
			source.profiles[0].Failure = "SENTINEL_PROFILE_FAILURE"
			source.profiles[0].Definition = environment.Definition{ComponentOrder: []string{"SENTINEL_DEFINITION"}}
		})
		s := newStand(t, source)
		browser := s.mustSubscribe("")
		device := s.mustSubscribe("device")
		var mobile []Frame
		take := func() {
			available(t, browser)
			mobile = append(mobile, available(t, device)...)
		}
		take()
		// Upsert, health in both directions, a removal, a signal, heartbeats.
		source.change(func(source *standSource) { source.sessions[0].Title = "Changed" })
		s.manager.Invalidate("owner")
		s.flush()
		take()
		source.change(func(source *standSource) { source.sessionErr = errStand; source.profileErr = errStand })
		s.manager.Invalidate("owner")
		s.flush()
		take()
		source.change(func(source *standSource) {
			source.sessionErr, source.profileErr = nil, nil
			source.sessions = source.sessions[1:]
		})
		s.manager.Invalidate("owner")
		s.flush()
		take()
		s.manager.InvalidateConversations("owner", "interactive")
		s.flush()
		s.advance(11 * time.Second)
		device.SetStatisticsFrame("statistics.snapshot", []byte(`{"type":"statistics.snapshot","SENTINEL":"STATISTICS"}`), 1)
		take()
		// A second device gets a fresh snapshot of the changed state.
		second := s.mustSubscribe("second")
		mobile = append(mobile, available(t, second)...)

		types := map[string]bool{}
		for _, frame := range decodeMobile(t, mobile) {
			types[frame.Type] = true
		}
		for _, want := range []string{"snapshot.begin", "snapshot.chunk", "snapshot.end", "resource.upsert", "resource.remove", "source.health", "heartbeat"} {
			if !types[want] {
				t.Fatalf("no %s frame on the device: %v", want, types)
			}
		}
		joined := strings.Join(payloads(mobile), "\n")
		for _, marker := range []string{"SENTINEL", "terminal", "pid", `"codex_connection"`, `"claude_connection"`, `"login"`, `"kind":"preparation"`, "statistics", "failure",
			"initial_terminal", "epoch", "source_observed_at", "capabilities", "runtime", "metrics", "mongodb", "task_description", "tools",
			"definition", "execution_observation", "conversation_activity"} {
			if strings.Contains(joined, marker) {
				t.Fatalf("device stream carries %q:\n%s", marker, joined)
			}
		}
	})
}

// A web frame that reaches a mobile subscription is stopped at the exit
// and ends that subscription as an invariant failure.
func TestMobileAudienceBarrierStopsAWebFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStand(t, standWorkspace())
		device := s.mustSubscribe("device")
		available(t, device)
		web := encodeFrame(Message{Type: "resource.upsert", Kind: "session", ID: "headless", Data: map[string]string{"failure": "SENTINEL"}})
		device.enqueueLocked(web, 2<<20)
		if _, err := device.NextFrame(t.Context()); !errors.Is(err, ErrAudience) {
			t.Fatalf("web frame on a device: %v", err)
		}
		if s.manager.Stats().Connections != 0 {
			t.Fatal("the device stayed subscribed")
		}
		browser := s.mustSubscribe("")
		available(t, browser)
		mobile, _ := encodeMobileHeartbeat(time.Now(), 0)
		browser.enqueueLocked(mobile, 2<<20)
		if _, err := browser.NextFrame(t.Context()); !errors.Is(err, ErrAudience) {
			t.Fatalf("mobile frame on a browser: %v", err)
		}
	})
}

// Before the first profile read the snapshot says pending; an empty
// successful list is healthy; recovery of either source is a frame.
func TestMobileSourceHealth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		source.profiles = nil
		s := newStand(t, source)
		// Hold the first profile read: the snapshot goes out before it.
		s.hold("profiles")
		s.hold("integrations")
		device := s.mustSubscribe("device")
		frames := decodeMobile(t, available(t, device))
		if !strings.Contains(string(frames[0].Data), `"source_health":{"projection":"healthy","profiles":"pending","integrations":"pending"}`) {
			t.Fatalf("begin = %s", frames[0].Data)
		}
		for _, frame := range frames {
			if frame.Kind == "environment_profile" {
				t.Fatalf("profile before the profile read: %+v", frame)
			}
		}
		s.release("profiles")
		health := func() []string {
			var result []string
			for _, frame := range numbered(decodeMobile(t, available(t, device))) {
				if frame.Type == "source.health" {
					result = append(result, frame.Kind+"="+string(frame.Data))
				} else if frame.Type != "resource.upsert" || frame.Kind != "session" {
					t.Fatalf("unexpected frame %+v", frame)
				}
			}
			return result
		}
		if got := health(); !slices.Equal(got, []string{`profiles={"status":"healthy"}`}) {
			t.Fatalf("after an empty profile list: %v", got)
		}
		source.change(func(source *standSource) { source.profileErr, source.sessionErr = errStand, errStand })
		s.manager.Invalidate("owner")
		s.flush()
		if got := health(); !slices.Equal(got, []string{`profiles={"status":"degraded"}`, `projection={"status":"degraded"}`}) &&
			!slices.Equal(got, []string{`projection={"status":"degraded"}`, `profiles={"status":"degraded"}`}) {
			t.Fatalf("after failures: %v", got)
		}
		source.change(func(source *standSource) { source.profileErr, source.sessionErr = nil, nil })
		s.manager.Invalidate("owner")
		s.flush()
		if got := health(); !slices.Equal(got, []string{`projection={"status":"healthy"}`, `profiles={"status":"healthy"}`}) &&
			!slices.Equal(got, []string{`profiles={"status":"healthy"}`, `projection={"status":"healthy"}`}) {
			t.Fatalf("after recovery: %v", got)
		}
	})
}

// A failure repeats with the same code and nothing else to tell it apart.
func TestRepeatedPreparationFailureIsANewCard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		fail := func(minute int) {
			failedAt := mobileExampleTime(minute, 0)
			source.change(func(source *standSource) {
				source.profiles = []environment.Profile{{ID: "profile-a", Name: "Go", Revision: 3, Status: "failed", Failure: "never sent",
					Preparation: &environment.Preparation{Identity: "prep", State: "failed", Stage: "verifying", ReasonCode: "unit_probe_failed", Reason: "never sent", FailedAt: &failedAt}}}
			})
		}
		fail(1)
		s := newStand(t, source)
		device := s.mustSubscribe("device")
		available(t, device)
		again := func() []mobileFrame {
			s.manager.Invalidate("owner")
			s.flush()
			return slices.DeleteFunc(decodeMobile(t, available(t, device)), func(frame mobileFrame) bool { return frame.Kind != "environment_profile" })
		}
		if frames := again(); len(frames) != 0 {
			t.Fatalf("the same failure was sent again: %+v", frames)
		}
		fail(2)
		frames := again()
		if len(frames) != 1 || !strings.Contains(string(frames[0].Data), `"failed_at":"`+mobileExampleTime(2, 0).Format(time.RFC3339)+`"`) || strings.Contains(string(frames[0].Data), "never sent") {
			t.Fatalf("after a repeated failure: %+v", frames)
		}
	})
}

// A profile source that is not configured is degraded after its first
// attempt, not pending for ever.
func TestMobileProfilesWithoutASourceAreDegraded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStand(t, newStandSource())
		owner := &ownerProjection{}
		s.manager.mu.Lock()
		if got := s.manager.mobileHealthLocked(owner, Snapshot{}); got.Profiles != mobileHealthPending {
			t.Fatalf("before the attempt: %+v", got)
		}
		owner.profilesAttempted = true
		if got := s.manager.mobileHealthLocked(owner, Snapshot{}); got.Profiles != mobileHealthDegraded {
			t.Fatalf("disabled source after the attempt: %+v", got)
		}
		s.manager.mu.Unlock()
		inventoryOnly := &Manager{source: &inventorySource{source: &memorySource{}}}
		if got := inventoryOnly.mobileHealthLocked(&ownerProjection{}, Snapshot{}); got.Profiles != mobileHealthDegraded {
			t.Fatalf("no profile source: %+v", got)
		}
	})
}

// A deletion as a device sees it: a late rejection is a session frame and
// is in the next snapshot; a finished deletion is a removal and is absent
// from the next snapshot; a forced retry hides its own rejection.
func TestMobileDeletionFlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		device := s.mustSubscribe("device")
		available(t, device)
		source.change(func(source *standSource) {
			source.sessions[0].Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "op-1", RequestedAt: standTime(5)}
		})
		s.manager.Invalidate("owner")
		s.flush()
		frames := numbered(decodeMobile(t, available(t, device)))
		if len(frames) != 1 || !strings.Contains(string(frames[0].Data), `"code":"closing"`) {
			t.Fatalf("accepted deletion = %+v", frames)
		}
		source.change(func(source *standSource) {
			source.sessions[0].Lifecycle.PendingDelete = nil
			source.sessions[0].Lifecycle.LastDeleteResult = &session.DeleteResult{OperationID: "op-1", Outcome: "rejected", Reason: "workspace_not_clean", CompletedAt: standTime(6)}
		})
		s.manager.Invalidate("owner")
		s.flush()
		frames = numbered(decodeMobile(t, available(t, device)))
		rejection := `"last_deletion_result":{"operation_id":"op-1","outcome":"rejected","reason_code":"workspace_not_clean"`
		if len(frames) != 1 || !strings.Contains(string(frames[0].Data), rejection) || strings.Contains(string(frames[0].Data), "close_check") {
			t.Fatalf("late rejection = %+v", frames)
		}
		again := s.mustSubscribe("device")
		if snapshot := strings.Join(payloads(available(t, again)), ""); !strings.Contains(snapshot, rejection) {
			t.Fatalf("rejection missing from the next snapshot: %s", snapshot)
		}
		// A forced retry of the same operation hides its rejection.
		source.change(func(source *standSource) {
			source.sessions[0].Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "op-1", Force: true, RequestedAt: standTime(7)}
		})
		s.manager.Invalidate("owner")
		s.flush()
		frames = numbered(decodeMobile(t, available(t, again)))
		if len(frames) != 1 || strings.Contains(string(frames[0].Data), "last_deletion_result") {
			t.Fatalf("forced retry = %+v", frames)
		}
		source.change(func(source *standSource) { source.sessions = source.sessions[1:] })
		s.manager.Invalidate("owner")
		s.flush()
		frames = numbered(decodeMobile(t, available(t, again)))
		if len(frames) != 1 || frames[0].Type != "resource.remove" || frames[0].ID != "headless" || frames[0].Data != nil {
			t.Fatalf("finished deletion = %+v", frames)
		}
		third := s.mustSubscribe("device")
		if snapshot := strings.Join(payloads(available(t, third)), ""); strings.Contains(snapshot, `"headless"`) {
			t.Fatalf("deleted session in the next snapshot: %s", snapshot)
		}
	})
}

// A new stream of a device replaces the old one atomically, also with
// every slot taken; the old one stops at once; the owner is not reloaded.
func TestMobileDeviceStreamIsReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		phones := map[string]*Subscription{}
		for i := range 4 {
			id := fmt.Sprintf("device-%d", i)
			phones[id] = s.mustSubscribe(id)
		}
		if _, err := s.subscribe("device-4"); !errors.Is(err, ErrCapacity) {
			t.Fatalf("fifth device: %v", err)
		}
		for range 4 {
			s.mustSubscribe("")
		}
		if _, err := s.subscribe(""); !errors.Is(err, ErrCapacity) {
			t.Fatalf("ninth stream: %v", err)
		}
		for _, phone := range phones {
			available(t, phone)
		}
		// Frames wait in the old stream's queue when it is replaced.
		source.change(func(source *standSource) { source.sessions[0].Title = "Queued" })
		s.manager.Invalidate("owner")
		s.flush()
		loads := source.readCount("sessions")
		old := phones["device-0"]
		replacement := s.mustSubscribe("device-0")
		select {
		case <-old.Evicted():
		default:
			t.Fatal("the old stream was not told it was replaced")
		}
		if frames := available(t, old); len(frames) != 0 {
			t.Fatalf("the replaced stream still delivers: %s", payloads(frames))
		}
		snapshot := available(t, replacement)
		if fresh := decodeMobile(t, snapshot); len(fresh) == 0 || fresh[0].Type != "snapshot.begin" || !strings.Contains(strings.Join(payloads(snapshot), ""), "Queued") {
			t.Fatalf("replacement snapshot = %s", payloads(snapshot))
		}
		// The old handler's Close neither frees the new stream's slot nor
		// detaches and reloads the owner.
		old.Close()
		stats := s.manager.Stats()
		if stats.Connections != 8 || source.readCount("sessions") != loads {
			t.Fatalf("connections %d, loads %d -> %d", stats.Connections, loads, source.readCount("sessions"))
		}
		s.manager.mu.Lock()
		current := s.manager.mobileDevices["device-0"]
		s.manager.mu.Unlock()
		if current != replacement {
			t.Fatal("the old stream's Close removed the new one")
		}
		source.change(func(source *standSource) { source.sessions[0].Title = "After" })
		s.manager.Invalidate("owner")
		s.flush()
		if frames := numbered(decodeMobile(t, available(t, replacement))); len(frames) != 1 {
			t.Fatalf("replacement deltas = %+v", frames)
		}
	})
}

// The mobile share of an owner always leaves a browser a slot.
func TestMobileShareLeavesABrowserSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStand(t, standWorkspace(), func(cfg *Config) { cfg.MaxOwnerConnections = 2 })
		s.mustSubscribe("device-a")
		if _, err := s.subscribe("device-b"); !errors.Is(err, ErrCapacity) {
			t.Fatalf("second device on two slots: %v", err)
		}
		s.mustSubscribe("")
		// Replacement passes with every slot taken.
		s.mustSubscribe("device-a")
		if s.manager.Stats().Connections != 2 {
			t.Fatalf("connections = %d", s.manager.Stats().Connections)
		}
	})
}

// A phone that does not read is closed alone; the browser goes on.
func TestSlowPhoneIsClosedAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source, func(cfg *Config) { cfg.ClientQueueBytes = 8 << 10 })
		browser := s.mustSubscribe("")
		device := s.mustSubscribe("device")
		available(t, browser)
		for i := range 40 {
			source.change(func(source *standSource) {
				source.sessions[0].Title = fmt.Sprintf("Title %d %s", i, strings.Repeat("x", 300))
			})
			s.manager.Invalidate("owner")
			s.flush()
			if frames := available(t, browser); len(frames) == 0 {
				t.Fatalf("browser stalled at change %d", i)
			}
		}
		if _, err := device.NextFrame(t.Context()); err == nil {
			t.Fatal("the slow phone stayed subscribed")
		}
		if stats := s.manager.Stats(); stats.Connections != 1 || stats.SlowClientsTotal != 1 {
			t.Fatalf("stats = %+v", stats)
		}
	})
}

// A terminal session whose inventory fails degrades the web's runtime
// health; a headless neighbour still shows what it does.
func TestTerminalFailureDoesNotHideHeadlessWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		source.terminalErr["interactive"] = errStand
		s := newStand(t, source)
		device := s.mustSubscribe("device")
		cards := map[string]string{}
		for _, frame := range decodeMobile(t, available(t, device)) {
			if frame.Kind == "session" {
				cards[frame.ID] = string(frame.Data)
			}
		}
		if s.manager.owners["owner"].snapshot.SourceHealth["runtime"] != "degraded" {
			t.Fatal("the stand did not degrade runtime")
		}
		if !strings.Contains(cards["headless"], `"presentation":{"state":"working","code":"working","live":true}`) {
			t.Fatalf("headless = %s", cards["headless"])
		}
		if !strings.Contains(cards["interactive"], `"presentation":{"state":"unknown","code":"status_unavailable","live":false}`) {
			t.Fatalf("interactive = %s", cards["interactive"])
		}
	})
}

// A conversation list change is a signal with the session id alone.
func TestMobileConversationListSignal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStand(t, standWorkspace())
		device := s.mustSubscribe("device")
		available(t, device)
		s.manager.InvalidateConversations("owner", "headless")
		s.manager.InvalidateConversations("owner", strings.Repeat("s", 257))
		s.flush()
		var signals []mobileFrame
		for _, frame := range numbered(decodeMobile(t, available(t, device))) {
			if frame.Kind == "conversation_list" {
				signals = append(signals, frame)
			}
		}
		if len(signals) != 1 || signals[0].Type != "resource.upsert" || signals[0].ID != "headless" || signals[0].Data != nil {
			t.Fatalf("signals = %+v", signals)
		}
	})
}

// Progress of a working session moves view_revision and updated_at with
// every step; that alone sends nothing. What the device sees, or reads
// with the session, does.
func TestMobileCardIsNotSentForProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		device := s.mustSubscribe("device")
		available(t, device)
		progress := func(step int) {
			last := standTime(10).Add(time.Duration(step) * time.Second)
			source.sessions[0].ExecutionObservation = &appRuntime.ExecutionObservation{ExecutionID: "run", State: "observed", LastProgressAt: &last}
			source.sessions[0].ViewRevision++
			source.sessions[0].UpdatedAt = last
		}
		for step := range 3 {
			source.change(func(*standSource) { progress(step) })
			s.manager.Invalidate("owner")
			s.flush()
			if frames := numbered(decodeMobile(t, available(t, device))); len(frames) != 0 {
				t.Fatalf("progress step %d sent %+v", step, frames)
			}
		}
		enabled := true
		// In this order: a task description hides the recap behind it.
		for _, step := range []struct {
			name   string
			change func(*standSource)
		}{
			{"title", func(source *standSource) { source.sessions[0].Title = "New title" }},
			{"recap", func(source *standSource) {
				source.sessions[0].Recap, source.sessions[0].RecapEnabled = &recap.Record{Summary: "Done", UpdatedAt: standTime(11)}, &enabled
			}},
			{"deletion", func(source *standSource) {
				source.sessions[0].Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "op", RequestedAt: standTime(12)}
			}},
			{"task description", func(source *standSource) { source.sessions[0].TaskDescription = "Something else" }},
		} {
			name, change := step.name, step.change
			source.change(change)
			s.manager.Invalidate("owner")
			s.flush()
			frames := numbered(decodeMobile(t, available(t, device)))
			if len(frames) != 1 || frames[0].ID != "headless" {
				t.Fatalf("%s sent %+v", name, frames)
			}
			var card struct {
				ViewRevision int64 `json:"view_revision"`
			}
			current := int64(0)
			source.change(func(source *standSource) { current = source.sessions[0].ViewRevision })
			if json.Unmarshal(frames[0].Data, &card) != nil || card.ViewRevision != current {
				t.Fatalf("%s card carries view_revision %d, want the current %d", name, card.ViewRevision, current)
			}
		}
	})
}

// How many frames one working session costs a phone in a minute, when its
// conversation saves every second and its observation moves each step.
func TestMobileFramesOfAWorkingSessionPerMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		device := s.mustSubscribe("device")
		available(t, device)
		var frames []mobileFrame
		for second := range 60 {
			at := standTime(20).Add(time.Duration(second) * time.Second)
			source.change(func(source *standSource) {
				source.sessions[0].ExecutionObservation = &appRuntime.ExecutionObservation{ExecutionID: "run", State: "observed", LastProgressAt: &at}
				source.sessions[0].ViewRevision++
				value := source.conversations["headless"]
				value.ActivityAt = at
				source.conversations["headless"] = value
			})
			s.manager.InvalidateConversationActivity("owner", "headless")
			if second%10 == 0 {
				s.manager.Invalidate("owner")
			}
			s.advance(time.Second)
			frames = append(frames, numbered(decodeMobile(t, available(t, device)))...)
		}
		t.Logf("one working session: %d numbered mobile frames in a minute", len(frames))
		// Each frame carries a newer last_activity_at: progress alone sends
		// nothing. Activity is read on each activity tick and by each full load.
		previous := ""
		for _, frame := range frames {
			var card struct {
				LastActivityAt string `json:"last_activity_at"`
			}
			if json.Unmarshal(frame.Data, &card) != nil || card.LastActivityAt == previous {
				t.Fatalf("frame without a new activity time: %s", frame.Data)
			}
			previous = card.LastActivityAt
		}
		if limit := 60/5 + 60/10; len(frames) > limit {
			t.Fatalf("%d frames in a minute, more than %d activity ticks and full loads", len(frames), limit)
		}
	})
}

// fresh_for_ms counts from the last successful inventory load: a failed
// load does not renew it, a successful one does.
func TestMobileFreshness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source, func(cfg *Config) { cfg.RefreshEvery = time.Hour })
		device := s.mustSubscribe("device")
		fresh := func(frame mobileFrame) int64 {
			var data struct {
				FreshForMS int64 `json:"fresh_for_ms"`
			}
			if err := json.Unmarshal(frame.Data, &data); err != nil {
				t.Fatal(err)
			}
			return data.FreshForMS
		}
		if got := fresh(decodeMobile(t, available(t, device))[0]); got != (2 * time.Hour).Milliseconds() {
			t.Fatalf("begin fresh_for_ms = %d", got)
		}
		source.change(func(source *standSource) { source.sessionErr = errStand })
		s.manager.Invalidate("owner")
		s.flush()
		s.advance(5 * time.Second)
		heartbeat := func() int64 {
			for _, frame := range decodeMobile(t, available(t, device)) {
				if frame.Type == "heartbeat" {
					return fresh(frame)
				}
			}
			t.Fatal("no heartbeat")
			return 0
		}
		if got, want := heartbeat(), (2*time.Hour - 5400*time.Millisecond).Milliseconds(); got != want {
			t.Fatalf("after a failed load fresh_for_ms = %d, want %d", got, want)
		}
		source.change(func(source *standSource) { source.sessionErr = nil })
		s.manager.Invalidate("owner")
		s.flush()
		s.advance(time.Duration(4600) * time.Millisecond)
		if got, want := heartbeat(), (2*time.Hour - 4600*time.Millisecond).Milliseconds(); got != want {
			t.Fatalf("after a successful load fresh_for_ms = %d, want %d", got, want)
		}
	})
}
