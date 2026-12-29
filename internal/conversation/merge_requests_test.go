package conversation

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/session"
)

// fakeGitLab holds the merge requests of the tests. Its links are read as
// the real client reads them.
type fakeGitLab struct {
	*gitlab.Client
	mu        sync.Mutex
	requests  map[gitlab.MergeRequestRef]gitlab.MergeRequest
	pipelines map[string]gitlab.Pipeline // after a merge, by commit
	readOnly  bool
	readErr   error
	scopesErr error
	// changeErr is the answer to a change; applied: it happened anyway.
	changeErr error
	applied   bool
	reads     []string // the owner and how many were read at once
	scopes    int
	changes   []string
	// during runs once, inside the next request.
	during func()
}

func (g *fakeGitLab) request() {
	g.mu.Lock()
	during := g.during
	g.during = nil
	g.mu.Unlock()
	if during != nil {
		during()
	}
}

type noToken struct{}

func (noToken) GitLabToken(context.Context, string) (string, error) {
	return "", errors.New("no token")
}

func (g *fakeGitLab) ReadMergeRequests(_ context.Context, owner string, queries []gitlab.MergeRequestQuery) ([]gitlab.MergeRequestAnswer, error) {
	g.request()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reads = append(g.reads, fmt.Sprintf("%s %d", owner, len(queries)))
	if g.readErr != nil {
		return nil, g.readErr
	}
	answers := make([]gitlab.MergeRequestAnswer, len(queries))
	for index, query := range queries {
		if query.MergeSHA != "" {
			if pipeline, found := g.pipelines[query.MergeSHA]; found && query.Branch == "main" {
				answers[index].Pipeline = &pipeline
			}
		} else if request, found := g.requests[query.MergeRequestRef]; found {
			answers[index].MergeRequest = &request
		}
	}
	return answers, nil
}

func (g *fakeGitLab) CanDecide(context.Context, string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.scopes++
	return !g.readOnly, g.scopesErr
}

func (g *fakeGitLab) change(name string, ref gitlab.MergeRequestRef, change func(*gitlab.MergeRequest)) error {
	g.request()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.changes = append(g.changes, name)
	if g.changeErr == nil || g.applied {
		request := g.requests[ref]
		change(&request)
		g.requests[ref] = request
	}
	return g.changeErr
}

func (g *fakeGitLab) Merge(_ context.Context, owner string, ref gitlab.MergeRequestRef, sha string, deleteBranch bool) error {
	return g.change(fmt.Sprintf("%s merge !%d %s delete=%t", owner, ref.IID, sha, deleteBranch), ref, func(m *gitlab.MergeRequest) { m.State, m.MergeSHA = "merged", "merge-of-"+sha })
}

func (g *fakeGitLab) MergePrepared(ctx context.Context, owner string, ref gitlab.MergeRequestRef, seen *gitlab.MergeRequest, deleteBranch bool) error {
	return g.Merge(ctx, owner, ref, seen.SHA, deleteBranch)
}

func (g *fakeGitLab) Close(_ context.Context, owner string, ref gitlab.MergeRequestRef) error {
	return g.change(fmt.Sprintf("%s close !%d", owner, ref.IID), ref, func(m *gitlab.MergeRequest) { m.State = "closed" })
}

// set changes merge request iid of team/api.
func (g *fakeGitLab) set(iid int, change func(*gitlab.MergeRequest)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ref := gitlab.MergeRequestRef{Project: "team/api", IID: iid}
	request, found := g.requests[ref]
	if !found {
		request = gitlab.MergeRequest{Title: "Retry once", URL: mergeLink(iid), SourceBranch: "retry", TargetBranch: "main", State: "opened", SHA: "head", CanMerge: true, Files: 3, Additions: 20, Deletions: 4}
	}
	change(&request)
	g.requests[ref] = request
}

func (g *fakeGitLab) fault(change func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	change()
}

func mergeLink(iid int) string {
	return fmt.Sprintf("https://gitlab.example/team/api/-/merge_requests/%d", iid)
}

func pipelineOf(status string, finishedAt time.Time) gitlab.Pipeline {
	pipeline := gitlab.Pipeline{ID: 324, URL: "https://gitlab.example/p/324", Status: status, Duration: 26 * time.Minute}
	if pipeline.Finished() {
		pipeline.FinishedAt = &finishedAt
	}
	return pipeline
}

func withPipeline(status string) func(*gitlab.MergeRequest) {
	return func(m *gitlab.MergeRequest) {
		pipeline := pipelineOf(status, time.Unix(1000, 0))
		m.Pipeline = &pipeline
	}
}

type mergeRooms struct {
	questionRooms
	gitlab *fakeGitLab
}

func newMergeRooms(t *testing.T) mergeRooms {
	t.Helper()
	rs, _ := newQuestionRooms(t)
	client, err := gitlab.NewClient("https://gitlab.example", noToken{})
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitLab{Client: client, requests: map[gitlab.MergeRequestRef]gitlab.MergeRequest{}, pipelines: map[string]gitlab.Pipeline{}}
	rs.mergeRequests = fake
	rs.service.mergeWatches = mergeWatches(fake, nil)
	return mergeRooms{rs, fake}
}

// read is one pass of the watch.
func (rs mergeRooms) read() {
	rs.t.Helper()
	for host := range rs.service.mergeWatches {
		rs.service.readMergeRequests(context.Background(), host)
		rs.service.readDecisions(context.Background(), host)
	}
}

