package conversation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/mergerequest"
)

// Reuse the watch fixture with an independent set of requests, reads and writes.
type fakePullRequests struct {
	*fakeGitLab
	unreadable int
	denied     int
}

func (g *fakePullRequests) ParseMergeRequestURL(link string) (mergerequest.MergeRequestRef, error) {
	return (&github.Client{}).ParseMergeRequestURL(link)
}

func (g *fakePullRequests) ReadMergeRequests(ctx context.Context, owner string, queries []mergerequest.MergeRequestQuery) ([]mergerequest.MergeRequestAnswer, error) {
	answers, err := g.fakeGitLab.ReadMergeRequests(ctx, owner, queries)
	for i := range answers {
		switch queries[i].IID {
		case g.denied:
			answers[i] = mergerequest.MergeRequestAnswer{Err: fmt.Errorf("checks: %w", github.ErrAuthorizationRejected)}
		case g.unreadable:
			answers[i] = mergerequest.MergeRequestAnswer{Err: errors.New("incomplete checks")}
		}
	}
	return answers, err
}

func (g *fakePullRequests) ReadPipelineJobs(_ context.Context, owner string, ref mergerequest.MergeRequestRef, sha string, id int64) ([]mergerequest.PipelineJob, bool, error) {
	if owner != "owner" || ref.Project != "team/api" || ref.IID != 12 || sha != "head" || id != 324 {
		return nil, false, errors.New("wrong check query")
	}
	return []mergerequest.PipelineJob{{Name: "unit"}}, false, nil
}

func bothMergeHosts(t *testing.T) (mergeRooms, *fakePullRequests) {
	t.Helper()
	rs := newMergeRooms(t)
	gh := &fakePullRequests{fakeGitLab: &fakeGitLab{requests: map[mergerequest.MergeRequestRef]mergerequest.MergeRequest{}, pipelines: map[string]mergerequest.Pipeline{}}}
	rs.pullRequests = gh
	rs.service.mergeWatches = mergeWatches(rs.gitlab, gh)
	rs.answerCheck = func(context.Context, string, auth.DeferredAccess) (string, error) { return "", nil }
	rs.service.SetAnswerCheck(rs.answerCheck)
	for _, iid := range []int{12, 13} {
		gh.set(iid, func(m *mergerequest.MergeRequest) {
			m.URL = fmt.Sprintf("https://github.com/team/api/pull/%d", iid)
			m.MergeMethod = "squash"
			withPipeline("success")(m)
		})
	}
	return rs, gh
}

func (h *harness) askPullRequest(iid, number int) {
	h.t.Helper()
	got := h.callQuestions(fmt.Sprintf("pr-%d", iid), mergeRequestRequest, map[string]any{
		"url": fmt.Sprintf("https://github.com/team/api/pull/%d", iid), "done": "A", "checked": "B", "attention": "C",
	})
	if !got.OK || !strings.HasPrefix(got.Message, fmt.Sprintf("Question #%d is open. Pandbox watches PR team/api#%d", number, iid)) {
		h.t.Fatal(got)
	}
}

func TestMergeHostsRunIndependently(t *testing.T) {
	rs, gh := bothMergeHosts(t)
	reading, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	gh.during = func() { close(reading); <-release }
	rs.service.SetMergeRequests(rs.gitlab, gh)
	h := rs.running("room")
	h.askPullRequest(12, 1)
	select {
	case <-reading:
	case <-time.After(5 * time.Second):
		t.Fatal("no GitHub read")
	}
	rs.gitlab.set(12, withPipeline("success"))
	if got := h.callMerge("mr", 12); !got.OK {
		t.Fatal(got)
	}
	h.eventually("GitLab card while GitHub is busy", func() bool {
		m := h.stored().mergeRequest(2)
		return m != nil && m.Stage == MergeOpen && m.Host == ""
	})
}

