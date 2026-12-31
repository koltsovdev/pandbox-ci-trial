package conversation

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/gitlab"
)

func deferredMerge(t *testing.T) (mergeRooms, *harness) {
	t.Helper()
	rs := newMergeRooms(t)
	rs.answerCheck = func(context.Context, string, auth.DeferredAccess) (string, error) { return "", nil }
	rs.service.SetAnswerCheck(rs.answerCheck)
	return rs, rs.opened()
}

func (h *harness) decisionRequest(key, decision string) QuestionActionRequest {
	return QuestionActionRequest{AnswerRequest: AnswerRequest{OwnerID: "owner", ConversationID: h.pair.ID, Number: 1, IdempotencyKey: key}, Merge: &MergeChoice{Action: decision, SHA: "head", Text: "Check the tests."}, TargetBranch: "main"}
}

func (h *harness) waitDecision(state string) {
	h.t.Helper()
	h.eventually("decision "+state, func() bool {
		m := h.stored().mergeRequest(1)
		return m != nil && m.Action != nil && m.Action.State == state
	})
}
func (g *fakeGitLab) writes() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.changes)
}

func TestMergeActionUndoAndReplay(t *testing.T) {
	for _, choice := range []string{MergeKeepBranch, MergeDeleteBranch, MergeClose, MergeReturn} {
		t.Run(choice, func(t *testing.T) {
			rs, h := deferredMerge(t)
			early := h.decisionRequest("late", choice)
			h.action(undoKey(early), AnswerCancelled)
			h.action(early, AnswerCancelled)
			in := h.decisionRequest("A", choice)
			a := h.action(in, AnswerPending)
			if a.Kind != mergeCommand || a.Decision != choice || a.SHA != "head" || a.TargetBranch != "main" || h.stored().mergeRequest(1).Choice != nil {
				t.Fatal(a)
			}
			list := h.cards()
			if len(list.Merges) != 0 || len(list.Pending) != 1 || list.Pending[0].Merge == nil || !list.Pending[0].Action.CanUndo || len(h.stored().OpenQuestions()) != 0 {
				t.Fatal(list)
			}
			h.clock.Add(4 * time.Second)
			rs.read()
			var conflict *AnswerConflict
			if err := h.decide(choice, "head", "Legacy"); !errors.As(err, &conflict) || conflict.Action.ID != a.ID {
				t.Fatal(err)
			}
			duplicate := h.decisionRequest("other", choice)
			if _, err := h.service.ApplyQuestionAction(t.Context(), duplicate); !errors.As(err, &conflict) {
				t.Fatal(err)
			}
			changed := h.decisionRequest("A", choice)
			changed.Merge.Text = "Other"
			if _, err := h.service.ApplyQuestionAction(t.Context(), changed); !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatal(err)
			}
			if _, err := h.service.ApplyQuestionAction(t.Context(), undoKey(h.deferred("A", 1))); !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatal(err)
			}
			byID := QuestionActionRequest{AnswerRequest: AnswerRequest{ConversationID: h.pair.ID, OwnerID: "owner"}, ActionID: a.ID, Cancel: true}
			h.action(byID, AnswerCancelled)
			if list = h.cards(); len(list.Merges) != 1 || list.Merges[0].LastAction.Text != in.Merge.Text || len(list.Pending) != 0 {
				t.Fatal(list)
			}
			b := h.action(duplicate, AnswerPending)
			h.action(in, AnswerCancelled)
			h.action(undoKey(in), AnswerCancelled)
			if h.action(duplicate, AnswerPending) != b {
				t.Fatal("replay changed deadline")
			}
			h.clock.Add(answerDelay)
			rs.read()
			if choice != MergeReturn {
				h.waitDecision(DecisionChecking)
				rs.read()
			}
			h.deliveredCount(1)
			if got := h.action(duplicate, AnswerExecuted); got.ID != b.ID {
				t.Fatal(got)
			}
			if _, err := h.service.ApplyQuestionAction(t.Context(), undoKey(duplicate)); !errors.As(err, &conflict) || !conflict.Expired {
				t.Fatal(err)
			}
			writes := rs.gitlab.writes()
			if choice == MergeReturn {
				if len(writes) != 0 {
					t.Fatal(writes)
				}
			} else if len(writes) != 1 || choice == MergeDeleteBranch && !strings.Contains(writes[0], "delete=true") {
				t.Fatal(writes)
			}
			if texts := h.texts(); len(texts) != 1 || !strings.Contains(texts[0], in.Merge.Text) {
				t.Fatal(texts)
			}
		})
	}
}