func (h *harness) callMerge(requestID string, iid int) execution.PeerDecision {
	h.t.Helper()
	return h.callQuestions(requestID, mergeRequestRequest, map[string]any{"url": mergeLink(iid), "done": "Cards are retried once.", "checked": "All tests.", "attention": "Nothing special."})
}

// opened is a room whose merge request 12 waits for the user as #1.
func (rs mergeRooms) opened() *harness {
	rs.t.Helper()
	room := rs.running("room")
	rs.gitlab.set(12, withPipeline("success"))
	if got := room.callMerge("m1", 12); !got.OK {
		rs.t.Fatalf("request_merge = %+v", got)
	}
	rs.read()
	room.wantMerges("1 open")
	return room
}

func (h *harness) wantMerges(want ...string) {
	h.t.Helper()
	got := []string{}
	for _, request := range h.stored().MergeRequests {
		got = append(got, fmt.Sprintf("%d %s", request.Number, request.Stage))
	}
	if !slices.Equal(got, append([]string{}, want...)) {
		h.t.Fatalf("merge requests = %v, want %v", got, want)
	}
}

// texts are the messages about merge requests, in order.
func (h *harness) texts() []string {
	texts := []string{}
	for _, event := range h.eventsOf(EventUserInput) {
		texts = append(texts, event.Data["text"].(string))
	}
	return texts
}

func (h *harness) wantTexts(want ...string) {
	h.t.Helper()
	if got := h.texts(); !slices.Equal(got, want) {
		h.t.Fatalf("messages =\n%s\nwant\n%s", strings.Join(got, "\n---\n"), strings.Join(want, "\n---\n"))
	}
}

func (h *harness) mergePhases() []string {
	var phases []string
	for _, event := range h.eventsOf(EventUserQuestion) {
		phases = append(phases, event.Data["phase"].(string))
	}
	return phases
}

func (h *harness) decide(action, sha, text string) error {
	return h.service.DecideMergeRequest(context.Background(), MergeDecision{OwnerID: "owner", ConversationID: h.pair.ID, Number: 1,
		MergeChoice: MergeChoice{Action: action, SHA: sha, Text: text}, IdempotencyKey: "key-" + action})
}

// How the messages about the only merge request of a test begin.
var (
	itsName     = fmt.Sprintf("#1 MR !%d → ", 12)
	fromPandbox = "Update from Pandbox, not from the user:\n" + itsName
	fromPage    = "Answer from the Questions page:\n" + itsName
)

