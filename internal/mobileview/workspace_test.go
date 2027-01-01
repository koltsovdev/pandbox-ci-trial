package mobileview

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/projectsetup"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

func readyHeadless() session.Record {
	return session.Record{ID: "s", Status: session.StateReady, LaunchMode: session.LaunchHeadless, RuntimeReachable: true}
}

// Every rule of the presentation, in its order.
func TestSessionPresentationFollowsTheOrder(t *testing.T) {
	yes, no := true, false
	since, last := exampleTime(1), exampleTime(2)
	requested := func(r session.Record) session.Record {
		r.Lifecycle.Delete = &session.DeleteLifecycle{OperationID: "op", Step: session.StepDeleteResources, RequestedAt: exampleTime(3)}
		return r
	}
	automatic := func(r session.Record) session.Record {
		r.Lifecycle.Delete = &session.DeleteLifecycle{OperationID: "op", Step: session.StepDeleteResources}
		return r
	}
	with := func(change func(*session.Record)) session.Record {
		r := readyHeadless()
		change(&r)
		return r
	}
	failed := with(func(r *session.Record) { r.Status = session.StateFailed; r.RuntimeReachable = false })
	setupFailed := with(func(r *session.Record) {
		r.Lifecycle.ProjectPreparation = &projectsetup.Preparation{State: "failed"}
	})
	incompatible := with(func(r *session.Record) {
		r.Status = session.StateIncompatible
		r.Incompatibility = &session.IncompatibilityProjection{ReasonCode: "runtime_contract"}
	})
	for _, tc := range []struct {
		name   string
		record session.Record
		live   SessionLive
		want   Presentation
	}{
		{"deleted", with(func(r *session.Record) { r.Status = session.StateDeleted }), SessionLive{}, Presentation{State: "ended", Code: "deleted"}},
		{"deleting", with(func(r *session.Record) { r.Status = session.StateDeleting }), SessionLive{}, Presentation{State: "ended", Code: "closing"}},
		{"checking close", with(func(r *session.Record) { r.Status = session.StateCheckingClose }), SessionLive{}, Presentation{State: "ended", Code: "closing"}},
		{"requested deletion of a ready session", requested(readyHeadless()), SessionLive{Working: &yes}, Presentation{State: "ended", Code: "closing"}},
		{"pending deletion", with(func(r *session.Record) {
			r.Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "op", RequestedAt: exampleTime(3)}
		}), SessionLive{}, Presentation{State: "ended", Code: "closing"}},
		{"requested deletion of a failed session", requested(failed), SessionLive{}, Presentation{State: "ended", Code: "closing"}},
		{"requested deletion of an incompatible session", requested(incompatible), SessionLive{}, Presentation{State: "ended", Code: "closing"}},
		{"automatic cleanup of a failed creation", automatic(failed), SessionLive{}, Presentation{State: "error", Code: "failed"}},
		{"automatic cleanup of an incompatible session", automatic(incompatible), SessionLive{}, Presentation{State: "error", Code: "unavailable_after_update"}},
		{"incompatible", incompatible, SessionLive{Working: &yes}, Presentation{State: "error", Code: "unavailable_after_update"}},
		{"incompatibility on a ready record", with(func(r *session.Record) {
			r.Incompatibility = &session.IncompatibilityProjection{ReasonCode: "runtime_contract"}
		}), SessionLive{}, Presentation{State: "error", Code: "unavailable_after_update"}},
		{"failed", failed, SessionLive{}, Presentation{State: "error", Code: "failed"}},
		{"project preparation failed", setupFailed, SessionLive{}, Presentation{State: "error", Code: "failed"}},
		{"requested deletion after failed preparation", requested(setupFailed), SessionLive{}, Presentation{State: "ended", Code: "closing"}},
		{"provisioning", with(func(r *session.Record) { r.Status = session.StateProvisioning }), SessionLive{}, Presentation{State: "starting", Code: "preparing"}},
		{"unknown future status", with(func(r *session.Record) { r.Status = "hibernating" }), SessionLive{Working: &yes}, Presentation{State: "unknown", Code: "status_unavailable"}},
		{"headless runtime unreachable", with(func(r *session.Record) { r.RuntimeReachable = false }), SessionLive{Working: &yes}, Presentation{State: "unknown", Code: "status_unavailable", Live: true}},
		{"terminal runtime unreachable", with(func(r *session.Record) { r.RuntimeReachable = false; r.LaunchMode = session.LaunchInteractive }), SessionLive{}, Presentation{State: "unknown", Code: "status_unavailable"}},
		{"project preparation running", with(func(r *session.Record) {
			r.Lifecycle.ProjectPreparation = &projectsetup.Preparation{State: "running"}
		}), SessionLive{Working: &yes}, Presentation{State: "starting", Code: "preparing"}},
		{"running is ready", with(func(r *session.Record) { r.Status = session.StateRunning }), SessionLive{Working: &no}, Presentation{State: "idle", Code: "idle", Live: true}},
		{"terminal session", with(func(r *session.Record) { r.LaunchMode = session.LaunchInteractive; r.ActiveExecutions = 2 }), SessionLive{Working: &yes}, Presentation{State: "unknown", Code: "status_unavailable"}},
		{"activity read failed", readyHeadless(), SessionLive{ActivityFailed: true}, Presentation{State: "unknown", Code: "status_unavailable", Live: true}},
		{"termination unconfirmed", readyHeadless(), SessionLive{Working: &no, Observation: &Observation{State: "termination_unconfirmed"}}, Presentation{State: "unknown", Code: "termination_unconfirmed", Live: true}},
		{"stopping", readyHeadless(), SessionLive{Working: &no, Observation: &Observation{State: "stopping"}}, Presentation{State: "working", Code: "stopping", Live: true}},
		{"working", readyHeadless(), SessionLive{Working: &yes}, Presentation{State: "working", Code: "working", Live: true}},
		{"a background task", readyHeadless(), SessionLive{Working: &yes, Background: true, Observation: &Observation{State: "observed", LastProgressAt: &last}},
			Presentation{State: "working", Code: "background", Live: true}},
		{"a background command", readyHeadless(), SessionLive{Working: &no, Background: true}, Presentation{State: "working", Code: "background", Live: true}},
		{"stopping background work", readyHeadless(), SessionLive{Working: &yes, Background: true, Observation: &Observation{State: "stopping"}}, Presentation{State: "working", Code: "stopping", Live: true}},
		{"closing background work", with(func(r *session.Record) { r.Status = session.StateDeleting }), SessionLive{Background: true}, Presentation{State: "ended", Code: "closing"}},
		{"no conversation, active execution", with(func(r *session.Record) { r.ActiveExecutions = 1 }), SessionLive{}, Presentation{State: "working", Code: "working", Live: true}},
		{"conversation idle over active executions", with(func(r *session.Record) { r.ActiveExecutions = 1 }), SessionLive{Working: &no}, Presentation{State: "idle", Code: "idle", Live: true}},
		{"idle", readyHeadless(), SessionLive{}, Presentation{State: "idle", Code: "idle", Live: true}},
		{"pending with its start", readyHeadless(), SessionLive{Working: &yes, Observation: &Observation{State: "no_recent_progress", PendingBoundary: "provider_model_request_pending", PendingSince: &since, LastProgressAt: &last}},
			Presentation{State: "working", Code: "working", Live: true, Activity: &Activity{Code: "waiting_for_model", Since: &since}}},
		{"no recent progress over a pending without start", readyHeadless(), SessionLive{Working: &yes, Observation: &Observation{State: "no_recent_progress", PendingBoundary: "provider_outer_cell_pending", LastProgressAt: &last}},
			Presentation{State: "working", Code: "working", Live: true, Activity: &Activity{Code: "no_recent_progress", LastProgressAt: &last}}},
		{"pending without start", readyHeadless(), SessionLive{Working: &yes, Observation: &Observation{State: "observed", PendingBoundary: "provider_outer_cell_pending", LastProgressAt: &last}},
			Presentation{State: "working", Code: "working", Live: true, Activity: &Activity{Code: "running_code"}}},
		{"progress unavailable", readyHeadless(), SessionLive{Working: &yes, Observation: &Observation{State: "progress_unavailable"}},
			Presentation{State: "working", Code: "working", Live: true, Activity: &Activity{Code: "progress_unavailable"}}},
		{"ordinary progress has no activity", readyHeadless(), SessionLive{Working: &yes, Observation: &Observation{State: "observed", LastProgressAt: &last}},
			Presentation{State: "working", Code: "working", Live: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := NewSessionBase(tc.record).Card(tc.live).Presentation
			if encoded(t, got) != encoded(t, tc.want) {
				t.Fatalf("presentation = %s, want %s", encoded(t, got), encoded(t, tc.want))
			}
		})
	}
}