func TestMergeActionReturnAfterPush(t *testing.T) {
	rs, h := deferredMerge(t)
	rs.gitlab.fault(func() { rs.gitlab.readOnly = true })
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.CanMerge = false })
	rs.read()
	in := h.decisionRequest("A", MergeReturn)
	in.TargetBranch = ""
	in.Merge.SHA = ""
	if _, err := h.service.ApplyQuestionAction(t.Context(), in); !errors.Is(err, ErrInvalidInput) {
		t.Fatal(err)
	}
	in.Merge.SHA = "head"
	h.action(in, AnswerPending)
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.SHA = "new-head"; m.TargetBranch = "next"; withPipeline("running")(m) })
	rs.read()
	h.action(in, AnswerPending)
	h.clock.Add(answerDelay)
	rs.read()
	h.deliveredCount(1)
	h.action(in, AnswerExecuted)
	rs.restart(nil)
	h.action(in, AnswerExecuted)
	texts := h.texts()
	if len(texts) != 1 || !strings.Contains(texts[0], "commit head") || !strings.Contains(texts[0], "newer commit new-head") || strings.Count(texts[0], in.Merge.Text) != 1 || len(rs.gitlab.writes()) != 0 {
		t.Fatal(texts)
	}
}

func TestMergeActionChangedOrExternal(t *testing.T) {
	for _, tc := range []string{"head", "branch", "external merge", "external close", "external changed draft", "external draft", "external pipeline", "permission", "revoked", "refused"} {
		t.Run(tc, func(t *testing.T) {
			rs, h := deferredMerge(t)
			in := h.decisionRequest("key", MergeKeepBranch)
			in.TargetBranch = ""
			if _, err := h.service.ApplyQuestionAction(t.Context(), in); !errors.Is(err, ErrInvalidInput) {
				t.Fatal(err)
			}
			in.TargetBranch = "main"
			h.action(in, AnswerPending)
			reason := "merge_request_changed"
			switch tc {
			case "head":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.SHA = "new" })
			case "branch":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.TargetBranch = "new" })
			case "external merge":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "merged" })
			case "external close":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "closed" })
			case "external changed draft":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.SHA, m.Draft = "new", true })
			case "external draft":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.Draft = true })
			case "external pipeline":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.Pipeline = &gitlab.Pipeline{ID: 33, Status: gitlab.StatusFailed} })
			case "permission":
				rs.gitlab.fault(func() { rs.gitlab.readOnly = true })
				reason = "gitlab_forbidden"
			case "revoked":
				h.onRunner(func(r *runner) {
					r.service.checkAnswer = func(context.Context, string, auth.DeferredAccess) (string, error) { return "device_revoked", nil }
				})
				reason = "device_revoked"
			case "refused":
				rs.gitlab.fault(func() { rs.gitlab.changeErr = gitlab.ErrInvalidRequest })
				reason = "merge_refused"
			}
			if !strings.HasPrefix(tc, "external") {
				h.clock.Add(answerDelay)
			}
			rs.read()
			if tc == "refused" {
				h.waitDecision(AnswerFailed)
			} else if len(rs.gitlab.writes()) != 0 {
				t.Fatal(rs.gitlab.writes())
			}
			a := h.action(in, AnswerFailed)
			if a.ReasonCode != reason || a.Reason == "" {
				t.Fatal(a)
			}
			if strings.HasPrefix(tc, "external") {
				h.deliveredCount(1)
				list := h.cards()
				if len(list.Closed) != 1 || len(list.Merges) != 0 {
					t.Fatal(list)
				}
				if last := list.Closed[0].LastAction; last == nil || last.ID != a.ID || last.Text != in.Merge.Text || last.ReasonCode != reason {
					t.Fatal(last)
				}
				if len(h.texts()) != 1 || strings.Contains(h.texts()[0], in.Merge.Text) {
					t.Fatal(h.texts())
				}
				if (tc == "external merge" || tc == "external close") && !strings.Contains(h.texts()[0], "on GitLab") {
					t.Fatal(h.texts())
				}
			} else {
				rs.read()
				if list := h.cards(); len(list.Merges) != 1 || list.Merges[0].LastAction.ReasonCode != reason {
					t.Fatal(list)
				}
			}
		})
	}
}