func TestMergeRequestFromItsPipelineToThatOfTheMerge(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.running("room")
	rs.gitlab.set(12, withPipeline("running"))
	if got := room.callMerge("m1", 12); !got.OK || !strings.HasPrefix(got.Message, "Merge request !12 is #1.") {
		t.Fatalf("request_merge = %+v", got)
	}
	if len(rs.gitlab.reads) != 0 {
		t.Fatal("the call of the tool waited for GitLab")
	}
	open := func() []QuestionView {
		t.Helper()
		list, err := rs.service.Questions(context.Background(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Open) != 0 {
			t.Fatalf("a merge request among the questions: %+v", list.Open)
		}
		return list.Merges
	}
	rs.read()
	room.wantMerges("1 checks")
	if got := open(); len(got) != 0 || len(room.stored().OpenQuestions()) != 0 {
		t.Fatalf("a card before the pipeline has passed: %+v", got)
	}

	rs.gitlab.set(12, func(m *gitlab.MergeRequest) {
		withPipeline("success")(m)
		m.Pipeline.OptionalFailedJobs = []string{"lint"}
	})
	rs.read()
	got := open()
	if len(got) != 1 || got[0].Number != 1 || got[0].Question.Question != "Retry once" || !got[0].BlocksTask || got[0].Merge == nil || !slices.Equal(room.stored().OpenQuestions(), []int64{1}) {
		t.Fatalf("open cards = %+v", got)
	}
	if card := got[0].Merge; card.IID != 12 || card.SHA != "head" || card.SourceBranch != "retry" || card.TargetBranch != "main" || card.Files != 3 || !card.CanDecide ||
		card.Done != "Cards are retried once." || card.Pipeline.ID != 324 || card.Pipeline.Seconds != 26*60 || card.Pipeline.OptionalFailed != 1 {
		t.Fatalf("card = %+v, pipeline %+v", card, card.Pipeline)
	}
	room.wantTexts()

	// The agent sleeps meanwhile; the decision wakes it.
	room.idleOut()
	if err := room.decide(MergeDeleteBranch, "head", " Thanks! "); err != nil {
		t.Fatal(err)
	}
	room.deliveredCount(1)
	merged := fromPage + "merged into main, source branch deletion requested. Thanks!\nThe result of the pipeline of main arrives later. Do not poll."
	room.wantTexts(merged)
	room.wantMerges("1 merged")
	if want := []string{"owner merge !12 head delete=true"}; !slices.Equal(rs.gitlab.changes, want) || len(open()) != 0 {
		t.Fatalf("changes = %v, open %v", rs.gitlab.changes, open())
	}
	if input := room.eventsOf(EventUserInput)[0].historyWire().Data; input["question_id"] == nil || input["from_web"] != true {
		t.Fatalf("decision on the wire = %+v", input)
	}

	// The pipeline of the merge fails, is retried and passes: each result
	// is told once, also after a restart.
	pipeline := func(status string, at int64) {
		rs.gitlab.fault(func() {
			result := pipelineOf(status, time.Unix(at, 0))
			if status == "failed" {
				result.Stages, result.FailedJobs = []gitlab.PipelineStage{{Name: "test", Status: "success"}, {Name: "deploy", Status: "failed"}}, []string{"deploy:v1"}
			}
			rs.gitlab.pipelines["merge-of-head"] = result
		})
	}
	failed := fromPandbox + "after the merge, the pipeline of main #324 failed after 26 min. Stages passed: test. Stages failed: deploy. Failed jobs: deploy:v1. https://gitlab.example/p/324\n" +
		"If it is retried within a day, its new result arrives too. Do not poll."
	pipeline("failed", 1000)
	rs.read()
	rs.restart(nil)
	rs.read()
	room.wantTexts(merged, failed)
	pipeline("running", 0)
	rs.read()
	pipeline("failed", 2000)
	rs.read()
	rs.read()
	room.wantTexts(merged, failed, failed)
	pipeline("success", 3000)
	rs.read()
	room.wantTexts(merged, failed, failed, fromPandbox+"after the merge, the pipeline of main #324 passed after 26 min. https://gitlab.example/p/324")
	room.wantMerges()
	if input := room.eventsOf(EventUserInput)[1].historyWire().Data; input["from_web"] != false {
		t.Fatalf("message of Pandbox on the wire = %+v", input)
	}
	if want := []string{MergeChecks, MergeOpen, MergeMerged}; !slices.Equal(room.mergePhases(), want) {
		t.Fatalf("phases = %v", room.mergePhases())
	}
	reads := len(rs.gitlab.reads)
	if rs.read(); len(rs.gitlab.reads) != reads {
		t.Fatal("GitLab is asked with nothing to watch")
	}
}

// Whatever ends the watch without the user's card, the agent hears it once.
func TestMergeRequestEndsWithoutACard(t *testing.T) {
	const again = "\nIt does not wait for the user any more. Fix it, push and call request_merge again."
	for name, tc := range map[string]struct {
		change func(*gitlab.MergeRequest)
		phase  string
		want   string
	}{
		"failed":    {withPipeline("failed"), mergeFailed, fromPandbox + "its pipeline #324 failed after 26 min. https://gitlab.example/p/324" + again},
		"canceled":  {withPipeline("canceled"), mergeFailed, fromPandbox + "its pipeline #324 was canceled after 26 min. https://gitlab.example/p/324" + again},
		"draft":     {func(m *gitlab.MergeRequest) { withPipeline("success")(m); m.Draft = true }, mergeDraft, fromPandbox + "it is a draft. Mark it as ready and call request_merge again."},
		"closed":    {func(m *gitlab.MergeRequest) { m.State = "closed" }, mergeClosed, fromPandbox + "closed without merging on GitLab."},
		"no access": {nil, mergeLost, fromPandbox + "Pandbox cannot read it in GitLab and stopped watching it. Check the link and what the connected token can see."},
	} {
		t.Run(name, func(t *testing.T) {
			rs := newMergeRooms(t)
			room := rs.running("room")
			if tc.change != nil {
				rs.gitlab.set(12, tc.change)
			}
			if got := room.callMerge("m1", 12); !got.OK {
				t.Fatalf("request_merge = %+v", got)
			}
			rs.read()
			rs.read()
			room.wantTexts(tc.want)
			room.wantMerges()
			if want := []string{MergeChecks, tc.phase}; !slices.Equal(room.mergePhases(), want) {
				t.Fatalf("phases = %v", room.mergePhases())
			}
		})
	}
}

func TestMergeOnTheGitLabSite(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.opened()
	// A fast-forward merge makes no commit of its own.
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "merged" })
	rs.read()
	merged := fromPandbox + "merged into main on GitLab.\nThe result of the pipeline of main arrives later. Do not poll."
	room.wantTexts(merged)
	if got := room.stored().MergeRequests[0].MergeSHA; got != "head" {
		t.Fatalf("awaited commit = %q", got)
	}
	rs.clock.Add(pipelineWait - time.Second)
	rs.read()
	room.wantMerges("1 merged")
	rs.clock.Add(time.Second)
	rs.read()
	room.wantTexts(merged, fromPandbox+"no pipeline of main appeared within 3 minutes of the merge. Nothing more will be reported.")
	room.wantMerges()
}

func TestAFailedPipelineAfterTheMergeIsWatchedForADay(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.opened()
	if err := room.decide(MergeKeepBranch, "head", ""); err != nil {
		t.Fatal(err)
	}
	rs.gitlab.fault(func() { rs.gitlab.pipelines["merge-of-head"] = pipelineOf("failed", time.Unix(1000, 0)) })
	rs.read()
	room.wantMerges("1 merged")
	messages := len(room.texts())
	// It does not take the place of a merge request that waits.
	for iid := 21; iid < 21+waitingMergeLimit; iid++ {
		if got := room.callMerge(fmt.Sprint(iid), iid); !got.OK {
			t.Fatalf("request_merge !%d = %+v", iid, got)
		}
		rs.gitlab.set(iid, withPipeline("running"))
	}
	if got := room.callMerge("more", 30); got.Code != "too_many_merge_requests" {
		t.Fatalf("one more = %+v", got)
	}
	rs.clock.Add(mergeResultsKept)
	rs.read()
	room.wantMerges("2 checks", "3 checks", "4 checks")
	if got := room.texts(); len(got) != messages {
		t.Fatalf("messages = %v", got)
	}
}