func TestProjectPreparationReasons(t *testing.T) {
	for reason, want := range map[string]string{"EACCES": "setup_permission_denied", "ENOSPC": "setup_disk_full", "EIO": UnknownCode} {
		record := readyHeadless()
		record.Provisioning = &session.ProvisioningProjection{State: "failed", ReasonCode: reason}
		card, full := NewSessionBase(record).Card(SessionLive{}), FromSession(record, true)
		if card.Provisioning.ReasonCode != want || full.Provisioning.ReasonCode != want || Code(reason) != UnknownCode {
			t.Fatalf("%s: card %q, session %q, general code %q", reason, card.Provisioning.ReasonCode, full.Provisioning.ReasonCode, Code(reason))
		}
	}
}

// A device sees the stage of a creation that goes on, in the card and in the
// full form alike.
func TestProvisioningStage(t *testing.T) {
	project := func(state, phase string) *projectsetup.Preparation {
		return &projectsetup.Preparation{State: state, Phase: phase}
	}
	for name, test := range map[string]struct {
		projection session.ProvisioningProjection
		project    *projectsetup.Preparation
		want       string
	}{
		"a service":              {session.ProvisioningProjection{State: "running", Stage: "preparing_services", ServiceID: "mongo", Substage: "secret", Message: "secret"}, nil, `{"state":"running","stage":"preparing_services","service_id":"mongo"}`},
		"waiting for a retry":    {session.ProvisioningProjection{State: "retry_wait", Stage: "cloning_repository", ReasonCode: "gitlab_rate_limited"}, nil, `{"state":"retry_wait","reason_code":"gitlab_rate_limited","stage":"cloning_repository"}`},
		"not codes":              {session.ProvisioningProjection{State: "running", Stage: "/srv/a"}, nil, `{"state":"running","stage":"unknown"}`},
		"service not a code":     {session.ProvisioningProjection{State: "running", Stage: "preparing_services", ServiceID: "My DB"}, nil, `{"state":"running","stage":"preparing_services","service_id":"unknown"}`},
		"canceling a service":    {session.ProvisioningProjection{State: "running", Stage: "canceling", ServiceID: "mongo"}, nil, `{"state":"running","stage":"canceling"}`},
		"ready":                  {session.ProvisioningProjection{State: "ready", Stage: "ready", ServiceID: "mongo"}, nil, `{"state":"ready"}`},
		"failed":                 {session.ProvisioningProjection{State: "failed", Stage: "failed"}, project("running", "accepted"), `{"state":"failed"}`},
		"project accepted":       {session.ProvisioningProjection{State: "running", Stage: "creating_workspace"}, project("running", "accepted"), `{"state":"running","stage":"preparing_project"}`},
		"project installing":     {session.ProvisioningProjection{State: "running", Stage: "project_preparation"}, project("running", "installing"), `{"state":"running","stage":"project_preparation"}`},
		"project pending":        {session.ProvisioningProjection{State: "running", Stage: "project_preparation"}, project("pending", ""), `{"state":"running","stage":"preparing_project"}`},
		"project pending, setup": {session.ProvisioningProjection{State: "running", Stage: "finishing_setup"}, project("pending", ""), `{"state":"running","stage":"preparing_project"}`},
		"project not yet":        {session.ProvisioningProjection{State: "running", Stage: "creating_workspace"}, project("pending", ""), `{"state":"running","stage":"creating_workspace"}`},
		"project done":           {session.ProvisioningProjection{State: "running", Stage: "finishing_setup"}, project("succeeded", ""), `{"state":"running","stage":"finishing_setup"}`},
		"canceling":              {session.ProvisioningProjection{State: "running", Stage: "canceling"}, project("running", "accepted"), `{"state":"running","stage":"canceling"}`},
	} {
		record := readyHeadless()
		record.Provisioning, record.Lifecycle.ProjectPreparation = &test.projection, test.project
		card, full := NewSessionBase(record).Card(SessionLive{}), FromSession(record, true)
		if got := encoded(t, card.Provisioning); got != test.want || encoded(t, full.Provisioning) != got {
			t.Errorf("%s: card %s, session %s, want %s", name, got, encoded(t, full.Provisioning), test.want)
		}
	}
}

