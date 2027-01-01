package workspace

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

// hostile fills a field to its bound with a character JSON escapes to six
// bytes.
func hostile(bytes int) string { return strings.Repeat("<", bytes) }

// The largest card a session can make, with every bounded field full of
// characters that escape six times, fits a frame with room to spare.
func TestMaximalMobileFramesFitTheLimit(t *testing.T) {
	enabled := true
	since := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	record := session.Record{ID: hostile(mobileview.CardIDBytes), Title: hostile(mobileview.CardTitleBytes) + "x", Status: session.StateReady,
		LaunchMode: session.LaunchHeadless, RuntimeReachable: true, ActiveExecutions: 1, ViewRevision: math.MaxInt64,
		DisplayIdentity: &session.DisplayIdentity{Name: hostile(mobileview.CardNameBytes), ColorKey: hostile(mobileview.CardLabelBytes),
			Background: hostile(mobileview.CardLabelBytes), Foreground: hostile(mobileview.CardLabelBytes)},
		// A repository path is at most 1024 bytes of letters; a multibyte
		// letter is sent as it is.
		RepositoryPath: strings.Repeat("ø", 512), ProfileID: hostile(mobileview.CardIDBytes),
		AgentSelection: &session.AgentSelection{Kind: hostile(mobileview.CardLabelBytes), Model: hostile(mobileview.CardLabelBytes), Effort: hostile(mobileview.CardLabelBytes)},
		Recap:          &recap.Record{Summary: strings.Repeat("\x01", mobileview.CardRecapBytes+100), UpdatedAt: since}, RecapEnabled: &enabled,
		Provisioning:    &session.ProvisioningProjection{State: hostile(64), ReasonCode: hostile(64)},
		Recovery:        &session.RecoveryProjection{State: hostile(64), ReasonCode: hostile(64)},
		Incompatibility: &session.IncompatibilityProjection{ReasonCode: hostile(64)},
	}
	record.Lifecycle.Delete = &session.DeleteLifecycle{OperationID: hostile(mobileview.CardIDBytes), Step: session.StepDeleteResources}
	record.Lifecycle.LastDeleteResult = &session.DeleteResult{OperationID: hostile(mobileview.CardIDBytes), Outcome: "rejected", Reason: hostile(64), CompletedAt: since}
	live := mobileview.SessionLive{Mode: hostile(64), Integration: strings.Repeat("i", 64), OpenQuestions: make([]int64, mobileview.CardOpenQuestions), Unread: conversation.UnreadLimit, LastActivityAt: &since, Working: new(bool),
		ServiceControlled: true, Observation: &mobileview.Observation{State: "no_recent_progress", PendingBoundary: "provider_tool_pending", PendingSince: &since}}
	for i := range live.OpenQuestions {
		live.OpenQuestions[i] = math.MaxInt64 - int64(i)
	}
	resource, ok := sessionCardResource(mobileview.NewSessionBase(record), live)
	if !ok {
		t.Fatal("no resource")
	}
	upsert, err := encodeMobileUpsert(math.MaxUint64, resource)
	if err != nil {
		t.Fatal(err)
	}
	chunk, err := encodeMobileChunk(hostile(mobileview.CardIDBytes), resource)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("largest session frames: upsert %d bytes, chunk %d bytes of %d", len(upsert.Payload), len(chunk.Payload), mobileFrameLimit)
	if len(upsert.Payload) > mobileFrameLimit*3/4 || len(chunk.Payload) > mobileFrameLimit*3/4 {
		t.Fatalf("largest session frame %d bytes leaves under a quarter of the limit free", max(len(upsert.Payload), len(chunk.Payload)))
	}
	percentage := 100
	profile := environment.Profile{ID: hostile(mobileview.CardIDBytes), Name: hostile(mobileview.CardNameBytes) + "x", Status: hostile(64),
		Admission:   &environment.Admission{State: hostile(64), ReasonCode: hostile(64)},
		Candidate:   &environment.Candidate{State: "failed"},
		Preparation: &environment.Preparation{Identity: hostile(mobileview.CardIDBytes), State: hostile(64), Stage: hostile(64), ReasonCode: hostile(64), Percentage: &percentage, CanRetry: true}}
	profileCard, ok := profileResource(profile)
	if !ok {
		t.Fatal("no profile resource")
	}
	frame, err := encodeMobileUpsert(math.MaxUint64, profileCard)
	if err != nil || len(frame.Payload) > mobileFrameLimit/4 {
		t.Fatalf("largest profile frame %d bytes: %v", len(frame.Payload), err)
	}
}