// Without a pipeline the card waits until GitLab had the time to create one.
// New commits take the card back until theirs has passed.
func TestCardFollowsTheCommitAndItsPipeline(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.running("room")
	rs.gitlab.set(12, func(*gitlab.MergeRequest) {})
	room.callMerge("m1", 12)
	rs.read()
	room.wantMerges("1 checks")
	rs.clock.Add(pipelineWait)
	rs.read()
	room.wantMerges("1 open")
	rs.read()
	room.wantMerges("1 open")

	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.SHA = "next" })
	rs.read()
	room.wantMerges("1 checks")
	rs.gitlab.set(12, withPipeline("running"))
	rs.clock.Add(time.Hour)
	rs.read()
	room.wantMerges("1 checks")
	for _, status := range []string{"manual", "skipped"} {
		// Even a pipeline that is quicker than the watch: the page that shows
		// the card of the old commit must see it leave.
		rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.SHA = status; withPipeline(status)(m) })
		rs.read()
		room.wantMerges("1 checks")
		rs.read()
		room.wantMerges("1 open")
		if card := room.stored().MergeRequests[0]; card.SHA != status || (card.Pipeline == nil) != (status == "skipped") {
			t.Fatalf("card = %+v", card)
		}
	}
	room.wantTexts()
}

func TestReturnToTheAgent(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.opened()
	for range 2 { // the page repeats an unconfirmed decision with its key
		if err := room.decide(MergeReturn, "head", "Two spaces are left."); err != nil {
			t.Fatal(err)
		}
	}
	room.wantTexts(fromPage + "returned to you: Two spaces are left.\nIt is still open. After the changes call request_merge again.")
	room.wantMerges()
	if len(rs.gitlab.changes) != 0 {
		t.Fatalf("GitLab was changed: %v", rs.gitlab.changes)
	}
	if got := room.callMerge("m2", 12); !got.OK || !strings.Contains(got.Message, "#2") {
		t.Fatalf("request_merge after the return = %+v", got)
	}
}

func TestCloseFromTheCard(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.opened()
	for range 2 {
		if err := room.decide(MergeClose, "head", "Not needed."); err != nil {
			t.Fatal(err)
		}
	}
	room.wantTexts(fromPage + "closed without merging. Not needed.")
	room.wantMerges()
	if want := []string{"owner close !12"}; !slices.Equal(rs.gitlab.changes, want) {
		t.Fatalf("changes = %v", rs.gitlab.changes)
	}
}

func TestMergeRefusedError(t *testing.T) {
	for refusal, want := range map[MergeRefusedError]string{
		{Action: MergeClose}:                                "GitLab refused to close",
		{Action: MergeKeepBranch}:                           "GitLab refused to merge",
		{Action: MergeDeleteBranch, Status: "not approved"}: "GitLab refused to merge: not approved",
	} {
		if got := refusal.Error(); got != want {
			t.Errorf("refusal = %q, want %q", got, want)
		}
	}
}

func TestDecisionsThatChangeNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		action, sha, text string
		change            func(*fakeGitLab)
		want              error
	}{
		"unknown action":     {"approve", "head", "", nil, ErrInvalidInput},
		"merge of any":       {MergeKeepBranch, "", "", nil, ErrInvalidInput},
		"return of nothing":  {MergeReturn, "head", "  ", nil, ErrInvalidInput},
		"long comment":       {MergeClose, "head", strings.Repeat("x", questionAnswerBytes+1), nil, ErrAnswerTooLong},
		"card of old commit": {MergeKeepBranch, "old", "", nil, ErrMergeRequestChanged},
		"new commit":         {MergeKeepBranch, "head", "", func(g *fakeGitLab) { g.changeErr = gitlab.ErrChanged }, ErrMergeRequestChanged},
		"rate limit":         {MergeKeepBranch, "head", "", func(g *fakeGitLab) { g.changeErr = &gitlab.RateLimitError{} }, ErrMergeLimited},
		"token":              {MergeClose, "head", "", func(g *fakeGitLab) { g.changeErr = gitlab.ErrAuthorizationRejected }, ErrMergeForbidden},
		"no answer":          {MergeKeepBranch, "head", "", func(g *fakeGitLab) { g.changeErr = errors.New("timeout") }, ErrUnconfirmed},
	} {
		t.Run(name, func(t *testing.T) {
			rs := newMergeRooms(t)
			room := rs.opened()
			if tc.change != nil {
				rs.gitlab.fault(func() { tc.change(rs.gitlab) })
			}
			if err := room.decide(tc.action, tc.sha, tc.text); !errors.Is(err, tc.want) {
				t.Fatalf("decision = %v, want %v", err, tc.want)
			}
			room.wantMerges("1 open")
			room.wantTexts()
			card := room.stored().MergeRequests[0]
			if card.CanDecide == (name == "token") {
				t.Fatalf("can decide = %t", card.CanDecide)
			}
			// Only an unknown result can still be the user's own.
			if (card.Choice != nil) != (name == "no answer") {
				t.Fatalf("choice = %+v", card.Choice)
			}
		})
	}
	rs := newMergeRooms(t)
	room := rs.opened()
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.MergeStatus = "not_approved" })
	rs.gitlab.fault(func() { rs.gitlab.changeErr = gitlab.ErrInvalidRequest })
	var refused *MergeRefusedError
	if err := room.decide(MergeKeepBranch, "head", ""); !errors.As(err, &refused) || refused.Status != "not approved" {
		t.Fatalf("refusal = %v", err)
	}
	// The status is about a merge only.
	if err := room.decide(MergeClose, "head", ""); !errors.As(err, &refused) || *refused != (MergeRefusedError{Action: MergeClose}) {
		t.Fatalf("refusal to close = %v", err)
	}
	decision := MergeDecision{OwnerID: "stranger", ConversationID: room.pair.ID, Number: 1, MergeChoice: MergeChoice{Action: MergeClose, SHA: "head"}, IdempotencyKey: "foreign"}
	if err := room.service.DecideMergeRequest(context.Background(), decision); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another owner = %v", err)
	}
	decision.OwnerID, decision.Number = "owner", 9
	if err := room.service.DecideMergeRequest(context.Background(), decision); !errors.Is(err, ErrQuestionClosed) {
		t.Fatalf("unknown number = %v", err)
	}
}

