package mobileview

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

const secret = "MOBILE-VIEW-SECRET-MARKER"

func keys(t *testing.T, value any) []string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func encoded(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// secretRecord holds the marker in every field a device must not receive.
func secretRecord() session.Record {
	enabled := true
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	return session.Record{
		ID: "s1", Title: "Title", Status: session.StateReady, LaunchMode: session.LaunchInteractive, ViewRevision: 7,
		CreatedAt: now, UpdatedAt: now, RepositoryID: "r1", RepositoryPath: "group/" + secret + "/../x", ProfileID: "p1",
		APIConnectionIDs: []string{secret}, Failure: "exit status 1: " + secret, ProvisioningPhase: secret,
		RuntimeProtocol: secret, RuntimeContract: secret, RuntimeIncarnation: secret, ContainerID: secret, SandboxImage: secret,
		InitialTerminal: &session.InitialTerminalIntent{OperationID: "op", Title: "t", Argv: []string{"sh", "-c", secret},
			WorkingDir: "/work/" + secret, Environment: []string{"TOKEN=" + secret}},
		Services:     []session.ServiceProjection{{ID: "mongo", Version: "8", Image: secret, Connection: "mongodb://" + secret, State: "ready"}},
		Environment:  &environment.Resolution{BaseImage: secret},
		Capabilities: []string{secret}, ReleaseID: secret,
		Tools:        []session.Tool{{Name: "go", Version: "1.26", SourceURL: secret, BundleImage: secret}},
		Recap:        &recap.Record{Summary: "summary", UpdatedAt: now, SourceExecutionID: secret, ThreadID: secret},
		RecapEnabled: &enabled,
		Provisioning: &session.ProvisioningProjection{State: "ready", ReasonCode: "dependency_unavailable", Message: secret, OperationID: secret},
		Recovery:     &session.RecoveryProjection{State: "required", ReasonCode: "free text " + secret, Message: secret},
	}
}

// The session view is an allowlist: its fields are exactly these, and no
// value outside them is sent.
func TestSessionViewIsAnAllowlist(t *testing.T) {
	record := secretRecord()
	want := []string{"active_executions", "agent_selection", "created_at", "display_title", "id", "launch_mode", "profile_id", "provisioning",
		"ready_for_work", "recap", "recovery", "repository_id", "runtime_reachable", "status", "title", "tools", "updated_at", "view_revision"}
	record.AgentSelection = &session.AgentSelection{Kind: "claude", Model: "m", Effort: "high"}
	view := FromSession(record, true)
	if got := keys(t, view); !slices.Equal(got, want) {
		t.Fatalf("fields = %q, want %q", got, want)
	}
	body := encoded(t, view)
	if strings.Contains(body, secret) {
		t.Fatalf("a secret reached the view: %s", body)
	}
	// The unsafe repository path is dropped, a reason that is not a code is
	// replaced, and only a code passes.
	if view.RepositoryPath != "" || view.Recovery.ReasonCode != UnknownCode || view.Provisioning.ReasonCode != "dependency_unavailable" {
		t.Fatalf("view = %+v", view)
	}
	if len(view.Tools) != 1 || view.Tools[0] != (SessionTool{Name: "go", Version: "1.26"}) {
		t.Fatalf("tools = %+v", view.Tools)
	}
	record.RepositoryPath = "group/project"
	if FromSession(record, false).RepositoryPath != "group/project" {
		t.Fatal("a safe repository path was dropped")
	}
	// The recap follows VisibleRecap: a task description hides it.
	record.TaskDescription = "Fix the build"
	if view := FromSession(record, false); view.Recap != nil || view.TaskDescription != "Fix the build" {
		t.Fatalf("recap with a task description = %+v", view.Recap)
	}
	// Tools are always a list.
	record.Tools = nil
	if !strings.Contains(encoded(t, FromSession(record, false)), `"tools":[]`) {
		t.Fatal("empty tools are not a list")
	}
}

func TestCodeAcceptsOnlyTheCodeForm(t *testing.T) {
	for value, want := range map[string]string{"": "", "workspace_not_clean": "workspace_not_clean", "a1_b2": "a1_b2",
		"Free text": UnknownCode, "rm -rf /": UnknownCode, "/var/lib/x": UnknownCode, "UPPER": UnknownCode,
		strings.Repeat("a", 65): UnknownCode, "1abc": UnknownCode} {
		if got := Code(value); got != want {
			t.Fatalf("Code(%q) = %q, want %q", value, got, want)
		}
	}
}

func dirtyReport() session.CloseReport {
	return session.CloseReport{Clean: false, ModifiedFiles: []string{"a.go"}, UntrackedFiles: []string{"b.go"}, IgnoredFiles: []string{"c.log"},
		LocalCommits: []string{"abc fix"}, Stashes: []string{"stash@{0}"}, AheadBy: 1, HasUpstream: true}
}

// Deletion is read from the lifecycle as two blocks with their own
// operation ids: an older result never reads as the outcome of a newer
// attempt, and a forced attempt hides the rejection it overrides.
func TestDeletionBlocksFollowTheirOperations(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	report := dirtyReport()
	rejectedA := &session.DeleteResult{OperationID: "op-a", Outcome: "rejected", Reason: "workspace_not_clean", Report: &report, CompletedAt: now}
	record := session.Record{ID: "s1", Status: session.StateReady}

	// A was rejected; nothing is in progress.
	record.Lifecycle.LastDeleteResult = rejectedA
	current, last := deletions(record.Lifecycle, true)
	if current != nil || last == nil || last.OperationID != "op-a" || last.Outcome != "rejected" || last.ReasonCode != "workspace_not_clean" ||
		last.CloseCheck == nil || last.CloseCheck.Clean || !slices.Equal(last.CloseCheck.IgnoredFiles, []string{"c.log"}) {
		t.Fatalf("after A: current=%+v last=%+v", current, last)
	}
	// B was accepted: B is current, A stays the last result.
	record.Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "op-b", RequestedAt: now.Add(time.Minute)}
	current, last = deletions(record.Lifecycle, true)
	if current == nil || current.OperationID != "op-b" || current.Phase != "pending" || last == nil || last.OperationID != "op-a" {
		t.Fatalf("after B accepted: current=%+v last=%+v", current, last)
	}
	view := FromSession(record, true)
	if view.CurrentDeletion.OperationID != "op-b" || view.LastDeletion.OperationID != "op-a" {
		t.Fatalf("view = %+v %+v", view.CurrentDeletion, view.LastDeletion)
	}
	// B runs, then is deleted.
	record.Lifecycle.PendingDelete = nil
	record.Lifecycle.Delete = &session.DeleteLifecycle{OperationID: "op-b", Step: session.StepDeleteResources, RequestedAt: now.Add(time.Minute)}
	if current, _ = deletions(record.Lifecycle, true); current == nil || current.Phase != string(session.StepDeleteResources) {
		t.Fatalf("B running: %+v", current)
	}
	record.Lifecycle.Delete = nil
	record.Lifecycle.LastDeleteResult = &session.DeleteResult{OperationID: "op-b", Outcome: "deleted", CompletedAt: now.Add(2 * time.Minute)}
	if current, last = deletions(record.Lifecycle, true); current != nil || last.OperationID != "op-b" || last.Outcome != "deleted" || last.ReasonCode != "" {
		t.Fatalf("B deleted: current=%+v last=%+v", current, last)
	}

	// The current operation was rejected and then forced with the same id:
	// the rejection is not shown, before and after the controller's pass.
	forced := session.Lifecycle{Delete: &session.DeleteLifecycle{OperationID: "op-c", Force: true, Step: session.StepReopenAdmission},
		LastDeleteResult: &session.DeleteResult{OperationID: "op-c", Outcome: "rejected", Reason: "workspace_not_clean", Report: &report}}
	if current, last = deletions(forced, true); current == nil || current.OperationID != "op-c" || last != nil {
		t.Fatalf("forced, before the pass: current=%+v last=%+v", current, last)
	}
	forced.Delete.Step = session.StepDeleteResources
	if current, last = deletions(forced, true); current == nil || last != nil {
		t.Fatalf("forced, after the pass: current=%+v last=%+v", current, last)
	}
	pending := session.Lifecycle{PendingDelete: &session.DeleteIntent{OperationID: "op-c", Force: true}, LastDeleteResult: forced.LastDeleteResult}
	if _, last = deletions(pending, true); last != nil {
		t.Fatalf("forced pending: last=%+v", last)
	}
	// An unforced current operation with the same id keeps its rejection.
	forced.Delete.Force = false
	if _, last = deletions(forced, true); last == nil || last.Outcome != "rejected" {
		t.Fatalf("unforced: last=%+v", last)
	}
}

