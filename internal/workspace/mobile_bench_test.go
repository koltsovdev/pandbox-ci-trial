package workspace

import (
	"fmt"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

// benchmarkOwner is 50 sessions and 20 profiles, as projected.
func benchmarkOwner() Snapshot {
	enabled := true
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	snapshot := Snapshot{SourceHealth: map[string]string{"profiles": "healthy"}}
	for i := range 50 {
		mode := session.LaunchHeadless
		if i%5 == 0 {
			mode = session.LaunchInteractive
		}
		record := session.Record{ID: fmt.Sprintf("session-%02d", i), Title: "Fix the flaky build in the release pipeline", Status: session.StateReady,
			LaunchMode: mode, RuntimeReachable: true, ActiveExecutions: i % 2, ViewRevision: int64(i), CreatedAt: now, UpdatedAt: now,
			DisplayIdentity: &session.DisplayIdentity{Name: "Amber", ColorKey: "amber", Background: "#F5A524", Foreground: "#1A1A1A"},
			RepositoryPath:  "group/project", ProfileID: "profile-01", AgentSelection: &session.AgentSelection{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"},
			Tools: []session.Tool{{Name: "go", Version: "1.26.1"}, {Name: "node", Version: "24.3.0"}},
			Recap: &recap.Record{Summary: "Build fixed; the release tests are running against the new image.", UpdatedAt: now}, RecapEnabled: &enabled}
		value := projectSession(record)
		value.SessionMode, value.LastActivityAt = SessionModePair, &now
		snapshot.Sessions = append(snapshot.Sessions, value)
	}
	percentage := 40
	for i := range 20 {
		snapshot.EnvironmentProfiles = append(snapshot.EnvironmentProfiles, environment.Profile{ID: fmt.Sprintf("profile-%02d", i), Name: "Go and Mongo",
			Revision: 3, Status: "preparing", UpdatedAt: now, Admission: &environment.Admission{State: "admitted"},
			Preparation: &environment.Preparation{Identity: "prep", State: "running", Stage: "service_images", Percentage: &percentage}})
	}
	return snapshot
}

// The mobile work one publication adds under the Manager lock: cards and
// their fingerprints for every resource.
func BenchmarkMobilePublicationUnderLock(b *testing.B) {
	snapshot := benchmarkOwner()
	b.ReportAllocs()
	for b.Loop() {
		mobileHashes(mobileResources(snapshot, time.Now()))
	}
}

// The web's own hashing of the same owner, for comparison.
func BenchmarkWebPublicationUnderLock(b *testing.B) {
	snapshot := benchmarkOwner()
	b.ReportAllocs()
	for b.Loop() {
		snapshotHashes(snapshot)
	}
}

// Encoding every changed card of the owner, the worst delta.
func BenchmarkMobileEncodingOfEveryCard(b *testing.B) {
	resources := mobileResources(benchmarkOwner(), time.Now())
	b.ReportAllocs()
	for b.Loop() {
		for i, resource := range resources {
			if _, err := encodeMobileUpsert(uint64(i+1), resource); err != nil {
				b.Fatal(err)
			}
		}
	}
}