// What GitLab shows decides, not what it answered to the click. The decision
// and its comment reach the agent whenever that becomes known.
func TestMergeWhoseAnswerWasLost(t *testing.T) {
	merged := fromPage + "merged into main, source branch kept. Thanks!\nThe result of the pipeline of main arrives later. Do not poll."
	rs := newMergeRooms(t)
	room := rs.opened()
	rs.gitlab.fault(func() { rs.gitlab.changeErr, rs.gitlab.applied = errors.New("timeout"), true })
	if err := room.decide(MergeKeepBranch, "head", "Thanks!"); err != nil {
		t.Fatalf("a merge GitLab shows = %v", err)
	}
	room.wantTexts(merged)

	rs = newMergeRooms(t)
	room = rs.opened()
	rs.gitlab.fault(func() {
		rs.gitlab.changeErr, rs.gitlab.applied, rs.gitlab.readErr = errors.New("timeout"), true, errors.New("timeout")
	})
	if err := room.decide(MergeKeepBranch, "head", "Thanks!"); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("a merge GitLab does not show = %v", err)
	}
	room.wantMerges("1 open")
	rs.restart(func() { rs.gitlab.fault(func() { rs.gitlab.readErr = nil }) })
	rs.read()
	if err := room.decide(MergeKeepBranch, "head", "Thanks!"); err != nil {
		t.Fatalf("the repeated decision = %v", err)
	}
	room.wantTexts(merged)
	if len(rs.gitlab.changes) != 1 {
		t.Fatalf("changes = %v", rs.gitlab.changes)
	}
	if choice := room.stored().MergeRequests[0].Choice; choice != nil {
		t.Fatalf("a known result keeps %+v", choice)
	}
}

// A choice about one commit says nothing about the next one.
func TestAnUnknownResultEndsWithItsCommit(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.opened()
	rs.gitlab.fault(func() { rs.gitlab.changeErr = errors.New("timeout") })
	if err := room.decide(MergeKeepBranch, "head", "Thanks!"); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("decision = %v", err)
	}
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.SHA, m.State = "next", "merged" })
	rs.read()
	room.wantTexts(fromPandbox + "merged into main on GitLab.\nThe result of the pipeline of main arrives later. Do not poll.")
}

// Without a working token nothing can become known, so the watch ends. Any
// other error is repeated.
func TestMergeRequestsWithoutAccessToGitLab(t *testing.T) {
	const lost = "GitLab is not connected to Pandbox or rejects its token. Pandbox stopped watching it."
	for name, refusal := range map[string]error{
		"no token": fmt.Errorf("load GitLab authorization: %w", credentials.ErrNotFound),
		"revoked":  fmt.Errorf("%w: status 401", gitlab.ErrAuthorizationRejected),
	} {
		t.Run(name, func(t *testing.T) {
			rs := newMergeRooms(t)
			room := rs.opened()
			for _, passing := range []error{errors.New("timeout"), &gitlab.RateLimitError{}} {
				rs.gitlab.fault(func() { rs.gitlab.readErr = passing })
				rs.read()
				room.wantMerges("1 open")
			}
			rs.gitlab.fault(func() { rs.gitlab.readErr = refusal })
			rs.read()
			rs.read()
			room.wantTexts(fromPandbox + lost)
			room.wantMerges()
			if want := []string{MergeChecks, MergeOpen, mergeLost}; !slices.Equal(room.mergePhases(), want) {
				t.Fatalf("phases = %v", room.mergePhases())
			}
		})
	}
	rs := newMergeRooms(t)
	room := rs.opened()
	if err := room.decide(MergeKeepBranch, "head", ""); err != nil {
		t.Fatal(err)
	}
	rs.gitlab.fault(func() { rs.gitlab.readErr = gitlab.ErrAuthorizationRejected })
	rs.read()
	room.wantMerges()
	if texts := room.texts(); len(texts) != 2 || texts[1] != fromPandbox+lost {
		t.Fatalf("messages = %q", texts)
	}
	// The feed goes on to say that it is merged.
	if want := []string{MergeChecks, MergeOpen, MergeMerged}; !slices.Equal(room.mergePhases(), want) {
		t.Fatalf("phases = %v", room.mergePhases())
	}
}