func TestMergeHostsRecoverAndLoseAccessSeparately(t *testing.T) {
	rs, gh := bothMergeHosts(t)
	h := rs.opened()
	h.askPullRequest(12, 2)
	h.askPullRequest(13, 3)
	gh.unreadable = 12
	rs.read()
	h.wantMerges("1 open", "2 checks", "3 open")
	rs.restart(nil)
	gh.unreadable = 0
	gh.set(13, func(m *mergerequest.MergeRequest) { m.MergeMethod = "merge" })
	rs.read()
	h.wantMerges("1 open", "2 open", "3 open")
	if method := h.stored().mergeRequest(3).MergeMethod; method != "" {
		t.Fatalf("ordinary merge exposed %q", method)
	}
	card := h.stored().mergeRequest(2)
	if card.Host != "github" || card.MergeMethod != "squash" || !card.CanDecide {
		t.Fatal(card)
	}
	jobs, more, err := rs.service.MergeRequestPipeline(t.Context(), "owner", h.pair.ID, 2)
	if err != nil || more || len(jobs) != 1 || jobs[0].Name != "unit" {
		t.Fatal(jobs, more, err)
	}
	gh.readErr = credentials.ErrNotFound
	rs.read()
	h.wantMerges("1 open")
	if got := h.texts(); len(got) != 2 || !strings.Contains(got[0], "#2 PR team/api#12 → GitHub") {
		t.Fatal(got)
	}
	if err := h.decide(MergeClose, "head", ""); err != nil || len(rs.gitlab.writes()) != 1 || len(gh.writes()) != 0 {
		t.Fatal(err, rs.gitlab.writes(), gh.writes())
	}
}

func TestGitHubMergeUndoAndLostResponse(t *testing.T) {
	rs, gh := bothMergeHosts(t)
	h := rs.running("room")
	h.askPullRequest(12, 1)
	rs.read()
	in := h.decisionRequest("first", MergeDeleteBranch)
	h.action(in, AnswerPending)
	h.action(undoKey(in), AnswerCancelled)
	h.clock.Add(answerDelay)
	rs.read()
	if len(gh.writes()) != 0 {
		t.Fatal(gh.writes())
	}
	in.IdempotencyKey = "second"
	h.action(in, AnswerPending)
	// A maintainer may still be allowed to merge a blocked pull request.
	gh.set(12, func(m *mergerequest.MergeRequest) { m.MergeStatus = "blocked" })
	gh.changeErr, gh.applied = context.DeadlineExceeded, true
	h.clock.Add(answerDelay)
	rs.read()
	h.waitDecision(DecisionChecking)
	rs.restart(nil)
	rs.read()
	h.action(in, AnswerExecuted)
	if m := h.stored().mergeRequest(1); m == nil || m.MergeSHA != "merge-of-head" || len(gh.writes()) != 1 || len(rs.gitlab.writes()) != 0 {
		t.Fatal(m, gh.writes(), rs.gitlab.writes())
	}
	// Distinct failed runs without timestamps must each be reported once.
	gh.pipelines["head"] = mergerequest.Pipeline{Status: "success"}
	for _, id := range []int64{50, 51} {
		gh.pipelines["merge-of-head"] = mergerequest.Pipeline{ID: id, Status: "failed"}
		rs.read()
		rs.read()
	}
	gh.pipelines["merge-of-head"] = mergerequest.Pipeline{ID: 52, Status: "success"}
	rs.read()
	h.wantMerges()
	if got := h.texts(); len(got) != 4 || !strings.Contains(got[3], "#1 PR team/api#12 → after the merge, checks passed") {
		t.Fatal(got)
	}
}

func TestGitHubMergePreflightAndChecking(t *testing.T) {
	rs, gh := bothMergeHosts(t)
	h := rs.running("room")
	h.askPullRequest(12, 1)
	rs.read()
	in := h.decisionRequest("first", MergeClose)
	h.action(in, AnswerPending)
	h.clock.Add(answerDelay)
	gh.unreadable = 12
	rs.read()
	if a := h.action(in, AnswerPending); a.ReadRetry == nil || len(gh.writes()) != 0 {
		t.Fatal(a, gh.writes())
	}
	h.action(undoKey(in), AnswerCancelled)
	gh.unreadable = 0
	gh.changeErr = context.DeadlineExceeded
	in.IdempotencyKey = "second"
	h.action(in, AnswerPending)
	h.clock.Add(answerDelay)
	rs.read()
	h.waitDecision(DecisionChecking)
	h.clock.Add(decisionGrace)
	gh.set(12, func(m *mergerequest.MergeRequest) { m.MergeStatus = "checking" })
	rs.read()
	h.action(in, DecisionChecking)
	gh.set(12, func(m *mergerequest.MergeRequest) { m.MergeStatus = "blocked" })
	rs.read()
	if a := h.action(in, AnswerFailed); a.ReasonCode != "outcome_unconfirmed" || !strings.Contains(a.Reason, "pull request in GitHub") || len(gh.writes()) != 1 {
		t.Fatal(a, gh.writes())
	}
	gh.changeErr = fmt.Errorf("GitHub: %w", mergerequest.ErrAuthorizationRejected)
	err := h.decide(MergeClose, "head", "")
	if !errors.Is(err, ErrMergeForbidden) || MergeErrorText(err, "GitLab") != "GitHub" {
		t.Fatal(err)
	}
}