func TestMergeActionOldFailureOnExternalCompletion(t *testing.T) {
	for _, tc := range []struct {
		state   string
		restart bool
	}{{"merged", false}, {"closed", false}, {"merged", true}} {
		name := tc.state
		if tc.restart {
			name += " after restart"
		}
		t.Run(name, func(t *testing.T) {
			rs, h := deferredMerge(t)
			in := h.decisionRequest("key", MergeKeepBranch)
			h.action(in, AnswerPending)
			rs.gitlab.fault(func() { rs.gitlab.readOnly = true })
			h.clock.Add(answerDelay)
			rs.read()
			failed := h.action(in, AnswerFailed)
			if failed.ReasonCode != "gitlab_forbidden" {
				t.Fatal(failed)
			}
			rs.gitlab.fault(func() { rs.gitlab.readOnly = false })
			if tc.restart {
				rs.restart(nil)
			}
			rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = tc.state })
			rs.read()
			h.deliveredCount(1)
			if list := h.cards(); len(list.Closed) != 0 || len(list.Merges) != 0 {
				t.Fatal(list)
			}
			if replay := h.action(in, AnswerFailed); replay.ID != failed.ID || replay.Reason != failed.Reason {
				t.Fatal(replay)
			}
		})
	}
}

func TestMergeActionUncertainOutcome(t *testing.T) {
	rs, h := deferredMerge(t)
	in := h.decisionRequest("key", MergeClose)
	h.action(in, AnswerPending)
	rs.gitlab.fault(func() { rs.gitlab.changeErr = context.DeadlineExceeded })
	h.clock.Add(answerDelay)
	rs.read()
	h.waitDecision(DecisionChecking)
	rs.restart(nil)
	h.waitDecision(DecisionChecking)
	var conflict *AnswerConflict
	if err := h.decide(MergeKeepBranch, "head", ""); !errors.As(err, &conflict) || conflict.Action.State != DecisionChecking {
		t.Fatal(err)
	}
	h.clock.Add(59 * time.Second)
	rs.gitlab.fault(func() { rs.gitlab.during = func() { h.clock.Add(2 * time.Second) } })
	rs.read()
	h.action(in, DecisionChecking)
	rs.gitlab.fault(func() { rs.gitlab.readErr = errors.New("offline") })
	for range mergeReadLimit + 1 {
		rs.read()
	}
	h.action(in, DecisionChecking)
	rs.gitlab.fault(func() { rs.gitlab.readErr = nil })
	for _, status := range []string{"checking", "merging", "locked"} {
		rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.MergeStatus = status })
		rs.read()
		h.action(in, DecisionChecking)
	}
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.MergeStatus = "mergeable" })
	rs.read()
	a := h.action(in, AnswerFailed)
	if a.ReasonCode != "outcome_unconfirmed" || a.Reason != "GitLab did not confirm the decision. Check the merge request in GitLab before deciding again." || len(rs.gitlab.writes()) != 1 {
		t.Fatal(a, rs.gitlab.writes())
	}
	if list := h.cards(); len(list.Merges) != 1 || list.Merges[0].LastAction.ID != a.ID {
		t.Fatal(list)
	}
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "closed" })
	rs.read()
	h.deliveredCount(1)
	if list := h.cards(); len(list.Closed) != 0 || len(list.Merges) != 0 {
		t.Fatal(list)
	}
	if len(h.texts()) != 1 || !strings.Contains(h.texts()[0], "on GitLab") || len(rs.gitlab.writes()) != 1 {
		t.Fatal(h.texts())
	}
}

func TestMergeActionBlocksLegacyWhileWritingAndChecking(t *testing.T) {
	rs, h := deferredMerge(t)
	in := h.decisionRequest("key", MergeKeepBranch)
	h.action(in, AnswerPending)
	h.clock.Add(answerDelay)
	started, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	rs.gitlab.fault(func() {
		// The first request reads the current head. Hold only the mutation.
		rs.gitlab.during = func() {
			rs.gitlab.fault(func() {
				rs.gitlab.during = func() { close(started); <-release }
				rs.gitlab.changeErr = context.DeadlineExceeded
				rs.gitlab.applied = true
			})
		}
	})
	rs.read()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("missing GitLab call")
	}
	for _, state := range []string{DecisionExecuting, DecisionChecking} {
		h.waitDecision(state)
		h.action(in, state)
		list := h.cards()
		if len(list.Pending) != 1 || list.Pending[0].Action.State != state || list.Pending[0].Action.CanUndo || len(list.Merges) != 0 {
			t.Fatal(list)
		}
		for _, choice := range []string{MergeKeepBranch, MergeDeleteBranch, MergeClose, MergeReturn} {
			var conflict *AnswerConflict
			if err := h.decide(choice, "head", "legacy"); !errors.As(err, &conflict) || conflict.Action.State != state {
				t.Fatal(err)
			}
		}
		var expired *AnswerConflict
		if _, err := h.service.ApplyQuestionAction(t.Context(), undoKey(in)); !errors.As(err, &expired) || !expired.Expired {
			t.Fatal(err)
		}
		if state == DecisionExecuting {
			close(release)
		}
	}
	rs.read()
	h.deliveredCount(1)
	h.action(in, AnswerExecuted)
	if len(rs.gitlab.writes()) != 1 || len(h.texts()) != 1 {
		t.Fatal(rs.gitlab.writes(), h.texts())
	}
}

