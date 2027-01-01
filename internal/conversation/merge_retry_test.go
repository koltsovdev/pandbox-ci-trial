package conversation

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/mergerequest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestDeferredRetryBackoff(t *testing.T) {
	rs, h := deferredMerge(t)
	in := h.decisionRequest("retry", MergeKeepBranch)
	a := h.action(in, AnswerPending)
	h.clock.Add(answerDelay)
	rs.gitlab.fault(func() { rs.gitlab.readErr = context.DeadlineExceeded })
	first := h.stored()
	for i, seconds := range []int{1, 2, 4, 8, 15, 30, 30} {
		rs.read()
		after := h.stored()
		if questionCardsChanged(first, after) != (i == 0) {
			t.Fatal("unexpected card notification", i)
		}
		first = after
		p := h.cards().Pending[0].Action
		if p.WaitingSince != QuestionTime(a.Deadline) || p.UndoUntil != p.WaitingSince || !p.CanUndo || p.ReadRetry != nil {
			t.Fatal(p)
		}
		if i == 2 {
			rs.restart(nil)
		}
		h.clock.Add(time.Duration(seconds)*time.Second - time.Millisecond)
		rs.read()
		if len(rs.gitlab.reads) != i+2 {
			t.Fatal(rs.gitlab.reads)
		}
		h.clock.Add(time.Millisecond)
	}
	rs.gitlab.fault(func() { rs.gitlab.readErr = nil })
	rs.read()
	h.waitDecision(DecisionChecking)
	if !questionCardsChanged(first, h.stored()) || h.cards().Pending[0].Action.WaitingSince != "" {
		t.Fatal("missing end of wait")
	}
	rs.read()
	h.action(in, AnswerExecuted)
	if len(rs.gitlab.writes()) != 1 {
		t.Fatal(rs.gitlab.writes())
	}
}

func TestDeferredRetryRevalidates(t *testing.T) {
	for _, why := range []string{"permission", "head", "branch", "pipeline", "draft", "revoked", "undo", "room", "locked", "access", "forbidden"} {
		t.Run(why, func(t *testing.T) {
			rs, h := deferredMerge(t)
			in := h.decisionRequest("retry", MergeClose)
			h.action(in, AnswerPending)
			h.clock.Add(answerDelay)
			switch why {
			case "access":
				h.onRunner(func(r *runner) {
					r.service.checkAnswer = func(context.Context, string, auth.DeferredAccess) (string, error) {
						return "", context.DeadlineExceeded
					}
				})
			case "locked":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.MergeStatus = "checking" })
			default:
				rs.gitlab.fault(func() { rs.gitlab.scopesErr = context.DeadlineExceeded })
			}
			rs.read()
			if h.action(in, AnswerPending).ReadRetry == nil || len(rs.gitlab.writes()) != 0 {
				t.Fatal("not waiting")
			}
			rs.gitlab.fault(func() { rs.gitlab.scopesErr = nil })
			want := "merge_request_changed"
			switch why {
			case "head":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.SHA = "another" })
			case "branch":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.TargetBranch = "next" })
			case "pipeline":
				rs.gitlab.set(12, withPipeline("failed"))
			case "draft":
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.Draft = true })
			case "forbidden":
				rs.gitlab.fault(func() { rs.gitlab.readOnly = true })
				want = "gitlab_forbidden"
			case "revoked":
				h.onRunner(func(r *runner) {
					r.service.checkAnswer = func(context.Context, string, auth.DeferredAccess) (string, error) { return "device_revoked", nil }
				})
				want = "device_revoked"
			case "room":
				if _, err := h.service.Stop(t.Context(), "owner", h.pair.ID); err != nil {
					t.Fatal(err)
				}
				h.eventually("stopped", func() bool { return h.stored().Status.Terminal() })
				want = "room_closed"
			case "undo":
				h.action(undoKey(in), AnswerCancelled)
			default:
				h.onRunner(func(r *runner) { r.service.checkAnswer = rs.answerCheck })
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.MergeStatus = "mergeable" })
				want = ""
			}
			h.clock.Add(time.Second)
			rs.read()
			if want == "" {
				h.waitDecision(DecisionChecking)
				rs.read()
				h.action(in, AnswerExecuted)
				if len(rs.gitlab.writes()) != 1 {
					t.Fatal(rs.gitlab.writes())
				}
				return
			}
			if why == "undo" {
				h.action(in, AnswerCancelled)
			} else if a := h.action(in, AnswerFailed); a.ReasonCode != want || a.Text != in.Merge.Text {
				t.Fatal(a)
			}
			if len(rs.gitlab.writes()) != 0 {
				t.Fatal(rs.gitlab.writes())
			}
		})
	}
}