// A GitLab that fails for long would leave the agent waiting for ever.
func TestMergeRequestIsGivenUpAfterManyFailedReads(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.opened()
	fail := func(times int) {
		rs.gitlab.fault(func() { rs.gitlab.readErr = errors.New("status 502") })
		for range times {
			rs.read()
		}
	}
	fail(mergeReadLimit - 1)
	rs.gitlab.fault(func() { rs.gitlab.readErr = nil })
	rs.read()
	fail(mergeReadLimit - 1)
	room.wantMerges("1 open")
	room.wantTexts()
	// The last one uses up the time of the pass.
	ctx, cancel := context.WithCancel(context.Background())
	rs.gitlab.fault(func() { rs.gitlab.during = cancel })
	rs.service.readMergeRequests(ctx, "")
	room.wantTexts(fromPandbox + "Pandbox stopped watching it after 30 failed attempts to read it in GitLab. Tell the user, or call request_merge again later.")
	room.wantMerges()
	if want := []string{MergeChecks, MergeOpen, mergeLost}; !slices.Equal(room.mergePhases(), want) {
		t.Fatalf("phases = %v", room.mergePhases())
	}
}

func TestRateLimitsDoNotCountAsFailedReads(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.running("room")
	rs.gitlab.set(12, withPipeline("success"))
	room.callMerge("m1", 12)
	rs.gitlab.fault(func() { rs.gitlab.readErr = &gitlab.RateLimitError{} })
	for range mergeReadLimit + 1 {
		rs.read()
	}
	if len(rs.gitlab.reads) != mergeReadLimit+1 {
		t.Fatalf("read %d times", len(rs.gitlab.reads))
	}
	room.wantMerges("1 checks")
	room.wantTexts()
	rs.gitlab.fault(func() { rs.gitlab.readErr = nil })
	rs.read()
	room.wantMerges("1 open")
}

func TestMergeOutcomesSurviveUnreadableScopes(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*gitlab.MergeRequest)
		phase  string
		text   string
	}{
		"failed": {withPipeline("failed"), mergeFailed, "its pipeline #324 failed after 26 min. https://gitlab.example/p/324\nIt does not wait for the user any more. Fix it, push and call request_merge again."},
		"merged": {func(m *gitlab.MergeRequest) { m.State = "merged" }, MergeMerged, "merged into main on GitLab.\nThe result of the pipeline of main arrives later. Do not poll."},
	} {
		t.Run(name, func(t *testing.T) {
			rs := newMergeRooms(t)
			room := rs.running("room")
			rs.gitlab.set(12, tc.change)
			room.callMerge("m1", 12)
			// GitLab returned the answer but the token lookup used up the pass.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rs.gitlab.fault(func() { rs.gitlab.during, rs.gitlab.scopesErr = cancel, context.DeadlineExceeded })
			rs.service.readMergeRequests(ctx, "")
			room.wantTexts(fromPandbox + tc.text)
			if phases := room.mergePhases(); !slices.Equal(phases, []string{MergeChecks, tc.phase}) {
				t.Fatalf("phases = %v", phases)
			}
		})
	}
}

func TestRejectedMergeScopesRemovePermissionWithoutWarning(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			rs := newMergeRooms(t)
			var logs lockedBuffer
			rs.useLogger(&logs)
			first := rs.opened()
			if !first.stored().MergeRequests[0].CanDecide {
				t.Fatal("first card has no permission to revoke")
			}
			second := rs.running("second")
			rs.gitlab.set(13, withPipeline("success"))
			second.callMerge("m2", 13)
			rs.gitlab.fault(func() { rs.gitlab.scopesErr = fmt.Errorf("%w: status %d", gitlab.ErrAuthorizationRejected, status) })
			rs.read()
			for _, room := range []*harness{first, second} {
				request := room.stored().MergeRequests[0]
				if request.Stage != MergeOpen || request.CanDecide {
					t.Fatalf("request #%d: stage %s, can decide %t", request.Number, request.Stage, request.CanDecide)
				}
			}
			if strings.Contains(logs.String(), "GitLab token scopes could not be read") {
				t.Fatal("authorization rejection logged as a temporary failure")
			}
		})
	}
}

func TestMergeCardsKeepTheirOwnPermissionsUntilScopesReturn(t *testing.T) {
	rs := newMergeRooms(t)
	first := rs.opened()
	second := rs.running("second")
	rs.gitlab.set(13, withPipeline("success"))
	second.callMerge("m2", 13)
	rs.gitlab.fault(func() { rs.gitlab.scopesErr = errors.New("status 502") })
	for range mergeReadLimit + 1 {
		rs.read()
	}
	check := func(allowed bool) {
		t.Helper()
		list, err := rs.service.Questions(context.Background(), "owner")
		if err != nil || len(list.Merges) != 2 {
			t.Fatalf("cards = %+v, error = %v", list, err)
		}
		for _, card := range list.Merges {
			if card.Merge.CanDecide != (card.Number == 1 || allowed) {
				t.Fatalf("permission for #%d = %t", card.Number, card.Merge.CanDecide)
			}
		}
	}
	check(false)
	rs.gitlab.fault(func() { rs.gitlab.scopesErr = nil })
	rs.read()
	check(true)
	first.wantTexts()
	second.wantTexts()
	if phases := second.mergePhases(); !slices.Equal(phases, []string{MergeChecks, MergeOpen}) {
		t.Fatalf("phases = %v", phases)
	}
}

