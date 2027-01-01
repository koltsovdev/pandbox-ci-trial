package workspace

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
)

var updateMobileFrames = flag.Bool("update-mobile", false, "rewrite the golden mobile workspace frames")

// mobileFrameGolden compares a frame, as it is sent, with its example in
// mobileview/testdata. The examples are the mobile workspace contract; the
// app's parsing tests use copies naming the commit they were copied from.
// Run `go test ./internal/workspace -run MobileFrames -update-mobile` to
// rewrite them deliberately.
func mobileFrameGolden(t *testing.T, name string, frame Frame, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var got bytes.Buffer
	if err := json.Indent(&got, frame.Payload, "", "  "); err != nil {
		t.Fatal(err)
	}
	got.WriteByte('\n')
	path := filepath.Join("..", "mobileview", "testdata", name)
	if *updateMobileFrames {
		if err := os.WriteFile(path, got.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v (run with -update-mobile to create it)", path, err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("%s differs from the encoded frame:\n%s", path, got.Bytes())
	}
}

func mobileExampleTime(minute, second int) time.Time {
	return time.Date(2026, 12, 2, 12, minute, second, 0, time.UTC)
}

func mobileExampleRecord() session.Record {
	enabled := true
	return session.Record{ID: "session-7f3c", Title: "Fix the build", Status: session.StateReady,
		LaunchMode: session.LaunchHeadless, ViewRevision: 42, CreatedAt: mobileExampleTime(0, 0), UpdatedAt: mobileExampleTime(5, 0),
		DisplayIdentity: &session.DisplayIdentity{Name: "Amber", ColorKey: "amber", PaletteVersion: 1, Background: "#F5A524", Foreground: "#1A1A1A"},
		RepositoryID:    "gitlab:1234", RepositoryPath: "group/project", ProfileID: "profile-1a2b",
		AgentSelection: &session.AgentSelection{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"},
		Tools:          []session.Tool{{Name: "go", Version: "1.26.1"}},
		Recap:          &recap.Record{Summary: "Build fixed; tests running.", UpdatedAt: mobileExampleTime(4, 0)}, RecapEnabled: &enabled,
		RuntimeReachable: true, ActiveExecutions: 1, Provisioning: &session.ProvisioningProjection{State: "ready"},
	}
}

func mobileExampleCard(t *testing.T, record session.Record, live mobileview.SessionLive) mobileResource {
	t.Helper()
	resource, ok := sessionCardResource(mobileview.NewSessionBase(record), live)
	if !ok {
		t.Fatalf("no resource for %q", record.ID)
	}
	return resource
}

// The mobile workspace examples in mobileview/testdata match the frames
// the server encodes.
func TestMobileFramesMatchTheContract(t *testing.T) {
	const snapshotID = "m9Qx2kVt"
	health := mobileSourceState{Projection: mobileHealthHealthy, Profiles: mobileHealthPending, Integrations: mobileHealthPending}
	frame, err := encodeMobileBegin(snapshotID, 0, health, mobileExampleTime(10, 0), 120000)
	mobileFrameGolden(t, "workspace_snapshot_begin.json", frame, err)

	working, since, activity := true, mobileExampleTime(9, 10), mobileExampleTime(9, 40)
	record := mobileExampleRecord()
	live := mobileview.SessionLive{Mode: SessionModePair, Integration: string(chatintegrations.IntegrationTelegram), LastActivityAt: &activity, Working: &working,
		Observation: &mobileview.Observation{State: "observed", PendingBoundary: "provider_tool_pending", PendingSince: &since}}
	frame, err = encodeMobileChunk(snapshotID, mobileExampleCard(t, record, live))
	mobileFrameGolden(t, "workspace_snapshot_chunk_session.json", frame, err)

	withQuestions := live
	withQuestions.Integration = ""
	withQuestions.OpenQuestions = []int64{7, 8, 9, 10}
	frame, err = encodeMobileChunk(snapshotID, mobileExampleCard(t, record, withQuestions))
	mobileFrameGolden(t, "workspace_snapshot_chunk_session_questions.json", frame, err)

	unread := live
	unread.Unread, unread.FirstUnreadSeq = 3, 4218
	frame, err = encodeMobileUpsert(22, mobileExampleCard(t, record, unread))
	mobileFrameGolden(t, "workspace_upsert_session_unread.json", frame, err)

	// A record from before launch modes reads as interactive.
	terminal := session.Record{ID: "session-2b91", Title: "Shell", Status: session.StateReady,
		ViewRevision: 5, CreatedAt: mobileExampleTime(1, 0), UpdatedAt: mobileExampleTime(1, 30), RuntimeReachable: true}
	frame, err = encodeMobileChunk(snapshotID, mobileExampleCard(t, terminal, mobileview.SessionLive{Mode: SessionModeSolo}))
	mobileFrameGolden(t, "workspace_snapshot_chunk_session_terminal.json", frame, err)

	percentage := 60
	profile := environment.Profile{ID: "profile-1a2b", Name: "Go and Mongo", Revision: 3, Status: "preparing",
		CreatedAt: mobileExampleTime(0, 0), UpdatedAt: mobileExampleTime(8, 0), Failure: "never in a card",
		Candidate: &environment.Candidate{State: "verifying"},
		Admission: &environment.Admission{State: "admitted"},
		Preparation: &environment.Preparation{Identity: "prep-9c1d", ProfileRevision: 3, State: "running", Stage: "service_images", Attempt: 1, MaxAttempts: 3, Percentage: &percentage,
			DesiredFingerprint: "c81e60a7f935"},
		APIConnectionIDs: []string{"never-in-a-card"}, APIConnectionsRevision: 2,
		ServiceImages: []environment.ServiceImageStatus{{ID: "mongo", Version: "8.0.4", Image: "never/in/a/card", State: "pulling"}}}
	resource, _ := profileResource(profile)
	frame, err = encodeMobileChunk(snapshotID, resource)
	mobileFrameGolden(t, "workspace_snapshot_chunk_environment_profile.json", frame, err)

	frame, err = encodeMobileEnd(snapshotID)
	mobileFrameGolden(t, "workspace_snapshot_end.json", frame, err)

	// A late rejection of an accepted deletion: the session stays, idle.
	idle := false
	rejected := mobileExampleRecord()
	rejected.ActiveExecutions = 0
	rejected.Lifecycle.LastDeleteResult = &session.DeleteResult{OperationID: "op-a", Outcome: "rejected", Reason: "workspace_not_clean",
		Report: &session.CloseReport{ModifiedFiles: []string{"never/in/a/card.go"}}, CompletedAt: mobileExampleTime(11, 0)}
	frame, err = encodeMobileUpsert(7, mobileExampleCard(t, rejected, mobileview.SessionLive{Mode: SessionModePair, LastActivityAt: &activity, Working: &idle}))
	mobileFrameGolden(t, "workspace_upsert_session_deletion_rejected.json", frame, err)

	// A deletion the owner requested makes the session closing.
	closing := mobileExampleRecord()
	closing.Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "op-b", RequestedAt: mobileExampleTime(12, 0)}
	frame, err = encodeMobileUpsert(8, mobileExampleCard(t, closing, mobileview.SessionLive{Mode: SessionModePair, LastActivityAt: &activity, Working: &idle}))
	mobileFrameGolden(t, "workspace_upsert_session_closing.json", frame, err)

	// The turn ended and a command it started still runs.
	frame, err = encodeMobileUpsert(21, mobileExampleCard(t, record, mobileview.SessionLive{Mode: SessionModePair, LastActivityAt: &activity, Working: &idle, Background: true}))
	mobileFrameGolden(t, "workspace_upsert_session_background.json", frame, err)

	// A creation names its stage and the service it waits for.
	creating := mobileExampleRecord()
	creating.Status, creating.Recap, creating.ActiveExecutions = session.StateProvisioning, nil, 0
	creating.Provisioning = &session.ProvisioningProjection{State: "running", Stage: "preparing_services", ServiceID: "mongo", Message: "never in a card"}
	frame, err = encodeMobileUpsert(20, mobileExampleCard(t, creating, mobileview.SessionLive{Mode: SessionModeSolo}))
	mobileFrameGolden(t, "workspace_upsert_session_provisioning.json", frame, err)

	// The server's own cleanup of a failed creation has no request time:
	// the session stays failed, with its cleanup shown beside.
	cleanup := session.Record{ID: "session-2", Status: session.StateFailed, LaunchMode: session.LaunchHeadless,
		CreatedAt: mobileExampleTime(0, 0), UpdatedAt: mobileExampleTime(1, 0)}
	cleanup.Lifecycle.Delete = &session.DeleteLifecycle{OperationID: "op-cleanup", Step: session.StepDeleteResources}
	frame, err = encodeMobileUpsert(9, mobileExampleCard(t, cleanup, mobileview.SessionLive{}))
	mobileFrameGolden(t, "workspace_upsert_session_cleanup.json", frame, err)

	signal, _ := conversationListSignal("session-7f3c")
	frame, err = encodeMobileUpsert(10, signal)
	mobileFrameGolden(t, "workspace_upsert_conversation_list.json", frame, err)

	signal, _ = catalogSignal(CatalogName{"tools", "go"}, tools.ComponentCatalogState{Revision: 12, Phase: tools.CatalogIdle})
	frame, err = encodeMobileUpsert(11, signal)
	mobileFrameGolden(t, "workspace_upsert_component_catalog.json", frame, err)

	frame, err = encodeMobileRemove(11, mobileExampleCard(t, record, live))
	mobileFrameGolden(t, "workspace_remove_session.json", frame, err)

	frame, err = encodeMobileHealth(12, mobileSourceProfiles, mobileHealthHealthy)
	mobileFrameGolden(t, "workspace_source_health.json", frame, err)

	frame, err = encodeMobileHeartbeat(mobileExampleTime(10, 5), 115000)
	mobileFrameGolden(t, "workspace_heartbeat.json", frame, err)
}