func TestDeferredRetryWrite(t *testing.T) {
	for _, err := range []error{mergerequest.ErrNotSent, &gitlab.RateLimitError{}, context.DeadlineExceeded} {
		t.Run(err.Error(), func(t *testing.T) {
			rs, h := deferredMerge(t)
			in := h.decisionRequest("try", MergeDeleteBranch)
			in.Access = auth.DeferredAccess{Version: 7, DeviceID: "device"}
			a := h.action(in, AnswerPending)
			h.clock.Add(answerDelay)
			wait := time.Second
			if limited, ok := err.(*gitlab.RateLimitError); ok {
				wait = 21 * time.Second
				limited.RetryAt = a.Deadline.Add(wait)
			}
			rs.gitlab.fault(func() { rs.gitlab.changeErr = err })
			rs.read()
			if errors.Is(err, context.DeadlineExceeded) {
				h.waitDecision(DecisionChecking)
				h.clock.Add(decisionGrace)
				rs.read()
				if h.action(in, AnswerFailed).ReasonCode != "outcome_unconfirmed" {
					t.Fatal("expected unknown outcome")
				}
				rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "merged"; m.MergeSHA = "merged-head" })
				rs.read()
				h.deliveredCount(1)
				if len(h.cards().Merges) != 0 || len(rs.gitlab.writes()) != 1 {
					t.Fatal(rs.gitlab.writes())
				}
				return
			}
			h.eventually("waiting again", func() bool { return h.stored().mergeRequest(1).Action.State == AnswerPending })
			m := h.stored().mergeRequest(1)
			if m.Choice != nil || m.Action.Access != in.Access || !m.Action.StartedAt.IsZero() || m.Action.ReadRetry == nil {
				t.Fatal(m)
			}
			raw, e := bson.Marshal(m.Action)
			if e != nil {
				t.Fatal(e)
			}
			var restored QuestionAction
			if e = bson.Unmarshal(raw, &restored); e != nil || !restored.ReadRetry.At.Equal(a.Deadline.Add(wait)) || !restored.ReadRetry.Since.Equal(a.Deadline) {
				t.Fatal(e, restored)
			}
			rs.restart(nil)
			rs.gitlab.fault(func() { rs.gitlab.changeErr = nil })
			h.clock.Add(wait - time.Millisecond)
			rs.read()
			if len(rs.gitlab.writes()) != 1 {
				t.Fatal(rs.gitlab.writes())
			}
			h.clock.Add(time.Millisecond)
			rs.read()
			h.waitDecision(DecisionChecking)
			rs.read()
			h.action(in, AnswerExecuted)
			if len(rs.gitlab.writes()) != 2 {
				t.Fatal(rs.gitlab.writes())
			}
		})
	}
}

func TestDeferredLongPauseAndExpiry(t *testing.T) {
	rs, gh := bothMergeHosts(t)
	h := rs.running("room")
	h.askPullRequest(12, 1)
	rs.read()
	in := h.decisionRequest("pause", MergeClose)
	a := h.action(in, AnswerPending)
	h.clock.Add(answerDelay)
	gh.fault(func() { gh.readErr = &gitlab.RateLimitError{RetryAt: a.Deadline.Add(time.Hour)} })
	rs.read()
	reads := len(gh.reads)
	rs.restart(func() { h.clock.Add(decisionMaxDelay - time.Second) })
	rs.read()
	if p := h.cards().Pending[0].Action; !p.CanUndo || p.WaitingSince == "" || len(gh.reads) != reads {
		t.Fatal(p, gh.reads)
	}
	rs.restart(func() { h.clock.Add(time.Second) })
	h.waitDecision(AnswerFailed)
	last := h.cards().Merges[0].LastAction
	if last.ReasonCode != "decision_expired" || last.Reason != "Not closed. Pandbox could not send it to GitHub within 10 minutes. Decide again." || last.Text != in.Merge.Text || last.WaitingSince != "" || len(gh.writes()) != 0 {
		t.Fatal(last)
	}
}