func TestMergeActionRecovery(t *testing.T) {
	for _, stage := range []string{AnswerPending, DecisionExecuting} {
		t.Run(stage, func(t *testing.T) {
			rs, h := deferredMerge(t)
			in := h.decisionRequest("key", MergeDeleteBranch)
			h.action(in, AnswerPending)
			h.clock.Add(answerDelay)
			if stage == DecisionExecuting {
				// Simulate losing the process after the durable write fence but
				// before the GitLab request could leave the machine.
				h.onRunner(func(r *runner) {
					m := r.conv.mergeRequest(1)
					a := *m.Action
					a.State, a.StartedAt = DecisionExecuting, r.now()
					m.Action, m.Choice = &a, in.Merge
					r.replaceMergeRequest(*m)
					if err := r.save(); err != nil {
						t.Error(err)
					}
				})
				h.clock.Add(30 * time.Second)
			}
			rs.restart(nil)
			wake := rs.service.mergeWatches[""].wake
			if stage == AnswerPending {
				wake = rs.service.mergeWatches[""].preflight
			}
			select {
			case <-wake:
			case <-time.After(3 * time.Second):
				t.Fatal("restart did not wake the watch")
			}
			rs.read()
			h.waitDecision(DecisionChecking)
			if stage == DecisionExecuting {
				h.clock.Add(30 * time.Second)
				rs.read()
				if a := h.action(in, AnswerFailed); a.ReasonCode != "outcome_unconfirmed" || len(rs.gitlab.writes()) != 0 {
					t.Fatal(a, rs.gitlab.writes())
				}
				next := h.decisionRequest("second", MergeClose)
				h.action(next, AnswerPending)
				h.clock.Add(answerDelay)
				rs.read()
				h.waitDecision(DecisionChecking)
				in = next
			}
			rs.read()
			h.deliveredCount(1)
			h.action(in, AnswerExecuted)
			if len(rs.gitlab.writes()) != 1 || len(h.texts()) != 1 {
				t.Fatal(rs.gitlab.writes(), h.texts())
			}
		})
	}
}

func TestMergeActionOverdueRestart(t *testing.T) {
	for _, choice := range []string{MergeKeepBranch, MergeDeleteBranch, MergeClose, MergeReturn} {
		t.Run(choice, func(t *testing.T) {
			rs, h := deferredMerge(t)
			in := h.decisionRequest("key", choice)
			h.action(in, AnswerPending)
			rs.restart(func() { h.clock.Add(time.Hour) })
			if choice == MergeReturn {
				rs.read()
				h.deliveredCount(1)
				h.action(in, AnswerExecuted)
				if len(h.texts()) != 1 {
					t.Fatal(h.texts())
				}
			} else {
				h.waitDecision(AnswerFailed)
				rs.read()
				if a := h.action(in, AnswerFailed); a.ReasonCode != "decision_expired" || a.Reason == "" {
					t.Fatal(a)
				}
				if l := h.cards(); len(l.Pending) != 0 || len(l.Merges) != 1 || l.Merges[0].LastAction.ReasonCode != "decision_expired" {
					t.Fatal(l)
				}
				if len(h.texts()) != 0 {
					t.Fatal(h.texts())
				}
			}
			if len(rs.gitlab.writes()) != 0 {
				t.Fatal(rs.gitlab.writes())
			}
		})
	}
}