// An id that is empty or over its bound never makes a frame: not a
// resource, not an upsert, not a removal, not a signal.
func TestMobileResourceIDsAreChecked(t *testing.T) {
	long := strings.Repeat("s", mobileview.CardIDBytes+1)
	if _, ok := sessionCardResource(mobileview.NewSessionBase(session.Record{ID: long, Status: session.StateReady}), mobileview.SessionLive{}); ok {
		t.Fatal("a session with a long id became a resource")
	}
	if _, ok := sessionCardResource(mobileview.NewSessionBase(session.Record{Status: session.StateReady}), mobileview.SessionLive{}); ok {
		t.Fatal("a session without an id became a resource")
	}
	if _, ok := profileResource(environment.Profile{ID: long}); ok {
		t.Fatal("a profile with a long id became a resource")
	}
	if _, ok := conversationListSignal(""); ok {
		t.Fatal("an empty signal")
	}
	for _, id := range []string{"", long} {
		resource := mobileResource{kind: mobileKindSession, id: id, data: mobileHealthData{}}
		for name, encode := range map[string]func() (Frame, error){
			"chunk":  func() (Frame, error) { return encodeMobileChunk("snapshot", resource) },
			"upsert": func() (Frame, error) { return encodeMobileUpsert(1, resource) },
			"remove": func() (Frame, error) { return encodeMobileRemove(1, resource) },
		} {
			if _, err := encode(); !errors.Is(err, errMobileResourceID) {
				t.Fatalf("%s with id of %d bytes: %v", name, len(id), err)
			}
		}
	}
}

// Many cards: every snapshot frame is within the limit and all arrive.
func TestLargeMobileSnapshotStaysWithinTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := newStandSource()
		for i := range 500 {
			source.sessions = append(source.sessions, session.Record{ID: fmt.Sprintf("session-%03d", i), Title: hostile(mobileview.CardTitleBytes),
				Status: session.StateReady, LaunchMode: session.LaunchHeadless, RuntimeReachable: true})
		}
		for i := range 200 {
			source.profiles = append(source.profiles, environment.Profile{ID: fmt.Sprintf("profile-%03d", i), Name: hostile(mobileview.CardNameBytes), Status: "ready"})
		}
		s := newStand(t, source)
		// The first stream starts the profile read; the second one's
		// snapshot holds every card.
		s.mustSubscribe("first")
		device := s.mustSubscribe("device")
		frames := available(t, device)
		chunks := make(map[string]int)
		for _, frame := range frames {
			if len(frame.Payload) > mobileFrameLimit {
				t.Fatalf("snapshot frame of %d bytes", len(frame.Payload))
			}
			if frame.Type == "snapshot.chunk" {
				chunks[frame.Kind]++
			}
		}
		want := map[string]int{
			mobileKindSession: len(source.sessions), mobileKindProfile: len(source.profiles),
			mobileKindLimits: 1, mobileKindVoice: 1, mobileKindRepositories: 1, mobileKindAgent: 2,
		}
		if !maps.Equal(chunks, want) {
			t.Fatalf("snapshot chunks by kind: got %v, want %v", chunks, want)
		}
		if last := frames[len(frames)-1].Type; last != "snapshot.end" {
			t.Fatalf("last frame: got %s, want snapshot.end", last)
		}
	})
}

// The limit holds on the snapshot path as on deltas: a frame over it is
// never sent and ends the subscription instead.
func TestOversizedMobileFrameIsNeverSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStand(t, standWorkspace())
		oversized := mobileResource{kind: mobileKindSession, id: "huge", data: mobileSessionData{mobileview.SessionCard{ID: "huge", Title: strings.Repeat("x", mobileFrameLimit)}}}

		device := s.mustSubscribe("device")
		device.mu.Lock()
		device.mobileSnapshot = &mobileSnapshot{id: "snapshot", resources: []mobileResource{oversized}}
		device.mobileNext = 0
		device.mu.Unlock()
		if _, err := device.NextFrame(t.Context()); !errors.Is(err, errMobileFrameTooLarge) {
			t.Fatalf("oversized snapshot chunk: %v", err)
		}
		if _, err := device.NextFrame(t.Context()); err == nil {
			t.Fatal("the subscription went on after an oversized chunk")
		}

		other := s.mustSubscribe("other")
		available(t, other)
		s.manager.mu.Lock()
		owner := s.manager.owners["owner"]
		before := owner.mobile.sequence
		s.manager.broadcastMobileLocked(owner, func(sequence uint64) (Frame, error) { return encodeMobileUpsert(sequence, oversized) })
		after := uint64(0)
		if owner.mobile != nil {
			after = owner.mobile.sequence
		}
		s.manager.mu.Unlock()
		if after != 0 && after != before {
			t.Fatalf("an unsent frame took a sequence: %d -> %d", before, after)
		}
		if frames := available(t, other); len(frames) != 0 {
			t.Fatalf("oversized delta delivered: %d frames", len(frames))
		}
		if _, err := other.NextFrame(t.Context()); err == nil {
			t.Fatal("the subscription went on after an oversized delta")
		}
	})
}