func TestDeferredReadRaces(t *testing.T) {
	for _, tc := range []string{"undo", "second pass", "ordinary"} {
		t.Run(tc, func(t *testing.T) {
			rs, h := deferredMerge(t)
			in := h.decisionRequest("race", MergeKeepBranch)
			a := h.action(in, AnswerPending)
			if tc == "ordinary" {
				// A periodic pass selected the card before the deadline but
				// had to wait for another owner before reading the host.
				stale := rs.service.watchedByOwner(t.Context(), "", false)["owner"]
				h.clock.Add(answerDelay)
				rs.service.readOwnerMergeRequests(t.Context(), rs.gitlab, "owner", stale, false)
				if got := h.action(in, AnswerPending); got.ReadRetry != nil || len(rs.gitlab.writes()) != 0 {
					t.Fatal(got)
				}
			} else {
				h.clock.Add(answerDelay)
				rs.gitlab.fault(func() {
					rs.gitlab.during = func() {
						if tc == "undo" {
							h.action(QuestionActionRequest{AnswerRequest: AnswerRequest{OwnerID: "owner", ConversationID: h.pair.ID}, ActionID: a.ID, Cancel: true}, AnswerCancelled)
						} else {
							rs.service.readDecisions(t.Context(), "")
						}
					}
				})
			}
			rs.service.readDecisions(t.Context(), "")
			if tc == "undo" {
				if len(rs.gitlab.writes()) != 0 {
					t.Fatal(rs.gitlab.writes())
				}
				h.action(in, AnswerCancelled)
				return
			}
			h.waitDecision(DecisionChecking)
			if len(rs.gitlab.writes()) != 1 {
				t.Fatal(rs.gitlab.writes())
			}
		})
	}
}

func TestDeferredReturnWaitsOnOrdinaryWatch(t *testing.T) {
	rs, h := deferredMerge(t)
	in := h.decisionRequest("return", MergeReturn)
	h.action(in, AnswerPending)
	h.clock.Add(answerDelay)
	rs.gitlab.fault(func() { rs.gitlab.readErr = context.DeadlineExceeded })
	rs.read()
	h.clock.Add(time.Hour)
	rs.service.readDecisions(t.Context(), "")
	p := h.cards().Pending[0].Action
	if p.WaitingSince == "" || !p.CanUndo || len(rs.gitlab.reads) != 2 {
		t.Fatal(p, rs.gitlab.reads)
	}
	h.action(undoKey(in), AnswerCancelled)
}

func TestDeferredWatchSchedulesRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rs, h := deferredMerge(t)
		rs.service.wg.Go(func() { rs.service.watchDecisions("") })
		in := h.decisionRequest("scheduled", MergeKeepBranch)
		rs.gitlab.fault(func() { rs.gitlab.readErr = context.DeadlineExceeded })
		h.action(in, AnswerPending)
		advance := func(d time.Duration) {
			synctest.Wait()
			h.clock.Add(d)
			time.Sleep(d)
			synctest.Wait()
		}
		advance(answerDelay)
		if len(rs.gitlab.reads) != 2 || h.cards().Pending[0].Action.WaitingSince == "" {
			t.Fatal(rs.gitlab.reads)
		}
		rs.gitlab.fault(func() { rs.gitlab.readErr = nil })
		advance(time.Second)
		h.action(in, DecisionChecking)
		if len(rs.gitlab.reads) != 3 || len(rs.gitlab.writes()) != 1 {
			t.Fatal(rs.gitlab.reads, rs.gitlab.writes())
		}
	})
}

func TestDeferredRetryDoesNotShortenSiblingRead(t *testing.T) {
	rs, h := deferredMerge(t)
	other := rs.running("other")
	rs.gitlab.set(13, withPipeline("success"))
	if !other.callMerge("m2", 13).OK {
		t.Fatal("second merge")
	}
	rs.read()
	first := h.decisionRequest("first", MergeClose)
	h.action(first, AnswerPending)
	h.clock.Add(answerDelay)
	rs.gitlab.fault(func() { rs.gitlab.readErr = context.DeadlineExceeded })
	rs.read()
	h.clock.Add(decisionMaxDelay - answerDelay - time.Second)
	second := other.decisionRequest("second", MergeKeepBranch)
	second.Number = 2
	other.action(second, AnswerPending)
	h.clock.Add(answerDelay)
	rs.gitlab.fault(func() { rs.gitlab.readErr = nil })
	rs.read()
	other.eventually("second decision", func() bool { return other.stored().mergeRequest(2).Action.State == DecisionChecking })
	h.action(first, AnswerPending)
	if last := rs.gitlab.reads[len(rs.gitlab.reads)-1]; last != "owner 1" || len(rs.gitlab.writes()) != 1 {
		t.Fatal(last, rs.gitlab.writes())
	}
}