func TestMergeActionExpiredAtDispatch(t *testing.T) {
	for _, late := range []time.Duration{-time.Millisecond, 0, time.Millisecond} {
		rs, h := deferredMerge(t)
		in := h.decisionRequest("key", MergeClose)
		h.action(in, AnswerPending)
		h.clock.Add(answerDelay)
		h.onRunner(func(r *runner) {
			r.service.checkAnswer = func(context.Context, string, auth.DeferredAccess) (string, error) {
				h.clock.Add(decisionMaxDelay + late)
				return "", nil
			}
		})
		rs.read()
		if late < 0 {
			a := h.action(in, AnswerPending)
			if a.ReadRetry == nil || !a.ReadRetry.At.Equal(a.Deadline.Add(decisionMaxDelay)) || len(rs.gitlab.writes()) != 0 {
				t.Fatal(a, rs.gitlab.writes())
			}
		} else if a := h.action(in, AnswerFailed); a.ReasonCode != "decision_expired" || len(rs.gitlab.writes()) != 0 {
			t.Fatal(a, rs.gitlab.writes())
		}
	}
}

func TestMergeActionReturnLostAccessWhilePending(t *testing.T) {
	t.Run("GitHub lost", func(t *testing.T) {
		rs, gh := bothMergeHosts(t)
		h := rs.running("room")
		h.askPullRequest(12, 1)
		rs.read()
		in := h.decisionRequest("key", MergeReturn)
		pending := h.action(in, AnswerPending)
		gh.fault(func() { gh.readErr = github.ErrAuthorizationRejected })
		rs.read()
		h.wantTexts()
		rs.read()
		h.deliveredCount(1)
		list := h.cards()
		if len(list.Closed) != 1 || len(list.Merges) != 0 || len(list.Pending) != 0 {
			t.Fatal(list)
		}
		a := list.Closed[0].LastAction
		if a == nil || a.ID != pending.ID || a.Text != in.Merge.Text || a.ReasonCode != "gitlab_forbidden" || a.Reason != "GitHub did not allow this decision." {
			t.Fatal(a)
		}
	})
	for _, tc := range []string{"lost", "restored"} {
		t.Run(tc, func(t *testing.T) {
			rs, h := deferredMerge(t)
			in := h.decisionRequest("key", MergeReturn)
			pending := h.action(in, AnswerPending)
			rs.gitlab.fault(func() { rs.gitlab.readErr = gitlab.ErrAuthorizationRejected })
			rs.read()
			h.wantTexts()
			if tc == "restored" {
				rs.gitlab.fault(func() { rs.gitlab.readErr = nil })
			}
			rs.read()
			list := h.cards()
			if tc == "restored" {
				if m := h.stored().mergeRequest(1); m == nil || m.UnseenFailure || len(list.Merges) != 1 {
					t.Fatal(m, list)
				}
				if a := list.Merges[0].LastAction; a == nil || a.ID != pending.ID || a.Text != in.Merge.Text || a.ReasonCode != "gitlab_forbidden" {
					t.Fatal(a)
				}
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "closed" })
				rs.read()
				h.deliveredCount(1)
				h.wantTexts(fromPandbox + "closed without merging on GitLab.")
				if list := h.cards(); len(list.Closed) != 0 {
					t.Fatal(list)
				}
				return
			}
			h.deliveredCount(1)
			h.wantTexts(fromPandbox + "GitLab is not connected to Pandbox or rejects its token. Pandbox stopped watching it.")
			if len(list.Closed) != 1 || len(list.Merges) != 0 || len(list.Pending) != 0 {
				t.Fatal(list)
			}
			if a := list.Closed[0].LastAction; a == nil || a.ID != pending.ID || a.Text != in.Merge.Text || a.ReasonCode != "gitlab_forbidden" {
				t.Fatal(a)
			}
		})
	}
}

func TestMergeActionLostAccessWhileChecking(t *testing.T) {
	rs, h := deferredMerge(t)
	in := h.decisionRequest("key", MergeKeepBranch)
	h.action(in, AnswerPending)
	rs.gitlab.fault(func() { rs.gitlab.changeErr = context.DeadlineExceeded })
	h.clock.Add(answerDelay)
	rs.read()
	h.waitDecision(DecisionChecking)
	rs.gitlab.fault(func() { rs.gitlab.readErr = gitlab.ErrAuthorizationRejected })
	h.clock.Add(59 * time.Second)
	rs.read()
	h.action(in, DecisionChecking)
	h.clock.Add(time.Second)
	rs.gitlab.fault(func() { rs.gitlab.readErr = errors.New("temporary") })
	rs.read()
	h.action(in, DecisionChecking)
	rs.gitlab.fault(func() { rs.gitlab.readErr = gitlab.ErrAuthorizationRejected })
	rs.read()
	h.deliveredCount(1)
	a := h.action(in, AnswerFailed)
	if a.ReasonCode != "outcome_unconfirmed" || strings.Contains(a.Reason, "still open") || !strings.Contains(a.Reason, "unknown") {
		t.Fatal(a)
	}
	h.wantMerges()
	if list := h.cards(); len(list.Pending) != 0 || len(list.Closed) != 1 || list.Closed[0].LastAction.Reason != a.Reason {
		t.Fatal(list)
	}
	rs.read()
	if len(rs.gitlab.writes()) != 1 || len(h.texts()) != 1 || !strings.Contains(h.texts()[0], "lost access") {
		t.Fatal(rs.gitlab.writes(), h.texts())
	}
}