// Both deletions keep the current_deletion block; only the owner's makes
// the session closing.
func TestCardShowsAnAutomaticCleanupBesideTheFailure(t *testing.T) {
	record := session.Record{ID: "s", Status: session.StateFailed, LaunchMode: session.LaunchHeadless}
	record.Lifecycle.Delete = &session.DeleteLifecycle{OperationID: "op", Step: session.StepDeleteResources}
	card := NewSessionBase(record).Card(SessionLive{})
	if card.CurrentDeletion == nil || card.CurrentDeletion.RequestedAt != nil || card.Presentation.Code != "failed" {
		t.Fatalf("automatic cleanup card = %s", encoded(t, card))
	}
	record.Lifecycle.Delete.RequestedAt = exampleTime(1)
	card = NewSessionBase(record).Card(SessionLive{})
	if card.CurrentDeletion == nil || card.CurrentDeletion.RequestedAt == nil || card.Presentation.Code != "closing" {
		t.Fatalf("requested deletion card = %s", encoded(t, card))
	}
}

// The card is its own allowlist: details of the session stay out.
func TestSessionCardLeavesOutDetails(t *testing.T) {
	record := exampleSession()
	record.TaskDescription = "secret task"
	card := NewSessionBase(record).Card(SessionLive{})
	if card.DisplayTitle != record.Title {
		t.Fatalf("display title = %q, want %q", card.DisplayTitle, record.Title)
	}
	raw := encoded(t, card)
	for _, field := range []string{"task_description", "tools", "first_work_ready_at", "runtime_reachable", "active_executions",
		"ready_for_work", "close_check", "repository_id", "modified_files", "secret task", "palette_version"} {
		if strings.Contains(raw, field) {
			t.Fatalf("card carries %q: %s", field, raw)
		}
	}
	record.Title = ""
	card = NewSessionBase(record).Card(SessionLive{})
	raw = encoded(t, card)
	if card.DisplayTitle != record.TaskDescription || strings.Contains(raw, "task_description") || strings.Count(raw, "secret task") != 1 {
		t.Fatalf("task should appear only as the display title: %s", raw)
	}
}