func TestGitHubMergeReadDeniedOnlyForOneRequest(t *testing.T) {
	for _, state := range []string{"open", AnswerPending, DecisionChecking} {
		t.Run(state, func(t *testing.T) {
			rs, gh := bothMergeHosts(t)
			h := rs.running("room")
			h.askPullRequest(12, 1)
			h.askPullRequest(13, 2)
			rs.read()
			in := h.decisionRequest("first", MergeClose)
			if state != "open" {
				h.action(in, AnswerPending)
				h.clock.Add(answerDelay)
			}
			if state == DecisionChecking {
				gh.changeErr = context.DeadlineExceeded
				rs.read()
				h.waitDecision(DecisionChecking)
			}
			gh.denied = 12
			rs.read()
			if state == DecisionChecking {
				h.action(in, DecisionChecking)
				h.clock.Add(decisionGrace)
				rs.read()
				if a := h.action(in, AnswerFailed); a.ReasonCode != "outcome_unconfirmed" || len(gh.writes()) != 1 {
					t.Fatal(a, gh.writes())
				}
			} else {
				if state == AnswerPending {
					if a := h.action(in, AnswerFailed); a.ReasonCode != "gitlab_forbidden" || len(gh.writes()) != 0 {
						t.Fatal(a, gh.writes())
					}
				}
				if got := h.texts(); len(got) != 1 || !strings.Contains(got[0], "GitHub token cannot read this pull request or its checks") {
					t.Fatal(got)
				}
			}
			h.wantMerges("2 open")
		})
	}
}

func TestMergeActionRefusalUsesLastRead(t *testing.T) {
	const generic = "GitHub refused the decision. Check the pull request before trying again."
	for _, tc := range []struct {
		host, status, action, want string
	}{
		{githubHost, "dirty", MergeKeepBranch, "GitHub did not merge it: it has conflicts with the target branch."},
		{githubHost, "behind", MergeDeleteBranch, "GitHub did not merge it: the branch is out of date with the target branch."},
		{githubHost, "blocked", MergeKeepBranch, "GitHub did not merge it: the rules of the repository block it, for example a missing review or check."},
		{githubHost, "checking", MergeKeepBranch, generic},
		{githubHost, "dirty", MergeClose, generic},
		{"", "conflict", MergeKeepBranch, "GitLab did not merge it: conflict."},
		{"", "not_approved", MergeKeepBranch, "GitLab did not merge it: not approved."},
		{"", "mergeable", MergeKeepBranch, "GitLab refused the decision. Check the merge request before trying again."},
	} {
		t.Run(tc.status+"-"+tc.action, func(t *testing.T) {
			rs, gh := bothMergeHosts(t)
			var h *harness
			host := rs.gitlab
			if tc.host == githubHost {
				host = gh.fakeGitLab
				h = rs.running("room")
				h.askPullRequest(12, 1)
				rs.read()
			} else {
				h = rs.opened()
			}
			in := h.decisionRequest("decision", tc.action)
			h.action(in, AnswerPending)
			host.set(12, func(m *mergerequest.MergeRequest) { m.MergeStatus = tc.status })
			host.changeErr = mergerequest.ErrInvalidRequest
			h.clock.Add(answerDelay)
			rs.read()
			if tc.status == "checking" {
				if h.action(in, AnswerPending).ReadRetry == nil || len(host.writes()) != 0 {
					t.Fatal("wrote before the host finished checking")
				}
				host.set(12, func(m *mergerequest.MergeRequest) { m.MergeStatus = "clean" })
				h.clock.Add(time.Second)
				rs.read()
			}
			h.waitDecision(AnswerFailed)
			a := h.action(in, AnswerFailed)
			if a.ReasonCode != "merge_refused" || a.Reason != tc.want || len(host.writes()) != 1 {
				t.Fatal(a, host.writes())
			}
		})
	}
}