func TestMergeActionAfterUnconfirmedImmediateDecision(t *testing.T) {
	for _, choice := range []string{MergeKeepBranch, MergeReturn} {
		t.Run(choice, func(t *testing.T) {
			rs, h := deferredMerge(t)
			rs.gitlab.fault(func() { rs.gitlab.changeErr = context.DeadlineExceeded })
			if err := h.decide(MergeKeepBranch, "head", "First."); !errors.Is(err, ErrUnconfirmed) {
				t.Fatal(err)
			}
			rs.gitlab.fault(func() { rs.gitlab.changeErr = nil })
			in := h.decisionRequest("next", choice)
			h.action(in, AnswerPending)
			h.clock.Add(answerDelay)
			rs.read()
			if choice == MergeKeepBranch {
				h.waitDecision(DecisionChecking)
				rs.read()
			}
			h.deliveredCount(1)
			h.action(in, AnswerExecuted)
			writes := rs.gitlab.writes()
			if choice == MergeKeepBranch && len(writes) != 2 || choice == MergeReturn && len(writes) != 1 {
				t.Fatal(writes)
			}
			if texts := h.texts(); len(texts) != 1 || !strings.Contains(texts[0], in.Merge.Text) || strings.Contains(texts[0], "First.") {
				t.Fatal(texts)
			}
		})
	}
}

func TestMergeActionWhileImmediateDecisionIsRunning(t *testing.T) {
	rs, h := deferredMerge(t)
	var refused error
	rs.gitlab.fault(func() {
		rs.gitlab.during = func() {
			_, refused = h.service.ApplyQuestionAction(t.Context(), h.decisionRequest("next", MergeClose))
		}
	})
	if err := h.decide(MergeKeepBranch, "head", ""); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(refused, ErrMergeDeciding) || len(rs.gitlab.writes()) != 1 {
		t.Fatal(refused, rs.gitlab.writes())
	}
}

func TestImmediateDecisionStartsDuringMergeActionAdmission(t *testing.T) {
	rs, h := deferredMerge(t)
	legacy := MergeDecision{OwnerID: "owner", ConversationID: h.pair.ID, Number: 1,
		MergeChoice: MergeChoice{Action: MergeClose, SHA: "head"}}
	// The legacy caller registers after validation, before the runner has
	// saved the pending action. Its runner call is necessarily next.
	var end func()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.beforeOperationInsert = func(OperationCommand) {
			var err error
			end, err = h.service.mergeDecisions.begin(legacy)
			if err != nil {
				t.Error(err)
			}
		}
	})
	a := h.action(h.decisionRequest("next", MergeKeepBranch), AnswerPending)
	if end == nil {
		t.Fatal("legacy decision did not start")
	}
	defer end()
	var conflict *AnswerConflict
	err := h.service.applyMergeDecision(t.Context(), h.runner(), legacy)
	if !errors.As(err, &conflict) || conflict.Action.ID != a.ID || len(rs.gitlab.writes()) != 0 {
		t.Fatal(err, rs.gitlab.writes())
	}
}

func TestLateImmediateMergeKeepsOriginalComment(t *testing.T) {
	rs, h := deferredMerge(t)
	rs.gitlab.fault(func() {
		rs.gitlab.changeErr, rs.gitlab.applied, rs.gitlab.readErr = context.DeadlineExceeded, true, context.DeadlineExceeded
	})
	if err := h.decide(MergeKeepBranch, "head", "First."); !errors.Is(err, ErrUnconfirmed) {
		t.Fatal(err)
	}
	in := h.decisionRequest("next", MergeReturn)
	h.action(in, AnswerPending)
	rs.gitlab.fault(func() { rs.gitlab.readErr = nil })
	rs.read()
	h.deliveredCount(1)
	h.wantTexts(fromPage + "merged into main, source branch kept. First.\nThe result of the pipeline of main arrives later. Do not poll.")
	if a := h.action(in, AnswerFailed); a.ReasonCode != "merge_request_changed" || len(rs.gitlab.writes()) != 1 {
		t.Fatal(a, rs.gitlab.writes())
	}
}