// Free text is cut at a rune boundary and says so; control characters
// and invalid bytes pass as JSON escapes; an identifier is never cut.
func TestCardTextIsBounded(t *testing.T) {
	record := readyHeadless()
	record.Title = strings.Repeat("ø", CardTitleBytes) // two bytes each
	enabled := true
	record.RecapEnabled = &enabled
	record.Recap = &recap.Record{Summary: strings.Repeat("\x01€", CardRecapBytes), UpdatedAt: exampleTime(1)}
	record.ProfileID = strings.Repeat("p", CardIDBytes+1)
	record.DisplayIdentity = &session.DisplayIdentity{Name: strings.Repeat("\xff", 4*CardNameBytes), ColorKey: strings.Repeat("c", 1000)}
	card := NewSessionBase(record).Card(SessionLive{})
	if !card.TitleTruncated || len(card.Title) > CardTitleBytes || !utf8.ValidString(card.Title) || len(card.Title) != CardTitleBytes {
		t.Fatalf("title %d bytes, truncated %v", len(card.Title), card.TitleTruncated)
	}
	if !card.Recap.Truncated || len(card.Recap.Summary) > CardRecapBytes || !utf8.ValidString(card.Recap.Summary) {
		t.Fatalf("recap %d bytes, truncated %v", len(card.Recap.Summary), card.Recap.Truncated)
	}
	if card.ProfileID != "" || len(card.DisplayIdentity.Name) > CardNameBytes || len(card.DisplayIdentity.ColorKey) > CardLabelBytes {
		t.Fatalf("bounds not applied: %+v", card.DisplayIdentity)
	}
	short := readyHeadless()
	short.Title = "Ok"
	if card := NewSessionBase(short).Card(SessionLive{}); card.Title != "Ok" || card.TitleTruncated {
		t.Fatalf("short title = %q truncated %v", card.Title, card.TitleTruncated)
	}
	if _, err := json.Marshal(card); err != nil {
		t.Fatal(err)
	}
}

func TestProfileCardIsCompact(t *testing.T) {
	raw := encoded(t, NewProfileCard(exampleProfile()))
	for _, field := range []string{"definition", "ready", "desired", "created_at", "next_attempt_at", "attempt", "failure"} {
		if strings.Contains(raw, `"`+field+`"`) {
			t.Fatalf("profile card carries %q: %s", field, raw)
		}
	}
}