// A deletion an owner requested carries the time of the request; the
// cleanup the server starts itself after a failed creation has none and
// leaves the field out instead of sending a zero time.
func TestCurrentDeletionRequestedAtOnlyForARequest(t *testing.T) {
	at := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	requestedDelete := session.Lifecycle{Delete: &session.DeleteLifecycle{OperationID: "op", Step: session.StepDeleteResources, RequestedAt: at}}
	if current, _ := deletions(requestedDelete, true); current.RequestedAt == nil || !current.RequestedAt.Equal(at) {
		t.Fatalf("requested: %+v", current)
	}
	requestedPending := session.Lifecycle{PendingDelete: &session.DeleteIntent{OperationID: "op", RequestedAt: at}}
	if current, _ := deletions(requestedPending, true); current.RequestedAt == nil || !current.RequestedAt.Equal(at) {
		t.Fatalf("requested, pending: %+v", current)
	}
	cleanup := session.Record{ID: "s", Status: session.StateFailed,
		Lifecycle: session.Lifecycle{Delete: &session.DeleteLifecycle{OperationID: "op", Step: session.StepDeleteResources}}}
	view := FromSession(cleanup, true)
	if view.CurrentDeletion == nil || view.CurrentDeletion.RequestedAt != nil {
		t.Fatalf("cleanup: %+v", view.CurrentDeletion)
	}
	encoded, err := json.Marshal(view.CurrentDeletion)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"blocked":false,"operation_id":"op","phase":"delete_resources"}`; string(encoded) != want {
		t.Fatalf("cleanup = %s, want %s", encoded, want)
	}
}

// Reasons and outcomes are sent only from their known sets; free error
// text is one general code. The list leaves the report out.
func TestDeletionResultSendsOnlyCodes(t *testing.T) {
	report := dirtyReport()
	lifecycle := session.Lifecycle{LastDeleteResult: &session.DeleteResult{OperationID: "op", Outcome: "failed",
		Reason: "frozen service spec: open /var/lib/" + secret + ": permission denied", Report: &report}}
	_, last := deletions(lifecycle, false)
	if last.ReasonCode != UnknownCode || last.CloseCheck != nil || strings.Contains(encoded(t, last), secret) {
		t.Fatalf("failed result = %+v", last)
	}
	for _, reason := range []string{"explicit_force_required", "sandbox_busy", "inspection_failed", "workspace_not_clean"} {
		lifecycle.LastDeleteResult.Reason = reason
		if _, last = deletions(lifecycle, false); last.ReasonCode != reason {
			t.Fatalf("%s = %q", reason, last.ReasonCode)
		}
	}
	lifecycle.LastDeleteResult.Reason, lifecycle.LastDeleteResult.Outcome = "service_health_timeout", "exploded"
	if _, last = deletions(lifecycle, false); last.ReasonCode != UnknownCode || last.Outcome != UnknownCode {
		t.Fatalf("unknown = %+v", last)
	}
}

// A report is bounded as a stored result is; truncation is reported and
// never makes a dirty report clean.
func TestCloseCheckIsBoundedAndKeepsTheVerdict(t *testing.T) {
	report := dirtyReport()
	for i := 0; i < 5000; i++ {
		report.UntrackedFiles = append(report.UntrackedFiles, strings.Repeat("u", 40))
	}
	view, truncated := FromCloseReport(report)
	if !truncated || view.Clean || view.AheadBy != 1 || !view.HasUpstream {
		t.Fatalf("truncated=%v view clean=%v", truncated, view.Clean)
	}
	if raw := encoded(t, view); len(raw) > 64<<10 {
		t.Fatalf("bounded report is %d bytes", len(raw))
	}
	small, truncated := FromCloseReport(dirtyReport())
	if truncated || small.Clean || !slices.Equal(small.IgnoredFiles, []string{"c.log"}) {
		t.Fatalf("small = %+v truncated=%v", small, truncated)
	}
	// A clean report stays clean; empty lists, missing or not, are lists.
	clean, _ := FromCloseReport(session.CloseReport{Clean: true, Stashes: []string{}})
	if !clean.Clean || !strings.Contains(encoded(t, clean), `"ignored_files":[]`) || !strings.Contains(encoded(t, clean), `"stashes":[]`) {
		t.Fatalf("clean = %s", encoded(t, clean))
	}
	// Truncation stored with the result is kept too.
	stored := session.CloseReport{Clean: false}
	_, last := deletions(session.Lifecycle{LastDeleteResult: &session.DeleteResult{OperationID: "op", Outcome: "rejected", Reason: "workspace_not_clean",
		Report: &stored, ReportTruncated: true}}, true)
	if !last.ReportTruncated || last.CloseCheck.Clean {
		t.Fatalf("stored truncation = %+v", last)
	}
}

func TestRenamePermissionMatchesInSessionAndCard(t *testing.T) {
	record := session.Record{LaunchMode: session.LaunchHeadless}
	check := func(want bool) {
		t.Helper()
		if FromSession(record, false).CanRename != want || NewSessionBase(record).Card(SessionLive{}).CanRename != want {
			t.Fatalf("rename permission for %s, want %t", record.Status, want)
		}
	}
	for _, state := range []session.State{session.StateProvisioning, session.StateRunning, session.StateReady, session.StateIncompatible, session.StateFailed} {
		record.Status = state
		check(true)
	}
	record.CleanupPending = true
	check(true)
	record.CleanupPending = false
	record.Lifecycle.PendingDelete = &session.DeleteIntent{}
	check(false)
	record.Lifecycle = session.Lifecycle{Delete: &session.DeleteLifecycle{}}
	check(false)
	record.Lifecycle = session.Lifecycle{}
	for _, state := range []session.State{session.StateCheckingClose, session.StateDeleting, session.StateDeleted} {
		record.Status = state
		check(false)
	}
	record.Status, record.LaunchMode = session.StateReady, session.LaunchInteractive
	check(false)
}

func TestDetailedSessionAllowlistAndWorkspaceChanges(t *testing.T) {
	r := secretRecord()
	r.RepositoryWebURL, r.CheckoutBranch, r.CheckoutCommit = "https://example.com/group/repo", "main", strings.Repeat("b", 64)
	r.Tools[0].FullAccess = true
	r.Environment.Tools = []environment.Tool{{ID: "node", Version: "24", SourceIdentity: secret}}
	r.Environment.Services = []environment.Service{{ID: "mongo", Version: "8", MongoMode: "replica_set", Image: secret}}
	r.Environment.Browser = &environment.BrowserChoice{ID: "chromium", Version: "141", Integrity: secret}
	r.Environment.ValidUntil = r.CreatedAt
	view := DetailedSession(r, true)
	if strings.Contains(encoded(t, view), secret) || view.RepositoryWebURL != r.RepositoryWebURL || view.CheckoutBranch != "main" || view.CheckoutCommit != r.CheckoutCommit || !view.Tools[0].FullAccess {
		t.Fatalf("session details = %s", encoded(t, view))
	}
	env := view.Environment
	if env == nil || len(env.Tools) != 1 || len(env.Services) != 1 || env.Services[0].State != "ready" || env.Browser == nil {
		t.Fatalf("environment = %+v", env)
	}
	for _, tc := range []struct {
		value any
		want  string
	}{
		{view, "active_executions checkout_branch checkout_commit created_at display_title environment id launch_mode profile_id provisioning ready_for_work recap recovery repository_id repository_web_url runtime_reachable status title tools updated_at view_revision"},
		{view.Tools[0], "full_access name version"},
		{env, "browser services tools"},
		{env.Tools[0], "id version"},
		{env.Services[0], "id mongo_mode state version"},
		{env.Browser, "id version"},
	} {
		if got := strings.Join(keys(t, tc.value), " "); got != tc.want {
			t.Fatalf("fields = %s, want %s", got, tc.want)
		}
	}
	for _, report := range []bool{false, true} {
		base := FromSession(r, report)
		if base.Environment != nil || base.Tools[0].FullAccess || base.CheckoutCommit != "" || base.CheckoutBranch != "" || base.RepositoryWebURL != "" {
			t.Fatal("details escaped the single session read")
		}
	}
	before := NewSessionBase(r)
	r.Services[0].State = "degraded"
	after := NewSessionBase(r)
	card := before.Card(SessionLive{})
	if before.Fingerprint(card) == after.Fingerprint(card) || strings.Contains(encoded(t, card), "environment") {
		t.Fatal("service changes must refresh the card without sending the environment")
	}
	if got := encoded(t, DetailedSession(session.Record{ID: "old"}, true)); strings.Contains(got, "environment") || strings.Contains(got, "checkout_") {
		t.Fatal(got)
	}
}