func TestMergeActionRoomClosed(t *testing.T) {
	for _, state := range []string{AnswerPending, DecisionExecuting, DecisionChecking} {
		t.Run(state, func(t *testing.T) {
			_, h := deferredMerge(t)
			in := h.decisionRequest("key", MergeKeepBranch)
			a := h.action(in, AnswerPending)
			if state != AnswerPending {
				h.onRunner(func(r *runner) {
					m := r.conv.mergeRequest(1)
					a.State, a.StartedAt = state, r.now()
					m.Action, m.Choice = &a, in.Merge
					r.replaceMergeRequest(*m)
					if err := r.save(); err != nil {
						t.Error(err)
					}
				})
				if got := h.callQuestions("withdraw", questionCloseRequest, map[string]any{"id": 1, "reason": "Moot."}); got.Code != "decision_in_progress" {
					t.Fatal(got)
				}
			}
			if _, err := h.service.Stop(t.Context(), "owner", h.pair.ID); err != nil {
				t.Fatal(err)
			}
			h.eventually("stopped", func() bool { return h.stored().Status.Terminal() })
			code, reason := "outcome_unconfirmed", "The conversation ended before Pandbox could confirm the outcome. Check the merge request in GitLab."
			if state == AnswerPending {
				code, reason = "room_closed", "The conversation ended before the decision was sent."
			}
			list := h.cards()
			if len(list.Closed) != 1 || list.Closed[0].CloseReason != reason {
				t.Fatal(list)
			}
			last := list.Closed[0].LastAction
			if last == nil || last.ReasonCode != code || last.Reason != reason || last.Text != in.Merge.Text {
				t.Fatal(last)
			}
			if replay := h.action(in, AnswerFailed); replay.ReasonCode != code || replay.Reason != reason {
				t.Fatal(replay)
			}
		})
	}
}

func TestMergeActionFailureReasons(t *testing.T) {
	for code := range answerFailureReasons {
		if text := mergeFailureReasons[code]; text == "" || strings.Contains(strings.ToLower(text), "answer") {
			t.Errorf("merge failure %s: %q", code, text)
		}
	}
}

func TestWithdrawAfterFailedMergeReturn(t *testing.T) {
	for _, state := range []string{QuestionWithdrawn, QuestionRoomClosed} {
		t.Run(state, func(t *testing.T) {
			rs, h := deferredMerge(t)
			in := h.decisionRequest("key", MergeReturn)
			h.action(in, AnswerPending)
			h.onRunner(func(r *runner) {
				r.service.checkAnswer = func(context.Context, string, auth.DeferredAccess) (string, error) { return "device_revoked", nil }
			})
			h.clock.Add(answerDelay)
			rs.read()
			h.action(in, AnswerFailed)
			if state == QuestionRoomClosed {
				if _, err := h.service.Stop(t.Context(), "owner", h.pair.ID); err != nil {
					t.Fatal(err)
				}
				h.eventually("stopped", func() bool { return h.stored().Status.Terminal() })
			} else if got := h.callQuestions("withdraw", questionCloseRequest, map[string]any{"id": 1, "reason": "Moot."}); !got.OK {
				t.Fatal(got)
			}
			list := h.cards()
			if len(list.Closed) != 1 || list.Closed[0].State != state || len(list.Merges) != 0 {
				t.Fatal(list)
			}
			last := list.Closed[0].LastAction
			if last == nil || last.ReasonCode != "device_revoked" || last.Reason != mergeFailureReasons["device_revoked"] || last.Text != in.Merge.Text || len(h.texts()) != 0 {
				t.Fatal(last, h.texts())
			}
		})
	}
}

