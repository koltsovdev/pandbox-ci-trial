package conversation

import (
	"errors"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/gitlab"
)

// branchRooms has the cards #1 and #2 of one repository, both with the box.
func branchRooms(t *testing.T) (mergeRooms, *harness, *questionBook) {
	t.Helper()
	rs, h := deferredMerge(t)
	for _, iid := range []int{12, 13} {
		rs.gitlab.set(iid, func(m *gitlab.MergeRequest) { m.CanDeleteBranch = true })
	}
	if got := h.callMerge("m2", 13); !got.OK {
		t.Fatal(got)
	}
	rs.gitlab.set(13, withPipeline("success"))
	rs.read()
	h.wantMerges("1 open", "2 open")
	return rs, h, rs.service.questions.(*questionBook)
}

func (h *harness) wantBox(number int64, offered, on bool) {
	h.t.Helper()
	list := h.cards()
	for _, card := range append(list.Pending, list.Merges...) {
		if card.Number == number {
			if m := card.Merge; m.CanDeleteBranch != offered || m.DeleteBranch != on || m.Project != "team/api" {
				h.t.Fatalf("card #%d = %+v, want offered %t, on %t", number, m, offered, on)
			}
			return
		}
	}
	h.t.Fatalf("no card #%d in %+v", number, list)
}

func (h *harness) decisionAbout(number int64, key, decision string) QuestionActionRequest {
	in := h.decisionRequest(key, decision)
	in.Number = number
	return in
}

// finishDecisions lets the merges under way happen and be confirmed.
func (rs mergeRooms) finishDecisions(h *harness, number int64) {
	rs.t.Helper()
	h.clock.Add(answerDelay)
	rs.read()
	h.eventually("merge confirmed", func() bool {
		rs.read()
		m := h.stored().mergeRequest(number)
		return m == nil || m.Stage == MergeMerged
	})
}

func TestBranchChoiceFollowsTheDecision(t *testing.T) {
	rs, h, book := branchRooms(t)
	h.wantBox(1, true, false)
	h.wantBox(2, true, false)
	in := h.decisionRequest("undone", MergeDeleteBranch)
	h.action(in, AnswerPending)
	h.wantBox(2, true, true)
	h.action(undoKey(in), AnswerCancelled)
	h.wantBox(2, true, false)

	rs.gitlab.fault(func() { rs.gitlab.changeErr = gitlab.ErrInvalidRequest })
	h.action(h.decisionRequest("refused", MergeDeleteBranch), AnswerPending)
	h.clock.Add(answerDelay)
	rs.read()
	h.waitDecision(AnswerFailed)
	h.wantBox(2, true, false)
	if len(book.branches) != 0 {
		t.Fatalf("a refused merge was remembered: %+v", book.branches)
	}

	rs.gitlab.fault(func() { rs.gitlab.changeErr = nil })
	decided := h.clock.Now().Truncate(time.Millisecond)
	h.action(h.decisionRequest("merged", MergeDeleteBranch), AnswerPending)
	rs.finishDecisions(h, 1)
	h.wantBox(2, true, true)
	if got := book.branches[mergeRepository{"", "team/api"}]; !got.DeleteBranch || !got.DecidedAt.Equal(decided) || got.OwnerID != "owner" {
		t.Fatalf("remembered = %+v, want the time of the click %s", got, decided)
	}
	// Close and return say nothing about the branch.
	for _, choice := range []string{MergeClose, MergeReturn} {
		in := h.decisionAbout(2, choice, choice)
		h.action(in, AnswerPending)
		h.wantBox(2, true, true)
		h.action(undoKey(in), AnswerCancelled)
	}
}

func TestLaterBranchChoiceWins(t *testing.T) {
	rs, h, book := branchRooms(t)
	h.action(h.decisionAbout(1, "first", MergeDeleteBranch), AnswerPending)
	h.clock.Add(time.Second)
	h.action(h.decisionAbout(2, "second", MergeKeepBranch), AnswerPending)
	h.wantBox(1, true, false)
	h.wantBox(2, true, false)
	rs.finishDecisions(h, 2)
	rs.finishDecisions(h, 1)
	if got := book.branches[mergeRepository{"", "team/api"}]; got.DecidedAt.IsZero() || got.DeleteBranch {
		t.Fatalf("remembered = %+v", got)
	}
}

// The card had no box, so an older client's third button is not a choice.
func TestMergeWithoutTheBoxIsNotRemembered(t *testing.T) {
	for _, direct := range []bool{false, true} {
		rs, h, book := branchRooms(t)
		rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.CanDeleteBranch = false })
		rs.read()
		h.wantBox(1, false, false)
		if direct {
			if err := h.decide(MergeDeleteBranch, "head", ""); err != nil {
				t.Fatal(err)
			}
		} else {
			h.action(h.decisionRequest("A", MergeDeleteBranch), AnswerPending)
			h.wantBox(1, false, false)
			h.wantBox(2, true, false)
		}
		rs.finishDecisions(h, 1)
		h.wantBox(2, true, false)
		if len(book.branches) != 0 {
			t.Fatalf("direct %t: remembered %+v", direct, book.branches)
		}
	}
}

func TestImmediateMergeRemembersTheBranchChoice(t *testing.T) {
	rs, h, _ := branchRooms(t)
	if err := h.decide(MergeDeleteBranch, "head", ""); err != nil {
		t.Fatal(err)
	}
	rs.finishDecisions(h, 1)
	h.wantBox(2, true, true)
	// The branch cannot be deleted any more: the box goes, on or not.
	before := h.stored()
	rs.gitlab.set(13, func(m *gitlab.MergeRequest) { m.CanDeleteBranch = false })
	rs.read()
	h.wantBox(2, false, false)
	if !questionCardsChanged(before, h.stored()) {
		t.Fatal("the clients were not told")
	}
}

func TestMergeOnTheSiteRemembersNoBranchChoice(t *testing.T) {
	rs, h, book := branchRooms(t)
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State, m.CanDeleteBranch = "merged", false })
	rs.finishDecisions(h, 1)
	if len(book.branches) != 0 || !h.stored().mergeRequest(1).CanDeleteBranch {
		t.Fatalf("remembered %+v, card %+v", book.branches, h.stored().mergeRequest(1))
	}
}

func TestBranchChoiceStorageFailuresHideNothing(t *testing.T) {
	rs, h, book := branchRooms(t)
	book.mu.Lock()
	book.branchErr = errors.New("storage is away")
	book.mu.Unlock()
	h.action(h.decisionRequest("A", MergeDeleteBranch), AnswerPending)
	h.wantBox(2, true, true)
	rs.finishDecisions(h, 1)
	h.wantBox(2, true, false)
}

func TestBranchChoiceBelongsToOneSite(t *testing.T) {
	rs, gh := bothMergeHosts(t)
	h := rs.running("room")
	h.askPullRequest(12, 1)
	gh.set(12, func(m *gitlab.MergeRequest) { m.CanDeleteBranch = true })
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { withPipeline("success")(m); m.CanDeleteBranch = true })
	if got := h.callMerge("m1", 12); !got.OK {
		t.Fatal(got)
	}
	rs.read()
	h.action(h.decisionRequest("A", MergeDeleteBranch), AnswerPending)
	h.wantBox(1, true, true)
	h.wantBox(2, true, false)
}