// Another decision while GitLab works on the first is refused and leaves the
// first, with its comment, as it is. The page may repeat the same one.
func TestASecondDecisionDoesNotReplaceTheRunningOne(t *testing.T) {
	merged := fromPage + "merged into main, source branch kept. Thanks!\nThe result of the pipeline of main arrives later. Do not poll."
	rs := newMergeRooms(t)
	room := rs.opened()
	refused := map[string]error{}
	rs.gitlab.fault(func() {
		rs.gitlab.during = func() {
			for action, text := range map[string]string{MergeClose: "", MergeReturn: "Not yet.", MergeDeleteBranch: "Thanks!"} {
				refused[action] = room.decide(action, "head", text)
			}
		}
	})
	if err := room.decide(MergeKeepBranch, "head", "Thanks!"); err != nil {
		t.Fatal(err)
	}
	for action, err := range refused {
		if !errors.Is(err, ErrMergeDeciding) {
			t.Errorf("%s = %v", action, err)
		}
	}
	room.wantTexts(merged)
	if want := []string{"owner merge !12 head delete=false"}; len(refused) != 3 || !slices.Equal(rs.gitlab.changes, want) {
		t.Fatalf("changes = %v, refused %v", rs.gitlab.changes, refused)
	}

	rs = newMergeRooms(t)
	room = rs.opened()
	var repeated error
	rs.gitlab.fault(func() {
		rs.gitlab.during = func() { repeated = room.decide(MergeKeepBranch, "head", "Thanks!") }
	})
	if err := room.decide(MergeKeepBranch, "head", "Thanks!"); err != nil || repeated != nil {
		t.Fatalf("decision = %v, its repetition = %v", err, repeated)
	}
	room.wantTexts(merged)

	// After an unknown result the user may choose anew.
	rs = newMergeRooms(t)
	room = rs.opened()
	rs.gitlab.fault(func() { rs.gitlab.changeErr = errors.New("timeout") })
	if err := room.decide(MergeKeepBranch, "head", "Thanks!"); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("decision = %v", err)
	}
	rs.gitlab.fault(func() { rs.gitlab.changeErr = nil })
	if err := room.decide(MergeClose, "head", "Not needed."); err != nil {
		t.Fatal(err)
	}
	room.wantTexts(fromPage + "closed without merging. Not needed.")
}

// An outcome the chat cannot take now stays until it can.
func TestMergeOutcomeWaitsForTheSandbox(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.opened()
	room.setRecovery(session.RecoveryRequired)
	room.executions.end(room.executionOf(Primary), 1)
	room.eventually("unavailable", func() bool { return room.storedParticipant(Primary).StateReason == reasonRecoveryRequired })
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "closed" })
	rs.read()
	room.wantMerges("1 open")
	room.wantTexts()
	room.setRecovery("")
	rs.read()
	room.wantMerges()
	room.wantTexts(fromPandbox + "closed without merging on GitLab.")
}

func TestRequestMergeRefusals(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.running("room")
	arguments := map[string]any{"url": mergeLink(12), "done": "a", "checked": "b", "attention": "c"}
	call := func(requestID, field string, value any) execution.PeerDecision {
		t.Helper()
		changed := maps.Clone(arguments)
		changed[field] = value
		return room.callQuestions(requestID, mergeRequestRequest, changed)
	}
	for requestID, tc := range map[string]struct {
		field string
		value any
		code  string
		text  string
	}{
		"empty": {"checked", " ", "invalid_request", "checked must not be empty."},
		"other": {"url", strings.Replace(mergeLink(12), "gitlab.example", "gitlab.com", 1), "other_gitlab", "another GitLab"},
		"issue": {"url", "https://gitlab.example/team/api/-/issues/12", "invalid_request", "url must be the link"},
	} {
		if got := call(requestID, tc.field, tc.value); got.OK || got.Code != tc.code || !strings.Contains(got.Message, tc.text) {
			t.Errorf("%s = %+v", requestID, got)
		}
	}
	room.wantMerges()
	if got := room.callMerge("m1", 12); !got.OK {
		t.Fatalf("request_merge = %+v", got)
	}
	if got := room.callMerge("m1-again", 12); got.Code != "already_watched" || !strings.Contains(got.Message, "#1") {
		t.Fatalf("the same merge request = %+v", got)
	}
	if got := room.callQuestions("c1", questionCloseRequest, map[string]any{"id": 1, "reason": "Moot."}); !got.OK {
		t.Fatalf("withdrawal = %+v", got)
	}
	room.wantMerges()
	if want := []string{MergeChecks, QuestionWithdrawn}; !slices.Equal(room.mergePhases(), want) {
		t.Fatalf("phases = %v", room.mergePhases())
	}
}

func TestEndedRoomWatchesNothing(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.opened()
	if _, err := room.service.Stop(context.Background(), "owner", room.pair.ID); err != nil {
		t.Fatal(err)
	}
	room.eventually("stopped", func() bool { return room.stored().Status == StatusStopped })
	room.wantMerges()
	if phases := room.mergePhases(); phases[len(phases)-1] != QuestionRoomClosed {
		t.Fatalf("phases = %v", phases)
	}
	if err := room.decide(MergeClose, "head", ""); !errors.Is(err, ErrQuestionClosed) || len(rs.gitlab.changes) != 0 {
		t.Fatalf("decision in an ended room = %v", err)
	}
}

