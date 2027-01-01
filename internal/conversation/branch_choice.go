package conversation

import (
	"context"
	"time"
)

// BranchChoice is what the owner last did with the source branch when merging
// in a repository. The next card of that repository starts with it.
type BranchChoice struct {
	OwnerID      string
	Host         string // empty for GitLab
	Project      string
	DeleteBranch bool
	DecidedAt    time.Time
}

// BranchChoices keeps one choice for each owner and repository.
type BranchChoices interface {
	// RememberBranchChoice leaves a choice that was decided later.
	RememberBranchChoice(ctx context.Context, choice BranchChoice) error
	BranchChoices(ctx context.Context, ownerID string) ([]BranchChoice, error)
}

type mergeRepository struct{ host, project string }

// branchChosenAt is when the user pressed Merge, not when the merge began.
func (a QuestionAction) branchChosenAt() time.Time {
	if !a.BranchOffered || a.Decision != MergeKeepBranch && a.Decision != MergeDeleteBranch {
		return time.Time{}
	}
	return a.Deadline.Add(-answerDelay)
}

// rememberBranchChoice runs once the host has confirmed the merge. A lost
// choice costs the user one click, so it cannot hold the merge back.
func (r *runner) rememberBranchChoice(request MergeRequest, choice *MergeChoice) {
	if choice == nil || choice.BranchChosenAt.IsZero() || r.service.questions == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	if err := r.service.questions.RememberBranchChoice(ctx, BranchChoice{OwnerID: r.conv.OwnerID, Host: request.Host, Project: request.Project,
		DeleteBranch: choice.Action == MergeDeleteBranch, DecidedAt: choice.BranchChosenAt}); err != nil {
		r.service.logger.Warn("branch choice was not saved", "conversation_id", r.conv.ID, "error", err)
	}
}

// showBranchChoices sets the checkbox of each card to the owner's latest
// choice in its repository: a merge under way or the last confirmed one. A
// failed read leaves the box off, so nothing is deleted unasked.
func (s *Service) showBranchChoices(ctx context.Context, ownerID string, pending, merges []QuestionView) {
	var cards []*MergeRequest
	latest := map[mergeRepository]BranchChoice{}
	choose := func(choice BranchChoice) {
		repository := mergeRepository{choice.Host, choice.Project}
		if known, found := latest[repository]; !found || choice.DecidedAt.After(known.DecidedAt) {
			latest[repository] = choice
		}
	}
	for _, views := range [][]QuestionView{pending, merges} {
		for _, view := range views {
			card := view.Merge
			if card == nil {
				continue
			}
			if card.CanDeleteBranch {
				cards = append(cards, card)
			}
			if a := card.Action; a.Active() && !a.branchChosenAt().IsZero() {
				choose(BranchChoice{Host: card.Host, Project: card.Project, DeleteBranch: a.Decision == MergeDeleteBranch, DecidedAt: a.branchChosenAt()})
			}
		}
	}
	if len(cards) == 0 {
		return
	}
	saved, err := s.questions.BranchChoices(ctx, ownerID)
	if err != nil {
		s.logger.Warn("branch choices were not read", "error", err)
	}
	for _, choice := range saved {
		choose(choice)
	}
	for _, card := range cards {
		card.DeleteBranch = latest[mergeRepository{card.Host, card.Project}].DeleteBranch
	}
}