// Catalog values and identifiers over their bound are left out, never cut;
// a preparation without its identity cannot be retried.
func TestCardLeavesOutLongDomainValues(t *testing.T) {
	record := readyHeadless()
	long := strings.Repeat("m", CardLabelBytes+1)
	record.AgentSelection = &session.AgentSelection{Kind: "claude", Model: long, Effort: "high"}
	record.Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: strings.Repeat("o", CardIDBytes+1), RequestedAt: exampleTime(1)}
	raw := encoded(t, NewSessionBase(record).Card(SessionLive{}))
	if strings.Contains(raw, `"model"`) || strings.Contains(raw, `"operation_id"`) || !strings.Contains(raw, `"kind":"claude"`) || !strings.Contains(raw, `"phase":"pending"`) {
		t.Fatalf("card = %s", raw)
	}
	profile := exampleProfile()
	profile.Preparation.Identity = strings.Repeat("i", CardIDBytes+1)
	profile.Preparation.CanRetry = true
	card := NewProfileCard(profile)
	if card.Preparation.Identity != "" || card.Preparation.CanRetry || strings.Contains(encoded(t, card), `"identity"`) {
		t.Fatalf("preparation = %+v", card.Preparation)
	}
	if _, ok := ResourceID(strings.Repeat("s", CardIDBytes+1)); ok {
		t.Fatal("a long id is a resource id")
	}
	if _, ok := ResourceID(""); ok {
		t.Fatal("an empty id is a resource id")
	}
}

func TestCardLaunchModeIsKnownOrUnknown(t *testing.T) {
	for value, want := range map[string]string{"": "interactive", "interactive": "interactive", "headless": "headless", "batch": "unknown"} {
		record := readyHeadless()
		record.LaunchMode = value
		if got := NewSessionBase(record).Card(SessionLive{}).LaunchMode; got != want {
			t.Fatalf("launch mode %q = %q, want %q", value, got, want)
		}
	}
}

func TestServiceControlChangesCardFingerprint(t *testing.T) {
	base := NewSessionBase(readyHeadless())
	plain := base.Card(SessionLive{})
	controlled := base.Card(SessionLive{ServiceControlled: true})
	if strings.Contains(encoded(t, plain), `"service_controlled"`) || !strings.Contains(encoded(t, controlled), `"service_controlled":true`) {
		t.Fatalf("plain = %+v, controlled = %+v", plain, controlled)
	}
	if base.Fingerprint(plain) == base.Fingerprint(controlled) {
		t.Fatal("service control did not change the fingerprint")
	}
}

// An observation moves view_revision and updated_at with every step; the
// fingerprint ignores them, and sees details the card does not carry.
func TestCardFingerprintIgnoresObservationRevisions(t *testing.T) {
	record := exampleSession()
	fingerprint := func(r session.Record) [32]byte {
		base := NewSessionBase(r)
		return base.Fingerprint(base.Card(SessionLive{}))
	}
	before := fingerprint(record)
	moved := record
	moved.ViewRevision++
	moved.UpdatedAt = moved.UpdatedAt.Add(time.Second)
	moved.ActiveExecutions++
	if fingerprint(moved) != before {
		t.Fatal("revision, update time or execution count changed the fingerprint")
	}
	for name, change := range map[string]func(*session.Record){
		"title":            func(r *session.Record) { r.Title = "Other" },
		"task description": func(r *session.Record) { r.TaskDescription = "Other task" },
		"tools":            func(r *session.Record) { r.Tools = nil },
		"deletion":         func(r *session.Record) { r.Lifecycle.PendingDelete = nil },
	} {
		changed := record
		change(&changed)
		if fingerprint(changed) == before {
			t.Fatalf("%s did not change the fingerprint", name)
		}
	}
}

func TestCheckedDeletionBlockedChangesCardFingerprint(t *testing.T) {
	record := exampleSession()
	record.Lifecycle.PendingDelete = nil
	record.Lifecycle.Delete = &session.DeleteLifecycle{OperationID: "op", Step: session.StepDeleteResources}
	base := NewSessionBase(record)
	card := base.Card(SessionLive{})
	if card.CurrentDeletion == nil || card.CurrentDeletion.Blocked {
		t.Fatalf("initial deletion = %+v", card.CurrentDeletion)
	}
	record.Lifecycle.Retry = session.RetryState{Step: session.StepDeleteResources, Reason: "unavailable"}
	changed := NewSessionBase(record)
	next := changed.Card(SessionLive{})
	if !next.CurrentDeletion.Blocked || !FromSession(record, true).CurrentDeletion.Blocked || base.Fingerprint(card) == changed.Fingerprint(next) {
		t.Fatal("blocked must change both projections and the fingerprint")
	}
	record.Lifecycle.Retry.Step = session.StepInspectClose
	if FromSession(record, true).CurrentDeletion.Blocked {
		t.Fatal("retry belongs to a different step")
	}
	record.Lifecycle.LastDeleteResult = &session.DeleteResult{Outcome: "failed", Reason: "failed"}
	if !FromSession(record, true).CurrentDeletion.Blocked {
		t.Fatal("failed deletion is not blocked")
	}
}
