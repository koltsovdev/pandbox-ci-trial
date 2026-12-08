package mattermost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

// One sender belongs to one link generation. It remembers at most one Plan
// per role. Losing the sender can open a continuation on the next snapshot.
type planPost struct {
	turn     planTurn
	id       string
	digest   [sha256.Size]byte
	closed   bool
	afterGap bool
	identity answerIdentity
}

type planTurn struct {
	conversationID string
	executionID    string
	turnID         string
	generation     int
}

func planTurnFor(roomID string, event conversation.Event) (planTurn, bool) {
	if (event.Role != conversation.Primary && event.Role != conversation.Peer) ||
		roomID == "" || event.ExecutionID == "" || event.TurnID == "" || event.Generation < 1 ||
		(event.ConversationID != "" && event.ConversationID != roomID) {
		return planTurn{}, false
	}
	return planTurn{roomID, event.ExecutionID, event.TurnID, event.Generation}, true
}

func (s *eventSender) setPlan(role conversation.Role, state planPost) {
	if s.plans == nil {
		s.plans = make(map[conversation.Role]planPost)
	}
	s.plans[role] = state
}

func (s *eventSender) observePlanTurn(roomID string, event conversation.Event) {
	turn, ok := planTurnFor(roomID, event)
	if !ok || event.Agent != agents.Codex {
		return
	}
	state := s.plans[event.Role]
	if turn.generation < state.turn.generation {
		return
	}
	switch eventText(event, "phase") {
	case "started":
		if state.turn != turn {
			s.setPlan(event.Role, planPost{turn: turn})
		}
	case "completed":
		if state.turn == (planTurn{}) || state.turn == turn || state.afterGap || turn.generation > state.turn.generation {
			s.setPlan(event.Role, planPost{turn: turn, closed: true})
		}
	}
}

func (s *eventSender) postPlan(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	turn, valid := planTurnFor(current.ID, event)
	if !valid || event.Agent != agents.Codex {
		return nil
	}
	state := s.plans[event.Role]
	if state.turn != turn {
		if turn.generation < state.turn.generation ||
			(state.turn != (planTurn{}) && !state.afterGap && turn.generation == state.turn.generation) {
			return nil
		}
		state = planPost{turn: turn}
	}
	items, valid := event.PlanItems()
	if !valid || state.closed {
		return nil
	}
	// An observed snapshot fixes the turn again after a retained-history gap.
	state.afterGap = false
	s.setPlan(event.Role, state)
	if len(items) == 0 && state.id == "" {
		return nil
	}
	identity := state.identity
	if state.id == "" {
		identity = s.worker.answerIdentity(current, event)
		identity.props = s.rootProps(identity.props, current.ID, event.Role)
	}
	card, ok := s.renderPlan(identity, items)
	if !ok {
		return cardSizeRefusal()
	}
	digest := sha256.Sum256([]byte(card.Text))
	if state.id != "" && state.digest == digest {
		return nil
	}
	return s.writePlan(ctx, event.Role, state, identity, cardPost(identity, card), digest)
}

func (s *eventSender) writePlan(ctx context.Context, role conversation.Role, state planPost, identity answerIdentity, p post, digest [sha256.Size]byte) eventResult {
	var result partResult
	if state.id == "" {
		result = s.createPost(ctx, p, s.write, true)
		if result.outcome == deliveryConfirmed {
			s.rememberThread(result.post.ID, role)
			state.identity = identity.confirmed(result.post)
		}
	} else {
		result = s.editReplayPost(ctx, state.id, p, func(ctx context.Context, update post) error {
			return s.worker.client.editPost(ctx, state.id, update.Message, update.Props)
		})
		if result.outcome == deliveryRefused {
			expired := hasPostError(result.err, http.StatusBadRequest, postEditTimeLimitError)
			missing := false
			if postEditMayHaveLostTarget(result.err) {
				if err := s.checkLink(ctx); err != nil {
					return eventResult{{outcome: deliveryRefused, err: err}}
				}
				missing = s.postMissing(ctx, state.id)
			}
			if expired || missing {
				if missing && s.routes != nil {
					s.routes.forget(state.id)
				}
				s.setPlan(role, planPost{turn: state.turn, closed: true})
				return nil
			}
		}
	}
	if result.outcome == deliveryConfirmed {
		state.id, state.digest = result.post.ID, digest
		s.setPlan(role, state)
	}
	return eventResult{result}
}

var planMarkdown = strings.NewReplacer("*", "\\*", "_", "\\_", "~", "\\~", "|", "\\|", ":", "\\:", "$", "\\$")

func planLine(item conversation.PlanItem) string {
	marker := "☐"
	switch item.Status {
	case conversation.PlanInProgress:
		marker = "◐"
	case conversation.PlanCompleted:
		marker = "☑"
	}
	text := strings.Join(strings.Fields(item.Text), " ")
	return "- " + marker + " " + planMarkdown.Replace(cardPlainText.Replace(text))
}

type planPrefix struct {
	bytes, runes, propsRunes int
}

// Fit whole steps, reserving space for the count of any omitted steps.
// Mattermost also limits the serialized props, including JSON escaping.
func (s *eventSender) renderPlan(identity answerIdentity, items []conversation.PlanItem) (outputCard, bool) {
	card := newOutputCard("Plan", cardInfo)
	textLimit := s.postLimit - identity.prefixWidth() - utf8.RuneCountInString(card.Title)
	card.Text = "x" // include the JSON text field's fixed overhead
	raw, err := json.Marshal(cardPost(identity, card).Props)
	if err != nil {
		return outputCard{}, false
	}
	propsLimit := postPropsMaxUserRunes - (utf8.RuneCount(raw) - 1)
	if len(items) == 0 {
		card.Text = "Plan cleared"
		return card, fitsPlanText(card.Text, textLimit, propsLimit)
	}

	var body strings.Builder
	prefixes := []planPrefix{{}}
	for _, item := range items {
		prefix := prefixes[len(prefixes)-1]
		line := planLine(item)
		if prefix.bytes > 0 {
			line = "\n" + line
		}
		lineRunes := utf8.RuneCountInString(line)
		if prefix.runes+lineRunes > textLimit {
			break
		}
		propsRunes := planJSONRunes(line)
		if prefix.propsRunes+propsRunes > propsLimit {
			break
		}
		body.WriteString(line)
		prefixes = append(prefixes, planPrefix{body.Len(), prefix.runes + lineRunes, prefix.propsRunes + propsRunes})
	}
	shown := len(prefixes) - 1
	if shown == len(items) {
		card.Text = body.String()
		return card, true
	}
	for ; shown >= 0; shown-- {
		prefix := prefixes[shown]
		hidden := planHiddenSteps(len(items) - shown)
		if shown > 0 {
			hidden = "\n" + hidden
		}
		if fitsPlanText(hidden, textLimit-prefix.runes, propsLimit-prefix.propsRunes) {
			card.Text = body.String()[:prefix.bytes] + hidden
			return card, true
		}
	}
	return outputCard{}, false
}

func fitsPlanText(text string, textLimit, propsLimit int) bool {
	return utf8.RuneCountInString(text) <= textLimit && planJSONRunes(text) <= propsLimit
}

func planJSONRunes(text string) int {
	encoded, _ := json.Marshal(text)
	return utf8.RuneCount(encoded) - 2 // surrounding quotes are already budgeted
}

func planHiddenSteps(count int) string {
	if count == 1 {
		return "… 1 step hidden"
	}
	return fmt.Sprintf("… %d steps hidden", count)
}