func TestDeferredGitHubRetry(t *testing.T) {
	rs, gh := bothMergeHosts(t)
	h := rs.running("room")
	h.askPullRequest(12, 1)
	rs.read()
	in := h.decisionRequest("try", MergeKeepBranch)
	h.action(in, AnswerPending)
	h.clock.Add(answerDelay)
	gh.unreadable = 12
	rs.read()
	if !h.cards().Pending[0].Action.CanUndo || len(gh.writes()) != 0 {
		t.Fatal("failed preflight")
	}
	gh.unreadable = 0
	h.clock.Add(time.Second)
	rs.read()
	h.waitDecision(DecisionChecking)
	rs.read()
	h.action(in, AnswerExecuted)
	if len(gh.writes()) != 1 {
		t.Fatal(gh.writes())
	}
}

func TestDeferredCloseRefreshesStaleObservation(t *testing.T) {
	rs, h := deferredMerge(t)
	in := h.decisionRequest("stale", MergeClose)
	h.action(in, AnswerPending)
	h.clock.Add(answerDelay)
	rs.gitlab.fault(func() {
		rs.gitlab.during = func() { h.clock.Add(2*preflightTimeout + time.Millisecond) }
	})
	rs.read()
	if a := h.action(in, AnswerPending); a.ReadRetry == nil || len(rs.gitlab.writes()) != 0 {
		t.Fatal(a, rs.gitlab.writes())
	}
	h.clock.Add(time.Second)
	rs.read()
	h.waitDecision(DecisionChecking)
	rs.read()
	h.action(in, AnswerExecuted)
	if len(rs.gitlab.writes()) != 1 {
		t.Fatal(rs.gitlab.writes())
	}
}

func TestDeferredSuccessfulPipelineRechecked(t *testing.T) {
	for _, host := range []string{"GitLab", "GitHub"} {
		for _, tc := range []struct{ decision, status, want string }{
			{MergeKeepBranch, "", AnswerPending},
			{MergeKeepBranch, "manual", AnswerFailed},
			{MergeDeleteBranch, "skipped", AnswerFailed},
			{MergeKeepBranch, "success", AnswerExecuted},
			{MergeClose, "manual", AnswerExecuted},
			{MergeClose, "", AnswerExecuted},
		} {
			t.Run(host+"/"+tc.decision+"/"+tc.status, func(t *testing.T) {
				rs, gh := bothMergeHosts(t)
				api := rs.gitlab
				var h *harness
				if host == "GitHub" {
					api = gh.fakeGitLab
					h = rs.running("room")
					h.askPullRequest(12, 1)
					rs.read()
				} else {
					h = rs.opened()
				}
				in := h.decisionRequest("checks", tc.decision)
				h.action(in, AnswerPending)
				api.set(12, func(m *gitlab.MergeRequest) {
					if tc.status == "" {
						m.Pipeline = nil
						return
					}
					withPipeline(tc.status)(m)
					m.Pipeline.OptionalFailedJobs = []string{"new optional failure"}
				})
				if tc.want == AnswerPending {
					rs.read() // A missing pipeline during Undo must not erase the baseline.
				}
				h.clock.Add(answerDelay)
				rs.read()
				switch tc.want {
				case AnswerFailed:
					if a := h.action(in, AnswerFailed); a.ReasonCode != "merge_request_changed" || len(api.writes()) != 0 {
						t.Fatal(a, api.writes())
					}
					return
				case AnswerPending:
					if a := h.action(in, AnswerPending); a.ReadRetry == nil || len(api.writes()) != 0 {
						t.Fatal(a, api.writes())
					}
					api.set(12, withPipeline("success"))
					h.clock.Add(time.Second)
					rs.read()
				}
				h.waitDecision(DecisionChecking)
				rs.read()
				h.action(in, AnswerExecuted)
				if len(api.writes()) != 1 {
					t.Fatal(api.writes())
				}
			})
		}
	}
}