// One pass asks once per owner, and for the scopes of the token only while a
// card cannot be decided.
func TestMergeRequestsAreReadTogether(t *testing.T) {
	rs := newMergeRooms(t)
	rs.gitlab.readOnly = true
	first, second := rs.running("first"), rs.running("second")
	for iid, room := range map[int]*harness{12: first, 13: first, 14: second} {
		rs.gitlab.set(iid, withPipeline("success"))
		if got := room.callMerge(fmt.Sprint(iid), iid); !got.OK {
			t.Fatalf("request_merge = %+v", got)
		}
	}
	rs.read()
	if !slices.Equal(rs.gitlab.reads, []string{"owner 3"}) || rs.gitlab.scopes != 1 || first.stored().MergeRequests[0].CanDecide {
		t.Fatalf("reads = %v, scopes read %d times", rs.gitlab.reads, rs.gitlab.scopes)
	}
	rs.gitlab.fault(func() { rs.gitlab.readOnly = false })
	rs.read()
	rs.read()
	if rs.gitlab.scopes != 2 || !first.stored().MergeRequests[0].CanDecide {
		t.Fatalf("the scopes were read %d times", rs.gitlab.scopes)
	}
}

// The call of the tool wakes the watch: the first read does not wait a minute.
func TestRequestMergeWakesTheWatch(t *testing.T) {
	rs := newMergeRooms(t)
	rs.service.SetMergeRequests(rs.gitlab, nil)
	room := rs.running("room")
	rs.gitlab.set(12, withPipeline("success"))
	room.callMerge("m1", 12)
	room.eventually("card", func() bool {
		requests := room.stored().MergeRequests
		return len(requests) == 1 && requests[0].Stage == MergeOpen
	})
}

// An older runtime refuses the whole list of tools for an unknown one.
func TestWhoGetsRequestMerge(t *testing.T) {
	executions := newFakeExecutions()
	s := NewService(nil, nil, executions, nil)
	defer s.cancel()
	s.SetQuestionStore(&questionBook{last: map[string]int64{}})
	start := func(api MergeRequests, failures int) processTools {
		s.mergeWatches = mergeWatches(api, nil)
		conv := Conversation{ID: "room", OwnerID: "owner", SessionID: "workspace", Status: StatusActive, Configuration: &Configuration{AskQuestions: true},
			Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: agents.Claude}}}}
		r := newRunner(s, conv)
		defer r.cancel()
		executions.capabilityErrs = failures
		r.nextGeneration(Primary, "key", false)
		return r.startTools(Primary)
	}
	if got := start(&fakeGitLab{}, 0); got != (processTools{ChatFiles: got.ChatFiles, Questions: true, Merges: true}) ||
		!strings.Contains(startInstructions(&Participant{Role: Primary}, nil, got), requestMergeTool) ||
		!strings.Contains(peerServerEnvironment(Primary, "key", false, got)[questionToolsVariable], requestMergeTool) {
		t.Fatalf("tools = %+v", got)
	}
	if got := start(nil, 0); got.Merges || !got.Questions || strings.Contains(peerServerEnvironment(Primary, "key", false, got)[questionToolsVariable], requestMergeTool) {
		t.Fatalf("without GitLab = %+v", got)
	}
	// Both questions about the capabilities fail: ask_user stays, the
	// unknown tool does not come.
	if got := start(&fakeGitLab{}, 3); got.Merges || !got.Questions {
		t.Fatalf("with a silent runtime = %+v", got)
	}
}

func TestPipelineReport(t *testing.T) {
	pipeline := gitlab.Pipeline{ID: 7, URL: "https://gitlab.example/p/7", Status: "manual", Duration: 20 * time.Second,
		Stages:             []gitlab.PipelineStage{{Name: "build", Status: "success"}, {Name: "test", Status: "success"}, {Name: "deploy", Status: "manual"}, {Name: "clean", Status: "skipped"}},
		OptionalFailedJobs: []string{"lint"}}
	const want = "pipeline #7 finished with manual jobs left after 1 min. Stages passed: build, test. Manual stages: deploy. Stages not run: clean. Failed optional jobs: lint. https://gitlab.example/p/7"
	if got := (MergeRequest{}).pipelineReport(pipeline); got != want {
		t.Fatalf("report = %q", got)
	}
}

// The web hides the calls that its cards stand for, and finds them by these
// words: projectFeed.ts, hideQuestionCalls. Change both together.
func TestTheFeedKnowsTheCallsOfItsCards(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.running("room")
	for index, tc := range []struct {
		kind      string
		arguments map[string]any
		want      string
	}{
		{questionAskRequest, questionArguments(nil), "Question #1 is open. "},
		{questionCloseRequest, map[string]any{"id": 1, "reason": "Moot"}, "Question #1 is closed."},
		{mergeRequestRequest, map[string]any{"url": mergeLink(7), "done": "a", "checked": "b", "attention": "c"}, "Merge request !7 is #2. "},
		{questionCloseRequest, map[string]any{"id": 2, "reason": "Moot"}, "Merge request #2 is not watched "},
	} {
		if got := room.callQuestions(fmt.Sprintf("call-%d", index), tc.kind, tc.arguments); !got.OK || !strings.HasPrefix(got.Message, tc.want) {
			t.Errorf("%s = %+v, want %q", tc.kind, got, tc.want)
		}
	}
}