func TestMergeActionFailedReturnAdmissionRetry(t *testing.T) {
	for _, tc := range []string{"retry", "restart", "read failure", "locked", "reopened", "new decision"} {
		t.Run(tc, func(t *testing.T) {
			rs, h := deferredMerge(t)
			in := h.decisionRequest("key", MergeReturn)
			h.action(in, AnswerPending)
			h.fault(func(repo *memoryRepository, _ *fakeExecutions) { repo.failPayloads = 1 })
			rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "closed" })
			rs.read()
			failed := h.action(in, AnswerFailed)
			if m := h.stored().mergeRequest(1); m == nil || !m.UnseenFailure || len(h.cards().Closed) != 0 || len(h.texts()) != 0 {
				t.Fatal(m, h.cards(), h.texts())
			}
			switch tc {
			case "restart":
				rs.restart(nil)
			case "read failure":
				rs.gitlab.fault(func() { rs.gitlab.readErr = errors.New("offline") })
				rs.read()
				rs.gitlab.fault(func() { rs.gitlab.readErr = nil })
			case "locked":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "locked" })
				rs.read()
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "closed" })
			case "reopened":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "opened" })
				rs.read()
				if m := h.stored().mergeRequest(1); m == nil || m.UnseenFailure {
					t.Fatal(m)
				}
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "closed" })
			case "new decision":
				next := h.decisionRequest("next", MergeReturn)
				h.action(next, AnswerPending)
				if m := h.stored().mergeRequest(1); m == nil || m.UnseenFailure {
					t.Fatal(m)
				}
				return
			}
			rs.read()
			rs.read()
			h.deliveredCount(1)
			list := h.cards()
			if len(h.texts()) != 1 || len(list.Merges) != 0 {
				t.Fatal(list, h.texts())
			}
			if tc == "reopened" {
				if len(list.Closed) != 0 {
					t.Fatal(list)
				}
				return
			}
			if len(list.Closed) != 1 {
				t.Fatal(list)
			}
			if a := list.Closed[0].LastAction; a == nil || a.ID != failed.ID || a.Text != in.Merge.Text || a.ReasonCode != "merge_request_changed" {
				t.Fatal(a)
			}
		})
	}
}

func TestMergeActionFailureDuringChecks(t *testing.T) {
	for _, tc := range []string{"failed", "passed", "changed at dispatch"} {
		t.Run(tc, func(t *testing.T) {
			rs, h := deferredMerge(t)
			in := h.decisionRequest("key", MergeKeepBranch)
			h.action(in, AnswerPending)
			if tc == "changed at dispatch" {
				rs.gitlab.fault(func() { rs.gitlab.changeErr = gitlab.ErrChanged })
				h.clock.Add(answerDelay)
				rs.read()
				h.waitDecision(AnswerFailed)
			}
			rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.SHA = "new"; withPipeline("running")(m) })
			rs.read()
			a := h.action(in, AnswerFailed)
			if m := h.stored().mergeRequest(1); m == nil || !m.UnseenFailure || m.Stage != MergeChecks || a.ReasonCode != "merge_request_changed" {
				t.Fatal(m, a)
			}
			if list := h.cards(); len(list.Closed)+len(list.Merges)+len(list.Pending) != 0 {
				t.Fatal(list)
			}
			if tc == "passed" {
				rs.gitlab.set(12, withPipeline("success"))
				rs.read()
				if list := h.cards(); len(list.Merges) != 1 || list.Merges[0].LastAction == nil || list.Merges[0].LastAction.ID != a.ID || list.Merges[0].LastAction.Text != in.Merge.Text {
					t.Fatal(list)
				}
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "closed" })
			} else {
				rs.gitlab.set(12, withPipeline("failed"))
			}
			rs.read()
			h.deliveredCount(1)
			list := h.cards()
			if tc == "passed" {
				if len(list.Closed) != 0 {
					t.Fatal(list)
				}
				return
			}
			if len(list.Closed) != 1 {
				t.Fatal(list)
			}
			if last := list.Closed[0].LastAction; last == nil || last.ID != a.ID || last.Text != in.Merge.Text || last.ReasonCode != "merge_request_changed" {
				t.Fatal(last)
			}
		})
	}
}

func TestLongMergeComment(t *testing.T) {
	_, h := deferredMerge(t)
	text := strings.Repeat("🌍", 20_000)
	in := h.decisionRequest("long", MergeReturn)
	in.Merge.Text = text + "!"
	if _, err := h.service.ApplyQuestionAction(t.Context(), in); !errors.Is(err, ErrAnswerTooLong) {
		t.Fatalf("over limit: %v", err)
	}
	in.Merge.Text = " " + text + "\n"
	if a := h.action(in, AnswerPending); a.Text != text {
		t.Fatal("pending comment changed")
	}
	h.action(undoKey(in), AnswerCancelled)
	if err := h.decide(MergeReturn, "head", in.Merge.Text); err != nil {
		t.Fatal(err)
	}
	if messages := h.texts(); len(messages) != 1 || !strings.Contains(messages[0], text) {
		t.Fatal("missing return comment")
	}
}
