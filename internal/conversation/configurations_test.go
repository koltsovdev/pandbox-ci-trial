package conversation

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// The owner's last five successful configurations.

func newRecentHarness(t *testing.T) *harness {
	t.Helper()
	h := newBareHarness(t)
	h.sandboxes.distinct = true
	return h
}

func soloRequest(key, profile string) CreateRequest {
	return CreateRequest{OwnerID: "owner", IdempotencyKey: key, ProfileID: profile, ProfileRevision: 1,
		Primary: AgentSpec{Kind: agents.Claude, Model: catalogModel(agents.Claude), Effort: "high"}}
}

func pairRequest(key, profile string) CreateRequest {
	r := soloRequest(key, profile)
	r.Peer = &AgentSpec{Kind: agents.Codex, Model: catalogModel(agents.Codex), Effort: "medium", ServiceTier: ServiceTierFast}
	return r
}

// create creates a conversation one second after the previous one.
func (h *harness) create(request CreateRequest) Conversation {
	h.t.Helper()
	h.clock.Add(time.Second)
	c, err := h.service.Create(context.Background(), request)
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

func (h *harness) storedConversation(id string) Conversation {
	h.t.Helper()
	p, err := h.repo.ConversationByID(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return p
}

// succeeded creates a conversation and waits until its success is recorded.
func (h *harness) succeeded(request CreateRequest) Conversation {
	h.t.Helper()
	c := h.create(request)
	h.eventually("success recorded", func() bool { return h.storedConversation(c.ID).ConfigurationRecorded })
	return h.storedConversation(c.ID)
}

func (h *harness) recent() []RecentConfiguration {
	h.t.Helper()
	entries, err := h.service.RecentConfigurations(context.Background(), "owner")
	if err != nil {
		h.t.Fatal(err)
	}
	return entries
}

func recentProfiles(entries []RecentConfiguration) []string {
	var profiles []string
	for _, e := range entries {
		profiles = append(profiles, e.ProfileID)
	}
	return profiles
}

func (h *harness) wantRecent(want ...string) {
	h.t.Helper()
	if got := recentProfiles(h.recent()); !slices.Equal(got, want) {
		h.t.Fatalf("recent configurations = %v, want %v", got, want)
	}
}

// Scenario 1: newest first, at most five; an entry carries what a quick
// start repeats and nothing of the conversation itself.
func TestRecentConfigurationsAreTheNewestFiveSuccesses(t *testing.T) {
	h := newRecentHarness(t)
	for i := 1; i <= 3; i++ {
		h.succeeded(soloRequest(fmt.Sprint("k", i), fmt.Sprint("p", i)))
	}
	h.wantRecent("p3", "p2", "p1")
	for i := 4; i <= 7; i++ {
		h.succeeded(soloRequest(fmt.Sprint("k", i), fmt.Sprint("p", i)))
	}
	h.wantRecent("p7", "p6", "p5", "p4", "p3")

	request := pairRequest("full", "pinned")
	request.ProfileRevision, request.ReleaseID, request.AgentFullAccess, request.RepositoryID, request.TaskDescription = 4, "release-9", true, "42", "Fix it"
	c := h.succeeded(request)
	got := h.recent()[0]
	want := Configuration{ProfileID: "pinned", ProfileRevision: 4, ReleaseID: "release-9", AgentFullAccess: true, RepositoryID: "42",
		Participants: []ConfiguredParticipant{{Role: Primary, Agent: request.Primary}, {Role: Peer, Agent: *request.Peer}}}
	if got.ProfileID != want.ProfileID || got.ProfileRevision != 4 || got.ReleaseID != "release-9" || !got.AgentFullAccess || got.RepositoryID != "42" ||
		!slices.Equal(got.Participants, want.Participants) || !got.SucceededAt.Equal(*c.SucceededAt) || got.ConversationID != c.ID {
		t.Fatalf("entry = %+v, want %+v at %v", got, want, c.SucceededAt)
	}
}

// Scenario 2: the same configuration again moves its one entry to the top;
// a Manager restart or a repeated write of the same success moves nothing.
func TestRecentConfigurationMovesOnlyOnANewSuccess(t *testing.T) {
	h := newRecentHarness(t)
	first := h.succeeded(soloRequest("k1", "a"))
	h.succeeded(soloRequest("k2", "b"))
	h.succeeded(soloRequest("k3", "c"))
	again := h.succeeded(soloRequest("k4", "a"))
	h.wantRecent("a", "c", "b")
	if e := h.recent()[0]; e.ConversationID != again.ID || !e.SucceededAt.Equal(*again.SucceededAt) {
		t.Fatalf("top = %+v, want the second success of a (%s)", e, again.ID)
	}

	// The first conversation of a writes its success again (its saved
	// record mark was lost): its older success never moves a.
	h.onRunnerOf(first.ID, func(r *runner) {
		r.conv.ConfigurationRecorded = false
		r.dirty = true
		r.save()
		r.recordConfiguration()
	})
	h.wantRecent("a", "c", "b")
	if e := h.recent()[0]; e.ConversationID != again.ID {
		t.Fatalf("a repeated older success replaced the newer one: %+v", e)
	}

	// A Manager restart recovers every open conversation; none of them
	// becomes ready again or moves its entry.
	h.clock.Add(time.Minute)
	h.service.Close()
	h.service = h.newService()
	t.Cleanup(h.service.Close)
	if err := h.service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.onRunnerOf(first.ID, func(r *runner) { r.housekeeping() })
	h.wantRecent("a", "c", "b")
	if p := h.storedConversation(first.ID); !p.SucceededAt.Equal(*first.SucceededAt) {
		t.Fatalf("restart changed the success time: %v -> %v", first.SucceededAt, p.SucceededAt)
	}
}

func (h *harness) onRunnerOf(id string, fn func(r *runner)) {
	h.t.Helper()
	var r *runner
	h.eventually("runner of "+id, func() bool { r = h.service.runner(id); return r != nil })
	if err := r.call(context.Background(), func() error { fn(r); return nil }); err != nil {
		h.t.Fatal(err)
	}
}

// Scenario 5: a solo and a pair configuration with the same primary are
// two entries; a newer profile revision is the same entry, with it.
func TestRecentConfigurationIdentity(t *testing.T) {
	h := newRecentHarness(t)
	h.succeeded(soloRequest("k1", "p"))
	h.succeeded(pairRequest("k2", "p"))
	entries := h.recent()
	if len(entries) != 2 || len(entries[0].Participants) != 2 || len(entries[1].Participants) != 1 {
		t.Fatalf("solo and pair = %+v", entries)
	}
	newer := soloRequest("k3", "p")
	newer.ProfileRevision = 2
	h.succeeded(newer)
	entries = h.recent()
	if len(entries) != 2 || len(entries[0].Participants) != 1 || entries[0].ProfileRevision != 2 {
		t.Fatalf("after a newer revision = %+v", entries)
	}
	restricted := soloRequest("k4", "p")
	restricted.AgentFullAccess = true
	pinned := soloRequest("k5", "p")
	pinned.ReleaseID = "r1"
	h.succeeded(restricted)
	h.succeeded(pinned)
	if entries = h.recent(); len(entries) != 4 || entries[0].ReleaseID != "r1" || !entries[1].AgentFullAccess || entries[2].AgentFullAccess {
		t.Fatalf("access and release are part of the identity: %+v", entries)
	}
}

// Scenario 6: the entry outlives its conversation's stop.
func TestRecentConfigurationOutlivesItsConversation(t *testing.T) {
	h := newRecentHarness(t)
	c := h.succeeded(soloRequest("k1", "p"))
	if _, err := h.service.Stop(context.Background(), "owner", c.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.storedConversation(c.ID).Status == StatusStopped })
	h.wantRecent("p")
}

// Scenario 7: conversations that become active together give the last five
// distinct configurations in success order (one millisecond: then by
// conversation ID).
func TestRecentConfigurationsOfConcurrentSuccesses(t *testing.T) {
	h := newRecentHarness(t)
	h.sandboxes.ready = false
	var created []Conversation
	for i := 1; i <= 8; i++ {
		created = append(created, h.create(soloRequest(fmt.Sprint("k", i), fmt.Sprint("p", (i-1)%6))))
	}
	h.sandboxes.mu.Lock()
	h.sandboxes.ready = true
	h.sandboxes.mu.Unlock()
	for _, c := range created {
		h.eventually("recorded", func() bool { return h.storedConversation(c.ID).ConfigurationRecorded })
	}
	// Expected: per configuration its latest success, newest five.
	latest := map[string]RecentConfiguration{}
	for _, c := range created {
		p := h.storedConversation(c.ID)
		e := RecentConfiguration{Configuration: *p.Configuration, SucceededAt: *p.SucceededAt, ConversationID: p.ID}
		if stored, ok := latest[e.ProfileID]; !ok || newerSuccess(e, stored) {
			latest[e.ProfileID] = e
		}
	}
	var want []RecentConfiguration
	for _, e := range latest {
		want = append(want, e)
	}
	slices.SortFunc(want, func(a, b RecentConfiguration) int {
		if newerSuccess(a, b) {
			return -1
		}
		return 1
	})
	want = want[:5]
	got := h.recent()
	if len(got) != 5 {
		t.Fatalf("recent = %+v", got)
	}
	for i := range want {
		if got[i].ConversationID != want[i].ConversationID || !got[i].SucceededAt.Equal(want[i].SucceededAt) {
			t.Fatalf("recent[%d] = %s %v, want %s %v", i, got[i].ConversationID, got[i].SucceededAt, want[i].ConversationID, want[i].SucceededAt)
		}
	}
}
